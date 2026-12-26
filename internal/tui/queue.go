package tui

import (
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/oglenyaboss/aux-player/internal/player"
	"github.com/oglenyaboss/aux-player/internal/provider"
	"github.com/oglenyaboss/aux-player/internal/stage"
)

var errQueueNoEditor = errors.New("player cannot edit its queue")

type queueOpKind int

const (
	queueSet queueOpKind = iota
	queueAppend
	queueInsertNext
	queueRemoveAt
	queuePlayAt
	queueNext
	queuePrev
	queueSkip
)

var errQueueSuperseded = errors.New("queue op superseded")

// swapToken arbitrates a gathering swap set between Update and the command
// goroutine that runs it: revocable until that goroutine CASes it to
// started just before it calls the player, irreversible from then on.
type swapToken struct{ state atomic.Int32 }

const (
	swapPending int32 = iota
	swapRevoked
	swapStarted
	swapSucceeded
	swapFailed
)

func (t *swapToken) revoke() bool { return t.state.CompareAndSwap(swapPending, swapRevoked) }

func (t *swapToken) start() bool { return t.state.CompareAndSwap(swapPending, swapStarted) }

// revokeOrStarted makes the one revocation attempt: winning it means the
// swap never reached the player; losing it to a started token means the
// player call is already irreversible. A decided token is neither.
func (t *swapToken) revokeOrStarted() bool {
	if t.revoke() {
		return false
	}
	return t.state.Load() == swapStarted
}

func (t *swapToken) finish(ok bool) {
	to := swapFailed
	if ok {
		to = swapSucceeded
	}
	t.state.CompareAndSwap(swapStarted, to)
}

// pendingConfirm is a set held separately from the pending queue until
// the delayed player flush lands it. For a held pick, the prior snapshots
// are the pending queue, host queue, playback state and ownership before
// the pick applied, restored when the pick is dropped so no ghost music
// flushes later. The set owns them while its playGen is still the latest.
type pendingConfirm struct {
	op                 queueOp
	priorIDs           []string
	priorTracks        []provider.Track
	priorQueue         []provider.Track
	priorQueueIDs      []string
	priorState         player.State
	priorMusicLast     *musicSelection
	priorStreamForID   string
	priorStreamForPos  int
	priorQGen          int
	priorQueueSetGen   int
	priorStateGenFloor uint64
}

// queueOp is one queue mutation in the host FIFO. The player runs one op at
// a time; the host copy changes only when its result lands in Update. done
// runs on that same confirmation, fail on a refusal, when the prior queue
// and selection stay as they were.
type queueOp struct {
	kind    queueOpKind
	tracks  []provider.Track
	idx     int
	id      string
	done    func() tea.Cmd
	fail    func()
	failCmd func(error) tea.Cmd // refusal hook that may answer with a command
	// stageCards are the screen cards for a set (the whole queue) or an
	// append (the landed tracks), carrying shared album artwork.
	stageCards []stage.Track
	// player is captured at enqueue, so the command goroutine never reads
	// the model.
	player player.Player
	// qgen is the structural version an index op was aimed at; a mismatch at
	// dispatch means an earlier edit moved the rows.
	qgen int
	// vibeGen binds an agent append to its session; setGen binds the rest of
	// a portion to the success of the set that started it (its playGen).
	vibeGen    int
	gatherRun  *vibeAIRun // a new-stream swap: only while that run still gathers
	swap       *swapToken // the swap set's revocable-before-start token
	swapBound  *swapToken // a transport aimed at pre-swap audio: dropped once the swap succeeds
	ownerRun   *vibeAIRun // the run an agent append belongs to; a swap-out drops it
	hold       bool       // with no player, the confirmation waits for the pending flush
	replay     bool       // startup replay of an already published queue, not a new queue identity
	sessGen    int        // agent session an append belongs to; steering within it keeps the append
	setGen     int
	playGen    int
	playGenRef *int
	dropCmd    func() tea.Cmd
	// drop runs when the op is discarded before dispatch (superseded).
	drop func()
	// skip is the advance callback for a restricted-track auto-skip.
	skip func() error
	// insertIdx is where an insert landed when the player reported it
	// (InsertNextAt); -1 means the host infers it from the confirmed order.
	insertIdx int
}

type queueDoneMsg struct {
	op  queueOp
	err error
}

func queueIDsOf(tracks []provider.Track) []string {
	ids := make([]string, len(tracks))
	for i, t := range tracks {
		ids[i] = PlaybackID(t)
	}
	return ids
}

