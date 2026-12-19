//go:build linux && cgo

package gst

import (
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func stalledADTS(data []byte, cut int, requests *atomic.Int64) (http.HandlerFunc, func(), <-chan struct{}) {
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	var once sync.Once
	return func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "audio/aac")
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		_, _ = w.Write(data[:cut])
		w.(http.Flusher).Flush()
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-release:
			_, _ = w.Write(data[cut:])
		case <-r.Context().Done():
		}
	}, func() { once.Do(func() { close(release) }) }, started
}

func TestLoopbackStreamURI(t *testing.T) {
	cases := []struct {
		name string
		uri  string
		want bool
	}{
		{"loopback stream", "http://127.0.0.1:41234/stream/abc/tok.aac", true},
		{"loopback stream query", "http://127.0.0.1:41234/stream/abc/tok.aac?start_seg=3", true},
		{"port one", "http://127.0.0.1:1/stream/x", true},
		{"port max", "http://127.0.0.1:65535/stream/x", true},
		{"no port", "http://127.0.0.1/stream/x", false},
		{"port zero", "http://127.0.0.1:0/stream/x", false},
		{"port too large", "http://127.0.0.1:65536/stream/x", false},
		{"port not numeric", "http://127.0.0.1:abc/stream/x", false},
		{"port suffix junk", "http://127.0.0.1:41234abc/stream/x", false},
		{"userinfo spoof", "http://127.0.0.1:41234@127.0.0.1/stream/x", false},
		{"host suffix spoof", "http://127.0.0.1.evil.example:41234/stream/x", false},
		{"localhost not loopback ip", "http://localhost:41234/stream/x", false},
		{"https", "https://127.0.0.1:41234/stream/x", false},
		{"other path", "http://127.0.0.1:41234/track.aac", false},
		{"stream without slash", "http://127.0.0.1:41234/stream", false},
		{"stream prefix path", "http://127.0.0.1:41234/streamx/y", false},
		{"empty", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := uriIsLoopbackStream(tc.uri); got != tc.want {
				t.Fatalf("uriIsLoopbackStream(%q) = %v, want %v", tc.uri, got, tc.want)
			}
		})
	}
}

func TestLoopbackPauseSurvivesStallAndResumes(t *testing.T) {
	t.Setenv("AUX_NULL_AUDIO", "1")
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Destroy()

	var requests atomic.Int64
	handler, release, started := stalledADTS(buildTestADTSStream(), 130, &requests)
	defer release()
	mux := http.NewServeMux()
	mux.HandleFunc("/stream/track.aac", handler)
	url := serve(t, mux) + "/stream/track.aac?token=test"

	errCh := make(chan error, 4)
	eosCh := make(chan struct{}, 4)
	p.OnError(func(e error) { errCh <- e })
	p.OnEOS(func() { eosCh <- struct{}{} })

	p.PlayURI(url)
	select {
	case <-started:
	case e := <-errCh:
		t.Fatalf("pipeline error before stall: %v", e)
	case <-time.After(5 * time.Second):
		t.Fatal("server never sent the first chunk")
	}
	time.Sleep(200 * time.Millisecond)
	posAtPause := p.Position()
	p.Pause()

	select {
	case e := <-errCh:
		t.Fatalf("pipeline error %v during paused stall (paused at %v)", e, posAtPause)
	case <-time.After(17 * time.Second):
	}
	t.Logf("survived 17s paused stall, position at pause %v", posAtPause)

	release()
	p.Play()
	select {
	case <-eosCh:
	case e := <-errCh:
		t.Fatalf("pipeline error after stall release: %v", e)
	case <-time.After(10 * time.Second):
		t.Fatal("no EOS after stall release")
	}
	if pos := p.Position(); pos <= posAtPause {
		t.Fatalf("playback did not advance after resume: at pause %v, final %v", posAtPause, pos)
	}
	if n := requests.Load(); n != 1 {
		t.Fatalf("resume made %d HTTP requests, want 1", n)
	}
}
