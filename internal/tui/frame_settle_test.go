package tui

import (
	"errors"
	"strings"
	"testing"

	"github.com/oglenyaboss/aux-player/internal/player"
	"github.com/oglenyaboss/aux-player/internal/stage"
	"github.com/oglenyaboss/aux-player/internal/vibeai"
)

func TestFrameSettleR1DelayedResultReopensPlayer(t *testing.T) {
	m, f := fifoIntroModel(t)
	m.vibeAI.stream = true
	gen := m.vibeAI.gen
	cmd := m.handleVibeAIMsg(vibeAIPickMsg{gen: gen, pick: vibeai.Pick{Track: nsTracks("a")[0], Accepted: true}})
	leaf := fifoLeaf(t, cmd)
	result := leaf()
	escCmd := press(m, "esc")
	fifoFeedMsg(t, m, result)
	nsFeed(t, m, escCmd)
	a := f.Queue()[0]
	_, stateCmd := m.Update(playerStateMsg(player.State{Track: &a, QueuePos: 1, Playing: true}))
	nsFeed(t, m, stateCmd)
	if got := liveTitles(f.Queue()); got != "A" {
		t.Fatalf("player queue=%s, want A", got)
	}
	if m.vibeAIP.m.st.Phase() != stage.PhPlay {
		t.Fatalf("phase=%v, want PhPlay", m.vibeAIP.m.st.Phase())
	}
	cards := m.vibeAIP.m.st.QueueTracks()
	if len(cards) != 1 || cards[0].Key() != "a" {
		t.Fatalf("stage queue=%v, want [a]", cards)
	}
	if press(m, "space") == nil {
		t.Fatal("space in the reopened player produced no transport command")
	}
	if m.vibeAI.busy || m.vibeAI.refill {
		t.Fatalf("the cancelled pick started a refill: busy=%v refill=%v", m.vibeAI.busy, m.vibeAI.refill)
	}
}

func TestFrameSettleR1EscBeforeExecutionNoPlayback(t *testing.T) {
	m, f := fifoIntroModel(t)
	m.vibeAI.stream = true
	gen := m.vibeAI.gen
	cmd := m.handleVibeAIMsg(vibeAIPickMsg{gen: gen, pick: vibeai.Pick{Track: nsTracks("a")[0], Accepted: true}})
	leaf := fifoLeaf(t, cmd)
	escCmd := press(m, "esc")
	fifoFeedMsg(t, m, leaf())
	nsFeed(t, m, escCmd)
	if len(f.Queue()) != 0 || len(f.setQueueIDs) != 0 {
		t.Fatalf("the revoked set reached the player: queue=%v set=%v", liveIDs(f.Queue()), f.setQueueIDs)
	}
	if len(m.queueTracks) != 0 || len(m.queueIDs) != 0 {
		t.Fatalf("the revoked set reached the host queue: %v", m.queueIDs)
	}
	if m.vibeAIP.m.st.Phase() != stage.PhIntro {
		t.Fatalf("phase=%v, want PhIntro", m.vibeAIP.m.st.Phase())
	}
	if m.vibeAI.busy || m.vibeAI.refill {
		t.Fatalf("the revoked set started a refill: busy=%v refill=%v", m.vibeAI.busy, m.vibeAI.refill)
	}
}

func TestFrameSettleR2HeldReplayReopensPlayer(t *testing.T) {
	m := newModel(nil)
	m.stateCh = nil
	m.vibeAI.stream = true
	vibeAITypeText(m, "calm")
	gen := m.vibeAI.gen
	fifoPick(t, m, gen, "a")
	f := newQueueEditorFake(nil)
	blocker := newFIFOBlockingPlayer(f)
	m.player = blocker
	first := m.musicPlayGen
	flush := m.vibeAIFlushPending()
	out := fifoStartBlockedSet(t, flush, blocker)
	escCmd := press(m, "esc")
	fifoFinishBlockedSet(t, m, blocker, out)
	nsFeed(t, m, escCmd)
	if got := liveTitles(f.Queue()); got != "A" {
		t.Fatalf("player queue=%s, want A", got)
	}
	if m.musicPlayGen != first+1 {
		t.Fatalf("musicPlayGen=%d, want the replay generation %d", m.musicPlayGen, first+1)
	}
	if m.vibeAIP.m.st.Phase() != stage.PhPlay {
		t.Fatalf("phase=%v, want PhPlay on the replayed pick", m.vibeAIP.m.st.Phase())
	}
	if press(m, "space") == nil {
		t.Fatal("space in the reopened player produced no transport command")
	}
	if m.vibeAI.busy || m.vibeAI.refill {
		t.Fatalf("the cancelled replay started a refill: busy=%v refill=%v", m.vibeAI.busy, m.vibeAI.refill)
	}
}

