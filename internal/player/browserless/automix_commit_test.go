//go:build linux || darwin || windows

package browserless

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const commitTestTimeout = 5 * time.Second

func awaitCommit[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(commitTestTimeout):
		t.Fatal("timed out waiting for fixture barrier")
		var zero T
		return zero
	}
}

func commitBarrier(t *testing.T) (<-chan struct{}, func()) {
	t.Helper()
	ch := make(chan struct{})
	release := sync.OnceFunc(func() { close(ch) })
	t.Cleanup(release)
	return ch, release
}

func fixtureGET(t *testing.T, ctx context.Context, uri string) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, uri, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := (&http.Client{Timeout: commitTestTimeout}).Do(req)
	if err != nil {
		t.Fatalf("fixture GET: %v", err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

func assertCommitBody(t *testing.T, resp *http.Response, want []byte) {
	t.Helper()
	body, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK || !bytes.Equal(body, want) {
		t.Fatalf("GET: status %d, %d bytes, err %v; want 200 and %d exact bytes", resp.StatusCode, len(body), err, len(want))
	}
}

func fixtureRemainder(t *testing.T, f *automixWindowFixture, resume int64) Remainder {
	t.Helper()
	head, err := f.server.ExtractAutomixWindow(t.Context(), f.streamID, f.duration, 0, f.totalSamples, f.rate, 0)
	if err != nil {
		t.Fatal(err)
	}
	r, err := f.server.PrepareAutomixRemainder(t.Context(), f.streamID, f.duration, resume, head, automixDefaultPrerollAUs)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func fixtureGate(t *testing.T, f *automixWindowFixture, from Remainder, clock func(uint64) (time.Duration, bool), stage func(AutomixCommit) bool) *AutomixGate {
	t.Helper()
	g, err := f.server.ArmAutomix(f.streamID, 41, f.duration, from, clock, stage)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(g.Release)
	return g
}

func pausedClock(uint64) (time.Duration, bool)  { return 0, true }
func runningClock(uint64) (time.Duration, bool) { return time.Hour, true }

func TestAutomixTerminalProofPublishRequiresFinalDigest(t *testing.T) {
	t.Run("unmeasured truncated A", func(t *testing.T) {
		a := automixPartialTerminalFixture(t)
		frames, err := parseAutomixADTS(a.adts[1], a.rate)
		if err != nil {
			t.Fatal(err)
		}
		a.adts[1] = bytes.Clone(a.adts[1][:frames[56].start])
		b := newAutomixFixtureOn(t, a.server, a.rate, []int{30, 31})
		r := fixtureRemainder(t, b, 3072)
		g := fixtureGate(t, a, Remainder{}, runningClock, func(AutomixCommit) bool { return true })
		if g.Publish(20, make([]byte, 4), r, "verify") {
			t.Fatal("published a fractional A without proving its terminal segment")
		}
		if _, committed := g.Committed(); committed {
			t.Error("fractional A without terminal proof was committed")
		}
	})
	t.Run("measured cut without terminal", func(t *testing.T) {
		a := automixPartialTerminalFixture(t)
		b := newAutomixFixtureOn(t, a.server, a.rate, []int{30, 31})
		r := fixtureRemainder(t, b, 3072)
		g := fixtureGate(t, a, Remainder{}, runningClock, func(AutomixCommit) bool { return true })
		partial := automixPartialTerminalHead(t, a)
		if g.Publish(20, make([]byte, 4), r, "verify", partial) {
			t.Fatal("published a measured cut whose window omitted the terminal segment")
		}
		if _, committed := g.Committed(); committed {
			t.Error("measured cut without terminal proof was committed")
		}
	})
	t.Run("measured whole tail", func(t *testing.T) {
		a := automixPartialTerminalFixture(t)
		b := newAutomixFixtureOn(t, a.server, a.rate, []int{30, 31})
		r := fixtureRemainder(t, b, 3072)
		g := fixtureGate(t, a, Remainder{}, runningClock, func(AutomixCommit) bool { return true })
		whole, err := a.server.ExtractAutomixWindow(t.Context(), a.streamID, a.duration, 0, a.totalSamples, a.rate, 0)
		if err != nil {
			t.Fatalf("whole tail extraction: %v", err)
		}
		if !g.Publish(20, make([]byte, 4), r, "verify", whole) {
			t.Fatal("refused a fractional A with a source-matched whole-tail proof")
		}
	})
	t.Run("near-integral unmeasured A", func(t *testing.T) {
		a := automixNearIntegralFixture(t, []int{30, 57}, 1.300340)
		b := newAutomixFixtureOn(t, a.server, a.rate, []int{30, 31})
		r := fixtureRemainder(t, b, 3072)
		g := fixtureGate(t, a, Remainder{}, runningClock, func(AutomixCommit) bool { return true })
		if g.Publish(20, make([]byte, 4), r, "verify") {
			t.Fatal("published a near-integral A whose final AU needs proof")
		}
	})
}

func TestAutomixTerminalProofChainedTailMustMatchGrant(t *testing.T) {
	for _, fullHead := range []bool{false, true} {
		for _, changed := range []bool{false, true} {
			t.Run(fmt.Sprintf("full_head=%t/changed=%t", fullHead, changed), func(t *testing.T) {
				a := automixPartialTerminalFixture(t)
				var from Remainder
				if fullHead {
					from = fixtureRemainder(t, a, 0)
				} else {
					head := automixPartialTerminalHead(t, a)
					var err error
					from, err = a.server.PrepareAutomixRemainder(t.Context(), a.streamID, a.duration, 0, head, automixDefaultPrerollAUs)
					if err != nil {
						t.Fatal(err)
					}
				}
				g := fixtureGate(t, a, from, runningClock, func(AutomixCommit) bool { return true })
				if changed {
					alt := newAutomixToneFixture(t, a.server, a.rate, []int{30, 57}, 880)
					a.adts[1] = alt.adts[1]
				}
				whole, err := a.server.ExtractAutomixWindow(t.Context(), a.streamID, a.duration, 0, a.totalSamples, a.rate, 0)
				if err != nil {
					t.Fatalf("whole tail extraction: %v", err)
				}
				b := newAutomixFixtureOn(t, a.server, a.rate, []int{30, 31})
				r := fixtureRemainder(t, b, 3072)
				if got := g.Publish(20, make([]byte, 4), r, "verify", whole); got != !changed {
					t.Fatalf("publish = %t, want %t", got, !changed)
				}
			})
		}
	}
}

func TestAutomixCommitLastSafeFrontier(t *testing.T) {
	for _, rate := range []int{44100, 48000} {
		t.Run(fmt.Sprint(rate), func(t *testing.T) {
			a := newAutomixWindowFixture(t, rate, []int{48, 65, 36})
			b := newAutomixFixtureOn(t, a.server, rate, []int{30, 31})
			r := fixtureRemainder(t, b, 3072)
			cut := int64((2*rate + 2112) / 1024)
			pcm := b.pcmRange(t, 0, 2048)
			private := bytes.Clone(pcm)
			headerRead, allowClock := commitBarrier(t)
			atFrontier := make(chan struct{})
			recheck, allowRecheck := commitBarrier(t)
			var prefixRead atomic.Bool
			once := sync.OnceFunc(func() { close(atFrontier); <-recheck })
			clock := func(gen uint64) (time.Duration, bool) {
				<-headerRead
				if prefixRead.Load() {
					once()
				}
				return 0, gen == 41
			}
			var calls atomic.Int32
			staged := make(chan AutomixCommit, 1)
			g := fixtureGate(t, a, Remainder{}, clock, func(c AutomixCommit) bool {
				if calls.Add(1) == 1 {
					staged <- c
				}
				return true
			})

			resp := fixtureGET(t, t.Context(), g.URI())
			if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "audio/aac" {
				t.Fatal("AAC headers unavailable independently of the sink clock")
			}
			allowClock()
			wantPrefix := a.fullADTS[:a.fullFrames[cut].start]
			prefix := make([]byte, len(wantPrefix))
			if _, err := io.ReadFull(resp.Body, prefix); err != nil || !bytes.Equal(prefix, wantPrefix) {
				t.Fatalf("paused preroll: want %d exact AUs: %v", cut, err)
			}
			prefixRead.Store(true)
			awaitCommit(t, atFrontier)
			if !g.Publish(cut, private, r, "airgap") || g.Publish(cut+1, private, r, "vinyl") {
				t.Fatal("last safe AU must accept exactly one owned plan")
			}
			clear(private)
			a.server.RevokeAutomixRemainder(r)
			allowRecheck()
			assertCommitBody(t, resp, nil)
			awaitCommit(t, g.Done())
			c := awaitCommit(t, staged)
			if got, ok := g.Committed(); !ok || got != c || calls.Load() != 1 || c.Generation != 41 || c.CutAU != cut ||
				c.AURI != g.URI() || c.Recipe != "airgap" || c.BridgeFrames != len(pcm)/4 ||
				c.Remainder.StreamID() != b.streamID || c.Remainder.TrimFrames() != 4160 || c.Remainder.ResumeSample() != 3072 || c.Remainder.Rate() != rate {
				t.Fatal("decision, staged chain, or recipe does not match the owned plan")
			}
			g.Disarm()
			wav := a.get(t, c.BridgeURI)
			if len(wav) != 44+len(pcm) || string(wav[:4]) != "RIFF" || int(binary.LittleEndian.Uint32(wav[4:8])) != len(wav)-8 ||
				string(wav[8:16]) != "WAVEfmt " || binary.LittleEndian.Uint16(wav[20:]) != 1 || binary.LittleEndian.Uint16(wav[22:]) != 2 ||
				int(binary.LittleEndian.Uint32(wav[24:])) != rate || binary.LittleEndian.Uint16(wav[34:]) != 16 || string(wav[36:40]) != "data" ||
				int(binary.LittleEndian.Uint32(wav[40:])) != len(pcm) || !bytes.Equal(wav[44:], pcm) {
				t.Fatal("bridge GET did not deliver the private stereo s16le WAV")
			}
			assertCommitBody(t, fixtureGET(t, t.Context(), c.Remainder.URI()), b.fullADTS[b.fullFrames[1].start:])
			badToken := strings.Replace(c.BridgeURI, a.server.authToken, "wrong-token", 1)
			if got := fixtureGET(t, t.Context(), badToken).StatusCode; got != http.StatusUnauthorized {
				t.Fatalf("bridge with wrong server token: %d", got)
			}
			if got := fixtureGET(t, t.Context(), strings.Replace(c.BridgeURI, "/41-", "/42-", 1)).StatusCode; got != http.StatusNotFound {
				t.Fatalf("bridge with wrong generation: %d", got)
			}
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, c.BridgeURI, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Host = "not-loopback.invalid"
			foreign, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = foreign.Body.Close()
			if foreign.StatusCode != http.StatusForbidden {
				t.Fatalf("bridge with foreign Host: %d", foreign.StatusCode)
			}
			for _, seek := range []struct {
				uri   string
				start int
			}{
				{a.url, 0}, {g.URI() + "&start_seg=0", 0}, {a.url + "?start_seg=1", 48}, {g.URI() + "&t=1.3", 48},
			} {
				assertCommitBody(t, fixtureGET(t, t.Context(), seek.uri), a.fullADTS[a.fullFrames[seek.start].start:])
			}
			if got := fixtureGET(t, t.Context(), g.URI()).StatusCode; got != http.StatusConflict {
				t.Fatalf("same marked URI reopened with status %d", got)
			}
			if calls.Load() != 1 {
				t.Fatal("reopen/seek staged the cut again")
			}
			g.Release()
			for _, uri := range []string{c.BridgeURI, c.Remainder.URI()} {
				if fixtureGET(t, t.Context(), uri).StatusCode == http.StatusOK {
					t.Fatal("retired chain still serves a private grant")
				}
			}
		})
	}
}

type commitWriteBarrier struct {
	http.ResponseWriter
	offset int
	before func(int, int)
}

func (w *commitWriteBarrier) Flush() { w.ResponseWriter.(http.Flusher).Flush() }
func (w *commitWriteBarrier) Write(p []byte) (int, error) {
	w.before(w.offset, w.offset+len(p))
	n, err := w.ResponseWriter.Write(p)
	w.offset += n
	return n, err
}

func interceptCommitWrite(f *automixWindowFixture, uri string, before func(int, int)) <-chan struct{} {
	var first atomic.Bool
	served := make(chan struct{})
	f.server.server.Handler.(*http.ServeMux).HandleFunc("GET /stream/{id}/{file}", func(w http.ResponseWriter, r *http.Request) {
		if "http://"+r.Host+r.URL.RequestURI() == uri && first.CompareAndSwap(false, true) {
			defer close(served)
			w = &commitWriteBarrier{ResponseWriter: w, before: before}
		}
		f.server.handleStream(w, r)
	})
	return served
}

func TestAutomixCommitAfterReservation(t *testing.T) {
	a := newAutomixWindowFixture(t, 48000, []int{48, 70, 32})
	b := newAutomixFixtureOn(t, a.server, a.rate, []int{61})
	r := fixtureRemainder(t, b, 3072)
	var calls atomic.Int32
	g := fixtureGate(t, a, Remainder{}, pausedClock, func(AutomixCommit) bool { calls.Add(1); return true })
	const cut = 53
	reserved := make(chan struct{})
	network, release := commitBarrier(t)
	interceptCommitWrite(a, g.URI(), func(start, end int) {
		if start <= a.fullFrames[cut].start && end > a.fullFrames[cut].start {
			close(reserved)
			<-network
		}
	})
	resp := fixtureGET(t, t.Context(), g.URI())
	awaitCommit(t, reserved)
	if got := fixtureGET(t, t.Context(), g.URI()).StatusCode; got != http.StatusConflict {
		t.Fatalf("concurrent owner status = %d, want 409", got)
	}
	assertCommitBody(t, fixtureGET(t, t.Context(), a.url), a.fullADTS)
	published := make(chan bool, 1)
	go func() { published <- g.Publish(cut, []byte{1, 2, 3, 4}, r, "late") }()
	if awaitCommit(t, published) || g.Publish(cut+60, []byte{1, 2, 3, 4}, r, "replacement") {
		t.Fatal("a reserved ordinary write irrevocably misses its plan, even while the socket is blocked")
	}
	awaitCommit(t, g.Done())
	release()
	assertCommitBody(t, resp, a.fullADTS)
	assertCommitBody(t, fixtureGET(t, t.Context(), b.url), b.fullADTS)
	if _, ok := g.Committed(); ok || calls.Load() != 0 {
		t.Fatal("late plan changed ordinary next")
	}
}

func TestAutomixCommitOrdinaryFallback(t *testing.T) {
	for _, reason := range []string{"unsupported ADTS", "changed rate", "multiple raw blocks", "missing preceding AU", "missing cut segment AU", "rejected stage", "inactive clock"} {
		t.Run(reason, func(t *testing.T) {
			a := newAutomixWindowFixture(t, 48000, []int{35, 40, 100})
			b := newAutomixFixtureOn(t, a.server, a.rate, []int{61})
			r := fixtureRemainder(t, b, 3072)
			switch reason {
			case "unsupported ADTS":
				a.adts[1][2] &= 0x3f
			case "changed rate":
				a.adts[1][2] += 4
			case "multiple raw blocks":
				a.adts[1][6] |= 1
			case "missing preceding AU":
				a.adts[0] = a.adts[0][:a.fullFrames[34].start]
			case "missing cut segment AU":
				a.adts[1] = a.adts[1][:a.fullFrames[74].start-a.fullFrames[35].start]
			}
			ordinary := a.get(t, a.url)
			var calls atomic.Int32
			clock := func(uint64) (time.Duration, bool) { return 0, reason != "inactive clock" }
			next := b.url
			var attempted AutomixCommit
			g := fixtureGate(t, a, Remainder{}, clock, func(c AutomixCommit) bool {
				calls.Add(1)
				attempted = c
				if reason == "rejected stage" {
					return false
				}
				next = c.BridgeURI
				return true
			})
			if !g.Publish(50, []byte{1, 2, 3, 4}, r, "airgap") {
				t.Fatal("fixture did not publish its plan before GET")
			}
			assertCommitBody(t, fixtureGET(t, t.Context(), g.URI()), ordinary)
			awaitCommit(t, g.Done())
			assertCommitBody(t, fixtureGET(t, t.Context(), next), b.fullADTS)
			if _, ok := g.Committed(); ok || (reason == "rejected stage" && calls.Load() != 1) || (reason != "rejected stage" && calls.Load() != 0) {
				t.Fatalf("unexpected decision or staging on %s", reason)
			}
			if reason == "rejected stage" && (fixtureGET(t, t.Context(), attempted.BridgeURI).StatusCode == http.StatusOK ||
				fixtureGET(t, t.Context(), attempted.Remainder.URI()).StatusCode == http.StatusOK) {
				t.Fatal("rejected chain is still serving a grant")
			}
		})
	}
}

func TestAutomixCommitCancelDisarm(t *testing.T) {
	for _, how := range []string{"disarm", "cancel request"} {
		t.Run(how, func(t *testing.T) {
			a := newAutomixWindowFixture(t, 44100, []int{55, 91})
			b := newAutomixFixtureOn(t, a.server, a.rate, []int{61})
			r := fixtureRemainder(t, b, 3072)
			var calls atomic.Int32
			g := fixtureGate(t, a, Remainder{}, pausedClock, func(AutomixCommit) bool { calls.Add(1); return true })
			tail, err := a.server.ExtractAutomixWindow(t.Context(), a.streamID, a.duration, 0, a.totalSamples, a.rate, 0)
			if err != nil {
				t.Fatalf("extract A tail: %v", err)
			}
			if !g.Publish(140, []byte{1, 2, 3, 4}, r, "airgap", tail) {
				t.Fatal("could not publish ahead of paused reader")
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			resp := fixtureGET(t, ctx, g.URI())
			want := a.fullADTS[:a.fullFrames[(2*44100+2112)/1024].start]
			prefix := make([]byte, len(want))
			if _, err := io.ReadFull(resp.Body, prefix); err != nil || !bytes.Equal(prefix, want) {
				t.Fatalf("paused prefix: %v", err)
			}
			if how == "disarm" {
				g.Disarm()
				assertCommitBody(t, resp, a.fullADTS[len(want):])
			} else {
				cancel()
			}
			awaitCommit(t, g.Done())
			if _, ok := g.Committed(); ok || calls.Load() != 0 {
				t.Fatal("canceled reader staged a chain")
			}
			assertCommitBody(t, fixtureGET(t, t.Context(), g.URI()), a.fullADTS)
		})
	}
}

func TestAutomixCommitUnmarkedGETAlreadyDispatched(t *testing.T) {
	a := newAutomixWindowFixture(t, 48000, []int{24, 80})
	b := newAutomixFixtureOn(t, a.server, a.rate, []int{61})
	r := fixtureRemainder(t, b, 3072)
	writing := make(chan struct{})
	network, release := commitBarrier(t)
	interceptCommitWrite(a, a.url, func(start, _ int) {
		if start == len(a.adts[0]) {
			close(writing)
			<-network
		}
	})
	ordinary := fixtureGET(t, t.Context(), a.url)
	awaitCommit(t, writing)
	var calls atomic.Int32
	g := fixtureGate(t, a, Remainder{}, runningClock, func(AutomixCommit) bool { calls.Add(1); return true })
	if !g.Publish(53, []byte{1, 2, 3, 4}, r, "airgap") {
		t.Fatal("ready plan refused before marked GET")
	}
	if pending, ok := g.Committed(); ok || pending != (AutomixCommit{}) {
		t.Fatal("uncommitted artifact visible before sink staging")
	}
	release()
	assertCommitBody(t, ordinary, a.fullADTS)
	if calls.Load() != 0 {
		t.Fatal("arming a new URI changed the dispatched GET")
	}
	assertCommitBody(t, fixtureGET(t, t.Context(), g.URI()), a.fullADTS[:a.fullFrames[53].start])
	if calls.Load() != 1 {
		t.Fatal("marked GET lost the early render")
	}
}

func TestAutomixChildGrantOwnership(t *testing.T) {
	a := newAutomixWindowFixture(t, 48000, []int{50, 55})
	b := newAutomixFixtureOn(t, a.server, 48000, []int{30, 31, 25})
	g := fixtureGate(t, a, Remainder{}, runningClock, func(AutomixCommit) bool { return true })
	r := fixtureRemainder(t, b, 48000)
	arm := func(id uint64, from Remainder) *AutomixGate {
		t.Helper()
		child, err := b.server.ArmAutomix(b.streamID, id, b.duration, from, runningClock, func(AutomixCommit) bool { return false })
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(child.Release)
		return child
	}
	child := arm(42, r)
	other := fixtureRemainder(t, b, r.ResumeSample())
	revoked := arm(43, other)
	pcm := a.pcmRange(t, 12000, 16000)
	if g.publish(40, a.totalSamples, pcm, other, child, "different grant") {
		t.Fatal("accepted equal coordinates from another grant")
	}
	b.server.RevokeAutomixRemainder(other)
	if g.publish(40, a.totalSamples, pcm, other, revoked, "revoked") || !g.publish(40, a.totalSamples, pcm, r, child, "pinned") {
		t.Fatal("did not bind the exact live grant")
	}
	b.server.RevokeAutomixRemainder(r)
	assertCommitBody(t, fixtureGET(t, t.Context(), g.URI()), a.fullADTS[:a.fullFrames[40].start])
	c, ok := g.Committed()
	if !ok || c.ChildGeneration != 42 || c.Remainder.URI() != child.URI() || c.BridgeURI != a.server.automixURI(g.key, "wav") {
		t.Fatal("commit does not name its own WAV and exact child input")
	}
	child.Disarm()
	g.Release()
	b.server.mu.Lock()
	delete(b.server.streams, b.streamID)
	b.server.mu.Unlock()
	if fixtureGET(t, t.Context(), r.URI()).StatusCode != http.StatusBadRequest || fixtureGET(t, t.Context(), c.BridgeURI).StatusCode != http.StatusNotFound {
		t.Fatal("child access depends on an ancestor or the renderer grant")
	}
	first := (r.ResumeSample()+2112)/1024 - 4
	assertCommitBody(t, fixtureGET(t, t.Context(), c.Remainder.URI()), b.fullADTS[b.fullFrames[first].start:])
	child.Release()
	if fixtureGET(t, t.Context(), c.Remainder.URI()).StatusCode != http.StatusConflict {
		t.Fatal("retired child still authorizes a marked read")
	}
}

func TestAutomixCommitRemainderFrameClock(t *testing.T) {
	a := newAutomixWindowFixture(t, 44100, []int{32, 56, 110, 65})
	const origin = 110*1024 + 57
	from := fixtureRemainder(t, a, origin-2112)
	var pos atomic.Int64
	g := fixtureGate(t, a, from, func(uint64) (time.Duration, bool) { return time.Duration(pos.Load()), true }, func(AutomixCommit) bool { return false })
	resp := fixtureGET(t, t.Context(), g.URI())
	first := origin/1024 - 4
	initialEnd := (origin + 2*a.rate) / 1024
	end := initialEnd + 5
	readAUs := func(from, to int) {
		t.Helper()
		want := a.fullADTS[a.fullFrames[from].start:a.fullFrames[to].start]
		got := make([]byte, len(want))
		if n, err := io.ReadFull(resp.Body, got); err != nil || !bytes.Equal(got, want) {
			t.Fatalf("GET physical AUs [%d,%d): %d/%d bytes, err %v", from, to, n, len(want), err)
		}
	}
	readAUs(first, initialEnd)
	endpoint := time.Duration(end*1024-origin)*time.Second/time.Duration(a.rate) - 2*time.Second
	pos.Store(int64(endpoint))
	readAUs(initialEnd, end)
	g.Disarm()
	assertCommitBody(t, resp, a.fullADTS[a.fullFrames[end].start:])
}

func TestAutomixCommitNoRendererOrCandidate(t *testing.T) {
	a := newAutomixWindowFixture(t, 44100, []int{58, 90})
	var calls atomic.Int32
	g := fixtureGate(t, a, Remainder{}, runningClock, func(AutomixCommit) bool { calls.Add(1); return true })
	assertCommitBody(t, fixtureGET(t, t.Context(), g.URI()), a.fullADTS)
	awaitCommit(t, g.Done())
	b := newAutomixFixtureOn(t, a.server, a.rate, []int{61})
	r := fixtureRemainder(t, b, 3072)
	if g.Publish(80, []byte{1, 2, 3, 4}, r, "late") || calls.Load() != 0 {
		t.Fatal("render/next candidate arriving after A's EOF changed the decision")
	}
	assertCommitBody(t, fixtureGET(t, t.Context(), b.url), b.fullADTS)
}

func TestAutomixCommitCloseRetiresBlockedOwner(t *testing.T) {
	a := newAutomixWindowFixture(t, 44100, []int{35, 40})
	b := newAutomixFixtureOn(t, a.server, a.rate, []int{61})
	r := fixtureRemainder(t, b, 3072)
	fetching := make(chan struct{})
	network, release := commitBarrier(t)
	a.server.decrypt = func(p []byte, _ *trackStream) ([]byte, error) {
		if bytes.Equal(p, a.adts[1]) {
			close(fetching)
			<-network
		}
		return p, nil
	}
	var calls atomic.Int32
	g := fixtureGate(t, a, Remainder{}, runningClock, func(AutomixCommit) bool { calls.Add(1); return true })
	if !g.Publish(50, []byte{1, 2, 3, 4}, r, "airgap") {
		t.Fatal("did not publish before shutdown")
	}
	resp := fixtureGET(t, t.Context(), g.URI())
	awaitCommit(t, fetching)
	closed := make(chan error, 1)
	go func() { closed <- a.server.Close() }()
	awaitCommit(t, g.Done())
	release()
	if err := awaitCommit(t, closed); err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	if _, ok := g.Committed(); ok || calls.Load() != 0 {
		t.Fatal("shutdown staged the blocked reader's plan")
	}
	if _, err := a.server.ArmAutomix(a.streamID, 42, a.duration, Remainder{}, runningClock, func(AutomixCommit) bool { return true }); err == nil {
		t.Fatal("armed after server shutdown")
	}
}

func TestAutomixCommitGrantsBounded(t *testing.T) {
	a := newAutomixWindowFixture(t, 48000, []int{35, 41})
	b := newAutomixFixtureOn(t, a.server, a.rate, []int{61})
	r := fixtureRemainder(t, b, 3072)
	stage := func(AutomixCommit) bool { return true }
	var gates []*AutomixGate
	for i := range automixMaxGates {
		g, err := a.server.ArmAutomix(a.streamID, uint64(i+1), a.duration, Remainder{}, runningClock, stage)
		if err != nil {
			t.Fatal(err)
		}
		gates = append(gates, g)
	}
	if _, err := a.server.ArmAutomix(a.streamID, 41, a.duration, Remainder{}, runningClock, stage); err == nil {
		t.Fatal("exceeded live grant limit")
	}
	if gates[0].Publish(40, make([]byte, automixPCMLimit+4), r, "oversize") {
		t.Fatal("accepted unbounded bridge")
	}
	gates[0].Release()
	if got := fixtureGET(t, t.Context(), gates[0].URI()).StatusCode; got != http.StatusConflict {
		t.Fatalf("retired reader status = %d", got)
	}
	assertCommitBody(t, fixtureGET(t, t.Context(), a.url), a.fullADTS)
	g := fixtureGate(t, a, Remainder{}, runningClock, stage)
	b.server.RevokeAutomixRemainder(r)
	if g.Publish(40, []byte{1, 2, 3, 4}, r, "revoked") {
		t.Fatal("published an invalid B coordinate")
	}
}

func TestAutomixCommitRetiredBridgeInFlight(t *testing.T) {
	a := newAutomixWindowFixture(t, 48000, []int{35, 41})
	b := newAutomixFixtureOn(t, a.server, a.rate, []int{61})
	r := fixtureRemainder(t, b, 3072)
	stage := func(AutomixCommit) bool { return true }
	g := fixtureGate(t, a, Remainder{}, runningClock, stage)
	if !g.Publish(40, b.pcmRange(t, 0, 2048), r, "airgap") {
		t.Fatal("cannot publish fixture")
	}
	assertCommitBody(t, fixtureGET(t, t.Context(), g.URI()), a.fullADTS[:a.fullFrames[40].start])
	plan, ok := g.Committed()
	if !ok {
		t.Fatal("no committed bridge")
	}
	for i := range automixMaxGates - 1 {
		if _, err := a.server.ArmAutomix(a.streamID, uint64(i+1), a.duration, Remainder{}, runningClock, stage); err != nil {
			t.Fatal(err)
		}
	}
	writing := make(chan struct{})
	network, release := commitBarrier(t)
	served := interceptCommitWrite(a, plan.BridgeURI, func(start, _ int) {
		if start == 0 {
			close(writing)
			<-network
		}
	})
	body := make(chan []byte, 1)
	go func() {
		resp, err := (&http.Client{Timeout: commitTestTimeout}).Get(plan.BridgeURI)
		if err != nil {
			body <- nil
			return
		}
		defer func() { _ = resp.Body.Close() }()
		p, _ := io.ReadAll(resp.Body)
		body <- p
	}()
	awaitCommit(t, writing)
	retired := make(chan struct{})
	go func() { g.Release(); close(retired) }()
	awaitCommit(t, retired)
	if _, err := a.server.ArmAutomix(a.streamID, 42, a.duration, Remainder{}, runningClock, stage); err == nil {
		t.Fatal("an in-flight bridge escaped the live artifact bound")
	}
	if fixtureGET(t, t.Context(), plan.BridgeURI).StatusCode != http.StatusNotFound {
		t.Fatal("retired grant still accepted another reader")
	}
	release()
	awaitCommit(t, served)
	if got := awaitCommit(t, body); len(got) != 44+2048*4 || !bytes.Equal(got[44:], b.pcmRange(t, 0, 2048)) {
		t.Fatal("retiring a grant mutated the in-flight response")
	}
	if _, err := a.server.ArmAutomix(a.streamID, 42, a.duration, Remainder{}, runningClock, stage); err != nil {
		t.Fatal("completed bridge retained its slot")
	}
}

func TestAutomixCommitNetworkFailureIsNotACut(t *testing.T) {
	a := newAutomixWindowFixture(t, 44100, []int{35, 40})
	failed := make(chan error, 1)
	a.server.onFail = func(_ string, err error) { failed <- err }
	a.server.decrypt = func(p []byte, _ *trackStream) ([]byte, error) {
		if bytes.Equal(p, a.adts[1]) {
			return nil, errors.New("fixture decrypt failure")
		}
		return p, nil
	}
	g := fixtureGate(t, a, Remainder{}, runningClock, func(AutomixCommit) bool { return true })
	body, err := io.ReadAll(fixtureGET(t, t.Context(), g.URI()).Body)
	if !errors.Is(err, io.ErrUnexpectedEOF) || !bytes.Equal(body, a.adts[0]) || !strings.Contains(awaitCommit(t, failed).Error(), "segment 2/2: decrypt") {
		t.Fatalf("genuine foreground failure: got %d bytes, err %v", len(body), err)
	}
	awaitCommit(t, g.Done())
	if _, committed := g.Committed(); committed {
		t.Fatal("network failure reported intentional shortened EOF")
	}
}
