//go:build linux && cgo

package browserless

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/oglenyaboss/aux-player/internal/automix"
	"github.com/oglenyaboss/aux-player/internal/player"
)

func blockMixRender(t *testing.T, f *mixFixture) (<-chan struct{}, func()) {
	t.Helper()
	barrier, release := commitBarrier(t)
	entered := make(chan struct{})
	render := f.render
	var once sync.Once
	f.render = func(ctx context.Context, r automix.Req) (automix.TransitionResult, error) {
		once.Do(func() { close(entered) })
		select {
		case <-barrier:
			return render(ctx, r)
		case <-ctx.Done():
			return automix.TransitionResult{}, ctx.Err()
		}
	}
	return entered, release
}

func TestAutoMixPlayerLate(t *testing.T) {
	for _, late := range []string{"render", "B"} {
		t.Run(late, func(t *testing.T) {
			f := newMixFixture(t, 48000)
			hold, release := commitBarrier(t)
			if late == "B" {
				f.prepare = func(ctx context.Context, id string) error {
					if id == "B" {
						select {
						case <-hold:
						case <-ctx.Done():
							return ctx.Err()
						}
					}
					return nil
				}
			} else {
				render := f.render
				f.render = func(ctx context.Context, r automix.Req) (automix.TransitionResult, error) {
					<-hold
					return render(ctx, r)
				}
			}
			f.play(t, true)
			if !bytes.Equal(f.waitGET(t, "prefix", f.a.streamID), f.a.fullADTS) {
				t.Fatal("miss shortened A")
			}
			if late == "B" {
				release()
			}
			if !bytes.Equal(f.waitGET(t, "whole", f.b.streamID), f.b.fullADTS) {
				t.Fatal("miss changed full B")
			}
			f.waitTrack(t, "B")
			release()
			if len(f.history()) != 0 || len(f.sink.marks) != 0 {
				t.Fatal("miss recorded recipe or phase")
			}
		})
	}
}

func TestAutoMixPlayerQueue(t *testing.T) {
	for _, edit := range []string{"append", "remove", "move", "clear", "shuffle", "repeat-one", "disable"} {
		t.Run(edit, func(t *testing.T) {
			f := newMixFixture(t, 48000)
			entered, release := blockMixRender(t, f)
			var n atomic.Int32
			f.prepare = func(_ context.Context, id string) error {
				if id == "B" {
					n.Add(1)
				}
				return nil
			}
			f.play(t, true)
			awaitCommit(t, entered)
			switch edit {
			case "append":
				_ = f.p.AppendQueueTracks(f.tracks[2:])
				release()
				f.waitTrack(t, "B")
				if !slices.Equal(f.history(), []string{"echo_out_djm"}) || n.Load() != 1 || len(f.requests) != 1 {
					t.Fatalf("unchanged pair: history %v, B prepared %d, renders %d", f.history(), n.Load(), len(f.requests))
				}
				return
			case "remove":
				_ = f.p.RemoveFromQueue(1)
			case "move":
				_ = f.p.MoveInQueue(2, 1)
			case "clear":
				_ = f.p.ClearQueue()
			case "shuffle":
				_ = f.p.SetShuffle(true)
			case "repeat-one":
				_ = f.p.SetRepeat(player.RepeatModeOne)
			case "disable":
				f.p.SetAutoMixEnabled(false)
			}
			release()
			if edit == "clear" {
				if s, _ := f.p.GetState(); s.Playing || s.Track != nil {
					t.Fatal("pending pair survived ClearQueue")
				}
			} else {
				if !bytes.Equal(f.waitGET(t, "prefix", f.a.streamID), f.a.fullADTS) {
					t.Fatal("invalidated pair still cut A")
				}
				switch edit {
				case "move", "remove":
					f.waitTrack(t, "C")
				case "disable":
					f.waitTrack(t, "B")
				case "repeat-one":
					if !bytes.Equal(f.waitGET(t, "whole", f.a.streamID), f.a.fullADTS) {
						t.Fatal("repeat-one did not stage full A")
					}
					if awaitCommit(t, f.sink.starts) != f.a.streamID {
						t.Fatal("repeat-one started a different track")
					}
				case "shuffle":
					awaitCommit(t, f.sink.starts)
				}
			}
			if len(f.history()) != 0 || len(f.sink.marks) != 0 {
				t.Fatal("stale render was played")
			}
		})
	}
}

