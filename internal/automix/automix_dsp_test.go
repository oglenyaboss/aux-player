//go:build linux

package automix

import (
	"encoding/binary"
	"encoding/json"
	"math"
	"os"
	"os/exec"
	"strconv"
	"testing"
)

func TestRealRateAndProductionFeatures(t *testing.T) {
	t.Run("48k real models", func(t *testing.T) {
		if os.Getenv("AUX_AUTOMIX_REAL_48K") != "1" {
			t.Skip("set AUX_AUTOMIX_REAL_48K=1 and provision explicit local checkpoints")
		}
		rate, frames := 48000, 8*48000
		start := int64(100 * rate)
		cacheDir := t.TempDir()
		wav := benchmarkWAV(t, rate, frames)
		req := Req{
			A:        Input{wav, "real-a", "real48", start, start + int64(frames)},
			B:        Input{wav, "real-b", "real48", 0, int64(frames)},
			CacheDir: cacheDir,
		}
		res, err := PlanAndRender(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Cleanup() }()
		if res.SampleRate != rate || res.DecodedPeak > peakCeiling+peakQuantizationEps {
			t.Fatalf("rate=%d peak=%.4f", res.SampleRate, res.DecodedPeak)
		}
		if res.QA.ResidualMaxError > 1e-9 || res.QA.ResidualBeforeMax <= 0 {
			t.Fatalf("residual after=%.6g before=%.6g", res.QA.ResidualMaxError, res.QA.ResidualBeforeMax)
		}
		for _, item := range []struct {
			ref  CacheRef
			side string
		}{
			{CacheRef{"real-a", "real48"}, "tail"},
			{CacheRef{"real-b", "real48"}, "head"},
		} {
			raw, err := readFeature(cacheDir, item.ref, item.side)
			if err != nil {
				t.Fatal(err)
			}
			feat, err := parseFeature(raw)
			if err != nil {
				t.Fatal(err)
			}
			if feat.BPM < 117 || feat.BPM > 123 {
				t.Fatalf("%s BPM from seconds-shaped beats = %.4f", item.side, feat.BPM)
			}
			for _, grid := range [][]float64{feat.Beats, feat.Downbeats} {
				for _, beat := range grid {
					if beat > feat.DurationS+1e-9 {
						t.Fatalf("%s beat %.4f beyond %.4f s source", item.side, beat, feat.DurationS)
					}
				}
			}
		}
		t.Logf("48k real: recipe=%s bpm=%.3f peak=%.4f residual=%.3g before=%.3g",
			res.Recipe, res.Plan.BPM, res.DecodedPeak, res.QA.ResidualMaxError, res.QA.ResidualBeforeMax)
	})
	t.Run("real drop and vocal release", func(t *testing.T) {
		if os.Getenv("AUX_AUTOMIX_REAL_FEATURES") != "1" {
			t.Skip("set AUX_AUTOMIX_REAL_FEATURES=1 and provision explicit local checkpoints")
		}
		rate, frames := 44100, 12*44100
		aWav := vocalWindow(t, rate, frames, 11.0)
		bWav := drumDropWindow(t, rate, frames, 4.0)
		start := int64(100 * rate)
		cacheDir := t.TempDir()
		req := Req{
			A:        Input{aWav, "feature-a", "real44", start, start + int64(frames)},
			B:        Input{bWav, "feature-b", "real44", 0, int64(frames)},
			CacheDir: cacheDir,
		}
		res, err := PlanAndRender(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Cleanup() }()
		headRaw, err := readFeature(cacheDir, CacheRef{"feature-b", "real44"}, "head")
		if err != nil {
			t.Fatal(err)
		}
		head, err := parseFeature(headRaw)
		if err != nil {
			t.Fatal(err)
		}
		tailRaw, err := readFeature(cacheDir, CacheRef{"feature-a", "real44"}, "tail")
		if err != nil {
			t.Fatal(err)
		}
		tail, err := parseFeature(tailRaw)
		if err != nil {
			t.Fatal(err)
		}
		if head.IntroEnd < 3.5 || head.IntroEnd > 4.5 {
			t.Fatalf("rhythmic drop at %.3fs, want the real 4s onset", head.IntroEnd)
		}
		if head.Levels["drop_rhythm"] < -20 {
			t.Fatalf("drop rhythm measured %.2f dB", head.Levels["drop_rhythm"])
		}
		release := tail.Levels["vocal_release"]
		if release < 10.5 || release > 11.2 {
			t.Fatalf("vocal release %.3fs, want the real 11s ending", release)
		}
		t.Logf("real features: drop=%.3fs drop_rhythm=%.2fdB release=%.3fs recipe=%s",
			head.IntroEnd, head.Levels["drop_rhythm"], release, res.Recipe)
	})
}

