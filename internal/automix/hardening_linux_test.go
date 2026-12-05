//go:build linux

package automix

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func writeStub(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	//nolint:gosec // executable test stub
	if err := os.Chmod(path, 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLocalSetupResolvesRelativeCheckpointsBeforeChdir(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"beat-local.ckpt", "demucs-local.th"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("local"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	bin := filepath.Join(root, "bin")
	if err := os.Mkdir(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tool := range []string{"ffmpeg", "rubberband"} {
		writeStub(t, bin, tool, "#!/bin/sh\nexit 0\n")
	}
	t.Setenv("PATH", bin)
	t.Setenv("AUX_AUTOMIX_BEAT_CKPT", "beat-local.ckpt")
	t.Setenv("AUX_AUTOMIX_DEMUCS_CKPT", "demucs-local.th")
	marker := filepath.Join(root, "worker-started")
	t.Setenv("AUX_AUTOMIX_PYTHON", writeStub(t, root, "py", "#!/bin/sh\ntouch \""+marker+"\"\n"))
	previous, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(root); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(previous) })
	beat, demucs, err := localSetup(false)
	if err != nil {
		t.Fatal(err)
	}
	if beat != filepath.Join(root, "beat-local.ckpt") || demucs != filepath.Join(root, "demucs-local.th") {
		t.Fatalf("checkpoints not resolved before cwd change: %q %q", beat, demucs)
	}
	if pathExists(marker) {
		t.Fatal("local setup started a worker")
	}
	if err := os.Remove(filepath.Join(root, "beat-local.ckpt")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := localSetup(false); err == nil || !strings.Contains(err.Error(), "checkpoint") {
		t.Fatalf("missing checkpoint accepted: %v", err)
	}
	if pathExists(marker) {
		t.Fatal("missing checkpoint started a worker")
	}
}

func TestContextCancellationIsPromptOnEveryPath(t *testing.T) {
	dir := t.TempDir()
	feature := featureJSON(t, "a", "r", "tail", 44100, 44100, 0, 44100, 120, []float64{0}, []float64{0}, 0, levelsFor("clean"))
	writeFeatureFile(t, dir, feature)
	head := featureJSON(t, "b", "r", "head", 44100, 44100, 0, 44100, 120, []float64{0}, []float64{0}, 0, levelsFor("clean"))
	writeFeatureFile(t, dir, head)
	ref := CacheRef{"a", "r"}
	refB := CacheRef{"b", "r"}

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	start := time.Now()
	if _, err := PlanCached(canceled, CachedPlanRequest{CacheDir: dir, A: ref, B: refB}); !errors.Is(err, context.Canceled) {
		t.Fatalf("already canceled PlanCached: %v", err)
	}
	if time.Since(start) > 100*time.Millisecond {
		t.Fatalf("already canceled PlanCached took %s", time.Since(start))
	}

	marker := filepath.Join(dir, "started")
	t.Setenv("AUX_AUTOMIX_PYTHON", writeStub(t, dir, "py", "#!/bin/sh\ntouch \""+marker+"\"\nsleep 1\n"))
	ctx, cancel2 := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel2()
	start = time.Now()
	_, err := PlanCached(ctx, CachedPlanRequest{CacheDir: dir, A: ref, B: refB})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("in-flight PlanCached error=%v", err)
	}
	if elapsed := time.Since(start); elapsed > 300*time.Millisecond {
		t.Fatalf("in-flight cancellation took %s", elapsed)
	}
	if !pathExists(marker) {
		t.Fatal("in-flight worker was not started")
	}
}

func TestWorkerErrorAfterForkLeavesNoDescendantOrWAV(t *testing.T) {
	root := testTempRoot(t)
	pidFile := filepath.Join(root, "child-pid")
	t.Setenv("CHILD_PID", pidFile)
	t.Setenv("AUX_AUTOMIX_PYTHON", writeStub(t, root, "py", "#!/bin/sh\nsleep 8 </dev/null >/dev/null 2>&1 &\necho $! > \"$CHILD_PID\"\nexit 1\n"))
	rate := 44100
	frames := 2 * rate
	lv := levelsFor("clean")
	fa := featureJSON(t, "a-track", "r1", "tail", rate, frames, 0, int64(frames), 120, []float64{0, 0.5}, []float64{0}, 0, lv)
	fb := featureJSON(t, "b-track", "r1", "head", rate, frames, 0, int64(frames), 120, []float64{0, 0.5}, []float64{0}, 0, lv)
	req := Req{
		A:        Input{makeWAV(t, rate, frames, false), "a-track", "r1", 0, int64(frames)},
		B:        Input{makeWAV(t, rate, frames, false), "b-track", "r1", 0, int64(frames)},
		fixtureA: fa, fixtureB: fb,
	}
	if _, err := PlanAndRender(t.Context(), req); err == nil {
		t.Fatal("worker failure unexpectedly succeeded")
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && !pathExists(pidFile) {
		time.Sleep(10 * time.Millisecond)
	}
	var pid int
	if _, err := fmt.Fscan(strings.NewReader(readFileString(t, pidFile)), &pid); err != nil || pid <= 0 {
		t.Fatalf("no helper pid: %v", err)
	}
	for time.Now().Before(deadline) && pidAlive(t, pid) {
		time.Sleep(10 * time.Millisecond)
	}
	if pidAlive(t, pid) {
		t.Fatalf("helper pid %d survived worker error", pid)
	}
	for _, name := range tempSubdirs(t, root) {
		if strings.HasPrefix(name, "aux-automix-") {
			entries, err := os.ReadDir(filepath.Join(root, name))
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range entries {
				if strings.HasSuffix(e.Name(), ".wav") {
					t.Fatalf("private WAV survived: %s/%s", name, e.Name())
				}
			}
		}
	}
}

func readFileString(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path) //nolint:gosec // test-owned pid file
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

const fakeWorkerTemplate = `#!/usr/bin/env python3
import json, os, struct, sys, wave
req = json.load(sys.stdin)
mode = os.environ.get("FAKE_MODE", "ok")
if mode != "missing":
    rate = int(os.environ.get("FAKE_RATE", req["sample_rate"]))
    frames = int(os.environ.get("FAKE_FRAMES", "100"))
    amp = float(os.environ.get("FAKE_AMP", "0.2"))
    value = int(round(amp * 32767))
    with wave.open(req["bridge_wav"], "wb") as out:
        out.setnchannels(2)
        out.setsampwidth(2)
        out.setframerate(rate)
        out.writeframes(struct.pack("<hh", value, value) * frames)
recipe = os.environ.get("FAKE_RECIPE", "clean_segue")
peak = float(os.environ.get("FAKE_PEAK", "0.20001220703125"))
result = {"ok": True, "sample_rate": req["sample_rate"], "bridge_frames": int(os.environ.get("FAKE_REPORT_FRAMES", "100")),
          "a_local_start": 0, "a_local_end": 100, "b_entry": 0, "b_resume": 100,
          "recipe": recipe, "gain_b": 1.0, "decoded_peak": peak,
          "qa": {"residual_max_error": 0.0, "wet_pre_cut_peak": 0.0, "platter_initial_speed": 0.0},
          "plan": {"recipe": recipe, "gain_b": 1.0}, "features": req["features"], "timings": {}}
print(json.dumps(result))
`

func fakeWorkerReq(t *testing.T, dir string, stub string) Req {
	t.Helper()
	rate := 44100
	frames := rate
	lv := levelsFor("clean")
	fa := featureJSON(t, "a-track", "r1", "tail", rate, frames, 0, int64(frames), 120, []float64{0}, []float64{0}, 0, lv)
	fb := featureJSON(t, "b-track", "r1", "head", rate, frames, 0, int64(frames), 120, []float64{0}, []float64{0}, 0, lv)
	t.Setenv("AUX_AUTOMIX_PYTHON", stub)
	return Req{
		A:        Input{makeWAV(t, rate, frames, false), "a-track", "r1", 0, int64(frames)},
		B:        Input{makeWAV(t, rate, frames, false), "b-track", "r1", 0, int64(frames)},
		CacheDir: t.TempDir(), fixtureA: fa, fixtureB: fb,
	}
}

func TestBridgeFileIsTrustedOverWorkerStatus(t *testing.T) {
	cases := []struct {
		name    string
		env     map[string]string
		want    string
		success bool
	}{
		{"valid", nil, "", true},
		{"missing bridge", map[string]string{"FAKE_MODE": "missing", "FAKE_REPORT_FRAMES": "900000000"}, "bridge", false},
		{"wrong rate", map[string]string{"FAKE_RATE": "48000"}, "bridge format mismatch", false},
		{"wrong frames", map[string]string{"FAKE_FRAMES": "101"}, "bridge size", false},
		{"wrong peak", map[string]string{"FAKE_PEAK": "0.9"}, "reported decoded peak", false},
		{"unknown recipe", map[string]string{"FAKE_RECIPE": "oops"}, "unknown recipe", false},
		{"loud bridge", map[string]string{"FAKE_AMP": "0.92", "FAKE_PEAK": "0.91998291015625"}, "above ceiling", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			stub := writeStub(t, dir, "py", fakeWorkerTemplate)
			req := fakeWorkerReq(t, dir, stub)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			res, err := PlanAndRender(t.Context(), req)
			if tc.success {
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = res.Cleanup() })
				if res.DecodedPeak <= 0 || res.DecodedPeak > peakCeiling+peakQuantizationEps {
					t.Fatalf("measured peak %.4f", res.DecodedPeak)
				}
				if len(cacheFiles(t, req.CacheDir)) != 2 {
					t.Fatalf("metadata not published: %v", cacheFiles(t, req.CacheDir))
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err=%v want %q", err, tc.want)
			}
			if files := cacheFiles(t, req.CacheDir); len(files) != 0 {
				t.Fatalf("partial metadata published: %v", files)
			}
		})
	}
}

func TestCacheLinksFIFOsAndOverflowFailClosed(t *testing.T) {
	dir := t.TempDir()
	good := featureJSON(t, "a", "r", "tail", 44100, 44100, 0, 44100, 120, []float64{0}, []float64{0}, 0, levelsFor("clean"))
	target := filepath.Join(dir, featureName("a", "r", "tail"))
	writeFeatureFile(t, dir, good)
	link := filepath.Join(dir, "v1-link.json")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, err := readBoundedRegular(link, maxMetaBytes); err == nil {
		t.Fatal("symlink cache entry accepted")
	}
	fifo := filepath.Join(dir, "v1-fifo.json")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := readBoundedRegular(fifo, maxMetaBytes)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("FIFO cache entry accepted")
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("FIFO open blocked")
	}
	bridgeLink := filepath.Join(dir, "bridge-link.wav")
	if err := os.Symlink(target, bridgeLink); err != nil {
		t.Fatal(err)
	}
	if _, err := validateBridgeFile(bridgeLink, 44100, 44100); err == nil {
		t.Fatal("symlink bridge accepted")
	}
	stub := writeStub(t, dir, "py", fmt.Sprintf("#!/usr/bin/env python3\nprint('{\"ok\":true}'.ljust(%d)+'NOT_JSON')\n", maxWorkerOutput))
	t.Setenv("AUX_AUTOMIX_PYTHON", stub)
	var resp workerResponse
	err := runWorker(t.Context(), "unused", dir, workerRequest{Mode: "plan", Workdir: dir, Threads: 3}, &resp)
	if err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("overflow response accepted: ok=%v err=%v", resp.OK, err)
	}
}