func TestAutoMixPlayerPublishedDisable(t *testing.T) {
	f := newMixFixture(t, 48000)
	entered, release := blockMixRender(t, f)
	f.play(t, true)
	awaitCommit(t, entered)
	_ = f.p.Pause()
	f.p.mu.RLock()
	g := f.p.mix.active.gate
	f.p.mu.RUnlock()
	release()
	awaitCommit(t, g.ready)
	f.p.SetAutoMixEnabled(false)
	if _, ok := g.Committed(); ok {
		t.Fatal("paused publication already committed")
	}
	_ = f.p.Play()
	if !bytes.Equal(f.waitGET(t, "prefix", f.a.streamID), f.a.fullADTS) || !bytes.Equal(f.waitGET(t, "whole", f.b.streamID), f.b.fullADTS) {
		t.Fatal("disabling a published plan replaced ordinary playback")
	}
	f.waitTrack(t, "B")
	if len(f.history()) != 0 || len(f.sink.marks) != 0 {
		t.Fatal("disarmed publication reached sink")
	}
}

func TestAutoMixPlayerCommittedClear(t *testing.T) {
	f := newMixFixture(t, 48000)
	f.play(t, true)
	f.waitGET(t, "prefix", f.a.streamID)
	_ = f.p.ClearQueue()
	if s, _ := f.p.GetState(); s.Track == nil || s.Track.ID != "A" || !s.Playing || len(f.p.Queue()) != 0 {
		t.Fatal("queue edit recalled committed bytes")
	}
	f.waitTrack(t, "B")
	waitState(t, f.states, func(s player.State) bool { return s.Track == nil && !s.Playing })
	if len(f.history()) != 1 {
		t.Fatal("committed recipe not played exactly once")
	}
}

func TestAutoMixPlayerStageRace(t *testing.T) {
	f := newMixFixture(t, 44100)
	enter := make(chan struct{})
	hold, release := commitBarrier(t)
	f.sink.stage = func(c AutomixCommit) bool { close(enter); <-hold; return f.sink.linuxSink.stageMix(c) }
	f.play(t, true)
	awaitCommit(t, enter)
	if s, _ := f.p.GetState(); s.Track.ID != "A" {
		t.Fatal("staging changed metadata")
	}
	done := make(chan struct{})
	started := make(chan struct{})
	go func() { close(started); f.p.SetAutoMixEnabled(false); close(done) }()
	awaitCommit(t, started)
	select {
	case <-done:
		t.Fatal("disable returned before stage decision")
	case <-time.After(30 * time.Millisecond):
	}
	release()
	awaitCommit(t, done)
	if !bytes.Equal(f.waitGET(t, "prefix", f.a.streamID), f.a.fullADTS[:f.a.fullFrames[playerCutAU].start]) {
		t.Fatal("stage won but did not serve its prefix")
	}
	_ = f.p.RemoveFromQueue(1)
	_ = f.p.Pause()
	s, _ := f.p.GetState()
	if s.Track.ID != "A" || len(f.history()) != 0 {
		t.Fatal("prefetch advanced A")
	}
	time.Sleep(2100 * time.Millisecond)
	if len(f.sink.marks) != 0 || len(f.history()) != 0 {
		t.Fatal("paused clock presented bridge")
	}
	_ = f.p.Play()
	f.waitTrack(t, "B")
	if f.p.QueueIndex() != 0 || len(f.history()) != 1 {
		t.Fatal("committed removed B lost its metadata/history/cursor")
	}
	f.waitTrack(t, "C")
	if len(f.requests) != 1 {
		t.Fatal("disabled player launched another pair")
	}
}

