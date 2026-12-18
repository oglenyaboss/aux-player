//go:build linux && cgo

package gst

import (
	"net/http"
	"sync/atomic"
	"testing"
)

func TestAutoMixReplacementImmediateDestroy(t *testing.T) {
	testReplacementImmediateDestroy(t, false)
}

func TestAutoMixStopRestartImmediateDestroy(t *testing.T) {
	testReplacementImmediateDestroy(t, true)
}

func testReplacementImmediateDestroy(t *testing.T, stop bool) {
	t.Helper()
	for _, cfg := range []struct{ name, ranks string }{{"system", ""}, {"embedded", "souphttpsrc:0,curlhttpsrc:0,neonhttpsrc:0"}} {
		t.Run(cfg.name, func(t *testing.T) {
			if !inPluginEnvironment(t, cfg.ranks) {
				return
			}
			for _, stage := range []string{"finishing", "admitted"} {
				t.Run(stage, func(t *testing.T) {
					mux := http.NewServeMux()
					url := serve(t, mux)
					r := newRun(t)
					a := newRollingTrack(t, r, mux, url, 1, 48000, 0, 0, 54)
					b := newRollingTrack(t, r, mux, url, 2, 48000, 1, 3072, 0)
					bridge, _ := a.bridge(mux, url)
					var marks atomic.Int32
					r.OnAutoMixBoundary(func(AutoMixBoundary) { marks.Add(1) })
					if !r.PlayAutoMixA(a.URI, 1) || !r.RegisterAutoMixTail(1, b.AutoMixInput) {
						t.Fatal("could not arm A and B")
					}
					a.pendingOpen(t)
					waitClock(t, r, 1)
					a.finish(t, func() bool { return r.StageAutoMixInput(1, bridge, b.AutoMixInput) }, true)
					b.pendingOpen(t)
					takeRolling(t, b.finished)
					if _, ok := r.AutoMixReadAhead(1); !ok || marks.Load() != 0 {
						t.Fatal("manual replacement did not start in A")
					}
					full := b
					if stop {
						r.Stop()
						if _, ok := r.AutoMixReadAhead(1); ok {
							t.Fatal("exact session remained active after Stop")
						}
						full = a
					}
					destroyAtOrdinaryFinish(t, r, mux, url, full.aac, stage == "admitted")
					if marks.Load() != 0 || b.requests.Load() != 1 {
						t.Fatal("retired mix started again")
					}
				})
			}
		})
	}
}

func destroyAtOrdinaryFinish(t *testing.T, r *sinkRun, mux *http.ServeMux, url string, track aacFixture, admitted bool) {
	t.Helper()
	full := gateAAC(track.wire, track.offsets[38])
	defer full.release()
	var opens, successors atomic.Int32
	fetched := make(chan struct{}, 4)
	mux.HandleFunc("/full", func(w http.ResponseWriter, req *http.Request) {
		opens.Add(1)
		full.handler(w, req)
	})
	mux.HandleFunc("/next", func(w http.ResponseWriter, req *http.Request) {
		successors.Add(1)
		body("audio/aac", track.wire)(w, req)
		fetched <- struct{}{}
	})
	r.PlayURI(url + "/full")
	r.SetNextURI(url + "/next")
	if admitted {
		full.release()
		takeRolling(t, fetched)
		r.Destroy()
		if opens.Load() != 1 || successors.Load() != 1 {
			t.Fatalf("ordinary GETs: full=%d, successor=%d", opens.Load(), successors.Load())
		}
		return
	}
	gate := r.gateNextFinish()
	if gate == nil {
		t.Fatal("no ordinary source or uridecodebin3")
	}
	defer func() { r.Destroy(); gate.close() }()
	full.release()
	if !gate.waitForFinish() {
		t.Fatal("full track did not reach about-to-finish")
	}
	r.Destroy()
	if !gate.overlappedReset() || opens.Load() != 1 || successors.Load() != 0 || len(r.starts) != 0 {
		t.Fatalf("ordinary finish crossed shutdown: full GETs=%d, successors=%d, starts=%d", opens.Load(), successors.Load(), len(r.starts))
	}
}
