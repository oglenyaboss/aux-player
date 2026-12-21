package apple_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/oglenyaboss/aux-player/internal/config"
	"github.com/oglenyaboss/aux-player/internal/lyrics"
	"github.com/oglenyaboss/aux-player/internal/provider"
	"github.com/oglenyaboss/aux-player/internal/provider/apple"
)

const syntheticLyricsTTML = `<tt xmlns="http://www.w3.org/ns/ttml"><body><div>` +
	`<p begin="10s" end="11s"><span begin="10s" end="10.4s">лу</span><span begin="10.4s" end="11s">на</span></p>` +
	`</div></body></tt>`

func writeLyricsEnvelope(t *testing.T, w http.ResponseWriter, ttml string) {
	t.Helper()
	writeJSON(t, w, map[string]any{
		"data": []any{
			map[string]any{"attributes": map[string]any{"ttml": ttml}},
		},
	})
}

func TestLyricsFetchesViewedTrackOnceOnPinnedPath(t *testing.T) {
	var calls atomic.Int32
	var path, method, auth, userToken, origin string
	var bodyLen int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		path = r.URL.Path
		method = r.Method
		auth = r.Header.Get("Authorization")
		userToken = r.Header.Get("Music-User-Token")
		origin = r.Header.Get("Origin")
		bodyLen = r.ContentLength
		writeLyricsEnvelope(t, w, syntheticLyricsTTML)
	}))
	defer srv.Close()

	p := newTestProvider(t, srv)
	viewed := provider.Track{ID: "i.abc", CatalogID: "123", Title: "Same Title", Duration: 60 * time.Second}
	queued := provider.Track{ID: "789", CatalogID: "789", Title: "Same Title", Duration: 60 * time.Second}
	_ = queued

	doc, err := p.Lyrics(context.Background(), viewed)
	if err != nil {
		t.Fatalf("Lyrics: %v", err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("lyrics calls = %d, want exactly 1 for the viewed track", got)
	}
	if method != http.MethodGet {
		t.Errorf("method = %q, want GET", method)
	}
	if !strings.HasSuffix(path, "/us/songs/123/syllable-lyrics") {
		t.Errorf("path = %q, want suffix /us/songs/123/syllable-lyrics", path)
	}
	if strings.Contains(path, "789") {
		t.Errorf("path %q mentions the queued recording", path)
	}
	if auth != "Bearer test-dev-token" {
		t.Errorf("Authorization header = %q", auth)
	}
	if userToken != "test-user-token" {
		t.Errorf("Music-User-Token header = %q", userToken)
	}
	if origin != "https://music.apple.com" {
		t.Errorf("Origin header = %q", origin)
	}
	if bodyLen != 0 {
		t.Errorf("request body length = %d, want 0 (no title query or audio)", bodyLen)
	}
	if len(doc.Paragraphs) != 1 || !strings.Contains(doc.Paragraphs[0].Text(), "луна") {
		t.Fatalf("doc paragraphs = %+v, want луна", doc.Paragraphs)
	}
}

func TestLyricsResolvesBareLibraryIDToCatalog456(t *testing.T) {
	var lyricsPath string
	var resolveCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/me/library/songs/i.lib123":
			resolveCalls.Add(1)
			writeJSON(t, w, map[string]any{"data": []any{
				songJSONWithCatalog("i.lib123", "456", "Resolved", "Artist", "Album", 60000, ""),
			}})
		case strings.HasSuffix(r.URL.Path, "/syllable-lyrics"):
			lyricsPath = r.URL.Path
			writeLyricsEnvelope(t, w, syntheticLyricsTTML)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	p := newTestProvider(t, srv)
	doc, err := p.Lyrics(context.Background(), provider.Track{ID: "i.lib123", Duration: 60 * time.Second})
	if err != nil {
		t.Fatalf("Lyrics: %v", err)
	}
	if doc == nil {
		t.Fatal("doc = nil, want parsed lyrics")
	}
	if resolveCalls.Load() != 1 {
		t.Errorf("resolve calls = %d, want 1", resolveCalls.Load())
	}
	if lyricsPath != "/catalog/us/songs/456/syllable-lyrics" {
		t.Errorf("lyrics path = %q, want resolved catalog 456", lyricsPath)
	}
}

