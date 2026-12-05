package automix

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
)

const maxGridPoints = 4096

type featureData struct {
	Version      int                `json:"version"`
	CatalogID    string             `json:"catalog_id"`
	Rendition    string             `json:"rendition"`
	Window       string             `json:"window"`
	SampleRate   int                `json:"sample_rate"`
	Frames       int                `json:"frames"`
	StartSample  int64              `json:"start_sample"`
	TotalSamples int64              `json:"total_samples"`
	DurationS    float64            `json:"duration_s"`
	BPM          float64            `json:"bpm"`
	Beats        []float64          `json:"beats"`
	Downbeats    []float64          `json:"downbeats"`
	EnergyDB     float64            `json:"energy_db"`
	Onsets10ms   int                `json:"onsets_10ms"`
	IntroEnd     float64            `json:"intro_end"`
	Levels       map[string]float64 `json:"levels"`
	PlannedExit  *plannedExit       `json:"planned_exit,omitempty"`
}

type plannedExit struct {
	T     float64 `json:"t"`
	Index int     `json:"idx"`
}

var knownLevelKeys = map[string]bool{
	"drums": true, "bass": true, "other": true, "vocals": true,
	"drop_rhythm": true, "rhythm_db": true, "intro_other": true, "intro_vocals": true,
	"a_ref_db": true, "b_body_db": true, "vocal_release": true,
}

type cacheWrite struct {
	ref  CacheRef
	data json.RawMessage
}

func featureName(catalogID, rendition, window string) string {
	ch := sha256.Sum256([]byte(catalogID))
	rh := sha256.Sum256([]byte(rendition))
	return fmt.Sprintf("v%d-%s-%s-%s.json", CacheVersion, hex.EncodeToString(ch[:8]), hex.EncodeToString(rh[:8]), window)
}

func idPrefix(catalogID string) string {
	h := sha256.Sum256([]byte(catalogID))
	return fmt.Sprintf("v%d-%s-", CacheVersion, hex.EncodeToString(h[:8]))
}

func parseFeature(raw []byte) (featureData, error) {
	var f featureData
	if len(raw) == 0 || len(raw) > maxMetaBytes {
		return f, errors.New("metadata size out of range")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return f, err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return f, errors.New("metadata has trailing data")
	}
	if f.Version != CacheVersion || f.CatalogID == "" || len(f.CatalogID) > maxCatalogString ||
		f.Rendition == "" || len(f.Rendition) > maxCatalogString {
		return f, errors.New("metadata version or identity invalid")
	}
	if f.Window != "head" && f.Window != "tail" {
		return f, errors.New("metadata window invalid")
	}
	if f.SampleRate != 44100 && f.SampleRate != 48000 {
		return f, errors.New("metadata rate invalid")
	}
	if f.Frames <= 0 || f.Frames > maxWindowFrames28k {
		return f, errors.New("metadata frames invalid")
	}
	duration := float64(f.Frames) / float64(f.SampleRate)
	if !finite(f.DurationS) || math.Abs(f.DurationS-duration) > 1.0/float64(f.SampleRate) {
		return f, errors.New("metadata duration invalid")
	}
	if f.Window == "head" {
		if f.StartSample != 0 || f.TotalSamples < int64(f.Frames) || f.TotalSamples > int64(maxWindowFrames28k) {
			return f, errors.New("metadata head coordinates invalid")
		}
	} else if f.StartSample < 0 || f.TotalSamples <= f.StartSample || f.TotalSamples-f.StartSample != int64(f.Frames) {
		return f, errors.New("metadata tail coordinates invalid")
	}
	if !finite(f.BPM) || !finite(f.EnergyDB) || f.EnergyDB < -200 || f.EnergyDB > 60 {
		return f, errors.New("metadata values invalid")
	}
	if err := validGrid(f.Beats, duration); err != nil {
		return f, fmt.Errorf("metadata beats: %w", err)
	}
	if err := validGrid(f.Downbeats, duration); err != nil {
		return f, fmt.Errorf("metadata downbeats: %w", err)
	}
	if f.Onsets10ms < 0 || f.Onsets10ms > f.Frames || !finite(f.IntroEnd) || f.IntroEnd < 0 || f.IntroEnd > 28.0+1e-6 {
		return f, errors.New("metadata onset bounds invalid")
	}
	for name, value := range f.Levels {
		if !knownLevelKeys[name] || !finite(value) {
			return f, errors.New("metadata levels invalid")
		}
		if name == "vocal_release" {
			if value < 0 || value > duration+2 {
				return f, errors.New("metadata vocal release invalid")
			}
		} else if value < -200 || value > 60 {
			return f, errors.New("metadata level out of range")
		}
	}
	if p := f.PlannedExit; p != nil {
		if !finite(p.T) || p.T < 0 || p.T > duration+2 || p.Index < -1 || p.Index > len(f.Downbeats) {
			return f, errors.New("metadata planned exit invalid")
		}
	}
	return f, nil
}

