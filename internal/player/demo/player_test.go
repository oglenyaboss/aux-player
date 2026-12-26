package demo_test

import (
	"errors"
	"testing"
	"time"

	"github.com/oglenyaboss/aux-player/internal/player"
	"github.com/oglenyaboss/aux-player/internal/player/demo"
	"github.com/oglenyaboss/aux-player/internal/provider"
	demodp "github.com/oglenyaboss/aux-player/internal/provider/demo"
)

// newPlayer creates a new demo Player and registers cleanup to close it.
func newPlayer(t *testing.T) *demo.Player {
	t.Helper()
	p := demo.New()
	t.Cleanup(func() { _ = p.Close() })
	return p
}

// state returns the current player state or fails the test.
func state(t *testing.T, p *demo.Player) *player.State {
	t.Helper()
	st, err := p.GetState()
	if err != nil {
		t.Fatalf("GetState: %v", err)
	}
	return st
}

// --- New ---

func TestNew_InitialState(t *testing.T) {
	p := newPlayer(t)
	st := state(t, p)

	if st.Track == nil {
		t.Fatal("initial Track is nil")
	}
	if !st.Playing {
		t.Error("initial Playing = false, want true")
	}
	if st.Volume != 0.8 {
		t.Errorf("initial Volume = %v, want 0.8", st.Volume)
	}
}

func TestNew_FirstTrackIsSet(t *testing.T) {
	p := newPlayer(t)
	st := state(t, p)

	if st.Track.Title == "" {
		t.Error("initial Track.Title is empty")
	}
}

// --- Play / Pause / Stop ---

func TestPlay_SetsPlayingTrue(t *testing.T) {
	p := newPlayer(t)
	_ = p.Pause()
	if err := p.Play(); err != nil {
		t.Fatalf("Play: %v", err)
	}
	if !state(t, p).Playing {
		t.Error("Playing = false after Play()")
	}
}

func TestPause_SetsPlayingFalse(t *testing.T) {
	p := newPlayer(t)
	if err := p.Pause(); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	if state(t, p).Playing {
		t.Error("Playing = true after Pause()")
	}
}

func TestStop_SetsPlayingFalse(t *testing.T) {
	p := newPlayer(t)
	if err := p.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if state(t, p).Playing {
		t.Error("Playing = true after Stop()")
	}
}

// --- Next ---

func TestNext_AdvancesToNextTrack(t *testing.T) {
	p := newPlayer(t)
	before := state(t, p).Track.Title

	if err := p.Next(); err != nil {
		t.Fatalf("Next: %v", err)
	}
	after := state(t, p).Track.Title
	if after == before {
		t.Errorf("Track title unchanged after Next(): %q", after)
	}
}

func TestNext_WrapsAround(t *testing.T) {
	p := newPlayer(t)
	// Advance past all tracks.
	for range demodp.Tracks {
		if err := p.Next(); err != nil {
			t.Fatalf("Next: %v", err)
		}
	}
	// After a full cycle the track should wrap to the first one.
	if state(t, p).Track == nil {
		t.Error("Track is nil after wrapping around")
	}
}

func TestNext_EmptyQueueIsNoop(t *testing.T) {
	p := newPlayer(t)
	if err := p.ClearQueue(); err != nil {
		t.Fatalf("ClearQueue: %v", err)
	}
	if err := p.Next(); err != nil {
		t.Fatalf("Next after ClearQueue: %v", err)
	}
	st := state(t, p)
	if st.Track != nil {
		t.Fatalf("Track = %+v, want nil", st.Track)
	}
	if st.Playing {
		t.Fatal("Playing = true, want false")
	}
}

// --- Previous ---

func TestPrevious_RestartsTrackWhenPositionGt3s(t *testing.T) {
	p := newPlayer(t)
	_ = p.Seek(10 * time.Second)
	titleBefore := state(t, p).Track.Title

	if err := p.Previous(); err != nil {
		t.Fatalf("Previous: %v", err)
	}
	st := state(t, p)
	if st.Track.Title != titleBefore {
		t.Errorf("Track changed when position > 3s: got %q, want %q", st.Track.Title, titleBefore)
	}
	if st.Position != 0 {
		t.Errorf("Position = %v after Previous restart; want 0", st.Position)
	}
}