func TestOversizedCachedHistoryRejectedBeforeWorker(t *testing.T) {
	dir := t.TempDir()
	for _, window := range []string{"tail", "head"} {
		id := "a"
		if window == "head" {
			id = "b"
		}
		writeFeatureFile(t, dir, featureJSON(t, id, "r", window, 44100, 44100, 0, 44100, 120, []float64{0}, []float64{0}, 0, levelsFor("clean")))
	}
	marker := filepath.Join(dir, "started")
	t.Setenv("AUX_AUTOMIX_PYTHON", writeStub(t, dir, "py", "#!/bin/sh\ntouch \""+marker+"\"\n"))
	_, err := PlanCached(t.Context(), CachedPlanRequest{
		CacheDir: dir, A: CacheRef{"a", "r"}, B: CacheRef{"b", "r"},
		History: []string{strings.Repeat("x", 4<<20)},
	})
	if err == nil || !strings.Contains(err.Error(), "history") {
		t.Fatalf("oversize history accepted: %v", err)
	}
	if pathExists(marker) {
		t.Fatal("rejected request started a worker")
	}
}

func TestRenderRejectsOversizedBWindowBeforeWorker(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "started")
	t.Setenv("AUX_AUTOMIX_PYTHON", writeStub(t, dir, "py", "#!/bin/sh\ntouch \""+marker+"\"\n"))
	rate := 44100
	req := Req{
		A: Input{makeWAV(t, rate, rate, false), "a", "r", 0, int64(rate)},
		B: Input{makeWAV(t, rate, rate, false), "b", "r", 0, 1},
	}
	if _, err := PlanAndRender(t.Context(), req); err == nil || !strings.Contains(err.Error(), "head") {
		t.Fatalf("oversized B accepted: %v", err)
	}
	if pathExists(marker) {
		t.Fatal("rejected B window started a worker")
	}
}