// enqueueQueueOp puts op behind the one running queue mutation and starts
// it when the worker is free. Without a player the op lands on the pending
// queue the delayed engine flush hands over whole.
func (m *Model) enqueueQueueOp(op queueOp) tea.Cmd {
	if op.kind == queueSet {
		m.musicPlayGen++
		op.playGen = m.musicPlayGen
	}
	if op.kind == queueRemoveAt || op.kind == queuePlayAt {
		op.qgen = m.qGen
	}
	if op.kind == queueNext || op.kind == queuePrev || op.kind == queueSkip {
		m.seek.reset() // a requested skip invalidates seeks aimed at the track being left
		m.awaitingState = true
	}
	if m.player == nil {
		if op.hold && op.gatherRun != nil {
			cp := op
			m.pendingGather = &pendingConfirm{op: cp}
			return nil
		}
		if op.hold {
			cp := op
			slot := &pendingConfirm{op: cp,
				priorIDs:           append([]string(nil), m.vibeAI.pendingIDs...),
				priorTracks:        append([]provider.Track(nil), m.vibeAI.pendingTracks...),
				priorQueue:         append([]provider.Track(nil), m.queueTracks...),
				priorQueueIDs:      append([]string(nil), m.queueIDs...),
				priorState:         m.playerState,
				priorMusicLast:     m.musicLast,
				priorStreamForID:   m.vibeAI.streamForID,
				priorStreamForPos:  m.vibeAI.streamForPos,
				priorQGen:          m.qGen,
				priorQueueSetGen:   m.queueSetGen,
				priorStateGenFloor: m.stateGenFloor,
			}
			m.applyQueueOp(op)
			m.pendingPick = slot
			return nil
		}
		m.applyQueueOp(op)
		if op.done != nil {
			return op.done()
		}
		return nil
	}
	op.player = m.player
	m.qOps = append(m.qOps, op)
	return m.pumpQueue()
}

// enqueueQueueOpFront puts op at the head of the FIFO: the delayed flush's
// replayed jump belongs to the set that just landed, ahead of transport
// pressed while that set was in flight.
func (m *Model) enqueueQueueOpFront(op queueOp) tea.Cmd {
	if op.kind == queueRemoveAt || op.kind == queuePlayAt {
		op.qgen = m.qGen
	}
	op.player = m.player
	m.qOps = append([]queueOp{op}, m.qOps...)
	return m.pumpQueue()
}

func (m *Model) pumpQueue() tea.Cmd {
	if m.qActive || len(m.qOps) == 0 {
		return nil
	}
	op := m.qOps[0]
	m.qOps = m.qOps[1:]
	m.qActive = true
	m.qKind = op.kind
	if msg, drop := m.queueOpRefusal(op); drop {
		return func() tea.Msg { return msg }
	}
	p := op.player
	return func() tea.Msg { return runQueueOp(p, op) }
}

// queueOpRefusal decides at dispatch, on the host goroutine, whether op may
// still run: index ops aimed at a since-changed queue are refused with
// ErrQueueChanged before the player sees them, and agent appends whose
// session or governing set died are dropped silently.
func (m *Model) queueOpRefusal(op queueOp) (queueDoneMsg, bool) {
	if op.kind == queueRemoveAt || op.kind == queuePlayAt {
		stale := op.qgen != m.qGen || op.idx < 0 || op.idx >= len(m.queueTracks) ||
			PlaybackID(m.queueTracks[op.idx]) != op.id || op.idx <= m.currentQueueIndex(m.playerState)
		if stale {
			return queueDoneMsg{op: op, err: player.ErrQueueChanged}, true
		}
	}
	if op.gatherRun != nil && m.vibeAI.gather != op.gatherRun {
		return queueDoneMsg{op: op, err: errQueueSuperseded}, true
	}
	if op.swap != nil && op.swap.state.Load() == swapRevoked {
		return queueDoneMsg{op: op, err: errQueueSuperseded}, true
	}
	if op.swapBound != nil && op.swapBound.state.Load() == swapSucceeded {
		return queueDoneMsg{op: op, err: errQueueSuperseded}, true
	}
	if op.ownerRun != nil && m.vibeAI != op.ownerRun {
		return queueDoneMsg{op: op, err: errQueueSuperseded}, true
	}
	if op.vibeGen != 0 && op.vibeGen != m.vibeAI.gen {
		return queueDoneMsg{op: op, err: errQueueSuperseded}, true
	}
	if op.sessGen != 0 && op.sessGen != m.vibeAI.session {
		return queueDoneMsg{op: op, err: errQueueSuperseded}, true
	}
	if op.setGen != 0 && m.qFailedSetGen != 0 && op.setGen <= m.qFailedSetGen {
		return queueDoneMsg{op: op, err: errQueueSuperseded}, true
	}
	return queueDoneMsg{}, false
}

