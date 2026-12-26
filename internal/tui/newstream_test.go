package tui

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/oglenyaboss/aux-player/internal/player"
	"github.com/oglenyaboss/aux-player/internal/stage"
	"github.com/oglenyaboss/aux-player/internal/vibeai"
)

// nsCollect runs a command tree with a timeout per leaf, flattening
// batches; a leaf that stays blocked (an event wait) is abandoned.
func nsCollect(cmd tea.Cmd, depth int) []tea.Msg {
	if cmd == nil || depth > 8 {
		return nil
	}
	ch := make(chan tea.Msg, 1)
	go func() { ch <- cmd() }()
	var msg tea.Msg
	select {
	case msg = <-ch:
	case <-time.After(150 * time.Millisecond):
		return nil
	}
	if batch, ok := msg.(tea.BatchMsg); ok {
		var out []tea.Msg
		for _, leaf := range batch {
			out = append(out, nsCollect(leaf, depth+1)...)
		}
		return out
	}
	if msg == nil {
		return nil
	}
	return []tea.Msg{msg}
}

// nsFeed drives a command tree to exhaustion, feeding every landed message
// back through Update.
func nsFeed(t *testing.T, m *Model, cmd tea.Cmd) {
	t.Helper()
	for range 24 {
		if cmd == nil {
			return
		}
		msgs := nsCollect(cmd, 0)
		if len(msgs) == 0 {
			return
		}
		var nexts []tea.Cmd
		for _, msg := range msgs {
			_, next := m.Update(msg)
			nexts = append(nexts, next)
		}
		cmd = tea.Batch(nexts...)
	}
	t.Fatal("nsFeed did not settle")
}

func nsSendNewStream(m *Model, text string) *vibeAIRun {
	m.handleVibeAIMsg(VibeAINewStreamMsg{Text: text})
	return m.vibeAI.gather
}

func nsGatherHandle(m *Model, msg vibeAIDoneMsg) tea.Cmd {
	msg.run = m.vibeAI.gather
	msg.gen = m.vibeAI.gather.gen
	return m.handleVibeAIMsg(msg)
}

func nsTracks(ids ...string) []vibeai.Track {
	out := make([]vibeai.Track, len(ids))
	for i, id := range ids {
		out[i] = vibeai.Track{ID: id, Artist: "Artist " + id, Title: strings.ToUpper(id)}
	}
	return out
}

func nsQueueModel(t *testing.T, titles ...string) (*Model, *queueEditorFake) {
	t.Helper()
	m, fake := liveQueueModel(t, nil, titles...)
	m.vibeAI.stream = false
	return m, fake
}

func nsPlayRow(t *testing.T, m *Model, idx int) {
	t.Helper()
	tr := m.queueTracks[idx]
	_, _ = m.Update(playerStateMsg(player.State{Track: &tr, QueuePos: idx + 1, Playing: true}))
}

func TestNewStreamRKeyEscKeepsPlaying(t *testing.T) {
	m, fake := nsQueueModel(t, "A", "B", "C")
	nsPlayRow(t, m, 1)
	press(m, "r")
	if !m.vibeAIP.m.st.MusicOpen() {
		t.Fatal("r did not open the agent palette")
	}
	if m.vibeAIP.m.st.Phase() != stage.PhPlay {
		t.Fatalf("phase=%v, want PhPlay", m.vibeAIP.m.st.Phase())
	}
	press(m, "esc")
	if m.vibeAIP.m.st.MusicOpen() {
		t.Fatal("esc did not close the palette")
	}
	if m.vibeAIP.m.st.Phase() != stage.PhPlay {
		t.Fatalf("phase=%v, want PhPlay", m.vibeAIP.m.st.Phase())
	}
	if m.playerState.Track == nil || m.playerState.Track.Title != "B" {
		t.Fatalf("playing=%+v, want B", m.playerState.Track)
	}
	if got := liveTitles(m.queueTracks); got != "A,B,C" {
		t.Fatalf("host queue=%s, want A,B,C", got)
	}
	if len(fake.setQueueIDs) != 0 || len(fake.calls) != 0 {
		t.Fatalf("player calls set=%v calls=%v, want none", fake.setQueueIDs, fake.calls)
	}
	if m.vibeAI.gather != nil || m.vibeAI.busy {
		t.Fatalf("gather=%v busy=%v, want no turn started", m.vibeAI.gather, m.vibeAI.busy)
	}
}

