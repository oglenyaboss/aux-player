package tui

import (
	"errors"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/oglenyaboss/aux-player/internal/player"
	"github.com/oglenyaboss/aux-player/internal/provider"
	"github.com/oglenyaboss/aux-player/internal/stage"
	"github.com/oglenyaboss/aux-player/internal/vibeai"
	"github.com/oglenyaboss/aux-player/internal/vibeai/memory"
)

// F1: a queued steer writes memory on the old engine before the swap; the
// adopted engine's next turn must reload instead of overwriting that entry.
func TestNewStreamRunsQueuedSteerKeepsEntryAfterAdopt(t *testing.T) {
	m, _ := nsQueueModel(t, "A", "B", "C")
	mem := &nsMemory{}
	old := &nsFakeEngine{mem: mem, writeOnTurn: "steer", tracks: nsTracks("o")}
	m.vibeAI.engine = old
	ne := &nsFakeEngine{mem: mem, tracks: nsTracks("x", "y", "z")}
	nsSwapFactory(t, ne)
	p := newNSPump()
	p.feed(waitVibeAI(m.vibeAI.events))
	p.feed(m.handleVibeAIMsg(VibeAINewStreamMsg{Text: "new"}))
	m.handleVibeAIMsg(VibeAISubmitMsg{Text: "steer"})
	p.next(t, m)
	p.next(t, m)
	p.next(t, m)
	if got := strings.Join(mem.snapshot(), ","); got != "steer" {
		t.Fatalf("on swap disk=%q, want steer", got)
	}
	ne.writeOnTurn = "next"
	p.feed(m.handleVibeAIMsg(VibeAISubmitMsg{Text: "next"}))
	for range 8 {
		if _, isDone := p.next(t, m).(vibeAIDoneMsg); isDone {
			break
		}
	}
	if got := strings.Join(mem.snapshot(), ","); got != "steer,next" {
		t.Fatalf("after next disk=%q, want steer,next (adopted engine kept the steer entry)", got)
	}
	if ne.reloadCount() == 0 {
		t.Fatal("adopted engine never reloaded memory")
	}
}

// F2: a failed reload fails closed on every retry; no turn ever writes.
func TestNewStreamRunsReloadErrorBlocksRetries(t *testing.T) {
	m, _ := nsQueueModel(t, "A", "B", "C")
	mem := &nsMemory{}
	old := &nsFakeEngine{mem: mem, reloadErr: errors.New("locked"), writeOnTurn: "old"}
	m.vibeAI.engine = old
	newE := &nsFakeEngine{mem: mem, writeOnTurn: "new", err: errors.New("failed")}
	nsSwapFactory(t, newE)
	p := newNSPump()
	p.feed(m.handleVibeAIMsg(VibeAINewStreamMsg{Text: "new"}))
	p.next(t, m)
	p.feed(waitVibeAI(m.vibeAI.events))
	for _, txt := range []string{"first", "retry"} {
		p.feed(m.handleVibeAIMsg(VibeAISubmitMsg{Text: txt}))
		d := p.next(t, m).(vibeAIDoneMsg)
		if d.err == nil || !strings.Contains(d.err.Error(), "locked") {
			t.Fatalf("%s err=%v, want the reload failure", txt, d.err)
		}
		if got := strings.Join(mem.snapshot(), ","); got != "new" {
			t.Fatalf("%s disk=%q, want unchanged new", txt, got)
		}
	}
	if len(old.turnList()) != 0 {
		t.Fatalf("old engine turned despite failed reloads: %v", old.turnList())
	}
}

// F2 delayed: the gather writes after the first steer was scheduled (and
// cancelled by the second); the surviving steer still reloads first.
func TestNewStreamRunsDelayedCancelledSteerKeepsNewEntry(t *testing.T) {
	m, _ := nsQueueModel(t, "A", "B", "C")
	mem := &nsMemory{}
	old := &nsFakeEngine{mem: mem, writeOnTurn: "old"}
	m.vibeAI.engine = old
	g := nsSendNewStream(m, "fresh")
	g.turnShared.Lock()
	m.dropGather()
	first := m.handleVibeAIMsg(VibeAISubmitMsg{Text: "first"})
	mem.writeAll([]string{"new"})
	second := m.handleVibeAIMsg(VibeAISubmitMsg{Text: "second"})
	g.turnShared.Unlock()
	first()
	second()
	if got := old.turnList(); len(got) != 1 || got[0] != "second" {
		t.Fatalf("turns=%v, want only second (the cancelled first must not turn)", got)
	}
	if got := strings.Join(mem.snapshot(), ","); got != "new,old" {
		t.Fatalf("disk=%q, want new,old (the delayed surviving steer reloaded)", got)
	}
}

