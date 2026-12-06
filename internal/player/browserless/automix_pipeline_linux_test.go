//go:build linux && cgo

package browserless

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/oglenyaboss/aux-player/internal/automix"
)

type pipelineRender struct {
	result automix.TransitionResult
	bridge []byte
	err    error
}

func fixtureFeatures(input automix.Input) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{"catalog_id":%q,"rendition":%q,"bpm":120,"energy_db":-18}`, input.CatalogID, input.Rendition))
}

func trackWorkerGroups(t *testing.T) func() {
	t.Helper()
	dir := t.TempDir()
	pids := filepath.Join(dir, "pids")
	py := filepath.Join(dir, "python")
	if err := os.WriteFile(py, []byte("#!/bin/sh\necho $$ >> \"$AUX_TEST_PIDS\"\nexec python3 \"$@\"\n"), 0700); err != nil { //nolint:gosec // executable test interpreter wrapper
		t.Fatal(err)
	}
	t.Setenv("AUX_TEST_PIDS", pids)
	t.Setenv("AUX_AUTOMIX_PYTHON", py)
	return func() {
		raw, err := fs.ReadFile(os.DirFS(dir), "pids")
		if err != nil {
			t.Fatal(err)
		}
		groups := strings.Fields(string(raw))
		if len(groups) != 2 {
			t.Fatalf("expected two Python worker groups, got %v", groups)
		}
		for _, group := range groups {
			pid, err := strconv.Atoi(group)
			if err != nil || pid <= 0 {
				t.Fatal("invalid worker PID", group)
			}
			if err := syscall.Kill(-pid, 0); !errors.Is(err, syscall.ESRCH) {
				t.Fatalf("worker group %d still present: %v", pid, err)
			}
		}
	}
}

func TestAutoMixPlayerRenderedPipeline(t *testing.T) {
	const rate = 44100
	t.Setenv("AUX_NULL_AUDIO", "1")
	groups := []int{90, 90, 90, 90}
	f := newConfiguredMixFixture(t, rate, true, groups, groups)
	dir := t.TempDir()
	events, pcm := filepath.Join(dir, "events"), filepath.Join(dir, "pcm")
	if !f.sink.RecordTestHandoffs(events, pcm) {
		t.Fatal("clocked PCM recorder unavailable")
	}
	checkWorkers := trackWorkerGroups(t)
	work := t.TempDir()
	t.Setenv("TMPDIR", work)
	rendered := make(chan pipelineRender, 2)
	f.render = func(ctx context.Context, req automix.Req) (automix.TransitionResult, error) {
		r, err := automix.PlanAndRenderFixture(ctx, req, fixtureFeatures(req.A), fixtureFeatures(req.B))
		v := pipelineRender{result: r, err: err}
		if err == nil {
			v.bridge, v.err = os.ReadFile(r.BridgePath)
		}
		rendered <- v
		return r, err
	}
	ended := make(chan struct{}, 1)
	f.sink.afterEOS = func() { ended <- struct{}{} }
	f.playQueue(t)
	f.waitTrack(t, "A")
	var refs [][]byte
	var origin, frames int64
	var previous uint64
	var history []string
	ids := []string{"A", "B", "C"}
	for i, id := range ids {
		a := f.sources[id]
		end := a.totalSamples
		cut := len(a.fullADTS)
		var v pipelineRender
		if i < len(ids)-1 {
			req := awaitCommit(t, f.requests)
			if req.A.CatalogID != id || req.B.CatalogID != ids[i+1] || !slices.Equal(req.History, history) {
				t.Fatalf("unexpected render request for %s: %s→%s, history %v", id, req.A.CatalogID, req.B.CatalogID, req.History)
			}
			select {
			case v = <-rendered:
			case <-time.After(15 * time.Second):
				t.Fatal("no worker result")
			}
			r := v.result
			if v.err != nil || r.Recipe != "clean_segue" || len(v.bridge) != 44+r.BridgeFrames*4 {
				t.Fatalf("%s render: recipe %q, bridge bytes %d, error %v", id, r.Recipe, len(v.bridge), v.err)
			}
			au := (r.AStartSample + automixEncoderTrim) / automixFramesPerAU
			end = au*automixFramesPerAU - automixEncoderTrim
			cut = a.fullFrames[au].start
		}
		var get playerGET
		select {
		case get = <-f.gets:
		case <-time.After(12 * time.Second):
			t.Fatalf("no %s GET", id)
		}
		key, _, _ := strings.Cut(get.marker, "-")
		gen, err := strconv.ParseUint(key, 10, 64)
		firstAU := max(0, (origin+automixEncoderTrim)/automixFramesPerAU-automixDefaultPrerollAUs)
		if err != nil || gen <= previous || get.id != a.streamID || !bytes.Equal(get.data, a.fullADTS[a.fullFrames[firstAU].start:cut]) {
			t.Fatalf("%s: wrong generation or delivered AAC interval", id)
		}
		previous = gen
		refs = append(refs, a.pcmRange(t, origin, end))
		frames += end - origin
		if i == len(ids)-1 {
			break
		}
		r := v.result
		history = append([]string{r.Recipe}, history...)
		bridge := append(bytes.Clone(a.pcmRange(t, end, r.AStartSample)), v.bridge[44:]...)
		if !bytes.Equal(f.waitGET(t, "bridge", ""), automixWAV(bridge, rate)) {
			t.Fatalf("%s delivered WAV differs from its source residual + worker bridge", id)
		}
		refs = append(refs, bridge)
		for _, want := range []mixBoundary{{gen, mixBridge, end, samplesDuration(frames, rate)}, {gen, mixB, r.BResumeSample, samplesDuration(frames+int64(len(bridge)/4), rate)}} {
			if got := awaitCommit(t, f.sink.marks); got != want {
				t.Fatalf("%s boundary %+v, want %+v", id, got, want)
			}
		}
		frames += int64(len(bridge) / 4)
		origin = r.BResumeSample
		if !slices.Equal(f.history(), history) {
			t.Fatalf("played recipe history %v, want %v", f.history(), history)
		}
		if s := f.waitTrack(t, ids[i+1]); s.Position != samplesDuration(origin, rate) || f.p.QueueIndex() != i+1 {
			t.Fatalf("wrong child position %v or queue index %d", s.Position, f.p.QueueIndex())
		}
	}
	awaitCommit(t, ended)
	if err := f.p.Close(); err != nil {
		t.Fatal(err)
	}
	if f.sink.exactOpens.Load() != 1 || f.sink.opens.Load() != 0 || f.aacOpens.Load() != 3 || len(f.gets)+len(f.sink.marks)+len(f.sink.starts)+len(f.requests) != 0 {
		t.Fatal("extra transport open, input, or track advance")
	}
	verifyPipelinePCM(t, rate, os.DirFS(dir), refs)
	if entries, err := os.ReadDir(work); err != nil || len(entries) != 0 {
		t.Fatalf("temporary audio workspace not empty: %v (%v)", entries, err)
	}
	for _, id := range ids {
		meta, ok := automix.ReadCachedMeta(f.p.cfg.AutoMixCacheDir, id)
		if !ok || meta.BPM != 120 || meta.Energy != -18 {
			t.Fatalf("%s: rendered metadata unavailable to the picker: %+v", id, meta)
		}
	}
	checkWorkers()
}

func verifyPipelinePCM(t *testing.T, rate int, files fs.FS, refs [][]byte) {
	t.Helper()
	rows, err := fs.ReadFile(files, "events")
	if err != nil {
		t.Fatal(err)
	}
	pcm, err := fs.ReadFile(files, "pcm")
	if err != nil {
		t.Fatal(err)
	}
	var frame, phaseStart int64
	var phase, offset int
	var peak float64
	for row := range strings.SplitSeq(strings.TrimSpace(string(rows)), "\n") {
		if !strings.HasPrefix(row, "pcm ") {
			continue
		}
		var id, hz, bpf, size int
		var format string
		var pts, dur, start, base, at int64
		if _, err := fmt.Sscanf(row, "pcm %d %s %d %d %d %d %d %d %d %d", &id, &format, &hz, &bpf, &size, &pts, &dur, &start, &base, &at); err != nil {
			t.Fatal(err)
		}
		stereo := format == "S16LE" && bpf == 4 || format == "F32LE" && bpf == 8
		if phase >= len(refs) || id != phase+1 || hz != rate || !stereo || size <= 0 || size%bpf != 0 || size > len(pcm) {
			t.Fatalf("invalid handoff: %s", row)
		}
		count := size / bpf
		if offset+count*4 > len(refs[phase]) || start != 0 || base != samplesDuration(phaseStart, rate).Nanoseconds() || base+pts != samplesDuration(frame, rate).Nanoseconds() || base+pts+dur != samplesDuration(frame+int64(count), rate).Nanoseconds() {
			t.Fatalf("phase %d at frame %d: unexpected length or timestamp: %s", phase, frame, row)
		}
		for i := range count * 2 {
			sample := float64(int16(binary.LittleEndian.Uint16(pcm[2*i:]))) //nolint:gosec // signed PCM bits
			if format == "F32LE" {
				sample = float64(math.Float32frombits(binary.LittleEndian.Uint32(pcm[4*i:]))) * 32768
			}
			want := int16(binary.LittleEndian.Uint16(refs[phase][offset+i*2:])) //nolint:gosec // signed PCM bits
			tolerance := 1.01
			if phase%2 == 1 {
				tolerance = 0
			}
			if !(math.Abs(sample-float64(want)) <= tolerance) {
				t.Fatalf("phase %d frame %d: got sample %.3f, want %d", phase, frame+int64(i/2), sample, want)
			}
			peak = math.Max(peak, math.Abs(sample)/32768)
		}
		pcm = pcm[size:]
		frame += int64(count)
		offset += count * 4
		if offset == len(refs[phase]) {
			t.Logf("phase %d: frames [%d,%d)", phase, phaseStart, frame)
			phase++
			offset = 0
			phaseStart = frame
		}
	}
	if phase != len(refs) || len(pcm) != 0 || !(peak < .95) {
		t.Fatalf("recorded %d/%d phases, %d unaccounted bytes, delivered peak %.5f", phase, len(refs), len(pcm), peak)
	}
	t.Logf("%d delivered frames, decoded peak %.5f", frame, peak)
}