func TestNewStreamPaletteRowsAndDefaults(t *testing.T) {
	for _, tc := range []struct {
		key  string
		want string
	}{
		{"/", "steer"},
		{"r", "fresh"},
	} {
		m, _ := nsQueueModel(t, "A", "B", "C")
		press(m, tc.key)
		for _, r := range "darker" {
			press(m, string(r))
		}
		musicStep(m, 0.5)
		frame := auxFrame(m, 160, 45)
		if !strings.Contains(frame, "steer this stream") || !strings.Contains(frame, "new stream") {
			t.Fatalf("%s: frame lacks both rows:\n%s", tc.key, frame)
		}
		msgs := stageMsgs(t, press(m, "enter"))
		if len(msgs) != 1 {
			t.Fatalf("%s: enter msgs=%#v, want one", tc.key, msgs)
		}
		switch tc.want {
		case "steer":
			sub, ok := msgs[0].(VibeAISubmitMsg)
			if !ok || sub.Fresh || sub.Text != "darker" {
				t.Fatalf("/ enter=%#v, want steer submit of darker", msgs[0])
			}
		case "fresh":
			sub, ok := msgs[0].(VibeAINewStreamMsg)
			if !ok || sub.Text != "darker" {
				t.Fatalf("r enter=%#v, want new stream submit of darker", msgs[0])
			}
		}
	}
}

func TestNewStreamGatheringKeepsPlaying(t *testing.T) {
	m, fake := nsQueueModel(t, "A", "B", "C")
	m.vibeAI.stream = true
	nsPlayRow(t, m, 1)
	g := nsSendNewStream(m, "darker")
	if g == nil || m.vibeAI.gather != g {
		t.Fatal("no gathering run")
	}
	musicStep(m, 40)
	nsPlayRow(t, m, 2)
	if len(fake.setQueueIDs) != 0 {
		t.Fatalf("SetQueue ran while gathering: %v", fake.setQueueIDs)
	}
	if got := liveTitles(m.queueTracks); got != "A,B,C" {
		t.Fatalf("host queue=%s, want A,B,C", got)
	}
	if m.vibeAI.busy {
		t.Fatal("a refill turn started beside the gathering")
	}
	if frame := musicFrame(m, 0.2); !strings.Contains(frame, "gathering a new stream") {
		t.Fatalf("frame lacks the gathering line:\n%s", frame)
	}
	if cmd := press(m, "space"); cmd != nil {
		_ = cmd()
	}
	if !fake.pauseCalled {
		t.Fatal("space did not pause while gathering")
	}
}

func TestNewStreamSwapOnPortion(t *testing.T) {
	m, fake := nsQueueModel(t, "A", "B", "C")
	old := &nsFakeEngine{name: "old", mem: &nsMemory{}}
	m.vibeAI.engine = old
	g := nsSendNewStream(m, "darker")
	cmd := nsGatherHandle(m, vibeAIDoneMsg{tracks: nsTracks("x1", "y1", "z1"), elapsed: time.Second})
	nsFeed(t, m, cmd)
	if got := liveTitles(m.queueTracks); got != "X1,Y1,Z1" {
		t.Fatalf("host queue=%s, want X1,Y1,Z1", got)
	}
	if got := liveTitles(fake.Queue()); got != "X1,Y1,Z1" {
		t.Fatalf("player queue=%s, want X1,Y1,Z1", got)
	}
	if got := strings.Join(fake.setQueueIDs, ","); got != "x1,y1,z1" {
		t.Fatalf("setQueueIDs=%s, want x1,y1,z1 once", got)
	}
	if m.vibeAI != g {
		t.Fatal("the gathered run did not become the live run")
	}
	if old.closeCount() != 1 {
		t.Fatalf("old engine closes=%d, want 1", old.closeCount())
	}
	if frame := musicFrame(m, 0.2); !strings.Contains(frame, `new stream: "darker"`) {
		t.Fatalf("frame lacks the swap notice:\n%s", frame)
	}
}

func TestNewStreamFailureKeepsOldStream(t *testing.T) {
	m, fake := nsQueueModel(t, "A", "B", "C")
	m.vibeAI.stream = true
	m.playerState.Track = &m.queueTracks[1]
	m.playerState.QueuePos = 2
	nsSendNewStream(m, "darker")
	cmd := nsGatherHandle(m, vibeAIDoneMsg{err: errors.New("timeout")})
	nsFeed(t, m, cmd)
	if got := liveTitles(fake.Queue()); got != "A,B,C" {
		t.Fatalf("player queue=%s, want A,B,C", got)
	}
	if m.vibeAI.gather != nil {
		t.Fatal("gathering run survived its failure")
	}
	if frame := musicFrame(m, 0.2); !strings.Contains(frame, "timeout") {
		t.Fatalf("frame lacks the failure reason:\n%s", frame)
	}
	if !m.vibeAI.busy || !m.vibeAI.refill {
		t.Fatalf("busy=%v refill=%v, want the old stream's refill restarted", m.vibeAI.busy, m.vibeAI.refill)
	}
}