func TestDuplicateDataChunkRejectedBeforeWorker(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "started")
	t.Setenv("AUX_AUTOMIX_PYTHON", writeStub(t, dir, "py", "#!/bin/sh\ntouch \""+marker+"\"\n"))
	rate := 44100
	a := makeWAV(t, rate, rate, false)
	a = append(a, []byte("data\x04\x00\x00\x00\x00\x00\x00\x00")...)
	binary.LittleEndian.PutUint32(a[4:8], uint32(len(a)-8)) //nolint:gosec // test fixture size
	req := Req{A: Input{a, "a", "r", 0, int64(rate)}, B: Input{makeWAV(t, rate, rate, false), "b", "r", 0, int64(rate)}}
	if _, err := PlanAndRender(t.Context(), req); err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Fatalf("duplicate data chunk accepted: %v", err)
	}
	if pathExists(marker) {
		t.Fatal("ambiguous WAV started a worker")
	}
}

func TestJSONFeaturesAreArraysNotNull(t *testing.T) {
	raw := featureJSON(t, "a", "r", "tail", 44100, 44100, 0, 44100, 120, nil, nil, 0, nil)
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"beats", "downbeats"} {
		if string(fields[key]) != "[]" {
			t.Fatalf("%s=%s", key, fields[key])
		}
	}
}
