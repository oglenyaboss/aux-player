package art

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// A6: the traced fetch names the source: the network on the first answer and
// the disk on the repeat, while the server sees the URL once.
func TestCacheFetchTracedSources(t *testing.T) {
	srv, hits := coverServer(t, png300(t))
	dir := t.TempDir()
	c := NewCache(dir, 1<<20)
	url := srv.URL + "/a.jpg?token=SECRET"

	_, src, err := c.FetchTraced(t.Context(), srv.Client(), url, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if src != SourceNetwork {
		t.Fatalf("first source = %s, want network", src)
	}
	if _, src, err = c.FetchTraced(t.Context(), srv.Client(), url, 1<<20); err != nil {
		t.Fatal(err)
	}
	if src != SourceDisk {
		t.Fatalf("repeat source = %s, want disk", src)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("server hits = %d, want 1", got)
	}
}

// A7: bytes that do not decode never land in the cache, so a later valid answer
// for the same URL recovers instead of replaying the corruption from disk.
func TestCacheFetchDoesNotStoreInvalidBytes(t *testing.T) {
	var valid atomic.Bool
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		if valid.Load() {
			_, _ = w.Write(png300(t))
			return
		}
		_, _ = w.Write([]byte("not an image"))
	}))
	t.Cleanup(srv.Close)

	dir := t.TempDir()
	c := NewCache(dir, 1<<20)
	url := srv.URL + "/a.jpg"
	if _, src, err := c.FetchTraced(t.Context(), srv.Client(), url, 1<<20); err == nil {
		t.Fatal("corrupt answer = nil error, want a decode error")
	} else if src != SourceNetwork {
		t.Fatalf("corrupt answer source = %s, want network", src)
	} else if got := FailureClass(err); got != "decode" {
		t.Fatalf("corrupt answer class = %q, want decode", got)
	}
	if _, err := os.ReadDir(dir); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("the cache holds %d files after corrupt bytes, want none", len(entries))
	}

	valid.Store(true)
	img, src, err := c.FetchTraced(t.Context(), srv.Client(), url, 1<<20)
	if err != nil {
		t.Fatalf("valid answer after corruption: %v", err)
	}
	if src != SourceNetwork || img.Bounds().Dx() != 300 {
		t.Fatalf("valid answer = source %s, bounds %v, want network and 300×300", src, img.Bounds())
	}
	if got := hits.Load(); got != 2 {
		t.Fatalf("server hits = %d, want 2: the corrupt answer must not satisfy the retry", got)
	}
	if _, src, err = c.FetchTraced(t.Context(), srv.Client(), url, 1<<20); err != nil || src != SourceDisk {
		t.Fatalf("repeat after recovery = source %s, err %v, want disk and no error", src, err)
	}
}

// A8: the failure class carries the HTTP status or a small kind, never the URL,
// its query or a token.
func TestFailureClassIsSafe(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	c := NewCache(t.TempDir(), 1<<20)
	url := srv.URL + "/a.jpg?token=SECRET"

	_, _, err := c.FetchTraced(t.Context(), srv.Client(), url, 1<<20)
	if err == nil {
		t.Fatal("404 = nil error")
	}
	if got := FailureClass(err); got != "status 404" {
		t.Fatalf("FailureClass = %q, want status 404", got)
	}
	for _, leak := range []string{"http", "SECRET", "/a.jpg"} {
		if strings.Contains(FailureClass(err), leak) {
			t.Fatalf("FailureClass = %q leaks %q", FailureClass(err), leak)
		}
	}

	block := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	t.Cleanup(block.Close)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	_, _, err = c.FetchTraced(ctx, block.Client(), block.URL+"/a.jpg?token=SECRET", 1<<20)
	if err == nil {
		t.Fatal("timeout = nil error")
	}
	if got := FailureClass(err); got != "timeout" {
		t.Fatalf("FailureClass on timeout = %q, want timeout", got)
	}

	_, _, err = c.FetchTraced(t.Context(), srv.Client(), "", 1<<20)
	if got := FailureClass(err); got != "invalid" {
		t.Fatalf("FailureClass on empty URL = %q, want invalid", got)
	}

	big := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("12345678"))
	}))
	t.Cleanup(big.Close)
	_, _, err = c.FetchTraced(t.Context(), big.Client(), big.URL+"/big.jpg", 4)
	if got := FailureClass(err); got != "too large" {
		t.Fatalf("FailureClass on oversize = %q, want too large", got)
	}
}

func TestSourceString(t *testing.T) {
	for src, want := range map[Source]string{
		SourceNone:    "none",
		SourceBypass:  "bypass",
		SourceDisk:    "disk",
		SourceNetwork: "network",
	} {
		if got := src.String(); got != want {
			t.Errorf("Source(%d).String() = %q, want %q", src, got, want)
		}
	}
}
