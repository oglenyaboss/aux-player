//go:build linux && cgo

package browserless

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/oglenyaboss/aux-player/internal/automix"
	"github.com/oglenyaboss/aux-player/internal/player"
	"github.com/oglenyaboss/aux-player/internal/player/browserless/license"
	"github.com/oglenyaboss/aux-player/internal/provider"
	"github.com/oglenyaboss/aux-player/internal/vibeai"
	"github.com/oglenyaboss/aux-player/internal/vibeai/llm"
)

type pipelineRender struct {
	result automix.TransitionResult
	bridge []byte
	err    error
}

func fixtureFeatures(input automix.Input) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{"catalog_id":%q,"rendition":%q,"bpm":120,"energy_db":-18}`, input.CatalogID, input.Rendition))
}

func pipelineFixtureMeta(t *testing.T, dir, id string, bpm, energy int) string {
	t.Helper()
	idHash := sha256.Sum256([]byte(id))
	renditionHash := sha256.Sum256([]byte("head"))
	path := filepath.Join(dir, fmt.Sprintf("v%d-%x-%x-head.json", automix.CacheVersion, idHash[:8], renditionHash[:8]))
	raw := fmt.Sprintf(`{"version":%d,"catalog_id":%q,"rendition":"head","window":"head","sample_rate":44100,"frames":44100,"start_sample":0,"total_samples":441000,"duration_s":1,"bpm":%d,"beats":[],"downbeats":[],"energy_db":%d,"onsets_10ms":0,"intro_end":0,"levels":{}}`, automix.CacheVersion, id, bpm, energy)
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatalf("write pipeline cache fixture %s: %v", id, err)
	}
	return path
}

type pipelineFakeSong struct{ id, artist, title string }

type pipelineCatalogTransport struct {
	loopback http.RoundTripper
	songs    map[string]pipelineFakeSong
}

func (t *pipelineCatalogTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodGet && req.URL.Scheme == "https" &&
		req.URL.Host == "amp-api.music.apple.com" && req.URL.Path == "/v1/catalog/us/search" {
		song, ok := t.songs[req.URL.Query().Get("term")]
		if !ok {
			return nil, fmt.Errorf("unexpected fake catalog request: %s", req.URL.String())
		}
		body := fmt.Sprintf(`{"results":{"songs":{"data":[{"id":%q,"attributes":{"artistName":%q,"name":%q,"albumName":"LP","releaseDate":"2024-01-01","durationInMillis":1000}}]}}}`, song.id, song.artist, song.title)
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	}
	host := req.URL.Hostname()
	if host == "127.0.0.1" || host == "::1" || host == "localhost" {
		return t.loopback.RoundTrip(req)
	}
	return nil, fmt.Errorf("blocked network request: %s %s", req.Method, req.URL.String())
}

func pipelineToolResponse(id, name, args string) []byte {
	b, _ := json.Marshal(map[string]any{
		"choices": []any{map[string]any{
			"message": map[string]any{
				"role": "assistant",
				"tool_calls": []any{map[string]any{
					"id":   id,
					"type": "function",
					"function": map[string]any{
						"name":      name,
						"arguments": args,
					},
				}},
			},
			"finish_reason": "tool_calls",
		}},
	})
	return b
}

func pipelineVibeOrder(t *testing.T, enabled bool, cacheDir string) []string {
	t.Helper()
	for _, path := range []string{
		pipelineFixtureMeta(t, cacheDir, "A", 120, -18),
		pipelineFixtureMeta(t, cacheDir, "B", 96, -14),
		pipelineFixtureMeta(t, cacheDir, "C", 122, -19),
	} {
		defer func() {
			if err := os.Remove(path); err != nil {
				t.Error(err)
			}
		}()
	}
	catalog := &pipelineCatalogTransport{loopback: http.DefaultTransport, songs: map[string]pipelineFakeSong{
		"B Beta":  {id: "B", artist: "B", title: "Beta"},
		"C Gamma": {id: "C", artist: "C", title: "Gamma"},
	}}
	saved := http.DefaultTransport
	http.DefaultTransport = catalog
	defer func() { http.DefaultTransport = saved }()

	var calls atomic.Int32
	var guidance, hints atomic.Value
	llmServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		call := calls.Add(1)
		var response []byte
		switch call {
		case 1:
			guidance.Store(string(body))
			response = pipelineToolResponse("p", "set_plan", `{"seeds":[],"exclusions":[]}`)
		case 2:
			response = pipelineToolResponse("s", "search_tracks", `{"queries":[{"artist":"B","title":"Beta"},{"artist":"C","title":"Gamma"}]}`)
		case 3:
			hints.Store(string(body))
			response = pipelineToolResponse("u", "submit_candidates", `{"tracks":[{"id":"C","why":"lower energy first"},{"id":"B","why":"then the lift"}],"note":"deliberate tempo reset"}`)
		default:
			http.Error(w, "unexpected model call", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(response)
	}))
	defer llmServer.Close()

	engine, err := vibeai.Start(t.Context(), vibeai.Config{
		AppleDeveloperToken: t.Name(),
		AppleUserToken:      t.Name(),
		LLM:                 llm.Config{BaseURL: llmServer.URL, APIKey: t.Name(), Model: "pipeline"},
		PortionSize:         2,
		Lang:                "en",
		LoadLibrary: func(context.Context) ([]vibeai.Song, []vibeai.Song, error) {
			library := []vibeai.Song{{ID: "A", Artist: "A", Title: "Alpha"}, {ID: "B", Artist: "B", Title: "Beta"}, {ID: "C", Artist: "C", Title: "Gamma"}}
			return library, nil, nil
		},
	}, nil)
	if err != nil {
		t.Fatalf("vibeai.Start: %v", err)
	}
	portion, err := engine.TurnWithAutoMix(t.Context(), "keep the flow", vibeai.AutoMixContext{
		Enabled: enabled, CurrentCatalogID: "A", CacheDir: cacheDir,
	})
	if err != nil {
		t.Fatalf("vibeai.TurnWithAutoMix: %v", err)
	}
	if got := calls.Load(); got != 3 {
		t.Fatalf("model calls = %d, want 3", got)
	}
	first, _ := guidance.Load().(string)
	if !strings.Contains(first, "AutoMix transition context: the current track is 120 BPM") {
		t.Fatalf("model never saw the current track's cached BPM: %s", first)
	}
	text, _ := hints.Load().(string)
	var request struct {
		Messages []struct {
			Role       string `json:"role"`
			Content    string `json:"content"`
			ToolCallID string `json:"tool_call_id"`
		} `json:"messages"`
	}
	if err := json.Unmarshal([]byte(text), &request); err != nil {
		t.Fatalf("decode model request: %v", err)
	}
	var searchResult string
	for _, message := range request.Messages {
		if message.Role == "tool" && message.ToolCallID == "s" {
			searchResult = message.Content
		}
	}
	for prefix, hints := range map[string]string{
		"- C · C — Gamma": "[122 BPM] · [-19 dBFS]",
		"- B · B — Beta":  "[96 BPM] · [-14 dBFS]",
	} {
		found := false
		for line := range strings.SplitSeq(searchResult, "\n") {
			if strings.HasPrefix(line, prefix) && strings.Contains(line, hints) {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("model never saw %q for %q: %s", hints, prefix, searchResult)
		}
	}
	if len(portion.Tracks) != 2 || !slices.Equal([]string{portion.Tracks[0].ID, portion.Tracks[1].ID}, []string{"C", "B"}) {
		t.Fatalf("portion order = %+v, want C then B", portion.Tracks)
	}
	if c, b := portion.Tracks[0], portion.Tracks[1]; c.BPM != 122 || c.Energy != -19 || b.BPM != 96 || b.Energy != -14 {
		t.Fatalf("portion returned without cached metadata: %+v", portion.Tracks)
	}
	return []string{"A", portion.Tracks[0].ID, portion.Tracks[1].ID}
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
	ids := pipelineVibeOrder(t, f.p.cfg.AutoMixEnabled(), f.p.cfg.AutoMixCacheDir)
	f.sources["B"], f.sources["C"] = f.sources["C"], f.sources["B"]
	byID := make(map[string]provider.Track, len(f.tracks))
	for _, track := range f.tracks {
		track.Duration = f.sources[track.ID].duration + time.Second
		byID[track.ID] = track
	}
	for i, id := range ids {
		f.tracks[i] = byID[id]
	}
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

func TestExplicitSkipArmsNextPairForAutoMix(t *testing.T) {
	f := newMixFixture(t, 44100)
	f.tracks = append([]provider.Track{{ID: "X", Title: "X", CatalogID: "X"}}, f.tracks...)
	f.prepare = func(_ context.Context, id string) error {
		if id == "X" {
			return errors.Join(license.ErrExplicitRestricted, license.ErrTrackUnavailable)
		}
		return nil
	}
	f.play(t, true)
	waitState(t, f.states, func(s player.State) bool { return s.SkippedID == "X" })
	f.waitTrack(t, "A")
	if got := f.p.QueueIndex(); got != 1 {
		t.Fatalf("index=%d, want 1: exactly one advance past X", got)
	}
	req := awaitCommit(t, f.requests)
	if req.A.CatalogID != "A" || req.B.CatalogID != "B" {
		t.Fatalf("pair=%s->%s, want A->B eligible after the explicit skip", req.A.CatalogID, req.B.CatalogID)
	}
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