func TestAirgapAndHPFSourceGeometry(t *testing.T) {
	t.Run("airgap stretch ratio", func(t *testing.T) {
		if _, err := exec.LookPath("rubberband"); err != nil {
			t.Skip("non-unit stretch integration requires the rubberband CLI")
		}
		rate := 44100
		const bpmB = 125.0
		for _, bpmA := range []float64{131.25, 118.75} {
			t.Run(fmtFloat(bpmA), func(t *testing.T) {
				frames := 16 * rate
				downA := grid(16, 240/bpmA)
				downB := grid(16, 240/bpmB)
				req, _, _ := fixtureReq(t, rate, frames, frames, 100*int64(rate), levelsFor("airgap"), levelsFor("airgap"), bpmA, bpmB, 4, downA, downB, nil)
				res := runFixture(t, req)
				if res.Recipe != "airgap_drop" {
					t.Fatalf("recipe=%s candidates=%v", res.Recipe, res.Plan.Candidates)
				}
				idx := 0
				for i, t := range downA {
					if t <= float64(res.AEndSample)/float64(rate)+1e-9 {
						idx = i
					}
				}
				wantA := int(math.Round((downA[idx] - downA[idx-4]) * float64(rate)))
				wantB := int(math.Round((downB[4] - downB[0]) * float64(rate)))
				gotA := int(res.AEndSample - res.AStartSample)
				if math.Abs(float64(gotA-wantA)) > 2 {
					t.Fatalf("A interval %d, want one 4-bar stretch source of %d", gotA, wantA)
				}
				if res.BResumeSample != int64(wantB) || res.BridgeFrames != wantB {
					t.Fatalf("B span: resume=%d frames=%d want %d", res.BResumeSample, res.BridgeFrames, wantB)
				}
				if math.Abs(float64(res.QA.AirgapStretchIn-gotA)) > 2 || math.Abs(float64(res.QA.AirgapStretchOut-res.BridgeFrames)) > 0.005*float64(rate) {
					t.Fatalf("stretch in=%d out=%d interval=%d bridge=%d", res.QA.AirgapStretchIn, res.QA.AirgapStretchOut, gotA, res.BridgeFrames)
				}
				t.Logf("bpmA=%.2f ratio=%.4f A=%d stretched=%d B=%d", bpmA, bpmB/bpmA, gotA, res.QA.AirgapStretchOut, res.BResumeSample)
			})
		}
	})
	t.Run("hpf exit bars and attack", func(t *testing.T) {
		rate, bpm := 44100, 128.0
		frames := 16 * rate
		down := grid(16, 240/bpm)
		req, _, _ := fixtureReq(t, rate, frames, frames, 100*int64(rate), levelsFor("hpf"), levelsFor("hpf"), bpm, bpm, 4,
			down, down, []string{"airgap_drop"})
		res := runFixture(t, req)
		if res.Recipe != "hpf_svf_wash" || res.QA.HPFBars != 2 || math.Abs(res.QA.HPFSweepSeconds-3.75) > 1e-6 {
			t.Fatalf("recipe=%s bars=%d sweep=%.4f", res.Recipe, res.QA.HPFBars, res.QA.HPFSweepSeconds)
		}
		aLocal := int(res.AStartSample - req.A.StartSample)
		aEnd := int(res.AEndSample - req.A.StartSample)
		if math.Abs(float64(aEnd-aLocal)-3.75*float64(rate)) > 2 {
			t.Fatalf("A interval %d..%d is not two 128-BPM bars", aLocal, aEnd)
		}
		wantAttack := aEnd - aLocal + int(math.Round(res.Plan.BeatASeconds*float64(rate)))
		if math.Abs(float64(res.QA.BAttackBridgeSample-wantAttack)) > 2 {
			t.Fatalf("B attack %d, want absolute bridge index %d", res.QA.BAttackBridgeSample, wantAttack)
		}
		t.Logf("hpf: A=%d..%d sweep=%.3fs attack=%d", aLocal, aEnd, res.QA.HPFSweepSeconds, res.QA.BAttackBridgeSample)
	})
}

func TestAcapellaAndVinylSourceGeometry(t *testing.T) {
	rate := 44100
	t.Run("short A keeps all of B", func(t *testing.T) {
		framesA, framesB := int(0.25*float64(rate)), 2*rate
		lvA := levelsFor("acapella")
		lvA["vocal_release"] = 0.1
		lvB := levelsFor("acapella")
		lvB["vocal_release"] = 0
		fa := featureJSON(t, "a-track", "r1", "tail", rate, framesA, 0, int64(framesA), 120, []float64{0}, []float64{0}, 0, lvA)
		fb := featureJSON(t, "b-track", "r1", "head", rate, framesB, 0, int64(framesB), 120, grid(2, 0.5), []float64{0, 1}, 0, lvB)
		req := Req{
			A:        Input{makeWAVRegions(t, rate, framesA, 0.2, nil), "a-track", "r1", 0, int64(framesA)},
			B:        Input{makeWAVRegions(t, rate, framesB, 0.2, nil), "b-track", "r1", 0, int64(framesB)},
			CacheDir: t.TempDir(), fixtureA: fa, fixtureB: fb,
		}
		res := runFixture(t, req)
		if res.Recipe != "acapella_smooth_bed" || res.BResumeSample != int64(framesB) {
			t.Fatalf("recipe=%s B resume=%d framesB=%d", res.Recipe, res.BResumeSample, framesB)
		}
		bridge, _ := readWAVStereo(t, res.BridgePath)
		bDry, _ := readWAVStereoBytes(t, req.B.WAV, rate)
		if len(bridge[0]) < framesB {
			t.Fatalf("bridge %d shorter than consumed B %d", len(bridge[0]), framesB)
		}
		start := len(bridge[0]) - framesB
		for i := framesB - int(0.25*float64(rate)); i < framesB; i++ {
			if math.Abs(bridge[0][start+i]-bDry[0][i]) > 0.02 {
				t.Fatalf("B sample %d lost or scaled: bridge=%.4f dry=%.4f", i, bridge[0][start+i], bDry[0][i])
			}
		}
		t.Logf("acapella: bridge=%d B consumed=%d lead=%.3fs A end=%d", len(bridge[0]), res.BResumeSample, res.QA.AcapellaBLead, res.AEndSample)
	})
	t.Run("vinyl reports interpolator extent", func(t *testing.T) {
		frames := 16 * rate
		req, _, _ := fixtureReq(t, rate, frames, frames, 100*int64(rate), levelsFor("vinyl"), levelsFor("clean"), 120, 120, 0,
			grid(16, 2), grid(16, 2), nil)
		res := runFixture(t, req)
		if res.Recipe != "vinyl_brake_platter" || res.QA.VinylAExtent <= 0 {
			t.Fatalf("recipe=%s extent=%d", res.Recipe, res.QA.VinylAExtent)
		}
		nOut := 2 * rate
		sum := 0.0
		first := 1.0
		for i := range nOut {
			speed := math.Max(0.015, math.Pow(1-math.Pow(float64(i)/float64(nOut-1), 1.15), 1.45))
			if i == 0 {
				first = speed
			}
			sum += speed
		}
		want := int(math.Ceil(sum-first)) + 2
		if got := int(res.AEndSample - res.AStartSample); math.Abs(float64(got-want)) > 2 || got >= int(0.48*float64(nOut)) {
			t.Fatalf("A extent=%d want interpolator extent %d, not 0.48*brake=%d", got, want, int(0.48*float64(nOut)))
		}
		t.Logf("vinyl: A extent=%d interpolator=%d", res.AEndSample-res.AStartSample, want)
	})
}

