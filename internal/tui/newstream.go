package tui

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/oglenyaboss/aux-player/internal/library"
	"github.com/oglenyaboss/aux-player/internal/stage"
)

// VibeAINewStreamMsg asks for a new stream gathered beside the playing one.
type VibeAINewStreamMsg struct{ Text string }

// VibeAIStopGatherMsg drops the new stream being gathered.
type VibeAIStopGatherMsg struct{}

func wakeRun(run *vibeAIRun) {
	select {
	case run.events <- vibeAIProgressMsg{run: run, gen: -1}:
	default:
	}
}

// retireRun keeps a detached run reachable by shutdown until its close
// lands; unretireRun drops it once closed.
func (m *Model) retireRun(run *vibeAIRun) {
	m.retiringMu.Lock()
	defer m.retiringMu.Unlock()
	if slices.Contains(m.retiring, run) {
		return
	}
	m.retiring = append(m.retiring, run)
}

func (m *Model) unretireRun(run *vibeAIRun) {
	m.retiringMu.Lock()
	defer m.retiringMu.Unlock()
	for i, r := range m.retiring {
		if r == run {
			m.retiring = append(m.retiring[:i], m.retiring[i+1:]...)
			return
		}
	}
}

func (m *Model) retiringSnapshot() []*vibeAIRun {
	m.retiringMu.Lock()
	defer m.retiringMu.Unlock()
	return append([]*vibeAIRun(nil), m.retiring...)
}

// vibeAICloseRunCmd closes a run's engine once its turn has actually
// returned: the shared turn lock is the gate, never the cancelled context.
// Unrecorded outcomes stay on the run until this close claims them under
// the engine lock, exactly once against a turn's own claim.
func (m *Model) vibeAICloseRunCmd(run *vibeAIRun) tea.Cmd {
	m.retireRun(run)
	return func() tea.Msg {
		if run.turnShared != nil {
			run.turnShared.Lock()
			defer run.turnShared.Unlock()
		}
		run.mu.Lock()
		run.dead.Store(true)
		if run.engine != nil {
			if rec := run.takePending(); len(rec) > 0 {
				_ = run.engine.Record(rec)
			}
			_, _ = run.engine.Close()
			run.engine = nil
		}
		run.mu.Unlock()
		m.unretireRun(run)
		wakeRun(run)
		return nil
	}
}

// closeVibeAIRuns closes the live, gathering and still-retiring sessions
// in parallel, inside the one existing close wait.
func (m *Model) closeVibeAIRuns() {
	if m.vibeAI == nil {
		return
	}
	runs := []*vibeAIRun{m.vibeAI}
	seen := map[*vibeAIRun]bool{m.vibeAI: true}
	if g := m.vibeAI.gather; g != nil {
		runs = append(runs, g)
		seen[g] = true
	}
	for _, r := range m.retiringSnapshot() {
		if !seen[r] {
			runs = append(runs, r)
			seen[r] = true
		}
	}
	var wg sync.WaitGroup
	for _, r := range runs {
		wg.Add(1)
		go func(r *vibeAIRun) {
			defer wg.Done()
			r.close()
		}(r)
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(vibeAICloseWait):
	}
}

func (m *Model) vibeAISubmit(msg VibeAISubmitMsg) tea.Cmd {
	r := m.vibeAI
	v := m.vibeAIP.m
	if msg.Fresh {
		r.follow = false
		if m.vibeAIP.m.st.Phase() == stage.PhPlay {
			return m.startNewStream(msg.Text)
		}
		return m.vibeAITurnCmd(msg.Text, true, false)
	}
	m.userSerial++
	if r.gather != nil {
		if r.staged != nil && !r.stagedInflight {
			r.staged = nil
			r.dropStaged = true
			m.appendLog("[vibe] staged portion dropped: owner reply")
		}
		r.steerQueue = append(r.steerQueue, msg.Text)
		m.appendLog("[vibe] steer queued behind the gathering new stream")
		return nil
	}
	if r.staged != nil && !r.stagedInflight {
		r.staged = nil
		r.dropStaged = true
		m.appendLog("[vibe] staged portion dropped: owner reply")
	}
	v.NextGathering(msg.Text)
	return m.vibeAITurnCmd(msg.Text, false, false)
}

func (m *Model) vibeAINewStreamSubmit(text string) tea.Cmd {
	if m.vibeAIP.m.st.Phase() != stage.PhPlay && m.playerState.Track == nil {
		m.vibeAI.follow = false
		return m.vibeAITurnCmd(text, true, false)
	}
	return m.startNewStream(text)
}