func TestNewStreamSecondReplacesFirst(t *testing.T) {
	m, fake := nsQueueModel(t, "A", "B", "C")
	g1 := nsSendNewStream(m, "first")
	m.handleVibeAIMsg(vibeAIPickMsg{run: g1, gen: g1.gen, pick: vibeai.Pick{Track: nsTracks("late1")[0], Accepted: true}})
	g2 := nsSendNewStream(m, "second")
	if g2 == g1 || m.vibeAI.gather != g2 {
		t.Fatal("the second request did not replace the gathering run")
	}
	cmd := m.handleVibeAIMsg(vibeAIDoneMsg{run: g1, gen: g1.gen, tracks: nsTracks("late1")})
	if cmd != nil {
		// A stale done may still return its (nil) batch; it must not land.
		nsFeed(t, m, cmd)
	}
	if got := liveTitles(m.queueTracks); got != "A,B,C" {
		t.Fatalf("late first portion landed: queue=%s", got)
	}
	cmd = nsGatherHandle(m, vibeAIDoneMsg{tracks: nsTracks("s1", "s2"), elapsed: time.Second})
	nsFeed(t, m, cmd)
	if got := liveTitles(fake.Queue()); got != "S1,S2" {
		t.Fatalf("player queue=%s, want S1,S2", got)
	}
	// A late pick of the dropped run changes nothing either.
	m.handleVibeAIMsg(vibeAIPickMsg{run: g1, gen: g1.gen, pick: vibeai.Pick{Track: nsTracks("late2")[0], Accepted: true}})
	if got := liveTitles(m.queueTracks); got != "S1,S2" {
		t.Fatalf("late pick landed: queue=%s", got)
	}
}

func TestNewStreamStopGatheringDrops(t *testing.T) {
	m, fake := nsQueueModel(t, "A", "B", "C")
	g := nsSendNewStream(m, "darker")
	fresh := &nsFakeEngine{name: "gather", mem: &nsMemory{}}
	g.engine = fresh
	m.vibeAIP.m.act(stage.StopGathering{})
	for _, msg := range stageMsgs(t, m.vibeAIP.m.flush()) {
		nsFeed(t, m, m.handleVibeAIMsg(msg))
	}
	if m.vibeAI.gather != nil {
		t.Fatal("gathering survived the stop action")
	}
	if got := liveTitles(fake.Queue()); got != "A,B,C" {
		t.Fatalf("player queue=%s, want A,B,C", got)
	}
	if fresh.closeCount() != 1 {
		t.Fatalf("gather engine closes=%d, want 1", fresh.closeCount())
	}
	cmd := m.handleVibeAIMsg(vibeAIDoneMsg{run: g, gen: g.gen, tracks: nsTracks("late1")})
	nsFeed(t, m, cmd)
	if got := liveTitles(m.queueTracks); got != "A,B,C" {
		t.Fatalf("a late portion landed after stop: queue=%s", got)
	}
}

func TestNewStreamMusicPlayDropsGathering(t *testing.T) {
	m, _ := nsQueueModel(t, "A", "B", "C")
	g := nsSendNewStream(m, "darker")
	cmd := m.musicPlayTracks(liveTracks("Manual"), nil)
	nsFeed(t, m, cmd)
	if m.vibeAI.gather != nil {
		t.Fatal("gathering survived a confirmed music play")
	}
	if got := liveTitles(m.queueTracks); got != "Manual" {
		t.Fatalf("queue=%s, want Manual", got)
	}
	nsFeed(t, m, m.handleVibeAIMsg(vibeAIDoneMsg{run: g, gen: g.gen, tracks: nsTracks("late1")}))
	if got := liveTitles(m.queueTracks); got != "Manual" {
		t.Fatalf("late portion landed after music play: queue=%s", got)
	}
}

func TestNewStreamQuitClosesBoth(t *testing.T) {
	m, _ := nsQueueModel(t, "A", "B", "C")
	old := &nsFakeEngine{name: "old", mem: &nsMemory{}}
	m.vibeAI.engine = old
	g := nsSendNewStream(m, "darker")
	fresh := &nsFakeEngine{name: "gather", mem: &nsMemory{}}
	g.engine = fresh
	_ = m.handleKey(ctrlCMsg())
	if old.closeCount() != 1 || fresh.closeCount() != 1 {
		t.Fatalf("closes old=%d gather=%d, want 1 and 1", old.closeCount(), fresh.closeCount())
	}
}

func ctrlCMsg() tea.KeyPressMsg { return tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl} }