func TestAEndIsExclusiveForEveryRecipe(t *testing.T) {
	cases := []struct {
		name, want string
		bpm        float64
		history    []string
		intro      float64
	}{
		{"airgap", "airgap_drop", 125, nil, 4},
		{"hpf", "hpf_svf_wash", 128, []string{"airgap_drop"}, 4},
		{"acapella", "acapella_smooth_bed", 120, nil, 0},
		{"echo", "echo_out_djm", 120, nil, 0},
		{"vinyl", "vinyl_brake_platter", 120, nil, 0},
		{"clean", "clean_segue", 120, nil, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rate := 44100
			frames := 16 * rate
			down := grid(16, 240/tc.bpm)
			req, _, _ := fixtureReq(t, rate, frames, frames, 100*int64(rate), levelsFor(tc.name), levelsFor(tc.name), tc.bpm, tc.bpm, tc.intro,
				down, down, tc.history)
			first := runFixture(t, req)
			if first.Recipe != tc.want {
				t.Fatalf("recipe=%s want=%s", first.Recipe, tc.want)
			}
			from := min(int(first.AEndSample-req.A.StartSample), frames)
			req.A.WAV = overwriteWAVFrom(t, req.A.WAV, from, rate)
			req.CacheDir = t.TempDir()
			second := runFixture(t, req)
			a, err := os.ReadFile(first.BridgePath) //nolint:gosec // private test output
			if err != nil {
				t.Fatal(err)
			}
			b, err := os.ReadFile(second.BridgePath) //nolint:gosec // private test output
			if err != nil {
				t.Fatal(err)
			}
			if string(a) != string(b) {
				t.Fatalf("samples after AEnd=%d changed the bridge", first.AEndSample)
			}
			t.Logf("%s: AEnd=%d mutated from %d, bridge unchanged (%d bytes)", tc.name, first.AEndSample, from, len(a))
		})
	}
}