// F3: a settings memory edit cannot slip between a gather turn's snapshot
// and its write: it waits on the same gate, then applies on top.
func TestNewStreamRunsSettingsEditWaitsForGatherTurn(t *testing.T) {
	isolatedHome(t)
	m, _ := nsQueueModel(t, "A", "B")
	g := nsSendNewStream(m, "fresh")
	snap, err := memory.Open(vibeMemoryPath(), memory.DefaultLimit)
	if err != nil {
		t.Fatal(err)
	}
	g.turnShared.Lock()
	m.vibeAIP.m.act(stage.MemoryAdd{Text: "likes brass"})
	editCmd := m.vibeAIP.m.flush()
	done := make(chan tea.Msg, 1)
	go func() { done <- editCmd() }()
	select {
	case <-done:
		t.Fatal("settings edit ran while the gather turn held the gate")
	case <-time.After(80 * time.Millisecond):
	}
	if err := snap.Add("prefers violins", "heard"); err != nil {
		t.Fatal(err)
	}
	g.turnShared.Unlock()
	var msg stageMemoryMsg
	select {
	case raw := <-done:
		var ok bool
		msg, ok = raw.(stageMemoryMsg)
		if !ok {
			t.Fatalf("edit answered %#v, want stageMemoryMsg", raw)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("settings edit never completed after the gate freed")
	}
	if msg.err != "" {
		t.Fatalf("edit error=%q", msg.err)
	}
	var texts []string
	for _, e := range diskMemory(t) {
		texts = append(texts, e.Text)
	}
	if !strings.Contains(strings.Join(texts, ","), "prefers violins") || !strings.Contains(strings.Join(texts, ","), "likes brass") {
		t.Fatalf("disk=%v, want both the gather entry and the settings edit", texts)
	}
}

// F7: steer and rating captured while gathering land on the old run even
// when their stage commands are delivered after the swap landed.
func TestNewStreamRunsSteerAndRatingLandOnOldBeforeSwap(t *testing.T) {
	m, _ := nsQueueModel(t, "A", "B", "C")
	m.vibeAI.feed.land(nsTracks("i.a", "i.b", "i.c"))
	m.vibeAIP.m.query = "old"
	old := &nsFakeEngine{}
	m.vibeAI.engine = old
	g := nsSendNewStream(m, "fresh")
	neo := &nsFakeEngine{}
	g.engine = neo
	cmd := nsGatherHandle(m, vibeAIDoneMsg{tracks: nsTracks("x", "y", "z")})
	delayed := stageMsgs(t, press(m, "+"))
	press(m, "/")
	for _, ch := range "darker" {
		press(m, string(ch))
	}
	delayed = append(delayed, stageMsgs(t, press(m, "enter"))...)
	nsFeed(t, m, cmd)
	for _, msg := range delayed {
		if msg == nil {
			continue
		}
		_, c := m.Update(msg)
		if c != nil {
			nsFeed(t, m, c)
		}
	}
	if got := old.turnList(); len(got) != 1 || got[0] != "darker" {
		t.Fatalf("old turns=%v, want [darker]", got)
	}
	if len(neo.turnList()) != 0 {
		t.Fatalf("new turns=%v, want none (no cross-run routing)", neo.turnList())
	}
	if len(neo.recordList()) != 0 {
		t.Fatalf("new records=%v, want none (the rating belongs to the old track)", neo.recordList())
	}
	found := false
	for _, batch := range old.recordList() {
		for _, o := range batch {
			if o.ID == "i.a" && o.Kind == "more" {
				found = true
			}
		}
	}
	if !found {
		t.Fatalf("old records=%v, want the i.a rating", old.recordList())
	}
}

// F4: a steer sent while the swap set is in flight runs on the detached old
// engine with automatic defaults; nothing hangs and the old waiter retires.
func TestNewStreamRunsSteerDuringSwapAskDefaults(t *testing.T) {
	m, _ := nsQueueModel(t, "A", "B", "C")
	old := m.vibeAI
	waiterDone := make(chan tea.Msg, 1)
	go func() { waiterDone <- waitVibeAI(old.events)() }()
	next := &nsFakeEngine{tracks: nsTracks("x", "y", "z")}
	firstSteer := &nsFakeEngine{askQ: []vibeai.Question{{Question: "which?", Options: []string{"a", "b"}}}, tracks: nsTracks("o1")}
	nsSwapFactory(t, next, firstSteer)
	send := m.handleVibeAIMsg(VibeAINewStreamMsg{Text: "new"})
	cmds := send().(tea.BatchMsg)
	cmds[1]()
	_, batch := m.Update(cmds[0]())
	set := batch().(tea.BatchMsg)[1]
	m.handleVibeAIMsg(VibeAISubmitMsg{Text: "darker"})
	_, late := m.Update(set())
	done := make(chan struct{})
	go func() { late(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("detached steer during the swap hung (unserviced ask)")
	}
	if got := firstSteer.turnList(); len(got) != 1 || got[0] != "darker" {
		t.Fatalf("old engine turns=%v, want [darker]", got)
	}
	if got := firstSteer.askAnswerList(); len(got) != 1 || got[0] != "" {
		t.Fatalf("ask answers=%q, want one automatic default", got)
	}
	if len(next.turnList()) != 1 || next.turnList()[0] != "new" {
		t.Fatalf("new engine turns=%v, want only the gather turn", next.turnList())
	}
	if firstSteer.closeCount() != 1 {
		t.Fatalf("old engine closes=%d, want 1", firstSteer.closeCount())
	}
	select {
	case <-waiterDone:
	case <-time.After(time.Second):
		t.Fatal("old event waiter still blocked after the swap")
	}
	if !m.vibeAI.turnShared.TryLock() {
		t.Fatal("turn lock still held after the detached steer")
	}
	m.vibeAI.turnShared.Unlock()
}

// F23: an ordinary swap wakes the old run's event waiter.
func TestNewStreamRunsSwapRetiresOldWaiter(t *testing.T) {
	m, _ := nsQueueModel(t, "A", "B", "C")
	old := m.vibeAI
	waiterDone := make(chan tea.Msg, 1)
	go func() { waiterDone <- waitVibeAI(old.events)() }()
	nsSendNewStream(m, "new")
	nsFeed(t, m, nsGatherHandle(m, vibeAIDoneMsg{tracks: nsTracks("x", "y", "z")}))
	select {
	case <-waiterDone:
	case <-time.After(time.Second):
		t.Fatal("old event waiter still blocked after a successful swap")
	}
}

// F10: outcomes taken by a scheduled-but-unexecuted steer command stay
// flushable on quit, exactly once, and the delayed command records nothing.
func TestNewStreamRunsQuitFlushesScheduledOutcomesOnce(t *testing.T) {
	m, _ := nsQueueModel(t, "A", "B", "C")
	old := &nsFakeEngine{}
	m.vibeAI.engine = old
	g := nsSendNewStream(m, "fresh")
	e := &nsFakeEngine{}
	g.engine = e
	m.handleVibeAIMsg(VibeAISubmitMsg{Text: "darker"})
	a := m.queueTracks[0]
	b := m.queueTracks[1]
	m.Update(playerStateMsg(player.State{Track: &a, QueuePos: 1, Playing: true, Position: 180 * time.Second}))
	m.Update(playerStateMsg(player.State{Track: &b, QueuePos: 2, Playing: true}))
	played := false
	for _, o := range m.vibeAI.pending {
		if o.ID == "i.a" && o.Kind == "played" {
			played = true
		}
	}
	if !played {
		t.Fatalf("pending=%v, want the played outcome for A", m.vibeAI.pending)
	}
	batch := nsGatherHandle(m, vibeAIDoneMsg{tracks: nsTracks("x", "y", "z")})().(tea.BatchMsg)
	steer := batch[1]
	m.handleKey(ctrlCMsg())
	steer()
	if old.closeCount() != 1 || e.closeCount() != 1 {
		t.Fatalf("closes old=%d gather=%d, want 1 and 1", old.closeCount(), e.closeCount())
	}
	count := 0
	for _, rec := range old.recordList() {
		for _, o := range rec {
			if o.ID == "i.a" && o.Kind == "played" {
				count++
			}
		}
	}
	if count != 1 {
		t.Fatalf("played outcome recorded %d times, want exactly 1 (records=%v)", count, old.recordList())
	}
}

// F15: an old portion handoff must not erase the fresh gathering status.
func TestNewStreamRunsHandoffKeepsGatheringLine(t *testing.T) {
	m, _ := nsQueueModel(t, "A", "B", "C")
	m.vibeAI.staged = &vibeAIStaged{tracks: nsTracks("D", "E"), refill: true}
	nsSendNewStream(m, "new")
	if frame := musicFrame(m, 0.3); !strings.Contains(frame, "gathering a new stream") {
		t.Fatalf("before handoff the frame lacks the gathering line:\n%s", frame)
	}
	tr := m.queueTracks[2]
	m.playerState.Track = &tr
	m.playerState.QueuePos = 3
	nsFeed(t, m, m.vibeAIHandoff(m.playerState))
	if frame := musicFrame(m, 0.3); !strings.Contains(frame, "gathering a new stream") {
		t.Fatalf("after handoff the gathering line vanished:\n%s", frame)
	}
	press(m, "ctrl+k")
	if frame := musicFrame(m, 0.3); !strings.Contains(frame, "stop gathering") {
		t.Fatalf("after handoff the stop-gathering action vanished:\n%s", frame)
	}
}

// F16: a failed gather resumes the existing manual-follow session instead of
// starting a fresh one over the same selection.
func TestNewStreamRunsGatherFailureKeepsFollowSession(t *testing.T) {
	m, _ := musicTestModel(t, newMusicProvider())
	followOn(t, m)
	playBlonde(t, m)
	r := m.vibeAI
	m.Update(vibeAIDoneMsg{gen: r.gen, tracks: vibeTracks()})
	if r.staged == nil {
		t.Fatal("precondition: the follow portion is not staged")
	}
	session := r.session
	nsSendNewStream(m, "new")
	nsFeed(t, m, nsGatherHandle(m, vibeAIDoneMsg{err: errors.New("timeout")}))
	if r.staged == nil {
		t.Fatal("the staged follow portion was discarded by the failed gather")
	}
	if r.session != session {
		t.Fatalf("session=%d, want %d (the existing follow, not a restart)", r.session, session)
	}
	if r.busy {
		t.Fatal("a fresh follow turn restarted after the failed gather")
	}
}

// F17: the steer-before-swap portion is staged on the old stream, so a
// refused swap keeps it instead of silently dropping it.
func TestNewStreamRunsRefusedSwapKeepsSteerPortion(t *testing.T) {
	m, f := nsQueueModel(t, "A", "B", "C")
	m.vibeAI.stream = true
	f.setErr = errors.New("refused")
	old := &nsFakeEngine{tracks: nsTracks("old1", "old2")}
	m.vibeAI.engine = old
	nsSwapFactory(t, &nsFakeEngine{tracks: nsTracks("x", "y", "z")})
	p := newNSPump()
	p.feed(waitVibeAI(m.vibeAI.events))
	p.feed(m.handleVibeAIMsg(VibeAINewStreamMsg{Text: "new"}))
	m.handleVibeAIMsg(VibeAISubmitMsg{Text: "steer"})
	p.next(t, m)
	p.next(t, m)
	p.next(t, m)
	if got := old.turnList(); len(got) != 1 || got[0] != "steer" {
		t.Fatalf("old turns=%v, want [steer]", got)
	}
	if got := liveTitles(f.Queue()); got != "A,B,C" {
		t.Fatalf("player queue=%s, want A,B,C after the refused swap", got)
	}
	stagedIDs := ""
	if m.vibeAI.staged != nil {
		ids := make([]string, len(m.vibeAI.staged.tracks))
		for i, tr := range m.vibeAI.staged.tracks {
			ids[i] = tr.ID
		}
		stagedIDs = strings.Join(ids, ",")
	}
	if stagedIDs != "old1,old2" {
		t.Fatalf("staged=%+v, want the steered portion kept for the old stream", m.vibeAI.staged)
	}
	if m.vibeAI.gather != nil {
		t.Fatal("gathering survived the refused swap")
	}
}

// F9: a failed background playlist save reports its reason without offering
// a w retry that would save different music.
func TestNewStreamRunsPlaylistFailureNoRetry(t *testing.T) {
	m, _ := nsQueueModel(t, "A", "B", "C")
	m.vibeAI.feed.land(nsTracks("i.a", "i.b", "i.c"))
	m.vibeAI.tracks = m.vibeAI.feed.tracks
	m.vibeAI.portion = 1
	old := &nsFakeEngine{}
	m.vibeAI.engine = old
	g := nsSendNewStream(m, "playlist")
	g.playlist = &vibeai.PlaylistPlan{Name: "p", Size: 5}
	m.handleVibeAIMsg(vibeAISavedMsg{run: g, gen: g.gen, err: errors.New("timeout")})
	frame := musicFrame(m, 0.3)
	if strings.Contains(frame, "w to retry") {
		t.Fatalf("frame offers a w retry for the background playlist:\n%s", frame)
	}
	if !strings.Contains(frame, "timeout") {
		t.Fatalf("frame lacks the real failure reason:\n%s", frame)
	}
}

// F21: a saved background playlist refreshes the cached Playlists list, and
// its event waiter retires.
func TestNewStreamRunsPlaylistSaveRefreshesList(t *testing.T) {
	p := newMusicProvider()
	m, _ := liveQueueModel(t, p, "A", "B", "C")
	m.vibeAI.stream = false
	g := nsSendNewStream(m, "mix")
	g.playlist = &vibeai.PlaylistPlan{Name: "aux mix", Size: 5}
	waiterDone := make(chan tea.Msg, 1)
	go func() { waiterDone <- waitVibeAI(g.events)() }()
	openSection(t, m, 1)
	p.playlists = append(p.playlists, provider.Playlist{ID: "p.new", Name: "aux mix", TrackCount: 5})
	musicFeed(t, m, func() tea.Msg {
		return vibeAISavedMsg{run: g, gen: g.gen, id: "p.new", name: "aux mix", n: 5, created: true}
	})
	m.vibeAIP.m.st.Step(8)
	if frame := musicFrame(m, 0.5); !strings.Contains(frame, "aux mix") {
		t.Fatalf("saved playlist is missing from the refreshed list (calls=%v):\n%s", p.calls, frame)
	}
	select {
	case <-waiterDone:
	case <-time.After(time.Second):
		t.Fatal("gather event waiter still blocked after the playlist save closed the run")
	}
}

// F22 + stale manual ownership: a confirmed swap adopts the new request as
// the playlist name and drops the manual selection; a refused swap does not.
func TestNewStreamRunsAdoptQueryAndMusicLast(t *testing.T) {
	t.Run("success adopts", func(t *testing.T) {
		m, _ := nsQueueModel(t, "A", "B", "C")
		m.vibeAIP.m.query = "old"
		m.musicLast = &musicSelection{}
		p := &sqFakeProvider{}
		m.provider = p
		nsSendNewStream(m, "new")
		nsFeed(t, m, nsGatherHandle(m, vibeAIDoneMsg{tracks: nsTracks("x", "y", "z")}))
		if got := m.vibeAIP.m.Query(); got != "new" {
			t.Fatalf("query=%q, want new after the confirmed swap", got)
		}
		if m.musicLast != nil {
			t.Fatal("stale musicLast survived the confirmed swap")
		}
		nsFeed(t, m, press(m, "w"))
		if len(p.creates) != 1 {
			t.Fatalf("creates=%+v, want one playlist saved through the provider", p.creates)
		}
		if p.creates[0].name != "AUX \u00b7 new" {
			t.Fatalf("save name=%q, want AUX \u00b7 new", p.creates[0].name)
		}
		if got := sqIDs(p.creates[0].ids); got != "x,y,z" {
			t.Fatalf("save ids=%q, want x,y,z", got)
		}
	})
	t.Run("failure keeps", func(t *testing.T) {
		m, f := nsQueueModel(t, "A", "B", "C")
		f.setErr = errors.New("refused")
		m.vibeAIP.m.query = "old"
		sel := &musicSelection{}
		m.musicLast = sel
		nsSendNewStream(m, "new")
		nsFeed(t, m, nsGatherHandle(m, vibeAIDoneMsg{tracks: nsTracks("x", "y", "z")}))
		if got := m.vibeAIP.m.Query(); got != "old" {
			t.Fatalf("query=%q, want old after the refused swap", got)
		}
		if m.musicLast != sel {
			t.Fatal("musicLast was cleared by a refused swap")
		}
	})
}

// F20: gathered artwork is registered for the swapped queue's tracks.
func TestNewStreamRunsSwapRegistersArtwork(t *testing.T) {
	m, _ := nsQueueModel(t, "A", "B", "C")
	tr := nsTracks("x", "y", "z")
	tr[0].ArtworkURL = "https://example.invalid/{w}/cover.jpg"
	g := nsSendNewStream(m, "fresh")
	m.handleVibeAIMsg(vibeAIPickMsg{gen: g.gen, run: g, pick: vibeai.Pick{Track: tr[0], Accepted: true}})
	nsFeed(t, m, nsGatherHandle(m, vibeAIDoneMsg{tracks: tr}))
	s := m.vibeAIP.m
	s.drainWanted()
	if s.artURL["x"] == "" {
		t.Fatal("no artwork URL registered for the gathered track")
	}
	if s.needsArt["x"] {
		t.Fatal("host still reports the gathered cover URL missing")
	}
}
