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

func (s linuxSink) stageMix(c AutomixCommit) bool {
	b := c.Remainder
	return s.StageAutoMix(c.Generation, c.BridgeURI, gst.AutoMixTail{URI: b.URI(), Rate: b.Rate(), TrimFrames: int64(b.TrimFrames()), SourceFrame: b.ResumeSample()})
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