func TestLyricsSameTitleDifferentLiveIDUses789(t *testing.T) {
	var lyricsPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/me/library/") {
			t.Errorf("numeric CatalogID must not trigger library resolution: %s", r.URL.Path)
		}
		lyricsPath = r.URL.Path
		writeLyricsEnvelope(t, w, syntheticLyricsTTML)
	}))
	defer srv.Close()

	p := newTestProvider(t, srv)
	if _, err := p.Lyrics(context.Background(), provider.Track{
		ID: "i.abc", CatalogID: "789", Title: "Same Title", Duration: 60 * time.Second,
	}); err != nil {
		t.Fatalf("Lyrics: %v", err)
	}
	if !strings.HasSuffix(lyricsPath, "/us/songs/789/syllable-lyrics") {
		t.Errorf("lyrics path = %q, want live ID 789", lyricsPath)
	}
}

func TestLyricsUnmatchedLibraryMakesNoAMPCall(t *testing.T) {
	var lyricsCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/syllable-lyrics") {
			lyricsCalls.Add(1)
		}
		writeJSON(t, w, map[string]any{"data": []any{
			songJSON("i.uploaded", "Uploaded", "Artist", "Album", 60000, ""),
		}})
	}))
	defer srv.Close()

	p := newTestProvider(t, srv)
	doc, err := p.Lyrics(context.Background(), provider.Track{ID: "i.uploaded", Title: "Uploaded", Duration: 60 * time.Second})
	if !errors.Is(err, apple.ErrLyricsMissing) {
		t.Fatalf("Lyrics err = %v, want ErrLyricsMissing", err)
	}
	if errors.Is(err, apple.ErrLyricsInaccessible) || errors.Is(err, apple.ErrLyricsTemporary) {
		t.Errorf("unmatched library err = %v, want only missing", err)
	}
	if doc != nil {
		t.Errorf("doc = %+v, want nil", doc)
	}
	if got := lyricsCalls.Load(); got != 0 {
		t.Errorf("AMP lyrics calls = %d, want 0 for unmatched library item", got)
	}
}

func TestLyricsNoCallWithoutNumericOrLibraryID(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
	}))
	defer srv.Close()

	p := newTestProvider(t, srv)
	_, err := p.Lyrics(context.Background(), provider.Track{
		ID: "pl.playlist", CatalogID: "abc", Title: "Tempting Title To Query", Duration: 60 * time.Second,
	})
	if !errors.Is(err, apple.ErrLyricsMissing) {
		t.Fatalf("Lyrics err = %v, want ErrLyricsMissing", err)
	}
	if got := calls.Load(); got != 0 {
		t.Errorf("calls = %d, want 0 (no title queries)", got)
	}
}

