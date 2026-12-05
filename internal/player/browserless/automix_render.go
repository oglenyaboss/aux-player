//go:build linux || darwin || windows

package browserless

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"

	"github.com/oglenyaboss/aux-player/internal/automix"
)

func mixInput(w Window, prep preparedNext) automix.Input {
	return automix.Input{CatalogID: prep.track.CatalogID, Rendition: fmt.Sprintf("aac-lc-%d-%d", w.Rate(), prep.bitrate), StartSample: w.StartSample(), TotalSamples: w.TotalSamples(), WAV: w.WAV()}
}

func (p *Player) renderMix(ctx context.Context, g *AutomixGate, a, b preparedNext, history []string) bool {
	rate := g.rate
	bid := streamIDFromURL(b.streamURL)
	st, err := p.streamer.automixStream(bid)
	if err != nil {
		return false
	}
	cfg := st.audioCfg
	if cfg.ObjectType != 2 || cfg.ChanConfig != 2 || cfg.FreqIndex != 3 && cfg.FreqIndex != 4 || automixRates[cfg.FreqIndex] != rate {
		return false
	}
	bm, err := automixManifestFor(st.segments, b.duration, rate)
	if err != nil {
		return false
	}
	limit := int64(automixWindowSeconds * rate)
	total := g.manifest.totalSamples
	tail, err := p.streamer.ExtractAutomixWindow(ctx, streamIDFromURL(a.streamURL), a.duration, max(0, total-limit), total, rate, automixDefaultPrerollAUs)
	if err != nil {
		return false
	}
	head, err := p.streamer.ExtractAutomixWindow(ctx, bid, b.duration, 0, min(limit, bm.totalSamples), rate, automixDefaultPrerollAUs)
	if err != nil {
		return false
	}
	result, err := p.mix.engine.render(ctx, automix.Req{A: mixInput(tail, a), B: mixInput(head, b), CacheDir: p.mix.cacheDir, History: history})
	if err != nil {
		return false
	}
	defer func() { _ = result.Cleanup() }()
	if ctx.Err() != nil || result.SampleRate != rate || result.AStartSample < tail.StartSample() || result.AEndSample <= result.AStartSample || result.AEndSample > tail.TotalSamples() || result.BEntrySample < 0 || result.BResumeSample <= result.BEntrySample || result.BResumeSample > int64(head.Frames()) {
		return false
	}
	cut := (result.AStartSample + automixEncoderTrim) / automixFramesPerAU
	first := cut*automixFramesPerAU - automixEncoderTrim - tail.StartSample()
	last := result.AStartSample - tail.StartSample()
	if first < 0 || last > int64(tail.Frames()) {
		return false
	}
	bridge := mixBridgePCM(result)
	if bridge == nil {
		return false
	}
	pcm := append(bytes.Clone(tail.pcm[first*4:last*4]), bridge...)
	remainder, err := p.streamer.PrepareAutomixRemainder(ctx, bid, b.duration, result.BResumeSample, head, automixDefaultPrerollAUs)
	if err != nil {
		return false
	}
	defer p.streamer.RevokeAutomixRemainder(remainder)
	return ctx.Err() == nil && g.Publish(cut, pcm, remainder, result.Recipe)
}

func mixBridgePCM(r automix.TransitionResult) []byte {
	if r.BridgeFrames <= 0 || r.BridgeFrames > automixPCMLimit/4 {
		return nil
	}
	n := r.BridgeFrames * 4
	f, err := os.Open(r.BridgePath) //nolint:gosec // private validated worker result
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, int64(n)+45))
	if err != nil || len(data) != n+44 || !bytes.Equal(data[:44], automixWAVHeader(n, r.SampleRate)) {
		return nil
	}
	return data[44:]
}
