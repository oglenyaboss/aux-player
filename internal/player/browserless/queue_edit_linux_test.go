//go:build linux && cgo

package browserless

import (
	"context"
	"errors"
	"net/http"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/oglenyaboss/aux-player/internal/player"
	"github.com/oglenyaboss/aux-player/internal/provider"
)

func queueEditPlay(t *testing.T, f *mixFixture, on bool, tracks []provider.Track) {
	t.Helper()
	if on {
		if !f.p.AutoMixSupported() {
			t.Fatal("clocked Gst AutoMix sink unavailable before first opt-in")
		}
		f.p.SetAutoMixEnabled(true)
	}
	mux := f.a.server.server.Handler.(*http.ServeMux)
	mux.HandleFunc("GET /stream/{id}/{file}", f.captureGET)
	if err := f.p.SetQueueTracks(tracks); err != nil {
		t.Fatal(err)
	}
}

func queueEditWaitEnded(t *testing.T, f *mixFixture) player.State {
	t.Helper()
	deadline := time.After(7 * time.Second)
	for {
		select {
		case s := <-f.states:
			if s.Track != nil && !s.Playing && !s.Loading {
				return s
			}
		case <-deadline:
			t.Fatal("queue did not end")
		}
	}
}

// R1: InsertNext places the track straight after the playing one; it and
// then the previously waiting track play in order.
func TestQueueEditInsertNextPlaysInsertedBeforeWaiting(t *testing.T) {
	f := newMixFixture(t, 44100)
	queueEditPlay(t, f, false, []provider.Track{f.tracks[0], f.tracks[1]})
	f.waitTrack(t, "A")
	if err := f.p.InsertNext([]provider.Track{f.tracks[2]}); err != nil {
		t.Fatal(err)
	}
	if got := queueEditIDs(f.p.Queue()); !slices.Equal(got, []string{"A", "C", "B"}) {
		t.Fatalf("queue = %v, want [A C B]", got)
	}
	if s := f.waitTrack(t, "C"); s.QueuePos != 2 {
		t.Fatalf("C QueuePos = %d, want 2", s.QueuePos)
	}
	if s := f.waitTrack(t, "B"); s.QueuePos != 3 {
		t.Fatalf("B QueuePos = %d, want 3", s.QueuePos)
	}
}

// R2: RemoveAt drops a waiting track; the next track joins through the
// ordinary gapless path without reopening the sink.
func TestQueueEditRemoveAtPlaysFollowingWithoutReopen(t *testing.T) {
	f := newMixFixture(t, 44100)
	queueEditPlay(t, f, false, f.tracks)
	f.waitTrack(t, "A")
	if err := f.p.RemoveAt(1, "B"); err != nil {
		t.Fatal(err)
	}
	if got := queueEditIDs(f.p.Queue()); !slices.Equal(got, []string{"A", "C"}) {
		t.Fatalf("queue = %v, want [A C]", got)
	}
	if s := f.waitTrack(t, "C"); s.QueuePos != 2 {
		t.Fatalf("C QueuePos = %d, want 2", s.QueuePos)
	}
	if got := f.sink.opens.Load(); got != 1 {
		t.Fatalf("sink PlayURI opens = %d, want 1 (gapless join)", got)
	}
}

// R3: PlayAt starts the addressed track and keeps the queue.
func TestQueueEditPlayAtStartsTrackAndKeepsQueue(t *testing.T) {
	f := newMixFixture(t, 44100)
	queueEditPlay(t, f, false, f.tracks)
	f.waitTrack(t, "A")
	if err := f.p.PlayAt(2, "C"); err != nil {
		t.Fatal(err)
	}
	s := f.waitTrack(t, "C")
	if s.QueuePos != 3 {
		t.Fatalf("C QueuePos = %d, want 3", s.QueuePos)
	}
	if got := queueEditIDs(f.p.Queue()); !slices.Equal(got, []string{"A", "B", "C"}) {
		t.Fatalf("queue = %v, want [A B C]", got)
	}
}