func runQueueOp(p player.Player, op queueOp) queueDoneMsg {
	if p == nil {
		return queueDoneMsg{op: op, err: errQueueNoEditor}
	}
	if op.swap != nil && !op.swap.start() {
		return queueDoneMsg{op: op, err: errQueueSuperseded}
	}
	var err error
	switch op.kind {
	case queueSet:
		err = setPlayerQueue(p, op.tracks, queueIDsOf(op.tracks))
	case queueAppend:
		err = appendPlayerQueue(p, op.tracks, queueIDsOf(op.tracks))
	case queueInsertNext, queueRemoveAt, queuePlayAt:
		ed, ok := p.(player.QueueEditor)
		if !ok {
			return queueDoneMsg{op: op, err: errQueueNoEditor}
		}
		switch op.kind {
		case queueInsertNext:
			op.insertIdx = -1
			if at, ok := p.(interface {
				InsertNextAt([]provider.Track) (int, error)
			}); ok {
				var idx int
				idx, err = at.InsertNextAt(op.tracks)
				op.insertIdx = idx
			} else {
				err = ed.InsertNext(op.tracks)
			}
		case queueRemoveAt:
			err = ed.RemoveAt(op.idx, op.id)
		case queuePlayAt:
			err = ed.PlayAt(op.idx, op.id)
		}
	case queueNext:
		err = p.Next()
	case queuePrev:
		err = p.Previous()
	case queueSkip:
		if op.skip != nil {
			err = op.skip()
		} else {
			err = p.Next()
		}
	}
	return queueDoneMsg{op: op, err: err}
}

// handleQueueDone lands one finished mutation: on confirmation the host
// copy changes, the stage gets the full list and the worker starts the
// next op; on refusal nothing of the prior queue or selection moves, and
// the next op still starts.
func (m *Model) handleQueueDone(msg queueDoneMsg) tea.Cmd {
	if !m.qActive {
		m.appendLog("[queue] stale result dropped")
		return nil
	}
	m.qActive = false
	var extra []tea.Cmd
	switch {
	case errors.Is(msg.err, errQueueSuperseded):
		if msg.op.swap != nil {
			msg.op.swap.revoke()
		}
		if msg.op.kind == queueNext || msg.op.kind == queuePrev || msg.op.kind == queueSkip {
			m.awaitingState = false
			extra = append(extra, m.vibeAIHandoff(m.playerState), m.vibeAIStreamTick(m.playerState))
		}
		if msg.op.drop != nil {
			msg.op.drop()
		}
		if msg.op.dropCmd != nil {
			if cmd := msg.op.dropCmd(); cmd != nil {
				extra = append(extra, cmd)
			}
		}
	case msg.err != nil:
		if msg.op.swap != nil {
			msg.op.swap.finish(false)
		}
		if msg.op.kind == queueSet && msg.op.playGen != 0 {
			m.qFailedSetGen = msg.op.playGen
		}
		if msg.op.kind == queueNext || msg.op.kind == queuePrev || msg.op.kind == queueSkip {
			m.playerState.Loading = false // the optimistic loading mark of a refused skip
			m.awaitingState = false
		}
		if msg.op.fail != nil {
			msg.op.fail()
		}
		if msg.op.failCmd != nil {
			if cmd := msg.op.failCmd(msg.err); cmd != nil {
				extra = append(extra, cmd)
			}
		}
		m.queueError(msg.err)
		if msg.op.kind != queueAppend {
			// Held snapshots reconcile against the queue that stayed, and a
			// refused edit may strand a staged refill at the end of it, so
			// the handoff rechecks now. A refused append itself is not
			// retried here.
			extra = append(extra, m.replayPendingStates()...)
			extra = append(extra, m.vibeAIHandoff(m.playerState), m.vibeAIStreamTick(m.playerState))
		}
		if msg.op.kind == queueAppend && len(m.qOps) == 0 {
			m.pendingStates = nil
		}
	default:
		if msg.op.swap != nil {
			msg.op.swap.finish(true)
		}
		oldStage := m.vibeAIP.m.st.QueueTracks()
		if len(oldStage) == 0 {
			oldStage = m.vibeAIP.m.st.PortionTracks()
		}
		preCursor := m.vibeAIP.m.st.QueueCursor()
		preCur := m.currentQueueIndex(m.playerState)
		oldIDs := queueIDsOf(m.queueTracks)
		m.applyQueueOp(msg.op)
		if msg.op.kind == queueNext || msg.op.kind == queuePrev || msg.op.kind == queueSkip {
			m.seek.reset() // a confirmed skip invalidates seeks aimed at the old track
		}
		boundary := -1
		if msg.op.kind == queueInsertNext {
			boundary = m.resolveInsertBoundary(msg.op, oldIDs)
			m.lastInsertAt = boundary
			m.adoptAuthoritativeState(msg.op)
		} else {
			m.lastInsertAt = -1
		}
		m.syncStageQueueCards(m.syncedCards(msg.op, oldStage, boundary))
		m.adjustCursorAfterOp(msg.op, preCursor, preCur, boundary)
		if msg.op.done != nil {
			if cmd := msg.op.done(); cmd != nil {
				extra = append(extra, cmd)
			}
		}
		extra = append(extra, m.replayPendingStates()...)
		extra = append(extra, m.vibeAIHandoff(m.playerState), m.vibeAIStreamTick(m.playerState))
	}
	if cmd := m.pumpQueue(); cmd != nil {
		extra = append(extra, cmd)
	}
	return tea.Batch(extra...)
}