func TestNewStreamOutcomeRecordedOnSwap(t *testing.T) {
	m, _ := nsQueueModel(t, "A", "B", "C")
	old := &nsFakeEngine{name: "old", mem: &nsMemory{}}
	m.vibeAI.engine = old
	a := m.queueTracks[0]
	_, _ = m.Update(playerStateMsg(player.State{Track: &a, QueuePos: 1, Playing: true, Position: 190 * time.Second}))
	nsSendNewStream(m, "darker")
	b := m.queueTracks[1]
	_, _ = m.Update(playerStateMsg(player.State{Track: &b, QueuePos: 2, Playing: true}))
	found := false
	for _, o := range m.vibeAI.pending {
		if o.ID == "i.a" && o.Kind == "played" {
			found = true
		}
	}
	if !found {
		t.Fatalf("pending=%+v, want the played outcome for A before the swap", m.vibeAI.pending)
	}
	nsFeed(t, m, nsGatherHandle(m, vibeAIDoneMsg{tracks: nsTracks("x1"), elapsed: time.Second}))
	recorded := false
	for _, batch := range old.recordList() {
		for _, o := range batch {
			if o.ID == "i.a" && o.Kind == "played" {
				recorded = true
			}
		}
	}
	if !recorded {
		t.Fatalf("old engine records=%+v, want A's played outcome preserved", old.recordList())
	}
}

func TestNewStreamSwapQueueFailureKeepsOld(t *testing.T) {
	m, fake := nsQueueModel(t, "A", "B", "C")
	old := &nsFakeEngine{name: "old", mem: &nsMemory{}}
	m.vibeAI.engine = old
	g := nsSendNewStream(m, "darker")
	fresh := &nsFakeEngine{name: "gather", mem: &nsMemory{}}
	g.engine = fresh
	fake.setErr = errors.New("swap refused")
	nsFeed(t, m, nsGatherHandle(m, vibeAIDoneMsg{tracks: nsTracks("x1", "y1"), elapsed: time.Second}))
	if got := liveTitles(fake.Queue()); got != "A,B,C" {
		t.Fatalf("player queue=%s, want A,B,C after the refused swap", got)
	}
	if m.vibeAI.gather != nil {
		t.Fatal("gathering survived the refused swap")
	}
	if fresh.closeCount() != 1 {
		t.Fatalf("gather engine closes=%d, want 1", fresh.closeCount())
	}
	if old.closeCount() != 0 {
		t.Fatalf("old engine closes=%d, want 0: the old stream stays", old.closeCount())
	}
	if frame := musicFrame(m, 0.2); !strings.Contains(frame, "swap refused") {
		t.Fatalf("frame lacks the refusal:\n%s", frame)
	}
}

func TestNewStreamIntroPartialPortion(t *testing.T) {
	fake := newQueueEditorFake(nil)
	m := newModel(fake)
	m.stateCh = nil
	m.vibeAI.stream = false
	vibeAITypeText(m, "calm")
	gen := m.vibeAI.gen
	cmd := m.handleVibeAIMsg(vibeAIPickMsg{gen: gen, pick: vibeai.Pick{Track: nsTracks("a1")[0], Name: "A", Accepted: true}})
	nsFeed(t, m, cmd)
	if len(m.queueIDs) != 1 || m.queueIDs[0] != "a1" {
		t.Fatalf("queue=%v, want the first pick playing", m.queueIDs)
	}
	press(m, "esc")
	if m.vibeAIP.m.st.Phase() != stage.PhPlay {
		t.Fatalf("esc phase=%v, want PhPlay on the played pick", m.vibeAIP.m.st.Phase())
	}
	if !m.vibeAIP.m.st.OnTrack("a1") {
		t.Fatal("the player is not on the first pick after esc")
	}
	cmd = m.handleVibeAIMsg(vibeAIDoneMsg{gen: gen, tracks: nsTracks("a1", "b1", "c1"), elapsed: time.Second})
	nsFeed(t, m, cmd)
	if got := strings.Join(m.queueIDs, ","); got != "a1,b1,c1" {
		t.Fatalf("queue=%s, want a1,b1,c1", got)
	}
}

func TestNewStreamIntroFailureAfterPick(t *testing.T) {
	fake := newQueueEditorFake(nil)
	m := newModel(fake)
	m.stateCh = nil
	m.vibeAI.stream = false
	vibeAITypeText(m, "calm")
	gen := m.vibeAI.gen
	nsFeed(t, m, m.handleVibeAIMsg(vibeAIPickMsg{gen: gen, pick: vibeai.Pick{Track: nsTracks("a1")[0], Name: "A", Accepted: true}}))
	press(m, "esc")
	if m.vibeAIP.m.st.Phase() != stage.PhPlay {
		t.Fatalf("phase=%v, want PhPlay", m.vibeAIP.m.st.Phase())
	}
	nsFeed(t, m, m.handleVibeAIMsg(vibeAIDoneMsg{gen: gen, err: errors.New("late boom")}))
	if m.vibeAIP.m.st.Phase() != stage.PhPlay {
		t.Fatalf("after failure phase=%v, want PhPlay, never the intro", m.vibeAIP.m.st.Phase())
	}
	if len(m.vibeAI.feed.tracks) == 0 || m.vibeAI.feed.tracks[0].ID != "a1" {
		t.Fatalf("feed=%+v, want the played pick kept", m.vibeAI.feed.tracks)
	}
	if frame := musicFrame(m, 0.2); !strings.Contains(frame, "late boom") {
		t.Fatalf("frame lacks the failure:\n%s", frame)
	}
}