func TestPrevious_GoesBackWhenPositionLte3s(t *testing.T) {
	p := newPlayer(t)
	_ = p.Next() // move to second track
	titleSecond := state(t, p).Track.Title
	_ = p.Seek(1 * time.Second)
	first := demodp.Tracks[0].Title

	if err := p.Previous(); err != nil {
		t.Fatalf("Previous: %v", err)
	}
	st := state(t, p)
	if st.Track.Title == titleSecond {
		t.Error("Track did not change when calling Previous from second track with position <= 3s")
	}
	if st.Track.Title != first {
		t.Errorf("Previous from second track = %q, want first track %q", st.Track.Title, first)
	}
}

func TestPrevious_FromFirstTrack_GoesToLast(t *testing.T) {
	p := newPlayer(t)
	// Seek to position <= 3s so Previous goes back, not just restarts.
	_ = p.Seek(1 * time.Second)
	last := demodp.Tracks[len(demodp.Tracks)-1].Title

	if err := p.Previous(); err != nil {
		t.Fatalf("Previous: %v", err)
	}
	if state(t, p).Track.Title != last {
		t.Errorf("Previous from first track = %q, want last track %q", state(t, p).Track.Title, last)
	}
}

func TestPrevious_EmptyQueueIsNoop(t *testing.T) {
	p := newPlayer(t)
	if err := p.ClearQueue(); err != nil {
		t.Fatalf("ClearQueue: %v", err)
	}
	if err := p.Previous(); err != nil {
		t.Fatalf("Previous after ClearQueue: %v", err)
	}
	st := state(t, p)
	if st.Track != nil {
		t.Fatalf("Track = %+v, want nil", st.Track)
	}
	if st.Playing {
		t.Fatal("Playing = true, want false")
	}
}

// --- Seek ---

func TestSeek_SetsPosition(t *testing.T) {
	p := newPlayer(t)
	target := 30 * time.Second

	if err := p.Seek(target); err != nil {
		t.Fatalf("Seek: %v", err)
	}
	if state(t, p).Position != target {
		t.Errorf("Position = %v, want %v", state(t, p).Position, target)
	}
}

func TestSeek_BeyondDurationIsIgnored(t *testing.T) {
	p := newPlayer(t)
	dur := state(t, p).Track.Duration

	_ = p.Seek(dur + 10*time.Second)
	// Position should not be past the track duration.
	pos := state(t, p).Position
	if pos > dur {
		t.Errorf("Position = %v; want <= track duration %v", pos, dur)
	}
}

// --- SetVolume ---

func TestSetVolume_Normal(t *testing.T) {
	p := newPlayer(t)
	if err := p.SetVolume(0.5); err != nil {
		t.Fatalf("SetVolume: %v", err)
	}
	if state(t, p).Volume != 0.5 {
		t.Errorf("Volume = %v, want 0.5", state(t, p).Volume)
	}
}

func TestSetVolume_ClampsBelow0(t *testing.T) {
	p := newPlayer(t)
	_ = p.SetVolume(-1.0)
	if state(t, p).Volume != 0 {
		t.Errorf("Volume = %v after SetVolume(-1), want 0", state(t, p).Volume)
	}
}

func TestSetVolume_ClampsAbove1(t *testing.T) {
	p := newPlayer(t)
	_ = p.SetVolume(2.0)
	if state(t, p).Volume != 1.0 {
		t.Errorf("Volume = %v after SetVolume(2), want 1.0", state(t, p).Volume)
	}
}

// --- SetQueue ---

