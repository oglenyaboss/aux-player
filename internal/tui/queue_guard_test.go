package tui

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/oglenyaboss/aux-player/internal/player"
	"github.com/oglenyaboss/aux-player/internal/provider"
	"github.com/oglenyaboss/aux-player/internal/stage"
	"github.com/oglenyaboss/aux-player/internal/vibeai"
)

// liveNextPlayer gives the fake a Next that moves its cursor, like a real engine.
type liveNextPlayer struct{ *queueEditorFake }

func (f *liveNextPlayer) Next() error {
	f.calls = append(f.calls, "Next")
	if f.curIdx+1 < len(f.queue) {
		f.curIdx++
	}
	return nil
}

// F1: a delete queued behind an insert must not reuse its index on the shifted queue.
func TestLiveQueueStaleDeleteAfterInsert(t *testing.T) {
	m, fake := liveQueueModel(t, nil, "A", "B", "C", "B", "D")
	m.vibeAI.stream = false
	first := m.insertNextTracks(liveTracks("X", "Y"), nil)
	livePress(t, m, "down")
	livePress(t, m, "down")
	livePress(t, m, "down")
	livePress(t, m, "d")
	_, next := m.Update(first())
	if next != nil {
		m.Update(next())
	}
	if len(fake.removes) != 0 {
		t.Fatalf("RemoveAt calls = %+v, want the stale delete rejected before the player", fake.removes)
	}
	if got := liveTitles(fake.Queue()); got != "A,X,Y,B,C,B,D" {
		t.Errorf("player queue = %s, want A,X,Y,B,C,B,D", got)
	}
	if got := liveTitles(m.queueTracks); got != "A,X,Y,B,C,B,D" {
		t.Errorf("host queue = %s, want A,X,Y,B,C,B,D", got)
	}
}

// F5: next pressed while a jump is queued runs after the jump, not before it.
func TestLiveQueueTransportBehindJump(t *testing.T) {
	m, fake := liveQueueModel(t, nil, "A", "B", "C", "D")
	m.vibeAI.stream = false
	m.player = &liveNextPlayer{fake}
	livePress(t, m, "down")
	livePress(t, m, "down")
	jump := press(m, "enter")
	press(m, "n")
	if jump == nil {
		t.Fatal("enter produced no jump command")
	}
	_, next := m.Update(jump())
	if next != nil {
		m.Update(next())
	}
	playAt, nextAt := -1, -1
	for i, c := range fake.calls {
		if strings.HasPrefix(c, "PlayAt") {
			playAt = i
		}
		if c == "Next" {
			nextAt = i
		}
	}
	if playAt < 0 || nextAt < 0 || nextAt < playAt {
		t.Fatalf("calls = %v, want PlayAt before Next", fake.calls)
	}
	if fake.curIdx != 3 {
		t.Errorf("player cursor = %d, want 3 (D) after jump to C then next", fake.curIdx)
	}
}

// F2: a state for the new queue arriving before the set lands fires no refill.
func TestLiveQueueStateBeforeSetSuppressed(t *testing.T) {
	m, fake := liveQueueModel(t, nil, "A", "B")
	gen := m.vibeAI.gen
	cmd := m.musicPlayTracks(liveTracks("X"), nil)
	done := cmd()
	m.Update(playerStateMsg(player.State{Track: &fake.queue[0], QueuePos: 1, Loading: true, Generation: 2}))
	if m.vibeAI.busy {
		t.Fatalf("early state for the new queue started a refill before the set landed")
	}
	if m.musicLast != nil {
		t.Fatalf("manual selection installed before confirmation")
	}
	if m.playerState.Track == nil || m.playerState.Track.Title != "A" {
		t.Fatalf("playerState moved to %+v on the unconfirmed track", m.playerState.Track)
	}
	m.Update(done)
	if m.musicLast == nil {
		t.Fatalf("manual selection missing after the set landed")
	}
	if cmd := m.vibeAIDone(vibeAIDoneMsg{gen: gen, tracks: vibeTracks(), refill: true}); cmd != nil {
		t.Fatalf("stale agent done produced a command after the manual set")
	}
	if got := liveTitles(fake.Queue()); got != "X" {
		t.Errorf("player queue = %s, want X only", got)
	}
}

// F2: a delayed state from the replaced queue must not move the screen or record outcomes.
func TestLiveQueueStaleStateAfterSet(t *testing.T) {
	m, _ := liveQueueModel(t, nil, "A", "B", "C")
	m.vibeAI.stream = false
	m.Update(m.musicPlayTracks(liveTracks("X", "Y", "Z"), nil)())
	old := liveTracks("B")[0]
	m.Update(playerStateMsg(player.State{Track: &old, QueuePos: 2, Playing: true, Position: 90 * time.Second}))
	if m.playerState.Track == nil || m.playerState.Track.Title != "X" {
		t.Fatalf("host playing = %+v, want the confirmed X", m.playerState.Track)
	}
	if m.vibeAIP.m.st.OnTrack("i.y") {
		t.Errorf("stage shows Y playing from the stale B snapshot")
	}
	if len(m.vibeAI.pending) != 0 {
		t.Errorf("stale snapshot recorded outcomes %v", m.vibeAI.pending)
	}
}

