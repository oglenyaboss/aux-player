// Package automix renders windowed, sample-exact transition bridges from bounded PCM WAV inputs.
package automix

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
)

const (
	// CacheVersion is the version of the metadata-only on-disk format.
	CacheVersion        = 1
	maxWindowFrames28k  = 28 * 48000
	maxBridgeFrames     = 40 * 48000
	maxReqBytes         = maxWindowFrames28k*4 + 8192
	maxMetaBytes        = 64 << 10
	maxHistoryEntries   = 16
	maxRecipeString     = 64
	maxCatalogString    = 128
	peakCeiling         = 0.84
	peakQuantizationEps = 1.0 / 32768
	maxGainB            = 1.5848931924611136
)

var (
	ErrPeakA       = errors.New("peak_a")
	ErrPeakB       = errors.New("peak_b")
	ErrPeakLimited = errors.New("peak_limited")
	ErrInfeasible  = errors.New("infeasible")
	ErrWorkerError = errors.New("worker_error")
)

var renderFailureErrors = []error{ErrPeakA, ErrPeakB, ErrPeakLimited, ErrInfeasible, ErrWorkerError}

func RenderFailureCode(err error) (string, bool) {
	for _, sentinel := range renderFailureErrors {
		if errors.Is(err, sentinel) {
			return sentinel.Error(), true
		}
	}
	return "", false
}

func workerRenderError(resp workerResponse) error {
	sentinel := ErrWorkerError
	for _, candidate := range renderFailureErrors {
		if resp.ErrorCode == candidate.Error() {
			sentinel = candidate
			break
		}
	}
	return fmt.Errorf("automix: render failed: %s: %w", resp.Error, sentinel)
}

// Availability describes whether the offline worker can be launched.
type Availability struct {
	Available bool
	Reason    string
}

// TrackMeta is the compact metadata consumed by track pickers (#40).
// Energy is RMS level in dBFS; BPM is zero when no usable tempo is cached.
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

func PlanAndRenderFixture(ctx context.Context, req Req, a, b json.RawMessage) (TransitionResult, error) {
	if len(a) == 0 || len(b) == 0 {
		return TransitionResult{}, errors.New("automix: both fixture features required")
	}
	req.fixtureA, req.fixtureB = a, b
	return PlanAndRender(ctx, req)
}