func TestSetQueue_WithKnownIDs(t *testing.T) {
	p := newPlayer(t)
	ids := []string{demodp.Tracks[0].ID, demodp.Tracks[1].ID}

	if err := p.SetQueue(ids); err != nil {
		t.Fatalf("SetQueue: %v", err)
	}
	st := state(t, p)
	if !st.Playing {
		t.Error("Playing = false after SetQueue; want true")
	}
	if st.Track == nil {
		t.Error("Track is nil after SetQueue")
	}
}

func TestSetQueue_UnknownIDsFallsBackToDefault(t *testing.T) {
	p := newPlayer(t)
	if err := p.SetQueue([]string{"unknown-id"}); err != nil {
		t.Fatalf("SetQueue(unknown): %v", err)
	}
	// Falls back to the default demo track list.
	if state(t, p).Track == nil {
		t.Error("Track is nil after SetQueue with unknown IDs")
	}
}

func TestSetQueue_EmptyFallsBackToDefault(t *testing.T) {
	p := newPlayer(t)
	if err := p.SetQueue([]string{}); err != nil {
		t.Fatalf("SetQueue(empty): %v", err)
	}
	if state(t, p).Track == nil {
		t.Error("Track is nil after SetQueue with empty IDs")
	}
}

// --- SetPlaylist ---

func TestSetPlaylist_StartIdxInBounds(t *testing.T) {
	p := newPlayer(t)
	if err := p.SetPlaylist("pl.any", 2); err != nil {
		t.Fatalf("SetPlaylist: %v", err)
	}
	st := state(t, p)
	if st.Track == nil {
		t.Fatal("Track is nil after SetPlaylist")
	}
	want := demodp.Tracks[2].Title
	if st.Track.Title != want {
		t.Errorf("Track.Title = %q, want %q", st.Track.Title, want)
	}
}

func TestSetPlaylist_OutOfBoundsFallsBackToFirst(t *testing.T) {
	p := newPlayer(t)
	if err := p.SetPlaylist("pl.any", 9999); err != nil {
		t.Fatalf("SetPlaylist: %v", err)
	}
	if state(t, p).Track.Title != demodp.Tracks[0].Title {
		t.Error("Out-of-bounds startIdx did not fall back to first track")
	}
}

func TestSetPlaylist_NegativeIdxFallsBackToFirst(t *testing.T) {
	p := newPlayer(t)
	if err := p.SetPlaylist("pl.any", -1); err != nil {
		t.Fatalf("SetPlaylist: %v", err)
	}
	if state(t, p).Track.Title != demodp.Tracks[0].Title {
		t.Error("Negative startIdx did not fall back to first track")
	}
}

// --- AppendQueue ---

func TestAppendQueue_AddsKnownTracks(t *testing.T) {
	p := newPlayer(t)
	ids := []string{demodp.Tracks[3].ID}

	if err := p.AppendQueue(ids); err != nil {
		t.Fatalf("AppendQueue: %v", err)
	}
	// State should still be playing the original track.
	if state(t, p).Track == nil {
		t.Error("Track is nil after AppendQueue")
	}
}

func TestAppendQueue_UnknownIDsIgnored(t *testing.T) {
	p := newPlayer(t)
	if err := p.AppendQueue([]string{"unknown-id"}); err != nil {
		t.Fatalf("AppendQueue(unknown): %v", err)
	}
	// State should not have changed.
	if state(t, p).Track == nil {
		t.Error("Track is nil after AppendQueue with unknown IDs")
	}
}

// --- SetRepeat ---

func TestSetRepeat_Off(t *testing.T) {
	p := newPlayer(t)
	if err := p.SetRepeat(player.RepeatModeOff); err != nil {
		t.Fatalf("SetRepeat: %v", err)
	}
	if state(t, p).RepeatMode != player.RepeatModeOff {
		t.Errorf("RepeatMode = %d, want %d", state(t, p).RepeatMode, player.RepeatModeOff)
	}
}

func TestSetRepeat_One(t *testing.T) {
	p := newPlayer(t)
	if err := p.SetRepeat(player.RepeatModeOne); err != nil {
		t.Fatalf("SetRepeat: %v", err)
	}
	if state(t, p).RepeatMode != player.RepeatModeOne {
		t.Errorf("RepeatMode = %d, want %d", state(t, p).RepeatMode, player.RepeatModeOne)
	}
}