// F2: after a suppressed snapshot the host still follows the state stream.
func TestLiveQueueStateResubscribesAfterStale(t *testing.T) {
	m, fake := liveQueueModel(t, nil, "A", "B")
	m.vibeAI.stream = false
	ch := make(chan player.State, 1)
	m.stateCh = ch
	cmd := m.musicPlayTracks(liveTracks("X", "Y"), nil)
	done := cmd()
	_, staleCmd := m.Update(playerStateMsg(player.State{Track: &fake.queue[0], QueuePos: 1, Generation: 2}))
	m.Update(done)
	ch <- player.State{Track: &fake.queue[0], QueuePos: 1, Playing: true, Position: 5 * time.Second}
	var landed bool
	for _, msg := range stageMsgs(t, staleCmd) {
		if st, ok := msg.(playerStateMsg); ok {
			m.Update(st)
			landed = true
		}
	}
	if !landed {
		t.Fatalf("no resubscribed state arrived after the stale snapshot")
	}
	if m.playerState.Position != 5*time.Second {
		t.Errorf("position = %v, want 5s from the valid follow-up state", m.playerState.Position)
	}
}

// F3: a handoff append that fails after a manual selection was queued must not resurrect its portion.
func TestLiveQueueStaleHandoffAfterManualSelect(t *testing.T) {
	m, fake := liveQueueModel(t, nil, "A")
	m.vibeAI.staged = &vibeAIStaged{tracks: vibeTracks(), refill: true}
	cmd := m.vibeAIHandoff(m.playerState)
	m.musicPlayTracks(liveTracks("Manual"), nil)
	fake.appendErr = errors.New("append failed")
	_, cmd2 := m.Update(cmd())
	fake.appendErr = nil
	musicFeed(t, m, cmd2)
	if got := liveTitles(fake.Queue()); got != "Manual" {
		t.Errorf("player queue = %s, want Manual only (no resurrected portion)", got)
	}
	if m.vibeAI.staged != nil {
		t.Errorf("stale portion restored to staging")
	}
	if m.musicLast == nil {
		t.Errorf("manual selection lost")
	}
}

// F3: a late handoff result must not land old tracks in a fresh session's feed.
// A fresh submit over playing music gathers a new stream now, so this guard
// drives the intro fresh entry (vibeAITurnCmd) directly, as before.
func TestLiveQueueLateHandoffResultKeepsNewFeed(t *testing.T) {
	m, _ := liveQueueModel(t, nil, "A")
	m.vibeAI.staged = &vibeAIStaged{tracks: vibeTracks(), refill: true}
	cmd := m.vibeAIHandoff(m.playerState)
	m.vibeAITurnCmd("new request", true, false)
	m.Update(cmd())
	for _, tr := range m.vibeAI.feed.tracks {
		if tr.Title == "One" {
			t.Fatalf("old portion landed in the new session feed: %v", m.vibeAI.feed.tracks)
		}
	}
}

// F4: when the autoplay set is refused, the rest of the portion must not append to the old queue.
// Driven through the intro fresh entry: a fresh submit over playing music
// gathers a new stream instead of autoplaying a pick into the live queue.
func TestLiveQueueFailedSetDropsRest(t *testing.T) {
	m, fake := liveQueueModel(t, nil, "A", "B")
	m.vibeAI.stream = false
	m.vibeAITurnCmd("new request", true, false)
	r := m.vibeAI
	fake.setErr = errors.New("set failed")
	pick := m.handleVibeAIMsg(vibeAIPickMsg{gen: r.gen, pick: vibeai.Pick{Track: vibeTracks()[0], Accepted: true}})
	if cmd := m.vibeAIDone(vibeAIDoneMsg{gen: r.gen, tracks: vibeTracks()}); cmd != nil {
		t.Fatalf("rest append ran concurrently with the pending set")
	}
	for _, msg := range vibeAICmdMsgs(pick) {
		if done, ok := msg.(queueDoneMsg); ok {
			_, cmd := m.Update(done)
			if cmd != nil {
				m.Update(cmd())
			}
		}
	}
	if got := liveTitles(fake.Queue()); got != "A,B" {
		t.Errorf("player queue = %s, want the untouched A,B", got)
	}
	if !strings.Contains(m.errMsg, "set failed") {
		t.Errorf("errMsg = %q, want the set refusal", m.errMsg)
	}
}

// F4: the rest is bound to the pick's set itself — when that set already
// failed before the portion lands, the rest still must not append.
func TestLiveQueueFailedSetThenDoneDropsRest(t *testing.T) {
	m, fake := liveQueueModel(t, nil, "A", "B")
	m.vibeAI.stream = false
	m.vibeAITurnCmd("new request", true, false)
	r := m.vibeAI
	fake.setErr = errors.New("set failed")
	pick := m.handleVibeAIMsg(vibeAIPickMsg{gen: r.gen, pick: vibeai.Pick{Track: vibeTracks()[0], Accepted: true}})
	for _, msg := range vibeAICmdMsgs(pick) {
		if done, ok := msg.(queueDoneMsg); ok {
			_, cmd := m.Update(done)
			if cmd != nil {
				m.Update(cmd())
			}
		}
	}
	if got := liveTitles(fake.Queue()); got != "A,B" {
		t.Fatalf("player queue = %s, want A,B after the refused set", got)
	}
	// The portion arrives only now, after the failure already landed.
	cmd := m.vibeAIDone(vibeAIDoneMsg{gen: r.gen, tracks: vibeTracks()})
	if cmd != nil {
		if msg := cmd(); msg != nil {
			m.Update(msg)
		}
	}
	if got := liveTitles(fake.Queue()); got != "A,B" {
		t.Errorf("player queue = %s, want the untouched A,B (rest bound to the failed set)", got)
	}
	if len(fake.appendQueueIDs) != 0 {
		t.Errorf("append ran for the rest of the failed portion: %v", fake.appendQueueIDs)
	}
}