func TestTimingEligibilityAndScoring(t *testing.T) {
	rate, frames := 44100, 28*44100
	planCached := func(t *testing.T, bpmA, bpmB float64, lvA, lvB map[string]float64, downA, downB []float64, intro float64, history []string) Plan {
		t.Helper()
		cacheDir := t.TempDir()
		idx := max(0, len(downA)-2)
		fa := withPlannedExit(t, featureJSON(t, "a-track", "r1", "tail", rate, frames, 100*int64(rate), 100*int64(rate)+int64(frames), bpmA, grid(28, 60/bpmA), downA, 0, lvA), downA[idx], idx)
		fb := featureJSON(t, "b-track", "r1", "head", rate, frames, 0, int64(frames), bpmB, grid(28, 60/bpmB), downB, intro, lvB)
		writeFeatureFile(t, cacheDir, fa)
		writeFeatureFile(t, cacheDir, fb)
		plan, err := PlanCached(t.Context(), CachedPlanRequest{
			CacheDir: cacheDir, A: CacheRef{"a-track", "r1"}, B: CacheRef{"b-track", "r1"}, History: history,
		})
		if err != nil {
			t.Fatal(err)
		}
		return plan
	}
	for _, tc := range []struct {
		bpm    float64
		gaps   int
		airgap bool
	}{
		{114, 2, true}, {115, 3, false}, {125, 3, true},
	} {
		t.Run(fmtFloat(tc.bpm), func(t *testing.T) {
			down := grid(28, 240/tc.bpm)
			plan := planCached(t, tc.bpm, tc.bpm, levelsFor("airgap"), levelsFor("airgap"), down, down, 4, nil)
			if plan.GapBeats != tc.gaps {
				t.Fatalf("BPM %.0f gap count=%d want %d", tc.bpm, plan.GapBeats, tc.gaps)
			}
			if (plan.Recipe == "airgap_drop") != tc.airgap {
				t.Fatalf("BPM %.0f recipe=%s candidates=%v", tc.bpm, plan.Recipe, plan.Candidates)
			}
			t.Logf("BPM %.0f: count=%d recipe=%s", tc.bpm, plan.GapBeats, plan.Recipe)
		})
	}
	for _, tc := range []struct {
		bpm      float64
		eligible bool
	}{
		{108, false}, {108.5, false}, {120, false}, {128, true},
	} {
		t.Run("hpf_"+fmtFloat(tc.bpm), func(t *testing.T) {
			down := grid(28, 240/tc.bpm)
			history := []string{"airgap_drop", "echo_out_djm", "vinyl_brake_platter"}
			plan := planCached(t, tc.bpm, tc.bpm, levelsFor("hpf"), levelsFor("hpf"), down, down, 4, history)
			hasHPF := false
			for _, name := range plan.Candidates {
				hasHPF = hasHPF || name == "hpf_svf_wash"
			}
			if hasHPF != tc.eligible {
				t.Fatalf("BPM %.1f HPF candidate=%v recipe=%s", tc.bpm, hasHPF, plan.Recipe)
			}
			t.Logf("HPF BPM %.1f: candidate=%v recipe=%s", tc.bpm, hasHPF, plan.Recipe)
		})
	}
	t.Run("heavy to airy never candidate", func(t *testing.T) {
		lvA := levelsFor("vinyl")
		lvA["bass"], lvA["rhythm_db"] = -10, -12
		lvB := levelsFor("clean")
		lvB["drop_rhythm"] = -20
		down := grid(28, 2)
		plan := planCached(t, 120, 120, lvA, lvB, down, down, 4, []string{"echo_out_djm", "vinyl_brake_platter"})
		for _, name := range plan.Candidates {
			if name == "airgap_drop" {
				t.Fatalf("heavy-to-airy airgap still candidate: %v", plan.Candidates)
			}
		}
		t.Logf("heavy-to-airy candidates=%v recipe=%s", plan.Candidates, plan.Recipe)
	})
	t.Run("empty grids", func(t *testing.T) {
		cacheDir := t.TempDir()
		raw := map[string]any{
			"version": CacheVersion, "catalog_id": "a-track", "rendition": "r1", "window": "tail",
			"sample_rate": rate, "frames": frames, "start_sample": int64(100 * rate), "total_samples": int64(100*rate) + int64(frames),
			"duration_s": 28.0, "bpm": 0.0, "energy_db": -18.0, "intro_end": 0.0, "levels": map[string]float64{},
		}
		encoded, err := json.Marshal(raw)
		if err != nil {
			t.Fatal(err)
		}
		writeFeatureFile(t, cacheDir, encoded)
		b := featureJSON(t, "b-track", "r1", "head", rate, frames, 0, int64(frames), 0, nil, nil, 0, map[string]float64{})
		writeFeatureFile(t, cacheDir, b)
		plan, err := PlanCached(t.Context(), CachedPlanRequest{
			CacheDir: cacheDir, A: CacheRef{"a-track", "r1"}, B: CacheRef{"b-track", "r1"},
		})
		if err != nil || plan.Recipe == "" {
			t.Fatalf("empty grids: plan=%+v err=%v", plan, err)
		}
		t.Logf("empty grids: recipe=%s", plan.Recipe)
	})
}

func TestSparseAndCachedExitBounds(t *testing.T) {
	rate := 44100
	frames := 28 * rate
	start := int64(212 * rate)
	t.Run("sparse grid and B outside cutoff", func(t *testing.T) {
		aWav := makeWAVRegions(t, rate, frames, 0, []wavRegion{{0, rate, 0.2}})
		lvA, lvB := levelsFor("hpf"), levelsFor("hpf")
		fa := featureJSON(t, "a-track", "r1", "tail", rate, frames, start, start+int64(frames), 120, []float64{2, 6}, []float64{2, 6}, 0, lvA)
		fb := featureJSON(t, "b-track", "r1", "head", rate, frames, 0, int64(frames), 120, []float64{9, 11}, []float64{9, 11}, 27, lvB)
		req := Req{A: Input{aWav, "a-track", "r1", start, start + int64(frames)}, B: Input{makeWAV(t, rate, frames, false), "b-track", "r1", 0, int64(frames)}, CacheDir: t.TempDir(), fixtureA: fa, fixtureB: fb}
		res := runFixture(t, req)
		if res.AEndSample < start+10*int64(rate) || res.AEndSample > start+int64(frames) {
			t.Fatalf("A exit %d outside final 18s of [%d,%d]", res.AEndSample, start, start+int64(frames))
		}
		if res.BEntrySample != 0 || res.Recipe == "airgap_drop" || res.Recipe == "hpf_svf_wash" {
			t.Fatalf("fictitious drop: recipe=%s B entry=%d", res.Recipe, res.BEntrySample)
		}
		t.Logf("sparse: recipe=%s A end=%d B entry=%d", res.Recipe, res.AEndSample-start, res.BEntrySample)
	})
	t.Run("cached planned exit outside final 18s is rejected", func(t *testing.T) {
		lv := levelsFor("clean")
		fa := withPlannedExit(t, featureJSON(t, "a-track", "r1", "tail", rate, frames, start, start+int64(frames), 120, []float64{0}, []float64{0}, 0, lv), 1, 0)
		fb := featureJSON(t, "b-track", "r1", "head", rate, frames, 0, int64(frames), 120, []float64{0}, []float64{0}, 0, lv)
		aWav := makeWAVRegions(t, rate, frames, 0, []wavRegion{{0, rate, 0.2}})
		req := Req{A: Input{aWav, "a-track", "r1", start, start + int64(frames)}, B: Input{makeWAV(t, rate, frames, false), "b-track", "r1", 0, int64(frames)}, CacheDir: t.TempDir(), fixtureA: fa, fixtureB: fb}
		res := runFixture(t, req)
		if res.AEndSample < start+10*int64(rate) {
			t.Fatalf("stale 1s planned exit accepted: A end=%d", res.AEndSample-start)
		}
		t.Logf("cached exit clamped to %d", res.AEndSample-start)
	})
	t.Run("continuous clean exits at natural EOF", func(t *testing.T) {
		frames16 := 16 * rate
		lv := levelsFor("clean")
		req, _, _ := fixtureReq(t, rate, frames16, frames16, 100*int64(rate), lv, lv, 120, 120, 0, grid(16, 2), grid(16, 2), nil)
		res := runFixture(t, req)
		if res.Recipe != "clean_segue" || res.AEndSample != req.A.TotalSamples {
			t.Fatalf("recipe=%s A end=%d EOF=%d", res.Recipe, res.AEndSample, req.A.TotalSamples)
		}
		t.Logf("clean natural EOF: %d", res.AEndSample-req.A.StartSample)
	})
}

