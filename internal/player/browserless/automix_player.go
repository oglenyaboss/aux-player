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
	AutoMixReadAhead(uint64) (time.Duration, bool)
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

type mixPlayback struct {
	gate     *AutomixGate
	a        preparedNext
	b        *preparedNext
	cancel   context.CancelFunc
	boundary mixBoundary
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
	m.generation++
	if m.probeCancel != nil {
		m.probeCancel()
	}
	p.retireMixLocked(false)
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
			p.retireMixLocked(false)
			p.bcast.SendLog(p.state, "[automix] offline worker unavailable")
			return
		}
		m.readiness = mixReady
		p.startMixRenderLocked()
	})
}

func (p *Player) retireMixLocked(transport bool) bool {
	m := p.mix.active
	if m == nil {
		return false
	}
	m.gate.Disarm()
	if m.cancel != nil {
		m.cancel()
	}
	if _, ok := m.gate.Committed(); ok && !transport {
		return true
	}
	m.gate.Release()
	p.mix.active = nil
	return false
}

func (p *Player) refreshPairLocked() bool {
	if p.mix.active == nil || p.prefetchCtx == nil {
		return true
	}
	idx := p.prefetchIndex
	if idx >= 0 && idx < len(p.queue) && p.queue[idx].ID == p.prefetchID {
		switch {
		case p.state.RepeatMode == player.RepeatModeOne:
			if idx == p.idx {
				return false
			}
		case p.state.ShuffleMode, idx == p.idx+1, p.state.RepeatMode == player.RepeatModeAll && idx == 0 && p.idx == len(p.queue)-1:
			return false
		}
	}
	p.retireMixLocked(false)
	return true
}

func (p *Player) committedMixLocked() bool {
	if m := p.mix.active; m != nil {
		_, ok := m.gate.Committed()
		return ok
	}
	return false
}

func (p *Player) openPrepared(prep preparedNext) {
	p.mu.Lock()
	mix := &p.mix
	if p.closed {
		p.mu.Unlock()
		return
	}
	if !mix.enabled || mix.sink == nil || mix.readiness == mixUnavailable || p.state.RepeatMode == player.RepeatModeOne {
		p.mu.Unlock()
		p.sink.PlayURI(prep.streamURL)
		return
	}
	mix.generation++
	gen := mix.generation
	sink := mix.sink
	p.mu.Unlock()
	g, err := p.streamer.ArmAutomix(streamIDFromURL(prep.streamURL), gen, prep.duration, Remainder{}, sink.AutoMixReadAhead, sink.stageMix)
	if err == nil {
		p.mu.Lock()
		arm := mix.enabled && mix.generation == gen && mix.readiness != mixUnavailable && !p.closed
		if arm {
			mix.active = &mixPlayback{gate: g, a: prep}
		}
		p.mu.Unlock()
		if arm && sink.PlayAutoMixA(g.URI(), gen) {
			return
		}
		p.mu.Lock()
		if m := mix.active; m != nil && m.gate == g {
			p.retireMixLocked(true)
		}
		p.mu.Unlock()
		g.Release()
	}
	p.mu.RLock()
	closed := p.closed
	p.mu.RUnlock()
	if !closed {
		p.sink.PlayURI(prep.streamURL)
	}
}

func (p *Player) startMixRenderLocked() {
	m := p.mix.active
	b := p.nextPrep
	if m == nil || m.b != nil || b == nil || p.closed || !p.mix.enabled || p.mix.readiness != mixReady || p.state.RepeatMode == player.RepeatModeOne {
		return
	}
	if m.a.track.CatalogID == b.track.CatalogID || m.a.streamURL == b.streamURL || p.curStreamURL != m.a.streamURL || b.idx < 0 || b.idx >= len(p.queue) || p.queue[b.idx].ID != b.track.ID {
		m.gate.Disarm()
		return
	}
	select {
	case <-m.gate.Done():
		return
	default:
	}
	ctx, cancel := context.WithCancel(context.Background())
	m.b = b
	m.cancel = cancel
	history := slices.Clone(p.mix.history)
	p.jobs.Go(func() {
		select {
		case <-ctx.Done():
		case <-m.gate.Done():
			cancel()
		}
	})
	p.jobs.Go(func() {
		defer cancel()
		if !p.renderMix(ctx, m.gate, m.a, *b, history) {
			m.gate.Disarm()
		}
	})
}

func samplesDuration(frames int64, rate int) time.Duration {
	return time.Duration(frames/int64(rate))*time.Second + time.Duration(frames%int64(rate))*time.Second/time.Duration(rate)
}

func (p *Player) handleMixBoundary(e mixBoundary) {
	p.transport.Lock()
	defer p.transport.Unlock()
	p.mu.Lock()
	m := p.mix.active
	if p.closed || p.streamErr != "" || m == nil || m.b == nil || m.gate.generation != e.generation || e.phase != m.boundary.phase+1 {
		p.mu.Unlock()
		return
	}
	c, ok := m.gate.Committed()
	if !ok {
		p.mu.Unlock()
		return
	}
	m.boundary = e
	if e.phase == mixBridge {
		h := p.mix.history
		p.mix.history = append([]string{c.Recipe}, h[:min(len(h), 4)]...)
	} else {
		playing := p.state.Playing
		p.cancelPrefetchLocked()
		p.stagedPreps = nil
		p.advancePreparedLocked(m.b)
		t := *p.state.Track
		t.Duration = samplesDuration(c.Remainder.TotalSamples(), c.Remainder.Rate())
		p.state.Track = &t
		p.state.Playing = playing
	}
	p.state.Position = samplesDuration(e.source, m.gate.rate)
	s := p.state
	p.mu.Unlock()
	p.bcast.Send(s)
	if e.phase == mixB {
		p.prefetch()
	}
}
