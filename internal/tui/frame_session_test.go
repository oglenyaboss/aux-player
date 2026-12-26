package tui

import (
	"strings"
	"testing"

	"github.com/oglenyaboss/aux-player/internal/stage"
	"github.com/oglenyaboss/aux-player/internal/vibeai"
)

func TestFrameSessionR1RevokedFirstSetNeverStarts(t *testing.T) {
	m, f := fifoIntroModel(t)
	m.vibeAI.stream = true
	gen := m.vibeAI.gen
	cmd := m.handleVibeAIMsg(vibeAIPickMsg{gen: gen, pick: vibeai.Pick{Track: nsTracks("a")[0], Accepted: true}})
	leaf := fifoLeaf(t, cmd)
	nsFeed(t, m, press(m, "esc"))
	if m.vibeAI.busy {
		t.Fatal("the cancelled turn is still busy")
	}
	fifoFeedMsg(t, m, leaf())
	if len(f.Queue()) != 0 || len(f.setQueueIDs) != 0 {
		t.Fatalf("revoked first set reached the player: queue=%v set=%v", liveIDs(f.Queue()), f.setQueueIDs)
	}
	if len(m.queueTracks) != 0 || len(m.queueIDs) != 0 {
		t.Fatalf("revoked first set reached the host queue: %v", m.queueIDs)
	}
	if m.vibeAI.busy || m.vibeAI.refill {
		t.Fatalf("revoked first set started a refill: busy=%v refill=%v", m.vibeAI.busy, m.vibeAI.refill)
	}
	if m.vibeAIP.m.st.Phase() != stage.PhIntro {
		t.Fatalf("phase=%v, want PhIntro", m.vibeAIP.m.st.Phase())
	}
}

func TestFrameSessionR1DelayedFlushRevoked(t *testing.T) {
	m := newModel(nil)
	m.stateCh = nil
	m.vibeAI.stream = false
	vibeAITypeText(m, "calm")
	fifoPick(t, m, m.vibeAI.gen, "a1")
	f := newQueueEditorFake(nil)
	m.player = f
	flush := m.vibeAIFlushPending()
	if flush == nil {
		t.Fatal("precondition: the delayed flush produced no command")
	}
	nsFeed(t, m, press(m, "esc"))
	nsFeed(t, m, flush)
	if len(f.Queue()) != 0 || len(f.setQueueIDs) != 0 {
		t.Fatalf("revoked flushed pick reached the player: queue=%v set=%v", liveTitles(f.Queue()), f.setQueueIDs)
	}
	if len(m.queueIDs) != 0 {
		t.Fatalf("revoked flushed pick reached the host queue: %v", m.queueIDs)
	}
}

func TestFrameSessionR1StartedFirstSetOpensPlayer(t *testing.T) {
	m, f := fifoIntroModel(t)
	m.vibeAI.stream = true
	blocker := newFIFOBlockingPlayer(f)
	m.player = blocker
	gen := m.vibeAI.gen
	cmd := m.handleVibeAIMsg(vibeAIPickMsg{gen: gen, pick: vibeai.Pick{Track: nsTracks("a")[0], Accepted: true}})
	leaf := fifoLeaf(t, cmd)
	out := fifoStartBlockedSet(t, leaf, blocker)
	nsFeed(t, m, press(m, "esc"))
	if m.vibeAIP.m.st.Phase() == stage.PhPlay {
		t.Fatal("the player opened before the started set landed")
	}
	fifoFinishBlockedSet(t, m, blocker, out)
	if got := liveTitles(f.Queue()); got != "A" {
		t.Fatalf("player queue=%s, want A", got)
	}
	if m.vibeAIP.m.st.Phase() != stage.PhPlay {
		t.Fatalf("phase=%v, want PhPlay on the started pick", m.vibeAIP.m.st.Phase())
	}
	if cards := m.vibeAIP.m.st.QueueTracks(); len(cards) != 1 || cards[0].Key() != "a" {
		t.Fatalf("stage queue=%v, want [a]", cards)
	}
	if press(m, "space") == nil {
		t.Fatal("space in the opened player produced no transport command")
	}
	if m.vibeAI.busy || m.vibeAI.refill {
		t.Fatalf("started cancelled pick started a refill: busy=%v refill=%v", m.vibeAI.busy, m.vibeAI.refill)
	}
}