func TestNewStreamIntroFirstPickFailureEscToIntro(t *testing.T) {
	fake := newQueueEditorFake(nil)
	m := newModel(fake)
	m.stateCh = nil
	m.vibeAI.stream = false
	vibeAITypeText(m, "calm")
	gen := m.vibeAI.gen
	fake.setErr = errors.New("set failed")
	nsFeed(t, m, m.handleVibeAIMsg(vibeAIPickMsg{gen: gen, pick: vibeai.Pick{Track: nsTracks("a1")[0], Name: "A", Accepted: true}}))
	if !m.vibeAI.pickSetFailed {
		t.Fatal("the first pick failure was not recorded")
	}
	press(m, "esc")
	if m.vibeAIP.m.st.Phase() != stage.PhIntro {
		t.Fatalf("esc phase=%v, want PhIntro when the pick never played", m.vibeAIP.m.st.Phase())
	}
}

func TestNewStreamIntroFirstPickFailureDonePlaysWhole(t *testing.T) {
	fake := newQueueEditorFake(nil)
	m := newModel(fake)
	m.stateCh = nil
	m.vibeAI.stream = false
	vibeAITypeText(m, "calm")
	gen := m.vibeAI.gen
	fake.setErr = errors.New("set failed")
	nsFeed(t, m, m.handleVibeAIMsg(vibeAIPickMsg{gen: gen, pick: vibeai.Pick{Track: nsTracks("a1")[0], Name: "A", Accepted: true}}))
	fake.setErr = nil
	nsFeed(t, m, m.handleVibeAIMsg(vibeAIDoneMsg{gen: gen, tracks: nsTracks("a1", "b1", "c1"), elapsed: time.Second}))
	if got := strings.Join(m.queueIDs, ","); got != "a1,b1,c1" {
		t.Fatalf("queue=%s, want the whole portion played after the pick failure", got)
	}
	if len(fake.appendQueueIDs) != 0 {
		t.Fatalf("append ran for the rest: %v, want a plain set", fake.appendQueueIDs)
	}
}

func TestNewStreamIntroFirstPickFailureThenError(t *testing.T) {
	fake := newQueueEditorFake(nil)
	m := newModel(fake)
	m.stateCh = nil
	m.vibeAI.stream = false
	vibeAITypeText(m, "calm")
	gen := m.vibeAI.gen
	fake.setErr = errors.New("set failed")
	nsFeed(t, m, m.handleVibeAIMsg(vibeAIPickMsg{gen: gen, pick: vibeai.Pick{Track: nsTracks("a1")[0], Name: "A", Accepted: true}}))
	nsFeed(t, m, m.handleVibeAIMsg(vibeAIDoneMsg{gen: gen, err: errors.New("later boom")}))
	if m.vibeAIP.m.st.Phase() != stage.PhIntro {
		t.Fatalf("phase=%v, want PhIntro: the pick never played, so the failure resets", m.vibeAIP.m.st.Phase())
	}
	if len(m.vibeAI.feed.tracks) != 0 {
		t.Fatalf("feed=%+v, want the unplayed picks trimmed", m.vibeAI.feed.tracks)
	}
}

func TestNewStreamPlaylistKeepsOldMusic(t *testing.T) {
	m, fake := nsQueueModel(t, "A", "B", "C")
	g := nsSendNewStream(m, "make a playlist")
	fresh := &nsFakeEngine{name: "gather", mem: &nsMemory{}}
	g.engine = fresh
	plan := &vibeai.PlaylistPlan{Size: 2, Name: "Haze"}
	nsFeed(t, m, nsGatherHandle(m, vibeAIDoneMsg{tracks: nsTracks("p1", "p2"), playlist: plan, elapsed: time.Second}))
	if got := liveTitles(fake.Queue()); got != "A,B,C" {
		t.Fatalf("player queue=%s, want the old music untouched", got)
	}
	if len(fake.setQueueIDs) != 0 {
		t.Fatalf("SetQueue ran for a playlist request: %v", fake.setQueueIDs)
	}
	if fresh.saveCount() != 1 {
		t.Fatalf("playlist saves=%d, want 1", fresh.saveCount())
	}
	if m.vibeAI.gather != nil {
		t.Fatal("gathering survived the playlist save")
	}
	if frame := musicFrame(m, 0.2); !strings.Contains(frame, "saved ♫ Haze") {
		t.Fatalf("frame lacks the save announcement:\n%s", frame)
	}
}

