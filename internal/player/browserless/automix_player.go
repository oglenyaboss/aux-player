//go:build linux || darwin || windows

package browserless

import (
	"context"
	"slices"
	"time"

	"github.com/oglenyaboss/aux-player/internal/automix"
	"github.com/oglenyaboss/aux-player/internal/player"
	"github.com/oglenyaboss/aux-player/internal/provider"
)

type mixSink interface {
	AutoMixSupported() bool
	PlayAutoMixA(string, uint64) bool
	StopAutoMix(uint64) bool
	AutoMixReadAhead(uint64) (time.Duration, bool)
	setNextMixInput(uint64, *AutomixGate) bool
	registerMixTail(uint64, *AutomixGate, Remainder) bool
	WithdrawAutoMixInput(uint64, uint64, string) bool
	stageMix(AutomixCommit) bool
	onMixBoundary(func(mixBoundary))
}

type mixEngine struct {
	preflight func(context.Context) automix.Availability
	render    func(context.Context, automix.Req) (automix.TransitionResult, error)
}

type mixReadiness uint8

const (
	mixUnchecked mixReadiness = iota
	mixReady
	mixUnavailable
)

type mixPhase uint8

const (
	mixA mixPhase = iota
	mixBridge
	mixB
)

type mixBoundary struct {
	generation uint64
	phase      mixPhase
	source     int64
	running    time.Duration
}

type mixInput struct {
	gate             *AutomixGate
	prep             *preparedNext
	carried          *carriedMix
	carriedChild     *mixInput
	carriedRemainder Remainder
}

type carriedMix struct {
	cutAU       int64
	aEnd        int64
	pcm         []byte
	recipe      string
	digests     segmentDigests
	remainder   Remainder
	prep        *preparedNext
	releaseGate *AutomixGate
}

func (i *mixInput) release() {
	if i != nil {
		i.gate.Release()
	}
}

type mixPlayback struct {
	*mixInput
	whole, tail *mixInput
	cancel      context.CancelFunc
	boundary    mixBoundary
}

func (m *mixPlayback) release() {
	if m != nil {
		m.mixInput.release()
		m.whole.release()
		m.tail.release()
	}
}

type mixState struct {
	sink        mixSink
	engine      mixEngine
	enabled     bool
	readiness   mixReadiness
	probeCancel context.CancelFunc
	cacheDir    string
	generation  uint64
	active      *mixPlayback
	history     []string
	replayHints map[string]int64
}

func (p *Player) recordReplayHint(pair string, cutSample int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.mix.replayHints == nil {
		p.mix.replayHints = make(map[string]int64)
	}
	if p.mix.replayHints[pair] < cutSample {
		p.mix.replayHints[pair] = cutSample
	}
}

func stableID(p *preparedNext) string {
	if p == nil {
		return ""
	}
	return stableTrackID(p.track)
}

func stableTrackID(t provider.Track) string {
	if t.CatalogID != "" {
		return t.CatalogID
	}
	return t.ID
}

func (p *Player) initMix(engine mixEngine) {
	sink, ok := p.sink.(mixSink)
	if !ok || !sink.AutoMixSupported() {
		p.debug.emitf(0, "sink", "supported=off enabled=%s ready=%s", automixEnabledName(p.cfg.AutoMixEnabled()), automixReadinessName(p.mix.readiness))
		return
	}
	cacheDir := p.cfg.ResolvedAutoMixCacheDir()
	p.mix = mixState{sink: sink, engine: engine, cacheDir: cacheDir, replayHints: scanReplayHints(cacheDir)}
	sink.onMixBoundary(p.handleMixBoundary)
	on := p.cfg.AutoMixEnabled()
	p.debug.emitf(0, "sink", "supported=on enabled=%s ready=unchecked", automixEnabledName(on))
	p.setMixEnabled(on)
}

func (p *Player) setMixEnabled(on bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	m := &p.mix
	if p.closed || m.sink == nil || m.enabled == on {
		return
	}
	m.enabled = on
	p.debug.emitf(m.generation, "enable", "enabled=%s ready=%s", automixEnabledName(on), automixReadinessName(m.readiness))
	if on {
		p.probeMixLocked()
		return
	}
	if m.probeCancel != nil {
		m.probeCancel()
	}
	p.disarmPairLocked(true)
}

