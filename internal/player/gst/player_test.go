//go:build linux && cgo

package gst

import (
	"bytes"
	"net/http"
	"testing"
	"time"
)

func buildTestADTSStream() []byte {
	frame := []byte{
		0xff, 0xf1, 0x50, 0x80, 0x01, 0xbf, 0xfc,
		0x21, 0x10, 0x04, 0x60, 0x8c, 0x1c,
	}
	return bytes.Repeat(frame, 35)
}

func TestEmbeddedGoodPluginsFallback(t *testing.T) {
	t.Setenv("AUX_NULL_AUDIO", "1")
	if err := EnsureAACDecoder(); err != nil {
		t.Fatalf("EnsureAACDecoder: %v", err)
	}

	// Demote system gst-plugins-good elements (aacparse, souphttpsrc, curlhttpsrc)
	// so playbin3/decodebin3 must use the embedded auxaacparse and auxhttpsrc
	// elements and the built-in 10-band biquad equalizer.
	setElementRank("aacparse", 0)
	setElementRank("souphttpsrc", 0)
	setElementRank("curlhttpsrc", 0)
	setElementRank("equalizer-10bands", 0)
	setElementRank("autoaudiosink", 0)
	t.Cleanup(func() {
		setElementRank("aacparse", 257)
		setElementRank("souphttpsrc", 256)
		setElementRank("curlhttpsrc", 128)
		setElementRank("equalizer-10bands", 0)
		setElementRank("autoaudiosink", 256)
	})

	p, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer p.Destroy()

	adts := buildTestADTSStream()
	first := gateAAC(adts, len(adts)-1)
	defer first.release()
	mux := http.NewServeMux()
	mux.HandleFunc("/track1.aac", first.handler)
	mux.HandleFunc("/track2.aac", body("audio/aac", adts))
	url := serve(t, mux)

	startedCh := make(chan string, 1)
	eosCh := make(chan struct{}, 1)
	errCh := make(chan error, 1)

	p.OnStreamStart(func(u string) {
		select {
		case startedCh <- u:
		default:
		}
	})
	p.OnEOS(func() {
		select {
		case eosCh <- struct{}{}:
		default:
		}
	})
	p.OnError(func(e error) {
		select {
		case errCh <- e:
		default:
		}
	})

	p.SetVolume(0.8)
	p.SetEqualizer([]float64{6, 4, 2, 0, -2, -2, 0, 2, 4, 6})

	u1 := url + "/track1.aac"
	u2 := url + "/track2.aac"
	p.PlayURI(u1)
	p.SetNextURI(u2)
	first.release()

	select {
	case got := <-startedCh:
		if got != u2 {
			t.Fatalf("OnStreamStart URI = %q, want %q", got, u2)
		}
	case e := <-errCh:
		t.Fatalf("pipeline error before gapless transition: %v", e)
	case <-eosCh:
		t.Fatal("received EOS before gapless OnStreamStart")
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for gapless OnStreamStart")
	}

	select {
	case <-eosCh:
	case e := <-errCh:
		t.Fatalf("pipeline error during second track: %v", e)
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for EOS after second track")
	}
}

func TestWithdrawNextURI(t *testing.T) {
	t.Setenv("AUX_NULL_AUDIO", "1")
	p, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer p.Destroy()
	uri := "http://127.0.0.1:9/stream/next/tok.aac"
	p.SetNextURI(uri)
	if !p.WithdrawNextURI(uri) {
		t.Fatal("WithdrawNextURI(staged) = false, want true")
	}
	if !p.WithdrawNextURI(uri) {
		t.Fatal("WithdrawNextURI(absent after withdraw) = false, want true (not taken)")
	}
	if !p.WithdrawNextURI(uri + "-other") {
		t.Fatal("WithdrawNextURI(unstaged URI) = false, want true (not taken)")
	}
	p.SetNextURI(uri)
	if !p.WithdrawNextURI(uri + "-other") {
		t.Fatal("WithdrawNextURI(other URI) = false, want true (not taken)")
	}
	if !p.WithdrawNextURI(uri) {
		t.Fatal("WithdrawNextURI(staged after unrelated withdraw) = false, want true")
	}
}

func TestURIIsWholeTrack(t *testing.T) {
	cases := []struct {
		name string
		uri  string
		want bool
	}{
		{"loopback stream", "http://127.0.0.1:41234/stream/abc/tok.aac", true},
		{"loopback seek segment", "http://127.0.0.1:41234/stream/abc/tok.aac?start_seg=3", false},
		{"local flac", "file:///home/u/Music/a.flac", false},
		{"local m4a", "file:///home/u/Music/a.m4a", false},
		{"empty", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := uriIsWholeTrack(tc.uri); got != tc.want {
				t.Fatalf("uriIsWholeTrack(%q) = %v, want %v", tc.uri, got, tc.want)
			}
		})
	}
}
