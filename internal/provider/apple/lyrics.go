package apple

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/oglenyaboss/aux-player/internal/lyrics"
	"github.com/oglenyaboss/aux-player/internal/provider"
)

const (
	ampLyricsBaseURL = "https://amp-api.music.apple.com/v1"
	lyricsTimeout    = 8 * time.Second
	lyricsMaxBody    = 2 << 20
)

var (
	ErrLyricsMissing      = errors.New("apple lyrics missing")
	ErrLyricsInaccessible = errors.New("apple lyrics inaccessible")
	ErrLyricsTemporary    = errors.New("apple lyrics temporarily unavailable")
)

type syllableLyricsResponse struct {
	Data []struct {
		Attributes struct {
			TTML string `json:"ttml"`
		} `json:"attributes"`
	} `json:"data"`
}

func (a *AppleProvider) Lyrics(ctx context.Context, track provider.Track) (*lyrics.Document, error) {
	if !a.IsAuthenticated() {
		return nil, fmt.Errorf("%w: credentials required", ErrLyricsInaccessible)
	}
	ctx, cancel := context.WithTimeout(ctx, lyricsTimeout)
	defer cancel()

	catalogID, err := a.lyricsCatalogID(ctx, track)
	if err != nil {
		return nil, err
	}
	storefront, err := a.storefront(ctx)
	if err != nil {
		return nil, classifyLyricsProviderError(err)
	}
	endpoint, err := a.lyricsEndpoint(storefront, catalogID)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil) //nolint:gosec // G107: URL is built from validated components on a fixed or test-only origin
	if err != nil {
		return nil, fmt.Errorf("%w: invalid request", ErrLyricsTemporary)
	}
	req.Header.Set("Authorization", "Bearer "+a.cfg.AppleDeveloperToken)
	req.Header.Set("Music-User-Token", a.cfg.AppleUserToken)
	req.Header.Set("Origin", "https://music.apple.com")

	client := http.Client{
		Timeout: lyricsTimeout,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	if a.client != nil {
		client.Transport = a.client.Transport
		client.Jar = a.client.Jar
	}
	resp, err := client.Do(req) //nolint:gosec // G704: URL is built from validated components on a fixed or test-only origin
	if err != nil {
		return nil, fmt.Errorf("%w: request failed", ErrLyricsTemporary)
	}
	defer func() {
		_ = resp.Body.Close()
	}()
	if resp.StatusCode != http.StatusOK {
		return nil, lyricsHTTPError(resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, lyricsMaxBody+1))
	if err != nil {
		return nil, fmt.Errorf("%w: reading response failed", ErrLyricsTemporary)
	}
	if len(body) > lyricsMaxBody {
		return nil, fmt.Errorf("%w: response too large", ErrLyricsTemporary)
	}
	var envelope syllableLyricsResponse
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, fmt.Errorf("%w: invalid response", ErrLyricsTemporary)
	}
	if len(envelope.Data) == 0 || strings.TrimSpace(envelope.Data[0].Attributes.TTML) == "" {
		return nil, fmt.Errorf("%w: no lyrics for this recording", ErrLyricsMissing)
	}
	doc, err := lyrics.ParseTTML([]byte(envelope.Data[0].Attributes.TTML), track.Duration)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrLyricsMissing, lyrics.ErrInvalidTTML)
	}
	return doc, nil
}

func (a *AppleProvider) lyricsCatalogID(ctx context.Context, track provider.Track) (string, error) {
	switch {
	case isNumericSongID(track.CatalogID):
		return track.CatalogID, nil
	case isNumericSongID(track.ID):
		return track.ID, nil
	case strings.HasPrefix(track.ID, "i."):
		catalogID, err := a.ResolveCatalogSongID(ctx, track.ID)
		if err != nil {
			return "", classifyLyricsProviderError(err)
		}
		if !isNumericSongID(catalogID) {
			return "", fmt.Errorf("%w: no catalog song for this recording", ErrLyricsMissing)
		}
		return catalogID, nil
	default:
		return "", fmt.Errorf("%w: track has no catalog song id", ErrLyricsMissing)
	}
}

func classifyLyricsProviderError(err error) error {
	if errors.Is(err, ErrNoCatalogMatch) {
		return fmt.Errorf("%w: no catalog song for this recording", ErrLyricsMissing)
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return fmt.Errorf("%w: request failed", ErrLyricsTemporary)
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return lyricsHTTPError(apiErr.Status)
	}
	return fmt.Errorf("%w: request failed", ErrLyricsTemporary)
}

func lyricsHTTPError(status int) error {
	switch {
	case status == http.StatusNotFound:
		return fmt.Errorf("%w: apple lyrics HTTP %d", ErrLyricsMissing, status)
	case status == http.StatusUnauthorized || status == http.StatusForbidden || status == http.StatusBadRequest:
		return fmt.Errorf("%w: apple lyrics HTTP %d", ErrLyricsInaccessible, status)
	case status == http.StatusTooManyRequests || status >= 500:
		return fmt.Errorf("%w: apple lyrics HTTP %d", ErrLyricsTemporary, status)
	case status >= 300 && status < 400:
		return fmt.Errorf("%w: apple lyrics HTTP %d", ErrLyricsInaccessible, status)
	default:
		return fmt.Errorf("%w: apple lyrics HTTP %d", ErrLyricsInaccessible, status)
	}
}

func (a *AppleProvider) lyricsEndpoint(storefront, catalogID string) (string, error) {
	if !isValidStorefront(storefront) {
		return "", fmt.Errorf("%w: invalid storefront", ErrLyricsInaccessible)
	}
	if !isNumericSongID(catalogID) {
		return "", fmt.Errorf("%w: track has no catalog song id", ErrLyricsMissing)
	}
	base := ampLyricsBaseURL
	if a.baseURL != "" && a.baseURL != defaultBaseURL {
		base = a.baseURL
	}
	trimmed := strings.TrimRight(base, "/")
	u, err := url.Parse(trimmed)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
		(u.Scheme != "https" && u.Scheme != "http") {
		return "", fmt.Errorf("%w: invalid lyrics endpoint", ErrLyricsInaccessible)
	}
	if a.baseURL == "" || a.baseURL == defaultBaseURL {
		if u.Scheme != "https" || !strings.EqualFold(u.Host, "amp-api.music.apple.com") {
			return "", fmt.Errorf("%w: invalid lyrics endpoint", ErrLyricsInaccessible)
		}
	}
	return trimmed + "/catalog/" + url.PathEscape(storefront) + "/songs/" +
		url.PathEscape(catalogID) + "/syllable-lyrics", nil
}

func isNumericSongID(id string) bool {
	if id == "" || len(id) > 32 {
		return false
	}
	for _, r := range id {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func isValidStorefront(storefront string) bool {
	if storefront == "" || len(storefront) > 32 {
		return false
	}
	for _, r := range storefront {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '-' && r != '_' {
			return false
		}
	}
	return true
}
