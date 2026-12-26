package tui

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/oglenyaboss/aux-player/internal/player"
	"github.com/oglenyaboss/aux-player/internal/provider"
	"github.com/oglenyaboss/aux-player/internal/stage"
	"github.com/oglenyaboss/aux-player/internal/vibeai"
)

func liveTracks(titles ...string) []provider.Track {
	out := make([]provider.Track, len(titles))
	catalog := map[string]string{}
	next := 101
	for i, title := range titles {
		cat, ok := catalog[title]
		if !ok {
			cat = fmt.Sprintf("%d", next)
			next++
			catalog[title] = cat
		}
		out[i] = provider.Track{
			ID:        "i." + strings.ToLower(title),
			CatalogID: cat,
			Title:     title,
			Artist:    "Artist " + title,
			Duration:  200 * time.Second,
		}
	}
	return out
}

func liveIDs(tracks []provider.Track) []string {
	out := make([]string, len(tracks))
	for i, t := range tracks {
		out[i] = PlaybackID(t)
	}
	return out
}

// liveQueueModel builds a host whose stage plays tracks from row 0, with the
// fake editor player holding the same queue.
func liveQueueModel(t *testing.T, prov provider.Provider, titles ...string) (*Model, *queueEditorFake) {
	t.Helper()
	stage.SetLang("en")
	t.Cleanup(func() { stage.SetLang("en") })
	tracks := liveTracks(titles...)
	fake := newQueueEditorFake(tracks)
	m := newModel(fake)
	if prov != nil {
		m.provider = prov
	}
	m.stateCh = nil
	cards := make([]stage.Track, len(tracks))
	for i, tr := range tracks {
		cards[i] = musicStageTrack(tr)
	}
	m.vibeAIP.m.st.JumpPlay(cards, 0, 0)
	m.queueTracks = append([]provider.Track(nil), tracks...)
	m.queueIDs = liveIDs(tracks)
	first := tracks[0]
	m.playerState = player.State{Track: &first, Playing: true, QueuePos: 1}
	for _, tr := range tracks {
		m.vibeAI.served[PlaybackID(tr)] = vibeai.Track{ID: PlaybackID(tr), Artist: tr.Artist, Title: tr.Title}
	}
	return m, fake
}

func livePress(t *testing.T, m *Model, k string) {
	t.Helper()
	musicFeed(t, m, press(m, k))
}

func liveTitles(tracks []provider.Track) string {
	parts := make([]string, len(tracks))
	for i, t := range tracks {
		parts[i] = t.Title
	}
	return strings.Join(parts, ",")
}

// R1: down/down/enter plays the row under the cursor.
func TestLiveQueuePlayAtRow(t *testing.T) {
	m, fake := liveQueueModel(t, nil, "Alpha", "Bravo", "Charlie", "Delta")
	livePress(t, m, "down")
	livePress(t, m, "down")
	livePress(t, m, "enter")
	if len(fake.playAts) != 1 || fake.playAts[0].Idx != 2 || fake.playAts[0].ID != PlaybackID(m.queueTracks[2]) {
		t.Fatalf("PlayAt calls = %+v, want one at 2 for Charlie", fake.playAts)
	}
	frame := musicFrame(m, 1)
	if !strings.Contains(frame, "Charlie") {
		t.Errorf("frame does not show Charlie playing:\n%s", frame)
	}
	if !strings.Contains(frame, "Delta") {
		t.Errorf("frame does not show Delta next:\n%s", frame)
	}
}

// R1: esc drops the cursor; enter then does nothing.
func TestLiveQueueEscDropsCursor(t *testing.T) {
	m, fake := liveQueueModel(t, nil, "Alpha", "Bravo", "Charlie")
	livePress(t, m, "down")
	livePress(t, m, "esc")
	livePress(t, m, "enter")
	if len(fake.playAts) != 0 {
		t.Fatalf("PlayAt calls = %+v, want none after esc", fake.playAts)
	}
}