func validGrid(values []float64, duration float64) error {
	if len(values) > maxGridPoints {
		return errors.New("too many points")
	}
	previous := -1.0
	for _, v := range values {
		if !finite(v) || v < -1e-6 || v > duration+2 || v < previous {
			return errors.New("grid point out of range")
		}
		previous = v
	}
	return nil
}

func (f featureData) canonical() json.RawMessage {
	if f.Beats == nil {
		f.Beats = []float64{}
	}
	if f.Downbeats == nil {
		f.Downbeats = []float64{}
	}
	if f.Levels == nil {
		f.Levels = map[string]float64{}
	}
	raw, err := json.Marshal(f)
	if err != nil {
		return nil
	}
	return raw
}

func readBoundedRegular(path string, limit int) ([]byte, error) {
	info, err := os.Lstat(path) //nolint:gosec // caller-supplied cache path
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || info.Size() > int64(limit) {
		return nil, errors.New("not a bounded regular file")
	}
	f, err := os.Open(path) //nolint:gosec // caller-supplied cache path
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	info, err = f.Stat()
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	}
	raw, err := io.ReadAll(io.LimitReader(f, int64(limit)+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > limit {
		return nil, errors.New("file too large")
	}
	return raw, nil
}

func readFeature(cacheDir string, ref CacheRef, window string) (json.RawMessage, error) {
	if ref.CatalogID == "" || ref.Rendition == "" || len(ref.CatalogID) > maxCatalogString || len(ref.Rendition) > maxCatalogString {
		return nil, errors.New("automix: empty cache reference")
	}
	path := filepath.Join(cacheDir, featureName(ref.CatalogID, ref.Rendition, window))
	raw, err := readBoundedRegular(path, maxMetaBytes)
	if err != nil {
		return nil, fmt.Errorf("automix: cache miss %s/%s/%s", ref.CatalogID, ref.Rendition, window)
	}
	f, err := parseFeature(raw)
	if err != nil || f.CatalogID != ref.CatalogID || f.Rendition != ref.Rendition || f.Window != window {
		return nil, errors.New("automix: cache entry invalid")
	}
	return f.canonical(), nil
}

func featureMatchesInput(f featureData, in Input, window string, rate, frames int) error {
	if f.CatalogID != in.CatalogID || f.Rendition != in.Rendition || f.Window != window ||
		f.SampleRate != rate || f.Frames != frames ||
		f.StartSample != in.StartSample || f.TotalSamples != in.TotalSamples {
		return fmt.Errorf("automix: metadata does not match %s request", window)
	}
	return nil
}

func featureShape(fa, fb json.RawMessage) (rate, framesA, framesB int, err error) {
	a, err := parseFeature(fa)
	if err != nil {
		return 0, 0, 0, err
	}
	b, err := parseFeature(fb)
	if err != nil {
		return 0, 0, 0, err
	}
	if a.SampleRate != b.SampleRate || a.Window != "tail" || b.Window != "head" {
		return 0, 0, 0, errors.New("automix: cached rates or windows mismatch")
	}
	return a.SampleRate, a.Frames, b.Frames, nil
}

// CachedMetaResult is one result of ReadCachedMetaBatch. OK is false for an
// invalid ID, a cache miss, or an unreadable entry; results follow input order.
type CachedMetaResult struct {
	Meta TrackMeta
	OK   bool
}

// ReadCachedMeta returns compact metadata for an exact catalog ID. It is read-only,
// portable and ignores invalid, oversize, nonregular or stale-version entries.
// Records with a usable BPM rank above those without, then head wins ties.
func ReadCachedMeta(cacheDir, catalogID string) (TrackMeta, bool) {
	result := ReadCachedMetaBatch(cacheDir, []string{catalogID})[0]
	return result.Meta, result.OK
}

// ReadCachedMetaBatch looks up exact catalog IDs with one directory read. It
// shares the single-ID reader's validation and ranking; duplicate IDs agree.
func ReadCachedMetaBatch(cacheDir string, ids []string) []CachedMetaResult {
	results := make([]CachedMetaResult, len(ids))
	if cacheDir == "" || len(ids) == 0 {
		return results
	}
	unique := make([]string, 0, len(ids))
	slot := make(map[string]int, len(ids))
	first := make([]int, len(ids))
	for i, id := range ids {
		first[i] = -1
		if id == "" || len(id) > maxCatalogString {
			continue
		}
		if at, ok := slot[id]; ok {
			first[i] = at
			continue
		}
		first[i] = len(unique)
		slot[id] = first[i]
		unique = append(unique, id)
	}
	if len(unique) == 0 {
		return results
	}
	byPrefix := make(map[string][]int, len(unique))
	for i, id := range unique {
		prefix := idPrefix(id)
		byPrefix[prefix] = append(byPrefix[prefix], i)
	}
	entries, err := os.ReadDir(cacheDir)
	if err != nil {
		return results
	}
	best := make([]*featureData, len(unique))
	prefixLen := len(idPrefix(""))
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || entry.Type()&os.ModeSymlink != 0 || len(name) < prefixLen {
			continue
		}
		for _, i := range byPrefix[name[:prefixLen]] {
			raw, err := readBoundedRegular(filepath.Join(cacheDir, name), maxMetaBytes)
			if err != nil {
				break
			}
			f, err := parseFeature(raw)
			if err != nil || f.CatalogID != unique[i] {
				continue
			}
			if best[i] == nil || preferMeta(f, *best[i]) {
				candidate := f
				best[i] = &candidate
			}
		}
	}
	for i, at := range first {
		if at < 0 || best[at] == nil {
			continue
		}
		results[i] = CachedMetaResult{
			Meta: TrackMeta{BPM: usableBPM(best[at].BPM), Energy: best[at].EnergyDB},
			OK:   true,
		}
	}
	return results
}