func TestAutoMixCueProductionQuietOutro(t *testing.T) {
	py, err := interpreter()
	if err != nil {
		t.Skip(err)
	}
	dir := t.TempDir()
	if _, err := extractWorker(dir); err != nil {
		t.Fatal(err)
	}
	script := `import sys, array
sys.path.insert(0, sys.argv[1])
import automix_worker as w
sr, n = 44100, 28 * 44100
S = lambda m: [m, m]
rep = lambda v, k: array.array('d', [v]) * k
zero = rep(0.0, n)
other = rep(0.02, n)
audio = {'A': S(rep(0.42, 22 * sr) + rep(0.02, 6 * sr)), 'B': S(rep(0.42, n)), 'bridge': None}
stems = {'A': {'drums': S(rep(0.4, 22 * sr) + zero[22 * sr:]), 'bass': S(zero), 'other': S(other), 'vocals': S(zero)},
         'B': {'drums': S(rep(0.4, n)), 'bass': S(zero), 'other': S(other), 'vocals': S(zero)}}
def analyze(path, rate, side, req, workdir, models, timings):
    dry, st = audio[path], stems[path]
    f = {'frames': n, 'beats': [i * 0.5 for i in range(56)], 'downbeats': [i * 2.0 for i in range(14)], 'bpm': 120.0, 'energy_db': w.rms_db(dry), 'intro_end': 0.0, 'levels': w.feature_levels(dry, st, sr, 0.0, 28.0)}
    return f, st, {'residual_max_error': 0.0, 'residual_before_max': 0.0, 'rhythmic_drop_s': 0.0}
w.load_models = lambda *a: None
w.analyze_heavy = analyze
w.read_wav = lambda p: (audio[p], sr)
w.write_wav = lambda p, v, r: audio.update(bridge=v)
q = {'mode': 'render', 'sample_rate': sr, 'workdir': '', 'a_wav': 'A', 'b_wav': 'B', 'bridge_wav': 'bridge', 'a': {'frames': n, 'start_sample': 0, 'total_samples': n}, 'b': {'frames': n, 'start_sample': 0, 'total_samples': n}, 'beat_checkpoint': '', 'demucs_checkpoint': '', 'history': []}
r = w.run_bridge(q)
assert r['recipe'] == 'echo_out_djm' and r['plan']['a_exit'] == 22 * sr and r['plan']['a_exit_idx'] == 11, r['plan']
assert r['features']['a']['planned_exit'] == {'t': 22.0, 'idx': 11}, r['features']['a']
fa = w.normalize_injected(r['features']['a'], q['a'], sr, 'tail')
fb = w.normalize_injected(r['features']['b'], q['b'], sr, 'head')
assert w.plan(fa, fb, [], sr, {}, None)['recipe'] == 'echo_out_djm'
audio['A'] = S(zero)
stems['A'] = {k: S(zero) for k in w.STEMS}
r = w.run_bridge(q)
assert r['recipe'] == 'clean_segue' and r['plan']['a_exit'] == 28 * sr, r['plan']
assert r['features']['a']['planned_exit'] == {'t': 26.0, 'idx': 13}, r['features']['a']
fa = w.normalize_injected(r['features']['a'], q['a'], sr, 'tail')
fb = w.normalize_injected(r['features']['b'], q['b'], sr, 'head')
assert w.plan(fa, fb, [], sr, {}, None)['recipe'] == 'clean_segue'
`
	cmd := exec.CommandContext(t.Context(), py, "-c", script, dir) //nolint:gosec // test-owned interpreter and script
	cmd.Env = workerEnv()
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("cue driver: %v: %s", err, out)
	}
}