// startNewStream begins gathering a fresh session beside the live one. A
// refill turn in flight on the live run is cancelled (its trigger cleared so
// it may retry later); a steer turn keeps running and the gathering turn
// waits behind it on the shared turn lock. A previous gathering is replaced.
// The request takes the next host user serial; executions of a request
// held behind a swap reuse the serial it was made with.
func (m *Model) startNewStream(text string) tea.Cmd {
	m.userSerial++
	return m.beginNewStream(text)
}

func (m *Model) beginNewStream(text string) tea.Cmd {
	live := m.vibeAI
	if g := live.gather; g != nil && g.swapToken != nil && g.swapToken.revokeOrStarted() {
		live.pendingNew, live.pendingNewText = true, text
		m.appendLog("[vibe] new stream request held behind the swap in flight")
		m.vibeAIP.m.SetNotice(stage.Tr("новый поток уже меняется — запрос встанет после него", "the new stream is already swapping in — your request will follow it"))
		return nil
	}
	live.pendingNew, live.pendingNewText = false, ""
	var cmds []tea.Cmd
	if live.busy && live.refill {
		if live.cancel != nil {
			live.cancel()
		}
		live.gen++
		live.busy, live.refill = false, false
		live.streamForID, live.streamForPos = "", 0
		m.vibeAIP.m.NextGatheringClear()
		m.appendLog("[vibe] refill cancelled for the new stream")
	}
	old := live.gather
	if old != nil {
		m.clearPendingGather(old)
	}
	gather := newVibeAIRun()
	gather.turnShared = live.turnShared
	gather.isGather = true
	gather.stream = live.stream
	gather.session = live.session
	gather.reqText = text
	live.gather = gather
	if old != nil {
		if old.cancel != nil {
			old.cancel()
		}
		wakeRun(old)
		cmds = append(cmds, m.vibeAICloseRunCmd(old))
	}
	m.vibeAIP.m.NextGatheringFresh(text)
	m.appendLog(fmt.Sprintf("[vibe] new stream gathering %q", text))
	cmds = append(cmds, waitVibeAI(gather.events), m.turnForRun(gather, text, true, false, nil))
	return tea.Batch(cmds...)
}

// startQueuedSteer runs the steer texts queued behind a gathering on the
// live (old) session, joined into one reply. swapAfter marks the steer that
// must finish on the old session before a ready new stream swaps in.
func (m *Model) startQueuedSteer(swapAfter bool) tea.Cmd {
	r := m.vibeAI
	if len(r.steerQueue) == 0 {
		return nil
	}
	text := strings.Join(r.steerQueue, "\n")
	r.steerQueue = nil
	r.swapAfterSteer = swapAfter
	if !swapAfter {
		m.vibeAIP.m.NextGathering(text)
	}
	m.appendLog("[vibe] queued steer runs on the old stream")
	return m.turnForRun(r, text, false, false, nil)
}

// drainSteerOrRefill continues the old stream after a gathering ends:
// a queued steer first, otherwise the refill check retries.
func (m *Model) drainSteerOrRefill() tea.Cmd {
	if len(m.vibeAI.steerQueue) > 0 {
		return m.startQueuedSteer(false)
	}
	if m.vibeAI.staged != nil {
		return m.vibeAIHandoff(m.playerState)
	}
	if m.musicLast != nil && !m.vibeAI.follow && !m.vibeAI.busy && m.vibeAIP.m.st.Following() {
		return m.musicFollowCmd()
	}
	return m.vibeAIStreamTick(m.playerState)
}

func (m *Model) dropGather() tea.Cmd {
	live := m.vibeAI
	g := live.gather
	if g == nil {
		return nil
	}
	if g.swapToken != nil && g.swapToken.revokeOrStarted() {
		m.appendLog("[vibe] new stream stop refused: the swap is already with the player")
		m.vibeAIP.m.SetNotice(stage.Tr("уже меняется — остановить нельзя", "already swapping in — cannot stop"))
		return nil
	}
	m.clearPendingGather(g)
	live.pendingNew, live.pendingNewText = false, ""
	live.gather = nil
	if g.cancel != nil {
		g.cancel()
	}
	wakeRun(g)
	live.streamForID, live.streamForPos = "", 0
	live.swapAfterSteer = false
	m.vibeAIP.m.NextFreshClear()
	m.vibeAIP.m.SetNotice(stage.Tr("сбор нового потока остановлен", "new stream gathering stopped"))
	m.appendLog("[vibe] new stream gathering dropped")
	return tea.Batch(m.vibeAICloseRunCmd(g), m.drainSteerOrRefill())
}