// ── fake engines and the pump that runs real turn commands ──────────────────

type nsMemory struct {
	mu      sync.Mutex
	entries []string
}

func (mem *nsMemory) snapshot() []string {
	mem.mu.Lock()
	defer mem.mu.Unlock()
	return append([]string(nil), mem.entries...)
}

func (mem *nsMemory) writeAll(entries []string) {
	mem.mu.Lock()
	defer mem.mu.Unlock()
	mem.entries = append([]string(nil), entries...)
}

type nsFakeEngine struct {
	name        string
	mem         *nsMemory
	ui          vibeai.UI
	tracks      []vibeai.Track
	err         error
	writeOnTurn string
	block       chan struct{}
	askQ        []vibeai.Question

	startedOnce sync.Once
	started     chan struct{}

	mu         sync.Mutex
	turns      []string
	closes     int
	saves      int
	records    [][]vibeai.Outcome
	reloads    int
	reloadErr  error
	snap       []string
	askAnswers []string
}

func (e *nsFakeEngine) TurnWithAutoMix(ctx context.Context, text string, _ vibeai.AutoMixContext) (vibeai.Portion, error) {
	e.mu.Lock()
	e.turns = append(e.turns, text)
	e.mu.Unlock()
	if e.started != nil {
		e.startedOnce.Do(func() { close(e.started) })
	}
	if e.askQ != nil && e.ui != nil {
		ans := e.ui.Ask(e.askQ)
		e.mu.Lock()
		e.askAnswers = append(e.askAnswers, ans...)
		e.mu.Unlock()
	}
	if e.writeOnTurn != "" && e.mem != nil {
		e.mu.Lock()
		snap := append([]string(nil), e.snap...)
		e.mu.Unlock()
		e.mem.writeAll(append(snap, e.writeOnTurn))
	}
	if e.block != nil {
		select {
		case <-e.block:
		case <-ctx.Done():
			return vibeai.Portion{}, ctx.Err()
		}
	}
	if e.err != nil {
		return vibeai.Portion{}, e.err
	}
	return vibeai.Portion{Tracks: e.tracks}, nil
}

func (e *nsFakeEngine) closeCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.closes
}

func (e *nsFakeEngine) turnList() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.turns...)
}

func (e *nsFakeEngine) recordList() [][]vibeai.Outcome {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([][]vibeai.Outcome, len(e.records))
	for i, b := range e.records {
		out[i] = append([]vibeai.Outcome(nil), b...)
	}
	return out
}

func (e *nsFakeEngine) reloadCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.reloads
}

func (e *nsFakeEngine) saveCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.saves
}

func (e *nsFakeEngine) askAnswerList() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.askAnswers...)
}

func (e *nsFakeEngine) Record(outs []vibeai.Outcome) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.records = append(e.records, append([]vibeai.Outcome(nil), outs...))
	return nil
}

func (e *nsFakeEngine) Close() (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.closes++
	return "", nil
}

func (e *nsFakeEngine) DropLast()                      {}
func (e *nsFakeEngine) Answer(vibeai.Question, string) {}
func (e *nsFakeEngine) NoteSaved(vibeai.Song, bool)    {}
func (e *nsFakeEngine) Label(string)                   {}
func (e *nsFakeEngine) Served([]vibeai.Song)           {}
func (e *nsFakeEngine) SetLLM(vibeai.Config)           {}
func (e *nsFakeEngine) ReloadSignals() error           { return nil }

func (e *nsFakeEngine) ReloadMemory() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.reloadErr != nil {
		return e.reloadErr
	}
	e.reloads++
	if e.mem != nil {
		e.snap = e.mem.snapshot()
	}
	return nil
}

func (e *nsFakeEngine) SavePlaylist(_ context.Context, name, _ string, _ []vibeai.Track) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.saves++
	return "pl.ns", nil
}

func (e *nsFakeEngine) AppendPlaylist(_ context.Context, _ string, _ []vibeai.Track) error {
	return nil
}

func nsSwapFactory(t *testing.T, engines ...*nsFakeEngine) {
	t.Helper()
	orig := vibeEngineStart
	t.Cleanup(func() { vibeEngineStart = orig })
	idx := 0
	vibeEngineStart = func(_ context.Context, _ vibeai.Config, ui vibeai.UI) (vibeEngine, error) {
		if idx >= len(engines) {
			return nil, errors.New("no fake engine left")
		}
		e := engines[idx]
		idx++
		e.ui = ui
		if e.mem != nil {
			e.snap = e.mem.snapshot()
		}
		return e, nil
	}
}