// R2: d removes the row under the cursor everywhere.
func TestLiveQueueRemoveRow(t *testing.T) {
	m, fake := liveQueueModel(t, nil, "Alpha", "Bravo", "Charlie")
	livePress(t, m, "down")
	livePress(t, m, "d")
	if len(fake.removes) != 1 || fake.removes[0].Idx != 1 || fake.removes[0].ID != PlaybackID(liveTracks("Alpha", "Bravo", "Charlie")[1]) {
		t.Fatalf("RemoveAt calls = %+v, want one at 1 for Bravo", fake.removes)
	}
	if got := liveTitles(m.queueTracks); got != "Alpha,Charlie" {
		t.Fatalf("host queue = %q, want Alpha,Charlie", got)
	}
	if got := m.vibeAIP.m.st.Ahead(); len(got) != 1 || got[0] != PlaybackID(m.queueTracks[1]) {
		t.Fatalf("stage ahead = %v, want Charlie only", got)
	}
}

// R3: f and l act on the row under the cursor.
func TestLiveQueueFavoriteRow(t *testing.T) {
	rp := &recordingProvider{}
	m, _ := liveQueueModel(t, rp, "Alpha", "Bravo")
	livePress(t, m, "down")
	for _, k := range []string{"f", "l"} {
		var saved *SaveTrackMsg
		for _, msg := range stageMsgs(t, press(m, k)) {
			if msg == nil {
				continue
			}
			if sm, ok := msg.(SaveTrackMsg); ok {
				cp := sm
				saved = &cp
			}
			_, next := m.Update(msg)
			musicFeed(t, m, next)
		}
		if saved == nil {
			t.Fatalf("%s on the cursor row sent no SaveTrackMsg", k)
		}
		if PlaybackID(saved.Track) != PlaybackID(m.queueTracks[1]) || saved.Track.Title != "Bravo" {
			t.Fatalf("%s SaveTrackMsg track = %+v, want Bravo", k, saved.Track)
		}
		if wantFav := k == "f"; saved.Favorite != wantFav {
			t.Fatalf("%s SaveTrackMsg Favorite = %v, want %v", k, saved.Favorite, wantFav)
		}
	}
	if len(rp.favorites) != 1 || rp.favorites[0] != "102" {
		t.Fatalf("favorites = %v, want Bravo (102)", rp.favorites)
	}
	if len(rp.library) != 1 || rp.library[0] != "102" {
		t.Fatalf("library = %v, want Bravo (102)", rp.library)
	}
}

// R4: ctrl+n on an album inserts its tracks after the playing track, the
// palette stays open and its bar names what is next and what follows.
func TestLiveQueueInsertNextAlbum(t *testing.T) {
	p := newMusicProvider()
	p.collTracks["l.a1"] = []provider.Track{
		{ID: "i.x1", CatalogID: "301", Title: "X1", Artist: "X", Duration: 100 * time.Second},
		{ID: "i.x2", CatalogID: "302", Title: "X2", Artist: "X", Duration: 100 * time.Second},
		{ID: "i.x3", CatalogID: "303", Title: "X3", Artist: "X", Duration: 100 * time.Second},
	}
	m, fake := liveQueueModel(t, p, "Alpha", "Bravo")
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	openSection(t, m, 2)
	livePress(t, m, "ctrl+n")
	if len(fake.inserts) != 1 {
		t.Fatalf("InsertNext calls = %v, want one album", fake.calls)
	}
	inserted := liveIDs(fake.inserts[0])
	if strings.Join(inserted, ",") != "i.x1,i.x2,i.x3" {
		t.Fatalf("inserted = %v, want i.x1,i.x2,i.x3", inserted)
	}
	if got := liveTitles(m.queueTracks); got != "Alpha,X1,X2,X3,Bravo" {
		t.Fatalf("host queue = %q, want Alpha,X1,X2,X3,Bravo", got)
	}
	if got := liveTitles(fake.Queue()); got != "Alpha,X1,X2,X3,Bravo" {
		t.Fatalf("player queue = %q, want Alpha,X1,X2,X3,Bravo", got)
	}
	if !m.vibeAIP.m.st.MusicOpen() {
		t.Fatal("the palette closed after ctrl+n")
	}
	frame := musicFrame(m, 0.1)
	if !strings.Contains(frame, "next: Blonde, 3 tracks, then Bravo") {
		t.Errorf("palette bar does not name next and then:\n%s", frame)
	}
}