// Plan carries the selector's recipe and informational metrics. It deliberately
// carries no sample geometry: only TransitionResult's source intervals are binding.
type Plan struct {
	Recipe       string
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
	ResidualBeforeMax   float64
	WetPreCutPeak       float64
	PlatterInitialSpeed float64
	RawRenderPeak       float64
	HeadroomLimited     bool
	ReturnRampFrames    int
	BAttackBridgeSample int
	AirgapStretchIn     int
	AirgapStretchOut    int
	HPFBars             int
	HPFSweepSeconds     float64
	VinylAExtent        int
	AcapellaBLead       float64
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
	ResidualBeforeMax   float64 `json:"residual_before_max"`
	WetPreCutPeak       float64 `json:"wet_pre_cut_peak"`
	PlatterInitialSpeed float64 `json:"platter_initial_speed"`
	DecodedPeak         float64 `json:"decoded_peak"`
	RawRenderPeak       float64 `json:"raw_render_peak"`
	HeadroomLimited     bool    `json:"headroom_limited"`
	ReturnRampFrames    int     `json:"return_ramp_frames"`
	BAttackBridgeSample int     `json:"b_attack_bridge_sample"`
	AirgapStretchIn     int     `json:"airgap_stretch_in"`
	AirgapStretchOut    int     `json:"airgap_stretch_out"`
	HPFBars             int     `json:"hpf_bars"`
	HPFSweepSeconds     float64 `json:"hpf_sweep_s"`
	VinylAExtent        int     `json:"vinyl_a_extent"`
	AcapellaBLead       float64 `json:"acapella_b_lead"`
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
	ErrorCode    string             `json:"error_code"`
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

var knownRecipes = map[string]bool{
	"airgap_drop": true, "hpf_svf_wash": true, "acapella_smooth_bed": true,
	"echo_out_djm": true, "vinyl_brake_platter": true, "clean_segue": true,
}

// PlanCached runs the shared selector on cached metadata only. It never reads audio,
// imports model code or launches a model, and it cannot run without a worker platform.
func PlanCached(ctx context.Context, req CachedPlanRequest) (Plan, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return Plan{}, err
	}
	if !workerSupported {
		return Plan{}, errors.New("automix worker requires Linux")
	}
	if req.CacheDir == "" || len(req.CacheDir) > maxPathString ||
		req.A.CatalogID == "" || req.B.CatalogID == "" ||
		len(req.A.CatalogID) > maxCatalogString || len(req.B.CatalogID) > maxCatalogString ||
		req.A.Rendition == "" || req.B.Rendition == "" ||
		len(req.A.Rendition) > maxCatalogString || len(req.B.Rendition) > maxCatalogString {
		return Plan{}, errors.New("automix: cached plan requires cache dir and both catalog IDs/renditions")
	}
	if err := validateHistory(req.History); err != nil {
		return Plan{}, err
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
		Threads:    workerThreads(),
	}
	var resp workerResponse
	if err := runWorker(ctx, script, work, wr, &resp); err != nil {
		return Plan{}, err
	}
	if err := ctx.Err(); err != nil {
		return Plan{}, err
	}
	if !resp.OK || !knownRecipes[resp.Plan.Recipe] {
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
	if !workerSupported {
		return TransitionResult{}, errors.New("automix worker requires Linux")
	}
	rate, framesA, framesB, err := validateReq(req)
	if err != nil {
		return TransitionResult{}, err
	}
	fixture := len(req.fixtureA) > 0 && len(req.fixtureB) > 0
	beatCheckpoint, demucsCheckpoint, err := localSetup(fixture)
	if err != nil {
		return TransitionResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return TransitionResult{}, err
	}
	work, err := os.MkdirTemp("", "aux-automix-")
	if err != nil {
		return TransitionResult{}, err
	}
	ok := false
	defer func() {
		if !ok {
			_ = os.RemoveAll(work)
		}
	}()
	owner, err := currentOwner()
	if err != nil {
		return TransitionResult{}, err
	}
	ownerRaw, err := json.Marshal(owner)
	if err != nil {
		return TransitionResult{}, err
	}
	if err := os.WriteFile(filepath.Join(work, "owner.json"), ownerRaw, 0o600); err != nil {
		return TransitionResult{}, err
	}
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
		BeatCheckpoint:   beatCheckpoint,
		DemucsCheckpoint: demucsCheckpoint,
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
	if err := ctx.Err(); err != nil {
		return TransitionResult{}, err
	}
	if !resp.OK {
		return TransitionResult{}, workerRenderError(resp)
	}
	peak, err := validateRenderResponse(resp, req, rate, framesA, framesB, bridgePath)
	if err != nil {
		return TransitionResult{}, err
	}
	featureA, err := parseFeature(resp.Features.A)
	if err != nil {
		return TransitionResult{}, fmt.Errorf("automix: A metadata invalid: %w", err)
	}
	featureB, err := parseFeature(resp.Features.B)
	if err != nil {
		return TransitionResult{}, fmt.Errorf("automix: B metadata invalid: %w", err)
	}
	if err := featureMatchesInput(featureA, req.A, "tail", rate, framesA); err != nil {
		return TransitionResult{}, err
	}
	if err := featureMatchesInput(featureB, req.B, "head", rate, framesB); err != nil {
		return TransitionResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return TransitionResult{}, err
	}
	if req.CacheDir != "" {
		if err := writeFeatures(req.CacheDir, []cacheWrite{
			{ref: CacheRef{req.A.CatalogID, req.A.Rendition}, data: featureA.canonical()},
			{ref: CacheRef{req.B.CatalogID, req.B.Rendition}, data: featureB.canonical()},
		}); err != nil {
			return TransitionResult{}, err
		}
	}
	if err := os.Remove(filepath.Join(work, "a.wav")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return TransitionResult{}, err
	}
	if err := os.Remove(filepath.Join(work, "b.wav")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return TransitionResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return TransitionResult{}, err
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
		DecodedPeak:   peak,
		Plan:          planFromWorker(resp.Plan),
		QA: ResultQA{
			ResidualMaxError: resp.QA.ResidualMaxError, ResidualBeforeMax: resp.QA.ResidualBeforeMax,
			WetPreCutPeak: resp.QA.WetPreCutPeak, PlatterInitialSpeed: resp.QA.PlatterInitialSpeed,
			RawRenderPeak: resp.QA.RawRenderPeak, HeadroomLimited: resp.QA.HeadroomLimited,
			ReturnRampFrames: resp.QA.ReturnRampFrames, BAttackBridgeSample: resp.QA.BAttackBridgeSample,
			AirgapStretchIn: resp.QA.AirgapStretchIn, AirgapStretchOut: resp.QA.AirgapStretchOut,
			HPFBars: resp.QA.HPFBars, HPFSweepSeconds: resp.QA.HPFSweepSeconds,
			VinylAExtent: resp.QA.VinylAExtent, AcapellaBLead: resp.QA.AcapellaBLead,
		},
		Timings: resp.Timings,
		cleanup: &cleanupState{dir: work},
	}
	ok = true
	return result, nil
}

func localSetup(fixture bool) (beatCheckpoint, demucsCheckpoint string, err error) {
	if _, err := interpreter(); err != nil {
		return "", "", err
	}
	if fixture {
		return "", "", nil
	}
	for _, tool := range []string{"ffmpeg", "rubberband"} {
		if _, err := exec.LookPath(tool); err != nil {
			return "", "", fmt.Errorf("automix: required tool not found: %s", tool)
		}
	}
	beatCheckpoint, err = resolveCheckpoint("AUX_AUTOMIX_BEAT_CKPT")
	if err != nil {
		return "", "", fmt.Errorf("automix: %w", err)
	}
	demucsCheckpoint, err = resolveCheckpoint("AUX_AUTOMIX_DEMUCS_CKPT")
	if err != nil {
		return "", "", fmt.Errorf("automix: %w", err)
	}
	return beatCheckpoint, demucsCheckpoint, nil
}

func planFromWorker(p workerPlan) Plan {
	return Plan{
		Recipe: p.Recipe, GainB: p.GainB, BPM: p.BPMA,
		BeatASeconds: p.BeatASeconds, BeatBSeconds: p.BeatBSeconds,
		GapBeats: p.GapBeats, Candidates: p.Candidates,
	}
}

func validateRenderResponse(resp workerResponse, req Req, rate, framesA, framesB int, bridgePath string) (float64, error) {
	if resp.SampleRate != rate || resp.BridgeFrames <= 0 || resp.BridgeFrames > maxBridgeFrames {
		return 0, errors.New("automix: invalid bridge response")
	}
	if !knownRecipes[resp.Recipe] || resp.Recipe != resp.Plan.Recipe {
		return 0, fmt.Errorf("automix: unknown recipe %q", resp.Recipe)
	}
	if !finite(resp.GainB) || resp.GainB <= 0 || resp.GainB > maxGainB+1e-9 {
		return 0, fmt.Errorf("automix: invalid gain %.4f", resp.GainB)
	}
	if resp.ALocalStart < 0 || resp.ALocalEnd <= resp.ALocalStart || resp.ALocalEnd > int64(framesA) {
		return 0, errors.New("automix: A interval outside window")
	}
	if resp.BEntry < 0 || resp.BResume <= resp.BEntry || resp.BResume > int64(framesB) || resp.BResume > req.B.TotalSamples {
		return 0, fmt.Errorf("automix: B interval outside window: entry=%d resume=%d frames=%d", resp.BEntry, resp.BResume, framesB)
	}
	if !finite(resp.QA.ResidualMaxError) || resp.QA.ResidualMaxError > 1e-9 {
		return 0, fmt.Errorf("automix: dry stem residual %.3g", resp.QA.ResidualMaxError)
	}
	for _, v := range []float64{resp.QA.ResidualBeforeMax, resp.QA.WetPreCutPeak,
		resp.QA.PlatterInitialSpeed, resp.QA.RawRenderPeak, resp.QA.HPFSweepSeconds,
		resp.QA.AcapellaBLead, resp.DecodedPeak} {
		if !finite(v) || v < 0 {
			return 0, errors.New("automix: invalid QA value")
		}
	}
	peak, err := validateBridgeFile(bridgePath, resp.SampleRate, resp.BridgeFrames)
	if err != nil {
		return 0, err
	}
	if peak > peakCeiling+peakQuantizationEps {
		return 0, fmt.Errorf("automix: decoded peak %.4f above ceiling", peak)
	}
	if math.Abs(peak-resp.DecodedPeak) > 2*peakQuantizationEps {
		return 0, fmt.Errorf("automix: reported decoded peak %.4f != measured %.4f", resp.DecodedPeak, peak)
	}
	return peak, nil
}

func validateBridgeFile(path string, rate, frames int) (float64, error) {
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return 0, errors.New("automix: bridge is not a private regular file")
	}
	want := 44 + frames*4
	if info.Size() != int64(want) {
		return 0, fmt.Errorf("automix: bridge size %d != %d", info.Size(), want)
	}
	f, err := os.Open(path) //nolint:gosec // private worker output inside owned workspace
	if err != nil {
		return 0, err
	}
	defer func() { _ = f.Close() }()
	info, err = f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return 0, errors.New("automix: bridge changed while reading")
	}
	raw, err := io.ReadAll(io.LimitReader(f, int64(want)+1))
	if err != nil || len(raw) != want {
		return 0, errors.New("automix: short bridge read")
	}
	gotRate, gotFrames, err := parseWAV(raw)
	if err != nil || gotRate != rate || gotFrames != frames {
		return 0, fmt.Errorf("automix: bridge format mismatch: %d/%d", gotRate, gotFrames)
	}
	var peak float64
	for i := 44; i+1 < len(raw); i += 4 {
		for _, at := range []int{i, i + 2} {
			v := math.Abs(float64(pcm16(binary.LittleEndian.Uint16(raw[at:at+2]))) / 32768)
			peak = max(peak, v)
		}
	}
	return peak, nil
}