func (p *Player) probeMixLocked() {
	m := &p.mix
	if !m.enabled || m.probeCancel != nil || m.readiness != mixUnchecked || p.closed {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	m.probeCancel = cancel
	p.jobs.Go(func() {
		start := time.Now()
		av := m.engine.preflight(ctx)
		elapsed := time.Since(start).Milliseconds()
		p.mu.Lock()
		defer p.mu.Unlock()
		m.probeCancel = nil
		if ctx.Err() != nil {
			p.debug.emitf(m.generation, "probe", "ready=unchecked class=canceled elapsed_ms=%d", elapsed)
			p.probeMixLocked()
			return
		}
		cancel()
		if !av.Available {
			m.readiness = mixUnavailable
			p.disarmPairLocked(true)
			p.debug.emitf(m.generation, "probe", "ready=unavailable class=%s elapsed_ms=%d", automixPreflightClass(av.Reason), elapsed)
			p.bcast.SendLog(p.state, "[automix] offline worker unavailable")
			return
		}
		m.readiness = mixReady
		p.debug.emitf(m.generation, "probe", "ready=ready class=ready elapsed_ms=%d", elapsed)
		p.startMixRenderLocked()
	})
}

func (p *Player) detachMixLocked() *mixPlayback {
	m := p.mix.active
	p.mix.active = nil
	p.state.AutoMixing = false
	if m != nil {
		m.gate.Disarm()
		if m.cancel != nil {
			m.cancel()
		}
		for _, child := range []*mixInput{m.whole, m.tail} {
			if child != nil {
				child.gate.Disarm()
			}
		}
	}
	return m
}

func (p *Player) prepStaleLocked(prep *preparedNext) bool {
	if prep == nil {
		return false
	}
	if prep.removed || prep.idx < 0 || prep.idx >= len(p.queue) || p.queue[prep.idx].ID != prep.track.ID {
		return true
	}
	if p.state.ShuffleMode {
		return false
	}
	idx, _, ok := p.candidateLocked(false)
	return !ok || prep.idx != idx
}

func (p *Player) activeChildStaleLocked() bool {
	m := p.mix.active
	if m == nil {
		return false
	}
	return p.prepStaleLocked(m.wholePrep()) || p.prepStaleLocked(m.tailPrep())
}

func (m *mixPlayback) wholePrep() *preparedNext {
	if m == nil || m.whole == nil {
		return nil
	}
	return m.whole.prep
}

func (m *mixPlayback) tailPrep() *preparedNext {
	if m == nil || m.tail == nil {
		return nil
	}
	return m.tail.prep
}

func (p *Player) retireLoserLocked(m *mixPlayback, fallback *preparedNext) bool {
	if _, won := m.gate.Committed(); won {
		m.whole.release()
		m.whole = nil
		return true
	}
	if m.tail != nil {
		uri := ""
		if fallback != nil {
			uri = fallback.streamURL
		}
		if p.mix.sink.WithdrawAutoMixInput(m.gate.generation, m.tail.gate.generation, uri) && fallback != nil {
			p.rememberStagedLocked(fallback)
			if p.sink != nil {
				p.sink.SetNextURI(fallback.streamURL)
			}
		}
		m.tail.release()
		m.tail = nil
	}
	return false
}

func (p *Player) disarmPairLocked(keepFallback bool) bool {
	m := p.mix.active
	if m == nil {
		return false
	}
	m.gate.Disarm()
	if m.cancel != nil {
		m.cancel()
	}
	var fallback *preparedNext
	if keepFallback && m.whole == nil && m.tail != nil && !p.prepStaleLocked(m.tail.prep) {
		fallback = m.tail.prep
	}
	if p.retireLoserLocked(m, fallback) {
		if !p.canArmMixLocked() {
			m.tail.gate.Disarm()
		}
		return true
	}
	if w := m.whole; w != nil {
		var uri string
		if keepFallback {
			uri = w.prep.streamURL
		}
		if !p.mix.sink.WithdrawAutoMixInput(m.gate.generation, w.gate.generation, uri) {
			if _, live := p.mix.sink.AutoMixReadAhead(w.gate.generation); live {
				if !p.canArmMixLocked() {
					w.gate.Disarm()
				}
				return true
			}
		} else if keepFallback {
			p.rememberStagedLocked(w.prep)
		}
		w.release()
		m.whole = nil
	}
	return false
}

func (p *Player) refreshPairLocked() bool {
	if p.mix.active == nil {
		return true
	}
	if p.activeChildStaleLocked() {
		p.disarmPairLocked(false)
		return true
	}
	prep := p.prefetchPrep
	if prep == nil {
		return true
	}
	idx := prep.idx
	if !prep.removed && idx >= 0 && idx < len(p.queue) && p.queue[idx].ID == prep.track.ID {
		switch {
		case p.state.RepeatMode == player.RepeatModeOne && !p.idxRemoved:
			if idx == p.idx {
				return false
			}
		case p.state.ShuffleMode, idx == p.idx+1, p.state.RepeatMode == player.RepeatModeAll && idx == 0 && p.idx == len(p.queue)-1:
			return false
		}
	}
	p.disarmPairLocked(false)
	return true
}

func (p *Player) committedMixLocked() bool {
	if m := p.mix.active; m != nil {
		_, ok := m.gate.Committed()
		return ok
	}
	return false
}

func (p *Player) committedQueueIndexLocked() (int, bool) {
	m := p.mix.active
	if m == nil {
		return -1, false
	}
	c, ok := m.gate.Committed()
	if !ok {
		return -1, false
	}
	for _, child := range []*mixInput{m.tail, m.whole} {
		if child != nil && child.gate.generation == c.ChildGeneration && child.prep != nil {
			return child.prep.idx, true
		}
	}
	if m.tail != nil && m.tail.prep != nil {
		return m.tail.prep.idx, true
	}
	idx, _, _ := p.candidateLocked(false)
	return idx, true
}

func (p *Player) prepsAtLocked(idx int) []*preparedNext {
	var preps []*preparedNext
	for prep := range p.queuedOccurrencesLocked() {
		if prep.idx == idx && !prep.removed && prep.streamURL != "" {
			preps = append(preps, prep)
		}
	}
	return preps
}

func (p *Player) retireStagedPrepLocked(prep *preparedNext) {
	prep.removed = true
	if p.stagedPreps[prep.streamURL] == prep {
		delete(p.stagedPreps, prep.streamURL)
	}
}

func (p *Player) retirePrepsAtLocked(idx int) {
	for _, prep := range p.prepsAtLocked(idx) {
		p.retireStagedPrepLocked(prep)
	}
}

func (p *Player) withdrawStagedAtLocked(idx int) bool {
	preps := p.prepsAtLocked(idx)
	if len(preps) == 0 {
		return false
	}
	withdrawer, ok := p.sink.(nextURIWithdrawer)
	if !ok {
		return true
	}
	claimed := false
	for _, prep := range preps {
		if !withdrawer.WithdrawNextURI(prep.streamURL) {
			claimed = true
		}
	}
	if !claimed {
		for _, prep := range preps {
			p.retireStagedPrepLocked(prep)
		}
	}
	return claimed
}

func (p *Player) successorClaimedLocked(idx int) bool {
	if committedIdx, committed := p.committedQueueIndexLocked(); committed && committedIdx == idx {
		return true
	}
	if m := p.mix.active; m != nil {
		for _, child := range []*mixInput{m.whole, m.tail} {
			if child == nil || child.prep == nil || child.prep.removed || child.prep.idx != idx {
				continue
			}
			if p.disarmPairLocked(false) {
				return true
			}
			p.retireStagedPrepLocked(child.prep)
			p.retirePrepsAtLocked(idx)
			return false
		}
	}
	return p.withdrawStagedAtLocked(idx)
}

func (p *Player) claimStagedSuccessorLocked() (int, bool) {
	var preps []*preparedNext
	for prep := range p.queuedOccurrencesLocked() {
		if !prep.removed && prep.streamURL != "" && prep.idx != p.idx {
			preps = append(preps, prep)
		}
	}
	if len(preps) == 0 {
		return -1, false
	}
	withdrawer, ok := p.sink.(nextURIWithdrawer)
	if !ok {
		idx := -1
		for _, prep := range preps {
			if prep == p.nextPrep {
				idx = prep.idx
				break
			}
		}
		if idx < 0 {
			if cand, _, cok := p.candidateLocked(false); cok {
				for _, prep := range preps {
					if prep.idx == cand {
						idx = cand
						break
					}
				}
			}
		}
		if idx < 0 {
			idx = preps[0].idx
			for _, prep := range preps[1:] {
				if prep.idx < idx {
					idx = prep.idx
				}
			}
		}
		return idx, true
	}
	claimedIdx := -1
	for _, prep := range preps {
		if !withdrawer.WithdrawNextURI(prep.streamURL) {
			claimedIdx = prep.idx
		}
	}
	if claimedIdx >= 0 {
		return claimedIdx, true
	}
	for _, prep := range preps {
		p.retireStagedPrepLocked(prep)
	}
	return -1, false
}

func (p *Player) insertClaimLocked() (int, bool) {
	if m := p.mix.active; m != nil {
		for _, child := range []*mixInput{m.whole, m.tail} {
			if child == nil || child.prep == nil || child.prep.removed {
				continue
			}
			if p.disarmPairLocked(false) {
				if committedIdx, committed := p.committedQueueIndexLocked(); committed {
					return committedIdx, true
				}
				return child.prep.idx, true
			}
			idx := child.prep.idx
			p.retireStagedPrepLocked(child.prep)
			p.retirePrepsAtLocked(idx)
			return -1, false
		}
	}
	return p.claimStagedSuccessorLocked()
}

func (p *Player) canArmMixLocked() bool {
	return !p.closed && p.mix.enabled && p.mix.sink != nil && p.mix.readiness != mixUnavailable && p.state.RepeatMode != player.RepeatModeOne
}

func (p *Player) armMixLocked(prep *preparedNext, from Remainder) *mixInput {
	m := &p.mix
	m.generation++
	role := "root"
	if from != (Remainder{}) {
		role = "remainder"
	}
	g, err := p.streamer.ArmAutomix(streamIDFromURL(prep.streamURL), m.generation, prep.duration, from, m.sink.AutoMixReadAhead, m.sink.stageMix, func() bool {
		p.mu.RLock()
		defer p.mu.RUnlock()
		return !p.state.Playing
	})
	if err != nil {
		p.debug.emitf(m.generation, "fallback", "reason=arm_failed role=%s class=%s", role, automixArmClass(err))
		return nil
	}
	p.debug.emitf(m.generation, "arm", "role=%s rate=%d", role, g.rate)
	return &mixInput{gate: g, prep: prep}
}

func (p *Player) openPrepared(prep preparedNext) {
	p.mu.Lock()
	gen, mixed := p.mix.generation, p.mix.enabled
	var input *mixInput
	if p.canArmMixLocked() {
		input = p.armMixLocked(&prep, Remainder{})
		if input != nil {
			p.mix.active = &mixPlayback{mixInput: input}
			p.setStreamLocked(prep.streamURL, input.gate.track)
		}
	}
	p.mu.Unlock()
	if input != nil {
		if p.mix.sink.PlayAutoMixA(input.gate.uri, input.gate.generation) {
			p.debug.emitf(input.gate.generation, "dispatch", "phase=a")
			return
		}
		p.debug.emitf(input.gate.generation, "fallback", "reason=sink_a_refused")
		p.mu.Lock()
		if m := p.mix.active; m != nil && m.mixInput == input {
			p.detachMixLocked().release()
		}
		p.mu.Unlock()
	} else if mixed {
		p.debug.emitf(gen, "fallback", "reason=not_armed")
	}
	p.mu.RLock()
	closed := p.closed
	p.mu.RUnlock()
	if !closed {
		p.sink.PlayURI(prep.streamURL)
	}
}

func (p *Player) nextSlotFreeLocked() bool {
	m := p.mix.active
	if m == nil {
		return true
	}
	_, published := m.gate.Published()
	return m.whole == nil && !published && !p.committedMixLocked()
}

func (p *Player) captureCarriedLocked(old *mixPlayback, input *mixInput, nextID string, nextIdx int, requestedSample int64) {
	if old == nil || old.gate == input.gate || old.gate.track != input.gate.track || old.gate.source != input.gate.source {
		return
	}
	plan, pcm, digests, target, ok := old.gate.publishedCarry()
	if !ok || plan.CutAU*automixFramesPerAU-automixEncoderTrim <= requestedSample {
		return
	}
	var from remainderGrant
	var bPrep *preparedNext
	if old.tail != nil && old.tail.prep != nil {
		from, bPrep = old.tail.gate.sourceGrant(), old.tail.prep
	} else if target.media != nil && old.whole != nil {
		from, bPrep = target, old.whole.prep
	}
	if from.media == nil || bPrep == nil || stableID(bPrep) != nextID || bPrep.removed ||
		bPrep.idx != nextIdx || bPrep.idx < 0 || bPrep.idx >= len(p.queue) || p.queue[bPrep.idx].ID != bPrep.track.ID ||
		from.streamID != streamIDFromURL(bPrep.streamURL) || from.rate != input.gate.rate ||
		plan.Remainder.Rate() != input.gate.rate || plan.Remainder.StreamID() != from.streamID ||
		input.gate.manifest.verifyTerminal && len(digests) == 0 {
		return
	}
	fresh, ok := p.streamer.freshRemainderGrant(from)
	if !ok {
		return
	}
	carried := &carriedMix{
		cutAU: plan.CutAU, aEnd: plan.AEndSample, pcm: pcm, recipe: plan.Recipe,
		digests: digests, remainder: fresh, prep: bPrep,
	}
	if old.whole != nil {
		carried.releaseGate = old.whole.gate
	}
	input.carried = carried
}

func (p *Player) prepareCarryLocked(active *mixPlayback, input *mixInput) {
	c := input.carried
	input.carried = nil
	if c == nil {
		return
	}
	fail := func(child *mixInput) {
		if child != nil {
			child.release()
		}
		p.streamer.RevokeAutomixRemainder(c.remainder)
	}
	if c.releaseGate != nil {
		c.releaseGate.Release()
	}
	child := p.armMixLocked(c.prep, c.remainder)
	if child == nil {
		fail(nil)
		return
	}
	if !input.gate.publishCarried(c.cutAU, c.aEnd, c.pcm, c.remainder, child.gate, c.recipe, c.digests) {
		fail(child)
		return
	}
	p.streamer.RevokeAutomixRemainder(c.remainder)
	active.tail = child
	input.carriedChild, input.carriedRemainder = child, c.remainder
}

func (p *Player) registerCarriedLocked(active *mixPlayback, input *mixInput) {
	child := input.carriedChild
	input.carriedChild = nil
	if child == nil {
		return
	}
	if active.tail != child {
		input.gate.releaseCarryWait()
		return
	}
	if !p.mix.sink.registerMixTail(input.gate.generation, child.gate, input.carriedRemainder) {
		active.tail = nil
		child.release()
		input.gate.Disarm()
		input.gate.releaseCarryWait()
		return
	}
	input.gate.releaseCarryWait()
	p.jobs.Go(func() {
		<-input.gate.Done()
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.mix.active == active {
			p.retireLoserLocked(active, nil)
		}
	})
}

// restageNextLocked re-stages the prepared successor the current transport
// lost (a line jump's open, a replacement gate's detach) without redoing
// the completed prefetch. It reports whether a successor is staged: an
// active gate that already carries a child counts as staged.
func (p *Player) restageNextLocked() bool {
	if m := p.mix.active; m != nil && (m.whole != nil || m.tail != nil) {
		return true
	}
	prep := p.nextPrep
	if prep == nil || prep.removed || prep.streamURL == "" || p.prepStaleLocked(prep) {
		return false
	}
	p.stagePreparedLocked(prep)
	return true
}

func (p *Player) stagePreparedLocked(prep *preparedNext) {
	if p.sink == nil || !p.nextSlotFreeLocked() {
		return
	}
	if m := p.mix.active; m != nil && p.canArmMixLocked() {
		w := p.armMixLocked(prep, Remainder{})
		if w != nil {
			if p.mix.sink.setNextMixInput(m.gate.generation, w.gate) {
				m.whole = w
				p.debug.emitf(w.gate.generation, "candidate", "role=whole rate=%d", w.gate.rate)
				p.startMixRenderLocked()
				return
			}
			p.debug.emitf(w.gate.generation, "fallback", "reason=whole_refused")
			w.release()
		}
		m.gate.Disarm()
	}
	p.rememberStagedLocked(prep)
	p.sink.SetNextURI(prep.streamURL)
}

func (p *Player) startMixRenderLocked() {
	m := p.mix.active
	if m == nil || m.whole == nil || m.cancel != nil || !p.canArmMixLocked() || p.mix.readiness != mixReady {
		return
	}
	if _, published := m.gate.Published(); published {
		return
	}
	w := m.whole
	a, b := m.prep, w.prep
	if a.track.CatalogID == b.track.CatalogID || a.streamURL == b.streamURL || m.gate.rate != w.gate.rate || p.curStreamURL != a.streamURL || p.nextPrep != b || b.removed || b.idx < 0 || b.idx >= len(p.queue) || p.queue[b.idx].ID != b.track.ID {
		p.debug.emitf(m.gate.generation, "fallback", "reason=pair_invalid")
		m.gate.Disarm()
		return
	}
	select {
	case <-m.gate.Done():
		return
	default:
	}
	ctx, cancel := context.WithCancel(context.Background())
	m.cancel = cancel
	history := slices.Clone(p.mix.history)
	gen := m.gate.generation
	p.jobs.Go(func() {
		<-m.gate.Done()
		cancel()
		reason, committed := m.gate.outcome()
		p.debug.emitf(gen, "watch", "committed=%t reason=%s", committed, safeAutomixFinish(reason))
		p.mu.Lock()
		if p.mix.active == m {
			p.retireLoserLocked(m, nil)
		}
		p.mu.Unlock()
	})
	p.jobs.Go(func() {
		defer cancel()
		if !p.renderMix(ctx, m, w, history) {
			m.gate.Disarm()
		}
	})
}

func (p *Player) registerTail(ctx context.Context, parent *mixPlayback, whole *mixInput, r Remainder) *mixInput {
	p.mu.Lock()
	defer p.mu.Unlock()
	if ctx.Err() != nil || p.mix.active != parent || parent.whole != whole || !p.canArmMixLocked() {
		return nil
	}
	child := p.armMixLocked(whole.prep, r)
	if child != nil && !p.mix.sink.registerMixTail(parent.gate.generation, child.gate, r) {
		p.debug.emitf(child.gate.generation, "fallback", "reason=tail_refused")
		child.release()
		return nil
	}
	if child != nil {
		p.debug.emitf(child.gate.generation, "candidate", "role=tail")
	}
	parent.tail = child
	return child
}

func samplesDuration(frames int64, rate int) time.Duration {
	return time.Duration(frames/int64(rate))*time.Second + time.Duration(frames%int64(rate))*time.Second/time.Duration(rate)
}

func (p *Player) promoteMixLocked(child *mixInput) {
	m := p.mix.active
	if child == m.tail {
		m.tail = nil
	} else {
		m.whole = nil
	}
	p.detachMixLocked().release()
	p.cancelPrefetchLocked()
	p.stagedPreps = nil
	playing := p.state.Playing
	p.advancePreparedLocked(child.prep, child.gate.track)
	p.state.Playing = playing
	g := child.gate
	p.state.Track.Duration = samplesDuration(g.manifest.totalSamples, g.rate)
	p.seekOffset = samplesDuration(g.origin-automixEncoderTrim, g.rate)
	p.state.Position = p.seekOffset
	p.mix.active = &mixPlayback{mixInput: child}
}

func (p *Player) handleMixBoundary(e mixBoundary) {
	p.transport.Lock()
	defer p.transport.Unlock()
	p.mu.Lock()
	m := p.mix.active
	if p.closed || p.curStreamURL == "" || m == nil || m.tail == nil || m.gate.generation != e.generation || e.phase != m.boundary.phase+1 {
		p.mu.Unlock()
		return
	}
	c, ok := m.gate.Committed()
	if !ok || c.ChildGeneration != m.tail.gate.generation || c.Remainder.URI() != m.tail.gate.uri {
		p.mu.Unlock()
		return
	}
	source := e.source
	if e.phase == mixBridge {
		source += m.gate.seekBase()
	}
	m.boundary = mixBoundary{generation: e.generation, phase: e.phase, source: source, running: e.running}
	p.debug.emitf(e.generation, "present", "phase=%s child_gen=%d source_frame=%d running_ms=%d", automixPhaseName(e.phase), c.ChildGeneration, source, e.running.Milliseconds())
	if e.phase == mixBridge {
		p.state.AutoMixing = true
		h := p.mix.history
		p.mix.history = append([]string{c.Recipe}, h[:min(len(h), 4)]...)
		p.state.Position = samplesDuration(source, m.gate.rate)
	} else {
		p.promoteMixLocked(m.tail)
	}
	s := p.state
	p.mu.Unlock()
	p.bcast.Send(s)
	if e.phase == mixB {
		p.prefetch()
	}
}