// clearPendingGather forgets the held gather confirmation for run; the
// pending queue was never touched by the hold, so nothing restores.
func (m *Model) clearPendingGather(run *vibeAIRun) {
	if m.pendingGather != nil && m.pendingGather.op.gatherRun == run {
		m.pendingGather = nil
	}
}

// clearPendingPick forgets the held first-pick confirmation and rolls
// the pending queue, host queue, playback state and ownership back to
// what they held before the pick applied, so neither the pick nor a tail
// appended behind it flushes as ghost music. The rollback runs only
// while the pick's set is still the latest set: an intervening set owns
// the queue even when it carries the same track IDs.
func (m *Model) clearPendingPick() {
	slot := m.pendingPick
	if slot == nil {
		return
	}
	m.pendingPick = nil
	if slot.op.playGen == 0 || slot.op.playGen != m.musicPlayGen {
		return
	}
	m.vibeAI.pendingIDs = append([]string(nil), slot.priorIDs...)
	m.vibeAI.pendingTracks = append([]provider.Track(nil), slot.priorTracks...)
	m.queueTracks = append([]provider.Track(nil), slot.priorQueue...)
	m.queueIDs = append([]string(nil), slot.priorQueueIDs...)
	m.playerState = slot.priorState
	m.musicLast = slot.priorMusicLast
	m.vibeAI.streamForID, m.vibeAI.streamForPos = slot.priorStreamForID, slot.priorStreamForPos
	m.qGen = slot.priorQGen
	m.queueSetGen = slot.priorQueueSetGen
	m.stateGenFloor = slot.priorStateGenFloor
}

// pendingSwapToken is the token of a gather swap whose set has not landed
// yet, or nil when no swap is in flight.
func (m *Model) pendingSwapToken() *swapToken {
	g := m.vibeAI.gather
	if g == nil || g.swapToken == nil {
		return nil
	}
	switch g.swapToken.state.Load() {
	case swapPending, swapStarted:
		return g.swapToken
	}
	return nil
}

func (m *Model) queueHasSet() bool {
	if m.qActive && m.qKind == queueSet {
		return true
	}
	for _, op := range m.qOps {
		if op.kind == queueSet {
			return true
		}
	}
	return false
}

func (m *Model) queueError(err error) {
	switch {
	case errors.Is(err, errQueueNoEditor):
		m.queueToast(stage.Tr("этот аудиодвижок не может править очередь", "this audio engine cannot edit the queue"))
	case errors.Is(err, player.ErrQueueChanged):
		m.queueToast(stage.Tr("очередь уже уехала", "the queue has moved on"))
	case errors.Is(err, player.ErrQueueCommitted):
		m.queueToast(stage.Tr("уже сводится, n пропускает", "already mixing in, n skips it"))
	default:
		m.appendLog("[queue] " + err.Error())
		m.errMsg = err.Error()
		m.errExpiry = time.Now().Add(3 * time.Second)
		if m.vibeAIP.m.st.MusicOpen() {
			m.vibeAIP.m.st.MusicNotice(err.Error())
		}
	}
}