// F6: a handoff already appending must hold the refill until it lands.
func TestLiveQueueHandoffBlocksExtraRefill(t *testing.T) {
	m, _ := liveQueueModel(t, nil, "A", "B")
	m.vibeAI.staged = &vibeAIStaged{tracks: vibeTracks(), refill: true}
	m.vibeAI.streamForID = "i.a"
	m.vibeAI.streamForPos = 1
	m.Update(playerStateMsg(player.State{Track: &m.queueTracks[1], QueuePos: 2, Playing: true}))
	if m.vibeAI.busy {
		t.Fatalf("extra refill turn started while the handoff append was in flight")
	}
	if m.vibeAI.streamForID != "i.a" {
		t.Errorf("stream trigger = %q, want the original i.a held", m.vibeAI.streamForID)
	}
	if !m.qActive {
		t.Errorf("handoff append is not in flight")
	}
}

// F7: follow filtering sees an insert that landed while the portion was gathered.
func TestLiveQueueFollowFiltersLandedInsert(t *testing.T) {
	m, fake := liveQueueModel(t, nil, "A")
	m.musicLast = &musicSelection{tracks: liveTracks("A")}
	m.vibeAI.follow = true
	cmd := m.insertNextTracks(liveTracks("A", "X")[1:], nil)
	m.vibeAIDone(vibeAIDoneMsg{gen: m.vibeAI.gen, tracks: []vibeai.Track{{ID: "102", Title: "X"}, {ID: "400", Title: "Y"}}})
	_, next := m.Update(cmd())
	if next != nil {
		musicFeed(t, m, next)
	}
	// The portion lands once the inserted X is the last track playing.
	_, stateCmd := m.Update(playerStateMsg(player.State{Track: &m.queueTracks[1], QueuePos: 2, Playing: true}))
	musicFeed(t, m, stateCmd)
	if got := liveTitles(fake.Queue()); got != "A,X,Y" {
		t.Errorf("player queue = %s, want A,X,Y with X once", got)
	}
}

// F8: a refused manual replacement leaves the running refill untouched.
func TestLiveQueueFailedManualKeepsRefill(t *testing.T) {
	m, fake := liveQueueModel(t, nil, "A")
	m.Update(playerStateMsg(m.playerState))
	if !m.vibeAI.busy {
		t.Fatalf("refill did not start for the last track")
	}
	fake.setErr = errors.New("refused")
	m.Update(m.musicPlayTracks(liveTracks("X"), nil)())
	if got := liveTitles(fake.Queue()); got != "A" {
		t.Fatalf("player queue = %s, want A after the refusal", got)
	}
	if !m.vibeAI.busy {
		t.Errorf("the in-flight refill was cancelled by the refused manual set")
	}
	m.Update(playerStateMsg(m.playerState))
	if m.vibeAI.feed.tracks == nil && m.vibeAI.gen == 0 {
		t.Errorf("session reset")
	}
}

// F9: jumping to another occurrence of the same ID records the departure; a plain seek does not.
func TestLiveQueueSameIDJumpRecordsLeave(t *testing.T) {
	m, _ := liveQueueModel(t, nil, "A", "B", "A", "D")
	m.vibeAI.stream = false
	m.Update(playerStateMsg(player.State{Track: &m.queueTracks[0], Playing: true, QueuePos: 1, Generation: 1, Position: 40 * time.Second}))
	m.Update(playerStateMsg(player.State{Track: &m.queueTracks[0], Playing: true, QueuePos: 1, Generation: 1, Position: 55 * time.Second}))
	if len(m.vibeAI.pending) != 0 {
		t.Fatalf("ordinary progress within one occurrence recorded %v", m.vibeAI.pending)
	}
	livePress(t, m, "down")
	livePress(t, m, "down")
	livePress(t, m, "enter")
	m.Update(playerStateMsg(player.State{Track: &m.queueTracks[2], Playing: true, QueuePos: 3, Generation: 2}))
	if len(m.vibeAI.pending) != 1 || m.vibeAI.pending[0].ID != "i.a" {
		t.Fatalf("outcomes = %v, want one departure for the first A", m.vibeAI.pending)
	}
}

// F10: inserting a duplicate of the cursor track keeps the cursor on the old occurrence.
func TestLiveQueueCursorStaysOnOldDuplicate(t *testing.T) {
	m, fake := liveQueueModel(t, nil, "A", "B", "C")
	m.vibeAI.stream = false
	cards := m.vibeAIP.m.st.QueueTracks()
	cards[1].Why = "old b"
	m.vibeAIP.m.st.SetQueue(cards, 0)
	livePress(t, m, "down")
	m.Update(m.insertNextTracks(liveTracks("B", "X"), nil)())
	after := m.vibeAIP.m.st.QueueTracks()
	if len(after) != 5 || after[1].Why != "" || after[3].Why != "old b" {
		t.Fatalf("cards after insert = %+v, want metadata spliced onto the old B at 3 only", after)
	}
	livePress(t, m, "enter")
	if len(fake.playAts) != 1 || fake.playAts[0].Idx != 3 {
		t.Fatalf("PlayAt = %+v, want index 3 (the old B in A,B,X,B,C)", fake.playAts)
	}
	if got := liveTitles(fake.Queue()); got != "A,B,X,B,C" {
		t.Errorf("player queue = %s, want A,B,X,B,C", got)
	}
}

// Removing the first of two same-ID rows keeps the second row's own card
// metadata (splice by index, not by ID matching).
func TestLiveQueueRemoveKeepsDuplicateMeta(t *testing.T) {
	m, fake := liveQueueModel(t, nil, "A", "B", "C", "B", "D")
	m.vibeAI.stream = false
	cards := m.vibeAIP.m.st.QueueTracks()
	cards[3].Why = "second b"
	m.vibeAIP.m.st.SetQueue(cards, 0)
	livePress(t, m, "down")
	livePress(t, m, "d")
	if got := liveTitles(fake.Queue()); got != "A,C,B,D" {
		t.Fatalf("player queue = %s, want A,C,B,D", got)
	}
	after := m.vibeAIP.m.st.QueueTracks()
	if len(after) != 4 || after[2].Title != "B" || after[2].Why != "second b" {
		t.Fatalf("cards after remove = %+v, want second B keeping its Why at 2", after)
	}
}