func TestVinylEntryFirstSampleMatchesDry(t *testing.T) {
	rate := 44100
	frames := 16 * rate
	req, _, _ := fixtureReq(t, rate, frames, frames, 100*int64(rate), levelsFor("vinyl"), levelsFor("clean"), 120, 120, 0, grid(16, 2), grid(16, 2), nil)
	req.A.WAV = makeConstantWAV(t, rate, frames, 0.5)
	res := runFixture(t, req)
	if res.Recipe != "vinyl_brake_platter" {
		t.Fatalf("recipe=%s want vinyl_brake_platter", res.Recipe)
	}
	bridge, _ := readWAVStereo(t, res.BridgePath)
	dry, _ := readWAVStereoBytes(t, req.A.WAV, rate)
	local := int(res.AStartSample - req.A.StartSample)
	if local < 0 || local >= len(dry[0]) || len(bridge[0]) == 0 {
		t.Fatalf("vinyl geometry: local start=%d bridge frames=%d", local, len(bridge[0]))
	}
	for c := range 2 {
		if dry[c][local] == 0 {
			t.Fatalf("channel %d dry entry sample is zero", c)
		}
		if diff := math.Abs(bridge[c][0] - dry[c][local]); diff > 1.0/32768 {
			t.Fatalf("channel %d vinyl first sample bridge=%.6f dry=%.6f diff=%.6f want <= %.6f", c, bridge[c][0], dry[c][local], diff, 1.0/32768)
		}
	}
}

func patchChannelBurst(t *testing.T, raw []byte, start, end, channel int, amp float64) []byte {
	t.Helper()
	_, frames, err := parseWAV(raw)
	if err != nil {
		t.Fatal(err)
	}
	out := append([]byte(nil), raw...)
	value := int16(math.Round(math.Min(1, math.Max(-1, amp)) * 32767))
	for i := max(0, start); i < min(frames, end); i++ {
		binary.LittleEndian.PutUint16(out[44+i*4+channel*2:46+i*4+channel*2], le16(value))
	}
	return out
}

func stereoPeakRange(ch [2][]float64, start, end int) float64 {
	peak := 0.0
	for c := range 2 {
		for i := max(0, start); i < min(end, len(ch[c])); i++ {
			peak = math.Max(peak, math.Abs(ch[c][i]))
		}
	}
	return peak
}

