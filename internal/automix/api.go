// Package automix renders windowed, sample-exact transition bridges from bounded PCM WAV inputs.
package automix

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sync"
)

const (
	// CacheVersion is the version of the metadata-only on-disk format.
	CacheVersion       = 1
	maxWindowFrames28k = 28 * 48000
	maxReqBytes        = maxWindowFrames28k*4 + 8192
	maxMetaBytes       = 64 << 10
)

// Availability describes whether the offline worker can be launched.
type Availability struct {
	Available bool
	Reason    string
}

// TrackMeta is the compact metadata consumed by track pickers (#40).
type TrackMeta struct {
	BPM    float64
	Energy float64
}

// Input is one bounded, already decoded PCM window in full-track sample coordinates.
type Input struct {
	WAV          []byte
	CatalogID    string
	Rendition    string
	StartSample  int64
	TotalSamples int64
}

// Req describes one transition. History is most-recent-first played recipe names.
type Req struct {
	A        Input
	B        Input
	CacheDir string
	History  []string

	fixtureA json.RawMessage
	fixtureB json.RawMessage
}

// Plan is the metadata-only output of the shared selector.
type Plan struct {
	Recipe       string
	AStartLocal  int64
	AEndLocal    int64
	BEntryLocal  int64
	BResumeLocal int64
	GainB        float64
	BPM          float64
	BeatASeconds float64
	BeatBSeconds float64
	GapBeats     int
	Candidates   []string
}

// ResultQA carries measured DSP invariants from the worker.
type ResultQA struct {
	ResidualMaxError    float64
	WetPreCutPeak       float64
	PlatterInitialSpeed float64
}

// TransitionResult owns the private bridge WAV until Cleanup is called.
type TransitionResult struct {
	SampleRate    int
	BridgePath    string
	BridgeFrames  int
	AStartSample  int64
	AEndSample    int64
	BEntrySample  int64
	BResumeSample int64
	Recipe        string
	GainB         float64
	DecodedPeak   float64
	Plan          Plan
	QA            ResultQA
	Timings       map[string]float64

	cleanup *cleanupState
}

type cleanupState struct {
	once sync.Once
	dir  string
	err  error
}

func (c *cleanupState) cleanup() error {
	c.once.Do(func() {
		if c.dir == "" {
			return
		}
		c.err = os.RemoveAll(c.dir)
		c.dir = ""
	})
	return c.err
}

// Cleanup releases the bridge owned by the result. It is idempotent.
func (r *TransitionResult) Cleanup() error {
	if r == nil || r.cleanup == nil {
		return nil
	}
	err := r.cleanup.cleanup()
	if err == nil {
		r.BridgePath = ""
	}
	return err
}

// CacheRef identifies one exact metadata entry.
type CacheRef struct {
	CatalogID string
	Rendition string
}

// CachedPlanRequest asks the shared planner to work only from cached metadata.
type CachedPlanRequest struct {
	CacheDir string
	A        CacheRef
	B        CacheRef
	History  []string
}

type workerInput struct {
	CatalogID    string `json:"catalog_id"`
	Rendition    string `json:"rendition"`
	StartSample  int64  `json:"start_sample"`
	TotalSamples int64  `json:"total_samples"`
	Frames       int    `json:"frames"`
}

type workerFeatures struct {
	A json.RawMessage `json:"a"`
	B json.RawMessage `json:"b"`
}

type workerRequest struct {
	Mode             string          `json:"mode"`
	SampleRate       int             `json:"sample_rate"`
	Workdir          string          `json:"workdir"`
	A                workerInput     `json:"a"`
	B                workerInput     `json:"b"`
	History          []string        `json:"history"`
	Features         *workerFeatures `json:"features,omitempty"`
	APath            string          `json:"a_wav"`
	BPath            string          `json:"b_wav"`
	BridgePath       string          `json:"bridge_wav"`
	BeatCheckpoint   string          `json:"beat_checkpoint"`
	DemucsCheckpoint string          `json:"demucs_checkpoint"`
	Threads          int             `json:"threads"`
}