// F12: a jump chosen before the engine arrives is played once it lands.
func TestLiveQueueDelayedEngineKeepsJump(t *testing.T) {
	m, fake := liveQueueModel(t, nil, "A", "B", "C")
	m.vibeAI.stream = false
	m.player = nil
	m.setQueue(liveTracks("A", "B", "C"))
	livePress(t, m, "down")
	livePress(t, m, "enter")
	m.syncStageNow()
	m.player = fake
	musicFeed(t, m, m.vibeAIFlushPending())
	if fake.curIdx != 1 {
		t.Errorf("player cursor = %d, want 1 (B) after the delayed flush", fake.curIdx)
	}
}

// F12: the manual selection survives the delayed engine flush.
func TestLiveQueueDelayedEngineKeepsManual(t *testing.T) {
	m, fake := liveQueueModel(t, nil, "A")
	m.vibeAI.stream = false
	m.player = nil
	m.musicPlayTracks(liveTracks("X", "Y", "Z"), nil)
	m.syncStageNow()
	m.player = fake
	musicFeed(t, m, m.vibeAIFlushPending())
	if m.musicLast == nil {
		t.Fatalf("manual selection lost across the engine flush")
	}
	if got := liveTitles(fake.Queue()); got != "X,Y,Z" {
		t.Errorf("player queue = %s, want X,Y,Z", got)
	}
}

// F13: with a committed successor the notice names what actually plays
// next (the committed track), then the inserted track or album with its count.
func TestLiveQueueCommittedNoticeNamesActualNext(t *testing.T) {
	m, fake := liveQueueModel(t, nil, "Alpha", "Bravo", "Charlie")
	fake.committedIdx = 1
	tr := liveTracks("X")
	m.Update(m.insertNextTracks(tr, nil)())
	if got := liveTitles(fake.Queue()); got != "Alpha,Bravo,X,Charlie" {
		t.Fatalf("player queue = %s, want Alpha,Bravo,X,Charlie", got)
	}
	if bar := m.nextBarText(tr, "X"); bar != "next: Bravo, then X" {
		t.Errorf("notice = %q, want %q", bar, "next: Bravo, then X")
	}
	stage.SetLang("ru")
	if bar := m.nextBarText(tr, "X"); bar != "далее: Bravo, потом X" {
		t.Errorf("ru notice = %q, want %q", bar, "далее: Bravo, потом X")
	}
	stage.SetLang("en")
	// An inserted album behind the committed track keeps its count.
	m2, fake2 := liveQueueModel(t, nil, "Alpha", "Bravo", "Charlie")
	fake2.committedIdx = 1
	tr2 := liveTracks("X", "Y")
	m2.Update(m2.insertNextTracks(tr2, nil)())
	if got := liveTitles(fake2.Queue()); got != "Alpha,Bravo,X,Y,Charlie" {
		t.Fatalf("player queue = %s, want Alpha,Bravo,X,Y,Charlie", got)
	}
	if bar := m2.nextBarText(tr2, "X"); bar != "next: Bravo, then X, 2 tracks" {
		t.Errorf("album notice = %q, want %q", bar, "next: Bravo, then X, 2 tracks")
	}
	stage.SetLang("ru")
	if bar := m2.nextBarText(tr2, "X"); bar != "далее: Bravo, потом X, 2 трк" {
		t.Errorf("ru album notice = %q, want %q", bar, "далее: Bravo, потом X, 2 трк")
	}
	stage.SetLang("en")
}

// F14: the first agent portion keeps its Why on the queue cards after syncs.
func TestLiveQueueFirstPortionKeepsWhy(t *testing.T) {
	fake := newQueueEditorFake(nil)
	m := newModel(fake)
	m.vibeAI.stream = false
	stage.SetLang("en")
	vibeAITypeText(m, "play")
	tr := vibeTracks()
	tr[0].Why = "great fit"
	m.vibeAIP.m.st.SetSize(120, 40)
	for _, item := range tr {
		m.vibeAIP.m.AddPick(item, item.Title, true, "")
	}
	c := m.vibeAIDone(vibeAIDoneMsg{gen: m.vibeAI.gen, tracks: tr})
	if c != nil {
		m.Update(c())
	}
	for range 600 {
		m.syncStageNow()
		m.vibeAIP.m.st.Step(0.05)
	}
	cards := m.vibeAIP.m.st.QueueTracks()
	if len(cards) == 0 {
		t.Fatalf("no queue cards after the first portion")
	}
	if cards[0].Why != "great fit" {
		t.Errorf("first card Why = %q, want %q", cards[0].Why, "great fit")
	}
	// A later play-state sync must not rebuild the metadata away.
	m.syncStageNow()
	cards = m.vibeAIP.m.st.QueueTracks()
	if len(cards) > 0 && cards[0].Why != "great fit" {
		t.Errorf("first card Why after sync = %q, want %q", cards[0].Why, "great fit")
	}
}

// F15: a refused initial set is visible inside the open Music palette.
func TestLiveQueueFailedIntroVisibleInMusic(t *testing.T) {
	fake := newQueueEditorFake(nil)
	m := newModel(fake)
	stage.SetLang("en")
	fake.setErr = errors.New("set failed")
	m.vibeAIP.m.st.OpenMusic()
	m.Update(m.musicPlayTracks(liveTracks("Alpha"), nil)())
	m.Update(stageTickMsg(time.Now()))
	if frame := musicFrame(m, 0.5); !strings.Contains(frame, "set failed") {
		t.Errorf("palette frame does not show the refusal:\n%s", frame)
	}
}

