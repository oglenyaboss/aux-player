//go:build linux && cgo

package gst

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"net/http"
	"os/exec"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

type rollingTrack struct {
	AutoMixInput
	aac        aacFixture
	native     []byte
	first, cut int
	requests   atomic.Int32
	opened     chan time.Duration
	decision   chan func() bool
	finished   chan bool
}

func newRollingTrack(t *testing.T, r *sinkRun, mux *http.ServeMux, url string, id uint64, rate, first, resume, cut int) *rollingTrack {
	t.Helper()
	path := fmt.Sprintf("/track/%d", id)
	uri := url + path + "?automix_a=" + strconv.FormatUint(id, 10)
	if first != 0 {
		uri += "&automix_r=" + strconv.FormatUint(id, 10)
	}
	a := encodedTone(t, rate, 66, float64(330+id*3))
	native := ffmpeg(t, a.wire, exec.CommandContext(t.Context(), "ffmpeg", "-nostdin", "-loglevel", "error", "-f", "aac", "-i", "pipe:0", "-f", "f32le", "pipe:1"))
	s := &rollingTrack{
		AutoMixInput: AutoMixInput{id, AutoMixTail{uri, rate, int64(primingFrames + resume - first*1024), int64(resume)}},
		aac:          a, native: native, first: first, cut: cut,
		opened: make(chan time.Duration, 2), decision: make(chan func() bool, 1), finished: make(chan bool, 1),
	}
	mux.HandleFunc(path, func(w http.ResponseWriter, req *http.Request) {
		if s.requests.Add(1) != 1 || "http://"+req.Host+req.URL.RequestURI() != uri || req.Header.Get("Range") != "" {
			http.Error(w, "unexpected open", http.StatusConflict)
			return
		}
		pos, ok := r.AutoMixReadAhead(id)
		if !ok {
			pos = -1
		}
		s.opened <- pos
		data := a.wire[a.offsets[first]:]
		if cut == 0 {
			body("audio/aac", data)(w, req)
			s.finished <- false
			return
		}
		w.Header().Set("Content-Type", "audio/aac")
		end := a.offsets[cut] - a.offsets[first]
		_, _ = w.Write(data[:end])
		w.(http.Flusher).Flush()
		select {
		case f := <-s.decision:
			short := f != nil && f()
			if !short {
				_, _ = w.Write(data[end:])
			}
			s.finished <- short
		case <-req.Context().Done():
		case <-t.Context().Done():
		}
	})
	return s
}

func takeRolling[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(4 * time.Second):
		t.Fatal("rolling input timed out")
		var zero T
		return zero
	}
}

func (s *rollingTrack) finish(t *testing.T, stage func() bool, shorten bool) {
	t.Helper()
	s.decision <- stage
	if got := takeRolling(t, s.finished); got != shorten {
		t.Fatalf("input %d shortened=%t want %t", s.Generation, got, shorten)
	}
}

func (s *rollingTrack) pendingOpen(t *testing.T) {
	t.Helper()
	if pos := takeRolling(t, s.opened); pos != 0 {
		t.Fatalf("input %d first GET clock %v, want (0,true)", s.Generation, pos)
	}
}

type rollingPhase struct {
	rate   int
	format string
	pcm    []byte
}

func (s *rollingTrack) phase(shortened bool) rollingPhase {
	end := len(s.native) / 8
	if shortened {
		end = s.cut * 1024
	}
	start := s.first*1024 + int(s.TrimFrames)
	return rollingPhase{s.Rate, "F32LE", s.native[start*8 : end*8]}
}

func (s *rollingTrack) bridge(mux *http.ServeMux, url string) (string, rollingPhase) {
	path := fmt.Sprintf("/bridge/%d", s.Generation)
	start := s.cut * 1024 * 4
	pcm := append(bytes.Clone(s.aac.reference[start:start+67*4]), tone(s.Rate, s.Rate/9, 550)...)
	mux.HandleFunc(path, body("audio/wav", fixtureWAV(s.Rate, pcm)))
	converted := make([]byte, len(pcm)*2)
	for i := range len(pcm) / 2 {
		binary.LittleEndian.PutUint32(converted[4*i:], math.Float32bits(float32(s16(pcm[2*i:]))/32768))
	}
	return url + path, rollingPhase{s.Rate, "F32LE", converted}
}