func TestLyricsTypedOutcomesDoNotLeakBodyOrClearTokens(t *testing.T) {
	cases := []struct {
		name   string
		status int
		want   error
	}{
		{"401 inaccessible", http.StatusUnauthorized, apple.ErrLyricsInaccessible},
		{"403 inaccessible", http.StatusForbidden, apple.ErrLyricsInaccessible},
		{"404 missing", http.StatusNotFound, apple.ErrLyricsMissing},
		{"429 temporary", http.StatusTooManyRequests, apple.ErrLyricsTemporary},
		{"503 temporary", http.StatusServiceUnavailable, apple.ErrLyricsTemporary},
		{"400 inaccessible", http.StatusBadRequest, apple.ErrLyricsInaccessible},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(`{"errors":[{"title":"Bearer dev-XSECRETX user-XSECRETX"}]}`))
			}))
			defer srv.Close()

			cfg := &config.Config{ //nolint:gosec // G101: dummy test credentials
				AppleDeveloperToken: "dev-XSECRETX",
				AppleUserToken:      "user-XSECRETX",
				StoreFront:          "us",
			}
			p := apple.New(cfg)
			p.SetBaseURL(srv.URL)

			doc, err := p.Lyrics(context.Background(), provider.Track{ID: "i.abc", CatalogID: "123", Duration: 60 * time.Second})
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			for _, other := range []error{apple.ErrLyricsMissing, apple.ErrLyricsInaccessible, apple.ErrLyricsTemporary} {
				if other != tc.want && errors.Is(err, other) {
					t.Errorf("err %v also matches %v", err, other)
				}
			}
			if doc != nil {
				t.Errorf("doc = %+v, want nil", doc)
			}
			if err != nil && (strings.Contains(err.Error(), "XSECRETX") || strings.Contains(err.Error(), "dev-") || strings.Contains(err.Error(), "user-")) {
				t.Errorf("error leaks body or credentials: %v", err)
			}
			if cfg.AppleDeveloperToken != "dev-XSECRETX" || cfg.AppleUserToken != "user-XSECRETX" {
				t.Errorf("tokens were cleared on an AMP-only failure: %q / %q", cfg.AppleDeveloperToken, cfg.AppleUserToken)
			}
		})
	}
}

func TestLyricsRedirectIsNotFollowed(t *testing.T) {
	var forwarded atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		forwarded.Add(1)
		writeLyricsEnvelope(t, w, syntheticLyricsTTML)
	}))
	defer target.Close()

	var firstHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		firstHits.Add(1)
		http.Redirect(w, r, target.URL+"/syllable-lyrics", http.StatusFound)
	}))
	defer srv.Close()

	p := newTestProvider(t, srv)
	doc, err := p.Lyrics(context.Background(), provider.Track{ID: "i.abc", CatalogID: "123", Duration: 60 * time.Second})
	if !errors.Is(err, apple.ErrLyricsInaccessible) {
		t.Fatalf("err = %v, want ErrLyricsInaccessible for a rejected redirect", err)
	}
	if doc != nil {
		t.Errorf("doc = %+v, want nil", doc)
	}
	if got := forwarded.Load(); got != 0 {
		t.Errorf("forwarded requests = %d, want 0", got)
	}
	if got := firstHits.Load(); got != 1 {
		t.Errorf("first endpoint hits = %d, want 1", got)
	}
}

func TestLyricsOversizedResponseIsTemporary(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("a", (2<<20)+1)))
	}))
	defer srv.Close()

	p := newTestProvider(t, srv)
	doc, err := p.Lyrics(context.Background(), provider.Track{ID: "i.abc", CatalogID: "123", Duration: 60 * time.Second})
	if !errors.Is(err, apple.ErrLyricsTemporary) {
		t.Fatalf("err = %v, want ErrLyricsTemporary", err)
	}
	if doc != nil {
		t.Errorf("doc = %+v, want nil (nothing persisted from oversized body)", doc)
	}
}

func TestLyricsMalformedTTMLIsMissingWithoutRawMarkup(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeLyricsEnvelope(t, w, "<<<not xml SECRET-MARKUP")
	}))
	defer srv.Close()

	p := newTestProvider(t, srv)
	doc, err := p.Lyrics(context.Background(), provider.Track{ID: "i.abc", CatalogID: "123", Duration: 60 * time.Second})
	if !errors.Is(err, apple.ErrLyricsMissing) {
		t.Fatalf("err = %v, want ErrLyricsMissing", err)
	}
	if doc != nil {
		t.Errorf("doc = %+v, want nil", doc)
	}
	if err != nil && strings.Contains(err.Error(), "SECRET-MARKUP") {
		t.Errorf("error leaks raw markup: %v", err)
	}
}