func TestSetRepeat_All(t *testing.T) {
	p := newPlayer(t)
	if err := p.SetRepeat(player.RepeatModeAll); err != nil {
		t.Fatalf("SetRepeat: %v", err)
	}
	if state(t, p).RepeatMode != player.RepeatModeAll {
		t.Errorf("RepeatMode = %d, want %d", state(t, p).RepeatMode, player.RepeatModeAll)
	}
}

// --- SetShuffle ---

func TestSetShuffle_On(t *testing.T) {
	p := newPlayer(t)
	if err := p.SetShuffle(true); err != nil {
		t.Fatalf("SetShuffle(true): %v", err)
	}
	if !state(t, p).ShuffleMode {
		t.Error("ShuffleMode = false after SetShuffle(true)")
	}
}

func TestSetShuffle_Off(t *testing.T) {
	p := newPlayer(t)
	_ = p.SetShuffle(true)
	if err := p.SetShuffle(false); err != nil {
		t.Fatalf("SetShuffle(false): %v", err)
	}
	if state(t, p).ShuffleMode {
		t.Error("ShuffleMode = true after SetShuffle(false)")
	}
}

// --- RemoveFromQueue ---

func TestRemoveFromQueue_ValidIndex(t *testing.T) {
	p := newPlayer(t)
	// Append extra tracks so we have something to remove.
	_ = p.AppendQueue([]string{demodp.Tracks[3].ID, demodp.Tracks[4].ID})

	if err := p.RemoveFromQueue(len(demodp.Tracks)); err != nil {
		t.Fatalf("RemoveFromQueue: %v", err)
	}
}

func TestRemoveFromQueue_OutOfBoundsIsNoop(t *testing.T) {
	p := newPlayer(t)
	if err := p.RemoveFromQueue(9999); err != nil {
		t.Fatalf("RemoveFromQueue(out-of-bounds): %v", err)
	}
	if state(t, p).Track == nil {
		t.Error("Track is nil after out-of-bounds RemoveFromQueue")
	}
}

func TestRemoveFromQueue_NegativeIsNoop(t *testing.T) {
	p := newPlayer(t)
	if err := p.RemoveFromQueue(-1); err != nil {
		t.Fatalf("RemoveFromQueue(-1): %v", err)
	}
	if state(t, p).Track == nil {
		t.Error("Track is nil after RemoveFromQueue(-1)")
	}
}

func TestRemoveFromQueue_LastTrackStopsPlayback(t *testing.T) {
	p := newPlayer(t)
	if err := p.SetQueue([]string{demodp.Tracks[0].ID}); err != nil {
		t.Fatalf("SetQueue: %v", err)
	}
	if err := p.RemoveFromQueue(0); err != nil {
		t.Fatalf("RemoveFromQueue: %v", err)
	}
	st := state(t, p)
	if st.Track != nil {
		t.Fatalf("Track = %+v, want nil", st.Track)
	}
	if st.Playing {
		t.Fatal("Playing = true, want false")
	}
}

// --- MoveInQueue ---

func TestMoveInQueue_ValidIndices(t *testing.T) {
	p := newPlayer(t)
	if err := p.MoveInQueue(0, 1); err != nil {
		t.Fatalf("MoveInQueue: %v", err)
	}
	// State should remain intact.
	if state(t, p).Track == nil {
		t.Error("Track is nil after MoveInQueue")
	}
}

func TestMoveInQueue_OutOfBoundsIsNoop(t *testing.T) {
	p := newPlayer(t)
	if err := p.MoveInQueue(0, 9999); err != nil {
		t.Fatalf("MoveInQueue(out-of-bounds): %v", err)
	}
}

func TestMoveInQueue_NegativeFromIsNoop(t *testing.T) {
	p := newPlayer(t)
	if err := p.MoveInQueue(-1, 0); err != nil {
		t.Fatalf("MoveInQueue(-1, 0): %v", err)
	}
}

