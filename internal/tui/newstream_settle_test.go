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
	"github.com/oglenyaboss/aux-player/internal/provider"
	"github.com/oglenyaboss/aux-player/internal/stage"
	"github.com/oglenyaboss/aux-player/internal/vibeai"
)

// R1/F4: a steer turn scheduled on the old run before adoption is asking a
// warm-up question; adoption must cancel its context so the ask unwinds,
// the old engine closes and the shared turn lock is released.
func TestNewStreamSettleEarlierAsk(t *testing.T) {
	m, _ := nsQueueModel(t, "A", "B", "C")
	nsFeed(t, m, m.musicPlayTracks(liveTracks("Manual"), nil))
	old := m.vibeAI
	steer := m.handleVibeAIMsg(VibeAISubmitMsg{Text: "steer"})
	ne := &nsFakeEngine{tracks: nsTracks("x", "y", "z")}
	oe := &nsFakeEngine{askQ: []vibeai.Question{{Question: "a?", Options: []string{"a", "b"}}}}
	nsSwapFactory(t, ne, oe)
	b := m.handleVibeAIMsg(VibeAINewStreamMsg{Text: "new"})().(tea.BatchMsg)
	b[1]()
	_, cmd := m.Update(b[0]())
	set := fifoLeaf(t, cmd)
	go steer()
	var ask tea.Msg
	select {
	case ask = <-old.events:
	case <-time.After(2 * time.Second):
		t.Fatal("the old engine never asked")
	}
	_, c := m.Update(set())
	done := make(chan struct{})
	go func() { c(); close(done) }()
	_, reply := m.Update(ask)
	if reply != nil {
		t.Errorf("the discarded ask produced %T, want no command", reply)
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("ask=%T closed=%d, want the old engine closed after adoption cancels it", ask, oe.closeCount())
	}
	if got := oe.closeCount(); got != 1 {
		t.Fatalf("old engine closes=%d, want 1", got)
	}
	if !old.turnShared.TryLock() {
		t.Fatal("the shared turn lock is still held", old)
	}
	old.turnShared.Unlock()
	for _, r := range m.retiringSnapshot() {
		if r == old {
			t.Fatal("the closed old run is still on the retiring list")
		}
	}
}

// R9/F23: a burst fills the retired run's channel; the turn's terminal send
// must abandon instead of blocking forever.
type settleBurstEngine struct {
	nsFakeEngine
	sent chan struct{}
}

func (e *settleBurstEngine) TurnWithAutoMix(ctx context.Context, _ string, _ vibeai.AutoMixContext) (vibeai.Portion, error) {
	for range 65 {
		e.ui.Progress("wait")
	}
	close(e.sent)
	<-ctx.Done()
	return vibeai.Portion{}, ctx.Err()
}

func TestNewStreamSettleFull(t *testing.T) {
	m, _ := nsQueueModel(t, "A", "B", "C")
	e := &settleBurstEngine{sent: make(chan struct{})}
	orig := vibeEngineStart
	defer func() { vibeEngineStart = orig }()
	vibeEngineStart = func(_ context.Context, _ vibeai.Config, ui vibeai.UI) (vibeEngine, error) {
		e.ui = ui
		return e, nil
	}
	b := m.handleVibeAIMsg(VibeAINewStreamMsg{Text: "new"})().(tea.BatchMsg)
	g := m.vibeAI.gather
	done := make(chan struct{})
	go func() { b[1](); close(done) }()
	defer func() {
		select {
		case <-g.events:
		default:
		}
	}()
	msg := b[0]()
	select {
	case <-e.sent:
	case <-time.After(2 * time.Second):
		t.Fatal("the burst never filled the channel")
	}
	nsFeed(t, m, m.handleVibeAIMsg(VibeAIStopGatherMsg{}))
	_, cmd := m.Update(msg)
	if cmd != nil {
		t.Errorf("the retired run resubscribed with %T", cmd)
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("the terminal sender blocked on a full channel (buffered=%d)", len(g.events))
	}
	if got := e.closeCount(); got != 1 {
		t.Fatalf("dropped engine closes=%d, want 1", got)
	}
}