func TestAutoMixSpliceBoundariesRecoverHotEdges(t *testing.T) {
	rate := 44100
	frames := 16 * rate
	startA := int64(100 * rate)
	down := grid(16, 2)
	newReq := func() Req {
		req, _, _ := fixtureReq(t, rate, frames, frames, startA, levelsFor("echo"), levelsFor("echo"), 120, 120, 0, down, down, nil)
		return req
	}
	baseline := runFixture(t, newReq())
	if baseline.Recipe != "echo_out_djm" {
		t.Fatalf("baseline recipe=%s want echo_out_djm", baseline.Recipe)
	}
	baseALocal := int(baseline.AStartSample - startA)
	baseBResume := int(baseline.BResumeSample)
	if baseALocal < rate || baseBResume < int(0.3*float64(rate)) || baseBResume >= frames-int(0.3*float64(rate)) {
		t.Fatalf("baseline geometry A local=%d B resume=%d frames=%d", baseALocal, baseBResume, frames)
	}
	cases := []struct {
		name         string
		patch        func(req *Req)
		wantAAdvance bool
		wantBAdvance bool
	}{
		{
			name: "hot A entry and B tail",
			patch: func(req *Req) {
				req.A.WAV = patchChannelBurst(t, req.A.WAV, baseALocal+100, baseALocal+140, 0, 0.95)
				req.B.WAV = patchChannelBurst(t, req.B.WAV, baseBResume-5000, baseBResume-4960, 0, 0.95)
			},
			wantAAdvance: true, wantBAdvance: true,
		},
		{
			name: "B peak after resume",
			patch: func(req *Req) {
				req.B.WAV = patchChannelBurst(t, req.B.WAV, baseBResume+int(0.005*float64(rate)), baseBResume+int(0.005*float64(rate))+40, 0, 0.95)
			},
			wantAAdvance: false, wantBAdvance: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := newReq()
			tc.patch(&req)
			res := runFixture(t, req)
			if res.Recipe != baseline.Recipe {
				t.Fatalf("recipe=%s want %s", res.Recipe, baseline.Recipe)
			}
			if res.AEndSample != baseline.AEndSample || res.BEntrySample != baseline.BEntrySample {
				t.Fatalf("effect geometry moved: A end %d->%d B entry %d->%d", baseline.AEndSample, res.AEndSample, baseline.BEntrySample, res.BEntrySample)
			}
			deltaA := int(baseline.AStartSample - res.AStartSample)
			deltaB := int(res.BResumeSample - baseline.BResumeSample)
			if tc.wantAAdvance && (deltaA < int(0.02*float64(rate)) || deltaA > rate) {
				t.Fatalf("A advance=%d want 20ms..1s earlier", deltaA)
			}
			if !tc.wantAAdvance && deltaA != 0 {
				t.Fatalf("A advance=%d want 0", deltaA)
			}
			if tc.wantBAdvance && (deltaB < int(0.02*float64(rate)) || deltaB > rate) {
				t.Fatalf("B advance=%d want 20ms..1s later", deltaB)
			}
			if !tc.wantBAdvance && deltaB != 0 {
				t.Fatalf("B advance=%d want 0", deltaB)
			}
			if want := baseline.BridgeFrames + deltaA + deltaB; res.BridgeFrames != want {
				t.Fatalf("bridge frames=%d want baseline %d + deltas %d+%d = %d (skip or gap)", res.BridgeFrames, baseline.BridgeFrames, deltaA, deltaB, want)
			}
			if got := int(res.AEndSample - res.AStartSample); got != int(baseline.AEndSample-baseline.AStartSample)+deltaA {
				t.Fatalf("A interval=%d not extended by exactly A delta %d", got, deltaA)
			}
			if got := int(res.BResumeSample - res.BEntrySample); got != int(baseline.BResumeSample-baseline.BEntrySample)+deltaB {
				t.Fatalf("B span=%d not extended by exactly B delta %d", got, deltaB)
			}
			if res.QA.BAttackBridgeSample != baseline.QA.BAttackBridgeSample+deltaA {
				t.Fatalf("B attack bridge sample=%d want baseline %d + A delta %d", res.QA.BAttackBridgeSample, baseline.QA.BAttackBridgeSample, deltaA)
			}
			if tc.wantBAdvance && res.QA.ReturnRampFrames != int(0.02*float64(rate)) {
				t.Fatalf("return ramp frames=%d want only 20ms (%d) of safe B", res.QA.ReturnRampFrames, int(0.02*float64(rate)))
			}
			if res.DecodedPeak > peakCeiling+peakQuantizationEps {
				t.Fatalf("decoded peak %.4f above ceiling", res.DecodedPeak)
			}
			bridge, _ := readWAVStereo(t, res.BridgePath)
			aWav, _ := readWAVStereoBytes(t, req.A.WAV, rate)
			bWav, _ := readWAVStereoBytes(t, req.B.WAV, rate)
			newALocal := int(res.AStartSample - startA)
			newBResume := int(res.BResumeSample)
			if peak := stereoPeakRange(aWav, newALocal, newALocal+int(0.02*float64(rate))); peak > peakCeiling+peakQuantizationEps {
				t.Fatalf("A entry at new start peak %.4f above ceiling", peak)
			}
			if peak := stereoPeakRange(bWav, newBResume-int(0.02*float64(rate)), newBResume+int(0.01*float64(rate))); peak > peakCeiling+peakQuantizationEps {
				t.Fatalf("B at new resume peak %.4f above ceiling", peak)
			}
			for c := range 2 {
				if diff := math.Abs(bridge[c][0] - aWav[c][newALocal]); diff > peakQuantizationEps {
					t.Fatalf("channel %d first sample bridge=%.6f dry A=%.6f diff=%.6f want <= %.6f", c, bridge[c][0], aWav[c][newALocal], diff, peakQuantizationEps)
				}
				last := len(bridge[c]) - 1
				if diff := math.Abs(bridge[c][last] - bWav[c][newBResume-1]); diff > peakQuantizationEps {
					t.Fatalf("channel %d last sample bridge=%.6f dry B=%.6f diff=%.6f want <= %.6f", c, bridge[c][last], bWav[c][newBResume-1], diff, peakQuantizationEps)
				}
			}
			maxJump := 0.0
			for i := len(bridge[0]) - res.QA.ReturnRampFrames; i < len(bridge[0])-1; i++ {
				maxJump = math.Max(maxJump, math.Abs(bridge[0][i+1]-bridge[0][i]))
			}
			if res.QA.ReturnRampFrames > 0 && maxJump > 0.01 {
				t.Fatalf("B return ramp max adjacent step=%.4f", maxJump)
			}
			t.Logf("%s: deltaA=%d deltaB=%d frames=%d->%d peak=%.4f ramp=%d attack=%d", tc.name, deltaA, deltaB, baseline.BridgeFrames, res.BridgeFrames, res.DecodedPeak, res.QA.ReturnRampFrames, res.QA.BAttackBridgeSample)
		})
	}
}