// R4: a position and ID that disagree return ErrQueueChanged, changing nothing.
func TestQueueEditMismatchedIDReturnsErrQueueChanged(t *testing.T) {
	f := newMixFixture(t, 44100)
	queueEditPlay(t, f, false, f.tracks)
	f.waitTrack(t, "A")
	if err := f.p.RemoveAt(1, "C"); !errors.Is(err, player.ErrQueueChanged) {
		t.Fatalf("RemoveAt mismatch err = %v, want ErrQueueChanged", err)
	}
	if err := f.p.PlayAt(1, "C"); !errors.Is(err, player.ErrQueueChanged) {
		t.Fatalf("PlayAt mismatch err = %v, want ErrQueueChanged", err)
	}
	if err := f.p.RemoveAt(9, "B"); !errors.Is(err, player.ErrQueueChanged) {
		t.Fatalf("RemoveAt out of range err = %v, want ErrQueueChanged", err)
	}
	if got := queueEditIDs(f.p.Queue()); !slices.Equal(got, []string{"A", "B", "C"}) {
		t.Fatalf("queue changed after mismatched edits: %v, want [A B C]", got)
	}
	if got := f.p.QueueIndex(); got != 0 {
		t.Fatalf("queue index = %d, want 0 (still on A)", got)
	}
}

func queueEditInstallHoldB(t *testing.T, f *mixFixture) func() {
	t.Helper()
	holdB, releaseB := commitBarrier(t)
	f.sink.beforeBoundary = func(m mixBoundary) {
		if m.phase == mixB {
			<-holdB
		}
	}
	return releaseB
}

func queueEditWaitBridge(t *testing.T, f *mixFixture) {
	t.Helper()
	if m := awaitCommit(t, f.sink.marks); m.phase != mixBridge {
		t.Fatalf("first boundary = %v, want bridge", m.phase)
	}
}

// R5: removing the track AutoMix has committed to returns
// ErrQueueCommitted and changes nothing.
func TestQueueEditRemoveCommittedReturnsErrQueueCommitted(t *testing.T) {
	f := newMixFixture(t, 44100)
	releaseB := queueEditInstallHoldB(t, f)
	queueEditPlay(t, f, true, f.tracks)
	queueEditWaitBridge(t, f)
	if err := f.p.RemoveAt(1, "B"); !errors.Is(err, player.ErrQueueCommitted) {
		t.Fatalf("RemoveAt(committed B) err = %v, want ErrQueueCommitted", err)
	}
	if err := f.p.RemoveAt(0, "A"); !errors.Is(err, player.ErrQueueCommitted) {
		t.Fatalf("RemoveAt(current A) err = %v, want ErrQueueCommitted", err)
	}
	if got := f.p.Queue(); len(got) != 3 {
		t.Fatalf("queue length = %d, want 3 after committed removals", len(got))
	}
	releaseB()
	if s := f.waitTrack(t, "B"); s.QueuePos != 2 {
		t.Fatalf("B QueuePos = %d, want 2", s.QueuePos)
	}
}

// R6: InsertNext while AutoMix is committed to B places the tracks after B;
// they play after B.
func TestQueueEditInsertNextAfterCommittedPlaysAfterIt(t *testing.T) {
	f := newMixFixture(t, 44100)
	releaseB := queueEditInstallHoldB(t, f)
	queueEditPlay(t, f, true, []provider.Track{f.tracks[0], f.tracks[1]})
	queueEditWaitBridge(t, f)
	if err := f.p.InsertNext([]provider.Track{f.tracks[2]}); err != nil {
		t.Fatal(err)
	}
	if got := queueEditIDs(f.p.Queue()); !slices.Equal(got, []string{"A", "B", "C"}) {
		t.Fatalf("queue = %v, want [A B C]", got)
	}
	releaseB()
	if s := f.waitTrack(t, "B"); s.QueuePos != 2 {
		t.Fatalf("B QueuePos = %d, want 2", s.QueuePos)
	}
	if s := f.waitTrack(t, "C"); s.QueuePos != 3 {
		t.Fatalf("C QueuePos = %d, want 3", s.QueuePos)
	}
}

// R7: automatic advance publishes B with QueuePos 2.
func TestQueueEditQueuePosOnAutomaticAdvance(t *testing.T) {
	f := newMixFixture(t, 44100)
	queueEditPlay(t, f, false, []provider.Track{f.tracks[0], f.tracks[1]})
	if s := f.waitTrack(t, "A"); s.QueuePos != 1 {
		t.Fatalf("A QueuePos = %d, want 1", s.QueuePos)
	}
	if s := f.waitTrack(t, "B"); s.QueuePos != 2 {
		t.Fatalf("B QueuePos = %d, want 2", s.QueuePos)
	}
}

