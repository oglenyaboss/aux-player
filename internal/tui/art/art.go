// Package art fetches and decodes album artwork for the scene.
package art

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"image"
	"image/color"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"math"
	"net/http"
	urlpkg "net/url"
	"os"
	"strings"

	"github.com/charmbracelet/colorprofile"
)

const (
	MaxArtworkWidth  = 4096
	MaxArtworkHeight = 4096
	MaxArtworkPixels = 16_000_000
)

var (
	// ErrDecode marks artwork bytes that do not decode.
	ErrDecode = errors.New("decode artwork")
	// ErrInvalid marks a fetch request that cannot be attempted.
	ErrInvalid = errors.New("invalid artwork request")
	// ErrTooLarge marks a body over the caller's byte cap.
	ErrTooLarge = errors.New("exceeds max bytes")
)

// SupportsColor reports whether the terminal has enough colours for album art
// to look reasonable (at least 256). Colours are emitted through lipgloss, so
// truecolor output is down-sampled to the terminal's profile automatically;
// below 256 colours the result is unrecognisable and we skip the artwork (and
// its download) entirely.
func SupportsColor() bool {
	return colorprofile.Detect(os.Stdout, os.Environ()) >= colorprofile.ANSI256
}

func Decode(r io.Reader) (image.Image, error) {
	if r == nil {
		return nil, fmt.Errorf("%w: nil reader", ErrInvalid)
	}
	img, _, err := image.Decode(r)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrDecode, err)
	}
	return img, nil
}

func FetchAndDecode(ctx context.Context, client *http.Client, url string, maxBytes int64) (image.Image, error) {
	if ctx == nil {
		return nil, fmt.Errorf("%w: nil context", ErrInvalid)
	}
	if url == "" {
		return nil, fmt.Errorf("%w: empty url", ErrInvalid)
	}
	if maxBytes <= 0 {
		return nil, fmt.Errorf("%w: non-positive max bytes %d", ErrInvalid, maxBytes)
	}

	parsed, err := urlpkg.Parse(url)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	switch parsed.Scheme {
	case "http", "https":
	case "data":
		return decodeDataURL(url, maxBytes)
	case "":
		return nil, fmt.Errorf("%w: missing URL scheme", ErrInvalid)
	default:
		return nil, fmt.Errorf("%w: unsupported URL scheme %q", ErrInvalid, parsed.Scheme)
	}

	if client == nil {
		return nil, fmt.Errorf("%w: nil http client", ErrInvalid)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil) //nolint:gosec // G107: URL scheme is explicitly limited to http/https above before fetching artwork
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			// Response body close errors are not actionable after the body is read.
			return
		}
	}()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &HTTPStatusError{Code: resp.StatusCode}
	}
	return decodeBounded(resp.Body, maxBytes)
}

// Shrink returns an area-average downscale of img that fits within side×side,
// keeping the aspect ratio; an image already within the limit comes back unchanged.
func Shrink(img image.Image, side int) image.Image {
	b := img.Bounds()
	if b.Dx() <= side && b.Dy() <= side {
		return img
	}
	scale := float64(side) / float64(max(b.Dx(), b.Dy()))
	w := max(1, int(math.Round(float64(b.Dx())*scale)))
	h := max(1, int(math.Round(float64(b.Dy())*scale)))
	out := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		y0 := b.Min.Y + y*b.Dy()/h
		y1 := max(b.Min.Y+(y+1)*b.Dy()/h, y0+1)
		for x := range w {
			x0 := b.Min.X + x*b.Dx()/w
			x1 := max(b.Min.X+(x+1)*b.Dx()/w, x0+1)
			var r, g, bl, a, n uint64
			for yy := y0; yy < y1; yy++ {
				for xx := x0; xx < x1; xx++ {
					cr, cg, cb, ca := img.At(xx, yy).RGBA()
					r, g, bl, a, n = r+uint64(cr), g+uint64(cg), bl+uint64(cb), a+uint64(ca), n+1
				}
			}
			out.SetRGBA64(x, y, color.RGBA64{R: uint16(r / n), G: uint16(g / n), B: uint16(bl / n), A: uint16(a / n)}) //nolint:gosec // G115: means of 16-bit channels fit in 16 bits
		}
	}
	return out
}

func decodeDataURL(raw string, maxBytes int64) (image.Image, error) {
	meta, payload, ok := strings.Cut(raw, ",")
	if !ok {
		return nil, fmt.Errorf("%w: invalid data URL", ErrInvalid)
	}
	mediaType := strings.ToLower(strings.TrimPrefix(meta, "data:"))
	if !strings.HasPrefix(mediaType, "image/png;") && !strings.HasPrefix(mediaType, "image/jpeg;") {
		return nil, fmt.Errorf("%w: unsupported data media type %q", ErrInvalid, mediaType)
	}
	if !strings.Contains(mediaType, ";base64") {
		return nil, fmt.Errorf("%w: unsupported data encoding", ErrInvalid)
	}
	return decodeBounded(base64.NewDecoder(base64.StdEncoding, strings.NewReader(payload)), maxBytes)
}

func decodeBounded(r io.Reader, maxBytes int64) (image.Image, error) {
	if r == nil {
		return nil, fmt.Errorf("%w: nil reader", ErrInvalid)
	}
	if maxBytes <= 0 {
		return nil, fmt.Errorf("%w: non-positive max bytes %d", ErrInvalid, maxBytes)
	}
	buf, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(buf)) > maxBytes {
		return nil, fmt.Errorf("%w %d", ErrTooLarge, maxBytes)
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(buf))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrDecode, err)
	}
	if cfg.Width <= 0 || cfg.Height <= 0 {
		return nil, fmt.Errorf("%w: invalid dimensions %dx%d", ErrDecode, cfg.Width, cfg.Height)
	}
	if cfg.Width > MaxArtworkWidth || cfg.Height > MaxArtworkHeight {
		return nil, fmt.Errorf("%w: dimensions %dx%d exceed max %dx%d", ErrDecode, cfg.Width, cfg.Height, MaxArtworkWidth, MaxArtworkHeight)
	}
	if cfg.Width > MaxArtworkPixels/cfg.Height {
		return nil, fmt.Errorf("%w: pixels %dx%d exceed max %d", ErrDecode, cfg.Width, cfg.Height, MaxArtworkPixels)
	}
	return Decode(bytes.NewReader(buf))
}