func (m *Model) failGather(run *vibeAIRun, reason string) tea.Cmd {
	live := m.vibeAI
	if live.gather != run {
		return nil
	}
	live.gather = nil
	m.clearPendingGather(run)
	live.pendingNew, live.pendingNewText = false, ""
	live.streamForID, live.streamForPos = "", 0
	live.swapAfterSteer = false
	m.vibeAIP.m.NextFreshClear()
	m.vibeAIP.m.SetNotice(reason)
	m.appendLog("[vibe] new stream failed: " + reason)
	return tea.Batch(m.vibeAICloseRunCmd(run), m.drainSteerOrRefill())
}

func (m *Model) gatherDone(msg vibeAIDoneMsg) tea.Cmd {
	live := m.vibeAI
	run := msg.run
	run.busy = false
	if msg.err != nil {
		m.appendLog(fmt.Sprintf("[vibe] new stream error: %v", msg.err))
		return m.failGather(run, msg.err.Error())
	}
	if len(msg.tracks) == 0 {
		return m.failGather(run, stage.Tr("✦ агент ничего не подобрал", "✦ the agent found nothing"))
	}
	run.tracks, run.portion = msg.tracks, 1
	for _, t := range msg.tracks {
		run.served[t.ID] = t
	}
	run.feed.land(msg.tracks)
	if msg.later != nil {
		run.later = msg.later
	}
	if msg.playlist != nil {
		run.playlist = msg.playlist
	}
	run.ready = true
	m.appendLog(fmt.Sprintf("[vibe] new stream portion: %d tracks in %s", len(msg.tracks), msg.elapsed.Round(time.Second)))
	if run.playlist != nil {
		// A playlist request over playing music is saved and announced;
		// the music and its stream stay.
		return m.vibeAISaveRunCmd(run)
	}
	if len(live.steerQueue) > 0 {
		return m.startQueuedSteer(true)
	}
	return m.swapGather(run)
}

func (m *Model) swapGather(run *vibeAIRun) tea.Cmd {
	live := m.vibeAI
	if !run.ready || live.gather != run {
		return nil
	}
	tracks := run.tracks
	for _, t := range tracks {
		m.vibeAIP.m.wantCover(t)
	}
	m.appendLog(fmt.Sprintf("[vibe] new stream swaps in %q (%d tracks)", run.reqText, len(tracks)))
	tok := &swapToken{}
	run.swapToken = tok
	return m.enqueueQueueOp(queueOp{kind: queueSet, tracks: vibeAIProviderTracks(tracks), stageCards: vibeAIStageCards(tracks), gatherRun: run, swap: tok, hold: true,
		done: func() tea.Cmd { return m.adoptGather(run) },
		failCmd: func(err error) tea.Cmd {
			m.appendLog(fmt.Sprintf("[vibe] new stream swap refused: %v", err))
			return m.failGatherSwap(run, err)
		}})
}

func (m *Model) failGatherSwap(run *vibeAIRun, err error) tea.Cmd {
	live := m.vibeAI
	if live.gather != run {
		// A stale refusal for a replaced gathering cannot clear the new one;
		// the replacement already closed this run.
		run.ready = false
		return nil
	}
	live.gather = nil
	run.ready = false
	run.swapToken = nil
	live.streamForID, live.streamForPos = "", 0
	live.swapAfterSteer = false
	m.vibeAIP.m.NextFreshClear()
	m.vibeAIP.m.SetNotice(err.Error())
	pendingText, hasPending := live.pendingNewText, live.pendingNew
	live.pendingNew, live.pendingNewText = false, ""
	cmds := []tea.Cmd{m.vibeAICloseRunCmd(run)}
	if hasPending {
		cmds = append(cmds, m.beginNewStream(pendingText))
		return tea.Batch(cmds...)
	}
	cmds = append(cmds, m.drainSteerOrRefill())
	return tea.Batch(cmds...)
}