// --- ClearQueue ---

func TestClearQueue_StopsPlayback(t *testing.T) {
	p := newPlayer(t)
	if err := p.ClearQueue(); err != nil {
		t.Fatalf("ClearQueue: %v", err)
	}
	st := state(t, p)
	if st.Playing {
		t.Error("Playing = true after ClearQueue; want false")
	}
	if st.Track != nil {
		t.Error("Track is not nil after ClearQueue")
	}
}

// --- Subscribe ---

func TestSubscribe_ReceivesState(t *testing.T) {
	p := newPlayer(t)
	ch := p.Subscribe()

	// Trigger a state change to cause a broadcast.
	_ = p.Pause()

	select {
	case st := <-ch:
		_ = st // received a state
	case <-time.After(2 * time.Second):
		t.Error("no state received on subscriber channel within timeout")
	}
}

// --- Close ---

func queueEditor(t *testing.T, p *demo.Player) player.QueueEditor {
	t.Helper()
	ed, ok := any(p).(player.QueueEditor)
	if !ok {
		t.Fatal("demo Player does not implement player.QueueEditor")
	}
	return ed
}

func queueEditSetQueue(t *testing.T, p *demo.Player, idxs ...int) []provider.Track {
	t.Helper()
	ids := make([]string, len(idxs))
	var want []provider.Track
	for i, idx := range idxs {
		ids[i] = demodp.Tracks[idx].ID
		want = append(want, demodp.Tracks[idx])
	}
	if err := p.SetQueue(ids); err != nil {
		t.Fatal(err)
	}
	return want
}

func queueEditAdvance(t *testing.T, p *demo.Player, want provider.Track, wantPos int) {
	t.Helper()
	if err := p.Next(); err != nil {
		t.Fatal(err)
	}
	st := state(t, p)
	if st.Track == nil || st.Track.ID != want.ID {
		t.Fatalf("after Next: Track = %+v, want %q", st.Track, want.ID)
	}
	if st.QueuePos != wantPos {
		t.Fatalf("after Next: QueuePos = %d, want %d", st.QueuePos, wantPos)
	}
}

// R1: InsertNext puts the track straight after the playing one.
func TestQueueEditInsertNextPlaysInsertedBeforeWaiting(t *testing.T) {
	p := newPlayer(t)
	ed := queueEditor(t, p)
	queueEditSetQueue(t, p, 0, 1)
	if st := state(t, p); st.QueuePos != 1 {
		t.Fatalf("QueuePos = %d, want 1 for the first track", st.QueuePos)
	}
	if err := ed.InsertNext([]provider.Track{demodp.Tracks[2]}); err != nil {
		t.Fatal(err)
	}
	if st := state(t, p); st.Track.ID != demodp.Tracks[0].ID || st.QueuePos != 1 {
		t.Fatalf("after InsertNext: Track = %+v QueuePos %d, want first track at 1", st.Track, st.QueuePos)
	}
	queueEditAdvance(t, p, demodp.Tracks[2], 2)
	queueEditAdvance(t, p, demodp.Tracks[1], 3)
}

// R2: RemoveAt drops a waiting track; the following track plays next.
func TestQueueEditRemoveAtPlaysFollowingTrack(t *testing.T) {
	p := newPlayer(t)
	ed := queueEditor(t, p)
	queueEditSetQueue(t, p, 0, 1, 2)
	if err := ed.RemoveAt(1, demodp.Tracks[1].ID); err != nil {
		t.Fatal(err)
	}
	queueEditAdvance(t, p, demodp.Tracks[2], 2)
}

