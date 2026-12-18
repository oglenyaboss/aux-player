//go:build linux && cgo

package browserless

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/oglenyaboss/aux-player/internal/automix"
	"github.com/oglenyaboss/aux-player/internal/player"
)

func waitNonATrack(t *testing.T, f *mixFixture, timeout time.Duration) player.State {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case s := <-f.states:
			if s.Error != "" {
				t.Fatal(s.Error)
			}
			if s.Playing && s.Track != nil && s.Track.ID != "A" {
				return s
			}
		case <-deadline:
			t.Fatal("timeout waiting for a non-A track")
		}
	}
}

func TestReplayFixShortCarriedPrefixFallsBackOrdinary(t *testing.T) {
	f, _ := replayLongSeekFixture(t)
	orig := f.render
	f.render = func(ctx context.Context, req automix.Req) (automix.TransitionResult, error) {
		r, e := orig(ctx, req)
		r.AStartSample = 203*1024 - 2112 + playerResidual
		return r, e
	}
	f.play(t, true)
	awaitCommit(t, f.requests)
	waitReplayHint(t, f.p, 203*1024-2112)
	if err := f.p.Seek(4270 * time.Millisecond); err != nil {
		t.Fatal(err)
	}
	f.p.mu.RLock()
	m := f.p.mix.active
	f.p.mu.RUnlock()
	if m == nil {
		t.Fatal("near-cut seek lost the mix")
	}
	select {
	case <-m.gate.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("short carried prefix stalled the gate")
	}
	if reason, won := m.gate.outcome(); won {
		t.Fatalf("short carried prefix staged with no runway: reason=%s", reason)
	}
	s := waitNonATrack(t, f, 15*time.Second)
	if s.Track.ID != "B" {
		t.Fatalf("ordinary fallback reached %s, want B", s.Track.ID)
	}
}

func TestReplayFixPausedRemoveCarriedPlaysC(t *testing.T) {
	f, _ := replayLongSeekFixture(t)
	f.play(t, true)
	awaitCommit(t, f.requests)
	waitReplayHint(t, f.p, 260*1024-2112)
	if err := f.p.Pause(); err != nil {
		t.Fatal(err)
	}
	if err := f.p.Seek(time.Second); err != nil {
		t.Fatal(err)
	}
	_ = f.p.RemoveFromQueue(1)
	f.p.mu.RLock()
	m := f.p.mix.active
	var tail *mixInput
	published := false
	if m != nil {
		tail = m.tail
		_, published = m.gate.Published()
	}
	f.p.mu.RUnlock()
	if m == nil {
		t.Fatal("paused seek lost the mix")
	}
	if published || tail != nil {
		t.Fatalf("removed carried B still installed: published=%v tail=%v", published, tail != nil)
	}
	if err := f.p.Play(); err != nil {
		t.Fatal(err)
	}
	s := waitNonATrack(t, f, 15*time.Second)
	if s.Track.ID != "C" {
		t.Fatalf("after removing B reached %s, want C", s.Track.ID)
	}
	if idx := f.p.QueueIndex(); idx != 1 {
		t.Fatalf("C index = %d, want 1 in [A C]", idx)
	}
}

func TestReplayFixDuplicateSeekUsesRemainingOccurrence(t *testing.T) {
	f, _ := replayLongSeekFixture(t)
	f.tracks[2] = f.tracks[1]
	f.play(t, true)
	awaitCommit(t, f.requests)
	waitReplayHint(t, f.p, 260*1024-2112)
	f.p.mu.RLock()
	g0 := f.p.mix.active.gate
	f.p.mu.RUnlock()
	<-g0.Done()
	if _, won := g0.outcome(); !won {
		t.Fatal("initial transition not staged")
	}
	_ = f.p.RemoveFromQueue(1)
	if err := f.p.Seek(4500 * time.Millisecond); err != nil {
		t.Fatal(err)
	}
	f.waitTrack(t, "B")
	if idx := f.p.QueueIndex(); idx != 1 {
		t.Fatalf("remaining B index = %d, want 1", idx)
	}
}

