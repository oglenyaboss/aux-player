//go:build linux && cgo

package gst

import (
	"context"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestAutoMixMiss(t *testing.T) {
	for _, rate := range []int{44100, 48000, 32000} {
		t.Run(strconv.Itoa(rate), func(t *testing.T) {
			a := encodedTone(t, rate, 45, 330)
			b := encodedTone(t, 44100, 18, 770)
			mux := http.NewServeMux()
			url := serve(t, mux)
			r := newRun(t)
			gate := gateAAC(a.wire, a.offsets[38])
			defer gate.release()
			mux.HandleFunc("/a", gate.handler)
			mux.HandleFunc("/b", body("audio/aac", b.wire))
			var marks atomic.Int32
			r.OnAutoMixBoundary(func(AutoMixBoundary) { marks.Add(1) })
			if !r.PlayAutoMixA(url+"/a", 1) {
				t.Fatal("A not opened")
			}
			waitClock(t, r, 1)
			r.SetNextURI(url + "/b")
			next := AutoMixInput{2, AutoMixTail{url + "/b?automix_r=tail", 44100, primingFrames, 0}}
			if r.SetNextAutoMixInput(1, next) {
				t.Fatal("whole fallback accepted a remainder")
			}
			next.URI = url + "/alternative"
			if !r.SetNextAutoMixInput(1, next) || r.WithdrawAutoMixInput(1, 3, url+"/other") ||
				!r.WithdrawAutoMixInput(1, 2, url+"/b") {
				t.Fatal("failed to restore the ordinary successor")
			}
			wrong := 44100
			if rate == 44100 {
				wrong = 48000
			}
			if r.StageAutoMix(1, url+"/w", AutoMixTail{url + "/tail", wrong, 0, 0}) {
				t.Fatal("accepted unqualified rate")
			}
			gate.release()
			r.waitEOS(t)
			if marks.Load() != 0 || len(r.starts) != 1 || <-r.starts != url+"/b" {
				t.Fatal("miss did not preserve ordinary B")
			}
			s := r.recordings(t)
			if len(s) != 2 {
				t.Fatal("wrong number of audible inputs")
			}
			var end int64
			if rate == 32000 {
				a := s[0].buffers
				if a[0].start != primingFrames*1e9/int64(rate) {
					t.Fatal("unsupported A lost ordinary segment clipping")
				}
				last := a[len(a)-1]
				end = last.base + last.pts + last.dur - last.start
			} else {
				end = verifyExact(t, rate, s, a.reference[primingFrames*4:])
			}
			if first := s[1].buffers[0]; first.base != end || first.pts != first.start {
				t.Fatalf("miss: ordinary B started at %+v, want %d", first, end)
			}
			if r.StageAutoMix(1, url+"/w", AutoMixTail{url + "/tail", rate, 0, 0}) {
				t.Fatal("accepted late chain")
			}
		})
	}
}

func inPluginEnvironment(t *testing.T, ranks string) bool {
	t.Helper()
	const child = "AUX_TEST_GST_CASE"
	if os.Getenv(child) == t.Name() {
		return true
	}
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/proc/self/exe", "-test.run=^"+t.Name()+"$", "-test.v") //nolint:gosec
	cmd.Env = append(os.Environ(), child+"="+t.Name(), "GST_PLUGIN_FEATURE_RANK="+ranks)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("GStreamer subprocess: %v\n%s", err, out)
	}
	t.Log(strings.TrimSpace(string(out)))
	return false
}

func TestAutoMixUnavailableLeavesOrdinaryPlayback(t *testing.T) {
	if !inPluginEnvironment(t, "wavparse:0") {
		return
	}
	a := encodedTone(t, 48000, 20, 330)
	mux := http.NewServeMux()
	url := serve(t, mux)
	mux.HandleFunc("/a", body("audio/aac", a.wire))
	r := newRun(t)
	if r.AutoMixSupported() || r.PlayAutoMixA(url+"/a", 1) {
		t.Fatal("claimed support with no usable WAV parser")
	}
	r.PlayURI(url + "/a")
	r.waitEOS(t)
	s := r.recordings(t)
	if len(s) != 1 || len(s[0].pcm) == 0 {
		t.Fatal("ordinary playback unavailable")
	}
}