type workerQA struct {
	ResidualMaxError    float64 `json:"residual_max_error"`
	WetPreCutPeak       float64 `json:"wet_pre_cut_peak"`
	PlatterInitialSpeed float64 `json:"platter_initial_speed"`
	DecodedPeak         float64 `json:"decoded_peak"`
}

type workerPlan struct {
	Recipe       string   `json:"recipe"`
	AStart       int64    `json:"a_start"`
	AExit        int64    `json:"a_exit"`
	BEntry       int64    `json:"b_entry"`
	BResume      int64    `json:"b_resume"`
	GainBDB      float64  `json:"gain_b_db"`
	GainB        float64  `json:"gain_b"`
	BPMA         float64  `json:"bpm_a"`
	BPMB         float64  `json:"bpm_b"`
	BeatASeconds float64  `json:"beat_a_s"`
	BeatBSeconds float64  `json:"beat_b_s"`
	GapBeats     int      `json:"gap_beats"`
	Candidates   []string `json:"candidates"`
}

type workerResponse struct {
	OK           bool               `json:"ok"`
	Error        string             `json:"error"`
	SampleRate   int                `json:"sample_rate"`
	BridgeFrames int                `json:"bridge_frames"`
	ALocalStart  int64              `json:"a_local_start"`
	ALocalEnd    int64              `json:"a_local_end"`
	BEntry       int64              `json:"b_entry"`
	BResume      int64              `json:"b_resume"`
	Recipe       string             `json:"recipe"`
	GainB        float64            `json:"gain_b"`
	DecodedPeak  float64            `json:"decoded_peak"`
	QA           workerQA           `json:"qa"`
	Plan         workerPlan         `json:"plan"`
	Features     workerFeatures     `json:"features"`
	Timings      map[string]float64 `json:"timings"`
}

var checkAvailability = Preflight

// PlanCached runs the shared selector on cached metadata only. It never reads audio,
// imports model code or launches a model.
func PlanCached(ctx context.Context, req CachedPlanRequest) (Plan, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if req.CacheDir == "" || req.A.CatalogID == "" || req.B.CatalogID == "" || req.A.Rendition == "" || req.B.Rendition == "" {
		return Plan{}, errors.New("automix: cached plan requires cache dir and both catalog IDs/renditions")
	}
	fa, err := readFeature(req.CacheDir, req.A, "tail")
	if err != nil {
		return Plan{}, err
	}
	fb, err := readFeature(req.CacheDir, req.B, "head")
	if err != nil {
		return Plan{}, err
	}
	sr, framesA, framesB, err := featureShape(fa, fb)
	if err != nil {
		return Plan{}, err
	}
	work, err := os.MkdirTemp("", "aux-automix-plan-")
	if err != nil {
		return Plan{}, err
	}
	defer func() { _ = os.RemoveAll(work) }()
	script, err := extractWorker(work)
	if err != nil {
		return Plan{}, err
	}
	wr := workerRequest{
		Mode:       "plan",
		SampleRate: sr,
		Workdir:    work,
		A:          workerInput{CatalogID: req.A.CatalogID, Rendition: req.A.Rendition, Frames: framesA},
		B:          workerInput{CatalogID: req.B.CatalogID, Rendition: req.B.Rendition, Frames: framesB},
		History:    req.History,
		Features:   &workerFeatures{A: fa, B: fb},
	}
	var resp workerResponse
	if err := runWorker(ctx, script, work, wr, &resp); err != nil {
		return Plan{}, err
	}
	if !resp.OK {
		return Plan{}, fmt.Errorf("automix: cached plan failed: %s", resp.Error)
	}
	return planFromWorker(resp.Plan), nil
}

