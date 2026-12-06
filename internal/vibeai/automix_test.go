package vibeai

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/oglenyaboss/aux-player/internal/automix"
	"github.com/oglenyaboss/aux-player/internal/vibeai/llm"
)

func automixFixture(t *testing.T, dir, catalogID string, bpm, energy float64) {
	t.Helper()
	prefix := sha256.Sum256([]byte(catalogID))
	rendition := sha256.Sum256([]byte("head"))
	name := fmt.Sprintf("v%d-%s-%s-head.json", automix.CacheVersion,
		hex.EncodeToString(prefix[:8]), hex.EncodeToString(rendition[:8]))
	meta := map[string]any{
		"version":       automix.CacheVersion,
		"catalog_id":    catalogID,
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
	if err := os.WriteFile(filepath.Join(dir, name), raw, 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	got, ok := automix.ReadCachedMeta(dir, catalogID)
	if !ok || got.BPM != bpm || got.Energy != energy {
		t.Fatalf("fixture not readable: %+v, ok %v", got, ok)
	}
}

func automixTestEngine(t *testing.T, ch *fakeChatter, ui UI) *Engine {
	t.Helper()
	e := newTestEngineUI(t, ch, ui)
	e.session = NewSession(nil, nil, 2)
	e.agent.Session = e.session
	be := &fakeBackend{searches: map[string][]Song{
		"A|": {{ID: "A", Artist: "A", Title: "Alpha", Album: "LP", Year: "2024"}},
		"B|": {{ID: "B", Artist: "B", Title: "Beta", Album: "LP", Year: "2024"}},
		"C|": {{ID: "C", Artist: "C", Title: "Gamma", Album: "LP", Year: "2024"}},
		"D|": {{ID: "D", Artist: "D", Title: "Delta", Album: "LP", Year: "2024"}},
	}}
	e.agent.Backend = be
	return e
}

func automixResponses(order string) []llm.Response {
	return []llm.Response{
		toolResp(call("p", "set_plan", `{"seeds":[],"exclusions":[]}`)),
		toolResp(call("s", "search_tracks", `{"queries":[{"artist":"A"},{"artist":"B"}]}`)),
		toolResp(call("u", "submit_candidates", order)),
	}
}

func automixRun(t *testing.T, am AutoMixContext, order string, ui UI) (*fakeChatter, Portion) {
	t.Helper()
	ch := &fakeChatter{resps: automixResponses(order)}
	e := automixTestEngine(t, ch, ui)
	p, err := e.TurnWithAutoMix(context.Background(), "request", am)
	if err != nil {
		t.Fatalf("TurnWithAutoMix: %v", err)
	}
	return ch, p
}

func capturedLine(msgs [][]llm.Message, id string) string {
	for _, batch := range msgs {
		for _, m := range batch {
			if m.Role != "tool" {
				continue
			}
			for line := range strings.SplitSeq(m.Content, "\n") {
				if strings.HasPrefix(line, "- "+id+" · ") {
					return line
				}
			}
		}
	}
	return ""
}

func capturedUserText(msgs [][]llm.Message) string {
	var b strings.Builder
	for _, batch := range msgs {
		for _, m := range batch {
			if m.Role == "user" {
				b.WriteString(m.Content)
				b.WriteString("\n")
			}
		}
	}
	return b.String()
}

func TestAutoMixPickerDebugReportsCacheWithoutLoggingInput(t *testing.T) {
	cache := t.TempDir()
	automixFixture(t, cache, "A", 125, -18)
	for _, enabled := range []bool{false, true} {
		ch := &fakeChatter{resps: automixResponses(`{"tracks":[{"id":"A","why":"w"},{"id":"B","why":"w"}]}`)}
		e := automixTestEngine(t, ch, &fakeUI{})
		var debug bytes.Buffer
		e.cfg.AutoMixDebug = &debug
		_, err := e.TurnWithAutoMix(t.Context(), "private listener request", AutoMixContext{
			Enabled: enabled, CurrentCatalogID: "A", CacheDir: cache,
		})
		if err != nil {
			t.Fatal(err)
		}
		if !enabled {
			if debug.Len() != 0 {
				t.Fatal("AutoMix off wrote picker diagnostics")
			}
			continue
		}
		line := debug.String()
		for _, want := range []string{"[automix] picker", "current_hint=true", "cache_hits=1 cache_misses=1", "cache_ms=", "selected=2 ok=true"} {
			if !strings.Contains(line, want) {
				t.Fatalf("debug line lacks %q: %s", want, line)
			}
		}
		if strings.Contains(line, "private listener request") || strings.Contains(line, cache) {
			t.Fatal("picker diagnostics exposed user input or cache path")
		}
	}
}

func TestAutoMixCachedHintsBeforeSelection(t *testing.T) {
	cache := t.TempDir()
	automixFixture(t, cache, "A", 125, -18)
	ui := &fakeUI{}
	ch, portion := automixRun(t, AutoMixContext{Enabled: true, CurrentCatalogID: "A", CacheDir: cache},
		`{"tracks":[{"id":"A","why":"w"},{"id":"B","why":"w"}]}`, ui)

	aLine, bLine := capturedLine(ch.got, "A"), capturedLine(ch.got, "B")
	if !strings.Contains(aLine, "[125 BPM]") || !strings.Contains(aLine, "[-18 dBFS]") {
		t.Fatalf("cached candidate line = %q, want BPM and energy hints", aLine)
	}
	baseCh, _ := automixRun(t, AutoMixContext{},
		`{"tracks":[{"id":"A","why":"w"},{"id":"B","why":"w"}]}`, &fakeUI{})
	if want := capturedLine(baseCh.got, "B"); bLine != want {
		t.Fatalf("uncached candidate line = %q, baseline = %q", bLine, want)
	}
	if len(portion.Tracks) != 2 || portion.Tracks[0].BPM != 125 || portion.Tracks[0].Energy != -18 {
		t.Fatalf("returned tracks = %+v, want A with BPM 125 and energy -18", portion.Tracks)
	}
	if portion.Tracks[1].BPM != 0 || portion.Tracks[1].Energy != 0 {
		t.Fatalf("uncached track = %+v, want zero metadata", portion.Tracks[1])
	}
	if len(ui.picks) == 0 || ui.picks[0].Track.BPM != 125 || ui.picks[0].Track.Energy != -18 {
		t.Fatalf("first pick = %+v, want cached metadata on the early accepted pick", ui.picks)
	}
}

func TestAutoMixRepeatedMissAndHintPrecision(t *testing.T) {
	missDir := t.TempDir()
	lookup := newTrackMetaLookup(AutoMixContext{Enabled: true, CacheDir: missDir})
	if _, ok := lookup.get("miss"); ok {
		t.Fatal("preexisting hit")
	}
	automixFixture(t, missDir, "miss", 123, -15)
	if _, ok := lookup.get("miss"); ok {
		t.Fatal("miss was read again after file appeared")
	}
	hitDir := t.TempDir()
	automixFixture(t, hitDir, "hit", 125, -18)
	hit := newTrackMetaLookup(AutoMixContext{Enabled: true, CacheDir: hitDir})
	if m, ok := hit.get("hit"); !ok || m.BPM != 125 {
		t.Fatalf("first hit = %+v, ok %v", m, ok)
	}
	files, err := filepath.Glob(filepath.Join(hitDir, "*.json"))
	if err != nil || len(files) == 0 {
		t.Fatalf("fixture files = %v, err %v", files, err)
	}
	for _, f := range files {
		if err := os.Remove(f); err != nil {
			t.Fatalf("remove %s: %v", f, err)
		}
	}
	if m, ok := hit.get("hit"); !ok || m.BPM != 125 {
		t.Fatalf("hit was read again after deletion: %+v, ok %v", m, ok)
	}

	cache := t.TempDir()
	automixFixture(t, cache, "A", 125.55, -18.27)
	precise := newTrackMetaLookup(AutoMixContext{Enabled: true, CacheDir: cache})
	for range 2 {
		meta, ok := precise.get("A")
		if !ok || meta.BPM != 125.55 {
			t.Fatalf("repeated hit = %+v, ok %v", meta, ok)
		}
	}

	ch, _ := automixRun(t, AutoMixContext{Enabled: true, CurrentCatalogID: "A", CacheDir: cache},
		`{"tracks":[{"id":"A","why":"w"},{"id":"B","why":"w"}]}`, &fakeUI{})
	line := capturedLine(ch.got, "A")
	if !strings.Contains(line, "[125.6 BPM]") || !strings.Contains(line, "[-18.3 dBFS]") {
		t.Fatalf("candidate line = %q, want one-decimal hints", line)
	}
	if user := capturedUserText(ch.got); !strings.Contains(user, "125.6 BPM") {
		t.Fatalf("turn guidance = %q, want 125.6 BPM", user)
	}
}

func TestAutoMixNearestRetryCarriesHints(t *testing.T) {
	cache := t.TempDir()
	automixFixture(t, cache, "101", 125, -18)
	ch := &fakeChatter{resps: []llm.Response{
		toolResp(call("p", "set_plan", `{"seeds":[],"exclusions":[]}`)),
		toolResp(call("s", "submit_candidates", `{"tracks":[{"artist":"Ghost","title":"Wrong","why":"w"}]}`)),
		toolResp(call("u", "submit_candidates", `{"tracks":[{"id":"101","why":"w"},{"artist":"B","title":"Two","why":"w"}]}`)),
	}}
	ui := &fakeUI{}
	e := automixTestEngine(t, ch, ui)
	e.agent.Backend.(*fakeBackend).searches["Ghost|Wrong"] = []Song{
		{ID: "101", Artist: "Ghost", Title: "Right", Album: "LP", Year: "2022"},
	}
	portion, err := e.TurnWithAutoMix(t.Context(), "request", AutoMixContext{Enabled: true, CacheDir: cache})
	if err != nil {
		t.Fatalf("turn: %v", err)
	}
	if len(ch.got) < 3 {
		t.Fatalf("model calls = %d, want 3", len(ch.got))
	}
	last := ch.got[len(ch.got)-1]
	if len(last) == 0 || !strings.Contains(last[len(last)-1].Content, "125 BPM") ||
		!strings.Contains(last[len(last)-1].Content, "-18 dBFS") {
		t.Fatalf("nearest retry response = %+v, want cached hints", last)
	}
	if len(ui.picks) == 0 || ui.picks[0].Reason != "not in Apple Music; nearest by this artist: 101 · Ghost — Right (LP, 2022)" {
		t.Fatalf("UI rejection = %+v, want unchanged plain text", ui.picks)
	}
	if len(portion.Tracks) == 0 || portion.Tracks[0].ID != "101" ||
		portion.Tracks[0].BPM != 125 || portion.Tracks[0].Energy != -18 {
		t.Fatalf("returned portion = %+v, want 101 with cached metadata", portion.Tracks)
	}
}

func TestAutoMixGuidanceDoesNotReorderSubmittedTracks(t *testing.T) {
	cache := t.TempDir()
	automixFixture(t, cache, "A", 125, -18)
	ui := &fakeUI{}
	ch, portion := automixRun(t, AutoMixContext{Enabled: true, CurrentCatalogID: "A", CacheDir: cache},
		`{"tracks":[{"id":"B","why":"w"},{"id":"A","why":"w"}]}`, ui)

	user := capturedUserText(ch.got)
	for _, want := range []string{"125 BPM", "1:1", "2:1", "1:2", "7%", "0.0s", "reset"} {
		if !strings.Contains(user, want) {
			t.Errorf("turn guidance missing %q:\n%s", want, user)
		}
	}
	if len(ui.picks) == 0 || ui.picks[0].Track.ID != "B" {
		t.Fatalf("first pick = %+v, want B", ui.picks)
	}
	got := []string{portion.Tracks[0].ID, portion.Tracks[1].ID}
	if want := []string{"B", "A"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("portion = %v, want %v", got, want)
	}
}

func TestAutoMixDisabledAndCacheMissMatchBaseline(t *testing.T) {
	cache := t.TempDir()
	automixFixture(t, cache, "A", 125, -18)
	order := `{"tracks":[{"id":"A","why":"w"},{"id":"B","why":"w"}]}`
	baseline, baselinePortion := automixRun(t, AutoMixContext{}, order, &fakeUI{})
	disabled, disabledPortion := automixRun(t, AutoMixContext{
		Enabled: false, CurrentCatalogID: "A", CacheDir: cache,
	}, order, &fakeUI{})
	missDir := t.TempDir()
	miss, missPortion := automixRun(t, AutoMixContext{
		Enabled: true, CurrentCatalogID: "A", CacheDir: missDir,
	}, order, &fakeUI{})

	for name, got := range map[string][][]llm.Message{
		"disabled": disabled.got,
		"miss":     miss.got,
	} {
		if !reflect.DeepEqual(got, baseline.got) {
			t.Errorf("%s model messages differ from baseline:\ngot  %+v\nwant %+v", name, got, baseline.got)
		}
	}
	for name, got := range map[string][]Track{
		"disabled": disabledPortion.Tracks,
		"miss":     missPortion.Tracks,
	} {
		if !reflect.DeepEqual(got, baselinePortion.Tracks) {
			t.Errorf("%s portion differs from baseline: %+v", name, got)
		}
	}
}

func TestAutoMixToggleOnReusedEngineThenOff(t *testing.T) {
	cache := t.TempDir()
	automixFixture(t, cache, "A", 125, -18)
	automixFixture(t, cache, "C", 125, -18)
	ch := &fakeChatter{resps: append(automixResponses(
		`{"tracks":[{"id":"A","why":"w"},{"id":"B","why":"w"}]}`),
		toolResp(call("p2", "set_plan", `{"seeds":[],"exclusions":[]}`)),
		toolResp(call("s2", "search_tracks", `{"queries":[{"artist":"C"},{"artist":"D"}]}`)),
		toolResp(call("u2", "submit_candidates", `{"tracks":[{"id":"C","why":"w"},{"id":"D","why":"w"}]}`)),
	)}
	e := automixTestEngine(t, ch, &fakeUI{})
	enabled := AutoMixContext{Enabled: true, CurrentCatalogID: "A", CacheDir: cache}
	if _, err := e.TurnWithAutoMix(context.Background(), "request", enabled); err != nil {
		t.Fatalf("enabled turn: %v", err)
	}
	if len(ch.got) == 0 {
		t.Fatal("enabled turn made no model request")
	}
	previous := ch.got[len(ch.got)-1]
	start := len(ch.got)
	if _, err := e.TurnWithAutoMix(context.Background(), "", AutoMixContext{}); err != nil {
		t.Fatalf("disabled turn: %v", err)
	}
	if len(ch.got) <= start {
		t.Fatal("disabled turn made no model request")
	}
	first := ch.got[start]
	prefix := len(previous)
	if len(first) <= prefix || first[len(first)-1].Role != "user" {
		t.Fatalf("disabled turn did not add a user message: %+v", first)
	}
	for _, m := range first[prefix:] {
		if strings.Contains(m.Content, "125 BPM") || strings.Contains(m.Content, "1:1") || strings.Contains(m.Content, "0.0s") {
			t.Errorf("disabled turn added guidance: %q", m.Content)
		}
	}
	for _, batch := range ch.got[start:] {
		for _, m := range batch {
			if m.Role == "tool" && m.ToolCallID == "s2" &&
				(strings.Contains(m.Content, "[125 BPM]") || strings.Contains(m.Content, "[-18 dBFS]")) {
				t.Errorf("disabled turn added candidate hints: %q", m.Content)
			}
		}
	}
}
