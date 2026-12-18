//go:build linux

package browserless

import (
	"github.com/oglenyaboss/aux-player/internal/player"
	"github.com/oglenyaboss/aux-player/internal/player/gst"
)

var _ player.AutoMixController = (*Player)(nil)

func (p *Player) AutoMixSupported() bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return !p.closed && p.mix.sink != nil && p.mix.readiness != mixUnavailable
}

func (p *Player) SetAutoMixEnabled(on bool) { p.setMixEnabled(on) }

type linuxSink struct{ *gst.Player }

func (s linuxSink) setNextMixInput(parent uint64, g *AutomixGate) bool {
	return s.SetNextAutoMixInput(parent, gst.AutoMixInput{Generation: g.generation, AutoMixTail: gst.AutoMixTail{URI: g.uri, Rate: g.rate, TrimFrames: automixEncoderTrim}})
}

func sinkTail(uri string, r Remainder) gst.AutoMixTail {
	return gst.AutoMixTail{URI: uri, Rate: r.Rate(), TrimFrames: int64(r.TrimFrames()), SourceFrame: r.ResumeSample()}
}

func (s linuxSink) registerMixTail(parent uint64, g *AutomixGate, r Remainder) bool {
	return s.RegisterAutoMixTail(parent, gst.AutoMixInput{Generation: g.generation, AutoMixTail: sinkTail(g.uri, r)})
}

func (s linuxSink) stageMix(c AutomixCommit) bool {
	t := sinkTail(c.Remainder.URI(), c.Remainder)
	if c.ChildGeneration == 0 {
		return s.StageAutoMix(c.Generation, c.BridgeURI, t)
	}
	return s.StageAutoMixInput(c.Generation, c.BridgeURI, gst.AutoMixInput{Generation: c.ChildGeneration, AutoMixTail: t})
}

func (s linuxSink) onMixBoundary(fn func(mixBoundary)) {
	s.OnAutoMixBoundary(func(b gst.AutoMixBoundary) {
		var phase mixPhase
		switch b.Role {
		case gst.AutoMixBridge:
			phase = mixBridge
		case gst.AutoMixB:
			phase = mixB
		default:
			return
		}
		fn(mixBoundary{b.Generation, phase, b.SourceFrame, b.RunningTime})
	})
}

func newAudioSink() (audioSink, error) {
	if err := gst.EnsureAACDecoder(); err != nil {
		return nil, err
	}
	p, err := gst.New()
	if err != nil {
		return nil, err
	}
	return linuxSink{p}, nil
}