func usableBPM(bpm float64) float64 {
	if bpm > 0 && bpm <= 400 {
		return bpm
	}
	return 0
}

func preferMeta(a, b featureData) bool {
	ua, ub := usableBPM(a.BPM) > 0, usableBPM(b.BPM) > 0
	if ua != ub {
		return ua
	}
	if (a.Window == "head") != (b.Window == "head") {
		return a.Window == "head"
	}
	return a.Rendition < b.Rendition
}

func writeFeatures(cacheDir string, writes []cacheWrite) error {
	if len(writes) == 0 {
		return errors.New("automix: no metadata to write")
	}
	type prepared struct {
		tmp    string
		target string
	}
	var ready []prepared
	cleanup := func() {
		for _, p := range ready {
			_ = os.Remove(p.tmp)
		}
	}
	if err := os.MkdirAll(cacheDir, 0o700); err != nil { //nolint:gosec // caller-supplied cache directory
		return err
	}
	for _, w := range writes {
		f, err := parseFeature(w.data)
		if err != nil {
			cleanup()
			return fmt.Errorf("automix: refuse cache write: %w", err)
		}
		if f.CatalogID != w.ref.CatalogID || f.Rendition != w.ref.Rendition {
			cleanup()
			return errors.New("automix: refuse cache write: identity mismatch")
		}
		tmp, err := os.CreateTemp(cacheDir, ".tmp-meta-*")
		if err != nil {
			cleanup()
			return err
		}
		tmpName := tmp.Name()
		if err := tmp.Chmod(0o600); err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
			cleanup()
			return err
		}
		if _, err := tmp.Write(f.canonical()); err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
			cleanup()
			return err
		}
		if err := tmp.Sync(); err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
			cleanup()
			return err
		}
		if err := tmp.Close(); err != nil {
			_ = os.Remove(tmpName)
			cleanup()
			return err
		}
		ready = append(ready, prepared{tmp: tmpName, target: filepath.Join(cacheDir, featureName(f.CatalogID, f.Rendition, f.Window))})
	}
	for _, p := range ready {
		if err := os.Rename(p.tmp, p.target); err != nil {
			cleanup()
			return err
		}
	}
	return nil
}

func writeFeature(cacheDir string, raw json.RawMessage) error {
	f, err := parseFeature(raw)
	if err != nil {
		return err
	}
	return writeFeatures(cacheDir, []cacheWrite{{ref: CacheRef{f.CatalogID, f.Rendition}, data: raw}})
}

func sortedCacheFiles(cacheDir string) ([]string, error) {
	entries, err := os.ReadDir(cacheDir)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	return names, nil
}