// R4: the same through the palette menu.
func TestLiveQueueInsertNextMenu(t *testing.T) {
	p := newMusicProvider()
	m, fake := liveQueueModel(t, p, "Alpha", "Bravo")
	openFavorites(t, m)
	livePress(t, m, "ctrl+k")
	for range 4 {
		livePress(t, m, "down")
	}
	livePress(t, m, "enter")
	if len(fake.inserts) != 1 {
		t.Fatalf("menu play-next: InsertNext calls = %v, want one", fake.calls)
	}
	if got := liveTitles(m.queueTracks); got != "Alpha,Nikes,Bravo" {
		t.Fatalf("host queue = %q, want Alpha,Nikes,Bravo", got)
	}
}

// R4 trap: after InsertNext the host reads the player's actual ordering, here
// after a committed successor.
func TestLiveQueueInsertNextAfterCommitted(t *testing.T) {
	p := newMusicProvider()
	p.collTracks["l.a1"] = []provider.Track{
		{ID: "i.x1", CatalogID: "301", Title: "X1", Artist: "X", Duration: 100 * time.Second},
	}
	m, fake := liveQueueModel(t, p, "Alpha", "Bravo", "Charlie")
	fake.committedIdx = 1
	openSection(t, m, 2)
	livePress(t, m, "ctrl+n")
	if got := liveTitles(fake.Queue()); got != "Alpha,Bravo,X1,Charlie" {
		t.Fatalf("player queue = %q, want Alpha,Bravo,X1,Charlie", got)
	}
	if got := liveTitles(m.queueTracks); got != "Alpha,Bravo,X1,Charlie" {
		t.Fatalf("host queue = %q, want the player's ordering Alpha,Bravo,X1,Charlie", got)
	}
}

// R4 trap: a late album load must not land after the queue was replaced,
// not even while the replacement is still pending.
func TestLiveQueueNextLateAlbumDropped(t *testing.T) {
	p := newMusicProvider()
	m, fake := liveQueueModel(t, p, "Alpha", "Bravo")
	openSection(t, m, 2)
	_, cmd := m.Update(stageKeyMsg("ctrl+n"))
	msgs := stageMsgs(t, cmd)
	loadCmdFound := false
	for _, msg := range msgs {
		if _, isNext := msg.(musicNextMsg); !isNext {
			continue
		}
		_, load := m.Update(msg)
		if load == nil {
			t.Fatal("ctrl+n on the album produced no load command")
		}
		landed := load()
		loadCmdFound = true
		// Replace the queue, but leave the replacement pending.
		song := musicPlayMsg{items: []stage.MusicItem{{Kind: stage.MusicSong, ID: "301", Title: "Other", Artist: "Someone"}}}
		setCmd := m.handleMusicMsg(song)
		_, landedCmd := m.Update(landed)
		musicFeed(t, m, landedCmd)
		musicFeed(t, m, setCmd)
	}
	if !loadCmdFound {
		t.Fatal("the album load command was never produced")
	}
	if len(fake.inserts) != 0 {
		t.Fatalf("late album landed: inserts = %v, want none", fake.inserts)
	}
}

// R5: reaching a manually inserted track still starts one refill turn.
func TestLiveQueueRefillAfterInsertNext(t *testing.T) {
	m, _ := liveQueueModel(t, nil, "Alpha")
	x1 := provider.Track{ID: "i.x1", Title: "X1", Artist: "X"}
	x2 := provider.Track{ID: "i.x2", Title: "X2", Artist: "X"}
	m.queueTracks = append(m.queueTracks, x1, x2)
	m.queueIDs = liveIDs(m.queueTracks)
	x1State := player.State{Track: &x1, QueuePos: 2, Playing: true}
	if cmd := m.vibeAIStreamTick(x1State); cmd == nil {
		t.Fatal("no refill turn at the manually inserted track")
	}
	if !m.vibeAI.busy || !m.vibeAI.refill {
		t.Fatalf("turn busy=%v refill=%v, want one refill turn started", m.vibeAI.busy, m.vibeAI.refill)
	}
	m.vibeAI.busy = false
	if cmd := m.vibeAIStreamTick(x1State); cmd != nil {
		t.Fatal("a second refill turn started for the same track")
	}
}

