package automix

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

type foundFeature struct {
	h   featureHeader
	raw []byte
}

type featureHeader struct {
	Version    int     `json:"version"`
	CatalogID  string  `json:"catalog_id"`
	Rendition  string  `json:"rendition"`
	Window     string  `json:"window"`
	SampleRate int     `json:"sample_rate"`
	Frames     int     `json:"frames"`
	BPM        float64 `json:"bpm"`
	EnergyDB   float64 `json:"energy_db"`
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

func allowedFeature(raw []byte) (featureHeader, error) {
	var h featureHeader
	if len(raw) == 0 || len(raw) > maxMetaBytes {
		return h, errors.New("metadata size out of range")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return h, err
	}
	for k, v := range fields {
		lk := strings.ToLower(k)
		if lk == "audio" || lk == "wav" || lk == "pcm" || lk == "waveform" || lk == "data" {
			return h, errors.New("metadata contains audio")
		}
		if len(v) > maxMetaBytes/4 {
			return h, errors.New("metadata field too large")
		}
	}
	if err := json.Unmarshal(raw, &h); err != nil {
		return h, err
	}
	if h.Version != CacheVersion || h.CatalogID == "" || h.Rendition == "" {
		return h, errors.New("metadata version or identity invalid")
	}
	if h.Window != "head" && h.Window != "tail" {
		return h, errors.New("metadata window invalid")
	}
	if h.SampleRate != 44100 && h.SampleRate != 48000 {
		return h, errors.New("metadata rate invalid")
	}
	if h.Frames <= 0 || h.Frames > maxWindowFrames28k {
		return h, errors.New("metadata frames invalid")
	}
	if !finite(h.BPM) || !finite(h.EnergyDB) {
		return h, errors.New("metadata values invalid")
	}
	return h, nil
}

func readFeature(cacheDir string, ref CacheRef, window string) (json.RawMessage, error) {
	if ref.CatalogID == "" || ref.Rendition == "" {
		return nil, errors.New("automix: empty cache reference")
	}
	path := filepath.Join(cacheDir, featureName(ref.CatalogID, ref.Rendition, window))
	raw, err := os.ReadFile(path) //nolint:gosec // caller-supplied cache path
	if err != nil {
		return nil, fmt.Errorf("automix: cache miss %s/%s/%s", ref.CatalogID, ref.Rendition, window)
	}
	h, err := allowedFeature(raw)
	if err != nil || h.CatalogID != ref.CatalogID || h.Rendition != ref.Rendition || h.Window != window {
		return nil, errors.New("automix: cache entry invalid")
	}
	return json.RawMessage(raw), nil
}

// ReadCachedMeta returns compact metadata for an exact catalog ID. It is read-only
// and ignores invalid, oversize or stale-version entries. Head wins ties.
func ReadCachedMeta(cacheDir, catalogID string) (TrackMeta, bool) {
	if cacheDir == "" || catalogID == "" {
		return TrackMeta{}, false
	}
	entries, err := os.ReadDir(cacheDir)
	if err != nil {
		return TrackMeta{}, false
	}
	var best *foundFeature
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasPrefix(entry.Name(), idPrefix(catalogID)) {
			continue
		}
		path := filepath.Join(cacheDir, entry.Name())
		info, err := entry.Info()
		if err != nil || info.Size() > maxMetaBytes {
			continue
		}
		raw, err := os.ReadFile(path) //nolint:gosec // caller-supplied cache path
		if err != nil {
			continue
		}
		h, err := allowedFeature(raw)
		if err != nil || h.CatalogID != catalogID {
			continue
		}
		candidate := &foundFeature{h: h, raw: raw}
		if best == nil || preferMeta(candidate, best) {
			best = candidate
		}
	}
	if best == nil {
		return TrackMeta{}, false
	}
	bpm := best.h.BPM
	if bpm <= 0 || math.Abs(bpm) > 400 {
		bpm = 0
	}
	return TrackMeta{BPM: bpm, Energy: best.h.EnergyDB}, true
}

func preferMeta(a, b *foundFeature) bool {
	if (a.h.Window == "head") != (b.h.Window == "head") {
		return a.h.Window == "head"
	}
	return a.h.Rendition < b.h.Rendition
}

func writeFeature(cacheDir string, raw json.RawMessage) error {
	if len(raw) == 0 {
		return errors.New("automix: empty cache feature")
	}
	h, err := allowedFeature(raw)
	if err != nil {
		return fmt.Errorf("automix: refuse cache write: %w", err)
	}
	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		return err
	}
	target := filepath.Join(cacheDir, featureName(h.CatalogID, h.Rendition, h.Window))
	tmp, err := os.CreateTemp(cacheDir, ".tmp-meta-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, target)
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
