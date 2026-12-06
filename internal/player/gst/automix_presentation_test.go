//go:build linux && cgo

package gst

import (
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"
)

func withMixHTTPBackends(t *testing.T, run func(*testing.T)) {
	t.Helper()
	for _, cfg := range []struct{ name, ranks string }{{"system", ""}, {"embedded", "souphttpsrc:0,curlhttpsrc:0,neonhttpsrc:0"}} {
		t.Run(cfg.name, func(t *testing.T) {
			if inPluginEnvironment(t, cfg.ranks) {
				run(t)
			}
		})
	}
}

func commitBoundaryPair(t *testing.T, r *sinkRun, mux *http.ServeMux, url string) *rollingTrack {
	t.Helper()
	a := newRollingTrack(t, r, mux, url, 1, 48000, 0, 0, 54)
	b := AutoMixInput{2, AutoMixTail{url + "/b?automix_r=r", 48000, tailTrim, resumeFrame}}
	bridge, _ := a.bridge(mux, url)
	if !r.PlayAutoMixA(a.URI, 1) || !r.RegisterAutoMixTail(1, b) {
		t.Fatal("could not arm A and B")
	}
	a.pendingOpen(t)
	waitClock(t, r, 1)
	a.finish(t, func() bool { return r.StageAutoMixInput(1, bridge, b) }, true)
	return a
}

