package tui

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/oglenyaboss/aux-player/internal/provider"
	"github.com/oglenyaboss/aux-player/internal/stage"
	"github.com/oglenyaboss/aux-player/internal/vibeai"
)

func fifoLeaf(t *testing.T, cmd tea.Cmd) tea.Cmd {
	t.Helper()
	if cmd == nil {
		t.Fatal("nil command, want a batch with the queue leaf")
	}
	batch, ok := cmd().(tea.BatchMsg)
	if !ok || len(batch) < 2 {
		t.Fatalf("command = %#v, want a batch of at least two leaves", cmd())
	}
	return batch[1]
}

func fifoFeedMsg(t *testing.T, m *Model, msg tea.Msg) {
	t.Helper()
	_, cmd := m.Update(msg)
	nsFeed(t, m, cmd)
}

func fifoIntroModel(t *testing.T) (*Model, *queueEditorFake) {
	t.Helper()
	stage.SetLang("en")
	t.Cleanup(func() { stage.SetLang("en") })
	fake := newQueueEditorFake(nil)
	m := newModel(fake)
	m.stateCh = nil
	m.vibeAI.stream = false
	vibeAITypeText(m, "calm")
	return m, fake
}

func fifoPick(t *testing.T, m *Model, gen int, id string) {
	t.Helper()
	nsFeed(t, m, m.handleVibeAIMsg(vibeAIPickMsg{gen: gen, pick: vibeai.Pick{Track: nsTracks(id)[0], Accepted: true}}))
}