func (m *Model) queueToast(text string) {
	m.appendLog("[queue] " + text)
	m.vibeAIP.m.st.Toast(text)
	if m.vibeAIP.m.st.MusicOpen() {
		m.vibeAIP.m.st.MusicNotice(text)
	}
}

// applyQueueOp changes the host copy for a player-confirmed op. Before the
// engine arrives the same changes land on the pending queue instead.
func (m *Model) applyQueueOp(op queueOp) {
	noPlayer := m.player == nil
	switch op.kind {
	case queueSet:
		if m.playerState.Generation > m.stateGenFloor {
			m.stateGenFloor = m.playerState.Generation
		}
		m.qGen++
		if !op.replay {
			m.queueSetGen++
		}
		m.queueTracks = append([]provider.Track(nil), op.tracks...)
		m.queueIDs = queueIDsOf(op.tracks)
		if noPlayer {
			m.vibeAI.pendingIDs = append([]string(nil), m.queueIDs...)
			m.vibeAI.pendingTracks = append([]provider.Track(nil), op.tracks...)
		} else {
			m.vibeAI.pendingIDs, m.vibeAI.pendingTracks = nil, nil
		}
		if len(op.tracks) > 0 {
			first := op.tracks[0]
			m.playerState.Track = &first
			m.playerState.QueuePos = 1
		}
		m.seek.reset()
		m.playerState.Loading = true
		m.playerState.Playing = false
		m.playerState.Position = 0
		m.vibeAI.streamForID = ""
		m.vibeAI.streamForPos = 0
		m.musicLast = nil
	case queueAppend:
		m.qGen++
		m.queueTracks = append(m.queueTracks, op.tracks...)
		m.queueIDs = append(m.queueIDs, queueIDsOf(op.tracks)...)
		if noPlayer {
			m.vibeAI.pendingIDs = append(m.vibeAI.pendingIDs, queueIDsOf(op.tracks)...)
			m.vibeAI.pendingTracks = append(m.vibeAI.pendingTracks, op.tracks...)
		}
	case queueInsertNext:
		m.qGen++
		if q, ok := op.player.(interface{ Queue() []provider.Track }); ok && !noPlayer {
			if got := q.Queue(); len(got) > 0 {
				m.queueTracks = got
			} else {
				m.insertNextLocal(op.tracks)
			}
		} else {
			m.insertNextLocal(op.tracks)
		}
		m.queueIDs = queueIDsOf(m.queueTracks)
		if noPlayer {
			m.vibeAI.pendingTracks = append([]provider.Track(nil), m.queueTracks...)
			m.vibeAI.pendingIDs = append([]string(nil), m.queueIDs...)
		}
	case queueRemoveAt:
		if op.idx < 0 || op.idx >= len(m.queueTracks) || PlaybackID(m.queueTracks[op.idx]) != op.id {
			return
		}
		m.qGen++
		cur := m.currentQueueIndex(m.playerState)
		if op.idx < cur && m.vibeAI.streamForPos > 0 {
			m.vibeAI.streamForPos--
		}
		m.queueTracks = append(m.queueTracks[:op.idx], m.queueTracks[op.idx+1:]...)
		m.queueIDs = queueIDsOf(m.queueTracks)
		if noPlayer {
			m.vibeAI.pendingTracks = append([]provider.Track(nil), m.queueTracks...)
			m.vibeAI.pendingIDs = append([]string(nil), m.queueIDs...)
		}
	case queuePlayAt:
		if op.idx < 0 || op.idx >= len(m.queueTracks) || PlaybackID(m.queueTracks[op.idx]) != op.id {
			return
		}
		tr := m.queueTracks[op.idx]
		m.playerState.Track = &tr
		m.playerState.QueuePos = op.idx + 1
		m.playerState.Loading = true
		m.playerState.Position = 0
		m.seek.reset()
		m.vibeAI.streamForID = ""
		m.vibeAI.streamForPos = 0
	}
}

// insertNextLocal puts the tracks right after the playing row, or at the
// end when nothing in the queue plays.
func (m *Model) insertNextLocal(tracks []provider.Track) {
	at := m.currentQueueIndex(m.playerState)
	out := make([]provider.Track, 0, len(m.queueTracks)+len(tracks))
	out = append(out, m.queueTracks[:at+1]...)
	out = append(out, tracks...)
	m.queueTracks = append(out, m.queueTracks[at+1:]...)
}