func verifyRollingPCM(t *testing.T, streams []recording, phases []rollingPhase) {
	t.Helper()
	if len(streams) != len(phases) {
		t.Fatalf("%d recorded inputs, want %d", len(streams), len(phases))
	}
	var rate int
	var anchor, frames, end int64
	for n, p := range phases {
		if rate != p.rate {
			rate, anchor, frames = p.rate, end, 0
		}
		s := streams[n]
		if len(s.buffers) == 0 || !bytes.Equal(s.pcm, p.pcm) {
			t.Fatalf("input %d: %s reference mismatch (%d/%d bytes)", n, p.format, len(s.pcm), len(p.pcm))
		}
		base := end
		for _, h := range s.buffers {
			before := end
			frames += int64(h.size / h.bpf)
			end = anchor + frames*1e9/int64(rate)
			if h.format != p.format || h.rate != rate || h.size%h.bpf != 0 || h.start != 0 || h.base != base || h.base+h.pts != before || before+h.dur != end {
				t.Fatalf("input %d clock %+v want [%d,%d), base %d", n, h, before, end, base)
			}
		}
		t.Logf("input %d: exact %d frames @ %d Hz, [%d,%d) ns", n, len(s.pcm)/s.buffers[0].bpf, rate, base, end)
	}
}

type rollingMark struct {
	AutoMixBoundary
	at int64
}

func (m rollingMark) verify(t *testing.T, r *sinkRun, h handoff, parent uint64, role AutoMixRole, source int64) {
	t.Helper()
	posts := r.posts(t, parent, role)
	if want := (AutoMixBoundary{parent, role, source, time.Duration(h.base)}); m.AutoMixBoundary != want || len(posts) != 1 || posts[0] < h.at || posts[0] > m.at {
		t.Fatalf("boundary %+v vs %+v; handoff %d, posts %v", m, want, h.at, posts)
	}
	t.Logf("generation %d role %d: source %d @ %d ns, post %d us after first PCM", parent, role, source, h.base, posts[0]-h.at)
}

func TestAutoMixRollingAdmissionTransport(t *testing.T) {
	for _, cfg := range []struct{ name, ranks string }{{"system", ""}, {"embedded", "souphttpsrc:0,curlhttpsrc:0,neonhttpsrc:0"}} {
		t.Run(cfg.name, func(t *testing.T) {
			if !inPluginEnvironment(t, cfg.ranks) {
				return
			}
			for _, op := range []string{"stop", "seek", "replace", "destroy"} {
				t.Run(op, func(t *testing.T) {
					mux := http.NewServeMux()
					url := serve(t, mux)
					r := newRun(t)
					a := newRollingTrack(t, r, mux, url, 1, 48000, 0, 0, 54)
					b := newRollingTrack(t, r, mux, url, 200, 48000, 1, 3072, 0)
					var marks atomic.Int32
					r.OnAutoMixBoundary(func(AutoMixBoundary) { marks.Add(1) })
					if !r.PlayAutoMixA(a.URI, 1) {
						t.Fatal("A not opened")
					}
					a.pendingOpen(t)
					waitClock(t, r, 1)
					if r.PlayAutoMixA(b.URI, 2) {
						t.Fatal("explicit whole-A open accepted a marked remainder")
					}
					for id := uint64(2); id < 200; id += 2 {
						whole := AutoMixInput{id, AutoMixTail{fmt.Sprintf("%s/fallback/%d", url, id), 48000, primingFrames, 0}}
						tail := b.AutoMixInput
						tail.Generation = id + 1
						tail.URI = fmt.Sprintf("%s/tail/%d", url, id)
						if !r.SetNextAutoMixInput(1, whole) || !r.RegisterAutoMixTail(1, tail) || !r.WithdrawAutoMixInput(1, id, url+"/ordinary") || !r.WithdrawAutoMixInput(1, id+1, "") {
							t.Fatalf("registration %d was not reusable", id)
						}
						if _, live := r.AutoMixReadAhead(id + 1); live || r.RegisterAutoMixTail(1, tail) || r.StageAutoMixInput(1, url+"/old", tail) {
							t.Fatalf("retired registration %d still live", id+1)
						}
					}
					bridge, _ := a.bridge(mux, url)
					if !r.RegisterAutoMixTail(1, b.AutoMixInput) {
						t.Fatal("tail not registered")
					}
					a.finish(t, func() bool { return r.StageAutoMixInput(1, bridge, b.AutoMixInput) }, true)
					b.pendingOpen(t)
					takeRolling(t, b.finished)
					if marks.Load() != 0 {
						t.Fatal("expected B admission before bridge presentation")
					}
					switch op {
					case "stop":
						if !r.StopAutoMix(1) {
							t.Fatal("current stop refused")
						}
					case "seek":
						r.Pause()
						r.Seek(0)
					case "replace":
						mux.HandleFunc("/normal", body("audio/aac", b.aac.wire))
						r.PlayURI(url + "/normal")
						r.waitEOS(t)
					case "destroy":
						r.Destroy()
					}
					for _, id := range []uint64{1, b.Generation} {
						if _, ok := r.AutoMixReadAhead(id); ok || r.StopAutoMix(id) || r.RegisterAutoMixTail(id, b.AutoMixInput) || r.StageAutoMixInput(id, bridge, b.AutoMixInput) {
							t.Fatal("retired transport still armed")
						}
					}
					r.Destroy()
					if marks.Load() != 0 {
						t.Fatal("stale callback after transport reset")
					}
				})
			}
		})
	}
}