// PlanAndRender validates the windows, selects one recipe and renders a private bridge WAV.
func PlanAndRender(ctx context.Context, req Req) (TransitionResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return TransitionResult{}, err
	}
	rate, framesA, framesB, err := validateReq(req)
	if err != nil {
		return TransitionResult{}, err
	}
	fixture := len(req.fixtureA) > 0 && len(req.fixtureB) > 0
	if !fixture {
		if err := ctx.Err(); err != nil {
			return TransitionResult{}, err
		}
		if av := checkAvailability(); !av.Available {
			return TransitionResult{}, fmt.Errorf("automix: worker unavailable: %s", av.Reason)
		}
	}
	work, err := os.MkdirTemp("", "aux-automix-")
	if err != nil {
		return TransitionResult{}, err
	}
	owner, _ := json.Marshal(ownerInfo{PID: os.Getpid()})
	_ = os.WriteFile(filepath.Join(work, "owner.json"), owner, 0o600)
	ok := false
	defer func() {
		if !ok {
			_ = os.RemoveAll(work)
		}
	}()
	if err := os.WriteFile(filepath.Join(work, "a.wav"), req.A.WAV, 0o600); err != nil {
		return TransitionResult{}, err
	}
	if err := os.WriteFile(filepath.Join(work, "b.wav"), req.B.WAV, 0o600); err != nil {
		return TransitionResult{}, err
	}
	script, err := extractWorker(work)
	if err != nil {
		return TransitionResult{}, err
	}
	bridgePath := filepath.Join(work, "bridge.wav")
	wr := workerRequest{
		Mode:             "full",
		SampleRate:       rate,
		Workdir:          work,
		A:                workerInput{CatalogID: req.A.CatalogID, Rendition: req.A.Rendition, StartSample: req.A.StartSample, TotalSamples: req.A.TotalSamples, Frames: framesA},
		B:                workerInput{CatalogID: req.B.CatalogID, Rendition: req.B.Rendition, StartSample: req.B.StartSample, TotalSamples: req.B.TotalSamples, Frames: framesB},
		History:          req.History,
		APath:            filepath.Join(work, "a.wav"),
		BPath:            filepath.Join(work, "b.wav"),
		BridgePath:       bridgePath,
		BeatCheckpoint:   os.Getenv("AUX_AUTOMIX_BEAT_CKPT"),
		DemucsCheckpoint: os.Getenv("AUX_AUTOMIX_DEMUCS_CKPT"),
		Threads:          workerThreads(),
	}
	if fixture {
		wr.Mode = "bridge"
		wr.Features = &workerFeatures{A: req.fixtureA, B: req.fixtureB}
	}
	var resp workerResponse
	if err := runWorker(ctx, script, work, wr, &resp); err != nil {
		return TransitionResult{}, err
	}
	if !resp.OK {
		return TransitionResult{}, fmt.Errorf("automix: render failed: %s", resp.Error)
	}
	if err := validateResponse(resp, rate, framesA, framesB); err != nil {
		return TransitionResult{}, err
	}
	if req.CacheDir != "" {
		if err := writeFeature(req.CacheDir, resp.Features.A); err != nil {
			return TransitionResult{}, err
		}
		if err := writeFeature(req.CacheDir, resp.Features.B); err != nil {
			return TransitionResult{}, err
		}
	}
	result := TransitionResult{
		SampleRate:    rate,
		BridgePath:    bridgePath,
		BridgeFrames:  resp.BridgeFrames,
		AStartSample:  req.A.StartSample + resp.ALocalStart,
		AEndSample:    req.A.StartSample + resp.ALocalEnd,
		BEntrySample:  resp.BEntry,
		BResumeSample: resp.BResume,
		Recipe:        resp.Recipe,
		GainB:         resp.GainB,
		DecodedPeak:   resp.DecodedPeak,
		Plan:          planFromWorker(resp.Plan),
		QA: ResultQA{
			ResidualMaxError: resp.QA.ResidualMaxError, WetPreCutPeak: resp.QA.WetPreCutPeak, PlatterInitialSpeed: resp.QA.PlatterInitialSpeed,
		},
		Timings: resp.Timings,
		cleanup: &cleanupState{dir: work},
	}
	ok = true
	return result, nil
}

func planFromWorker(p workerPlan) Plan {
	return Plan{
		Recipe: p.Recipe, AStartLocal: p.AStart, AEndLocal: p.AExit,
		BEntryLocal: p.BEntry, BResumeLocal: p.BResume, GainB: p.GainB,
		BPM: p.BPMA, BeatASeconds: p.BeatASeconds, BeatBSeconds: p.BeatBSeconds,
		GapBeats: p.GapBeats, Candidates: p.Candidates,
	}
}