// R2/F10: quitting while a detached steer still runs on the retired old
// session closes both sessions and records the played outcome once.
func TestNewStreamSettleQuitRetiring(t *testing.T) {
	m, _ := nsQueueModel(t, "A", "B", "C")
	old := &nsFakeEngine{started: make(chan struct{}), block: make(chan struct{})}
	m.vibeAI.engine = old
	neo := &nsFakeEngine{}
	nsSendNewStream(m, "fresh").engine = neo
	m.Update(playerStateMsg(player.State{Playing: true, Track: &m.queueTracks[0], QueuePos: 1, Position: 180 * time.Second}))
	m.Update(playerStateMsg(player.State{Playing: true, Track: &m.queueTracks[1], QueuePos: 2}))
	swap := fifoLeaf(t, nsGatherHandle(m, vibeAIDoneMsg{tracks: nsTracks("x", "y", "z")}))
	press(m, "/")
	for _, r := range "darker" {
		press(m, string(r))
	}
	nsFeed(t, m, press(m, "enter"))
	_, retire := m.Update(swap())
	released := false
	defer func() {
		if !released {
			close(old.block)
		}
	}()
	done := make(chan struct{})
	go func() { retire(); close(done) }()
	select {
	case <-old.started:
	case <-time.After(2 * time.Second):
		t.Fatal("the detached steer never started")
	}
	m.handleKey(ctrlCMsg())
	if got := old.closeCount(); got != 1 {
		t.Fatalf("on quit old closes=%d, want 1", got)
	}
	if got := neo.closeCount(); got != 1 {
		t.Fatalf("on quit new closes=%d, want 1", got)
	}
	played := 0
	for _, rec := range old.recordList() {
		for _, o := range rec {
			if o.ID == "i.a" && o.Kind == "played" {
				played++
			}
		}
	}
	if played != 1 {
		t.Fatalf("the played outcome was recorded %d times, want exactly 1 (records=%v)", played, old.recordList())
	}
	close(old.block)
	released = true
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the detached steer command never returned")
	}
	played = 0
	for _, rec := range old.recordList() {
		for _, o := range rec {
			if o.ID == "i.a" && o.Kind == "played" {
				played++
			}
		}
	}
	if played != 1 {
		t.Fatalf("after the steer unwound the played outcome stands at %d recordings, want 1", played)
	}
}