func TestAutoMixRollingInterruptedSetup(t *testing.T) {
	for _, cfg := range []struct{ name, ranks string }{{"system", ""}, {"embedded", "souphttpsrc:0,curlhttpsrc:0,neonhttpsrc:0"}} {
		t.Run(cfg.name, func(t *testing.T) {
			if !inPluginEnvironment(t, cfg.ranks) {
				return
			}
			mux := http.NewServeMux()
			url := serve(t, mux)
			r := newRun(t)
			started, closed := make(chan struct{}), make(chan struct{})
			mux.HandleFunc("/partial", func(w http.ResponseWriter, req *http.Request) {
				w.Header().Set("Content-Type", "audio/aac")
				_, _ = w.Write([]byte{0xff})
				w.(http.Flusher).Flush()
				close(started)
				select {
				case <-req.Context().Done():
				case <-t.Context().Done():
				}
				close(closed)
			})
			if !r.PlayAutoMixA(url+"/partial", 1) {
				t.Fatal("partial source not opened")
			}
			takeRolling(t, started)
			time.Sleep(50 * time.Millisecond)
			if !r.StopAutoMix(1) {
				t.Fatal("unpresented source did not retire")
			}
			takeRolling(t, closed)
			if _, live := r.AutoMixReadAhead(1); live || len(r.starts) != 0 {
				t.Fatal("partial source was promoted")
			}
		})
	}
}

func TestAutoMixSeekOrdinarySuccessor(t *testing.T) {
	mux := http.NewServeMux()
	url := serve(t, mux)
	r := newRun(t)
	a := encodedTone(t, 48000, 67, 330)
	gate := gateAAC(a.wire, a.offsets[50])
	defer gate.release()
	mux.HandleFunc("/a", gate.handler)
	mux.HandleFunc("/b", body("audio/aac", a.wire))
	if !r.PlayAutoMixA(url+"/a", 1) {
		t.Fatal("A not opened")
	}
	waitClock(t, r, 1)
	r.Seek(0)
	r.SetNextURI(url + "/b")
	gate.release()
	r.waitEOS(t)
	if uri := takeRolling(t, r.starts); uri != url+"/b" {
		t.Fatalf("ordinary successor after seek: %q", uri)
	}
	s := r.recordings(t)
	if len(s) < 2 || len(s[len(s)-1].pcm) == 0 {
		t.Fatal("ordinary successor after seek had no PCM")
	}
}