// stateMatchesQueue reports whether a player snapshot can belong to the
// confirmed host queue. A snapshot naming a different track at its reported
// position (or a position past the queue end) comes from a queue the host
// has since replaced and must not drive outcomes, refills or the screen.
// Engines reporting QueuePos 0 carry no position to mismatch.
func (m *Model) stateMatchesQueue(s player.State) bool {
	if len(m.queueTracks) == 0 || s.QueuePos <= 0 {
		return true
	}
	if s.QueuePos > len(m.queueTracks) {
		return false
	}
	if s.Track == nil {
		return true
	}
	return PlaybackID(m.queueTracks[s.QueuePos-1]) == PlaybackID(*s.Track)
}

// currentQueueIndex is the playing row in the host queue: State.QueuePos
// when the engine reports one; a nonzero position is trusted as reported,
// with no ID fallback. Only engines that report 0 fall back to the last
// ID match.
func (m *Model) currentQueueIndex(s player.State) int {
	if s.QueuePos > 0 {
		if s.QueuePos <= len(m.queueTracks) {
			return s.QueuePos - 1
		}
		return -1
	}
	if s.Track == nil {
		return -1
	}
	pid := PlaybackID(*s.Track)
	for i := len(m.queueTracks) - 1; i >= 0; i-- {
		if PlaybackID(m.queueTracks[i]) == pid {
			return i
		}
	}
	return -1
}

// syncStageQueueCards gives the stage the host's full queue and playing row.
func (m *Model) syncStageQueueCards(cards []stage.Track) {
	if len(m.queueTracks) == 0 {
		return
	}
	idx := max(m.currentQueueIndex(m.playerState), 0)
	m.vibeAIP.m.st.SetQueue(cards, idx)
}

// syncedCards is the full card list for a landed op: the caller's cards for a
// set, the stage's old queue plus the caller's cards for an append, and a
// plain rebuild otherwise.
func (m *Model) syncedCards(op queueOp, oldStage []stage.Track, boundary int) []stage.Track {
	switch op.kind {
	case queueSet:
		if op.stageCards != nil {
			return op.stageCards
		}
	case queueAppend:
		if op.stageCards != nil && len(oldStage)+len(op.stageCards) == len(m.queueTracks) {
			return append(append([]stage.Track(nil), oldStage...), op.stageCards...)
		}
		if len(oldStage)+len(op.tracks) == len(m.queueTracks) {
			return append(append([]stage.Track(nil), oldStage...), m.musicStageTracks(op.tracks, nil)...)
		}
	case queueInsertNext:
		// Splice by actual index: the old rows keep their card metadata even
		// when an inserted duplicate would steal it by ID matching.
		if boundary >= 0 && len(oldStage)+len(op.tracks) == len(m.queueTracks) {
			ins := op.stageCards
			if len(ins) != len(op.tracks) {
				ins = m.musicStageTracks(op.tracks, nil)
			}
			out := make([]stage.Track, 0, len(m.queueTracks))
			out = append(out, oldStage[:boundary]...)
			out = append(out, ins...)
			out = append(out, oldStage[boundary:]...)
			return out
		}
	case queueRemoveAt:
		if op.idx >= 0 && op.idx < len(oldStage) && len(oldStage)-1 == len(m.queueTracks) {
			out := append([]stage.Track(nil), oldStage[:op.idx]...)
			return append(out, oldStage[op.idx+1:]...)
		}
	case queuePlayAt:
		if len(oldStage) == len(m.queueTracks) {
			return oldStage
		}
	}
	cards := m.musicStageTracks(m.queueTracks, nil)
	overlayCards(cards, oldStage)
	return cards
}

// overlayCards carries card metadata (the agent's Why, shared album
// artwork) from the stage's previous queue onto a rebuilt one. When both
// queues line up row for row it copies by index, so a duplicate occurrence
// keeps its own metadata; otherwise it matches occurrences of each ID.
func overlayCards(cards, old []stage.Track) {
	copyMeta := func(dst *stage.Track, prev stage.Track) {
		if prev.Why != "" {
			dst.Why = prev.Why
		}
		if prev.ArtworkKey != "" {
			dst.ArtworkKey = prev.ArtworkKey
		}
		if prev.Released != "" {
			dst.Released = prev.Released
		}
	}
	if len(cards) == len(old) {
		same := true
		for i := range cards {
			if cards[i].ID != old[i].ID {
				same = false
				break
			}
		}
		if same {
			for i := range cards {
				copyMeta(&cards[i], old[i])
			}
			return
		}
	}
	byID := make(map[string][]stage.Track, len(old))
	for _, t := range old {
		byID[t.ID] = append(byID[t.ID], t)
	}
	for i := range cards {
		lst := byID[cards[i].ID]
		if len(lst) == 0 {
			continue
		}
		copyMeta(&cards[i], lst[0])
		byID[cards[i].ID] = lst[1:]
	}
}