type nsPump struct{ ch chan tea.Msg }

func newNSPump() *nsPump { return &nsPump{ch: make(chan tea.Msg, 64)} }

func (p *nsPump) run(cmd tea.Cmd) {
	if cmd == nil {
		return
	}
	msg := cmd()
	if batch, ok := msg.(tea.BatchMsg); ok {
		for _, leaf := range batch {
			go p.run(leaf)
		}
		return
	}
	if msg != nil {
		p.ch <- msg
	}
}

func (p *nsPump) feed(cmd tea.Cmd) {
	if cmd == nil {
		return
	}
	go p.run(cmd)
}

func (p *nsPump) next(t *testing.T, m *Model) tea.Msg {
	t.Helper()
	select {
	case msg := <-p.ch:
		_, cmd := m.Update(msg)
		p.feed(cmd)
		return msg
	case <-time.After(5 * time.Second):
		t.Fatal("no event arrived")
		return nil
	}
}

func nsWaitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestNewStreamMemoryReloadAfterDrop(t *testing.T) {
	m, _ := nsQueueModel(t, "A", "B", "C")
	mem := &nsMemory{}
	old := &nsFakeEngine{name: "old", mem: mem}
	m.vibeAI.engine = old
	newEng := &nsFakeEngine{name: "new", mem: mem, writeOnTurn: "new-entry", err: errors.New("new failed")}
	nsSwapFactory(t, newEng)
	pump := newNSPump()
	pump.feed(m.handleVibeAIMsg(VibeAINewStreamMsg{Text: "darker"}))
	pump.next(t, m)
	if m.vibeAI.gather != nil {
		t.Fatal("gathering survived its failure")
	}
	if got := strings.Join(mem.snapshot(), ","); got != "new-entry" {
		t.Fatalf("memory=%q, want the dropped session's entry", got)
	}
	old.writeOnTurn = "old-entry"
	pump.feed(waitVibeAI(m.vibeAI.events))
	pump.feed(m.handleVibeAIMsg(VibeAISubmitMsg{Text: "calmer"}))
	pump.next(t, m)
	if old.reloadCount() != 1 {
		t.Fatalf("reloads=%d, want 1 before the old session writes again", old.reloadCount())
	}
	if got := strings.Join(mem.snapshot(), ","); got != "new-entry,old-entry" {
		t.Fatalf("memory=%q, want both entries (the old write kept the new one)", got)
	}
}

func TestNewStreamReloadFailureBlocksWrite(t *testing.T) {
	m, _ := nsQueueModel(t, "A", "B", "C")
	mem := &nsMemory{}
	old := &nsFakeEngine{name: "old", mem: mem, reloadErr: errors.New("memory locked")}
	m.vibeAI.engine = old
	newEng := &nsFakeEngine{name: "new", mem: mem, writeOnTurn: "new-entry", err: errors.New("new failed")}
	nsSwapFactory(t, newEng)
	pump := newNSPump()
	pump.feed(m.handleVibeAIMsg(VibeAINewStreamMsg{Text: "darker"}))
	pump.next(t, m)
	old.writeOnTurn = "old-entry"
	pump.feed(waitVibeAI(m.vibeAI.events))
	pump.feed(m.handleVibeAIMsg(VibeAISubmitMsg{Text: "calmer"}))
	msg := pump.next(t, m)
	done, ok := msg.(vibeAIDoneMsg)
	if !ok || done.err == nil || !strings.Contains(done.err.Error(), "memory locked") {
		t.Fatalf("steer done=%#v, want the reload failure", msg)
	}
	if len(old.turnList()) != 0 {
		t.Fatalf("old engine turned despite the failed reload: %v", old.turnList())
	}
	if got := strings.Join(mem.snapshot(), ","); got != "new-entry" {
		t.Fatalf("memory=%q, want unchanged", got)
	}
}