func TestAutoMixRollingShortChild(t *testing.T) {
	const rate = 48000
	mux := http.NewServeMux()
	url := serve(t, mux)
	r := newRun(t)
	a := newRollingTrack(t, r, mux, url, 1, rate, 0, 0, 50)
	b := newRollingTrack(t, r, mux, url, 2, rate, 62, 67*1024-primingFrames-73, 0)
	bridge, wav := a.bridge(mux, url)
	marks := make(chan rollingMark, 3)
	destroyed := make(chan struct{})
	r.OnAutoMixBoundary(func(e AutoMixBoundary) {
		marks <- rollingMark{e, time.Now().UnixMicro()}
		if e.Role == AutoMixB {
			r.Destroy()
			close(destroyed)
		}
	})
	if !r.PlayAutoMixA(a.URI, 1) || !r.RegisterAutoMixTail(1, b.AutoMixInput) {
		t.Fatal("no short child")
	}
	a.pendingOpen(t)
	waitClock(t, r, 1)
	a.finish(t, func() bool { return r.StageAutoMixInput(1, bridge, b.AutoMixInput) }, true)
	b.pendingOpen(t)
	takeRolling(t, destroyed)
	s := r.recordings(t)
	verifyRollingPCM(t, s, []rollingPhase{a.phase(true), wav, b.phase(false)})
	takeRolling(t, marks).verify(t, r, s[1].buffers[0], 1, AutoMixBridge, int64(a.cut*1024-primingFrames))
	takeRolling(t, marks).verify(t, r, s[2].buffers[0], 1, AutoMixB, b.SourceFrame)
	if _, live := r.AutoMixReadAhead(2); live || b.requests.Load() != 1 || len(marks)+len(r.starts) != 0 {
		t.Fatal("short child survived reentrant destroy")
	}
}

func TestAutoMixRollingWhole(t *testing.T) {
	for _, rate := range []int{44100, 48000} {
		t.Run(strconv.Itoa(rate), func(t *testing.T) {
			mux := http.NewServeMux()
			url := serve(t, mux)
			r := newRun(t)
			a := newRollingTrack(t, r, mux, url, 1, 44100, 0, 0, 50)
			b := newRollingTrack(t, r, mux, url, 2, rate, 0, 0, 55)
			c := newRollingTrack(t, r, mux, url, 4, rate, 2, 5001, 0)
			unused := AutoMixInput{3, AutoMixTail{url + "/unused?automix_r=b", 44100, tailTrim, resumeFrame}}
			marks := make(chan rollingMark, 4)
			r.OnAutoMixBoundary(func(e AutoMixBoundary) { marks <- rollingMark{e, time.Now().UnixMicro()} })
			if !r.PlayAutoMixA(a.URI, a.Generation) || !r.SetNextAutoMixInput(a.Generation, b.AutoMixInput) || !r.RegisterAutoMixTail(a.Generation, unused) {
				t.Fatal("whole fallback not armed")
			}
			a.pendingOpen(t)
			a.finish(t, nil, false)
			b.pendingOpen(t)
			if _, ok := r.AutoMixReadAhead(unused.Generation); ok || r.WithdrawAutoMixInput(a.Generation, b.Generation, url+"/late") || r.StageAutoMixInput(a.Generation, url+"/late", unused) {
				t.Fatal("dispatched ordinary B was replaceable")
			}
			if uri := takeRolling(t, r.starts); uri != b.URI || len(marks) != 0 {
				t.Fatal("ordinary B did not have one ordinary start")
			}
			bridge, wav := b.bridge(mux, url)
			if !r.RegisterAutoMixTail(b.Generation, c.AutoMixInput) {
				t.Fatal("whole input did not become the outgoing owner")
			}
			b.finish(t, func() bool { return r.StageAutoMixInput(b.Generation, bridge, c.AutoMixInput) }, true)
			c.pendingOpen(t)
			r.waitEOS(t)
			s := r.recordings(t)
			verifyRollingPCM(t, s, []rollingPhase{a.phase(false), b.phase(true), wav, c.phase(false)})
			takeRolling(t, marks).verify(t, r, s[2].buffers[0], b.Generation, AutoMixBridge, int64(b.cut*1024-primingFrames))
			takeRolling(t, marks).verify(t, r, s[3].buffers[0], b.Generation, AutoMixB, c.SourceFrame)
			if len(r.starts)+len(marks) != 0 || a.requests.Load() != 1 || b.requests.Load() != 1 || c.requests.Load() != 1 {
				t.Fatal("duplicated whole start, callback or GET")
			}
		})
	}
}