func TestLyricsSlowResponseTimesOutAsTemporary(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(300 * time.Millisecond)
		writeLyricsEnvelope(t, w, syntheticLyricsTTML)
	}))
	defer srv.Close()

	p := newTestProvider(t, srv)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, err := p.Lyrics(ctx, provider.Track{ID: "i.abc", CatalogID: "123", Duration: 60 * time.Second})
	if !errors.Is(err, apple.ErrLyricsTemporary) {
		t.Fatalf("err = %v, want ErrLyricsTemporary", err)
	}
}

func TestLyricsPrerequisiteRedirectDoesNotForwardToken(t *testing.T) {
	cases := []struct {
		name    string
		trackID string
		storeFr string
	}{
		{"bare library id resolves before AMP", "i.dummy", "us"},
		{"numeric id without cached storefront", "123", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var forwarded atomic.Int32
			var forwardedToken atomic.Value
			target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				forwarded.Add(1)
				forwardedToken.Store(r.Header.Get("Music-User-Token"))
				writeLyricsEnvelope(t, w, syntheticLyricsTTML)
			}))
			defer target.Close()

			var firstHits atomic.Int32
			var ampCalls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				firstHits.Add(1)
				if strings.HasSuffix(r.URL.Path, "/syllable-lyrics") {
					ampCalls.Add(1)
				}
				http.Redirect(w, r, target.URL+"/syllable-lyrics", http.StatusFound)
			}))
			defer srv.Close()

			var p *apple.AppleProvider
			if tc.storeFr != "" {
				p = newTestProvider(t, srv)
			} else {
				cfg := &config.Config{ //nolint:gosec // G101: dummy test credentials
					AppleDeveloperToken: "dev-dummy",
					AppleUserToken:      "user-dummy",
				}
				p = apple.New(cfg)
				p.SetBaseURL(srv.URL)
			}
			doc, err := p.Lyrics(context.Background(), provider.Track{ID: tc.trackID, Duration: 60 * time.Second})
			if !errors.Is(err, apple.ErrLyricsInaccessible) {
				t.Fatalf("err = %v, want ErrLyricsInaccessible for a rejected prerequisite redirect", err)
			}
			if doc != nil {
				t.Errorf("doc = %+v, want nil", doc)
			}
			if got := forwarded.Load(); got != 0 {
				t.Errorf("cross-origin forwarded requests = %d, want 0 (user token must not follow a prerequisite redirect)", got)
			}
			if tok, _ := forwardedToken.Load().(string); tok != "" {
				t.Errorf("forwarded Music-User-Token = %q, want none", tok)
			}
			if got := firstHits.Load(); got != 1 {
				t.Errorf("prerequisite hits = %d, want exactly 1 with no follow-up", got)
			}
			if got := ampCalls.Load(); got != 0 {
				t.Errorf("AMP lyrics calls = %d, want 0 after a refused prerequisite redirect", got)
			}
		})
	}
}

func TestLyricsPrerequisiteErrorsAreTypedWithoutAMPCall(t *testing.T) {
	cases := []struct {
		name   string
		status int
		want   error
	}{
		{"404 missing", http.StatusNotFound, apple.ErrLyricsMissing},
		{"401 inaccessible", http.StatusUnauthorized, apple.ErrLyricsInaccessible},
		{"503 temporary", http.StatusServiceUnavailable, apple.ErrLyricsTemporary},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var ampCalls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/syllable-lyrics") {
					ampCalls.Add(1)
					writeLyricsEnvelope(t, w, syntheticLyricsTTML)
					return
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(`{"errors":[{"title":"user-dummy-secret"}]}`))
			}))
			defer srv.Close()

			p := newTestProvider(t, srv)
			doc, err := p.Lyrics(context.Background(), provider.Track{ID: "i.dummy", Duration: 60 * time.Second})
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			for _, other := range []error{apple.ErrLyricsMissing, apple.ErrLyricsInaccessible, apple.ErrLyricsTemporary} {
				if other != tc.want && errors.Is(err, other) {
					t.Errorf("err %v also matches %v", err, other)
				}
			}
			if doc != nil {
				t.Errorf("doc = %+v, want nil", doc)
			}
			if got := ampCalls.Load(); got != 0 {
				t.Errorf("AMP lyrics calls = %d, want 0 after failed prerequisite lookup", got)
			}
			if err != nil && strings.Contains(err.Error(), "secret") {
				t.Errorf("error leaks prerequisite body: %v", err)
			}
		})
	}
}

