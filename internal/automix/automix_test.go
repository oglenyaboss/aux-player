//go:build linux

package automix

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPreflightAvailability(t *testing.T) {
	dir := t.TempDir()
	ck := filepath.Join(dir, "weights.th")
	if err := os.WriteFile(ck, []byte("local"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AUX_AUTOMIX_BEAT_CKPT", ck)
	t.Setenv("AUX_AUTOMIX_DEMUCS_CKPT", ck)
	for _, tool := range []string{"ffmpeg", "rubberband"} {
		path := filepath.Join(dir, tool)
		if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		//nolint:gosec // executable test stub
		if err := os.Chmod(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)
	stub := filepath.Join(dir, "python-stub")
	script := `#!/bin/sh
case "$1" in
  *automix_worker.py) echo '{"ok":true}';;
  *imports.py) echo "{\"missing\": $MISSING_JSON}";;
esac
`
	if err := os.WriteFile(stub, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	//nolint:gosec // executable test stub
	if err := os.Chmod(stub, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AUX_AUTOMIX_PYTHON", stub)

	t.Run("missing python", func(t *testing.T) {
		t.Setenv("AUX_AUTOMIX_PYTHON", filepath.Join(dir, "nope"))
		av := Preflight()
		if av.Available || !strings.Contains(av.Reason, "AUX_AUTOMIX_PYTHON") {
			t.Fatalf("availability=%+v", av)
		}
	})
	t.Run("missing imports", func(t *testing.T) {
		t.Setenv("MISSING_JSON", `["torch"]`)
		av := Preflight()
		if av.Available || !strings.Contains(av.Reason, "torch") {
			t.Fatalf("availability=%+v", av)
		}
	})
	t.Run("missing tool", func(t *testing.T) {
		t.Setenv("MISSING_JSON", `[]`)
		empty := filepath.Join(dir, "empty")
		if err := os.Mkdir(empty, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", empty)
		av := Preflight()
		if av.Available || !strings.Contains(av.Reason, "ffmpeg") {
			t.Fatalf("availability=%+v", av)
		}
	})
	t.Run("missing weights", func(t *testing.T) {
		t.Setenv("MISSING_JSON", `[]`)
		t.Setenv("AUX_AUTOMIX_BEAT_CKPT", filepath.Join(dir, "absent.ckpt"))
		av := Preflight()
		if av.Available || !strings.Contains(av.Reason, "checkpoint") {
			t.Fatalf("availability=%+v", av)
		}
	})
	t.Run("available", func(t *testing.T) {
		t.Setenv("MISSING_JSON", `[]`)
		av := Preflight()
		if !av.Available {
			t.Fatalf("availability=%+v", av)
		}
	})
}

func TestPreflightContextJoinsProbe(t *testing.T) {
	dir := testTempRoot(t)
	marker := filepath.Join(dir, "child-pid")
	t.Setenv("CHILD_PID", marker)
	t.Setenv("AUX_AUTOMIX_PYTHON", writeStub(t, dir, "py", "#!/bin/sh\nsleep 30 &\necho $! > \"$CHILD_PID\"\nwait\n"))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan Availability, 1)
	go func() { done <- PreflightContext(ctx) }()
	deadline := time.Now().Add(2 * time.Second)
	var pid int
	for time.Now().Before(deadline) {
		if raw, err := os.ReadFile(marker); err == nil { //nolint:gosec // test-owned pid file
			if _, err := fmt.Sscan(string(raw), &pid); err == nil && pid > 0 {
				break
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	if pid == 0 {
		t.Fatal("probe did not start its child")
	}
	cancel()
	select {
	case av := <-done:
		if av.Available {
			t.Fatal("canceled preflight reported available")
		}
	case <-time.After(time.Second):
		t.Fatal("preflight failed to join on cancellation")
	}
	if !waitProcessExit(pid, time.Now().Add(2*time.Second)) {
		t.Fatal("probe descendant survived cancellation")
	}
	if av := PreflightContext(ctx); av.Available || av.Reason != context.Canceled.Error() {
		t.Fatalf("already canceled probe: %+v", av)
	}
	for _, name := range tempSubdirs(t, dir) {
		if strings.HasPrefix(name, "aux-automix-preflight-") {
			t.Fatal("preflight workspace leaked")
		}
	}
}

func TestReadCachedMetaPrefersHeadAndIgnoresInvalid(t *testing.T) {
	dir := t.TempDir()
	head := featureJSON(t, "id-1", "rendition-b", "head", 44100, 1000, 0, 1000, 98.5, []float64{0, 0.5}, []float64{0}, 0, map[string]float64{})
	tail := featureJSON(t, "id-1", "rendition-a", "tail", 44100, 1000, 0, 1000, 67.0, []float64{0, 0.9}, []float64{0}, 0, map[string]float64{})
	writeFeatureFile(t, dir, head)
	writeFeatureFile(t, dir, tail)
	stale := strings.Replace(string(head), `"version":1`, `"version":99`, 1)
	if err := os.WriteFile(filepath.Join(dir, "v99-stale.json"), []byte(stale), 0o600); err != nil {
		t.Fatal(err)
	}
	oversize := filepath.Join(dir, "v1-oversize.json")
	if err := os.WriteFile(oversize, []byte(strings.Repeat("x", maxMetaBytes+1)), 0o600); err != nil {
		t.Fatal(err)
	}
	audioLeak := strings.Replace(string(head), `"catalog_id"`, `"audio":"plain_pcm","catalog_id"`, 1)
	if err := os.WriteFile(filepath.Join(dir, "v1-audio.json"), []byte(audioLeak), 0o600); err != nil {
		t.Fatal(err)
	}
	meta, ok := ReadCachedMeta(dir, "id-1")
	if !ok || meta.BPM != 98.5 || meta.Energy != -18 {
		t.Fatalf("meta=%+v ok=%v", meta, ok)
	}
	if _, ok := ReadCachedMeta(dir, "id-2"); ok {
		t.Fatal("unknown ID unexpectedly found")
	}
	for _, name := range cacheFiles(t, dir) {
		if strings.Contains(strings.ToLower(name), "wav") {
			t.Fatalf("audio-like cache file: %s", name)
		}
	}
}

func TestCachedPlanningMatchesFreshAndIsFast(t *testing.T) {
	rate := 44100
	frames := 28 * rate
	start := int64(212 * rate)
	lvA, lvB := levelsFor("clean"), levelsFor("clean")
	req, _, _ := fixtureReq(t, rate, frames, frames, start, lvA, lvB, 120, 120, 27,
		grid(28, 2), grid(28, 3), nil)
	req.B.TotalSamples = int64(240 * rate)
	res := runFixture(t, req)
	if res.AStartSample < start || res.AEndSample > start+int64(frames) || res.AEndSample <= res.AStartSample {
		t.Fatalf("A source coordinates outside tail: %+v", res)
	}
	if res.BEntrySample != 0 || res.Recipe != "clean_segue" {
		t.Fatalf("27s intro must reset to zero: %+v", res)
	}
	plan, err := PlanCached(t.Context(), CachedPlanRequest{CacheDir: req.CacheDir, A: CacheRef{"a-track", "r1"}, B: CacheRef{"b-track", "r1"}, History: req.History})
	if err != nil {
		t.Fatal(err)
	}
	if plan.Recipe != res.Recipe || plan.GapBeats != res.Plan.GapBeats || plan.GainB != res.Plan.GainB {
		t.Fatalf("cached plan differs: %+v vs %+v", plan, res.Plan)
	}
}

func TestAllSixRecipesRenderWithInvariants(t *testing.T) {
	cases := []struct {
		name    string
		want    string
		bpm     float64
		history []string
	}{
		{"airgap", "airgap_drop", 125, nil},
		{"hpf", "hpf_svf_wash", 128, []string{"airgap_drop"}},
		{"acapella", "acapella_smooth_bed", 120, nil},
		{"echo", "echo_out_djm", 120, nil},
		{"vinyl", "vinyl_brake_platter", 120, nil},
		{"clean", "clean_segue", 120, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rate := 44100
			frames := 16 * rate
			intro := 0.0
			if tc.name == "airgap" {
				intro = 4
			}
			step := 60 / tc.bpm
			down := grid(16, step*4)
			req, _, _ := fixtureReq(t, rate, frames, frames, 120*int64(rate), levelsFor(tc.name), levelsFor(tc.name), tc.bpm, tc.bpm, intro,
				down, down, tc.history)
			res := runFixture(t, req)
			if res.Recipe != tc.want {
				t.Fatalf("recipe=%s want %s candidates=%v", res.Recipe, tc.want, res.Plan.Candidates)
			}
			bridge, br := readWAVStereo(t, res.BridgePath)
			if br != rate || len(bridge[0]) != res.BridgeFrames || res.BridgeFrames <= 0 {
				t.Fatalf("bridge frames=%d rate=%d expected=%d", len(bridge[0]), br, res.BridgeFrames)
			}
			if res.DecodedPeak > peakCeiling+peakQuantizationEps || res.QA.ResidualMaxError > 1e-9 || res.QA.ResidualBeforeMax <= 0 {
				t.Fatalf("QA peak=%.4f residual=%g before=%g", res.DecodedPeak, res.QA.ResidualMaxError, res.QA.ResidualBeforeMax)
			}
			if strings.Contains(tc.name, "echo") || tc.name == "hpf" || tc.name == "airgap" || tc.name == "acapella" {
				if res.QA.WetPreCutPeak <= 0 {
					t.Fatal("pre-cut wet echo is silent")
				}
			}
			if tc.name == "vinyl" && math.Abs(res.QA.PlatterInitialSpeed-1.0) > 0.02 {
				t.Fatalf("platter initial speed %.4f", res.QA.PlatterInitialSpeed)
			}
			aLocal := int(res.AStartSample - req.A.StartSample)
			if aLocal < 0 || int64(aLocal) >= req.A.TotalSamples-req.A.StartSample {
				t.Fatalf("A start outside window: %d", aLocal)
			}
			if res.AEndSample <= res.AStartSample || res.AEndSample > req.A.TotalSamples {
				t.Fatalf("A interval %d..%d", res.AStartSample, res.AEndSample)
			}
			if res.BResumeSample < res.BEntrySample || res.BResumeSample > int64(frames) {
				t.Fatalf("B resume %d outside %d", res.BResumeSample, frames)
			}
			aWav, _ := readWAVStereoBytes(t, req.A.WAV, rate)
			bWav, _ := readWAVStereoBytes(t, req.B.WAV, rate)
			if tc.name == "hpf" {
				if jump := math.Abs(bridge[0][0] - aWav[0][aLocal]); jump > 0.02 {
					t.Fatalf("warmed SVF A-entry click %.4f", jump)
				}
			}
			startRatio := rmsRatio(bridge[0][:min(441, len(bridge[0]))], aWav[0][aLocal:min(aLocal+441, len(aWav[0]))])
			end := int(res.BResumeSample)
			endRatio := rmsRatio(bridge[0][max(0, len(bridge[0])-64):], bWav[0][max(0, end-64):end])
			for label, ratio := range map[string]float64{"A entry": startRatio, "B resume": endRatio} {
				db := 20 * math.Log10(ratio)
				if math.Abs(db) > 0.5 {
					t.Fatalf("%s level step %.2f dB", label, db)
				}
			}
			t.Logf("%s: frames=%d peak=%.3f gain=%.2f wet=%.4f", res.Recipe, res.BridgeFrames, res.DecodedPeak, res.GainB, res.QA.WetPreCutPeak)
		})
	}
}

func TestGainHeadroomAndBoundaryConflict(t *testing.T) {
	rate, frames := 44100, 16*44100
	for _, tc := range []struct {
		name        string
		aRef, bBody float64
		wantGain    float64
		aBurst      bool
		bBurst      bool
	}{
		{name: "plus4dB interior B limiting", aRef: -18, bBody: -22, wantGain: 4, bBurst: true},
		{name: "minus4dB interior A limiting", aRef: -26, bBody: -22, wantGain: -4, aBurst: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lvA, lvB := levelsFor("echo"), levelsFor("clean")
			lvA["a_ref_db"], lvB["b_body_db"] = tc.aRef, tc.bBody
			start := int64(90 * rate)
			fa := featureJSON(t, "a-track", "r1", "tail", rate, frames, start, start+int64(frames), 120, grid(16, 0.5), grid(16, 2), 0, lvA)
			fb := featureJSON(t, "b-track", "r1", "head", rate, frames, 0, int64(frames), 120, grid(16, 0.5), grid(16, 2), 0, lvB)
			var aBursts, bBursts []wavRegion
			if tc.aBurst {
				aBursts = []wavRegion{{int(13.5 * float64(rate)), int(13.52 * float64(rate)), 0.95}}
			}
			if tc.bBurst {
				bBursts = []wavRegion{{int(0.4 * float64(rate)), int(0.42 * float64(rate)), 0.8}}
			}
			req := Req{
				A:        Input{makeWAVRegions(t, rate, frames, 0.2, aBursts), "a-track", "r1", start, start + int64(frames)},
				B:        Input{makeWAVRegions(t, rate, frames, 0.2, bBursts), "b-track", "r1", 0, int64(frames)},
				CacheDir: t.TempDir(), fixtureA: fa, fixtureB: fb,
			}
			res := runFixture(t, req)
			if math.Abs(20*math.Log10(res.GainB)-tc.wantGain) > 0.05 {
				t.Fatalf("requested %+gdB gain became %.4f", tc.wantGain, res.GainB)
			}
			if !res.QA.HeadroomLimited || res.QA.RawRenderPeak <= peakCeiling {
				t.Fatalf("test did not drive limiting: raw=%.4f limited=%v", res.QA.RawRenderPeak, res.QA.HeadroomLimited)
			}
			if res.DecodedPeak > peakCeiling+peakQuantizationEps {
				t.Fatalf("decoded peak %.4f above ceiling", res.DecodedPeak)
			}
			bridge, _ := readWAVStereo(t, res.BridgePath)
			aWav, _ := readWAVStereoBytes(t, req.A.WAV, rate)
			bWav, _ := readWAVStereoBytes(t, req.B.WAV, rate)
			aLocal := int(res.AStartSample - req.A.StartSample)
			end := int(res.BResumeSample)
			for label, ratio := range map[string]float64{
				"A entry":  peakRatio(bridge[0][:44], aWav[0][aLocal:aLocal+44]),
				"B return": peakRatio(bridge[0][len(bridge[0])-16:], bWav[0][end-16:end]),
			} {
				if db := 20 * math.Log10(ratio); math.Abs(db) > 0.5 {
					t.Fatalf("%s step %.2f dB", label, db)
				}
			}
			maxJump := 0.0
			for i := len(bridge[0]) - res.QA.ReturnRampFrames; i < len(bridge[0])-1; i++ {
				maxJump = math.Max(maxJump, math.Abs(bridge[0][i+1]-bridge[0][i]))
			}
			if res.QA.ReturnRampFrames < 441 || maxJump > 0.01 {
				t.Fatalf("B return ramp frames=%d max adjacent step=%.4f", res.QA.ReturnRampFrames, maxJump)
			}
			t.Logf("%s: gain=%.3f raw=%.4f decoded=%.4f ramp=%d", tc.name, res.GainB, res.QA.RawRenderPeak, res.DecodedPeak, res.QA.ReturnRampFrames)
		})
	}

	start := int64(100 * rate)
	lv := levelsFor("clean")
	loud := makeConstantWAV(t, rate, frames, 0.92)
	fa := featureJSON(t, "a-track", "r1", "tail", rate, frames, start, start+int64(frames), 120, []float64{0, 0.5, 1}, []float64{1}, 0, lv)
	fb := featureJSON(t, "b-track", "r1", "head", rate, frames, 0, int64(frames), 120, []float64{0, 0.5, 1}, []float64{1}, 0, lv)
	conflict := Req{A: Input{makeWAV(t, rate, frames, false), "a-track", "r1", start, start + int64(frames)}, B: Input{loud, "b-track", "r1", 0, int64(frames)}, CacheDir: t.TempDir(), fixtureA: fa, fixtureB: fb}
	if _, err := PlanAndRender(t.Context(), conflict); err == nil || !strings.Contains(err.Error(), "boundary exceeds ceiling") || !errors.Is(err, ErrPeakB) {
		t.Fatalf("loud unprocessed boundary should be refused as peak_b: %v", err)
	}
}

func TestRenderFailurePeakCodes(t *testing.T) {
	rate, frames := 44100, 16*44100
	loudA := makeConstantWAV(t, rate, frames, 0.92)
	quiet := makeWAV(t, rate, frames, false)
	start := int64(100 * rate)
	lv := levelsFor("clean")
	fa := featureJSON(t, "a-track", "r1", "tail", rate, frames, start, start+int64(frames), 120, []float64{0, 0.5, 1}, []float64{1}, 0, lv)
	fb := featureJSON(t, "b-track", "r1", "head", rate, frames, 0, int64(frames), 120, []float64{0, 0.5, 1}, []float64{1}, 0, lv)
	for _, tc := range []struct {
		name     string
		req      Req
		want     string
		sentinel error
		other    error
		substr   string
	}{
		{name: "loud B boundary", req: Req{A: Input{quiet, "a-track", "r1", start, start + int64(frames)}, B: Input{loudA, "b-track", "r1", 0, int64(frames)}, CacheDir: t.TempDir(), fixtureA: fa, fixtureB: fb}, want: "peak_b", sentinel: ErrPeakB, other: ErrPeakA, substr: "boundary exceeds ceiling"},
		{name: "loud A entry", req: Req{A: Input{loudA, "a-track", "r1", start, start + int64(frames)}, B: Input{quiet, "b-track", "r1", 0, int64(frames)}, CacheDir: t.TempDir(), fixtureA: fa, fixtureB: fb}, want: "peak_a", sentinel: ErrPeakA, other: ErrPeakB, substr: "unprocessed A entry exceeds ceiling"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := PlanAndRender(t.Context(), tc.req)
			if err == nil || !errors.Is(err, tc.sentinel) || errors.Is(err, tc.other) {
				t.Fatalf("want %s refusal, got %v", tc.want, err)
			}
			if code, ok := RenderFailureCode(err); !ok || code != tc.want {
				t.Fatalf("code=%q ok=%v want %q err=%v", code, ok, tc.want, err)
			}
			if !strings.Contains(err.Error(), tc.substr) {
				t.Fatalf("missing %q in %v", tc.substr, err)
			}
			if strings.Contains(err.Error(), "Traceback") {
				t.Fatalf("traceback leaked in %v", err)
			}
		})
	}
}

func TestRenderFailureCodeAllowlist(t *testing.T) {
	err := workerRenderError(workerResponse{Error: "boom", ErrorCode: "SENTINEL_SECRET peak_b"})
	if !errors.Is(err, ErrWorkerError) || errors.Is(err, ErrPeakB) {
		t.Fatalf("unknown code should be worker_error: %v", err)
	}
	if code, ok := RenderFailureCode(err); !ok || code != "worker_error" {
		t.Fatalf("code=%q ok=%v", code, ok)
	}
	if !strings.Contains(err.Error(), "boom") {
		t.Fatalf("original error lost: %v", err)
	}
	if _, ok := RenderFailureCode(errors.New("SENTINEL_SECRET peak_b")); ok {
		t.Fatal("plain error text must not be classified")
	}
}

func TestSuccessfulResultCleanupLeavesOnlyMetadata(t *testing.T) {
	rate, frames := 44100, 4*44100
	req, _, _ := fixtureReq(t, rate, frames, frames, 50*int64(rate), levelsFor("clean"), levelsFor("clean"), 120, 120, 0,
		grid(4, 2), grid(4, 2), nil)
	res := runFixture(t, req)
	before := cacheFiles(t, req.CacheDir)
	if len(before) != 2 {
		t.Fatalf("cache files=%v", before)
	}
	workDir := filepath.Dir(res.BridgePath)
	if err := res.Cleanup(); err != nil {
		t.Fatal(err)
	}
	if err := res.Cleanup(); err != nil {
		t.Fatalf("second cleanup: %v", err)
	}
	if res.BridgePath != "" || pathExists(workDir) {
		t.Fatalf("bridge workspace survived cleanup: %s", workDir)
	}
	if after := cacheFiles(t, req.CacheDir); len(after) != len(before) {
		t.Fatalf("cache changed after cleanup: %v -> %v", before, after)
	}
}

func TestSparseGridEligibilityAndCooldown(t *testing.T) {
	rate := 44100
	frames := 28 * rate
	t.Run("sparse A and B outside cutoff", func(t *testing.T) {
		req, _, _ := fixtureReq(t, rate, frames, frames, 212*int64(rate), levelsFor("vinyl"), levelsFor("clean"), 120, 120, 27,
			[]float64{2, 6}, []float64{9, 11}, nil)
		res := runFixture(t, req)
		if res.AEndSample < req.A.StartSample+10*int64(rate) || res.AEndSample > req.A.TotalSamples {
			t.Fatalf("sparse grid must fall back inside final 18s: end=%d total=%d", res.AEndSample, req.A.TotalSamples)
		}
		if res.BEntrySample != 0 || res.BResumeSample > 8*int64(rate) {
			t.Fatalf("reset/drop bound violated: entry=%d resume=%d", res.BEntrySample, res.BResumeSample)
		}
	})
	for _, tc := range []struct {
		bpm   float64
		beats int
	}{
		{114, 2}, {125, 3},
	} {
		t.Run(fmt.Sprintf("airgap_bpm_%g", tc.bpm), func(t *testing.T) {
			step := 60 / tc.bpm
			beatsA := grid(28, step)
			downA := grid(28, step*4)
			beatsB := grid(28, step)
			downB := grid(28, step*4)
			req, _, _ := fixtureReq(t, rate, frames, frames, 100*int64(rate), levelsFor("airgap"), levelsFor("airgap"), tc.bpm, tc.bpm, 4,
				downA, downB, nil)
			res := runFixture(t, req)
			if res.Recipe != "airgap_drop" {
				t.Fatalf("recipe=%s candidates=%v", res.Recipe, res.Plan.Candidates)
			}
			if res.Plan.GapBeats != tc.beats {
				t.Fatalf("bpm %g gap beats=%d want %d", tc.bpm, res.Plan.GapBeats, tc.beats)
			}
			if res.BEntrySample > 8*int64(rate) {
				t.Fatalf("drop beyond 8s: %d", res.BEntrySample)
			}
			_ = beatsA
			_ = beatsB
		})
	}
	t.Run("incompatible hpf", func(t *testing.T) {
		req, _, _ := fixtureReq(t, rate, frames, frames, 100*int64(rate), levelsFor("hpf"), levelsFor("clean"), 120, 145, 4,
			grid(28, 2), grid(28, 60.0/145*4), nil)
		res := runFixture(t, req)
		if res.Recipe == "hpf_svf_wash" || res.Recipe == "airgap_drop" {
			t.Fatalf("incompatible BPM selected %s", res.Recipe)
		}
	})
	t.Run("cooldown penalizes recent recipe", func(t *testing.T) {
		newReq := func(history []string) Req {
			req, _, _ := fixtureReq(t, rate, frames, frames, 100*int64(rate), levelsFor("airgap"), levelsFor("airgap"), 125, 125, 4,
				grid(28, 240.0/125), grid(28, 240.0/125), history)
			return req
		}
		first := runFixture(t, newReq(nil))
		repeat := runFixture(t, newReq([]string{"airgap_drop", "echo_out_djm"}))
		if first.Recipe != "airgap_drop" || repeat.Recipe == "airgap_drop" {
			t.Fatalf("cooldown: first=%s repeat=%s", first.Recipe, repeat.Recipe)
		}
	})
}

func TestEdgeFixtures(t *testing.T) {
	cases := []struct {
		name    string
		rate    int
		framesA int
		framesB int
		downA   []float64
		downB   []float64
		silent  bool
	}{
		{"short 4s", 44100, 4 * 44100, 4 * 44100, []float64{1}, []float64{1}, false},
		{"one beat", 44100, 10 * 44100, 10 * 44100, []float64{2}, []float64{2}, false},
		{"no grid", 44100, 10 * 44100, 10 * 44100, nil, nil, false},
		{"10ms B", 44100, 10 * 44100, 441, []float64{2}, nil, false},
		{"acapella at EOF", 44100, 4 * 44100, 4 * 44100, []float64{3}, []float64{1}, false},
		{"48k", 48000, 5 * 48000, 5 * 48000, []float64{2}, []float64{2}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			start := int64(100 * tc.rate)
			total := start + int64(tc.framesA)
			lvA, lvB := levelsFor("acapella"), levelsFor("clean")
			if tc.name == "acapella at EOF" {
				lvB = levelsFor("acapella")
			}
			aw := makeWAV(t, tc.rate, tc.framesA, tc.silent)
			bw := makeWAV(t, tc.rate, tc.framesB, tc.silent)
			bpm := 120.0
			fa := featureJSON(t, "a-track", "r1", "tail", tc.rate, tc.framesA, start, total, bpm, grid(float64(tc.framesA)/float64(tc.rate), 0.5), tc.downA, 0, lvA)
			fb := featureJSON(t, "b-track", "r1", "head", tc.rate, tc.framesB, 0, int64(tc.framesB), bpm, grid(float64(tc.framesB)/float64(tc.rate), 0.5), tc.downB, 0, lvB)
			req := Req{A: Input{aw, "a-track", "r1", start, total}, B: Input{bw, "b-track", "r1", 0, int64(tc.framesB)}, CacheDir: t.TempDir(), fixtureA: fa, fixtureB: fb}
			res, err := PlanAndRender(t.Context(), req)
			if err != nil {
				if !musicalNoTransition(err) {
					t.Fatalf("unexpected render error: %v", err)
				}
				t.Logf("musical no-transition: %v", err)
				return
			}
			t.Cleanup(func() { _ = res.Cleanup() })
			if res.SampleRate != tc.rate || res.BridgeFrames <= 0 || res.BResumeSample > int64(tc.framesB) {
				t.Fatalf("result=%+v framesB=%d", res, tc.framesB)
			}
			bridge, rate := readWAVStereo(t, res.BridgePath)
			if rate != tc.rate || len(bridge[0]) != res.BridgeFrames {
				t.Fatalf("bridge frames=%d expected=%d rate=%d", len(bridge[0]), res.BridgeFrames, rate)
			}
		})
	}
	t.Run("silence reports unrenderable", func(t *testing.T) {
		rate, frames := 44100, 4*44100
		start := int64(100 * rate)
		lv := levelsFor("clean")
		fa := featureJSON(t, "a-track", "r1", "tail", rate, frames, start, start+int64(frames), 120, []float64{0}, []float64{1}, 0, lv)
		fb := featureJSON(t, "b-track", "r1", "head", rate, frames, 0, int64(frames), 120, []float64{0}, []float64{1}, 0, lv)
		req := Req{A: Input{makeWAV(t, rate, frames, true), "a-track", "r1", start, start + int64(frames)}, B: Input{makeWAV(t, rate, frames, true), "b-track", "r1", 0, int64(frames)}, CacheDir: t.TempDir(), fixtureA: fa, fixtureB: fb}
		res, err := PlanAndRender(t.Context(), req)
		if err != nil {
			if !musicalNoTransition(err) {
				t.Fatalf("unexpected render error: %v", err)
			}
			t.Logf("silence no-transition: %v", err)
			return
		}
		t.Cleanup(func() { _ = res.Cleanup() })
		if res.Recipe != "clean_segue" || res.BridgeFrames <= 0 {
			t.Fatalf("silence must clean-segue: %+v", res)
		}
	})
}

func TestCancellationKillsProcessGroupAndCleansFiles(t *testing.T) {
	root := testTempRoot(t)
	cacheDir := t.TempDir()
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pids")
	t.Setenv("PID_FILE", pidFile)
	stub := filepath.Join(dir, "python-stub")
	script := `#!/bin/sh
python3 -c 'import subprocess,os,time; p=subprocess.Popen(["sleep","300"]); open(os.environ["PID_FILE"],"w").write(str(os.getpid())+" "+str(p.pid)); time.sleep(300)' &
sleep 20
exec python3 "$1"
`
	if err := os.WriteFile(stub, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	//nolint:gosec // executable test stub
	if err := os.Chmod(stub, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AUX_AUTOMIX_PYTHON", stub)
	rate, frames := 44100, 2*44100
	lv := levelsFor("clean")
	fa := featureJSON(t, "a-track", "r1", "tail", rate, frames, 0, int64(frames), 120, []float64{0, 0.5, 1}, []float64{0}, 0, lv)
	fb := featureJSON(t, "b-track", "r1", "head", rate, frames, 0, int64(frames), 120, []float64{0, 0.5, 1}, []float64{0}, 0, lv)
	req := Req{A: Input{makeWAV(t, rate, frames, false), "a-track", "r1", 0, int64(frames)}, B: Input{makeWAV(t, rate, frames, false), "b-track", "r1", 0, int64(frames)}, CacheDir: cacheDir, fixtureA: fa, fixtureB: fb}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		_, err := PlanAndRender(ctx, req)
		done <- err
	}()
	var pids []int
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		raw, err := os.ReadFile(pidFile) //nolint:gosec // test-owned pid file
		if err == nil && len(raw) > 0 {
			for s := range strings.FieldsSeq(string(raw)) {
				var pid int
				if _, err := fmt.Sscan(s, &pid); err == nil {
					pids = append(pids, pid)
				}
			}
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(pids) != 2 {
		t.Fatalf("fake worker did not fork a grandchild: %v", pids)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error=%v want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not stop after cancellation")
	}
	for _, pid := range pids {
		if !waitProcessExit(pid, time.Now().Add(2*time.Second)) {
			t.Fatalf("pid %d survived cancellation", pid)
		}
	}
	for _, dirName := range tempSubdirs(t, root) {
		if strings.HasPrefix(dirName, "aux-automix-") {
			t.Fatalf("workspace survived cancellation: %s", dirName)
		}
	}
	if files := cacheFiles(t, cacheDir); len(files) != 0 {
		t.Fatalf("partial metadata published: %v", files)
	}
}

func TestCleanupStaleSkipsLiveJobs(t *testing.T) {
	root := t.TempDir()
	stale := filepath.Join(root, "aux-automix-stale")
	live := filepath.Join(root, "aux-automix-live")
	for _, dir := range []string{stale, live} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	owned, err := currentOwner()
	if err != nil {
		t.Fatal(err)
	}
	staleOwner, _ := json.Marshal(processOwner{PID: 999999, Start: owned.Start})
	_ = os.WriteFile(filepath.Join(stale, "owner.json"), staleOwner, 0o600)
	emptyOwner := filepath.Join(root, "aux-automix-empty")
	if err := os.Mkdir(emptyOwner, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(emptyOwner, "owner.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	liveOwner, _ := json.Marshal(owned)
	_ = os.WriteFile(filepath.Join(live, "owner.json"), liveOwner, 0o600)
	if err := CleanupStale(root); err != nil {
		t.Fatal(err)
	}
	if pathExists(stale) {
		t.Fatal("stale workspace was not removed")
	}
	if !pathExists(live) {
		t.Fatal("live workspace was removed")
	}
	if !pathExists(emptyOwner) {
		t.Fatal("ownerless workspace was removed")
	}
}

func waitProcessExit(pid int, deadline time.Time) bool {
	for {
		owner, err := processIdentity(pid)
		if err != nil || owner.State == "Z" || owner.State == "X" {
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
}
