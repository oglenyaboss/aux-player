package automix

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCacheRejectsNonSchemaAndMismatchedIdentity(t *testing.T) {
	dir := t.TempDir()
	good := featureJSON(t, "a-track", "r1", "tail", 44100, 44100, 0, 44100, 120,
		[]float64{0, 0.5}, []float64{0}, 0, levelsFor("clean"))
	writeFeatureFile(t, dir, good)
	path := filepath.Join(dir, featureName("a-track", "r1", "tail"))
	before, err := os.ReadFile(path) //nolint:gosec // test-owned cache path
	if err != nil {
		t.Fatal(err)
	}
	injected := strings.Replace(string(good), `"levels":{`, `"levels":{"pcm":[1,2],`, 1)
	if err := writeFeature(dir, json.RawMessage(injected)); err == nil {
		t.Fatal("nested non-schema feature accepted")
	}
	after, err := os.ReadFile(path) //nolint:gosec // test-owned cache path
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("invalid write replaced cache entry: %v", err)
	}
	nested := strings.Replace(string(good), `"bpm":120`, `"bpm":120,"extra":{"pcm":[1]}`, 1)
	if _, err := parseFeature([]byte(nested)); err == nil {
		t.Fatal("unknown top-level field accepted")
	}
	mismatch := strings.Replace(string(good), `"catalog_id":"a-track"`, `"catalog_id":"other"`, 1)
	if _, err := readFeature(dir, CacheRef{"a-track", "r1"}, "tail"); err != nil {
		t.Fatal(err)
	}
	if err := writeFeatures(dir, []cacheWrite{{ref: CacheRef{"a-track", "r1"}, data: json.RawMessage(mismatch)}}); err == nil {
		t.Fatal("identity mismatch accepted")
	}
	after, err = os.ReadFile(path) //nolint:gosec // test-owned cache path
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("mismatched write replaced cache entry: %v", err)
	}
}

func TestCacheBoundedReadsRejectOversizeAndLinks(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, featureName("a", "r", "tail"))
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, 16<<20); err != nil {
		t.Fatal(err)
	}
	if _, err := readFeature(dir, CacheRef{"a", "r"}, "tail"); err == nil {
		t.Fatal("oversize cache entry accepted")
	}
	if meta, ok := ReadCachedMeta(dir, "a"); ok || meta != (TrackMeta{}) {
		t.Fatalf("oversize cache entry used: %+v ok=%v", meta, ok)
	}
}

func TestReadCachedMetaPrefersUsableTempo(t *testing.T) {
	dir := t.TempDir()
	badHead := featureJSON(t, "id", "z", "head", 44100, 44100, 0, 44100, 999, nil, nil, 0, nil)
	goodTail := featureJSON(t, "id", "a", "tail", 44100, 44100, 0, 44100, 67, nil, nil, 0, nil)
	writeFeatureFile(t, dir, badHead)
	writeFeatureFile(t, dir, goodTail)
	meta, ok := ReadCachedMeta(dir, "id")
	if !ok || meta.BPM != 67 || meta.Energy != -18 {
		t.Fatalf("usable tail lost: %+v ok=%v", meta, ok)
	}
	goodHead := featureJSON(t, "id", "z", "head", 44100, 44100, 0, 44100, 100, nil, nil, 0, nil)
	writeFeatureFile(t, dir, goodHead)
	meta, ok = ReadCachedMeta(dir, "id")
	if !ok || meta.BPM != 100 {
		t.Fatalf("usable head did not win: %+v ok=%v", meta, ok)
	}
}

func TestParseWAVRejectsAmbiguousChunks(t *testing.T) {
	base := makeWAV(t, 44100, 16, false)
	if _, _, err := parseWAV(base); err != nil {
		t.Fatal(err)
	}
	duplicate := append(append([]byte(nil), base...), []byte("data\x04\x00\x00\x00\x00\x00\x00\x00")...)
	binary.LittleEndian.PutUint32(duplicate[4:8], uint32(len(duplicate)-8)) //nolint:gosec // test fixture size
	if _, _, err := parseWAV(duplicate); err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Fatalf("duplicate data chunk accepted: %v", err)
	}
	unsupported := append(append([]byte(nil), base...), []byte("JUNK\x00\x00\x00\x00")...)
	binary.LittleEndian.PutUint32(unsupported[4:8], uint32(len(unsupported)-8)) //nolint:gosec // test fixture size
	if _, _, err := parseWAV(unsupported); err == nil || !strings.Contains(err.Error(), "unsupported") {
		t.Fatalf("unsupported chunk accepted: %v", err)
	}
	wrongSize := append([]byte(nil), base...)
	binary.LittleEndian.PutUint32(wrongSize[4:8], 1)
	if _, _, err := parseWAV(wrongSize); err == nil {
		t.Fatal("RIFF size mismatch accepted")
	}
}

func TestPlanHasNoProvisionalSampleGeometry(t *testing.T) {
	raw, err := json.Marshal(planFromWorker(workerPlan{AStart: 10, AExit: 20, BEntry: 30, BResume: 40}))
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"a_start", "a_exit", "b_entry", "b_resume"} {
		if bytes.Contains(raw, []byte(`"`+key+`"`)) {
			t.Fatalf("plan JSON exposes %s: %s", key, raw)
		}
	}
}

func TestWorkerRequestBoundsBeforeMarshal(t *testing.T) {
	req := workerRequest{
		Mode: "plan", Workdir: "w", Threads: 3,
		History: []string{strings.Repeat("x", 4<<20)},
	}
	if err := validateWorkerRequest(req); err == nil {
		t.Fatal("unbounded history accepted")
	}
	req.History = nil
	req.Features = &workerFeatures{A: json.RawMessage(strings.Repeat("x", maxMetaBytes+1)), B: json.RawMessage(`{}`)}
	if err := validateWorkerRequest(req); err == nil {
		t.Fatal("unbounded feature accepted")
	}
	if err := validateWorkerRequest(workerRequest{Mode: "plan", Threads: 3}); err != nil {
		t.Fatalf("valid request rejected: %v", err)
	}
}

func TestCanceledContextFailsBeforeAnyWork(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := PlanCached(ctx, CachedPlanRequest{}); err != context.Canceled {
		t.Fatalf("PlanCached err=%v", err)
	}
	if _, err := PlanAndRender(ctx, Req{}); err != context.Canceled {
		t.Fatalf("PlanAndRender err=%v", err)
	}
}
