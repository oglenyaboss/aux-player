//go:build linux || darwin || windows

package browserless

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/oglenyaboss/aux-player/internal/automix"
)

func engineInput(w Window, prep *preparedNext) automix.Input {
	return automix.Input{CatalogID: prep.track.CatalogID, Rendition: fmt.Sprintf("aac-lc-%d-%d", w.Rate(), prep.bitrate), StartSample: w.StartSample(), TotalSamples: w.TotalSamples(), WAV: w.WAV()}
}

func (p *Player) renderMix(ctx context.Context, m *mixPlayback, whole *mixInput, history []string) bool {
	g := m.gate
	a, b := m.prep, whole.prep
	rate := g.rate
	gen := g.generation
	start := time.Now()
	bid := streamIDFromURL(b.streamURL)
	limit := int64(automixWindowSeconds * rate)
	total := g.manifest.totalSamples
	aFrom := max(0, total-limit)
	bTo := min(limit, whole.gate.manifest.totalSamples)
	p.debug.emitf(gen, "render_start", "rate=%d a_from=%d a_to=%d b_from=%d b_to=%d", rate, aFrom, total, 0, bTo)
	fail := func(stage string, err error) bool {
		class := "invalid"
		if err != nil {
			if stage == "render" {
				class = renderFailureClass(ctx, err)
			} else {
				class = failureClass(ctx, err)
			}
		}
		p.debug.emitf(gen, "render_fail", "stage=%s class=%s elapsed_ms=%d", stage, class, time.Since(start).Milliseconds())
		return false
	}

	tail, err := p.streamer.ExtractAutomixWindow(ctx, streamIDFromURL(a.streamURL), a.duration, aFrom, total, rate, automixDefaultPrerollAUs)
	if err != nil {
		return fail("window_a", err)
	}
	head, err := p.streamer.ExtractAutomixWindow(ctx, bid, b.duration, 0, bTo, rate, automixDefaultPrerollAUs)
	if err != nil || head.source != whole.gate.source {
		return fail("window_b", err)
	}
	workerStart := time.Now()
	result, err := p.mix.engine.render(ctx, automix.Req{A: engineInput(tail, a), B: engineInput(head, b), CacheDir: p.mix.cacheDir, History: history})
	if err != nil {
		return fail("render", err)
	}
	defer func() { _ = result.Cleanup() }()
	if p.debug != nil {
		p.debug.emitf(gen, "render_done", "recipe=%s elapsed_ms=%d windows_ms=%d worker_ms=%d bridge_frames=%d peak=%.4f a_end=%d b_resume=%d%s",
			safeRecipe(result.Recipe), time.Since(start).Milliseconds(), workerStart.Sub(start).Milliseconds(), time.Since(workerStart).Milliseconds(),
			result.BridgeFrames, result.DecodedPeak, result.AEndSample, result.BResumeSample, automixStageTimings(result.Timings))
	}
	if ctx.Err() != nil || result.SampleRate != rate || result.AStartSample < tail.StartSample() || result.AEndSample <= result.AStartSample || result.AEndSample > tail.TotalSamples() || result.BEntrySample < 0 || result.BResumeSample <= result.BEntrySample || result.BResumeSample > int64(head.Frames()) {
		return fail("validate", ctx.Err())
	}
	cut := (result.AStartSample + automixEncoderTrim) / automixFramesPerAU
	first := cut*automixFramesPerAU - automixEncoderTrim - tail.StartSample()
	last := result.AStartSample - tail.StartSample()
	if first < 0 || last > int64(tail.Frames()) {
		return fail("validate", nil)
	}
	bridge := mixBridgePCM(result)
	if bridge == nil {
		return fail("bridge", ctx.Err())
	}
	pcm := append(bytes.Clone(tail.pcm[first*4:last*4]), bridge...)
	remainder, err := p.streamer.PrepareAutomixRemainder(ctx, bid, b.duration, result.BResumeSample, head, automixDefaultPrerollAUs)
	if err != nil {
		return fail("remainder", err)
	}
	defer p.streamer.RevokeAutomixRemainder(remainder)
	child := p.registerTail(ctx, m, whole, remainder)
	if child == nil {
		return fail("tail", ctx.Err())
	}
	published := g.publish(cut, result.AEndSample, pcm, remainder, child.gate, result.Recipe, tail)
	if published {
		p.debug.emitf(gen, "publish", "result=accepted recipe=%s elapsed_ms=%d", safeRecipe(result.Recipe), time.Since(start).Milliseconds())
	} else {
		p.debug.emitf(gen, "publish", "result=rejected elapsed_ms=%d", time.Since(start).Milliseconds())
	}
	return published
}

func renderFailureClass(ctx context.Context, err error) string {
	class := failureClass(ctx, err)
	if class == "error" {
		if code, ok := automix.RenderFailureCode(err); ok {
			return code
		}
	}
	return class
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