func TestFrameSettleR2ReplacementAfterReplayRejected(t *testing.T) {
	m := newModel(nil)
	m.stateCh = nil
	m.vibeAI.stream = true
	vibeAITypeText(m, "calm")
	gen := m.vibeAI.gen
	fifoPick(t, m, gen, "a")
	f := newQueueEditorFake(nil)
	blocker := newFIFOBlockingPlayer(f)
	m.player = blocker
	flush := m.vibeAIFlushPending()
	out := fifoStartBlockedSet(t, flush, blocker)
	escCmd := press(m, "esc")
	_ = m.setQueue(liveTracks("Manual"))
	close(blocker.release)
	msg := <-out
	_, pumpCmd := m.Update(msg)
	if m.vibeAIP.m.st.Phase() == stage.PhPlay {
		t.Fatal("the replayed pick opened the player over the newer manual set")
	}
	nsFeed(t, m, pumpCmd)
	nsFeed(t, m, escCmd)
	if got := liveTitles(f.Queue()); got != "Manual" {
		t.Fatalf("player queue=%s, want Manual", got)
	}
	if got := liveTitles(m.queueTracks); got != "Manual" {
		t.Fatalf("host queue=%s, want Manual", got)
	}
}

func TestFrameSettleR3PendingTailStaysHidden(t *testing.T) {
	m, f := fifoIntroModel(t)
	p := &sqFakeProvider{}
	m.provider = p
	gen := m.vibeAI.gen
	fifoPick(t, m, gen, "a")
	cmd := m.handleVibeAIMsg(vibeAIPickMsg{gen: gen, pick: vibeai.Pick{Track: nsTracks("b")[0], Accepted: true}})
	leaf := fifoLeaf(t, cmd)
	press(m, "esc")
	if m.vibeAIP.m.st.Phase() != stage.PhPlay {
		t.Fatalf("precondition: phase=%v, want PhPlay after esc", m.vibeAIP.m.st.Phase())
	}
	if ahead := m.vibeAIP.m.st.Ahead(); len(ahead) != 0 {
		t.Fatalf("stage ahead=%v before confirmation, want none", ahead)
	}
	cards := m.vibeAIP.m.st.QueueTracks()
	if len(cards) != 1 || cards[0].Key() != "a" {
		t.Fatalf("stage queue=%v before confirmation, want [a]", cards)
	}
	livePress(t, m, "down")
	if got := m.vibeAIP.m.st.QueueCursor(); got != -1 {
		t.Fatalf("queue cursor=%d before confirmation, want -1", got)
	}
	sqSave(t, m)
	if len(p.creates) != 1 || sqIDs(p.creates[0].ids) != "a" {
		t.Fatalf("w saved=%+v before confirmation, want [a]", p.creates)
	}
	fifoFeedMsg(t, m, leaf())
	if got := strings.Join(m.queueIDs, ","); got != "a,b" {
		t.Fatalf("host queue=%s after confirmation, want a,b", got)
	}
	if got := liveTitles(f.Queue()); got != "A,B" {
		t.Fatalf("player queue=%s after confirmation, want A,B", got)
	}
	if ahead := m.vibeAIP.m.st.Ahead(); len(ahead) != 1 || ahead[0] != "b" {
		t.Fatalf("stage ahead=%v after confirmation, want [b]", ahead)
	}
}