func TestReplayFixCarriedDigestDetectsChangedA(t *testing.T) {
	f, _ := replayLongSeekFixture(t)
	alt := newAutomixToneFixture(t, f.a.server, 48000, []int{100}, 810)
	f.play(t, true)
	awaitCommit(t, f.requests)
	waitReplayHint(t, f.p, 260*1024-2112)
	f.p.mu.RLock()
	g0 := f.p.mix.active.gate
	f.p.mu.RUnlock()
	<-g0.Done()
	if _, won := g0.outcome(); !won {
		t.Fatal("initial transition not staged")
	}
	f.a.adts[2] = alt.adts[0]
	if err := f.p.Seek(4500 * time.Millisecond); err != nil {
		t.Fatal(err)
	}
	f.p.mu.RLock()
	m := f.p.mix.active
	f.p.mu.RUnlock()
	if m == nil {
		t.Fatal("seek lost the mix")
	}
	select {
	case <-m.gate.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("carried gate never finished")
	}
	reason, won := m.gate.outcome()
	if won {
		t.Fatal("changed A segment staged the stale carried bridge")
	}
	if reason != finishSourceChanged {
		t.Fatalf("changed A segment reason = %s, want %s", reason, finishSourceChanged)
	}
}

func TestReplayFixCarriedFractionalTerminalStages(t *testing.T) {
	f, _ := replayLongSeekFixture(t)
	st := f.a.server.streams[f.a.streamID]
	st.segments[len(st.segments)-1].duration -= 0.005
	st.totalDur -= 5 * time.Millisecond
	f.a.duration = st.totalDur
	f.play(t, true)
	awaitCommit(t, f.requests)
	waitReplayHint(t, f.p, 260*1024-2112)
	f.p.mu.RLock()
	g0 := f.p.mix.active.gate
	f.p.mu.RUnlock()
	<-g0.Done()
	if _, won := g0.outcome(); !won {
		t.Fatal("initial transition not staged")
	}
	if err := f.p.Seek(4500 * time.Millisecond); err != nil {
		t.Fatal(err)
	}
	f.p.mu.RLock()
	m := f.p.mix.active
	f.p.mu.RUnlock()
	if m == nil {
		t.Fatal("seek lost the mix")
	}
	select {
	case <-m.gate.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("carried fractional gate never finished")
	}
	if reason, won := m.gate.outcome(); !won {
		t.Fatalf("unchanged fractional carry did not stage: reason=%s", reason)
	}
	s := f.waitTrack(t, "B")
	if s.Position != samplesDuration(playerResume, 48000) {
		t.Fatalf("fractional carry resume position = %v", s.Position)
	}
}

func TestReplayFixDisablePreparedCarryGapless(t *testing.T) {
	f := newMixFixture(t, 48000)
	f.tracks = f.tracks[:2]
	f.play(t, true)
	awaitCommit(t, f.requests)
	waitReplayHint(t, f.p, playerCutAU*1024-2112)
	if err := f.p.Seek(0); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	ready := false
	for time.Now().Before(deadline) {
		f.p.mu.RLock()
		ready = f.p.nextPrep != nil
		f.p.mu.RUnlock()
		if ready {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if !ready {
		t.Fatal("B prefetch never completed after seek")
	}
	f.p.mu.RLock()
	_, published := f.p.mix.active.gate.Published()
	_, committed := f.p.mix.active.gate.Committed()
	f.p.mu.RUnlock()
	if !published || committed {
		t.Fatalf("disable precondition: published=%v committed=%v", published, committed)
	}
	f.p.SetAutoMixEnabled(false)
	f.waitTrack(t, "B")
	if opens := f.sink.opens.Load(); opens != 0 {
		t.Fatalf("manual PlayURI calls after disable = %d, want gapless 0", opens)
	}
}

func TestReplayFixNullAudioPerTestLifetime(t *testing.T) {
	orig, had := os.LookupEnv("AUX_NULL_AUDIO")
	_ = os.Unsetenv("AUX_NULL_AUDIO")
	t.Cleanup(func() {
		if had {
			_ = os.Setenv("AUX_NULL_AUDIO", orig)
		} else {
			_ = os.Unsetenv("AUX_NULL_AUDIO")
		}
	})
	t.Run("first", func(t *testing.T) {
		_ = newMixFixture(t, 48000)
	})
	if got := os.Getenv("AUX_NULL_AUDIO"); got != "" {
		t.Fatalf("env after first fixture cleanup = %q, want unset", got)
	}
	t.Run("second", func(t *testing.T) {
		_ = newNullMixFixture(t, 48000)
		if got := os.Getenv("AUX_NULL_AUDIO"); got != "1" {
			t.Fatalf("second fixture null audio env = %q, want 1", got)
		}
	})
}