func stallAfterFiveAUs(t *testing.T) gatedAAC {
	t.Helper()
	data := ffmpeg(t, nil, exec.CommandContext(t.Context(), "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "anoisesrc=seed=42:duration=1:sample_rate=48000", "-ac", "2", "-c:a", "aac", "-b:a", "256k", "-f", "adts", "pipe:1"))
	var start, end int
	for i := range 6 {
		if len(data)-end < 7 || data[end] != 255 || data[end+1]&0xf6 != 0xf0 {
			t.Fatal("bad fixture ADTS header")
		}
		size := int(data[end+3]&3)<<11 | int(data[end+4])<<3 | int(data[end+5])>>5
		if size < 7 || size > len(data)-end {
			t.Fatal("bad fixture AU length")
		}
		end += size
		if i == 0 {
			start = end
		}
	}
	return gateAAC(data[start:], end-start)
}

func TestAutoMixStalledFirstRetainedBuffer(t *testing.T) {
	withMixHTTPBackends(t, func(t *testing.T) {
		mux := http.NewServeMux()
		url := serve(t, mux)
		r := newRun(t)
		gate := stallAfterFiveAUs(t)
		defer gate.release()
		mux.HandleFunc("/b", gate.handler)
		marks := make(chan rollingMark, 3)
		r.OnAutoMixBoundary(func(e AutoMixBoundary) { marks <- rollingMark{e, time.Now().UnixMicro()} })
		a := commitBoundaryPair(t, r, mux, url)
		deadline := time.Now().Add(2400 * time.Millisecond)
		for {
			rows, err := os.ReadFile(r.events)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(rows), "pcm 3 ") {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("no B handoff during the five-AU stall")
			}
			time.Sleep(10 * time.Millisecond)
		}
		before, armed := r.AutoMixReadAhead(2)
		time.Sleep(400 * time.Millisecond)
		s := r.recordings(t)
		if len(s) != 3 || len(s[2].buffers) != 1 {
			t.Fatal("expected exactly one retained B buffer before release")
		}
		h := s[2].buffers[0]
		if frames := h.size / h.bpf; frames != 5*1024-tailTrim {
			t.Fatalf("first retained B buffer: %d frames", frames)
		}
		posts := r.posts(t, 1, AutoMixB)
		pos, live := r.AutoMixReadAhead(2)
		gate.release()
		r.waitEOS(t)
		takeRolling(t, marks).verify(t, r, s[1].buffers[0], 1, AutoMixBridge, int64(a.cut*1024-primingFrames))
		takeRolling(t, marks).verify(t, r, h, 1, AutoMixB, resumeFrame)
		if len(posts) != 1 || !armed || !live || pos <= before || len(marks) != 0 {
			t.Fatalf("before release: %d native B posts, B clock (%v,%t) → (%v,%t); extra boundaries %d", len(posts), before, armed, pos, live, len(marks))
		}
		if r.StopAutoMix(2) {
			t.Fatal("accepted an owner already retired by EOS")
		}
		t.Logf("first retained %d frames; %d native B post before release, B clock %v → %v", h.size/h.bpf, len(posts), before, pos)
	})
}

func handoffsAfter(t *testing.T, r *sinkRun, at int64) int {
	t.Helper()
	var n int
	for _, s := range r.recordings(t) {
		for _, h := range s.buffers {
			if h.at > at {
				n++
			}
		}
	}
	return n
}

func TestAutoMixFailedOwnerCleanup(t *testing.T) {
	withMixHTTPBackends(t, func(t *testing.T) {
		for _, op := range []string{"owner", "unconditional", "replacement", "promoted-owner"} {
			t.Run(op, func(t *testing.T) {
				mux := http.NewServeMux()
				url := serve(t, mux)
				r := newRun(t)
				failedGET := make(chan string, 1)
				path := "/b"
				owner, stale := uint64(1), uint64(2)
				var tail gatedAAC
				if op == "promoted-owner" {
					path = "/next"
					owner, stale = 2, 1
					b := encodedTone(t, 48000, 66, 770)
					tail = gateAAC(b.wire[b.offsets[1]:], b.offsets[54]-b.offsets[1])
					defer tail.release()
					mux.HandleFunc("/b", tail.handler)
				}
				mux.HandleFunc(path, func(w http.ResponseWriter, req *http.Request) {
					http.Error(w, "Busy", http.StatusServiceUnavailable)
					select {
					case failedGET <- req.UserAgent():
					default:
					}
				})
				a := commitBoundaryPair(t, r, mux, url)
				if tail.release != nil {
					waitClock(t, r, owner)
					r.SetNextURI(url + path)
					tail.release()
				}
				agent := takeRolling(t, failedGET)
				err := takeRolling(t, r.errs)
				if agent == "aux/2.0" {
					if !strings.Contains(err.Error(), "Failed to connect to local audio stream") {
						t.Fatal(err)
					}
				} else if !strings.Contains(err.Error(), "503") && !strings.Contains(err.Error(), "Service Unavailable") {
					t.Fatal(err)
				}
				t.Logf("GET %s failed (503), source %q", path, agent)
				if _, ok := r.AutoMixReadAhead(owner); ok || r.StopAutoMix(stale) {
					t.Fatal("error left a live clock or accepted the wrong owner")
				}
				switch op {
				case "replacement":
					replacement := gateAAC(a.aac.wire, a.aac.offsets[a.cut])
					defer replacement.release()
					mux.HandleFunc("/replacement", replacement.handler)
					if !r.PlayAutoMixA(url+"/replacement", 3) {
						t.Fatal("replacement refused")
					}
					waitClock(t, r, 3)
					if r.StopAutoMix(1) || r.StopAutoMix(2) {
						t.Fatal("failed epoch could stop its replacement")
					}
					now := time.Now().UnixMicro()
					time.Sleep(100 * time.Millisecond)
					if !r.StopAutoMix(3) || handoffsAfter(t, r, now) == 0 {
						t.Fatal("replacement lost ownership or stopped rendering")
					}
					return
				case "owner", "promoted-owner":
					if !r.StopAutoMix(owner) {
						t.Error("failed epoch rejected its owner's stop")
					}
				case "unconditional":
					r.Stop()
				}
				now := time.Now().UnixMicro()
				time.Sleep(400 * time.Millisecond)
				r.Stop()
				if later := handoffsAfter(t, r, now); later != 0 {
					t.Fatalf("%d PCM handoffs in 400ms after stop returned", later)
				}
			})
		}
	})
}

func TestAutoMixInFlightMarker(t *testing.T) {
	withMixHTTPBackends(t, func(t *testing.T) {
		for _, op := range []string{"resume", "seek", "stop", "destroy"} {
			t.Run(op, func(t *testing.T) {
				mux := http.NewServeMux()
				url := serve(t, mux)
				r := newRun(t)
				b := encodedTone(t, 48000, 18, 770)
				mux.HandleFunc("/b", body("audio/aac", b.wire[b.offsets[1]:]))
				barrier := r.holdRecordedStream(3, 0)
				release := sync.OnceFunc(barrier.release)
				defer release()
				marks := make(chan AutoMixBoundary, 3)
				r.OnAutoMixBoundary(func(b AutoMixBoundary) { marks <- b })
				commitBoundaryPair(t, r, mux, url)
				deadline := time.Now().Add(2400 * time.Millisecond)
				for !barrier.blocked() {
					if time.Now().After(deadline) {
						t.Fatal("first retained B buffer never entered the filter output gate")
					}
					time.Sleep(5 * time.Millisecond)
				}
				if m := takeRolling(t, marks); m.Role != AutoMixBridge {
					t.Fatalf("unexpected first boundary %+v", m)
				}
				r.Pause()
				if pos, live := r.AutoMixReadAhead(2); !live || pos != 0 || len(r.posts(t, 1, AutoMixB)) != 0 {
					t.Fatal("B was promoted with its first retained buffer still inside the filter")
				}
				if op == "resume" {
					release()
					time.Sleep(140 * time.Millisecond)
					if pos, live := r.AutoMixReadAhead(2); !live || pos != 0 || len(r.posts(t, 1, AutoMixB)) != 0 {
						t.Fatal("B was promoted during sink preroll")
					}
					r.Play()
					r.waitEOS(t)
					if m := takeRolling(t, marks); m.Role != AutoMixB || len(marks) != 0 {
						t.Fatalf("unexpected resumed boundary %+v", m)
					}
					return
				}
				done := make(chan bool, 1)
				go func() {
					switch op {
					case "seek":
						r.Seek(0)
					case "stop":
						done <- r.StopAutoMix(1)
						return
					case "destroy":
						r.Destroy()
					}
					done <- true
				}()
				deadline = time.Now().Add(2 * time.Second)
				for {
					if _, live := r.AutoMixReadAhead(2); !live {
						break
					}
					if time.Now().After(deadline) {
						t.Fatal("could not retire the in-flight B marker")
					}
					time.Sleep(5 * time.Millisecond)
				}
				release()
				if !takeRolling(t, done) {
					t.Fatal("matching owner could not stop in-flight B")
				}
				r.Destroy()
				if len(r.posts(t, 1, AutoMixB)) != 0 || len(marks) != 0 {
					t.Fatal("retired B was presented")
				}
			})
		}
	})
}