// R6: the cursor stays on the same waiting track when playback advances.
func TestLiveQueueCursorStaysOnTrack(t *testing.T) {
	m, fake := liveQueueModel(t, nil, "Alpha", "Bravo", "Charlie", "Delta")
	livePress(t, m, "down")
	livePress(t, m, "down")
	bravo := m.queueTracks[1]
	_, _ = m.Update(playerStateMsg(player.State{Track: &bravo, QueuePos: 2, Playing: true}))
	livePress(t, m, "enter")
	if len(fake.playAts) != 1 || fake.playAts[0].Idx != 2 {
		t.Fatalf("PlayAt = %+v, want row 2 (Charlie), the cursor's track", fake.playAts)
	}
}

// R6: the cursor drops when its track starts playing.
func TestLiveQueueCursorDropsWhenItPlays(t *testing.T) {
	m, fake := liveQueueModel(t, nil, "Alpha", "Bravo", "Charlie")
	livePress(t, m, "down")
	livePress(t, m, "down")
	charlie := m.queueTracks[2]
	_, _ = m.Update(playerStateMsg(player.State{Track: &charlie, QueuePos: 3, Playing: true}))
	livePress(t, m, "enter")
	if len(fake.playAts) != 0 {
		t.Fatalf("PlayAt = %+v, want none: the cursor dropped", fake.playAts)
	}
}

// R7: a portion that lands while a remove is outstanding gets no append
// command until Update processes the remove result; then it lands once,
// in order, on every side.
func TestLiveQueuePortionDuringRemove(t *testing.T) {
	m, fake := liveQueueModel(t, nil, "Alpha", "Bravo", "Charlie")
	livePress(t, m, "down")
	msgs := stageMsgs(t, press(m, "d")) // RemoveAt executes; its result waits unprocessed.
	var doneMsg tea.Msg
	for _, msg := range msgs {
		if _, ok := msg.(queueDoneMsg); ok {
			doneMsg = msg
		}
	}
	if doneMsg == nil {
		t.Fatalf("remove produced no queue result: %v", msgs)
	}
	if got := liveTitles(m.queueTracks); got != "Alpha,Bravo,Charlie" {
		t.Fatalf("host queue before the result = %q, want unchanged", got)
	}
	de := []vibeai.Track{{ID: "i.d1", Title: "Delta"}, {ID: "i.e1", Title: "Echo"}}
	if appendCmd := m.vibeAIAppend(de); appendCmd != nil {
		t.Fatal("the portion append started while the remove result was outstanding")
	}
	if len(fake.appendQueueIDs) != 0 {
		t.Fatalf("player appends before the remove landed: %v", fake.appendQueueIDs)
	}
	_, next := m.Update(doneMsg)
	musicFeed(t, m, next)
	if got := liveTitles(m.queueTracks); got != "Alpha,Charlie,Delta,Echo" {
		t.Fatalf("host queue = %q, want Alpha,Charlie,Delta,Echo", got)
	}
	if got := liveTitles(fake.Queue()); got != "Alpha,Charlie,Delta,Echo" {
		t.Fatalf("player queue = %q, want Alpha,Charlie,Delta,Echo", got)
	}
	ahead := m.vibeAIP.m.st.Ahead()
	titles := []string{"Charlie", "Delta", "Echo"}
	if len(ahead) != len(titles) {
		t.Fatalf("stage ahead = %v, want %v", ahead, titles)
	}
	for i, a := range ahead {
		if a != PlaybackID(m.queueTracks[i+1]) {
			t.Fatalf("stage ahead[%d] = %q, want %q", i, a, PlaybackID(m.queueTracks[i+1]))
		}
	}
}

// R8: jumping over a row records no outcome for it; leaving the playing
// track is recorded as before.
func TestLiveQueueJumpNoSkipSignal(t *testing.T) {
	m, _ := liveQueueModel(t, nil, "Alpha", "Bravo", "Charlie")
	alpha := m.queueTracks[0]
	_, _ = m.Update(playerStateMsg(player.State{Track: &alpha, QueuePos: 1, Playing: true, Position: 40 * time.Second}))
	livePress(t, m, "down")
	livePress(t, m, "down")
	livePress(t, m, "enter")
	charlie := m.queueTracks[2]
	_, _ = m.Update(playerStateMsg(player.State{Track: &charlie, QueuePos: 3, Playing: true}))
	var ids []string
	for _, o := range m.vibeAI.pending {
		ids = append(ids, o.ID)
	}
	if len(ids) != 1 || ids[0] != PlaybackID(alpha) {
		t.Fatalf("outcomes = %v, want only Alpha recorded, nothing for Bravo", ids)
	}
}