func TestNewStreamSteerSerializedBeforeSwap(t *testing.T) {
	m, _ := nsQueueModel(t, "A", "B", "C")
	mem := &nsMemory{}
	old := &nsFakeEngine{name: "old", mem: mem, tracks: nsTracks("o1")}
	m.vibeAI.engine = old
	newEng := &nsFakeEngine{name: "new", mem: mem, tracks: nsTracks("x1", "y1", "z1"), writeOnTurn: "new-entry"}
	nsSwapFactory(t, newEng)
	pump := newNSPump()
	pump.feed(m.handleVibeAIMsg(VibeAINewStreamMsg{Text: "darker"}))
	pump.feed(waitVibeAI(m.vibeAI.events))
	gather := m.vibeAI.gather
	// A steer sent while gathering must queue for the old session.
	m.handleVibeAIMsg(VibeAISubmitMsg{Text: "calmer"})
	pump.next(t, m) // gather done: the swap waits behind the steer
	if got := liveTitles(m.queueTracks); got != "A,B,C" {
		t.Fatalf("queue=%s before the queued steer ran, want A,B,C", got)
	}
	pump.next(t, m) // steer done on the old session: now the swap fires
	pump.next(t, m) // the swap queue result lands
	nsWaitFor(t, "the old engine to close", func() bool { return old.closeCount() == 1 })
	if len(newEng.turnList()) != 1 || newEng.turnList()[0] != "darker" {
		t.Fatalf("new engine turns=%v, want only darker", newEng.turnList())
	}
	if len(old.turnList()) != 1 || old.turnList()[0] != "calmer" {
		t.Fatalf("old engine turns=%v, want only calmer (steer not redirected)", old.turnList())
	}
	if got := liveTitles(m.queueTracks); got != "X1,Y1,Z1" {
		t.Fatalf("queue=%s, want the new stream after the steer", got)
	}
	if m.vibeAI != gather {
		t.Fatal("the gathered run did not become the live run")
	}
}

func TestNewStreamDelayedTerminalDropped(t *testing.T) {
	m, _ := nsQueueModel(t, "A", "B", "C")
	mem := &nsMemory{}
	first := &nsFakeEngine{name: "first", mem: mem, block: make(chan struct{}), started: make(chan struct{}), writeOnTurn: "first-entry", tracks: nsTracks("late1")}
	second := &nsFakeEngine{name: "second", mem: mem, tracks: nsTracks("s1", "s2")}
	nsSwapFactory(t, first, second)
	pump := newNSPump()
	pump.feed(m.handleVibeAIMsg(VibeAINewStreamMsg{Text: "first"}))
	select {
	case <-first.started:
	case <-time.After(3 * time.Second):
		t.Fatal("the first turn never started")
	}
	// The second request replaces the gathering while its turn is blocked.
	pump.feed(m.handleVibeAIMsg(VibeAINewStreamMsg{Text: "second"}))
	pump.next(t, m) // the dropped first turn's terminal event: ignored
	pump.next(t, m) // the second portion lands
	pump.next(t, m) // the swap queue result
	nsWaitFor(t, "the first engine to close", func() bool { return first.closeCount() == 1 })
	if got := liveTitles(m.queueTracks); got != "S1,S2" {
		t.Fatalf("queue=%s, want S1,S2 from the second request only", got)
	}
	if got := strings.Join(mem.snapshot(), ","); got != "first-entry" {
		t.Fatalf("memory=%q, want only the first session's entry", got)
	}
}

func TestNewStreamAskDefaultsToGathering(t *testing.T) {
	m, _ := nsQueueModel(t, "A", "B", "C")
	mem := &nsMemory{}
	newEng := &nsFakeEngine{
		name:   "new",
		mem:    mem,
		tracks: nsTracks("x1"),
		askQ:   []vibeai.Question{{Question: "which side?", Options: []string{"a", "b"}}},
	}
	nsSwapFactory(t, newEng)
	pump := newNSPump()
	pump.feed(m.handleVibeAIMsg(VibeAINewStreamMsg{Text: "darker"}))
	pump.next(t, m) // ask: the player rule answers with the defaults
	pump.next(t, m) // done
	pump.next(t, m) // swap result
	if len(newEng.askAnswerList()) != 1 || newEng.askAnswerList()[0] != "" {
		t.Fatalf("ask answers=%q, want one default", newEng.askAnswerList())
	}
	if frame := musicFrame(m, 0.2); !strings.Contains(frame, "kept the defaults") {
		t.Fatalf("frame lacks the defaults notice:\n%s", frame)
	}
	if got := liveTitles(m.queueTracks); got != "X1" {
		t.Fatalf("queue=%s, want X1", got)
	}
}

func TestNewStreamRefillCancelledForGathering(t *testing.T) {
	m, _ := nsQueueModel(t, "A", "B", "C")
	m.vibeAI.stream = true
	nsPlayRow(t, m, 1) // ahead 1: a refill turn starts
	if !m.vibeAI.busy || !m.vibeAI.refill {
		t.Fatal("precondition: no refill in flight")
	}
	if m.vibeAI.streamForID == "" {
		t.Fatal("precondition: the refill trigger was not remembered")
	}
	nsSendNewStream(m, "darker")
	if m.vibeAI.streamForID != "" || m.vibeAI.streamForPos != 0 {
		t.Fatalf("trigger=%q/%d, want cleared so the old stream can refill later", m.vibeAI.streamForID, m.vibeAI.streamForPos)
	}
	if m.vibeAI.busy && m.vibeAI.refill {
		t.Fatal("the refill turn still owns the live run")
	}
}