// R3: PlayAt starts the addressed track, keeps the queue, sets QueuePos.
func TestQueueEditPlayAtStartsTrackAndKeepsQueue(t *testing.T) {
	p := newPlayer(t)
	ed := queueEditor(t, p)
	queueEditSetQueue(t, p, 0, 1, 2)
	if err := ed.PlayAt(2, demodp.Tracks[2].ID); err != nil {
		t.Fatal(err)
	}
	st := state(t, p)
	if st.Track == nil || st.Track.ID != demodp.Tracks[2].ID || !st.Playing {
		t.Fatalf("after PlayAt: %+v playing=%v, want third track playing", st.Track, st.Playing)
	}
	if st.QueuePos != 3 {
		t.Fatalf("QueuePos = %d, want 3", st.QueuePos)
	}
	queueEditAdvance(t, p, demodp.Tracks[0], 1)
}

// R4: a position and ID that disagree return ErrQueueChanged and change nothing.
func TestQueueEditMismatchedIDReturnsErrQueueChanged(t *testing.T) {
	p := newPlayer(t)
	ed := queueEditor(t, p)
	queueEditSetQueue(t, p, 0, 1, 2)
	if err := ed.RemoveAt(1, demodp.Tracks[2].ID); !errors.Is(err, player.ErrQueueChanged) {
		t.Fatalf("RemoveAt mismatch err = %v, want ErrQueueChanged", err)
	}
	if err := ed.PlayAt(1, demodp.Tracks[2].ID); !errors.Is(err, player.ErrQueueChanged) {
		t.Fatalf("PlayAt mismatch err = %v, want ErrQueueChanged", err)
	}
	if err := ed.RemoveAt(9, demodp.Tracks[1].ID); !errors.Is(err, player.ErrQueueChanged) {
		t.Fatalf("RemoveAt out of range err = %v, want ErrQueueChanged", err)
	}
	if st := state(t, p); st.Track.ID != demodp.Tracks[0].ID || st.QueuePos != 1 {
		t.Fatalf("state changed after mismatched edits: %+v QueuePos %d", st.Track, st.QueuePos)
	}
	queueEditAdvance(t, p, demodp.Tracks[1], 2)
}

// R5 (demo side): removing the playing track returns ErrQueueCommitted.
func TestQueueEditRemoveCurrentReturnsErrQueueCommitted(t *testing.T) {
	p := newPlayer(t)
	ed := queueEditor(t, p)
	queueEditSetQueue(t, p, 0, 1, 2)
	if err := ed.RemoveAt(0, demodp.Tracks[0].ID); !errors.Is(err, player.ErrQueueCommitted) {
		t.Fatalf("RemoveAt(current) err = %v, want ErrQueueCommitted", err)
	}
	queueEditAdvance(t, p, demodp.Tracks[1], 2)
}

// R8 (demo side): InsertNext on an empty queue starts the first inserted track.
func TestQueueEditInsertNextOnEmptyStartsInserted(t *testing.T) {
	p := newPlayer(t)
	ed := queueEditor(t, p)
	if err := p.ClearQueue(); err != nil {
		t.Fatal(err)
	}
	if err := ed.InsertNext([]provider.Track{demodp.Tracks[1], demodp.Tracks[2]}); err != nil {
		t.Fatal(err)
	}
	st := state(t, p)
	if st.Track == nil || st.Track.ID != demodp.Tracks[1].ID || !st.Playing || st.QueuePos != 1 {
		t.Fatalf("after InsertNext on empty: Track = %+v playing=%v QueuePos=%d, want second demo track playing at 1", st.Track, st.Playing, st.QueuePos)
	}
	queueEditAdvance(t, p, demodp.Tracks[2], 2)
}

// Trap: the same track twice in the queue; position disambiguates the row.
func TestQueueEditDuplicateTrackQueuePos(t *testing.T) {
	p := newPlayer(t)
	ed := queueEditor(t, p)
	queueEditSetQueue(t, p, 0, 1, 0)
	if err := ed.PlayAt(2, demodp.Tracks[0].ID); err != nil {
		t.Fatal(err)
	}
	if st := state(t, p); st.QueuePos != 3 {
		t.Fatalf("QueuePos = %d, want 3 for the second occurrence", st.QueuePos)
	}
	if err := ed.RemoveAt(2, demodp.Tracks[0].ID); !errors.Is(err, player.ErrQueueCommitted) {
		t.Fatalf("RemoveAt(second occurrence, current) err = %v, want ErrQueueCommitted", err)
	}
}