// Trap: QueuePos at the last row of A,B,A — nothing waits, refill sees 0 ahead.
func TestLiveQueuePosLastDuplicate(t *testing.T) {
	m, _ := liveQueueModel(t, nil, "Alpha", "Bravo", "Alpha")
	last := m.queueTracks[2]
	state := player.State{Track: &last, QueuePos: 3, Playing: true}
	_, _ = m.Update(playerStateMsg(state))
	if ahead := m.vibeAIP.m.st.Ahead(); len(ahead) != 0 {
		t.Fatalf("stage ahead = %v, want nothing waiting at row 3", ahead)
	}
	n, ok := m.vibeAIAhead(state)
	if !ok || n != 0 {
		t.Fatalf("vibeAIAhead = %d,%v, want 0,true", n, ok)
	}
}

// Trap/D4: a committed row refuses the remove and stays, with the line shown.
func TestLiveQueueCommittedRefusal(t *testing.T) {
	m, fake := liveQueueModel(t, nil, "Alpha", "Bravo", "Charlie")
	fake.removeErr = player.ErrQueueCommitted
	livePress(t, m, "down")
	livePress(t, m, "d")
	if got := liveTitles(m.queueTracks); got != "Alpha,Bravo,Charlie" {
		t.Fatalf("host queue = %q, want unchanged", got)
	}
	if ahead := m.vibeAIP.m.st.Ahead(); len(ahead) != 2 {
		t.Fatalf("stage ahead = %v, want Bravo,Charlie still there", ahead)
	}
	frame := musicFrame(m, 0.5)
	if !strings.Contains(frame, "already mixing in") {
		t.Errorf("frame lacks the committed line:\n%s", frame)
	}
}

// D4: a changed queue refuses the play and changes nothing.
func TestLiveQueueChangedRefusal(t *testing.T) {
	m, fake := liveQueueModel(t, nil, "Alpha", "Bravo", "Charlie")
	fake.playErr = player.ErrQueueChanged
	livePress(t, m, "down")
	livePress(t, m, "enter")
	if got := m.vibeAIP.m.st.Ahead(); len(got) != 2 {
		t.Fatalf("stage ahead = %v, want unchanged", got)
	}
	frame := musicFrame(m, 0.5)
	if !strings.Contains(frame, "the queue has moved on") {
		t.Errorf("frame lacks the moved-on line:\n%s", frame)
	}
}

// R4: with nothing playing, play-next starts the track instead.
func TestLiveQueueInsertNextNothingPlaying(t *testing.T) {
	p := newMusicProvider()
	m, fake := liveQueueModel(t, p, "Alpha")
	m.playerState.Track = nil
	m.queueTracks = nil
	m.queueIDs = nil
	fake.queue = nil
	openFavorites(t, m)
	livePress(t, m, "ctrl+n")
	if len(fake.inserts) != 0 {
		t.Fatalf("InsertNext calls = %v, want a plain play", fake.calls)
	}
	if got := liveTitles(fake.Queue()); got != "Nikes" {
		t.Fatalf("player queue = %q, want Nikes playing", got)
	}
}

// Trap: removing the last waiting row triggers the refill check, so a staged
// portion lands right away.
func TestLiveQueueRemoveLastTriggersHandoff(t *testing.T) {
	m, _ := liveQueueModel(t, nil, "Alpha", "Bravo")
	m.vibeAI.staged = &vibeAIStaged{tracks: []vibeai.Track{{ID: "i.d1", Title: "Delta"}, {ID: "i.e1", Title: "Echo"}}}
	livePress(t, m, "down")
	livePress(t, m, "d")
	if got := liveTitles(m.queueTracks); got != "Alpha,Delta,Echo" {
		t.Fatalf("host queue = %q, want Alpha,Delta,Echo after the handoff", got)
	}
}