func TestFrameSettleR3DoneWhilePendingStaysHidden(t *testing.T) {
	m, f := fifoIntroModel(t)
	gen := m.vibeAI.gen
	fifoPick(t, m, gen, "a")
	cmd := m.handleVibeAIMsg(vibeAIPickMsg{gen: gen, pick: vibeai.Pick{Track: nsTracks("b")[0], Accepted: true}})
	leaf := fifoLeaf(t, cmd)
	nsFeed(t, m, m.handleVibeAIMsg(vibeAIDoneMsg{gen: gen, tracks: nsTracks("a", "b", "c")}))
	press(m, "esc")
	if m.vibeAIP.m.st.Phase() != stage.PhPlay {
		t.Fatalf("phase=%v, want PhPlay after esc", m.vibeAIP.m.st.Phase())
	}
	if ahead := m.vibeAIP.m.st.Ahead(); len(ahead) != 0 {
		t.Fatalf("stage ahead=%v while B is pending, want none", ahead)
	}
	cards := m.vibeAIP.m.st.QueueTracks()
	if len(cards) != 1 || cards[0].Key() != "a" {
		t.Fatalf("stage queue=%v while B is pending, want [a]", cards)
	}
	fifoFeedMsg(t, m, leaf())
	if got := strings.Join(m.queueIDs, ","); got != "a,b,c" {
		t.Fatalf("host queue=%s, want a,b,c exactly once", got)
	}
	if got := liveTitles(f.Queue()); got != "A,B,C" {
		t.Fatalf("player queue=%s, want A,B,C", got)
	}
}

func settleAppendIDs(f *queueEditorFake) string {
	var parts []string
	for _, ids := range f.appendQueueIDs {
		parts = append(parts, strings.Join(ids, ","))
	}
	return strings.Join(parts, "|")
}

func TestFrameSettleR4RefusedTailLandsInFinalPortion(t *testing.T) {
	t.Run("refusal before done", func(t *testing.T) {
		m, f := fifoIntroModel(t)
		gen := m.vibeAI.gen
		fifoPick(t, m, gen, "a")
		press(m, "esc")
		f.appendErr = errors.New("refused")
		fifoPick(t, m, gen, "b")
		f.appendErr = nil
		if got := strings.Join(m.queueIDs, ","); got != "a" {
			t.Fatalf("precondition: host queue=%s, want a after the refused tail", got)
		}
		nsFeed(t, m, m.handleVibeAIMsg(vibeAIDoneMsg{gen: gen, tracks: nsTracks("a", "b", "c")}))
		if got := strings.Join(m.queueIDs, ","); got != "a,b,c" {
			t.Fatalf("host queue=%s, want a,b,c exactly once", got)
		}
		if got := liveTitles(f.Queue()); got != "A,B,C" {
			t.Fatalf("player queue=%s, want A,B,C", got)
		}
		if got := settleAppendIDs(f); got != "b,c" {
			t.Fatalf("player appends=%s, want b,c once", got)
		}
	})
	t.Run("done before refusal", func(t *testing.T) {
		m, f := fifoIntroModel(t)
		gen := m.vibeAI.gen
		fifoPick(t, m, gen, "a")
		press(m, "esc")
		cmd := m.handleVibeAIMsg(vibeAIPickMsg{gen: gen, pick: vibeai.Pick{Track: nsTracks("b")[0], Accepted: true}})
		leaf := fifoLeaf(t, cmd)
		f.appendErr = errors.New("refused")
		result := leaf()
		f.appendErr = nil
		nsFeed(t, m, m.handleVibeAIMsg(vibeAIDoneMsg{gen: gen, tracks: nsTracks("a", "b", "c")}))
		if got := strings.Join(m.queueIDs, ","); got != "a" {
			t.Fatalf("precondition: host queue=%s, want a while the refusal is undelivered", got)
		}
		fifoFeedMsg(t, m, result)
		if got := strings.Join(m.queueIDs, ","); got != "a,b,c" {
			t.Fatalf("host queue=%s, want a,b,c exactly once", got)
		}
		if got := liveTitles(f.Queue()); got != "A,B,C" {
			t.Fatalf("player queue=%s, want A,B,C", got)
		}
		if got := settleAppendIDs(f); got != "b,c" {
			t.Fatalf("player appends=%s, want b,c once", got)
		}
	})
}

func TestFrameSettleR4RemovedTailStaysRemoved(t *testing.T) {
	m, f := fifoIntroModel(t)
	gen := m.vibeAI.gen
	fifoPick(t, m, gen, "a")
	press(m, "esc")
	fifoPick(t, m, gen, "b")
	livePress(t, m, "down")
	livePress(t, m, "d")
	if got := strings.Join(m.queueIDs, ","); got != "a" {
		t.Fatalf("precondition: host queue=%s, want a after removing B", got)
	}
	nsFeed(t, m, m.handleVibeAIMsg(vibeAIDoneMsg{gen: gen, tracks: nsTracks("a", "b", "c")}))
	if got := strings.Join(m.queueIDs, ","); got != "a,c" {
		t.Fatalf("host queue=%s, want a,c exactly once", got)
	}
	if got := liveTitles(f.Queue()); got != "A,C" {
		t.Fatalf("player queue=%s, want A,C", got)
	}
	if got := settleAppendIDs(f); got != "b|c" {
		t.Fatalf("player appends=%s, want b then c once each", got)
	}
}