func TestAutoMixRollingLateSecondStage(t *testing.T) {
	for _, rate := range []int{44100, 48000} {
		t.Run(strconv.Itoa(rate), func(t *testing.T) {
			mux := http.NewServeMux()
			url := serve(t, mux)
			r := newRun(t)
			a := newRollingTrack(t, r, mux, url, 1, rate, 0, 0, 50)
			b := newRollingTrack(t, r, mux, url, 2, rate, 1, 3072, 55)
			c := newRollingTrack(t, r, mux, url, 3, rate, 0, 0, 0)
			unused := AutoMixInput{4, AutoMixTail{url + "/unopened?automix_r=c", rate, tailTrim, resumeFrame}}
			marks := make(chan rollingMark, 4)
			r.OnAutoMixBoundary(func(e AutoMixBoundary) { marks <- rollingMark{e, time.Now().UnixMicro()} })
			if !r.PlayAutoMixA(a.URI, 1) || !r.RegisterAutoMixTail(1, b.AutoMixInput) {
				t.Fatal("no first pair")
			}
			a.pendingOpen(t)
			waitClock(t, r, 1)
			w, wav := a.bridge(mux, url)
			a.finish(t, func() bool { return r.StageAutoMixInput(1, w, b.AutoMixInput) }, true)
			b.pendingOpen(t)
			m1, m2 := takeRolling(t, marks), takeRolling(t, marks)
			if !r.SetNextAutoMixInput(2, c.AutoMixInput) || !r.RegisterAutoMixTail(2, unused) {
				t.Fatal("no second alternatives")
			}
			b.finish(t, nil, false)
			c.pendingOpen(t)
			if r.StageAutoMixInput(2, url+"/late", unused) {
				t.Fatal("late stage after the fallback GET took the slot")
			}
			r.waitEOS(t)
			s := r.recordings(t)
			verifyRollingPCM(t, s, []rollingPhase{a.phase(true), wav, b.phase(false), c.phase(false)})
			m1.verify(t, r, s[1].buffers[0], 1, AutoMixBridge, int64(a.cut*1024-primingFrames))
			m2.verify(t, r, s[2].buffers[0], 1, AutoMixB, b.SourceFrame)
			if b.requests.Load() != 1 || takeRolling(t, r.starts) != c.URI || len(marks)+len(r.starts) != 0 {
				t.Fatal("late plan changed ordinary continuation")
			}
		})
	}
}