// FIFO: before any player call and before Update sees a successful or
// failed set/append result, the host queue, the playing track and the
// manual selection are unchanged; the next op starts only from the
// completion handling.
func TestLiveQueueHostChangesOnlyOnConfirmation(t *testing.T) {
	m, fake := liveQueueModel(t, nil, "Alpha", "Bravo")
	prevSel := &musicSelection{tracks: liveTracks("Alpha")}
	m.musicLast = prevSel

	setCmd := m.setQueue(liveTracks("Charlie"))
	if setCmd == nil {
		t.Fatal("the set produced no command")
	}
	if got := liveTitles(m.queueTracks); got != "Alpha,Bravo" {
		t.Fatalf("host queue before the player call = %q, want unchanged", got)
	}
	if len(fake.setQueueIDs) != 0 {
		t.Fatalf("player set ran before its command executed: %v", fake.setQueueIDs)
	}
	setMsg := setCmd()
	if _, ok := setMsg.(queueDoneMsg); !ok {
		t.Fatalf("set result = %T, want queueDoneMsg", setMsg)
	}
	if got := liveTitles(fake.Queue()); got != "Charlie" {
		t.Fatalf("player queue after the call = %q, want Charlie", got)
	}
	if got := liveTitles(m.queueTracks); got != "Alpha,Bravo" {
		t.Fatalf("host queue before Update = %q, want unchanged", got)
	}
	if m.musicLast != prevSel || m.playerState.Track == nil || m.playerState.Track.Title != "Alpha" {
		t.Fatalf("selection/track moved before Update: last=%v track=%+v", m.musicLast, m.playerState.Track)
	}
	if cmd := m.vibeAIAppend([]vibeai.Track{{ID: "i.delta1", Title: "Delta"}}); cmd != nil {
		t.Fatal("the append started before the set result was delivered")
	}
	if len(fake.appendQueueIDs) != 0 {
		t.Fatalf("player appends before the set landed: %v", fake.appendQueueIDs)
	}

	_, next := m.Update(setMsg)
	if got := liveTitles(m.queueTracks); got != "Charlie" {
		t.Fatalf("host queue after confirmation = %q, want Charlie", got)
	}
	if m.musicLast != nil {
		t.Fatal("the confirmed agent set kept the manual selection")
	}
	musicFeed(t, m, next)
	if got := liveTitles(m.queueTracks); got != "Charlie,Delta" {
		t.Fatalf("host queue after the queued append = %q, want Charlie,Delta", got)
	}
	if got := liveTitles(fake.Queue()); got != "Charlie,Delta" {
		t.Fatalf("player queue after the queued append = %q, want Charlie,Delta", got)
	}

	prevSel = &musicSelection{tracks: liveTracks("Charlie")}
	m.musicLast = prevSel
	fake.setErr = errors.New("set refused")
	failMsg := m.setQueue(liveTracks("Echo"))()
	if got := liveTitles(m.queueTracks); got != "Charlie,Delta" {
		t.Fatalf("host queue before the failed result = %q, want unchanged", got)
	}
	_, _ = m.Update(failMsg)
	if got := liveTitles(m.queueTracks); got != "Charlie,Delta" {
		t.Fatalf("host queue after the failed set = %q, want unchanged", got)
	}
	if m.musicLast != prevSel {
		t.Fatal("the failed set moved the manual selection")
	}
	if m.errMsg == "" {
		t.Fatal("the failed set left no visible error")
	}
	fake.setErr = nil

	fake.appendErr = errors.New("append refused")
	appMsg := m.vibeAIAppend([]vibeai.Track{{ID: "i.echo1", Title: "Echo"}})()
	_, _ = m.Update(appMsg)
	if got := liveTitles(m.queueTracks); got != "Charlie,Delta" {
		t.Fatalf("host queue after the failed append = %q, want unchanged", got)
	}
	if m.musicLast != prevSel {
		t.Fatal("the failed append moved the manual selection")
	}
}

// D5: an engine without QueueEditor cannot edit the queue.
func TestLiveQueueNoEditor(t *testing.T) {
	m, _ := liveQueueModel(t, nil, "Alpha", "Bravo", "Charlie")
	m.player = newMockPlayer()
	livePress(t, m, "down")
	livePress(t, m, "d")
	if got := liveTitles(m.queueTracks); got != "Alpha,Bravo,Charlie" {
		t.Fatalf("host queue = %q, want unchanged", got)
	}
	frame := musicFrame(m, 0.5)
	if !strings.Contains(frame, "cannot edit the queue") {
		t.Errorf("frame lacks the no-editor line:\n%s", frame)
	}
}