// F11: row deletion stays inactive while lyrics cover the queue.
func TestLiveQueueRemoveInactiveInLyrics(t *testing.T) {
	m, fake := liveQueueModel(t, nil, "Alpha", "Bravo", "Charlie")
	m.vibeAI.stream = false
	livePress(t, m, "down")
	livePress(t, m, "t")
	if !m.vibeAIP.m.st.LyricsOpen() {
		t.Fatalf("lyrics did not open")
	}
	livePress(t, m, "d")
	if len(fake.removes) != 0 {
		t.Fatalf("RemoveAt calls = %+v while lyrics are open", fake.removes)
	}
	if got := liveTitles(fake.Queue()); got != "Alpha,Bravo,Charlie" {
		t.Errorf("player queue = %s, want untouched", got)
	}
}

// F11: in a layout without a queue list, navigating shows a compact cursor row and d works on it.
func TestLiveQueueCompactCursorRowInNoQueueLayout(t *testing.T) {
	m, fake := liveQueueModel(t, nil, "Alpha", "Bravo", "Charlie")
	m.vibeAI.stream = false
	st := m.vibeAIP.m.st
	st.JumpPlay([]stage.Track{
		{ID: "i.egg", Artist: "Kanye West", Title: "Black Skinhead", Album: "Yeezus", Dur: 200},
		musicStageTrack(m.queueTracks[1]),
		musicStageTrack(m.queueTracks[2]),
	}, 0, 0)
	musicStep(m, 4)
	livePress(t, m, "down")
	frame := ansi.Strip(m.vibeAIP.m.Frame(160, 45))
	if !strings.Contains(frame, "Bravo") {
		t.Fatalf("no compact cursor row for Bravo in the no-queue layout:\n%s", frame)
	}
	livePress(t, m, "d")
	if len(fake.removes) != 1 || fake.removes[0].Idx != 1 {
		t.Fatalf("RemoveAt = %+v, want the visible cursor row at 1", fake.removes)
	}
}

// F16: the action list without a cursor offers neither play-row nor remove-row.
func TestLiveQueueActionsWithoutCursor(t *testing.T) {
	m, _ := liveQueueModel(t, nil, "Alpha", "Bravo", "Charlie")
	livePress(t, m, "?")
	frame := musicFrame(m, 1)
	if strings.Contains(frame, "remove the row") {
		t.Errorf("action list offers remove without a cursor:\n%s", frame)
	}
	if strings.Contains(frame, "play the row") {
		t.Errorf("action list offers play-row without a cursor:\n%s", frame)
	}
	livePress(t, m, "esc")
	livePress(t, m, "down")
	livePress(t, m, "?")
	frame = musicFrame(m, 1)
	if !strings.Contains(frame, "remove the row") {
		t.Errorf("action list with a cursor does not offer remove:\n%s", frame)
	}
}

// A late album append from before a manual replacement must not land on the new queue.
func TestLiveQueueLateAlbumAppendDropped(t *testing.T) {
	p := newMusicProvider()
	p.collTracks["l.guard1"] = liveTracks("X", "Y")
	m, fake := liveQueueModel(t, p, "A", "B")
	m.vibeAI.stream = false
	load := m.handleMusicMsg(musicAppendMsg{item: stage.MusicItem{Kind: stage.MusicAlbum, ID: "l.guard1", Title: "Album"}})
	m.Update(m.musicPlayTracks(liveTracks("Other"), nil)())
	_, c := m.Update(load())
	if c != nil {
		m.Update(c())
	}
	if got := liveTitles(fake.Queue()); got != "Other" {
		t.Errorf("player queue = %s, want Other only (late album dropped)", got)
	}
}

// A restricted-track snapshot for the new queue that arrives before the
// set lands is reconciled on confirmation, not discarded with the stale
// mapping: the skip still advances playback.
func TestLiveQueueRestrictedBeforeSetReconciled(t *testing.T) {
	m, f := liveQueueModel(t, nil, "A", "B")
	m.vibeAI.stream = false
	done := m.musicPlayTracks(liveTracks("X", "Y"), nil)()
	_, c := m.Update(playerStateMsg{Track: &f.queue[0], QueuePos: 1, Generation: 2, Error: "CONTENT_RESTRICTED: track unavailable", SkippedID: f.queue[0].ID, AdvanceOnSkip: func() error { f.curIdx++; return nil }})
	musicFeed(t, m, c)
	_, c = m.Update(done)
	musicFeed(t, m, c)
	if f.curIdx != 1 || f.queue[f.curIdx].Title != "Y" {
		t.Errorf("player advanced to %q (idx %d), want Y", f.queue[f.curIdx].Title, f.curIdx)
	}
}

// A snapshot from before a set stays stale after it lands even when the
// new queue shares its row, because its generation predates the set.
func TestLiveQueueOldGenerationAfterSetRejected(t *testing.T) {
	m, f := liveQueueModel(t, nil, "A", "B", "C")
	m.vibeAI.stream = false
	prev := playerStateMsg{Track: &f.queue[1], QueuePos: 2, Playing: true, Generation: 3, Position: 40 * time.Second}
	m.Update(prev)
	prev.Position++
	m.Update(m.musicPlayTracks(liveTracks("X", "B", "Z"), nil)())
	m.Update(prev)
	if m.playerState.Track == nil || m.playerState.Track.Title != "X" {
		t.Errorf("host playing = %v, want X", m.playerState.Track)
	}
	if m.vibeAIP.m.st.OnTrack("i.b") {
		t.Errorf("stage shows B playing from the pre-set snapshot")
	}
}

type wrapInsertFake struct{ *queueEditorFake }

func (p *wrapInsertFake) Previous() error { p.curIdx--; return nil }