// R8: InsertNext on an ended queue starts the first inserted track.
func TestQueueEditInsertNextOnEndedQueueStartsInserted(t *testing.T) {
	f := newMixFixture(t, 44100)
	queueEditPlay(t, f, false, []provider.Track{f.tracks[0]})
	f.waitTrack(t, "A")
	queueEditWaitEnded(t, f)
	if err := f.p.InsertNext([]provider.Track{f.tracks[2]}); err != nil {
		t.Fatal(err)
	}
	if s := f.waitTrack(t, "C"); s.QueuePos != 2 {
		t.Fatalf("C QueuePos = %d, want 2", s.QueuePos)
	}
	if got := queueEditIDs(f.p.Queue()); !slices.Equal(got, []string{"A", "C"}) {
		t.Fatalf("queue = %v, want [A C]", got)
	}
}

func queueEditGatePlayer(size int, wrap bool) (*Player, *AutomixGate, *preparedNext) {
	a, b := provider.Track{ID: "A"}, provider.Track{ID: "B"}
	rows := make([]provider.Track, size)
	i, j := 0, 1
	if wrap {
		i, j = size-1, 0
	}
	rows[i], rows[j] = a, b
	sink := &armDebugSink{}
	prep := &preparedNext{track: b, idx: j, streamURL: "http://127.0.0.1/stream/b/tok.aac"}
	child := &AutomixGate{generation: 2, rate: 44100, server: &StreamServer{}, done: make(chan struct{})}
	g := &AutomixGate{generation: 1, server: child.server, stage: sink.stageMix, frontier: 1, plan: AutomixCommit{CutAU: 1, ChildGeneration: 2}, wav: []byte{1}, done: make(chan struct{})}
	active := &mixPlayback{mixInput: &mixInput{gate: g}, tail: &mixInput{gate: child, prep: prep}}
	cur := a
	p := &Player{queue: rows, idx: i, sink: sink, nextPrep: prep, prefetchPrep: prep, mix: mixState{active: active, enabled: true, sink: sink}}
	p.state.Track = &cur
	p.state.Playing = true
	p.state.QueuePos = i + 1
	if wrap {
		p.state.RepeatMode = player.RepeatModeAll
	}
	return p, g, prep
}

func queueEditCommitGate(t *testing.T, g *AutomixGate) {
	t.Helper()
	g.tryReserve(context.Background(), 2, time.Second, true, false)
	if _, ok := g.Committed(); !ok {
		t.Fatal("test gate did not commit")
	}
}

// F3: inserting after a wraparound commitment must shift the current index too.
func TestQueueEditInsertAfterWrapCommitShiftsCurrent(t *testing.T) {
	p, g, _ := queueEditGatePlayer(2, true)
	queueEditCommitGate(t, g)
	if err := p.InsertNext([]provider.Track{{ID: "C"}}); err != nil {
		t.Fatal(err)
	}
	if got := queueEditIDs(p.Queue()); !slices.Equal(got, []string{"B", "C", "A"}) {
		t.Fatalf("queue = %v, want [B C A]", got)
	}
	st, _ := p.GetState()
	if st.QueuePos != 3 || p.QueueIndex() != 2 {
		t.Fatalf("A QueuePos = %d idx = %d, want 3 and 2", st.QueuePos, p.QueueIndex())
	}
	if err := p.RemoveAt(2, "A"); !errors.Is(err, player.ErrQueueCommitted) {
		t.Fatalf("RemoveAt(current A after wrap insert) err = %v, want ErrQueueCommitted", err)
	}
}

// InsertNextAt reports the exact landing index after a wraparound
// commitment, where the insert shifts the playing row one place back.
func TestQueueEditInsertNextAtWrapReportsLanding(t *testing.T) {
	p, g, _ := queueEditGatePlayer(2, true)
	queueEditCommitGate(t, g)
	idx, err := p.InsertNextAt([]provider.Track{{ID: "C"}})
	if err != nil {
		t.Fatal(err)
	}
	if idx != 1 {
		t.Fatalf("InsertNextAt index = %d, want 1", idx)
	}
	if got := queueEditIDs(p.Queue()); !slices.Equal(got, []string{"B", "C", "A"}) {
		t.Fatalf("queue = %v, want [B C A]", got)
	}
	if st, _ := p.GetState(); st.QueuePos != 3 {
		t.Fatalf("A QueuePos = %d, want 3", st.QueuePos)
	}
}