func validateResponse(resp workerResponse, rate, framesA, framesB int) error {
	if resp.SampleRate != rate || resp.BridgeFrames <= 0 {
		return errors.New("automix: invalid bridge response")
	}
	if resp.ALocalStart < 0 || resp.ALocalEnd <= resp.ALocalStart || resp.ALocalEnd > int64(framesA) {
		return errors.New("automix: A interval outside window")
	}
	if resp.BEntry < 0 || resp.BResume <= resp.BEntry || resp.BResume > int64(framesB) {
		return fmt.Errorf("automix: B interval outside window: entry=%d resume=%d frames=%d", resp.BEntry, resp.BResume, framesB)
	}
	if !(resp.DecodedPeak > 0 && resp.DecodedPeak < 0.95) {
		return fmt.Errorf("automix: decoded peak %.4f outside QA range", resp.DecodedPeak)
	}
	if resp.QA.ResidualMaxError > 1e-9 {
		return fmt.Errorf("automix: dry stem residual %.3g", resp.QA.ResidualMaxError)
	}
	return nil
}

func validateReq(req Req) (rate, framesA, framesB int, err error) {
	if len(req.A.WAV) == 0 || len(req.B.WAV) == 0 {
		return 0, 0, 0, errors.New("automix: empty WAV input")
	}
	if len(req.A.WAV) > maxReqBytes || len(req.B.WAV) > maxReqBytes {
		return 0, 0, 0, errors.New("automix: WAV input too large")
	}
	ra, fa, err := parseWAV(req.A.WAV)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("automix: A WAV: %w", err)
	}
	rb, fb, err := parseWAV(req.B.WAV)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("automix: B WAV: %w", err)
	}
	if ra != rb || (ra != 44100 && ra != 48000) {
		return 0, 0, 0, errors.New("automix: rates must match and be 44100 or 48000")
	}
	if fa == 0 || fb == 0 || fa > 28*ra || fb > 28*ra {
		return 0, 0, 0, errors.New("automix: windows must be non-empty and at most 28s")
	}
	if req.A.StartSample < 0 || req.A.TotalSamples <= req.A.StartSample || req.A.StartSample+int64(fa) != req.A.TotalSamples {
		return 0, 0, 0, errors.New("automix: A must be a tail ending at TotalSamples")
	}
	if req.B.StartSample != 0 || req.B.TotalSamples <= 0 {
		return 0, 0, 0, errors.New("automix: B must be a head starting at sample 0")
	}
	if len(req.History) > 16 {
		return 0, 0, 0, errors.New("automix: history too long")
	}
	for _, r := range req.History {
		if len(r) > 64 {
			return 0, 0, 0, errors.New("automix: history entry too long")
		}
	}
	return ra, fa, fb, nil
}

func featureShape(fa, fb json.RawMessage) (rate, framesA, framesB int, err error) {
	var a, b struct {
		SampleRate int `json:"sample_rate"`
		Frames     int `json:"frames"`
	}
	if err := json.Unmarshal(fa, &a); err != nil {
		return 0, 0, 0, err
	}
	if err := json.Unmarshal(fb, &b); err != nil {
		return 0, 0, 0, err
	}
	if a.SampleRate != b.SampleRate || (a.SampleRate != 44100 && a.SampleRate != 48000) {
		return 0, 0, 0, errors.New("automix: cached rates mismatch")
	}
	if a.Frames <= 0 || b.Frames <= 0 || a.Frames > maxWindowFrames28k || b.Frames > maxWindowFrames28k {
		return 0, 0, 0, errors.New("automix: cached frame counts out of range")
	}
	return a.SampleRate, a.Frames, b.Frames, nil
}

func finite(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }

func workerThreads() int {
	n := 3
	if v := os.Getenv("AUX_AUTOMIX_THREADS"); v == "2" {
		n = 2
	}
	return n
}