func TestAutoMixPlayerCloseJoins(t *testing.T) {
	for _, blocked := range []string{"extract", "render", "prepare", "preflight"} {
		t.Run(blocked, func(t *testing.T) {
			f := newMixFixture(t, 44100)
			enter := make(chan struct{})
			hold, release := commitBarrier(t)
			var once sync.Once
			block := func() { once.Do(func() { close(enter) }); <-hold }
			switch blocked {
			case "extract":
				f.a.server.decrypt = func(data []byte, st *trackStream) ([]byte, error) {
					if st.trackID == f.b.streamID && bytes.Equal(data, f.b.adts[1]) {
						block()
					}
					return data, nil
				}
			case "render":
				f.render = func(ctx context.Context, _ automix.Req) (automix.TransitionResult, error) {
					block()
					return automix.TransitionResult{}, ctx.Err()
				}
			case "prepare":
				f.prepare = func(ctx context.Context, id string) error {
					if id == "B" {
						block()
					}
					return ctx.Err()
				}
			case "preflight":
				f.probe = func(context.Context) automix.Availability { block(); return automix.Availability{Available: true} }
			}
			f.play(t, true)
			awaitCommit(t, enter)
			done := make(chan struct{})
			go func() { _ = f.p.Close(); close(done) }()
			toggled := make(chan struct{})
			go func() { f.p.SetAutoMixEnabled(false); close(toggled) }()
			awaitCommit(t, toggled)
			select {
			case <-done:
				t.Fatal("Close returned with a live worker")
			case <-time.After(100 * time.Millisecond):
			}
			release()
			awaitCommit(t, done)
		})
	}
}

func TestAutoMixPlayerProbe(t *testing.T) {
	f := newMixFixture(t, 44100)
	entered := make(chan struct{})
	exited := make(chan struct{})
	f.probe = func(ctx context.Context) automix.Availability {
		if f.probes.Load() == 1 {
			close(entered)
			<-ctx.Done()
			close(exited)
		}
		return automix.Availability{Reason: "fixture unavailable"}
	}
	done := make(chan struct{})
	go func() { f.p.SetAutoMixEnabled(true); close(done) }()
	awaitCommit(t, entered)
	awaitCommit(t, done)
	if !f.p.AutoMixSupported() {
		t.Fatal("pending probe locked Settings")
	}
	f.p.SetAutoMixEnabled(false)
	awaitCommit(t, exited)
	f.p.SetAutoMixEnabled(true)
	waitState(t, f.states, func(s player.State) bool { return len(s.Logs) != 0 })
	if f.p.AutoMixSupported() {
		t.Fatal("failed preflight not cached")
	}
	f.p.SetAutoMixEnabled(false)
	f.p.SetAutoMixEnabled(true)
	f.play(t, false)
	if !bytes.Equal(f.waitGET(t, "whole", f.a.streamID), f.a.fullADTS) || f.probes.Load() != 2 || len(f.requests) != 0 {
		t.Fatal("failed probe ran again or changed playback")
	}
	f.waitTrack(t, "B")
}

func isolatedTransport(t *testing.T) bool {
	t.Helper()
	const key = "AUX_TEST_TRANSPORT_CASE"
	if os.Getenv(key) == t.Name() {
		return false
	}
	parts := strings.Split(t.Name(), "/")
	for i, name := range parts {
		parts[i] = "^" + regexp.QuoteMeta(name) + "$"
	}
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, exe, "-test.run="+strings.Join(parts, "/"), "-test.timeout=9s", "-test.v") //nolint:gosec // current test binary, anchored subtest name
	cmd.Env = append(os.Environ(), key+"="+t.Name())
	out, err := cmd.CombinedOutput()
	if err != nil {
		for line := range strings.SplitSeq(string(out), "\n") {
			if strings.Contains(line, "._Cfunc_aux_gst_") {
				t.Fatalf("native transport exceeded deadline: %s", line)
			}
		}
		t.Fatalf("transport subprocess: %v: %s", err, out)
	}
	return true
}