// InsertNextAt reports the exact landing index after a committed
// successor, and InsertNext keeps delegating to it.
func TestQueueEditInsertNextAtCommittedReportsLanding(t *testing.T) {
	p, g, _ := queueEditGatePlayer(2, false)
	queueEditCommitGate(t, g)
	idx, err := p.InsertNextAt([]provider.Track{{ID: "C"}})
	if err != nil {
		t.Fatal(err)
	}
	if idx != 2 {
		t.Fatalf("InsertNextAt index = %d, want 2", idx)
	}
	if got := queueEditIDs(p.Queue()); !slices.Equal(got, []string{"A", "B", "C"}) {
		t.Fatalf("queue = %v, want [A B C]", got)
	}
	if err := p.InsertNext([]provider.Track{{ID: "D"}}); err != nil {
		t.Fatal(err)
	}
	if got := queueEditIDs(p.Queue()); !slices.Equal(got, []string{"A", "B", "D", "C"}) {
		t.Fatalf("queue after InsertNext = %v, want [A B D C]", got)
	}
}

func queueEditRaceEdit(t *testing.T, p *Player, g *AutomixGate, edit func() error) error {
	t.Helper()
	g.mu.Lock()
	result := make(chan error, 1)
	go func() { result <- edit() }()
	for p.mu.TryLock() {
		p.mu.Unlock()
		runtime.Gosched()
	}
	g.mu.Unlock()
	runtime.Gosched()
	g.tryReserve(context.Background(), 2, time.Second, true, false)
	select {
	case err := <-result:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("queue edit deadlocked against gate commit")
		return nil
	}
}

// F2: withdrawal and gate commitment are atomic; the loser changes nothing.
func TestQueueEditCommitRaceRemoveAt(t *testing.T) {
	for range 30 {
		p, g, prep := queueEditGatePlayer(15000, false)
		err := queueEditRaceEdit(t, p, g, func() error { return p.RemoveAt(1, "B") })
		_, committed := g.Committed()
		if committed {
			if !errors.Is(err, player.ErrQueueCommitted) {
				t.Fatalf("committed B but RemoveAt err = %v, want ErrQueueCommitted", err)
			}
			if prep.removed || p.Queue()[1].ID != "B" {
				t.Fatalf("committed B removed: prep.removed=%v queue[1]=%q", prep.removed, p.Queue()[1].ID)
			}
		} else if err != nil || !prep.removed {
			t.Fatalf("disarmed B but RemoveAt err = %v prep.removed = %v, want success", err, prep.removed)
		}
	}
}

func TestQueueEditCommitRaceInsertNext(t *testing.T) {
	for range 30 {
		p, g, prep := queueEditGatePlayer(15000, false)
		err := queueEditRaceEdit(t, p, g, func() error { return p.InsertNext([]provider.Track{{ID: "C"}}) })
		if err != nil {
			t.Fatal(err)
		}
		_, committed := g.Committed()
		q := p.Queue()
		if committed {
			if q[1].ID != "B" || q[2].ID != "C" || prep.idx != 1 {
				t.Fatalf("committed B jumped over: queue[1:3] = %q,%q prep.idx = %d, want B,C,1", q[1].ID, q[2].ID, prep.idx)
			}
		} else if q[1].ID != "C" || prep.idx != 2 {
			t.Fatalf("disarmed B: queue[1] = %q prep.idx = %d, want C,2", q[1].ID, prep.idx)
		}
	}
}

// R8: InsertNext on an empty queue starts the first inserted track.
func TestQueueEditInsertNextOnEmptyQueueStartsInserted(t *testing.T) {
	f := newMixFixture(t, 44100)
	queueEditPlay(t, f, false, nil)
	if err := f.p.InsertNext([]provider.Track{f.tracks[0], f.tracks[1]}); err != nil {
		t.Fatal(err)
	}
	if s := f.waitTrack(t, "A"); s.QueuePos != 1 {
		t.Fatalf("A QueuePos = %d, want 1", s.QueuePos)
	}
	if s := f.waitTrack(t, "B"); s.QueuePos != 2 {
		t.Fatalf("B QueuePos = %d, want 2", s.QueuePos)
	}
}