func TestAutoMixEmbeddedFirstHeaders(t *testing.T) {
	if !inPluginEnvironment(t, "souphttpsrc:0,curlhttpsrc:0,neonhttpsrc:0") {
		return
	}
	a := encodedTone(t, 44100, 20, 330)
	mux := http.NewServeMux()
	url := serve(t, mux)
	r := newRun(t)
	type result struct {
		embedded, live, staged bool
		pos                    time.Duration
	}
	ch := make(chan result, 1)
	mux.HandleFunc("/a", func(w http.ResponseWriter, req *http.Request) {
		probe := make(chan result, 1)
		go func() {
			pos, live := r.AutoMixReadAhead(4)
			staged := r.StageAutoMix(4, url+"/w", AutoMixTail{url + "/b", 44100, 1, 1})
			probe <- result{req.UserAgent() == "aux/2.0", live, staged, pos}
		}()
		select {
		case v := <-probe:
			ch <- v
		case <-time.After(750 * time.Millisecond):
			ch <- result{}
		}
		body("audio/aac", a.wire)(w, req)
	})
	if !r.PlayAutoMixA(url+"/a", 4) {
		t.Fatal("A not opened")
	}
	r.waitEOS(t)
	select {
	case v := <-ch:
		if !v.embedded || !v.live || v.staged || v.pos != 0 {
			t.Fatalf("first-header probe: %+v", v)
		}
		t.Logf("before first response headers: %+v", v)
	default:
		t.Fatal("missing first GET")
	}
}