type fifoBlockingPlayer struct {
	*queueEditorFake
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func newFIFOBlockingPlayer(fake *queueEditorFake) *fifoBlockingPlayer {
	return &fifoBlockingPlayer{queueEditorFake: fake, entered: make(chan struct{}), release: make(chan struct{})}
}

func (p *fifoBlockingPlayer) SetQueueTracks(tracks []provider.Track) error {
	p.once.Do(func() { close(p.entered) })
	<-p.release
	return p.queueEditorFake.SetQueueTracks(tracks)
}

func fifoStartBlockedSet(t *testing.T, leaf tea.Cmd, p *fifoBlockingPlayer) chan tea.Msg {
	t.Helper()
	out := make(chan tea.Msg, 1)
	go func() { out <- leaf() }()
	select {
	case <-p.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("the swap SetQueue never started")
	}
	return out
}

func fifoFinishBlockedSet(t *testing.T, m *Model, p *fifoBlockingPlayer, out chan tea.Msg) {
	t.Helper()
	close(p.release)
	select {
	case msg := <-out:
		fifoFeedMsg(t, m, msg)
	case <-time.After(3 * time.Second):
		t.Fatal("the blocked SetQueue never returned")
	}
}

func TestNewStreamFIFOStopAfterDispatchBeforeSetQueueKeepsOld(t *testing.T) {
	m, fake := nsQueueModel(t, "A", "B", "C")
	old := m.vibeAI
	nsSendNewStream(m, "new")
	leaf := fifoLeaf(t, nsGatherHandle(m, vibeAIDoneMsg{tracks: nsTracks("x", "y", "z")}))
	nsFeed(t, m, m.handleVibeAIMsg(VibeAIStopGatherMsg{}))
	if m.vibeAI.gather != nil {
		t.Fatal("the gathering survived the stop")
	}
	fifoFeedMsg(t, m, leaf())
	if m.vibeAI != old {
		t.Fatal("the live run changed after a revoked swap")
	}
	if got := liveTitles(m.queueTracks); got != "A,B,C" {
		t.Fatalf("host queue=%s, want A,B,C", got)
	}
	if got := liveTitles(fake.Queue()); got != "A,B,C" {
		t.Fatalf("player queue=%s, want A,B,C", got)
	}
	if len(fake.setQueueIDs) != 0 {
		t.Fatalf("SetQueue ran for a revoked swap: %v", fake.setQueueIDs)
	}
}

func TestNewStreamFIFOStopDuringSetQueueRefusedThenAdopts(t *testing.T) {
	m, fake := nsQueueModel(t, "A", "B", "C")
	blocker := newFIFOBlockingPlayer(fake)
	m.player = blocker
	g := nsSendNewStream(m, "new")
	leaf := fifoLeaf(t, nsGatherHandle(m, vibeAIDoneMsg{tracks: nsTracks("x", "y", "z")}))
	out := fifoStartBlockedSet(t, leaf, blocker)
	nsFeed(t, m, m.handleVibeAIMsg(VibeAIStopGatherMsg{}))
	if m.vibeAI.gather != g {
		t.Fatalf("stop during a started swap cleared the gathering: gather=%v", m.vibeAI.gather)
	}
	if frame := musicFrame(m, 0.2); !strings.Contains(frame, "cannot stop") {
		t.Fatalf("frame lacks the refusal to stop:\n%s", frame)
	}
	fifoFinishBlockedSet(t, m, blocker, out)
	if m.vibeAI != g {
		t.Fatal("the started swap did not adopt its run on success")
	}
	if got := liveTitles(m.queueTracks); got != "X,Y,Z" {
		t.Fatalf("host queue=%s, want X,Y,Z", got)
	}
	if got := liveTitles(fake.Queue()); got != "X,Y,Z" {
		t.Fatalf("player queue=%s, want X,Y,Z", got)
	}
}

func TestNewStreamFIFOCancelDuringSetQueueKeepsGatherUntilAdopt(t *testing.T) {
	m, fake := nsQueueModel(t, "A", "B", "C")
	blocker := newFIFOBlockingPlayer(fake)
	m.player = blocker
	g := nsSendNewStream(m, "new")
	leaf := fifoLeaf(t, nsGatherHandle(m, vibeAIDoneMsg{tracks: nsTracks("x", "y", "z")}))
	out := fifoStartBlockedSet(t, leaf, blocker)
	m.handleVibeAIMsg(VibeAICancelMsg{})
	if m.vibeAI.gather != g {
		t.Fatalf("cancel during a started swap cleared the gathering: %v", m.vibeAI.gather)
	}
	fifoFinishBlockedSet(t, m, blocker, out)
	if m.vibeAI != g {
		t.Fatal("the started swap did not adopt its run after the cancel")
	}
	if got := liveTitles(fake.Queue()); got != "X,Y,Z" {
		t.Fatalf("player queue=%s, want X,Y,Z", got)
	}
}

func TestNewStreamFIFOSecondRequestDuringSetQueueSerializesAfterSuccess(t *testing.T) {
	m, fake := nsQueueModel(t, "A", "B", "C")
	blocker := newFIFOBlockingPlayer(fake)
	m.player = blocker
	first := nsSendNewStream(m, "first")
	leaf := fifoLeaf(t, nsGatherHandle(m, vibeAIDoneMsg{tracks: nsTracks("x", "y", "z")}))
	out := fifoStartBlockedSet(t, leaf, blocker)
	nsSendNewStream(m, "second")
	if m.vibeAI.gather != first {
		t.Fatalf("gather changed while the swap was starting: %v", m.vibeAI.gather)
	}
	fifoFinishBlockedSet(t, m, blocker, out)
	if m.vibeAI != first {
		t.Fatal("the first swap did not adopt before the second gathering")
	}
	second := m.vibeAI.gather
	if second == nil || second.reqText != "second" {
		t.Fatalf("second gathering=%+v, want the deferred second request", second)
	}
	if got := liveTitles(fake.Queue()); got != "X,Y,Z" {
		t.Fatalf("player queue=%s, want the first swap X,Y,Z", got)
	}
	nsFeed(t, m, nsGatherHandle(m, vibeAIDoneMsg{tracks: nsTracks("s1", "s2")}))
	if got := liveTitles(fake.Queue()); got != "S1,S2" {
		t.Fatalf("player queue=%s, want the second stream S1,S2", got)
	}
	if m.vibeAI != second {
		t.Fatal("the deferred second request did not adopt")
	}
}

func TestNewStreamFIFOSecondRequestThenRefusalKeepsSecondGathering(t *testing.T) {
	m, fake := nsQueueModel(t, "A", "B", "C")
	fake.setErr = errors.New("refused")
	blocker := newFIFOBlockingPlayer(fake)
	m.player = blocker
	nsSendNewStream(m, "first")
	leaf := fifoLeaf(t, nsGatherHandle(m, vibeAIDoneMsg{tracks: nsTracks("x", "y", "z")}))
	out := fifoStartBlockedSet(t, leaf, blocker)
	nsSendNewStream(m, "second")
	fifoFinishBlockedSet(t, m, blocker, out)
	second := m.vibeAI.gather
	if second == nil || second.reqText != "second" {
		t.Fatalf("second gathering=%+v, want it visible after the refusal", second)
	}
	if got := liveTitles(m.queueTracks); got != "A,B,C" {
		t.Fatalf("host queue=%s, want A,B,C after the refusal", got)
	}
	if got := liveTitles(fake.Queue()); got != "A,B,C" {
		t.Fatalf("player queue=%s, want A,B,C after the refusal", got)
	}
	if frame := musicFrame(m, 0.2); !strings.Contains(frame, "gathering a new stream") {
		t.Fatalf("frame lacks the second gathering line:\n%s", frame)
	}
}

func TestNewStreamFIFOStaleRefusalCannotClearReplacement(t *testing.T) {
	m, fake := nsQueueModel(t, "A", "B", "C")
	nsSendNewStream(m, "first")
	leaf := fifoLeaf(t, nsGatherHandle(m, vibeAIDoneMsg{tracks: nsTracks("x", "y", "z")}))
	second := nsSendNewStream(m, "second")
	fake.setErr = errors.New("refused")
	fifoFeedMsg(t, m, leaf())
	if m.vibeAI.gather != second {
		t.Fatalf("the stale first result cleared the replacement gathering: %v", m.vibeAI.gather)
	}
	if got := liveTitles(fake.Queue()); got != "A,B,C" {
		t.Fatalf("player queue=%s, want A,B,C", got)
	}
	if frame := musicFrame(m, 0.2); !strings.Contains(frame, "gathering a new stream") {
		t.Fatalf("frame lacks the gathering line:\n%s", frame)
	}
}

func TestNewStreamFIFOIntroTailBoundToOldRun(t *testing.T) {
	m, fake := fifoIntroModel(t)
	old := m.vibeAI
	gen := old.gen
	fifoPick(t, m, gen, "a1")
	nsFeed(t, m, press(m, "esc"))
	nsSendNewStream(m, "new")
	setCmd := nsGatherHandle(m, vibeAIDoneMsg{tracks: nsTracks("x", "y", "z")})
	m.handleVibeAIMsg(vibeAIDoneMsg{run: old, gen: gen, tracks: nsTracks("a1", "b1", "c1")})
	nsFeed(t, m, setCmd)
	if got := liveTitles(fake.Queue()); got != "X,Y,Z" {
		t.Fatalf("player queue=%s, want X,Y,Z only", got)
	}
	if got := liveTitles(m.queueTracks); got != "X,Y,Z" {
		t.Fatalf("host queue=%s, want X,Y,Z only", got)
	}
	if len(fake.appendQueueIDs) != 0 {
		t.Fatalf("the old intro tail appended after the swap: %v", fake.appendQueueIDs)
	}
}

func TestNewStreamFIFOSkipBoundToPreSwap(t *testing.T) {
	for _, tc := range []struct{ key, name string }{{"n", "next"}, {"p", "previous"}} {
		t.Run(tc.name, func(t *testing.T) {
			m, fake := nsQueueModel(t, "A", "B", "C")
			nsSendNewStream(m, "new")
			leaf := fifoLeaf(t, nsGatherHandle(m, vibeAIDoneMsg{tracks: nsTracks("x", "y", "z")}))
			press(m, tc.key)
			if !m.awaitingState {
				t.Fatal("precondition: the transport op is awaiting state")
			}
			fifoFeedMsg(t, m, leaf())
			if fake.nextCalls != 0 || fake.prevCalled {
				t.Fatalf("the pre-swap %s ran after the swap: next=%d prev=%v", tc.key, fake.nextCalls, fake.prevCalled)
			}
			if got := liveTitles(fake.Queue()); got != "X,Y,Z" {
				t.Fatalf("player queue=%s, want X,Y,Z", got)
			}
			if m.awaitingState {
				t.Fatal("awaitingState stuck after the bound transport was dropped")
			}
		})
	}
}

func TestNewStreamFIFOSkipRunsAfterSwapRefusal(t *testing.T) {
	m, fake := nsQueueModel(t, "A", "B", "C")
	fake.setErr = errors.New("refused")
	nsSendNewStream(m, "new")
	leaf := fifoLeaf(t, nsGatherHandle(m, vibeAIDoneMsg{tracks: nsTracks("x", "y", "z")}))
	press(m, "n")
	fifoFeedMsg(t, m, leaf())
	if fake.nextCalls != 1 {
		t.Fatalf("next calls=%d, want 1 on the surviving old queue", fake.nextCalls)
	}
	if got := liveTitles(m.queueTracks); got != "A,B,C" {
		t.Fatalf("host queue=%s, want A,B,C", got)
	}
	if m.vibeAI.gather != nil {
		t.Fatal("the refused gathering survived")
	}
}

func TestNewStreamFIFOIntroErrorAppendsTail(t *testing.T) {
	m, fake := fifoIntroModel(t)
	gen := m.vibeAI.gen
	fifoPick(t, m, gen, "a1")
	fifoPick(t, m, gen, "b1")
	fifoPick(t, m, gen, "c1")
	nsFeed(t, m, m.handleVibeAIMsg(vibeAIDoneMsg{gen: gen, err: errors.New("boom")}))
	if m.vibeAIP.m.st.Phase() != stage.PhPlay {
		t.Fatalf("phase=%v, want PhPlay", m.vibeAIP.m.st.Phase())
	}
	if got := strings.Join(m.queueIDs, ","); got != "a1,b1,c1" {
		t.Fatalf("host queue=%s, want a1,b1,c1", got)
	}
	if got := liveTitles(fake.Queue()); got != "A1,B1,C1" {
		t.Fatalf("player queue=%s, want A1,B1,C1", got)
	}
	m.syncStageNow()
	if got := strings.Join(m.vibeAIP.m.st.Ahead(), ","); got != "b1,c1" {
		t.Fatalf("stage ahead=%s, want b1,c1", got)
	}
}

func TestNewStreamFIFOIntroEmptyAppendsTail(t *testing.T) {
	m, fake := fifoIntroModel(t)
	gen := m.vibeAI.gen
	fifoPick(t, m, gen, "a1")
	fifoPick(t, m, gen, "b1")
	fifoPick(t, m, gen, "c1")
	nsFeed(t, m, m.handleVibeAIMsg(vibeAIDoneMsg{gen: gen}))
	if m.vibeAIP.m.st.Phase() != stage.PhPlay {
		t.Fatalf("phase=%v, want PhPlay", m.vibeAIP.m.st.Phase())
	}
	if got := strings.Join(m.queueIDs, ","); got != "a1,b1,c1" {
		t.Fatalf("host queue=%s, want a1,b1,c1", got)
	}
	if got := liveTitles(fake.Queue()); got != "A1,B1,C1" {
		t.Fatalf("player queue=%s, want A1,B1,C1", got)
	}
}

func TestNewStreamFIFOIntroErrorBeatsFirstConfirm(t *testing.T) {
	m, fake := fifoIntroModel(t)
	gen := m.vibeAI.gen
	pickCmd := m.handleVibeAIMsg(vibeAIPickMsg{gen: gen, pick: vibeai.Pick{Track: nsTracks("a1")[0], Accepted: true}})
	leaf := fifoLeaf(t, pickCmd)
	landed := leaf()
	fifoPick(t, m, gen, "b1")
	fifoPick(t, m, gen, "c1")
	m.handleVibeAIMsg(vibeAIDoneMsg{gen: gen, err: errors.New("boom")})
	if m.vibeAIP.m.st.Phase() == stage.PhIntro {
		t.Fatal("the deferred error reset to the intro before the first set confirmed")
	}
	if len(m.vibeAI.feed.tracks) == 0 {
		t.Fatal("the deferred error trimmed the picks before confirmation")
	}
	fifoFeedMsg(t, m, landed)
	if m.vibeAIP.m.st.Phase() != stage.PhPlay {
		t.Fatalf("phase=%v, want PhPlay after the confirmation", m.vibeAIP.m.st.Phase())
	}
	if !m.vibeAI.portionLanded || len(m.queueIDs) != 3 {
		t.Fatalf("landed=%v queue=%v, want the confirmed portion landed", m.vibeAI.portionLanded, m.queueIDs)
	}
	if got := strings.Join(m.queueIDs, ","); got != "a1,b1,c1" {
		t.Fatalf("host queue=%s, want a1,b1,c1", got)
	}
	if got := liveTitles(fake.Queue()); got != "A1,B1,C1" {
		t.Fatalf("player queue=%s, want A1,B1,C1", got)
	}
	if frame := musicFrame(m, 0.2); !strings.Contains(frame, "boom") {
		t.Fatalf("frame lacks the deferred error:\n%s", frame)
	}
}

func TestNewStreamFIFOStaleFirstPickCannotMarkLaterRequest(t *testing.T) {
	m, _ := fifoIntroModel(t)
	gen := m.vibeAI.gen
	pickCmd := m.handleVibeAIMsg(vibeAIPickMsg{gen: gen, pick: vibeai.Pick{Track: nsTracks("a1")[0], Accepted: true}})
	landed := fifoLeaf(t, pickCmd)()
	nsFeed(t, m, press(m, "esc"))
	vibeAITypeText(m, "new")
	if !m.vibeAI.busy || m.vibeAI.playedPick {
		t.Fatalf("precondition: busy=%v played=%v", m.vibeAI.busy, m.vibeAI.playedPick)
	}
	fifoFeedMsg(t, m, landed)
	if m.vibeAI.playedPick {
		t.Fatal("the stale first-pick confirmation marked the later request played")
	}
	press(m, "esc")
	if m.vibeAIP.m.st.Phase() == stage.PhPlay {
		t.Fatal("esc opened the player on the stale pick instead of cancelling the new request")
	}
}

func TestNewStreamFIFODelayedGatherRefusalKeepsOld(t *testing.T) {
	m, fake := nsQueueModel(t, "A", "B", "C")
	m.player = nil
	m.setQueue(liveTracks("A", "B", "C"))
	old := m.vibeAI
	old.engine = &nsFakeEngine{name: "old"}
	g := nsSendNewStream(m, "new")
	nsFeed(t, m, nsGatherHandle(m, vibeAIDoneMsg{tracks: nsTracks("x", "y", "z")}))
	if m.vibeAI != old || m.vibeAI.gather != g {
		t.Fatalf("the delayed gather adopted early: live=%p gather=%v", m.vibeAI, m.vibeAI.gather)
	}
	if got := liveTitles(m.queueTracks); got != "A,B,C" {
		t.Fatalf("host queue=%s before the flush, want A,B,C", got)
	}
	m.player = fake
	fake.setErr = errors.New("refused")
	nsFeed(t, m, m.vibeAIFlushPending())
	if m.vibeAI != old {
		t.Fatal("the refused delayed gather replaced the live run")
	}
	if m.vibeAI.gather != nil {
		t.Fatal("the refused delayed gather survived")
	}
	if got := liveTitles(m.queueTracks); got != "A,B,C" {
		t.Fatalf("host queue=%s, want A,B,C", got)
	}
	if got := liveTitles(fake.Queue()); got != "A,B,C" {
		t.Fatalf("player queue=%s, want A,B,C", got)
	}
}

func TestNewStreamFIFODelayedGatherFlushAdopts(t *testing.T) {
	m, fake := nsQueueModel(t, "A", "B", "C")
	m.player = nil
	m.setQueue(liveTracks("A", "B", "C"))
	old := &nsFakeEngine{name: "old"}
	m.vibeAI.engine = old
	g := nsSendNewStream(m, "new")
	nsFeed(t, m, nsGatherHandle(m, vibeAIDoneMsg{tracks: nsTracks("x", "y", "z")}))
	m.player = fake
	nsFeed(t, m, m.vibeAIFlushPending())
	if m.vibeAI != g {
		t.Fatal("the flushed gather did not adopt on success")
	}
	if got := liveTitles(m.queueTracks); got != "X,Y,Z" {
		t.Fatalf("host queue=%s, want X,Y,Z", got)
	}
	if got := liveTitles(fake.Queue()); got != "X,Y,Z" {
		t.Fatalf("player queue=%s, want X,Y,Z", got)
	}
	if old.closeCount() != 1 {
		t.Fatalf("old engine closes=%d, want 1", old.closeCount())
	}
}

func TestNewStreamFIFODelayedIntroFlushConfirmsPick(t *testing.T) {
	stage.SetLang("en")
	t.Cleanup(func() { stage.SetLang("en") })
	fake := newQueueEditorFake(nil)
	m := newModel(nil)
	m.stateCh = nil
	m.vibeAI.stream = false
	vibeAITypeText(m, "calm")
	gen := m.vibeAI.gen
	fifoPick(t, m, gen, "a1")
	if m.vibeAI.playedPick {
		t.Fatal("the pick confirmed before the player existed")
	}
	m.player = fake
	nsFeed(t, m, m.vibeAIFlushPending())
	if !m.vibeAI.playedPick {
		t.Fatal("the flushed first pick did not confirm")
	}
	nsFeed(t, m, press(m, "esc"))
	if m.vibeAIP.m.st.Phase() != stage.PhPlay {
		t.Fatalf("esc phase=%v, want PhPlay after the confirmed flush", m.vibeAIP.m.st.Phase())
	}
}

func TestNewStreamFIFODelayedIntroFlushRefusalDoesNotConfirm(t *testing.T) {
	stage.SetLang("en")
	t.Cleanup(func() { stage.SetLang("en") })
	fake := newQueueEditorFake(nil)
	fake.setErr = errors.New("refused")
	m := newModel(nil)
	m.stateCh = nil
	m.vibeAI.stream = false
	vibeAITypeText(m, "calm")
	gen := m.vibeAI.gen
	fifoPick(t, m, gen, "a1")
	m.player = fake
	nsFeed(t, m, m.vibeAIFlushPending())
	if m.vibeAI.playedPick {
		t.Fatal("a refused flush confirmed the pick")
	}
	if !m.vibeAI.pickSetFailed {
		t.Fatal("the flush refusal did not mark the pick failed")
	}
	nsFeed(t, m, press(m, "esc"))
	if m.vibeAIP.m.st.Phase() == stage.PhPlay {
		t.Fatal("esc opened the player on an unconfirmed pick")
	}
}

func TestNewStreamFIFOMusicKeepsLaterNewStreamRequest(t *testing.T) {
	m, _ := nsQueueModel(t, "A", "B", "C")
	set := m.musicPlayTracks(liveTracks("X"), nil)
	press(m, "r")
	for _, r := range "new" {
		press(m, string(r))
	}
	for _, msg := range stageMsgs(t, press(m, "enter")) {
		m.Update(msg)
	}
	if m.vibeAI.gather == nil {
		t.Fatal("precondition: the r request did not start gathering")
	}
	nsFeed(t, m, set)
	if m.vibeAI.gather == nil {
		t.Fatal("the older music set cancelled the later new-stream request")
	}
	if !m.vibeAI.gather.busy {
		t.Fatal("the later gathering is no longer busy after the older set")
	}
}

func TestNewStreamFIFOMusicCancelsOlderGather(t *testing.T) {
	m, _ := nsQueueModel(t, "A", "B", "C")
	nsSendNewStream(m, "new")
	set := m.musicPlayTracks(liveTracks("Manual"), nil)
	nsFeed(t, m, set)
	if m.vibeAI.gather != nil {
		t.Fatal("confirmed music kept the older gathering")
	}
	if got := liveTitles(m.queueTracks); got != "Manual" {
		t.Fatalf("host queue=%s, want Manual", got)
	}
}

func TestNewStreamFIFOMusicRefusalKeepsGathering(t *testing.T) {
	m, fake := nsQueueModel(t, "A", "B", "C")
	fake.setErr = errors.New("refused")
	g := nsSendNewStream(m, "new")
	set := m.musicPlayTracks(liveTracks("Manual"), nil)
	nsFeed(t, m, set)
	if m.vibeAI.gather != g {
		t.Fatal("a refused music set dropped the gathering")
	}
	if got := liveTitles(m.queueTracks); got != "A,B,C" {
		t.Fatalf("host queue=%s, want A,B,C", got)
	}
}

func TestNewStreamFIFOMusicAfterSwapOwnsPlayback(t *testing.T) {
	m, fake := nsQueueModel(t, "A", "B", "C")
	liveSession := m.vibeAI.session
	g := nsSendNewStream(m, "new")
	leaf := fifoLeaf(t, nsGatherHandle(m, vibeAIDoneMsg{tracks: nsTracks("x", "y", "z")}))
	manual := m.musicPlayTracks(liveTracks("Manual"), nil)
	fifoFeedMsg(t, m, leaf())
	if m.vibeAI != g {
		t.Fatal("precondition: the swap did not adopt before the music set")
	}
	nsFeed(t, m, manual)
	if got := liveTitles(m.queueTracks); got != "Manual" {
		t.Fatalf("host queue=%s, want Manual", got)
	}
	if got := liveTitles(fake.Queue()); got != "Manual" {
		t.Fatalf("player queue=%s, want Manual", got)
	}
	// Adoption bumped the session once (liveSession+1); the manual set
	// landing after it must cancel it once more.
	if m.vibeAI.busy || m.vibeAI.session != liveSession+2 {
		t.Fatalf("the adopted stream still owns playback: busy=%v session=%d, want %d", m.vibeAI.busy, m.vibeAI.session, liveSession+2)
	}
	if m.musicLast == nil {
		t.Fatal("the manual selection lost ownership")
	}
}

func TestNewStreamFIFOEdgeSwapTokenStartRevokeExactlyOneWins(t *testing.T) {
	for i := range 200 {
		tok := &swapToken{}
		var wg sync.WaitGroup
		res := make([]bool, 2)
		wg.Add(2)
		go func() { defer wg.Done(); res[0] = tok.start() }()
		go func() { defer wg.Done(); res[1] = tok.revoke() }()
		wg.Wait()
		if res[0] == res[1] {
			t.Fatalf("iter %d: start=%v revoke=%v, want exactly one winner", i, res[0], res[1])
		}
		if res[0] {
			if tok.revoke() {
				t.Fatalf("iter %d: a started token was revoked", i)
			}
			if tok.state.Load() != swapStarted {
				t.Fatalf("iter %d: state=%d, want started", i, tok.state.Load())
			}
			tok.finish(true)
			if tok.state.Load() != swapSucceeded {
				t.Fatalf("iter %d: state=%d after finish, want succeeded", i, tok.state.Load())
			}
			tok.finish(false)
			if tok.state.Load() != swapSucceeded {
				t.Fatalf("iter %d: second finish moved state to %d", i, tok.state.Load())
			}
		}
	}
	tok := &swapToken{}
	if !tok.start() {
		t.Fatal("a fresh token did not start")
	}
	if tok.revoke() {
		t.Fatal("a started token revoked after the fact")
	}
	tok.finish(false)
	if tok.state.Load() != swapFailed {
		t.Fatalf("state=%d, want failed", tok.state.Load())
	}
}

func TestNewStreamFIFOEdgeDelayedGatherFlushIgnoresEditedOldPending(t *testing.T) {
	m, fake := nsQueueModel(t, "A", "B", "C")
	m.player = nil
	m.setQueue(liveTracks("A", "B", "C"))
	g := nsSendNewStream(m, "new")
	nsFeed(t, m, nsGatherHandle(m, vibeAIDoneMsg{tracks: nsTracks("x", "y", "z")}))
	if got := strings.Join(m.vibeAI.pendingIDs, ","); got != "i.a,i.b,i.c" {
		t.Fatalf("pending after hold=%s, want the old pending queue untouched", got)
	}
	m.appendQueue(liveTracks("Xtra"))
	m.musicLast = &musicSelection{tracks: liveTracks("OldManual")}
	m.player = fake
	nsFeed(t, m, m.vibeAIFlushPending())
	if m.vibeAI != g {
		t.Fatal("the held gather did not adopt on flush")
	}
	if got := liveTitles(fake.Queue()); got != "X,Y,Z" {
		t.Fatalf("player queue=%s, want the gather only, no edited old tracks mixed in", got)
	}
	if got := liveTitles(m.queueTracks); got != "X,Y,Z" {
		t.Fatalf("host queue=%s, want X,Y,Z", got)
	}
	if m.musicLast != nil {
		t.Fatalf("old manual selection replayed onto the gather: %+v", m.musicLast)
	}
}

func TestNewStreamFIFOEdgeDelayedGatherCancelledKeepsOldEdits(t *testing.T) {
	m, fake := nsQueueModel(t, "A", "B", "C")
	m.player = nil
	m.setQueue(liveTracks("A", "B", "C"))
	old := m.vibeAI
	nsSendNewStream(m, "new")
	nsFeed(t, m, nsGatherHandle(m, vibeAIDoneMsg{tracks: nsTracks("x", "y", "z")}))
	m.appendQueue(liveTracks("Xtra"))
	nsFeed(t, m, m.handleVibeAIMsg(VibeAIStopGatherMsg{}))
	if m.vibeAI != old || m.vibeAI.gather != nil {
		t.Fatal("the cancelled gather did not leave the old run live")
	}
	if got := strings.Join(m.vibeAI.pendingIDs, ","); got != "i.a,i.b,i.c,i.xtra" {
		t.Fatalf("pending after cancel=%s, want old edits kept", got)
	}
	m.player = fake
	nsFeed(t, m, m.vibeAIFlushPending())
	if got := liveTitles(fake.Queue()); got != "A,B,C,Xtra" {
		t.Fatalf("player queue=%s, want the old edited queue", got)
	}
	if m.vibeAI != old {
		t.Fatal("the cancelled gather adopted on flush")
	}
}

func fifoDelayedIntroModel(t *testing.T) (*Model, *queueEditorFake) {
	t.Helper()
	fake := newQueueEditorFake(nil)
	m := newModel(nil)
	m.stateCh = nil
	m.vibeAI.stream = false
	vibeAITypeText(m, "calm")
	return m, fake
}

func TestNewStreamFIFOEdgeDelayedIntroCancelNoGhostFlush(t *testing.T) {
	m, fake := fifoDelayedIntroModel(t)
	fifoPick(t, m, m.vibeAI.gen, "a1")
	m.handleVibeAIMsg(VibeAICancelMsg{})
	m.player = fake
	nsFeed(t, m, m.vibeAIFlushPending())
	if len(fake.setQueueIDs) != 0 || len(fake.Queue()) != 0 {
		t.Fatalf("cancelled pick flushed as ghost music: set=%v queue=%v", fake.setQueueIDs, fake.Queue())
	}
}

func TestNewStreamFIFOEdgeDelayedIntroErrorNoGhostFlush(t *testing.T) {
	m, fake := fifoDelayedIntroModel(t)
	gen := m.vibeAI.gen
	fifoPick(t, m, gen, "a1")
	fifoPick(t, m, gen, "b1")
	m.handleVibeAIMsg(vibeAIDoneMsg{gen: gen, err: errors.New("boom")})
	m.player = fake
	nsFeed(t, m, m.vibeAIFlushPending())
	if len(fake.setQueueIDs) != 0 || len(fake.Queue()) != 0 {
		t.Fatalf("failed pick flushed as ghost music: set=%v queue=%v", fake.setQueueIDs, fake.Queue())
	}
	if m.vibeAI.playedPick {
		t.Fatal("the failed delayed pick confirmed on flush")
	}
}

func TestNewStreamFIFOEdgeDelayedIntroCancelAfterDoneNoGhostFlush(t *testing.T) {
	m, fake := fifoDelayedIntroModel(t)
	gen := m.vibeAI.gen
	fifoPick(t, m, gen, "a1")
	nsFeed(t, m, m.handleVibeAIMsg(vibeAIDoneMsg{gen: gen, tracks: nsTracks("a1", "b1", "c1"), elapsed: time.Second}))
	m.handleVibeAIMsg(VibeAICancelMsg{})
	m.player = fake
	nsFeed(t, m, m.vibeAIFlushPending())
	if len(fake.setQueueIDs) != 0 || len(fake.Queue()) != 0 {
		t.Fatalf("cancelled portion flushed as ghost music: set=%v queue=%v", fake.setQueueIDs, fake.Queue())
	}
}

func TestNewStreamFIFOEdgeIntroFailureTailKeepsDuplicate(t *testing.T) {
	m, fake := fifoIntroModel(t)
	gen := m.vibeAI.gen
	fifoPick(t, m, gen, "a1")
	fifoPick(t, m, gen, "b1")
	fifoPick(t, m, gen, "a1")
	nsFeed(t, m, m.handleVibeAIMsg(vibeAIDoneMsg{gen: gen, err: errors.New("boom")}))
	if got := strings.Join(m.queueIDs, ","); got != "a1,b1,a1" {
		t.Fatalf("host queue=%s, want a1,b1,a1 (only the autoplayed occurrence excluded)", got)
	}
	if got := liveTitles(fake.Queue()); got != "A1,B1,A1" {
		t.Fatalf("player queue=%s, want A1,B1,A1", got)
	}
}

func TestNewStreamFIFOEdgeIntroTailKeepsDuplicate(t *testing.T) {
	m, fake := fifoIntroModel(t)
	gen := m.vibeAI.gen
	fifoPick(t, m, gen, "a1")
	nsFeed(t, m, m.handleVibeAIMsg(vibeAIDoneMsg{gen: gen, tracks: []vibeai.Track{nsTracks("a1")[0], nsTracks("b1")[0], nsTracks("a1")[0]}, elapsed: time.Second}))
	if got := strings.Join(m.queueIDs, ","); got != "a1,b1,a1" {
		t.Fatalf("host queue=%s, want a1,b1,a1 (only the autoplayed occurrence excluded)", got)
	}
	if got := liveTitles(fake.Queue()); got != "A1,B1,A1" {
		t.Fatalf("player queue=%s, want A1,B1,A1", got)
	}
}