func TestLyricsConcurrentStorefrontWithCatalogTracks(t *testing.T) {
	arrived := make(chan struct{}, 4)
	release := make(chan struct{})
	var storefrontCalls, catalogCalls, lyricsCalls atomic.Int32
	var lyricsPath atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/me/storefront":
			storefrontCalls.Add(1)
			arrived <- struct{}{}
			<-release
			writeJSON(t, w, map[string]any{"data": []any{map[string]any{"id": "us"}}})
		case strings.HasSuffix(r.URL.Path, "/syllable-lyrics"):
			lyricsCalls.Add(1)
			lyricsPath.Store(r.URL.Path)
			writeLyricsEnvelope(t, w, syntheticLyricsTTML)
		case strings.HasPrefix(r.URL.Path, "/catalog/us/songs"):
			catalogCalls.Add(1)
			writeJSON(t, w, map[string]any{"data": []any{songJSON("123", "Song", "Artist", "Album", 60000, "")}})
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	go func() {
		for range 2 {
			select {
			case <-arrived:
			case <-time.After(5 * time.Second):
				close(release)
				return
			}
		}
		close(release)
	}()

	cfg := &config.Config{ //nolint:gosec // G101: dummy test credentials
		AppleDeveloperToken: "dev-dummy",
		AppleUserToken:      "user-dummy",
	}
	p := apple.New(cfg)
	p.SetBaseURL(srv.URL)

	var wg sync.WaitGroup
	wg.Add(2)
	var doc *lyrics.Document
	var lyricsErr, catalogErr error
	var tracks []provider.Track
	go func() {
		defer wg.Done()
		doc, lyricsErr = p.Lyrics(context.Background(), provider.Track{
			ID: "123", CatalogID: "123", Duration: 60 * time.Second,
		})
	}()
	go func() {
		defer wg.Done()
		tracks, catalogErr = p.GetCatalogTracks(context.Background(), []string{"123"})
	}()
	wg.Wait()

	if lyricsErr != nil {
		t.Fatalf("Lyrics: %v", lyricsErr)
	}
	if catalogErr != nil {
		t.Fatalf("GetCatalogTracks: %v", catalogErr)
	}
	if doc == nil || len(doc.Paragraphs) != 1 || !strings.Contains(doc.Paragraphs[0].Text(), "луна") {
		t.Fatalf("doc paragraphs = %+v, want луна", doc)
	}
	if len(tracks) != 1 || tracks[0].ID != "123" {
		t.Fatalf("tracks = %+v, want the single catalog track 123", tracks)
	}
	if got := storefrontCalls.Load(); got != 2 {
		t.Errorf("storefront calls = %d, want 2 independent fetches held at the barrier", got)
	}
	if got := catalogCalls.Load(); got != 1 {
		t.Errorf("catalog calls = %d, want 1", got)
	}
	if got := lyricsCalls.Load(); got != 1 {
		t.Errorf("lyrics calls = %d, want 1", got)
	}
	path, _ := lyricsPath.Load().(string)
	if path != "/catalog/us/songs/123/syllable-lyrics" {
		t.Errorf("lyrics path = %q, want /catalog/us/songs/123/syllable-lyrics", path)
	}
}