func TestAutoMixRollingExact(t *testing.T) {
	for _, rate := range []int{44100, 48000} {
		t.Run(strconv.Itoa(rate), func(t *testing.T) {
			mux := http.NewServeMux()
			url := serve(t, mux)
			r := newRun(t)
			var tracks []*rollingTrack
			for n, v := range [][3]int{{0, 0, 50}, {1, 3072, 55}, {2, 5001, 60}, {1, 4001, 52}, {2, 5151, 0}} {
				tracks = append(tracks, newRollingTrack(t, r, mux, url, uint64(17+12*n), rate, v[0], v[1], v[2]))
			}
			marks := make(chan rollingMark, 10)
			stall := make(chan struct{})
			defer close(stall)
			resume := make(chan struct{}, 1)
			r.OnAutoMixBoundary(func(b AutoMixBoundary) {
				marks <- rollingMark{b, time.Now().UnixMicro()}
				if b.Generation == tracks[0].Generation && b.Role == AutoMixBridge {
					select {
					case <-resume:
					case <-stall:
					}
				}
			})
			a := tracks[0]
			if !r.PlayAutoMixA(a.URI, a.Generation) {
				t.Fatal("A not opened")
			}
			a.pendingOpen(t)
			waitClock(t, r, a.Generation)
			var got []rollingMark
			var phases []rollingPhase
			for n, parent := range tracks[:len(tracks)-1] {
				child := tracks[n+1]
				w, wav := parent.bridge(mux, url)
				whole := AutoMixInput{child.Generation - 1, AutoMixTail{url + fmt.Sprintf("/unused/%d", n), rate, primingFrames, 0}}
				if !r.SetNextAutoMixInput(parent.Generation, whole) || !r.RegisterAutoMixTail(parent.Generation, child.AutoMixInput) {
					t.Fatalf("cannot register pair %d", n)
				}
				for _, change := range []func(*AutoMixInput){func(i *AutoMixInput) { i.Generation++ }, func(i *AutoMixInput) { i.URI += "-other" }, func(i *AutoMixInput) { i.TrimFrames++ }, func(i *AutoMixInput) { i.SourceFrame++ }, func(i *AutoMixInput) { i.Rate = 48000 + 44100 - i.Rate }} {
					bad := child.AutoMixInput
					change(&bad)
					if r.StageAutoMixInput(parent.Generation, w, bad) {
						t.Fatalf("pair %d: accepted unregistered coordinates", n)
					}
				}
				if r.StageAutoMix(parent.Generation, w, child.AutoMixTail) {
					t.Fatal("unqualified stage substituted a registered child")
				}
				parent.finish(t, func() bool { return r.StageAutoMixInput(parent.Generation, w, child.AutoMixInput) }, true)
				if _, live := r.AutoMixReadAhead(whole.Generation); live || r.WithdrawAutoMixInput(parent.Generation, child.Generation, "") || r.SetNextAutoMixInput(parent.Generation, whole) {
					t.Fatal("commit did not seal the branch choice")
				}
				child.pendingOpen(t)
				got = append(got, takeRolling(t, marks))
				if n == 0 {
					waitClock(t, r, child.Generation)
					r.Pause()
					paused, live := r.AutoMixReadAhead(child.Generation)
					time.Sleep(140 * time.Millisecond)
					if pos, ok := r.AutoMixReadAhead(child.Generation); !ok || !live || pos != paused || pos >= 300*time.Millisecond {
						t.Fatalf("paused child clock %v -> %v before Go callback", paused, pos)
					}
					r.Play()
					time.Sleep(100 * time.Millisecond)
					resume <- struct{}{}
				}
				got = append(got, takeRolling(t, marks))
				if pos, live := r.AutoMixReadAhead(child.Generation); !live || pos > 400*time.Millisecond || (n == 0 && pos < 90*time.Millisecond) {
					t.Fatalf("child clock incorrectly anchored at callback: %v %t", pos, live)
				}
				if _, live := r.AutoMixReadAhead(parent.Generation); live || r.StopAutoMix(parent.Generation) || r.StageAutoMixInput(parent.Generation, w, child.AutoMixInput) || r.RegisterAutoMixTail(parent.Generation, child.AutoMixInput) {
					t.Fatalf("input %d was not retired", parent.Generation)
				}
				if n == 0 && !r.replayFirstGroup() {
					t.Fatal("could not replay A's retired group and phase")
				}
				phases = append(phases, parent.phase(true), wav)
			}
			r.waitEOS(t)
			if len(marks)+len(r.starts) != 0 {
				t.Fatal("extra starts or phases")
			}
			phases = append(phases, tracks[len(tracks)-1].phase(false))
			s := r.recordings(t)
			verifyRollingPCM(t, s, phases)
			for n, track := range tracks {
				if track.requests.Load() != 1 || !slices.Equal(r.parsers(t, track.URI), []string{"auxaacparse"}) {
					t.Fatalf("input %d reopened or wrong decoder input", n)
				}
				if n+1 < len(tracks) {
					got[2*n].verify(t, r, s[2*n+1].buffers[0], track.Generation, AutoMixBridge, int64(track.cut*1024-primingFrames))
					got[2*n+1].verify(t, r, s[2*n+2].buffers[0], track.Generation, AutoMixB, tracks[n+1].SourceFrame)
				}
			}
		})
	}
}