func TestAutoMixPlayerTransport(t *testing.T) {
	for _, phase := range []mixPhase{mixA, mixBridge, mixB} {
		for _, op := range []string{"seek", "next", "previous", "stop", "close"} {
			t.Run(fmt.Sprintf("%d/%s", phase, op), func(t *testing.T) {
				if isolatedTransport(t) {
					return
				}
				f := newMixFixture(t, 48000)
				f.play(t, true)
				f.waitGET(t, "prefix", f.a.streamID)
				f.waitGET(t, "bridge", "")
				f.waitGET(t, "remainder", f.b.streamID)
				for want := mixBridge; want <= phase; want++ {
					if m := awaitCommit(t, f.sink.marks); m.phase != want {
						t.Fatalf("phase %d", m.phase)
					}
				}
				base := f.a
				id := "A"
				idx := 0
				if phase == mixB {
					base = f.b
					id = "B"
					idx = 1
				}
				if s, _ := f.p.GetState(); s.Track.ID != id || f.p.QueueIndex() != idx || s.AutoMixing != (phase == mixBridge) {
					t.Fatal("transport started from wrong logical source or mix phase")
				}
				var expected []byte
				var role string
				switch op {
				case "seek":
					_ = f.p.Pause()
					for len(f.sink.positions) > 0 {
						<-f.sink.positions
					}
					offset := time.Duration(base.segments[0].duration * float64(time.Second))
					_ = f.p.Seek(offset + 75*time.Millisecond)
					if phase == mixB {
						role = "seek:1"
						expected = base.fullADTS[len(base.adts[0]):]
					} else {
						// Paused seek rearms like playing seek: AU-accurate
						// resume at AU 48 with the replay prefix ahead.
						role = "prefix"
						expected = base.fullADTS[base.fullFrames[48].start:base.fullFrames[playerCutAU].start]
						offset = samplesDuration(48*automixFramesPerAU, 48000)
					}
					if s, _ := f.p.GetState(); s.Track.ID != id || s.Position != offset || f.p.QueueIndex() != idx {
						t.Fatalf("seek used composite origin: %s vs %s", s.Position, offset)
					}
					_ = f.p.Play()
					pos := awaitCommit(t, f.sink.positions)
					if phase == mixB {
						waitState(t, f.states, func(s player.State) bool { return s.Playing && s.Track.ID == id && s.Position == offset+pos })
					} else {
						// Rearmed state position derives from the gate
						// clock, gst position from the pipeline clock.
						waitState(t, f.states, func(s player.State) bool {
							return s.Playing && s.Track.ID == id && s.Position >= offset+pos && s.Position <= offset+pos+250*time.Millisecond
						})
					}
				case "next":
					base = f.b
					id = "B"
					idx = 1
					if phase == mixB {
						base = f.c
						id = "C"
						idx = 2
					}
					_ = f.p.Next()
					role = "whole"
					expected = base.fullADTS
					s, _ := f.p.GetState()
					if s.Track.ID != id || s.Position != 0 || f.p.QueueIndex() != idx {
						t.Fatal("manual Next skipped/replayed its logical candidate")
					}
				case "previous":
					base, id, idx = f.c, "C", 2
					if phase == mixB {
						base, id, idx = f.a, "A", 0
					}
					_ = f.p.Previous()
					f.p.SetAutoMixEnabled(false)
					role = "whole"
					expected = base.fullADTS
					if s, _ := f.p.GetState(); s.Track.ID != id || s.Position != 0 || f.p.QueueIndex() != idx {
						t.Fatalf("manual Previous started %s at %v, index %d; want %s at 0, index %d", s.Track.ID, s.Position, f.p.QueueIndex(), id, idx)
					}
				case "close":
					if err := f.p.Close(); err != nil {
						t.Fatal(err)
					}
					if s, _ := f.p.GetState(); s.AutoMixing {
						t.Fatal("Close left the bridge active")
					}
					return
				case "stop":
					_ = f.p.Stop()
					if s, _ := f.p.GetState(); s.Playing {
						t.Fatal("still playing after Stop")
					}
					f.p.SetAutoMixEnabled(false)
					_ = f.p.Play()
					role = "whole"
					expected = base.fullADTS
				}
				if !bytes.Equal(f.waitGET(t, role, base.streamID), expected) {
					t.Fatal("transport did not reopen full-source coordinates")
				}
				if s, _ := f.p.GetState(); s.AutoMixing {
					t.Fatalf("%s left the bridge active", op)
				}
				if got := len(f.history()); (phase == mixA && got != 0) || (phase != mixA && got != 1) {
					t.Fatalf("history on transport: %v", f.history())
				}
				if op == "previous" {
					if len(f.requests) != 1 {
						t.Fatalf("Previous started %d extra renders", len(f.requests)-1)
					}
					select {
					case m := <-f.sink.marks:
						t.Fatalf("Previous continued the mix: %+v", m)
					default:
					}
				}
			})
		}
	}
}