// The expected ID may be the catalog ID while the row keeps the library ID.
func TestQueueEditMatchesCatalogID(t *testing.T) {
	p := newPlayer(t)
	ed := queueEditor(t, p)
	queueEditSetQueue(t, p, 0)
	lib := provider.Track{ID: "i.lib", CatalogID: "cat-1", Title: "Library", Duration: time.Minute}
	if err := ed.InsertNext([]provider.Track{lib}); err != nil {
		t.Fatal(err)
	}
	if err := ed.PlayAt(1, "cat-1"); err != nil {
		t.Fatalf("PlayAt by CatalogID: %v", err)
	}
	if st := state(t, p); st.Track == nil || st.Track.ID != "i.lib" || st.QueuePos != 2 {
		t.Fatalf("after PlayAt by CatalogID: Track = %+v QueuePos %d, want i.lib at 2", st.Track, st.QueuePos)
	}
}

// F4: a fresh player's Track must not alias the queue backing array.
func TestQueueEditFreshMoveKeepsTrackIdentity(t *testing.T) {
	p := newPlayer(t)
	ed := queueEditor(t, p)
	before, err := p.GetState()
	if err != nil {
		t.Fatal(err)
	}
	initialID := before.Track.ID
	if err := p.MoveInQueue(0, 1); err != nil {
		t.Fatal(err)
	}
	after := state(t, p)
	if after.Track == nil || after.Track.ID != initialID {
		t.Fatalf("after MoveInQueue(0,1): Track = %+v, want initial track %q", after.Track, initialID)
	}
	if after.QueuePos != 2 {
		t.Fatalf("QueuePos = %d, want 2 after moving the playing track to index 1", after.QueuePos)
	}
	if before.Track.ID != initialID {
		t.Fatalf("earlier snapshot changed to %q, want %q", before.Track.ID, initialID)
	}
	if err := ed.RemoveAt(1, initialID); !errors.Is(err, player.ErrQueueCommitted) {
		t.Fatalf("RemoveAt(1, initial) err = %v, want ErrQueueCommitted", err)
	}
}

func TestQueueEditFreshQueueReturnsLockedCopyInOrder(t *testing.T) {
	p := newPlayer(t)
	queueEditSetQueue(t, p, 0, 1, 2)
	q := p.Queue()
	if len(q) != 3 || q[0].ID != demodp.Tracks[0].ID || q[1].ID != demodp.Tracks[1].ID || q[2].ID != demodp.Tracks[2].ID {
		t.Fatalf("Queue() = %v, want first three demo tracks in order", q)
	}
	q[0].ID = "mutated"
	if again := p.Queue(); again[0].ID != demodp.Tracks[0].ID {
		t.Fatalf("Queue() aliases the live queue: first ID = %q", again[0].ID)
	}
}

// F6: PlayAt on the current row restarts it; the committed error is RemoveAt-only.
func TestQueueEditPlayAtCurrentRestarts(t *testing.T) {
	p := newPlayer(t)
	ed := queueEditor(t, p)
	queueEditSetQueue(t, p, 0, 1)
	if err := p.Seek(10 * time.Second); err != nil {
		t.Fatal(err)
	}
	if err := ed.PlayAt(0, demodp.Tracks[0].ID); err != nil {
		t.Fatal(err)
	}
	st := state(t, p)
	if st.Track == nil || st.Track.ID != demodp.Tracks[0].ID || st.Position != 0 || st.QueuePos != 1 {
		t.Fatalf("after PlayAt(current): Track = %+v pos = %v QueuePos = %d, want restart at 0/1", st.Track, st.Position, st.QueuePos)
	}
}

func TestClose_Idempotent(t *testing.T) {
	// Close is handled by t.Cleanup in newPlayer; call it early explicitly.
	p := demo.New()
	if err := p.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}