func TestAutoMixMismatchedTailNotObserved(t *testing.T) {
	a, b := encodedTone(t, 44100, 45, 330), encodedTone(t, 48000, 20, 770)
	mux := http.NewServeMux()
	url := serve(t, mux)
	r := newRun(t)
	gate := gateAAC(a.wire, a.offsets[38])
	defer gate.release()
	mux.HandleFunc("/a", gate.handler)
	mux.HandleFunc("/w", body("audio/wav", fixtureWAV(44100, tone(44100, 1024, 550))))
	mux.HandleFunc("/b", body("audio/aac", b.wire[b.offsets[1]:]))
	if !r.PlayAutoMixA(url+"/a", 3) {
		t.Fatal("A not opened")
	}
	waitClock(t, r, 3)
	if !r.StageAutoMix(3, url+"/w", AutoMixTail{url + "/b", 44100, tailTrim, resumeFrame}) {
		t.Fatal("chain not staged")
	}
	gate.release()
	select {
	case err := <-r.errs:
		if !strings.Contains(err.Error(), "Unexpected audio format") {
			t.Fatal(err)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("committed rate mismatch went undetected")
	}
	r.waitEOS(t)
	if len(r.posts(t, 3, AutoMixB)) != 0 {
		t.Fatal("observed an unsupported B")
	}
}

func TestAutoMixTransportRetiresCommit(t *testing.T) {
	a := encodedTone(t, 44100, 60, 330)
	for _, name := range []string{"stop", "seek", "destroy"} {
		t.Run(name, func(t *testing.T) {
			mux := http.NewServeMux()
			url := serve(t, mux)
			r := newRun(t)
			gate := gateAAC(a.wire, a.offsets[40])
			defer gate.release()
			mux.HandleFunc("/a", gate.handler)
			var stale atomic.Int32
			mux.HandleFunc("/w", func(w http.ResponseWriter, _ *http.Request) { stale.Add(1); w.WriteHeader(http.StatusGone) })
			r.OnAutoMixBoundary(func(AutoMixBoundary) { stale.Add(1) })
			const gen = 8
			tail := AutoMixTail{url + "/b", 44100, 17, 7}
			if !r.PlayAutoMixA(url+"/a", gen) {
				t.Fatal("A not opened")
			}
			waitClock(t, r, gen)
			if r.StageAutoMix(gen-1, url+"/w", tail) || r.StopAutoMix(gen-1) || !r.StageAutoMix(gen, url+"/w", tail) {
				t.Fatal("generation mismatch")
			}
			switch name {
			case "stop":
				if !r.StopAutoMix(gen) {
					t.Fatal("stop ignored")
				}
			case "seek":
				r.Seek(0)
			case "destroy":
				r.Destroy()
			}
			gate.release()
			if _, live := r.AutoMixReadAhead(gen); live || r.StageAutoMix(gen, url+"/w", tail) || r.StopAutoMix(gen) || r.PlayAutoMixA(url+"/a", gen) {
				t.Fatal("retired generation still usable")
			}
			if name != "destroy" {
				r.Stop()
			}
			if stale.Load() != 0 {
				t.Fatal("transport leaked a committed input or boundary")
			}
		})
	}
}

func TestAutoMixBoundaryReopensSameInput(t *testing.T) {
	const rate = 44100
	a := encodedTone(t, rate, 60, 330)
	b := encodedTone(t, rate, 20, 770)
	mux := http.NewServeMux()
	url := serve(t, mux)
	r := newRun(t)
	first := gateAAC(a.wire[:a.offsets[50]], a.offsets[40])
	second := gateAAC(a.wire[:a.offsets[50]], a.offsets[40])
	defer first.release()
	defer second.release()
	var opens atomic.Int32
	mux.HandleFunc("/a", func(w http.ResponseWriter, req *http.Request) {
		if opens.Add(1) == 1 {
			first.handler(w, req)
		} else {
			second.handler(w, req)
		}
	})
	mux.HandleFunc("/w", body("audio/wav", fixtureWAV(rate, tone(rate, 1024, 550))))
	mux.HandleFunc("/b", body("audio/aac", b.wire[b.offsets[1]:]))
	reopened := make(chan bool, 1)
	marks := make(chan AutoMixBoundary, 5)
	release := make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	defer resume()
	r.OnAutoMixBoundary(func(b AutoMixBoundary) {
		marks <- b
		if b.Generation == 1 && b.Role == AutoMixBridge {
			<-release
			reopened <- r.PlayAutoMixA(url+"/a", 2)
		}
	})
	if !r.PlayAutoMixA(url+"/a", 1) {
		t.Fatal("A not opened")
	}
	waitClock(t, r, 1)
	tail := AutoMixTail{url + "/b", rate, tailTrim, resumeFrame}
	if !r.StageAutoMix(1, url+"/w", tail) {
		t.Fatal("no first commit")
	}
	first.release()
	deadline := time.Now().Add(4 * time.Second)
	for len(r.posts(t, 1, AutoMixB)) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("B not presented while bridge callback in flight")
		}
		time.Sleep(5 * time.Millisecond)
	}
	resume()
	select {
	case ok := <-reopened:
		if !ok {
			t.Fatal("reentrant open rejected")
		}
	case <-time.After(4 * time.Second):
		t.Fatal("boundary callback did not reopen")
	}
	waitClock(t, r, 2)
	tail.TrimFrames += 31
	tail.SourceFrame += 31
	if r.StageAutoMix(1, url+"/w", tail) || !r.StageAutoMix(2, url+"/w", tail) {
		t.Fatal("new input was not bound to its generation")
	}
	second.release()
	r.waitEOS(t)
	if len(marks) != 3 {
		t.Fatalf("observed %d boundaries instead of 3", len(marks))
	}
	for i, gen := range []uint64{1, 2, 2} {
		m := <-marks
		if m.Generation != gen || m.Role != []AutoMixRole{AutoMixBridge, AutoMixBridge, AutoMixB}[i] || (i == 2 && m.SourceFrame != tail.SourceFrame) {
			t.Fatalf("stale or reordered boundary %d: %+v", i, m)
		}
	}
	s := r.recordings(t)
	last := s[len(s)-1]
	if got := len(last.pcm) / last.buffers[0].bpf; int64(got) != int64(len(b.reference)/4)-1024-tail.TrimFrames {
		t.Fatalf("reopened B delivered %d frames", got)
	}
}