func TestAutoMixPlayerPendingTransport(t *testing.T) {
	for _, op := range []string{"next", "seek", "stop"} {
		t.Run(op, func(t *testing.T) {
			if isolatedTransport(t) {
				return
			}
			f := newMixFixture(t, 48000)
			f.tracks = f.tracks[:2]
			entered, release := blockMixRender(t, f)
			f.play(t, true)
			awaitCommit(t, entered)
			want, role := f.b, "whole"
			offset := 0
			switch op {
			case "next":
				_ = f.p.Next()
			case "seek":
				_ = f.p.Pause()
				_ = f.p.Seek(1200 * time.Millisecond)
				_ = f.p.Play()
				want, role, offset = f.a, "seek:1", len(f.a.adts[0])
			case "stop":
				_ = f.p.Stop()
				f.p.SetAutoMixEnabled(false)
				_ = f.p.Play()
				want = f.a
			}
			release()
			for {
				g := awaitCommit(t, f.gets)
				if g.role == "prefix" && g.id == f.a.streamID {
					continue
				}
				if g.role != role || g.id != want.streamID || !bytes.Equal(g.data, want.fullADTS[offset:]) {
					t.Fatalf("pending %s played wrong source: %s", op, g.role)
				}
				break
			}
			if len(f.history()) != 0 || len(f.sink.marks) != 0 {
				t.Fatal("canceled render escaped transport")
			}
		})
	}
}

func TestAutoMixPlayerNetworkError(t *testing.T) {
	f := newMixFixture(t, 48000)
	f.a.server.decrypt = func(data []byte, st *trackStream) ([]byte, error) {
		if st.trackID == f.a.streamID && bytes.Equal(data, f.a.adts[1]) {
			return nil, errors.New("fixture fetch failed: " + f.a.url + "?automix_r=fixture-private-grant")
		}
		return data, nil
	}
	f.play(t, true)
	s := waitState(t, f.states, func(s player.State) bool { return s.Error != "" })
	if s.Playing || s.Track.ID != "A" || len(f.history()) != 0 || strings.Contains(s.Error+strings.Join(s.Logs, ""), f.a.server.authToken) || strings.Contains(s.Error+strings.Join(s.Logs, ""), "fixture-private-grant") {
		t.Fatal("network truncation was handled as a cut")
	}
}

