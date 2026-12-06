//go:build linux || darwin || windows

package browserless

import (
	"context"
	"slices"
	"time"

	"github.com/oglenyaboss/aux-player/internal/automix"
	"github.com/oglenyaboss/aux-player/internal/player"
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
	gate *AutomixGate
	prep *preparedNext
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
}

func (p *Player) initMix(engine mixEngine) {
	sink, ok := p.sink.(mixSink)
	if !ok || !sink.AutoMixSupported() {
		return
	}
	p.mix = mixState{sink: sink, engine: engine, cacheDir: p.cfg.ResolvedAutoMixCacheDir()}
	sink.onMixBoundary(p.handleMixBoundary)
	p.setMixEnabled(p.cfg.AutoMixEnabled())
}

func (p *Player) setMixEnabled(on bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	m := &p.mix
	if p.closed || m.sink == nil || m.enabled == on {
		return
	}
	m.enabled = on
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
		av := m.engine.preflight(ctx)
		p.mu.Lock()
		defer p.mu.Unlock()
		m.probeCancel = nil
		if ctx.Err() != nil {
			p.probeMixLocked()
			return
		}
		cancel()
		if !av.Available {
			m.readiness = mixUnavailable
			p.disarmPairLocked(true)
			p.bcast.SendLog(p.state, "[automix] offline worker unavailable")
			return
		}
		m.readiness = mixReady
		p.startMixRenderLocked()
	})
}

func (p *Player) detachMixLocked() *mixPlayback {
	m := p.mix.active
	p.mix.active = nil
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

func (p *Player) retireLoserLocked(m *mixPlayback) bool {
	if _, won := m.gate.Committed(); won {
		m.whole.release()
		m.whole = nil
		return true
	}
	if m.tail != nil {
		p.mix.sink.WithdrawAutoMixInput(m.gate.generation, m.tail.gate.generation, "")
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
	if p.retireLoserLocked(m) {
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
	prep := p.prefetchPrep
	if p.mix.active == nil || prep == nil {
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

func (p *Player) canArmMixLocked() bool {
	return !p.closed && p.mix.enabled && p.mix.sink != nil && p.mix.readiness != mixUnavailable && p.state.RepeatMode != player.RepeatModeOne
}

func (p *Player) armMixLocked(prep *preparedNext, from Remainder) *mixInput {
	m := &p.mix
	m.generation++
	g, err := p.streamer.ArmAutomix(streamIDFromURL(prep.streamURL), m.generation, prep.duration, from, m.sink.AutoMixReadAhead, m.sink.stageMix, func() bool {
		p.mu.RLock()
		defer p.mu.RUnlock()
		return !p.state.Playing
	})
	if err != nil {
		return nil
	}
	return &mixInput{g, prep}
}

func (p *Player) openPrepared(prep preparedNext) {
	p.mu.Lock()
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
			return
		}
		p.mu.Lock()
		if m := p.mix.active; m != nil && m.mixInput == input {
			p.detachMixLocked().release()
		}
		p.mu.Unlock()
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
	return m == nil || m.whole == nil && !p.committedMixLocked()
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
				p.startMixRenderLocked()
				return
			}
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
	w := m.whole
	a, b := m.prep, w.prep
	if a.track.CatalogID == b.track.CatalogID || a.streamURL == b.streamURL || m.gate.rate != w.gate.rate || p.curStreamURL != a.streamURL || p.nextPrep != b || b.removed || b.idx < 0 || b.idx >= len(p.queue) || p.queue[b.idx].ID != b.track.ID {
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
	p.jobs.Go(func() {
		<-m.gate.Done()
		cancel()
		p.mu.Lock()
		if p.mix.active == m {
			p.retireLoserLocked(m)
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
		child.release()
		return nil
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
	m.boundary = e
	if e.phase == mixBridge {
		h := p.mix.history
		p.mix.history = append([]string{c.Recipe}, h[:min(len(h), 4)]...)
		p.state.Position = samplesDuration(e.source, m.gate.rate)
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
