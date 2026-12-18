package art

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"io"
	"net"
	"net/http"
	urlpkg "net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Source says where a fetch answer came from.
type Source int

const (
	SourceNone    Source = iota // the request failed before any store was read
	SourceBypass                // uncached: a nil cache or a data: URL
	SourceDisk                  // the on-disk store answered
	SourceNetwork               // the network answered
)

func (s Source) String() string {
	switch s {
	case SourceBypass:
		return "bypass"
	case SourceDisk:
		return "disk"
	case SourceNetwork:
		return "network"
	default:
		return "none"
	}
}

// HTTPStatusError is a non-2xx answer to an artwork request.
type HTTPStatusError struct{ Code int }

func (e *HTTPStatusError) Error() string { return fmt.Sprintf("fetch artwork: status %d", e.Code) }

// FailureClass names a fetch failure safely: the HTTP status, a timeout or
// another small kind. It never carries the URL, its query, headers or the raw
// error, which may hold any of them.
func FailureClass(err error) string {
	if err == nil {
		return ""
	}
	var status *HTTPStatusError
	switch {
	case errors.As(err, &status):
		return fmt.Sprintf("status %d", status.Code)
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, ErrDecode):
		return "decode"
	case errors.Is(err, ErrTooLarge):
		return "too large"
	case errors.Is(err, ErrInvalid):
		return "invalid"
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return "timeout"
	}
	return "network"
}

// Cache is the on-disk artwork store: a fetched cover survives the run that
// downloaded it, one file per URL under dir.
type Cache struct {
	dir      string
	maxBytes int64
}

// NewCache builds the cache over dir; a cache with no directory set (a nil
// *Cache) fetches without storing.
func NewCache(dir string, maxBytes int64) *Cache {
	return &Cache{dir: dir, maxBytes: maxBytes}
}

// Fetch returns the artwork for url, serving it from dir when it holds it and
// downloading it through client otherwise. A nil cache and a data: URL go
// straight to FetchAndDecode, uncached.
func (c *Cache) Fetch(ctx context.Context, client *http.Client, url string, maxBytes int64) (image.Image, error) {
	img, _, err := c.FetchTraced(ctx, client, url, maxBytes)
	return img, err
}

// FetchTraced is Fetch plus where the answer came from, so a caller can report
// a disk hit, a network result or a bypass without seeing the URL.
func (c *Cache) FetchTraced(ctx context.Context, client *http.Client, url string, maxBytes int64) (image.Image, Source, error) {
	if c == nil || strings.HasPrefix(url, "data:") {
		img, err := FetchAndDecode(ctx, client, url, maxBytes)
		return img, SourceBypass, err
	}
	if ctx == nil {
		return nil, SourceNone, fmt.Errorf("%w: nil context", ErrInvalid)
	}
	if url == "" {
		return nil, SourceNone, fmt.Errorf("%w: empty url", ErrInvalid)
	}
	if maxBytes <= 0 {
		return nil, SourceNone, fmt.Errorf("%w: non-positive max bytes %d", ErrInvalid, maxBytes)
	}
	parsed, err := urlpkg.Parse(url)
	if err != nil {
		return nil, SourceNone, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	switch parsed.Scheme {
	case "http", "https":
	case "":
		return nil, SourceNone, fmt.Errorf("%w: missing URL scheme", ErrInvalid)
	default:
		return nil, SourceNone, fmt.Errorf("%w: unsupported URL scheme %q", ErrInvalid, parsed.Scheme)
	}
	if client == nil {
		return nil, SourceNone, fmt.Errorf("%w: nil http client", ErrInvalid)
	}
	if img, ok := c.cached(url, maxBytes); ok {
		return img, SourceDisk, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil) //nolint:gosec // G107: URL scheme is explicitly limited to http/https above before fetching artwork
	if err != nil {
		return nil, SourceNone, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, SourceNetwork, err
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			// Response body close errors are not actionable after the body is read.
			return
		}
	}()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, SourceNetwork, &HTTPStatusError{Code: resp.StatusCode}
	}
	buf, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, SourceNetwork, err
	}
	if int64(len(buf)) > maxBytes {
		return nil, SourceNetwork, fmt.Errorf("%w %d", ErrTooLarge, maxBytes)
	}
	img, err := decodeBounded(bytes.NewReader(buf), maxBytes)
	if err != nil {
		return nil, SourceNetwork, err
	}
	c.store(url, buf)
	return img, SourceNetwork, nil
}

// cached reads the file behind url; a file that fails to decode is removed and
// reported as a miss.
func (c *Cache) cached(url string, maxBytes int64) (image.Image, bool) {
	path := c.path(url)
	buf, err := os.ReadFile(path) //nolint:gosec // G304: the name is the hex SHA-256 of the URL, written by this cache
	if err != nil {
		return nil, false
	}
	_ = os.Chtimes(path, time.Now(), time.Now())
	img, err := decodeBounded(bytes.NewReader(buf), maxBytes)
	if err != nil {
		_ = os.Remove(path)
		return nil, false
	}
	return img, true
}

// store lands buf under its URL's name through a temp file, so a reader never
// sees a half-written image; a write failure only costs the cache.
func (c *Cache) store(url string, buf []byte) {
	if err := os.MkdirAll(c.dir, 0o700); err != nil {
		return
	}
	tmp, err := os.CreateTemp(c.dir, "")
	if err != nil {
		return
	}
	name := tmp.Name()
	_, werr := tmp.Write(buf)
	cerr := tmp.Close()
	if werr != nil || cerr != nil {
		_ = os.Remove(name)
		return
	}
	if err := os.Rename(name, c.path(url)); err != nil {
		_ = os.Remove(name)
	}
}

func (c *Cache) path(url string) string {
	sum := sha256.Sum256([]byte(url))
	return filepath.Join(c.dir, hex.EncodeToString(sum[:])+".img")
}

// Prune deletes the oldest cached files by mtime until their total size fits
// 90% of the cap; a total within the cap deletes nothing.
func (c *Cache) Prune() error {
	entries, err := os.ReadDir(c.dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	type file struct {
		name string
		size int64
		mod  time.Time
	}
	var files []file
	var total int64
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".img") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		files = append(files, file{e.Name(), info.Size(), info.ModTime()})
		total += info.Size()
	}
	if total <= c.maxBytes {
		return nil
	}
	limit := c.maxBytes * 9 / 10
	sort.Slice(files, func(i, j int) bool { return files[i].mod.Before(files[j].mod) })
	for _, f := range files {
		if total <= limit {
			break
		}
		if err := os.Remove(filepath.Join(c.dir, f.name)); err != nil {
			continue
		}
		total -= f.size
	}
	return nil
}