func (p *wrapInsertFake) InsertNext(ts []provider.Track) error {
	p.queue = append(append(append([]provider.Track(nil), p.queue[0]), ts...), p.queue[1:]...)
	p.curIdx += len(ts)
	return nil
}

// A snapshot broadcast during a committed wrap insert lands before the
// host installs the new order: it is reconciled, the position follows the
// wrap, the notice wraps too, and the same-generation tick that follows
// records no departure.
func TestLiveQueueCommittedWrapPositionAndNotice(t *testing.T) {
	m, f := liveQueueModel(t, nil, "B", "A")
	m.vibeAI.stream = false
	f.curIdx = 1
	m.player = &wrapInsertFake{f}
	a := playerStateMsg{Track: &f.queue[1], Playing: true, QueuePos: 2, RepeatMode: player.RepeatModeAll, Generation: 5, Position: 40 * time.Second}
	m.Update(a)
	c := liveTracks("C")
	done := m.insertNextTracks(c, nil)()
	a.QueuePos = 3
	m.Update(a)
	m.Update(done)
	if got := liveTitles(m.queueTracks); got != "B,C,A" {
		t.Fatalf("host queue = %s, want B,C,A", got)
	}
	if m.playerState.QueuePos != 3 || m.playerState.Track == nil || m.playerState.Track.Title != "A" {
		t.Fatalf("host playing = %v@%d, want A@3", m.playerState.Track, m.playerState.QueuePos)
	}
	if !m.vibeAIP.m.st.OnTrack("i.a") || m.vibeAIP.m.st.OnTrack("i.c") {
		t.Errorf("stage playing row is not A")
	}
	if bar := m.nextBarText(c, "C"); bar != "next: B, then C" {
		t.Errorf("notice = %q, want %q", bar, "next: B, then C")
	}
	a.Position++
	m.Update(a)
	if len(m.vibeAI.pending) != 0 {
		t.Errorf("same-generation structural shift recorded departures %v", m.vibeAI.pending)
	}
}

// committedInsertFake reports the exact landing index like the browserless
// engine; it is distinct from the embedded base fake so its InsertNext
// (which inserts at the committed successor) stays untouched.
type committedInsertFake struct{ *queueEditorFake }

func (f *committedInsertFake) InsertNextAt(ts []provider.Track) (int, error) {
	ids := make([]string, len(ts))
	for i, t := range ts {
		ids[i] = PlaybackID(t)
	}
	f.calls = append(f.calls, "InsertNext:"+joinIDs(ids))
	f.inserts = append(f.inserts, append([]provider.Track(nil), ts...))
	if f.insertErr != nil {
		return -1, f.insertErr
	}
	at := max(f.curIdx, f.committedIdx)
	if len(f.queue) == 0 {
		at = -1
	}
	out := make([]provider.Track, 0, len(f.queue)+len(ts))
	out = append(out, f.queue[:at+1]...)
	out = append(out, ts...)
	f.queue = append(out, f.queue[at+1:]...)
	return at + 1, nil
}

func committedDuplicateSetup(t *testing.T, m *Model) {
	t.Helper()
	st := m.vibeAIP.m.st
	cards := st.QueueTracks()
	cards[1].Why = "original"
	st.SetQueue(cards, 0)
	press(m, "down")
	m.Update(m.insertNextTracks(liveTracks("A", "B")[1:], nil)())
}

func assertCommittedDuplicateKeptOriginal(t *testing.T, m *Model, f *queueEditorFake) {
	t.Helper()
	if got := liveTitles(f.Queue()); got != "A,B,B,C" {
		t.Fatalf("player queue = %s, want A,B,B,C", got)
	}
	st := m.vibeAIP.m.st
	if st.QueueCursor() != 1 {
		t.Errorf("cursor = %d, want 1 (the original B)", st.QueueCursor())
	}
	cards := st.QueueTracks()
	if len(cards) != 4 || cards[1].Why != "original" || cards[2].Why != "" {
		t.Errorf("cards = %+v, want the original B keeping its Why at 1 and the new copy plain at 2", cards)
	}
}

// Inserting a duplicate of the committed successor lands after it: the
// reported index keeps the cursor and the card explanation on the original.
func TestLiveQueueCommittedDuplicateInsertKeepsOriginal(t *testing.T) {
	m, f := liveQueueModel(t, nil, "A", "B", "C")
	m.vibeAI.stream = false
	f.committedIdx = 1
	m.player = &committedInsertFake{f}
	committedDuplicateSetup(t, m)
	assertCommittedDuplicateKeptOriginal(t, m, f)
}

// Without a reported index the duplicate landing is inferred from the
// full old-to-new order: the stable old prefix places it after the
// committed original.
func TestLiveQueueCommittedDuplicateFallbackInference(t *testing.T) {
	m, f := liveQueueModel(t, nil, "A", "B", "C")
	m.vibeAI.stream = false
	f.committedIdx = 1
	committedDuplicateSetup(t, m)
	assertCommittedDuplicateKeptOriginal(t, m, f)
}

// A manual set queued before a fresh request must not cancel that request
// when its completion lands: only the session current at enqueue is
// cancelled by a confirmed replacement.
func TestLiveQueueLaterTurnSurvivesOldSet(t *testing.T) {
	m, _ := liveQueueModel(t, nil, "A", "B", "C")
	set := m.musicPlayTracks(liveTracks("X"), nil)
	// r over the player opens the new-stream palette now; drive the fresh
	// turn entry directly, which is what the typed request used to start.
	m.vibeAITurnCmd("new", true, false)
	if !m.vibeAI.busy {
		t.Fatal("precondition: the new request is not busy")
	}
	gen := m.vibeAI.gen
	m.Update(set())
	if !m.vibeAI.busy || m.vibeAI.gen != gen {
		t.Errorf("busy=%v gen=%d, want the new request (gen %d) still active", m.vibeAI.busy, m.vibeAI.gen, gen)
	}
	if m.musicLast == nil {
		t.Errorf("the confirmed manual replacement lost its ownership")
	}
}