// adoptGather makes the gathered run the live one. It runs only on the
// player-confirmed swap: outcomes heard on the old stream are recorded to
// the old engine before it closes, and a steer queued in the meantime is
// delivered to the old session before that close, never to the new one.
func (m *Model) adoptGather(run *vibeAIRun) tea.Cmd {
	live := m.vibeAI
	if live.gather != run {
		return m.vibeAICloseRunCmd(run)
	}
	m.vibeAINoteLeave()
	old := live
	m.settleMinusAtTakeover(old)
	if old.cancel != nil {
		old.cancel()
	}
	queuedSteer := append([]string(nil), old.steerQueue...)
	old.steerQueue = nil
	pendingText, hasPending := old.pendingNewText, old.pendingNew
	old.pendingNew, old.pendingNewText = false, ""
	run.swapToken = nil
	old.gather = nil
	old.swapAfterSteer = false
	run.gather = nil
	run.isGather = false
	run.ready, run.busy = false, false
	run.session = old.session + 1
	run.stream = old.stream
	run.pendingIDs, run.pendingTracks = old.pendingIDs, old.pendingTracks
	run.undelivered = false
	m.vibeAI = run
	m.vibeAIP.m.feed = run.feed
	m.vibeAIP.m.query = run.reqText
	m.musicLast = nil
	m.vibeAIP.m.NextClear()
	m.vibeAIP.m.NextFreshClear()
	m.vibeAIP.m.SetNotice(fmt.Sprintf(stage.Tr("новый поток: «%s»", "new stream: \"%s\""), run.reqText))
	if run.later != nil {
		m.vibeAIP.m.AskLater(*run.later)
	}
	m.appendLog(fmt.Sprintf("[vibe] new stream swapped in: %q", run.reqText))
	closeCmd := m.vibeAICloseRunCmd(old)
	var startCmd tea.Cmd
	if hasPending {
		startCmd = m.beginNewStream(pendingText)
	}
	if len(queuedSteer) > 0 {
		text := strings.Join(queuedSteer, "\n")
		old.autoAsk.Store(true)
		wakeRun(old)
		m.vibeAIP.m.SetNotice(stage.Tr("новый поток уже играет — последнее ушло в старую сессию с настройками по умолчанию", "the new stream is playing — your last steer went to the old session with the defaults"))
		steerCmd := m.turnForRun(old, text, false, false, nil)
		steerClose := func() tea.Msg {
			_ = steerCmd()
			_ = closeCmd()
			return nil
		}
		if startCmd != nil {
			return tea.Batch(steerClose, startCmd)
		}
		return steerClose
	}
	if startCmd != nil {
		return tea.Batch(closeCmd, startCmd)
	}
	return closeCmd
}

func (m *Model) gatherSaved(msg vibeAISavedMsg) tea.Cmd {
	run := msg.run
	v := m.vibeAIP.m
	if msg.err != nil {
		m.appendLog(fmt.Sprintf("[vibe] playlist error: %v", msg.err))
		if run.playlist != nil {
			v.st.PlaylistSaved(fmt.Sprintf(stage.Tr("✗ не сохранилось: %s", "✗ not saved: %s"), msg.err.Error()))
		} else {
			v.SetNotice(stage.Tr("✗ плейлист: ", "✗ playlist: ") + msg.err.Error())
		}
	} else {
		run.playlistID, run.playlistName = msg.id, msg.name
		line := fmt.Sprintf(stage.Tr("сохранено ♫ %s · %d треков", "saved ♫ %s · %d tracks"), msg.name, msg.n)
		if run.playlist != nil && msg.n < run.playlist.Size {
			line = fmt.Sprintf(stage.Tr("сохранено ♫ %s · %d из %d треков", "saved ♫ %s · %d of %d tracks"), msg.name, msg.n, run.playlist.Size)
		}
		if msg.created && run.playlist == nil {
			line = fmt.Sprintf(stage.Tr("создан ♫ %s · %d треков", "created ♫ %s · %d tracks"), msg.name, msg.n)
		}
		v.st.PlaylistSaved(line)
		m.appendLog(fmt.Sprintf("[vibe] playlist %q +%d", msg.name, msg.n))
	}
	live := m.vibeAI
	if live.gather == run {
		live.gather = nil
	}
	run.ready = false
	live.streamForID, live.streamForPos = "", 0
	v.NextFreshClear()
	cmds := []tea.Cmd{m.vibeAICloseRunCmd(run), m.drainSteerOrRefill()}
	if msg.err == nil {
		if store := m.musicLibrary(); store != nil {
			store.Forget(library.Playlist, msg.id)
			cmds = append(cmds, m.musicCheck(musicTarget{kind: library.Playlists}, false))
		}
	}
	return tea.Batch(cmds...)
}

// portionPlayedOpen reports whether the intro portion's first pick is
// confirmed playing and its rest has not landed yet: the stage queue may
// hold picks the host queue does not have yet, and a sync must not shrink it.
func (m *Model) portionPlayedOpen() bool {
	r := m.vibeAI
	if r == nil || !r.playedPick || r.portionLanded {
		return false
	}
	cards := m.vibeAIP.m.st.QueueTracks()
	if len(cards) == 0 {
		cards = m.vibeAIP.m.st.PortionTracks()
	}
	if len(cards) < len(m.queueIDs) {
		return false
	}
	for i, id := range m.queueIDs {
		if cards[i].Key() != id {
			return false
		}
	}
	return m.queueTracks != nil
}