// R8/F10: Record blocks on disk; Update must stay responsive meanwhile.
type settleBlockRecorder struct {
	nsFakeEngine
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (e *settleBlockRecorder) Record(outs []vibeai.Outcome) error {
	e.once.Do(func() { close(e.entered) })
	<-e.release
	return e.nsFakeEngine.Record(outs)
}

func TestNewStreamSettleBlockRecord(t *testing.T) {
	m, _ := nsQueueModel(t, "A", "B", "C")
	r := m.vibeAI
	r.feed.land(nsTracks("i.a", "i.b", "i.c"))
	e := &settleBlockRecorder{entered: make(chan struct{}), release: make(chan struct{})}
	r.engine = e
	var relOnce sync.Once
	release := func() { relOnce.Do(func() { close(e.release) }) }
	defer release()
	m.handleVibeAIMsg(VibeAIRateMsg{Rating: 1, Index: 0})
	steer := m.handleVibeAIMsg(VibeAISubmitMsg{Text: "steer"})
	turnDone := make(chan struct{})
	go func() { steer(); close(turnDone) }()
	select {
	case <-e.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("Record never started")
	}
	nsSendNewStream(m, "fresh")
	done := make(chan struct{})
	go func() { press(m, "+"); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Update blocked behind Record")
	}
	release()
	select {
	case <-turnDone:
	case <-time.After(2 * time.Second):
		t.Fatal("the turn never finished after Record was released")
	}
	more := 0
	for _, rec := range e.recordList() {
		for _, o := range rec {
			if o.ID == "i.a" && o.Kind == "more" {
				more++
			}
		}
	}
	if more != 1 {
		t.Fatalf("the rating was recorded %d times, want exactly 1 (records=%v)", more, e.recordList())
	}
}

func settleLessCount(e *nsFakeEngine) int {
	n := 0
	for _, rec := range e.recordList() {
		for _, o := range rec {
			if o.ID == "i.a" && o.Kind == "less" {
				n++
			}
		}
	}
	return n
}

// settleLessPending counts the less rating for A whether the old engine
// already recorded it (adoption close) or it still waits in pending for
// the next turn (refused swap keeps the session).
func settleLessPending(m *Model, e *nsFakeEngine) int {
	n := settleLessCount(e)
	for _, o := range m.vibeAI.pending {
		if o.ID == "i.a" && o.Kind == "less" {
			n++
		}
	}
	return n
}

// R3/F7+F19: the minus timer fires before adoption. The rating lands on A;
// the skip is bound to the swap like `n`: dropped when the swap lands,
// executed once when it is refused.
func TestNewStreamSettleMinus(t *testing.T) {
	for _, refuse := range []bool{false, true} {
		m, f := nsQueueModel(t, "A", "B", "C")
		if refuse {
			f.setErr = errors.New("refused")
		}
		m.vibeAI.feed.land(nsTracks("i.a", "i.b", "i.c"))
		m.Update(playerStateMsg(player.State{Playing: true, Track: &m.queueTracks[0], QueuePos: 1}))
		e := &nsFakeEngine{}
		m.vibeAI.engine = e
		nsSendNewStream(m, "fresh")
		leaf := fifoLeaf(t, nsGatherHandle(m, vibeAIDoneMsg{tracks: nsTracks("x", "y", "z")}))
		musicStep(m, 0.2)
		nsFeed(t, m, press(m, "-"))
		musicStep(m, 0.5)
		nsFeed(t, m, m.vibeAIP.m.flush())
		fifoFeedMsg(t, m, leaf())
		if got := settleLessPending(m, e); got != 1 {
			t.Fatalf("refuse=%v: A was rated less %d times, want 1 (records=%v pending=%v)", refuse, got, e.recordList(), m.vibeAI.pending)
		}
		if refuse {
			if got := liveTitles(f.Queue()); got != "A,B,C" {
				t.Fatalf("refused swap: player queue=%s, want A,B,C", got)
			}
			if f.nextCalls != 1 {
				t.Fatalf("refused swap: skips=%d, want the one minus skip", f.nextCalls)
			}
		} else {
			if got := liveTitles(f.Queue()); got != "X,Y,Z" {
				t.Fatalf("landed swap: player queue=%s, want X,Y,Z", got)
			}
			if f.nextCalls != 0 {
				t.Fatalf("landed swap: skips=%d, want 0 (the minus skip must not skip X)", f.nextCalls)
			}
		}
	}
}

// R3: the minus timer is still outstanding at adoption. Takeover settles
// the rating against A; nothing later reaches the new session.
func TestNewStreamSettleLateMinus(t *testing.T) {
	for _, presses := range []int{1, 2} {
		m, f := nsQueueModel(t, "A", "B", "C")
		m.vibeAI.feed.land(nsTracks("i.a", "i.b", "i.c"))
		m.Update(playerStateMsg(player.State{Playing: true, Track: &m.queueTracks[0], QueuePos: 1}))
		e := &nsFakeEngine{}
		m.vibeAI.engine = e
		nsSendNewStream(m, "fresh")
		leaf := fifoLeaf(t, nsGatherHandle(m, vibeAIDoneMsg{tracks: nsTracks("x", "y", "z")}))
		musicStep(m, 0.2)
		for range presses {
			press(m, "-")
		}
		fifoFeedMsg(t, m, leaf())
		nsPlayRow(t, m, 0)
		musicStep(m, 0.5)
		nsFeed(t, m, m.vibeAIP.m.flush())
		if got := settleLessCount(e); got != 1 {
			t.Fatalf("%d minus presses: A was rated less %d times, want 1 (records=%v)", presses, got, e.recordList())
		}
		if got := liveTitles(f.Queue()); got != "X,Y,Z" {
			t.Fatalf("%d minus presses: player queue=%s, want X,Y,Z unskipped", presses, got)
		}
		if f.nextCalls != 0 {
			t.Fatalf("%d minus presses: skips=%d, want 0", presses, f.nextCalls)
		}
		for _, o := range m.vibeAI.pending {
			t.Fatalf("%d minus presses: the new session holds a late outcome %+v", presses, o)
		}
	}
}

// R4/F14: a manual set enqueued while a gather was running owns playback
// when the gather fails internally; the old staged portion must not land
// behind it.
func TestNewStreamSettleManualAfterFailure(t *testing.T) {
	m, f := nsQueueModel(t, "A", "B", "C")
	m.vibeAI.stream = true
	m.vibeAI.staged = &vibeAIStaged{tracks: nsTracks("old1", "old2"), refill: true}
	nsSendNewStream(m, "fresh")
	manual := m.musicPlayTracks(liveTracks("Manual"), nil)
	nsFeed(t, m, nsGatherHandle(m, vibeAIDoneMsg{err: errors.New("timeout")}))
	fifoFeedMsg(t, m, manual())
	if got := liveTitles(f.Queue()); got != "Manual" {
		t.Fatalf("player queue=%s, want Manual alone", got)
	}
	if got := liveTitles(m.queueTracks); got != "Manual" {
		t.Fatalf("host queue=%s, want Manual alone", got)
	}
	if m.musicLast == nil {
		t.Fatal("the confirmed manual replacement lost its ownership")
	}
	if m.vibeAI.staged != nil {
		t.Fatalf("the old staged portion survived the manual confirmation: %+v", m.vibeAI.staged)
	}
}

// R4/F14: a manual set enqueued before the queued steer executes owns
// playback when the steer turn internally changed the session.
func TestNewStreamSettleSteerManual(t *testing.T) {
	m, f := nsQueueModel(t, "A", "B", "C")
	m.vibeAI.stream = true
	m.vibeAI.engine = &nsFakeEngine{tracks: nsTracks("o1")}
	nsSendNewStream(m, "first")
	press(m, "/")
	for _, r := range "darker" {
		press(m, string(r))
	}
	nsFeed(t, m, press(m, "enter"))
	manual := m.musicPlayTracks(liveTracks("Manual"), nil)
	steer := fifoLeaf(t, nsGatherHandle(m, vibeAIDoneMsg{tracks: nsTracks("x", "y", "z")}))
	steer()
	m.Update(<-m.vibeAI.events)
	_, next := m.Update(manual())
	if got := liveTitles(f.Queue()); got != "Manual" {
		t.Fatalf("player queue=%s, want Manual alone after confirmation", got)
	}
	if m.vibeAI.gather != nil {
		t.Fatal("the gathering survived the manual confirmation")
	}
	if m.vibeAI.staged != nil {
		t.Fatalf("the steered portion survived the manual confirmation: %+v", m.vibeAI.staged)
	}
	nsFeed(t, m, next)
	if got := liveTitles(f.Queue()); got != "Manual" {
		t.Fatalf("after draining, player queue=%s, want Manual alone", got)
	}
}

// R4/F14: a held new-stream request made after a manual set was enqueued
// survives that manual set's confirmation.
func TestNewStreamSettleManualAfterAdopt(t *testing.T) {
	m, _ := nsQueueModel(t, "A", "B", "C")
	nsSendNewStream(m, "first")
	landed := fifoLeaf(t, nsGatherHandle(m, vibeAIDoneMsg{tracks: nsTracks("x", "y", "z")}))()
	m.musicPlayTracks(liveTracks("Manual"), nil)
	nsSendNewStream(m, "second")
	_, cmd := m.Update(landed)
	if m.vibeAI.gather == nil {
		t.Fatal("the held second request never started gathering")
	}
	b := cmd().(tea.BatchMsg)
	if len(b) < 2 {
		t.Fatalf("adopt command batch has %d leaves, want the manual queue leaf", len(b))
	}
	next := b[1]()
	if _, ok := next.(queueDoneMsg); !ok {
		t.Fatalf("manual leaf = %T, want queueDoneMsg", next)
	}
	m.Update(next)
	if m.vibeAI.gather == nil {
		t.Fatal("the manual confirmation cancelled the newer held request")
	}
	if got := m.vibeAI.gather.reqText; got != "second" {
		t.Fatalf("surviving gathering is %q, want the second request", got)
	}
}

// R5/F13: rolling back a held first pick restores the prior pending queue,
// host queue and playback state, with or without a prior queue.
func TestNewStreamSettleRollback(t *testing.T) {
	for _, prior := range []bool{false, true} {
		m := newModel(nil)
		m.stateCh = nil
		m.vibeAI.stream = false
		want := ""
		if prior {
			m.setQueue(liveTracks("Before", "Prior"))
			want = "Before,Prior"
		}
		vibeAITypeText(m, "first")
		r := m.vibeAI
		fifoPick(t, m, r.gen, "a1")
		if got := liveTitles(m.queueTracks); got != "A1" {
			t.Fatalf("prior=%v: host after pick=%s, want the held A1", prior, got)
		}
		m.handleVibeAIMsg(vibeAIDoneMsg{gen: r.gen, err: errors.New("fail")})
		if got := liveTitles(m.queueTracks); got != want {
			t.Fatalf("prior=%v: host after failure=%s, want %q", prior, got, want)
		}
		if prior {
			if m.playerState.Track == nil || m.playerState.Track.Title != "Before" {
				t.Fatalf("prior: playback state=%+v, want Before restored", m.playerState.Track)
			}
		} else if m.playerState.Track != nil {
			t.Fatalf("prior=false: playback state=%+v is the failed ghost pick", m.playerState.Track)
		}
		var wantIDs []string
		if prior {
			wantIDs = liveIDs(liveTracks("Before", "Prior"))
		}
		if strings.Join(r.pendingIDs, ",") != strings.Join(wantIDs, ",") {
			t.Fatalf("prior=%v: pending=%v, want %v", prior, r.pendingIDs, wantIDs)
		}
		f := newQueueEditorFake(nil)
		m.player = f
		nsFeed(t, m, m.vibeAIFlushPending())
		if got := liveTitles(f.Queue()); got != want {
			t.Fatalf("prior=%v: flushed player queue=%s, want %q", prior, got, want)
		}
	}
}

// R5: an intervening manual set owns the pending queue even when it carries
// the same track ID as the rolled-back pick.
func TestNewStreamSettleRollbackKeepsInterveningManual(t *testing.T) {
	m := newModel(nil)
	m.stateCh = nil
	m.vibeAI.stream = false
	vibeAITypeText(m, "first")
	r := m.vibeAI
	fifoPick(t, m, r.gen, "a1")
	manual := provider.Track{ID: "a1", CatalogID: "a1", Title: "ManualSame", Artist: "Artist a1"}
	nsFeed(t, m, m.musicPlayTracks([]provider.Track{manual}, nil))
	m.handleVibeAIMsg(vibeAIDoneMsg{gen: r.gen, err: errors.New("fail")})
	if got := liveTitles(m.queueTracks); got != "ManualSame" {
		t.Fatalf("host queue=%s, want the intervening manual set kept", got)
	}
	if m.musicLast == nil {
		t.Fatal("the intervening manual ownership was rolled back")
	}
	if strings.Join(r.pendingIDs, ",") != "a1" {
		t.Fatalf("pending=%v, want the manual set's a1", r.pendingIDs)
	}
}

// R6/F13: a jump chosen before the player was ready still plays after the
// delayed flush, composed with the held pick's confirmation.
func TestNewStreamSettleJump(t *testing.T) {
	m, f := fifoDelayedIntroModel(t)
	fifoPick(t, m, m.vibeAI.gen, "a1")
	m.handleVibeAIMsg(vibeAIDoneMsg{gen: m.vibeAI.gen, tracks: nsTracks("a1", "b1", "c1")})
	musicStep(m, 40)
	m.syncStageNow()
	if m.vibeAIP.m.st.Phase() != stage.PhPlay {
		t.Fatalf("precondition: phase=%v, want PhPlay", m.vibeAIP.m.st.Phase())
	}
	livePress(t, m, "down")
	livePress(t, m, "enter")
	if m.playerState.Track == nil || m.playerState.Track.Title != "B1" {
		t.Fatalf("precondition: selected=%+v, want B1 before ready", m.playerState.Track)
	}
	m.player = f
	nsFeed(t, m, m.vibeAIFlushPending())
	if got := liveTitles(f.Queue()); got != "A1,B1,C1" {
		t.Fatalf("player queue=%s, want A1,B1,C1", got)
	}
	if f.curIdx != 1 {
		t.Fatalf("player row=%d, want B1 (1) still playing after the flush", f.curIdx)
	}
	if m.playerState.Track == nil || m.playerState.Track.Title != "B1" {
		t.Fatalf("host playing=%+v, want B1", m.playerState.Track)
	}
	if !m.vibeAI.playedPick {
		t.Fatal("the held pick never confirmed through the composed flush")
	}
}

// R7/F17: an old append finishes after the steered portion is ready and
// the swap is refused; the steered portion stays staged behind it.
func TestNewStreamSettleHandoffSteer(t *testing.T) {
	m, f := nsQueueModel(t, "A")
	f.setErr = errors.New("refused")
	r := m.vibeAI
	r.stream = true
	r.engine = &nsFakeEngine{tracks: nsTracks("steer1", "steer2")}
	r.staged = &vibeAIStaged{tracks: nsTracks("old1", "old2"), refill: true}
	appendOld := m.vibeAIHandoff(m.playerState)
	nsSendNewStream(m, "fresh")
	press(m, "/")
	for _, ch := range "darker" {
		press(m, string(ch))
	}
	nsFeed(t, m, press(m, "enter"))
	steer := fifoLeaf(t, nsGatherHandle(m, vibeAIDoneMsg{tracks: nsTracks("x", "y", "z")}))
	steer()
	m.Update(<-r.events)
	stagedIDs := func() string {
		if r.staged == nil {
			return "<nil>"
		}
		ids := make([]string, len(r.staged.tracks))
		for i, tr := range r.staged.tracks {
			ids[i] = tr.ID
		}
		return strings.Join(ids, ",")
	}
	if got := stagedIDs(); got != "steer1,steer2" {
		t.Fatalf("after the steer, staged=%s, want the steered portion kept independently", got)
	}
	_, cmd := m.Update(appendOld())
	if got := stagedIDs(); got != "steer1,steer2" {
		t.Fatalf("after the old append landed, staged=%s, want the steered portion untouched", got)
	}
	if got := liveTitles(f.Queue()); got != "A,OLD1,OLD2" {
		t.Fatalf("player queue=%s, want A,OLD1,OLD2", got)
	}
	nsFeed(t, m, cmd)
	if got := liveTitles(f.Queue()); got != "A,OLD1,OLD2" {
		t.Fatalf("after the refused swap drained, player queue=%s, want the old append only (the steer waits its turn)", got)
	}
	if got := stagedIDs(); got != "steer1,steer2" {
		t.Fatalf("after the refusal, staged=%s, want the steered portion kept", got)
	}
	last := m.queueTracks[2]
	_, playCmd := m.Update(playerStateMsg(player.State{Track: &last, QueuePos: 3, Playing: true}))
	nsFeed(t, m, playCmd)
	if got := liveTitles(f.Queue()); got != "A,OLD1,OLD2,STEER1,STEER2" {
		t.Fatalf("at the queue end, player queue=%s, want the steered portion behind the old append", got)
	}
}

// R3 via the action list: selecting "less like this" with ctrl+k + Enter
// arms the same minus timer as the raw key; a swap landing before the
// timer fires settles the rating against A, never against X.
func TestNewStreamSettleEdgeLateMinusViaActList(t *testing.T) {
	m, f := nsQueueModel(t, "A", "B", "C")
	m.vibeAI.feed.land(nsTracks("i.a", "i.b", "i.c"))
	m.Update(playerStateMsg(player.State{Playing: true, Track: &m.queueTracks[0], QueuePos: 1}))
	e := &nsFakeEngine{}
	m.vibeAI.engine = e
	nsSendNewStream(m, "fresh")
	leaf := fifoLeaf(t, nsGatherHandle(m, vibeAIDoneMsg{tracks: nsTracks("x", "y", "z")}))
	musicStep(m, 0.2)
	press(m, "ctrl+k")
	for range 9 { // space,n,p,right,left,/,r,m,+ then "-"
		press(m, "down")
	}
	press(m, "enter")
	if armed, _ := m.vibeAIP.m.st.MinusArmed(); !armed {
		t.Fatal("precondition: the action-list minus did not arm the gesture timer")
	}
	fifoFeedMsg(t, m, leaf())
	nsPlayRow(t, m, 0)
	musicStep(m, 0.5)
	nsFeed(t, m, m.vibeAIP.m.flush())
	if got := settleLessCount(e); got != 1 {
		t.Fatalf("A was rated less %d times, want 1 (records=%v)", got, e.recordList())
	}
	if got := liveTitles(f.Queue()); got != "X,Y,Z" {
		t.Fatalf("player queue=%s, want X,Y,Z unskipped", got)
	}
	if f.nextCalls != 0 {
		t.Fatalf("skips=%d, want 0", f.nextCalls)
	}
	for _, o := range m.vibeAI.pending {
		t.Fatalf("the new session holds a late outcome %+v", o)
	}
}

// R4 manual vs manual: X and Y enqueued behind a gathering, X lands and
// Y is refused; X persists and the gather cannot replace it afterwards.
func TestNewStreamSettleEdgeManualXYPersists(t *testing.T) {
	m, f := nsQueueModel(t, "A", "B", "C")
	g := nsSendNewStream(m, "fresh")
	xLeaf := m.musicPlayTracks(liveTracks("X"), nil)
	m.musicPlayTracks(liveTracks("Y"), nil)
	xMsg := xLeaf()
	f.setErr = errors.New("refused")
	_, cmd := m.Update(xMsg)
	nsFeed(t, m, cmd)
	if got := liveTitles(f.Queue()); got != "X" {
		t.Fatalf("player queue=%s, want X alone (Y refused)", got)
	}
	if got := liveTitles(m.queueTracks); got != "X" {
		t.Fatalf("host queue=%s, want X alone", got)
	}
	if m.musicLast == nil {
		t.Fatal("X lost its manual ownership")
	}
	if m.vibeAI.gather != nil {
		t.Fatal("the gathering survived X's confirmation")
	}
	m.handleVibeAIMsg(vibeAIDoneMsg{run: g, gen: g.gen, tracks: nsTracks("x", "y", "z")})
	if got := liveTitles(f.Queue()); got != "X" {
		t.Fatalf("after the late gather portion, player queue=%s, want X alone", got)
	}
	if got := liveTitles(m.queueTracks); got != "X" {
		t.Fatalf("after the late gather portion, host queue=%s, want X alone", got)
	}
}

// R10/F15: cancelling a refill for a new stream must not leave its
// picking line behind after the gathering stops.
func TestNewStreamSettleHiddenLine(t *testing.T) {
	m, _ := nsQueueModel(t, "A", "B", "C")
	m.vibeAI.stream = true
	nsPlayRow(t, m, 1)
	if !m.vibeAI.refill {
		t.Fatal("precondition: no refill in flight")
	}
	nsSendNewStream(m, "fresh")
	nsPlayRow(t, m, 0)
	nsFeed(t, m, m.handleVibeAIMsg(VibeAIStopGatherMsg{}))
	if m.vibeAI.busy {
		t.Fatal("a turn is still busy after the stop")
	}
	frame := musicFrame(m, 4)
	if strings.Contains(frame, "picking the next") {
		t.Fatalf("the cancelled refill still shows its picking line:\n%s", frame)
	}
	if strings.Contains(frame, "gathering a new stream") {
		t.Fatalf("the stopped gathering still shows:\n%s", frame)
	}
}