// resolveInsertBoundary is where a confirmed insert landed: the index the
// player reported when it could (InsertNextAt), otherwise inferred from
// the full old-to-new order.
func (m *Model) resolveInsertBoundary(op queueOp, oldIDs []string) int {
	if op.insertIdx >= 0 && op.insertIdx+len(op.tracks) <= len(m.queueTracks) {
		return op.insertIdx
	}
	return inferInsertBoundary(oldIDs, m.queueIDs, queueIDsOf(op.tracks))
}

// inferInsertBoundary finds the inserted run in the new order. A unique
// contiguous match is the landing spot, committed successor and wrap
// included. When a duplicate makes several matches indistinguishable, the
// stable old prefix decides: the match that keeps the longest prefix of
// the old queue intact.
func inferInsertBoundary(oldIDs, newIDs, insIDs []string) int {
	if len(insIDs) == 0 || len(newIDs) < len(insIDs) {
		return -1
	}
	var matches []int
	for start := 0; start+len(insIDs) <= len(newIDs); start++ {
		match := true
		for i, id := range insIDs {
			if newIDs[start+i] != id {
				match = false
				break
			}
		}
		if match {
			matches = append(matches, start)
		}
	}
	if len(matches) == 0 {
		return -1
	}
	if len(matches) == 1 {
		return matches[0]
	}
	prefix := 0
	for prefix < len(oldIDs) && prefix < len(newIDs) && oldIDs[prefix] == newIDs[prefix] {
		prefix++
	}
	for _, s := range matches {
		if s == prefix {
			return s
		}
	}
	return matches[0]
}

// adoptAuthoritativeState takes the playing position from the player's own
// state after a confirmed insert: a committed wrap shifts it before the
// host learns the new order. Only a snapshot naming the confirmed queue
// at its reported position is adopted.
func (m *Model) adoptAuthoritativeState(op queueOp) {
	p := op.player
	if p == nil {
		return
	}
	st, err := p.GetState()
	if err != nil || st == nil || st.Track == nil || st.QueuePos <= 0 || st.QueuePos > len(m.queueTracks) {
		return
	}
	if PlaybackID(m.queueTracks[st.QueuePos-1]) != PlaybackID(*st.Track) {
		return
	}
	if st.Generation > 0 && m.stateGenFloor > 0 && st.Generation < m.stateGenFloor {
		return
	}
	m.playerState.QueuePos = st.QueuePos
	if st.Generation > 0 {
		m.playerState.Generation = st.Generation
	}
	m.playerState.Playing = st.Playing
}

// adjustCursorAfterOp moves the stage cursor through a landed edit by
// occurrence: inserts shift the rows behind the insertion point (including
// a duplicate of the cursor track), a removal before it pulls it back, and
// a full replacement drops it.
func (m *Model) adjustCursorAfterOp(op queueOp, preCursor, preCur, boundary int) {
	st := m.vibeAIP.m.st
	switch op.kind {
	case queueSet:
		st.SetQueueCursor(-1)
	case queueInsertNext:
		if preCursor < 0 {
			return
		}
		if boundary < 0 {
			boundary = preCur + 1
		}
		if preCursor >= boundary {
			st.SetQueueCursor(preCursor + len(op.tracks))
		} else {
			st.SetQueueCursor(preCursor)
		}
	case queueRemoveAt:
		switch {
		case preCursor > op.idx:
			st.SetQueueCursor(preCursor - 1)
		case preCursor == op.idx:
			st.SetQueueCursor(-1)
		default:
			st.SetQueueCursor(preCursor)
		}
	case queuePlayAt:
		if preCursor <= op.idx {
			st.SetQueueCursor(-1)
		} else {
			st.SetQueueCursor(preCursor)
		}
	case queueAppend:
		st.SetQueueCursor(preCursor)
	}
}

func (m *Model) queuePlayAt(idx int, id string) tea.Cmd {
	if idx <= m.currentQueueIndex(m.playerState) {
		return nil
	}
	return m.enqueueQueueOp(queueOp{kind: queuePlayAt, idx: idx, id: id})
}

