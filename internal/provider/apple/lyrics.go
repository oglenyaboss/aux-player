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

	client := a.lyricsClient()
	catalogID, err := a.lyricsCatalogID(ctx, client, track)
	if err != nil {
		return nil, err
	}
	storefront, err := a.lyricsStorefront(ctx, client)
	if err != nil {
		return nil, err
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

func (a *AppleProvider) lyricsClient() *http.Client {
	client := &http.Client{
		Timeout: lyricsTimeout,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	if a.client != nil {
		client.Transport = a.client.Transport
		client.Jar = a.client.Jar
	}
	return client
}

func (a *AppleProvider) lyricsCatalogID(ctx context.Context, client *http.Client, track provider.Track) (string, error) {
	switch {
	case isNumericSongID(track.CatalogID):
		return track.CatalogID, nil
	case isNumericSongID(track.ID):
		return track.ID, nil
	case strings.HasPrefix(track.ID, "i."):
		catalogID, err := a.lyricsResolveCatalogID(ctx, client, track.ID)
		if err != nil {
			return "", err
		}
		if !isNumericSongID(catalogID) {
			return "", fmt.Errorf("%w: no catalog song for this recording", ErrLyricsMissing)
		}
		return catalogID, nil
	default:
		return "", fmt.Errorf("%w: track has no catalog song id", ErrLyricsMissing)
	}
}

func (a *AppleProvider) lyricsResolveCatalogID(ctx context.Context, client *http.Client, libraryID string) (string, error) {
	endpoint := a.baseURL + "/me/library/songs/" + url.PathEscape(libraryID)
	status, body, err := a.lyricsGet(ctx, client, endpoint, maxResponseBody)
	if err != nil {
		return "", err
	}
	if status != http.StatusOK {
		return "", lyricsHTTPError(status)
	}
	var resp stationTracksResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return "", fmt.Errorf("%w: invalid response", ErrLyricsTemporary)
	}
	if len(resp.Data) == 0 || resp.Data[0].Attributes.PlayParams == nil || resp.Data[0].Attributes.PlayParams.CatalogID == "" {
		return "", fmt.Errorf("%w: no catalog song for this recording", ErrLyricsMissing)
	}
	return resp.Data[0].Attributes.PlayParams.CatalogID, nil
}

func (a *AppleProvider) lyricsStorefront(ctx context.Context, client *http.Client) (string, error) {
	if a.cfg.StoreFront != "" {
		return a.cfg.StoreFront, nil
	}
	if a.sf != "" {
		return a.sf, nil
	}
	endpoint, err := resolveURL(a.baseURL, "/me/storefront")
	if err != nil {
		return "", fmt.Errorf("%w: request failed", ErrLyricsTemporary)
	}
	status, body, err := a.lyricsGet(ctx, client, endpoint, maxResponseBody)
	if err != nil {
		return "", err
	}
	if status != http.StatusOK {
		return "", lyricsHTTPError(status)
	}
	var resp storefrontResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return "", fmt.Errorf("%w: invalid response", ErrLyricsTemporary)
	}
	if len(resp.Data) == 0 || resp.Data[0].ID == "" {
		return "", fmt.Errorf("%w: invalid response", ErrLyricsTemporary)
	}
	a.sf = resp.Data[0].ID
	return a.sf, nil
}

func (a *AppleProvider) lyricsGet(ctx context.Context, client *http.Client, endpoint string, limit int64) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil) //nolint:gosec // G107: URL is built from the provider base URL and validated components
	if err != nil {
		return 0, nil, fmt.Errorf("%w: invalid request", ErrLyricsTemporary)
	}
	req.Header.Set("Authorization", "Bearer "+a.cfg.AppleDeveloperToken)
	req.Header.Set("Origin", "https://music.apple.com")
	req.Header.Set("Music-User-Token", a.cfg.AppleUserToken)
	resp, err := client.Do(req) //nolint:gosec // G704: URL is built from the provider base URL and validated components
	if err != nil {
		return 0, nil, fmt.Errorf("%w: request failed", ErrLyricsTemporary)
	}
	defer func() {
		_ = resp.Body.Close()
	}()
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return resp.StatusCode, nil, fmt.Errorf("%w: reading response failed", ErrLyricsTemporary)
	}
	if int64(len(body)) > limit {
		return resp.StatusCode, nil, fmt.Errorf("%w: response too large", ErrLyricsTemporary)
	}
	return resp.StatusCode, body, nil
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
