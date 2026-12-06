//go:build linux || darwin || windows

package browserless

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const automixDebugQueue = 64

var (
	errAutomixBadPause            = errors.New("automix: ambiguous pause state")
	errAutomixMissingArmInput     = errors.New("automix: missing generation or sink")
	errAutomixUnknownStream       = errors.New("automix: unknown stream")
	errAutomixNoVerifiedAACLC     = errors.New("automix: no verified AAC-LC stream")
	errAutomixUnsupportedRate     = errors.New("automix: unsupported rate")
	errAutomixNoManifest          = errors.New("automix: no manifest or track duration")
	errAutomixAmbiguousSegment    = errors.New("automix: ambiguous segment AU boundary")
	errAutomixManifestDuration    = errors.New("automix: track duration disagrees with manifest AUs")
	errAutomixShortTrack          = errors.New("automix: track shorter than encoder trim")
	errAutomixInvalidRemainder    = errors.New("automix: invalid source remainder")
	errAutomixAmbiguousOrigin     = errors.New("automix: ambiguous source origin")
	errAutomixReaderUnavailable   = errors.New("automix: reader unavailable")
	errAutomixDuplicateGeneration = errors.New("automix: generation already armed")
)

type automixDebug struct {
	w       io.Writer
	events  chan string
	done    chan struct{}
	mu      sync.RWMutex
	stopped bool
	dropped atomic.Uint64
}

func newAutomixDebug(w io.Writer) *automixDebug {
	if w == nil {
		return nil
	}
	d := &automixDebug{
		w:      w,
		events: make(chan string, automixDebugQueue),
		done:   make(chan struct{}),
	}
	go d.run()
	return d
}

func (d *automixDebug) run() {
	defer close(d.done)
	for line := range d.events {
		_, _ = io.WriteString(d.w, line)
	}
	_, _ = fmt.Fprintf(d.w, "%s  [automix] gen=0 event=close dropped=%d\n", time.Now().Format("2006-01-02 15:04:05.000"), d.dropped.Load())
}

func (d *automixDebug) close() {
	if d == nil {
		return
	}
	d.mu.Lock()
	if !d.stopped {
		d.stopped = true
		close(d.events)
	}
	d.mu.Unlock()
	<-d.done
}

func (d *automixDebug) emitf(gen uint64, event, format string, args ...any) {
	if d == nil {
		return
	}
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.stopped {
		return
	}
	line := fmt.Sprintf("%s  [automix] gen=%d event=%s", time.Now().Format("2006-01-02 15:04:05.000"), gen, event)
	if format != "" {
		line += " " + fmt.Sprintf(format, args...)
	}
	select {
	case d.events <- line + "\n":
	default:
		d.dropped.Add(1)
	}
}

func (d *automixDebug) emitFinish(gen uint64, reason automixFinish, recipe string) {
	switch reason {
	case finishStage:
		d.emitf(gen, "commit", "reason=%s recipe=%s", safeAutomixFinish(reason), safeRecipe(recipe))
	case finishDisarm, finishRetire, finishClose:
		d.emitf(gen, "cancel", "reason=%s", safeAutomixFinish(reason))
	default:
		d.emitf(gen, "fallback", "reason=%s", safeAutomixFinish(reason))
	}
}

func safeRecipe(recipe string) string {
	switch recipe {
	case "airgap_drop", "hpf_svf_wash", "acapella_smooth_bed", "echo_out_djm", "vinyl_brake_platter", "clean_segue":
		return recipe
	default:
		return "other"
	}
}

func safeAutomixFinish(reason automixFinish) string {
	switch reason {
	case finishStage, finishStageRefused, finishOrdinary, finishReadDeadline, finishClockInactive,
		finishSourceChanged, finishLatePlan, finishDisarm, finishRetire, finishClose:
		return string(reason)
	default:
		return "unspecified"
	}
}

func automixArmClass(err error) string {
	switch {
	case errors.Is(err, errAutomixBadPause), errors.Is(err, errAutomixMissingArmInput):
		return "invalid_request"
	case errors.Is(err, errAutomixUnknownStream):
		return "unknown_stream"
	case errors.Is(err, errAutomixNoVerifiedAACLC):
		return "no_verified_aac_lc"
	case errors.Is(err, errAutomixUnsupportedRate), errors.Is(err, errAutomixNoManifest), errors.Is(err, errAutomixShortTrack):
		return "invalid_manifest"
	case errors.Is(err, errAutomixAmbiguousSegment):
		return "ambiguous_segment_boundary"
	case errors.Is(err, errAutomixManifestDuration):
		return "manifest_duration_mismatch"
	case errors.Is(err, errAutomixInvalidRemainder):
		return "invalid_remainder"
	case errors.Is(err, errAutomixAmbiguousOrigin):
		return "ambiguous_source_origin"
	case errors.Is(err, errAutomixReaderUnavailable):
		return "reader_unavailable"
	case errors.Is(err, errAutomixDuplicateGeneration):
		return "duplicate_generation"
	default:
		return "other"
	}
}

func automixEnabledName(on bool) string {
	if on {
		return "on"
	}
	return "off"
}

func automixReadinessName(r mixReadiness) string {
	switch r {
	case mixReady:
		return "ready"
	case mixUnavailable:
		return "unavailable"
	default:
		return "unchecked"
	}
}

func automixPhaseName(p mixPhase) string {
	switch p {
	case mixBridge:
		return "bridge"
	case mixB:
		return "b"
	default:
		return "a"
	}
}

func automixPreflightClass(reason string) string {
	switch {
	case reason == "automix worker requires Linux":
		return "platform"
	case strings.HasPrefix(reason, "cannot create preflight workspace:"):
		return "workspace"
	case strings.HasPrefix(reason, "cannot extract worker:"):
		return "worker"
	case strings.HasPrefix(reason, "cannot check required imports:"), strings.HasPrefix(reason, "required Python imports missing:"):
		return "dependencies"
	case strings.HasPrefix(reason, "required tool not found:"):
		return "tool"
	case strings.Contains(reason, "not a readable local file: AUX_AUTOMIX_"):
		return "checkpoint"
	case strings.HasPrefix(reason, "worker interpreter failed probe:"), strings.HasPrefix(reason, "python3 not found:"), strings.HasPrefix(reason, "AUX_AUTOMIX_PYTHON"):
		return "interpreter"
	default:
		return "unavailable"
	}
}

var automixTimingFields = []struct{ from, to string }{
	{"import_s", "import"},
	{"beat_init_s", "beat_init"},
	{"model_load_s", "model_load"},
	{"beat_tail_s", "beat_tail"},
	{"beat_head_s", "beat_head"},
	{"separate_tail_s", "separate_tail"},
	{"separate_head_s", "separate_head"},
}

func automixStageTimings(timings map[string]float64) string {
	if len(timings) == 0 {
		return ""
	}
	var fields strings.Builder
	for _, key := range automixTimingFields {
		if v, ok := timings[key.from]; ok && v >= 0 && v < 86400 {
			fmt.Fprintf(&fields, " %s_ms=%.1f", key.to, v*1000)
		}
	}
	return fields.String()
}
