package automix

import (
	"encoding/binary"
	"encoding/json"
	"maps"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func le32(v int) uint32 {
	return uint32(v) //nolint:gosec // WAV fixture sizes are bounded
}

func le16(v int16) uint16 {
	return uint16(v) //nolint:gosec // PCM sample conversion
}

func i16(v uint16) int16 {
	return int16(v) //nolint:gosec // PCM sample conversion
}

func makeWAV(t *testing.T, rate, frames int, silent bool) []byte {
	t.Helper()
	return makeWAVAmp(t, rate, frames, silent, 0.20)
}

func makeWAVAmp(t *testing.T, rate, frames int, silent bool, amp float64) []byte {
	t.Helper()
	data := make([]byte, 44+frames*4)
	copy(data[0:4], "RIFF")
	binary.LittleEndian.PutUint32(data[4:8], le32(36+frames*4))
	copy(data[8:12], "WAVE")
	copy(data[12:16], "fmt ")
	binary.LittleEndian.PutUint32(data[16:20], le32(16))
	binary.LittleEndian.PutUint16(data[20:22], 1)
	binary.LittleEndian.PutUint16(data[22:24], 2)
	binary.LittleEndian.PutUint32(data[24:28], le32(rate))
	binary.LittleEndian.PutUint32(data[28:32], le32(rate*4))
	binary.LittleEndian.PutUint16(data[32:34], 4)
	binary.LittleEndian.PutUint16(data[34:36], 16)
	copy(data[36:40], "data")
	binary.LittleEndian.PutUint32(data[40:44], le32(frames*4))
	for i := range frames {
		var v float64
		if !silent {
			v = amp * math.Sin(2*math.Pi*110*float64(i)/float64(rate))
		}
		s := int16(math.Round(v * 32767))
		binary.LittleEndian.PutUint16(data[44+i*4:46+i*4], le16(s))
		binary.LittleEndian.PutUint16(data[46+i*4:48+i*4], le16(s))
	}
	return data
}

func makeConstantWAV(t *testing.T, rate, frames int, amp float64) []byte {
	t.Helper()
	raw := makeWAVAmp(t, rate, frames, true, amp)
	s := int16(math.Round(amp * 32767))
	for i := range frames {
		binary.LittleEndian.PutUint16(raw[44+i*4:46+i*4], le16(s))
		binary.LittleEndian.PutUint16(raw[46+i*4:48+i*4], le16(s))
	}
	return raw
}

type wavRegion struct {
	start, end int
	amp        float64
}

func makeWAVRegions(t *testing.T, rate, frames int, base float64, regions []wavRegion) []byte {
	t.Helper()
	raw := makeWAVAmp(t, rate, frames, true, base)
	for _, region := range regions {
		value := int16(math.Round(math.Min(1, math.Max(-1, region.amp)) * 32767))
		for i := max(0, region.start); i < min(frames, region.end); i++ {
			binary.LittleEndian.PutUint16(raw[44+i*4:46+i*4], le16(value))
			binary.LittleEndian.PutUint16(raw[46+i*4:48+i*4], le16(value))
		}
	}
	return raw
}

func overwriteWAVFrom(t *testing.T, raw []byte, from, rate int) []byte {
	t.Helper()
	_, frames, err := parseWAV(raw)
	if err != nil {
		t.Fatal(err)
	}
	out := append([]byte(nil), raw...)
	value := int16(math.Round(0.37 * 32767))
	for i := max(0, from); i < frames; i++ {
		binary.LittleEndian.PutUint16(out[44+i*4:46+i*4], le16(value))
		binary.LittleEndian.PutUint16(out[46+i*4:48+i*4], le16(-value))
	}
	return out
}

func withPlannedExit(t *testing.T, raw json.RawMessage, seconds float64, index int) json.RawMessage {
	t.Helper()
	var f map[string]any
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	f["planned_exit"] = map[string]any{"t": seconds, "idx": index}
	out, err := json.Marshal(f)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func grid(seconds, step float64) []float64 {
	var out []float64
	for t := 0.0; t <= seconds+1e-9; t += step {
		out = append(out, math.Round(t*1000)/1000)
	}
	return out
}

func levelsFor(name string) map[string]float64 {
	lv := map[string]float64{
		"drums": -60, "bass": -60, "other": -60, "vocals": -60,
		"rhythm_db": -90, "drop_rhythm": -90, "intro_other": -90, "intro_vocals": -90,
		"a_ref_db": -18, "b_body_db": -18, "vocal_release": 0,
	}
	switch name {
	case "airgap":
		lv["drums"], lv["bass"], lv["rhythm_db"] = -19, -30, -18
		lv["drop_rhythm"] = -16
	case "hpf":
		lv["drums"], lv["bass"], lv["rhythm_db"] = -18, -10, -16
		lv["drop_rhythm"] = -12
	case "acapella":
		lv["drums"], lv["bass"], lv["rhythm_db"], lv["other"] = -40, -40, -80, -60
		lv["vocals"] = -17
		lv["intro_other"], lv["intro_vocals"] = -20, -30
		lv["vocal_release"] = 12
	case "echo":
		lv["drums"], lv["bass"], lv["rhythm_db"] = -19, -30, -18
		lv["drop_rhythm"] = -30
	case "vinyl":
		lv["drums"], lv["bass"], lv["rhythm_db"] = -27, -27, -23.5
		lv["drop_rhythm"] = -40
	case "clean":
	}
	return lv
}

func featureJSON(t *testing.T, id, rendition, window string, rate, frames int, start, total int64, bpm float64, beats, down []float64, intro float64, lv map[string]float64) json.RawMessage {
	t.Helper()
	duration := float64(frames) / float64(rate)
	if v, ok := lv["vocal_release"]; ok {
		copyLV := make(map[string]float64, len(lv))
		maps.Copy(copyLV, lv)
		copyLV["vocal_release"] = math.Min(v, duration)
		lv = copyLV
	}
	if beats == nil {
		beats = []float64{}
	}
	if down == nil {
		down = []float64{}
	}
	if lv == nil {
		lv = map[string]float64{}
	}
	f := map[string]any{
		"version": CacheVersion, "catalog_id": id, "rendition": rendition, "window": window,
		"sample_rate": rate, "frames": frames, "start_sample": start, "total_samples": total,
		"duration_s": duration, "bpm": bpm,
		"beats": beats, "downbeats": down, "energy_db": -18.0, "onsets_10ms": 120,
		"intro_end": intro, "levels": lv,
	}
	raw, err := json.Marshal(f)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func fixtureReq(t *testing.T, rate, framesA, framesB int, startA int64, aLevels, bLevels map[string]float64, bpmA, bpmB, intro float64, downA, downB []float64, history []string) (Req, json.RawMessage, json.RawMessage) {
	t.Helper()
	totalA := startA + int64(framesA)
	aw := makeWAV(t, rate, framesA, false)
	bw := makeWAV(t, rate, framesB, false)
	fa := featureJSON(t, "a-track", "r1", "tail", rate, framesA, startA, totalA, bpmA, grid(float64(framesA)/float64(rate), 60/bpmA), downA, 0, aLevels)
	fb := featureJSON(t, "b-track", "r1", "head", rate, framesB, 0, int64(framesB), bpmB, grid(float64(framesB)/float64(rate), 60/bpmB), downB, intro, bLevels)
	return Req{
		A:        Input{WAV: aw, CatalogID: "a-track", Rendition: "r1", StartSample: startA, TotalSamples: totalA},
		B:        Input{WAV: bw, CatalogID: "b-track", Rendition: "r1", StartSample: 0, TotalSamples: int64(framesB)},
		CacheDir: t.TempDir(), History: history, fixtureA: fa, fixtureB: fb,
	}, fa, fb
}

func runFixture(t *testing.T, req Req) TransitionResult {
	t.Helper()
	res, err := PlanAndRender(t.Context(), req)
	if err != nil {
		t.Fatalf("PlanAndRender: %v", err)
	}
	t.Cleanup(func() { _ = res.Cleanup() })
	return res
}

func readWAVStereo(t *testing.T, path string) ([2][]float64, int) {
	t.Helper()
	raw, err := os.ReadFile(path) //nolint:gosec // test-owned fixture path
	if err != nil {
		t.Fatal(err)
	}
	rate, frames, err := parseWAV(raw)
	if err != nil {
		t.Fatal(err)
	}
	ch := [2][]float64{make([]float64, frames), make([]float64, frames)}
	for i := range frames {
		ch[0][i] = float64(i16(binary.LittleEndian.Uint16(raw[44+i*4:46+i*4]))) / 32768
		ch[1][i] = float64(i16(binary.LittleEndian.Uint16(raw[46+i*4:48+i*4]))) / 32768
	}
	return ch, rate
}

func readWAVStereoBytes(t *testing.T, raw []byte, wantRate int) ([2][]float64, int) {
	t.Helper()
	rate, frames, err := parseWAV(raw)
	if err != nil {
		t.Fatal(err)
	}
	if rate != wantRate {
		t.Fatalf("rate=%d want %d", rate, wantRate)
	}
	ch := [2][]float64{make([]float64, frames), make([]float64, frames)}
	for i := range frames {
		ch[0][i] = float64(i16(binary.LittleEndian.Uint16(raw[44+i*4:46+i*4]))) / 32768
		ch[1][i] = float64(i16(binary.LittleEndian.Uint16(raw[46+i*4:48+i*4]))) / 32768
	}
	return ch, rate
}

func peakRatio(a, b []float64) float64 {
	var pa, pb float64
	n := min(len(a), len(b))
	for i := range n {
		pa = math.Max(pa, math.Abs(a[i]))
		pb = math.Max(pb, math.Abs(b[i]))
	}
	if pb == 0 {
		return 1
	}
	return pa / pb
}

func rmsRatio(a, b []float64) float64 {
	var sa, sb float64
	n := min(len(a), len(b))
	for i := range n {
		sa += a[i] * a[i]
		sb += b[i] * b[i]
	}
	if sb == 0 {
		return 1
	}
	return math.Sqrt(sa / sb)
}

func writeFeatureFile(t *testing.T, dir string, raw json.RawMessage) {
	t.Helper()
	if err := writeFeature(dir, raw); err != nil {
		t.Fatal(err)
	}
}

func cacheFiles(t *testing.T, dir string) []string {
	t.Helper()
	names, err := sortedCacheFiles(dir)
	if err != nil {
		t.Fatal(err)
	}
	return names
}

func musicalNoTransition(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	if strings.Contains(msg, "Traceback") || strings.Contains(msg, "TypeError") || strings.Contains(msg, "KeyError") {
		return false
	}
	for _, reason := range []string{
		"no feasible transition: empty source interval",
		"no feasible transition: render returned no bridge",
		"no feasible transition: unprocessed boundary exceeds ceiling",
		"no feasible transition: unprocessed A entry exceeds ceiling",
	} {
		if strings.Contains(msg, reason) {
			return true
		}
	}
	return false
}

func testTempRoot(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	t.Setenv("TMPDIR", root)
	return root
}

func pathExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func tempSubdirs(t *testing.T, root string) []string {
	t.Helper()
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() && filepath.Base(e.Name()) != "" {
			out = append(out, e.Name())
		}
	}
	return out
}
