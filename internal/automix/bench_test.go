package automix

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestBenchmarkOffline28sPair is opt-in: set AUX_AUTOMIX_BENCH_OUT to a file path and
// provision AUX_AUTOMIX_PYTHON plus AUX_AUTOMIX_BEAT_CKPT/AUX_AUTOMIX_DEMUCS_CKPT
// with explicit local weights. It reports timings; it never asserts a wall-time race.
func TestBenchmarkOffline28sPair(t *testing.T) {
	outPath := os.Getenv("AUX_AUTOMIX_BENCH_OUT")
	if outPath == "" {
		t.Skip("set AUX_AUTOMIX_BENCH_OUT to run the offline 28s-pair benchmark")
	}
	rate, frames := 44100, 28*44100
	start := int64(212 * rate)
	cacheDir := t.TempDir()
	input := map[string]any{
		"method": "deterministic Go s16le stereo generator: 120 BPM 80 Hz kick bursts plus 180 Hz bass, 28 s windows",
		"a":      map[string]any{"start_sample": start, "frames": frames, "rate": rate},
		"b":      map[string]any{"start_sample": 0, "frames": frames, "rate": rate},
	}
	req := Req{
		A:        Input{WAV: benchmarkWAV(t, rate, frames), CatalogID: "bench-a", Rendition: "bench-44k", StartSample: start, TotalSamples: start + int64(frames)},
		B:        Input{WAV: benchmarkWAV(t, rate, frames), CatalogID: "bench-b", Rendition: "bench-44k", StartSample: 0, TotalSamples: int64(frames)},
		CacheDir: cacheDir,
		History:  nil,
	}
	t0 := time.Now()
	res, err := PlanAndRender(context.Background(), req)
	total := time.Since(t0)
	if err != nil {
		t.Fatalf("benchmark render failed: %v", err)
	}
	defer func() { _ = res.Cleanup() }()
	t0 = time.Now()
	plan, err := PlanCached(context.Background(), CachedPlanRequest{CacheDir: cacheDir, A: CacheRef{"bench-a", "bench-44k"}, B: CacheRef{"bench-b", "bench-44k"}})
	warm := time.Since(t0)
	if err != nil {
		t.Fatalf("benchmark cached plan failed: %v", err)
	}
	report := map[string]any{
		"input": input,
		"models": map[string]any{
			"beat_this": "small0, explicit local checkpoint, cpu, dbn=false",
			"demucs":    "htdemucs 955717e8, split=true, shifts=0, overlap=0.25, cpu",
			"threads":   workerThreads(),
		},
		"total_render_s":   total.Seconds(),
		"warm_plan_s":      warm.Seconds(),
		"stage_timings_s":  res.Timings,
		"selected_recipe":  res.Recipe,
		"bridge_frames":    res.BridgeFrames,
		"decoded_peak":     res.DecodedPeak,
		"warm_plan_recipe": plan.Recipe,
		"slo": map[string]any{
			"full_render_max_s": 45.0,
			"warm_plan_max_s":   0.5,
			"full_render_met":   total.Seconds() <= 45.0,
			"warm_plan_met":     warm.Seconds() < 0.5,
		},
	}
	raw, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(outPath), 0o700); err != nil { //nolint:gosec // opt-in benchmark output path
		t.Fatal(err)
	}
	if err := os.WriteFile(outPath, append(raw, '\n'), 0o600); err != nil { //nolint:gosec // opt-in benchmark output path
		t.Fatal(err)
	}
	t.Logf("28s pair: total=%.3fs warm=%.4fs recipe=%s peak=%.3f report=%s", total.Seconds(), warm.Seconds(), res.Recipe, res.DecodedPeak, outPath)
}

func benchmarkWAV(t *testing.T, rate, frames int) []byte {
	t.Helper()
	raw := make([]byte, 44+frames*4)
	copy(raw[0:4], "RIFF")
	binary.LittleEndian.PutUint32(raw[4:8], le32(36+frames*4))
	copy(raw[8:12], "WAVE")
	copy(raw[12:16], "fmt ")
	binary.LittleEndian.PutUint32(raw[16:20], le32(16))
	binary.LittleEndian.PutUint16(raw[20:22], 1)
	binary.LittleEndian.PutUint16(raw[22:24], 2)
	binary.LittleEndian.PutUint32(raw[24:28], le32(rate))
	binary.LittleEndian.PutUint32(raw[28:32], le32(rate*4))
	binary.LittleEndian.PutUint16(raw[32:34], 4)
	binary.LittleEndian.PutUint16(raw[34:36], 16)
	copy(raw[36:40], "data")
	binary.LittleEndian.PutUint32(raw[40:44], le32(frames*4))
	for i := range frames {
		tSec := float64(i) / float64(rate)
		phase := tSec - math.Floor(tSec/0.5)*0.5
		kick := math.Exp(-phase*28) * math.Sin(2*math.Pi*80*tSec)
		bass := 0.22 * math.Sin(2*math.Pi*180*tSec)
		v := 0.75 * (kick + bass)
		s := int16(math.Round(math.Max(-1, math.Min(1, v)) * 32767))
		binary.LittleEndian.PutUint16(raw[44+i*4:46+i*4], le16(s))
		binary.LittleEndian.PutUint16(raw[46+i*4:48+i*4], le16(s))
	}
	return raw
}