func TestAutoMixReviewAcapellaSeamAndAirgapEntry(t *testing.T) {
	rate := 44100
	t.Run("acapella internal seam after recovered prefix", func(t *testing.T) {
		frames := 16 * rate
		startA := int64(100 * rate)
		down := grid(16, 2)
		newReq := func() Req {
			req, _, _ := fixtureReq(t, rate, frames, frames, startA, levelsFor("acapella"), levelsFor("acapella"), 120, 120, 0, down, down, nil)
			req.A.WAV = makeWAVRegions(t, rate, frames, 0, []wavRegion{{0, frames, 0.6}})
			return req
		}
		baseline := runFixture(t, newReq())
		if baseline.Recipe != "acapella_smooth_bed" {
			t.Fatalf("baseline recipe=%s want acapella_smooth_bed", baseline.Recipe)
		}
		baseLocal := int(baseline.AStartSample - startA)
		req := newReq()
		req.A.WAV = patchChannelBurst(t, req.A.WAV, baseLocal+100, baseLocal+140, 0, 0.95)
		req.A.WAV = patchChannelBurst(t, req.A.WAV, baseLocal+100, baseLocal+140, 1, 0.95)
		res := runFixture(t, req)
		if res.Recipe != "acapella_smooth_bed" {
			t.Fatalf("recipe=%s want acapella_smooth_bed", res.Recipe)
		}
		if res.AEndSample != baseline.AEndSample || res.BResumeSample != baseline.BResumeSample || res.BEntrySample != baseline.BEntrySample {
			t.Fatalf("geometry moved: A end %d->%d B entry %d->%d B resume %d->%d", baseline.AEndSample, res.AEndSample, baseline.BEntrySample, res.BEntrySample, baseline.BResumeSample, res.BResumeSample)
		}
		delta := int(baseline.AStartSample - res.AStartSample)
		if want := int(0.02 * float64(rate)); delta != want {
			t.Fatalf("A advance=%d want %d (20ms recovered prefix)", delta, want)
		}
		bridge, _ := readWAVStereo(t, res.BridgePath)
		dry, _ := readWAVStereoBytes(t, req.A.WAV, rate)
		if delta >= len(bridge[0]) || baseLocal >= len(dry[0]) {
			t.Fatalf("seam out of range: delta=%d bridge=%d baseLocal=%d dry=%d", delta, len(bridge[0]), baseLocal, len(dry[0]))
		}
		scale := 1.0
		if res.QA.HeadroomLimited {
			if res.QA.RawRenderPeak <= peakCeiling {
				t.Fatalf("headroom limited but raw peak %.6f <= ceiling %.6f", res.QA.RawRenderPeak, peakCeiling)
			}
			scale = peakCeiling / res.QA.RawRenderPeak
		}
		for c := range 2 {
			drySeam := dry[c][baseLocal]
			if math.Abs(drySeam) < 0.5 {
				t.Fatalf("channel %d dry seam sample %.6f want nonzero", c, drySeam)
			}
			want := drySeam * scale
			if diff := math.Abs(bridge[c][delta] - want); diff > 2*peakQuantizationEps {
				t.Fatalf("channel %d internal seam bridge=%.6f want dry=%.6f scaled=%.6f diff=%.6f rawPeak=%.4f limited=%v", c, bridge[c][delta], drySeam, want, diff, res.QA.RawRenderPeak, res.QA.HeadroomLimited)
			}
		}
		if res.DecodedPeak > peakCeiling+peakQuantizationEps {
			t.Fatalf("decoded peak %.4f above ceiling", res.DecodedPeak)
		}
	})
	t.Run("airgap publishes first consumed B frame", func(t *testing.T) {
		frames := 16 * rate
		startA := int64(100 * rate)
		down := grid(16, 240.0/125.0)
		newReq := func() Req {
			req, _, _ := fixtureReq(t, rate, frames, frames, startA, levelsFor("airgap"), levelsFor("airgap"), 125, 125, 4, down, down, nil)
			return req
		}
		baseline := runFixture(t, newReq())
		if baseline.Recipe != "airgap_drop" {
			t.Fatalf("baseline recipe=%s candidates=%v", baseline.Recipe, baseline.Plan.Candidates)
		}
		baseLocal := int(baseline.AStartSample - startA)
		req := newReq()
		req.A.WAV = patchChannelBurst(t, req.A.WAV, baseLocal+100, baseLocal+140, 0, 0.95)
		req.A.WAV = patchChannelBurst(t, req.A.WAV, baseLocal+100, baseLocal+140, 1, 0.95)
		res := runFixture(t, req)
		if res.Recipe != "airgap_drop" {
			t.Fatalf("recipe=%s candidates=%v", res.Recipe, res.Plan.Candidates)
		}
		delta := int(baseline.AStartSample - res.AStartSample)
		if want := int(0.02 * float64(rate)); delta != want {
			t.Fatalf("A advance=%d want %d (20ms recovered prefix)", delta, want)
		}
		const wantResume = 338688
		if res.BEntrySample != 0 {
			t.Fatalf("B entry=%d want first consumed B frame 0", res.BEntrySample)
		}
		if res.BResumeSample != wantResume {
			t.Fatalf("B resume=%d want %d", res.BResumeSample, wantResume)
		}
		if res.AEndSample != baseline.AEndSample {
			t.Fatalf("A end %d->%d want unchanged", baseline.AEndSample, res.AEndSample)
		}
		if res.BridgeFrames != wantResume+delta {
			t.Fatalf("bridge frames=%d want B span %d + A delta %d", res.BridgeFrames, wantResume, delta)
		}
		if got := res.BResumeSample - res.BEntrySample; got != wantResume {
			t.Fatalf("B span=%d want %d (no B padding, attack tease retained)", got, wantResume)
		}
	})
}

func fmtFloat(v float64) string {
	return strconv.FormatFloat(v, 'g', -1, 64)
}

func vocalWindow(t *testing.T, rate, frames int, endS float64) []byte {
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
	end := int(endS * float64(rate))
	for i := range frames {
		v := 0.0
		if i < end {
			v = 0.32 * math.Sin(2*math.Pi*220*float64(i)/float64(rate))
		}
		s := int16(math.Round(v * 32767))
		binary.LittleEndian.PutUint16(raw[44+i*4:46+i*4], le16(s))
		binary.LittleEndian.PutUint16(raw[46+i*4:48+i*4], le16(s))
	}
	return raw
}

func drumDropWindow(t *testing.T, rate, frames int, dropS float64) []byte {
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
	drop := int(dropS * float64(rate))
	for i := range frames {
		tSec := float64(i) / float64(rate)
		v := 0.06 * math.Sin(2*math.Pi*330*tSec)
		if i >= drop {
			phase := math.Mod(tSec, 0.5)
			v = 0.75 * math.Exp(-phase*24) * math.Sin(2*math.Pi*80*tSec)
		}
		s := int16(math.Round(math.Max(-1, math.Min(1, v)) * 32767))
		binary.LittleEndian.PutUint16(raw[44+i*4:46+i*4], le16(s))
		binary.LittleEndian.PutUint16(raw[46+i*4:48+i*4], le16(s))
	}
	return raw
}
