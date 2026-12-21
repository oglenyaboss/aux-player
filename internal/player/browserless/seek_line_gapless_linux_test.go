//go:build linux && cgo

package browserless

import (
	"testing"
	"time"
)

// F2: after a playing line jump re-stages the prepared successor, the
// ordinary sink must not pair that queued URI with the new primary
// stream's STREAM_START. B promotes only when B itself starts, at the
// end of the re-opened A, gaplessly and without a fresh open.
func TestSeekLinePlayingJumpDoesNotPromoteSuccessorOnPrimaryStart(t *testing.T) {
	f := newSeekLineFixture(t, false, []int{258, 258, 258, 258}, []int{100, 100}, 900)
	initial := f.play(t, false)
	gen := initial.Generation
	prep := f.waitNextPrepared(t)
	opensAtStart := f.sink.opens.Load()

	const target = 21500 * time.Millisecond
	start := time.Now()
	if err := f.p.SeekLineWithID(gen, target, 12); err != nil {
		t.Fatal(err)
	}

	time.Sleep(600 * time.Millisecond)
	s, _ := f.p.GetState()
	if s.Track == nil || s.Track.ID != "A" || s.Generation != gen || f.p.QueueIndex() != 0 {
		t.Fatalf("successor promoted on primary start: track=%v gen=%d want gen=%d queueIndex=%d after %v",
			s.Track, s.Generation, gen, f.p.QueueIndex(), time.Since(start))
	}
	if !s.Playing {
		t.Fatalf("playing jump not playing after %v: %+v", time.Since(start), s)
	}

	_ = f.p.Pause()
	streams := f.recordings(t)
	if len(streams) == 0 {
		t.Fatal("no recorded streams after playing jump")
	}
	seekLineMatchPresented(t, streams[len(streams)-1], seekLineRef(f.a.decoded), f.a.rate, target)
	if s, _ := f.p.GetState(); s.Track == nil || s.Track.ID != "A" {
		t.Fatalf("track changed while paused after jump: %v", s.Track)
	}

	if err := f.p.Play(); err != nil {
		t.Fatal(err)
	}
	promoted := f.waitTrack(t, "B")
	if elapsed := time.Since(start); elapsed < 1800*time.Millisecond {
		t.Fatalf("B promoted after %v, want gapless at end of A (~2.4s after jump)", elapsed)
	}
	if promoted.Generation == gen {
		t.Fatalf("B promoted without a new generation: %d", promoted.Generation)
	}
	if opens := f.sink.opens.Load(); opens != opensAtStart {
		t.Fatalf("B started via %d ordinary PlayURI opens, want %d (gapless staging)", opens, opensAtStart)
	}
	f.assertQueue(t, "B", 1)
	_ = prep
}