func (m *Model) queueRemoveAt(idx int, id string) tea.Cmd {
	if idx <= m.currentQueueIndex(m.playerState) {
		return nil
	}
	return m.enqueueQueueOp(queueOp{kind: queueRemoveAt, idx: idx, id: id})
}

// insertNextTracks puts tracks right after the playing track; with nothing
// playing they become the queue. The palette stays open and its bar names
// what is next and what follows it.
func (m *Model) insertNextTracks(tracks []provider.Track, from *stage.MusicItem) tea.Cmd {
	if len(tracks) == 0 {
		m.vibeAIP.m.st.MusicNotice(stage.Tr("нет доступных для воспроизведения треков", "no playable tracks"))
		return nil
	}
	if m.playerState.Track == nil {
		return m.musicPlayTracks(tracks, from)
	}
	title := tracks[0].Title
	if from != nil {
		title = from.Title
	}
	return m.enqueueQueueOp(queueOp{kind: queueInsertNext, tracks: tracks, done: func() tea.Cmd {
		st := m.vibeAIP.m.st
		st.MusicNotice(m.nextBarText(tracks, title))
		if st.Phase() != stage.PhPlay {
			idx := max(m.currentQueueIndex(m.playerState), 0)
			st.JumpPlay(st.PortionTracks(), idx, m.playerState.Position.Seconds())
		}
		return nil
	}})
}

// resolvedInsertAt is where tracks landed in the current queue: the index
// the last confirmed insert reported when the run still sits there,
// otherwise the first matching run behind the playing row, falling back
// to any matching run (a wrapped insert lands before it).
func (m *Model) resolvedInsertAt(tracks []provider.Track, cur int) int {
	matches := func(at int) bool {
		if at < 0 || at+len(tracks) > len(m.queueTracks) {
			return false
		}
		for i, t := range tracks {
			if PlaybackID(m.queueTracks[at+i]) != PlaybackID(t) {
				return false
			}
		}
		return true
	}
	if matches(m.lastInsertAt) {
		return m.lastInsertAt
	}
	for at := max(cur+1, 0); at+len(tracks) <= len(m.queueTracks); at++ {
		if matches(at) {
			return at
		}
	}
	for at := 0; at+len(tracks) <= len(m.queueTracks); at++ {
		if matches(at) {
			return at
		}
	}
	return -1
}

func (m *Model) nextBarText(tracks []provider.Track, title string) string {
	cur := m.currentQueueIndex(m.playerState)
	start := m.resolvedInsertAt(tracks, cur)
	if start >= 0 && cur >= start && cur < start+len(tracks) {
		if len(tracks) > 1 {
			return fmt.Sprintf(stage.Tr("играет: %s, %d трк", "playing: %s, %d tracks"), title, len(tracks))
		}
		return fmt.Sprintf(stage.Tr("играет: %s", "playing: %s"), title)
	}
	if start < 0 {
		start = cur + 1
	}
	nextIdx := cur + 1
	if nextIdx >= len(m.queueTracks) && len(m.queueTracks) > 0 {
		nextIdx = 0 // repeat-all wraps to the queue head
	}
	// A committed successor (or the wrapped head) already sits between the
	// playing track and the insertion point: it is what plays next, the
	// inserted tracks follow it.
	if cur >= 0 && nextIdx < len(m.queueTracks) && start != nextIdx {
		next := m.queueTracks[nextIdx].Title
		if len(tracks) > 1 {
			return fmt.Sprintf(stage.Tr("далее: %s, потом %s, %d трк", "next: %s, then %s, %d tracks"), next, title, len(tracks))
		}
		return fmt.Sprintf(stage.Tr("далее: %s, потом %s", "next: %s, then %s"), next, title)
	}
	var following string
	if start+len(tracks) < len(m.queueTracks) {
		following = m.queueTracks[start+len(tracks)].Title
	}
	switch {
	case len(tracks) > 1 && following != "":
		return fmt.Sprintf(stage.Tr("далее: %s, %d трк, потом %s", "next: %s, %d tracks, then %s"), title, len(tracks), following)
	case len(tracks) > 1:
		return fmt.Sprintf(stage.Tr("далее: %s, %d трк", "next: %s, %d tracks"), title, len(tracks))
	case following != "":
		return fmt.Sprintf(stage.Tr("далее: %s, потом %s", "next: %s, then %s"), title, following)
	default:
		return fmt.Sprintf(stage.Tr("далее: %s", "next: %s"), title)
	}
}