// A handoff append the player already took stays served and rateable when
// the listener steers the same session before its result lands.
func TestLiveQueueSteerKeepsLandedPortion(t *testing.T) {
	m, f := liveQueueModel(t, nil, "A")
	m.Update(playerStateMsg(m.playerState))
	cmd := m.vibeAIDone(vibeAIDoneMsg{gen: m.vibeAI.gen, tracks: vibeTracks(), refill: true})
	done := cmd()
	m.Update(VibeAISubmitMsg{Text: "quieter", Fresh: false})
	if m.vibeAI.dropStaged {
		t.Errorf("steering flagged the inflight handoff for DropLast")
	}
	if m.vibeAI.staged == nil {
		t.Errorf("inflight staged portion erased on steer")
	}
	m.Update(done)
	if _, served := m.vibeAI.served["1"]; !served {
		t.Errorf("One not served after steering")
	}
	if got := liveTitles(m.queueTracks); got != "A,One,Two,Three" {
		t.Errorf("host queue = %s, want A,One,Two,Three", got)
	}
	m.Update(playerStateMsg{Track: &f.queue[1], QueuePos: 2, Playing: true})
	if _, canRate := m.vibeAIP.m.rateTarget(); !canRate {
		t.Errorf("One is not rateable after steering")
	}
}

// A refill that completed while a manual set was in flight is not
// stranded by the set's refusal: the handoff rechecks on refusal and the
// portion appends to the queue that stayed.
func TestLiveQueueFailedEditRetriesHandoff(t *testing.T) {
	m, f := liveQueueModel(t, nil, "A")
	m.Update(playerStateMsg(m.playerState))
	f.setErr = errors.New("set refused")
	set := m.musicPlayTracks(liveTracks("X"), nil)
	m.Update(playerStateMsg{Track: &f.queue[0], QueuePos: 1, Generation: 1, Playing: false})
	m.vibeAIDone(vibeAIDoneMsg{gen: m.vibeAI.gen, tracks: vibeTracks(), refill: true})
	_, c := m.Update(set())
	musicFeed(t, m, c)
	if got := liveTitles(f.Queue()); got != "A,One,Two,Three" {
		t.Errorf("player queue = %s, want A,One,Two,Three", got)
	}
	if got := liveTitles(m.queueTracks); got != "A,One,Two,Three" {
		t.Errorf("host queue = %s, want A,One,Two,Three", got)
	}
}

// A transport completion must not release a staged refill against the row
// it left: the handoff waits for the transport's own state, then counts
// the rows ahead from there.
func TestLiveQueueTransportWaitsForStateBeforeHandoff(t *testing.T) {
	m, f := liveQueueModel(t, nil, "A", "B")
	m.player = &wrapInsertFake{f}
	f.curIdx = 1
	m.Update(playerStateMsg{Track: &f.queue[1], QueuePos: 2, Playing: true})
	prev := press(m, "p")
	m.vibeAIDone(vibeAIDoneMsg{gen: m.vibeAI.gen, tracks: vibeTracks(), refill: true})
	_, c := m.Update(prev())
	m.Update(playerStateMsg{Track: &f.queue[0], QueuePos: 1, Playing: true})
	musicFeed(t, m, c)
	if got := liveTitles(f.Queue()); got != "A,B" {
		t.Fatalf("player queue = %s, want A,B with the refill still staged", got)
	}
	if m.vibeAI.staged == nil {
		t.Fatalf("refill portion was released against the stale row")
	}
	_, c = m.Update(playerStateMsg{Track: &f.queue[1], QueuePos: 2, Playing: true})
	musicFeed(t, m, c)
	if got := liveTitles(f.Queue()); got != "A,B,One,Two,Three" {
		t.Errorf("player queue = %s, want A,B,One,Two,Three once B plays", got)
	}
}

// The delayed flush's replayed jump precedes transport pressed while the
// initial set was still in flight.
func TestLiveQueueDelayedJumpBeforeQueuedNext(t *testing.T) {
	m, f := liveQueueModel(t, nil, "A", "B", "C")
	m.vibeAI.stream = false
	m.player = nil
	m.setQueue(liveTracks("A", "B", "C"))
	press(m, "down")
	press(m, "enter")
	m.syncStageNow()
	m.player = &liveNextPlayer{f}
	set := m.vibeAIFlushPending()
	press(m, "n")
	musicFeed(t, m, set)
	playAt, nextAt := -1, -1
	for i, call := range f.calls {
		if strings.HasPrefix(call, "PlayAt") {
			playAt = i
		}
		if call == "Next" {
			nextAt = i
		}
	}
	if playAt < 0 || nextAt < 0 || playAt > nextAt {
		t.Fatalf("calls = %v, want PlayAt before Next", f.calls)
	}
	if f.curIdx != 2 {
		t.Errorf("player cursor = %d, want 2 (C) after jump to B then next", f.curIdx)
	}
}

// In a normal layout too short for queue rows the cursor row is still
// drawn, so navigation never acts on an invisible row.
func TestLiveQueueCompactCursorVisibleAtShortHeights(t *testing.T) {
	m, _ := liveQueueModel(t, nil, "Alpha", "Bravo", "Charlie")
	stage.SetLang("en")
	m.vibeAI.stream = false
	musicStep(m, 3)
	press(m, "down")
	for h := 13; h <= 24; h++ {
		frame := ansi.Strip(m.vibeAIP.m.Frame(90, h))
		if !strings.Contains(frame, "Bravo") {
			t.Errorf("90x%d: cursor row Bravo not visible", h)
		}
	}
}

