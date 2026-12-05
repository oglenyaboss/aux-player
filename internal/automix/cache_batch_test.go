package automix

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func batchMetaFixture(t *testing.T, id string, bpm, energy float64) json.RawMessage {
	t.Helper()
	meta := map[string]any{
		"version":       CacheVersion,
		"catalog_id":    id,
		"rendition":     "head",
		"window":        "head",
		"sample_rate":   44100,
		"frames":        44100,
		"start_sample":  0,
		"total_samples": 441000,
		"duration_s":    1.0,
		"bpm":           bpm,
		"beats":         []float64{0.48, 0.96},
		"downbeats":     []float64{0},
		"energy_db":     energy,
		"onsets_10ms":   0,
		"intro_end":     0,
		"levels":        map[string]float64{},
	}
	raw, err := json.Marshal(meta)
	if err != nil {
		t.Fatalf("marshal fixture: %v", err)
	}
	return raw
}

func TestReadCachedMetaBatchDeterministic(t *testing.T) {
	dir := t.TempDir()
	if err := writeFeature(dir, batchMetaFixture(t, "A", 125, -18)); err != nil {
		t.Fatalf("write A: %v", err)
	}
	if err := writeFeature(dir, batchMetaFixture(t, "B", 140, -12)); err != nil {
		t.Fatalf("write B: %v", err)
	}
	wrong := batchMetaFixture(t, "C", 999, -3)
	wrongName := idPrefix("A") + "deadbeefdeadbeef-head.json"
	if err := os.WriteFile(filepath.Join(dir, wrongName), wrong, 0o600); err != nil {
		t.Fatalf("write wrong-identity entry: %v", err)
	}

	long := string(make([]byte, maxCatalogString+1))
	ids := []string{"A", "missing", "A", "B", "", long}
	got := ReadCachedMetaBatch(dir, ids)
	want := []CachedMetaResult{
		{Meta: TrackMeta{BPM: 125, Energy: -18}, OK: true},
		{},
		{Meta: TrackMeta{BPM: 125, Energy: -18}, OK: true},
		{Meta: TrackMeta{BPM: 140, Energy: -12}, OK: true},
		{},
		{},
	}
	if len(got) != len(want) {
		t.Fatalf("results = %d, want %d: %+v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("result[%d] (%q) = %+v, want %+v", i, ids[i], got[i], want[i])
		}
	}
	meta, ok := ReadCachedMeta(dir, "A")
	if !ok || meta != want[0].Meta {
		t.Fatalf("single-ID API = %+v, %v; want %+v, true", meta, ok, want[0].Meta)
	}
}

// BenchmarkReadCachedMetaBatchReviewShape exercises the review's 20k unrelated
// files and 50 visible IDs; it is a measurement, not a routine assertion.
func BenchmarkReadCachedMetaBatchReviewShape(b *testing.B) {
	dir := b.TempDir()
	for i := range 20000 {
		name := filepath.Join(dir, fmt.Sprintf("v%d-%016x-d3f0000000000000-head.json", CacheVersion, i))
		if err := os.WriteFile(name, nil, 0o600); err != nil {
			b.Fatal(err)
		}
	}
	ids := make([]string, 50)
	for i := range ids {
		ids[i] = fmt.Sprintf("candidate-%d", i)
	}
	b.ResetTimer()
	for range b.N {
		if got := ReadCachedMetaBatch(dir, ids); len(got) != len(ids) {
			b.Fatalf("results = %d, want %d", len(got), len(ids))
		}
	}
}