func TestFrameSessionR2ConfirmedTailSingleSource(t *testing.T) {
	m, f := fifoIntroModel(t)
	p := &sqFakeProvider{}
	m.provider = p
	gen := m.vibeAI.gen
	fifoPick(t, m, gen, "a")
	nsFeed(t, m, press(m, "esc"))
	if m.vibeAIP.m.st.Phase() != stage.PhPlay {
		t.Fatalf("precondition: phase=%v, want PhPlay after esc", m.vibeAIP.m.st.Phase())
	}
	fifoPick(t, m, gen, "b")
	m.syncStageNow()
	if got := strings.Join(m.vibeAIP.m.st.Ahead(), ","); got != "b" {
		t.Fatalf("stage ahead=%s, want b", got)
	}
	if got := strings.Join(m.queueIDs, ","); got != "a,b" {
		t.Fatalf("host queue=%s, want a,b", got)
	}
	if got := liveTitles(f.Queue()); got != "A,B" {
		t.Fatalf("player queue=%s, want A,B", got)
	}
	sqSave(t, m)
	if len(p.creates) != 1 || sqIDs(p.creates[0].ids) != "a,b" {
		t.Fatalf("w saved=%+v, want [a b]", p.creates)
	}
	livePress(t, m, "down")
	livePress(t, m, "d")
	if got := strings.Join(m.queueIDs, ","); got != "a" {
		t.Fatalf("host queue after d=%s, want a", got)
	}
	nsFeed(t, m, m.handleVibeAIMsg(vibeAIDoneMsg{gen: gen, tracks: nsTracks("a", "b", "c")}))
	if got := strings.Join(m.queueIDs, ","); got != "a,c" {
		t.Fatalf("host queue after done=%s, want a,c exactly once", got)
	}
	if got := liveTitles(f.Queue()); got != "A,C" {
		t.Fatalf("player queue after done=%s, want A,C exactly once", got)
	}
	m.syncStageNow()
	cards := m.vibeAIP.m.st.QueueTracks()
	if len(cards) != 2 || cards[0].Key() != "a" || cards[1].Key() != "c" {
		t.Fatalf("stage queue=%v, want [a c]", cards)
	}
	if len(f.appendQueueIDs) != 2 || strings.Join(f.appendQueueIDs[0], ",") != "b" || strings.Join(f.appendQueueIDs[1], ",") != "c" {
		t.Fatalf("player appends=%v, want [[b] [c]] once each", f.appendQueueIDs)
	}
}

func TestFrameSessionR3SteerDoesNotOverrideManual(t *testing.T) {
	m, f := nsQueueModel(t, "A", "B", "C")
	m.vibeAI.stream = true
	m.vibeAI.engine = &nsFakeEngine{tracks: nsTracks("quieter")}
	nsSendNewStream(m, "earlier")
	m.provider = newMusicProvider()
	openFavorites(t, m)
	_, set := m.Update(press(m, "enter")())
	press(m, "tab")
	for _, k := range "darker" {
		press(m, string(k))
	}
	press(m, "enter")
	if got := strings.Join(m.vibeAI.steerQueue, "\n"); got != "darker" {
		t.Fatalf("precondition: steer queue=%q, want darker", got)
	}
	nsFeed(t, m, set)
	if m.vibeAI.gather != nil {
		t.Fatal("the earlier gathering survived the confirmed manual set")
	}
	if got := liveTitles(f.Queue()); got != "Nikes,Ivy" {
		t.Fatalf("player queue=%s, want the manual Nikes,Ivy", got)
	}
	if got := liveTitles(m.queueTracks); got != "Nikes,Ivy" {
		t.Fatalf("host queue=%s, want the manual Nikes,Ivy", got)
	}
	if m.vibeAI.steerQueue != nil {
		t.Fatalf("the queued steer survived the manual confirmation: %v", m.vibeAI.steerQueue)
	}
}

func TestFrameSessionR3NewerGatherSurvivesManual(t *testing.T) {
	m, f := nsQueueModel(t, "A", "B", "C")
	set := m.musicPlayTracks(liveTracks("Manual"), nil)
	press(m, "r")
	for _, r := range "new" {
		press(m, string(r))
	}
	for _, msg := range stageMsgs(t, press(m, "enter")) {
		m.Update(msg)
	}
	g := m.vibeAI.gather
	if g == nil {
		t.Fatal("precondition: the later r request did not start gathering")
	}
	nsFeed(t, m, set)
	if m.vibeAI.gather != g || !g.busy {
		t.Fatalf("the older manual set cancelled the later gathering: gather=%v", m.vibeAI.gather)
	}
	if got := liveTitles(f.Queue()); got != "Manual" {
		t.Fatalf("player queue=%s, want Manual", got)
	}
	nsFeed(t, m, nsGatherHandle(m, vibeAIDoneMsg{tracks: nsTracks("x", "y", "z")}))
	if m.vibeAI != g {
		t.Fatal("the later gathering did not adopt after the manual set")
	}
	if got := liveTitles(f.Queue()); got != "X,Y,Z" {
		t.Fatalf("player queue=%s, want the later stream X,Y,Z", got)
	}
}