func TestAutoMixPlayerRepeatAllWraps(t *testing.T) {
	f := newMixFixture(t, 48000)
	f.tracks = f.tracks[:2]
	if err := f.p.SetRepeat(player.RepeatModeAll); err != nil {
		t.Fatal(err)
	}
	f.play(t, true)

	prefixFrames := int64(playerCutAU*1024 - 2112)
	residual := f.a.pcmRange(t, prefixFrames, prefixFrames+playerResidual)
	if !bytes.Equal(f.waitGET(t, "prefix", f.a.streamID), f.a.fullADTS[:f.a.fullFrames[playerCutAU].start]) {
		t.Fatal("repeat-all invalidated the committed A prefix")
	}
	if !bytes.Equal(f.waitGET(t, "bridge", ""), automixWAV(append(bytes.Clone(residual), f.bridge...), 48000)) {
		t.Fatal("repeat-all invalidated the bridge")
	}
	if !bytes.Equal(f.waitGET(t, "remainder", f.b.streamID), f.b.fullADTS[f.b.fullFrames[1].start:]) {
		t.Fatal("repeat-all invalidated the B remainder")
	}
	f.waitTrack(t, "B")
	for want := mixBridge; want <= mixB; want++ {
		if m := awaitCommit(t, f.sink.marks); m.phase != want {
			t.Fatalf("repeat-all phase %d", m.phase)
		}
	}

	if !bytes.Equal(f.waitGET(t, "whole", f.a.streamID), f.a.fullADTS) {
		t.Fatal("repeat-all did not reopen A from its first frame")
	}
	s := f.waitTrack(t, "A")
	if f.p.QueueIndex() != 0 || len(f.history()) != 1 || len(f.requests) != 1 {
		t.Fatalf("repeat-all wrap: index %d, history %v, renders %d", f.p.QueueIndex(), f.history(), len(f.requests))
	}
	select {
	case m := <-f.sink.marks:
		t.Fatalf("wrap restarted AutoMix: %+v", m)
	default:
	}
	if s.Track.ID != "A" {
		t.Fatal("wrap skipped to a different track")
	}
}

func TestAutoMixPlayerExpiredFetchFallback(t *testing.T) {
	f := newMixFixture(t, 48000)
	f.tracks = f.tracks[:2]
	entered := make(chan struct{})
	expired := make(chan struct{})
	release := make(chan struct{})
	var held sync.Once
	var failed atomic.Bool
	f.beforeGET = func(r *http.Request) {
		if r.PathValue("id") == f.b.streamID && !r.URL.Query().Has("automix_r") {
			held.Do(func() {
				close(entered)
				select {
				case <-release:
				case <-r.Context().Done():
				}
			})
		}
	}
	f.a.server.decrypt = func(data []byte, st *trackStream) ([]byte, error) {
		if st.trackID == f.b.streamID && bytes.Equal(data, f.b.adts[0]) && failed.CompareAndSwap(false, true) {
			close(expired)
			return nil, context.DeadlineExceeded
		}
		return data, nil
	}
	f.play(t, true)
	awaitCommit(t, entered)
	awaitCommit(t, expired)
	close(release)

	a := f.waitGET(t, "prefix", f.a.streamID)
	if !bytes.Equal(a, f.a.fullADTS) {
		t.Fatal("expired analysis fetch cut the ordinary A stream")
	}
	b := f.waitGET(t, "whole", f.b.streamID)
	if !bytes.Equal(b, f.b.fullADTS) {
		t.Fatal("expired analysis fetch did not play the ordinary B stream")
	}
	f.waitTrack(t, "B")
	if len(f.history()) != 0 || len(f.requests) != 0 {
		t.Fatalf("expired fetch reached the renderer: history %v, renders %d", f.history(), len(f.requests))
	}
	select {
	case g := <-f.gets:
		t.Fatalf("expired fetch leaked a stale GET: %s %s", g.role, g.id)
	case m := <-f.sink.marks:
		t.Fatalf("expired fetch reached the bridge: %+v", m)
	default:
	}
}