func TestFrameSettleR4PendingBacklogDrainsInOrder(t *testing.T) {
	m, f := fifoIntroModel(t)
	gen := m.vibeAI.gen
	fifoPick(t, m, gen, "a")
	press(m, "esc")
	cmd := m.handleVibeAIMsg(vibeAIPickMsg{gen: gen, pick: vibeai.Pick{Track: nsTracks("b")[0], Accepted: true}})
	leaf := fifoLeaf(t, cmd)
	m.handleVibeAIMsg(vibeAIPickMsg{gen: gen, pick: vibeai.Pick{Track: nsTracks("c")[0], Accepted: true}})
	if got := strings.Join(m.queueIDs, ","); got != "a" {
		t.Fatalf("precondition: host queue=%s, want a while B is pending", got)
	}
	fifoFeedMsg(t, m, leaf())
	if got := strings.Join(m.queueIDs, ","); got != "a,b,c" {
		t.Fatalf("host queue=%s, want a,b,c in order exactly once", got)
	}
	if got := liveTitles(f.Queue()); got != "A,B,C" {
		t.Fatalf("player queue=%s, want A,B,C", got)
	}
	if got := settleAppendIDs(f); got != "b|c" {
		t.Fatalf("player appends=%s, want b then c once each", got)
	}
}

func TestFrameSettleR4FailureSettlesAfterPending(t *testing.T) {
	t.Run("error done waits for pending success", func(t *testing.T) {
		m, f := fifoIntroModel(t)
		gen := m.vibeAI.gen
		fifoPick(t, m, gen, "a")
		press(m, "esc")
		cmd := m.handleVibeAIMsg(vibeAIPickMsg{gen: gen, pick: vibeai.Pick{Track: nsTracks("b")[0], Accepted: true}})
		leaf := fifoLeaf(t, cmd)
		nsFeed(t, m, m.handleVibeAIMsg(vibeAIDoneMsg{gen: gen, err: errors.New("boom")}))
		if got := strings.Join(m.queueIDs, ","); got != "a" {
			t.Fatalf("precondition: host queue=%s, want a while B is pending", got)
		}
		fifoFeedMsg(t, m, leaf())
		if got := strings.Join(m.queueIDs, ","); got != "a,b" {
			t.Fatalf("host queue=%s, want a,b exactly once", got)
		}
		if got := liveTitles(f.Queue()); got != "A,B" {
			t.Fatalf("player queue=%s, want A,B", got)
		}
		if got := settleAppendIDs(f); got != "b" {
			t.Fatalf("player appends=%s, want b once", got)
		}
	})
	t.Run("empty done waits for pending refusal", func(t *testing.T) {
		m, f := fifoIntroModel(t)
		gen := m.vibeAI.gen
		fifoPick(t, m, gen, "a")
		press(m, "esc")
		cmd := m.handleVibeAIMsg(vibeAIPickMsg{gen: gen, pick: vibeai.Pick{Track: nsTracks("b")[0], Accepted: true}})
		leaf := fifoLeaf(t, cmd)
		f.appendErr = errors.New("refused")
		result := leaf()
		f.appendErr = nil
		nsFeed(t, m, m.handleVibeAIMsg(vibeAIDoneMsg{gen: gen}))
		if got := strings.Join(m.queueIDs, ","); got != "a" {
			t.Fatalf("precondition: host queue=%s, want a while the refusal is undelivered", got)
		}
		fifoFeedMsg(t, m, result)
		if got := strings.Join(m.queueIDs, ","); got != "a,b" {
			t.Fatalf("host queue=%s, want a,b exactly once", got)
		}
		if got := liveTitles(f.Queue()); got != "A,B" {
			t.Fatalf("player queue=%s, want A,B", got)
		}
		if got := settleAppendIDs(f); got != "b" {
			t.Fatalf("player appends=%s, want b once", got)
		}
	})
}