func frameOldLaterQuestion(t *testing.T, m *Model) {
	t.Helper()
	m.vibeAI.stream = true
	m.vibeAI.fresh = false
	q := &vibeai.Question{Question: "Where now?", Options: []string{"faster", "slower"}, Tracks: nsTracks("one", "two")}
	cmd := m.vibeAIDone(vibeAIDoneMsg{gen: m.vibeAI.gen, tracks: nsTracks("b", "c", "d"), refill: true, later: q})
	m.Update(cmd())
	if m.vibeAI.later == nil {
		t.Fatal("precondition: the old later question did not land")
	}
}

func TestFrameSessionR4OldQuestionCannotCrossSessions(t *testing.T) {
	t.Run("swap without a question retires the prompt", func(t *testing.T) {
		m, _ := nsQueueModel(t, "A")
		frameOldLaterQuestion(t, m)
		if frame := musicFrame(m, 0.2); !strings.Contains(frame, "Where now?") {
			t.Fatalf("precondition: frame lacks the old question:\n%s", frame)
		}
		nsSendNewStream(m, "fresh")
		nsFeed(t, m, nsGatherHandle(m, vibeAIDoneMsg{tracks: nsTracks("x", "y", "z")}))
		if got := liveTitles(m.queueTracks); got != "X,Y,Z" {
			t.Fatalf("queue=%s, want the new stream X,Y,Z", got)
		}
		if m.vibeAI.later != nil {
			t.Fatalf("the new session inherited the old question: %+v", m.vibeAI.later)
		}
		if frame := musicFrame(m, 0.7); strings.Contains(frame, "Where now?") {
			t.Fatalf("the old question is still visible after the swap:\n%s", frame)
		}
		livePress(t, m, "1")
		if frame := musicFrame(m, 0.2); strings.Contains(frame, "rebuilding the queue") {
			t.Fatalf("the digit rebuilt the queue for a retired question:\n%s", frame)
		}
		if len(m.vibeAI.laterAnswers) != 0 {
			t.Fatalf("later answers=%v, want none", m.vibeAI.laterAnswers)
		}
	})
	t.Run("delayed digit cannot answer the new question", func(t *testing.T) {
		m, _ := nsQueueModel(t, "A")
		frameOldLaterQuestion(t, m)
		oldRun := m.vibeAI
		msgs := stageMsgs(t, press(m, "1"))
		if len(msgs) != 1 {
			t.Fatalf("precondition: digit msgs=%#v, want one later answer", msgs)
		}
		delayed, ok := msgs[0].(VibeAILaterMsg)
		if !ok {
			t.Fatalf("precondition: digit msg=%T, want VibeAILaterMsg", msgs[0])
		}
		if delayed.Run != oldRun {
			t.Fatalf("precondition: the digit is not bound to the old run")
		}
		newQ := &vibeai.Question{Question: "New path?", Options: []string{"left", "right"}}
		nsSendNewStream(m, "fresh")
		nsFeed(t, m, nsGatherHandle(m, vibeAIDoneMsg{tracks: nsTracks("x", "y", "z"), later: newQ}))
		if m.vibeAI.later != newQ {
			t.Fatalf("precondition: new session later=%+v, want the new question", m.vibeAI.later)
		}
		m.Update(delayed)
		if len(m.vibeAI.laterAnswers) != 0 {
			t.Fatalf("the delayed old digit answered the new question: %+v", m.vibeAI.laterAnswers)
		}
		if m.vibeAI.later != newQ {
			t.Fatal("the delayed old digit consumed the new question")
		}
		livePress(t, m, "2")
		if len(m.vibeAI.laterAnswers) != 1 || m.vibeAI.laterAnswers[0].q.Question != "New path?" || m.vibeAI.laterAnswers[0].raw != "2" {
			t.Fatalf("the new digit did not answer the new question: %+v", m.vibeAI.laterAnswers)
		}
	})
}