// Replacing [A,B] with [A,X]: the player broadcasts the new A at a new
// generation before the set result lands. It must be held, not accepted:
// accepting it would raise the floor to the new generation and reject
// every later snapshot of that playback, ticks included.
func TestLiveQueueEarlySnapshotRepeatedFirstTrack(t *testing.T) {
	m, f := liveQueueModel(t, nil, "A", "B")
	m.vibeAI.stream = false
	m.Update(playerStateMsg{Track: &m.queueTracks[0], QueuePos: 1, Playing: true, Generation: 3, Position: 10 * time.Second})
	done := m.musicPlayTracks(liveTracks("A", "X"), nil)()
	m.Update(playerStateMsg{Track: &f.queue[0], QueuePos: 1, Playing: true, Generation: 4, Position: 5 * time.Second})
	if m.playerState.Generation != 3 || m.playerState.Position != 10*time.Second {
		t.Fatalf("early snapshot applied before confirmation: gen=%d pos=%v, want held at gen=3 pos=10s", m.playerState.Generation, m.playerState.Position)
	}
	m.Update(done)
	if m.playerState.Generation != 4 || m.playerState.Position != 5*time.Second {
		t.Fatalf("held snapshot not replayed on confirmation: gen=%d pos=%v", m.playerState.Generation, m.playerState.Position)
	}
	m.Update(playerStateMsg{Track: &m.queueTracks[0], QueuePos: 1, Playing: true, Generation: 4, Position: 9 * time.Second})
	if m.playerState.Position != 9*time.Second {
		t.Errorf("following tick rejected: pos=%v, want 9s", m.playerState.Position)
	}
	if got := liveTitles(m.queueTracks); got != "A,X" {
		t.Errorf("host queue = %s, want A,X", got)
	}
}

// The repeated-first-track variant with a one-shot restriction error on
// the held snapshot: the skip fires exactly once, on replay.
func TestLiveQueueEarlyRestrictedRepeatedFirstTrack(t *testing.T) {
	m, f := liveQueueModel(t, nil, "A", "B")
	m.vibeAI.stream = false
	m.Update(playerStateMsg{Track: &m.queueTracks[0], QueuePos: 1, Playing: true, Generation: 3, Position: 10 * time.Second})
	done := m.musicPlayTracks(liveTracks("A", "X"), nil)()
	m.Update(playerStateMsg{Track: &f.queue[0], QueuePos: 1, Generation: 4, Error: "CONTENT_RESTRICTED: track unavailable", AdvanceOnSkip: func() error { f.curIdx++; return nil }})
	if f.curIdx != 0 {
		t.Fatalf("skip fired before confirmation")
	}
	_, c := m.Update(done)
	musicFeed(t, m, c)
	if f.curIdx != 1 || f.queue[f.curIdx].Title != "X" {
		t.Fatalf("player at %q (idx %d), want the held restriction to skip once to X", f.queue[f.curIdx].Title, f.curIdx)
	}
	m.Update(playerStateMsg{Track: &m.queueTracks[1], QueuePos: 2, Playing: true, Generation: 5, Position: 3 * time.Second})
	if m.playerState.Position != 3*time.Second {
		t.Errorf("post-skip tick rejected: pos=%v, want 3s", m.playerState.Position)
	}
}

// The initial-queue variant: with no prior playback, the first set's own
// broadcast is held until confirmation and its following tick applies.
func TestLiveQueueEarlySnapshotInitialQueue(t *testing.T) {
	fake := newQueueEditorFake(nil)
	m := newModel(fake)
	m.stateCh = nil
	m.vibeAI.stream = false
	done := m.musicPlayTracks(liveTracks("A", "B"), nil)()
	m.Update(playerStateMsg{Track: &fake.queue[0], QueuePos: 1, Playing: true, Generation: 1, Position: 4 * time.Second})
	if m.playerState.Track != nil {
		t.Fatalf("early snapshot applied before the initial set confirmed: %+v", m.playerState.Track)
	}
	m.Update(done)
	if m.playerState.Generation != 1 || m.playerState.Position != 4*time.Second {
		t.Fatalf("held snapshot not replayed: gen=%d pos=%v", m.playerState.Generation, m.playerState.Position)
	}
	m.Update(playerStateMsg{Track: &m.queueTracks[0], QueuePos: 1, Playing: true, Generation: 1, Position: 8 * time.Second})
	if m.playerState.Position != 8*time.Second {
		t.Errorf("following tick rejected: pos=%v, want 8s", m.playerState.Position)
	}
}

// An older manual set confirming while a newer scan runs must not
// JumpPlay over it; the session stays active and ownership still lands.
func TestLiveQueueOlderSetDoesNotJumpOverNewScan(t *testing.T) {
	fake := newQueueEditorFake(nil)
	m := newModel(fake)
	m.stateCh = nil
	m.vibeAI.stream = false
	set := m.musicPlayTracks(liveTracks("Manual"), nil)
	m.handleVibeAIMsg(VibeAISubmitMsg{Fresh: true, Text: "new scan"})
	if !m.vibeAI.busy {
		t.Fatal("precondition: the new scan is not busy")
	}
	before := m.vibeAIP.m.st.Phase()
	m.Update(set())
	if m.vibeAIP.m.st.Phase() != before {
		t.Errorf("older set JumpPlayed over the newer scan: phase %v -> %v", before, m.vibeAIP.m.st.Phase())
	}
	if !m.vibeAI.busy {
		t.Errorf("newer scan cancelled by the older set")
	}
	if m.musicLast == nil {
		t.Errorf("confirmed manual replacement lost its ownership")
	}
}