func pcm16(v uint16) int16 { return int16(v) } //nolint:gosec // PCM sample conversion

func validateHistory(history []string) error {
	if len(history) > maxHistoryEntries {
		return errors.New("automix: history too long")
	}
	for _, r := range history {
		if len(r) > maxRecipeString {
			return errors.New("automix: history entry too long")
		}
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
	if len(req.A.CatalogID) == 0 || len(req.A.CatalogID) > maxCatalogString ||
		len(req.B.CatalogID) == 0 || len(req.B.CatalogID) > maxCatalogString ||
		len(req.A.Rendition) == 0 || len(req.A.Rendition) > maxCatalogString ||
		len(req.B.Rendition) == 0 || len(req.B.Rendition) > maxCatalogString ||
		len(req.CacheDir) > maxPathString {
		return 0, 0, 0, errors.New("automix: invalid request identity")
	}
	if len(req.fixtureA) > maxMetaBytes || len(req.fixtureB) > maxMetaBytes {
		return 0, 0, 0, errors.New("automix: fixture metadata too large")
	}
	if err := validateHistory(req.History); err != nil {
		return 0, 0, 0, err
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
	if req.B.StartSample != 0 || req.B.TotalSamples <= 0 || int64(fb) > req.B.TotalSamples {
		return 0, 0, 0, errors.New("automix: B must be a head starting at sample 0 with enough frames")
	}
	return ra, fa, fb, nil
}

func finite(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }

func workerThreads() int {
	n := 3
	if v := os.Getenv("AUX_AUTOMIX_THREADS"); v == "2" {
		n = 2
	}
	return n
}
