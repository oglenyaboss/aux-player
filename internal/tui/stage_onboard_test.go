package tui

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/oglenyaboss/aux-player/internal/config"
	"github.com/oglenyaboss/aux-player/internal/stage"
	"github.com/oglenyaboss/aux-player/internal/vibeai/llm"
)

// ruLang pins the scene language for the Russian assertions and restores it after.
func ruLang(t *testing.T) {
	t.Helper()
	stage.SetLang("ru")
	t.Cleanup(func() { stage.SetLang("ru") })
}

// isolatedHome keeps the config Save calls away from the owner's real config.
func isolatedHome(t *testing.T) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("APPDATA", t.TempDir())
}

// savedConfigPath is where Save wrote the config under the isolated home.
func savedConfigPath(t *testing.T) string {
	t.Helper()
	path, err := config.ConfigPath("")
	if err != nil {
		t.Fatal(err)
	}
	return path
}

// setListModels replaces the model-list fetch for the test and restores it.
func setListModels(t *testing.T, f func(context.Context, *http.Client, string, string) ([]llm.ModelInfo, error)) {
	t.Helper()
	orig := stageListModels
	stageListModels = f
	t.Cleanup(func() { stageListModels = orig })
}

// setLastfmAuth replaces the Last.fm flow for the test and restores it.
func setLastfmAuth(t *testing.T, f func(context.Context, string, string) (string, error)) {
	t.Helper()
	orig := stageLastfmAuth
	stageLastfmAuth = f
	t.Cleanup(func() { stageLastfmAuth = orig })
}

// obStepUntil advances the scene in 33 ms ticks while cond is false, up to seconds.
func obStepUntil(st *stage.Model, seconds float64, cond func() bool) {
	for i := 0; i < int(seconds/0.033) && !cond(); i++ {
		st.Step(0.033)
	}
}

func TestStageOptions(t *testing.T) {
	o := stageOptions(&config.Config{}, false)
	if !o.Onboard || o.Connected != [3]bool{true, false, false} || o.NoEggs {
		t.Fatalf("empty config: onboard=%v connected=%v noEggs=%v, want true/[true false false]/false",
			o.Onboard, o.Connected, o.NoEggs)
	}
	off := false
	cfg := llmConfig("k")
	cfg.LastfmSessionKey, cfg.VibeEggs = "s", &off
	o = stageOptions(cfg, false)
	if o.Onboard || o.Connected != [3]bool{true, true, true} || !o.NoEggs {
		t.Fatalf("filled config: onboard=%v connected=%v noEggs=%v, want false/[true true true]/true",
			o.Onboard, o.Connected, o.NoEggs)
	}
}

func TestStageOnboardGate(t *testing.T) {
	isolatedHome(t)
	cfg := testCfg()
	cfg.VibeProvider, cfg.VibeProviders = "", nil
	m := New(cfg, &mockProvider{}, nil, Options{})
	if phase := m.vibeAIP.m.st.Phase(); phase != stage.PhOnboard {
		t.Fatalf("phase without an agent key = %v, want onboarding", phase)
	}
	if phase := newModel(nil).vibeAIP.m.st.Phase(); phase == stage.PhOnboard {
		t.Fatalf("phase with an agent key = %v, want not onboarding", phase)
	}
}

func TestStageLangFromConfig(t *testing.T) {
	ruLang(t)
	isolatedHome(t)
	t.Setenv("LANG", "ru_RU.UTF-8") // the config lang must win over the environment
	cfg := testCfg()
	cfg.VibeLang = "en"
	m := New(cfg, &mockProvider{}, nil, Options{})
	_ = m
	if got := stage.Tr("а", "b"); got != "b" {
		t.Fatalf("Tr after a config lang of en = %q, want b", got)
	}
}

func TestStageLoadModels(t *testing.T) {
	ruLang(t)
	isolatedHome(t)
	var gotURL, gotKey string
	setListModels(t, func(_ context.Context, _ *http.Client, baseURL, apiKey string) ([]llm.ModelInfo, error) {
		gotURL, gotKey = baseURL, apiKey
		return []llm.ModelInfo{
			{ID: "a/x", Tools: true, Reasoning: true, Known: true},
			{ID: "b/y", Known: true},
			{ID: "c/z"},
			{ID: "deepseek/deepseek-v4.1-flash", Tools: true, Known: true},
		}, nil
	})
	m := newModel(nil)
	s := m.vibeAIP.m
	s.act(stage.LoadModels{URL: "https://openrouter.ai/api/v1", Key: "k1"})
	cmd := s.flush()
	if cmd == nil {
		t.Fatal("LoadModels must ship as a command")
	}
	msg, ok := cmd().(stageModelsMsg)
	if !ok {
		t.Fatalf("flush returned %T, want stageModelsMsg", msg)
	}
	if gotURL != "https://openrouter.ai/api/v1" || gotKey != "k1" {
		t.Fatalf("list models got url=%q key=%q, want openrouter and k1", gotURL, gotKey)
	}
	want := stageModelsMsg{list: []stage.ModelInfo{
		{ID: "a/x", Reasoning: true},
		{ID: "c/z"},
		{ID: "deepseek/deepseek-v4.1-flash", Rec: true},
	}, total: 4}
	if !reflect.DeepEqual(msg, want) {
		t.Fatalf("models msg = %#v, want %#v", msg, want)
	}
}

func TestStageLoadModelsUnauthorized(t *testing.T) {
	isolatedHome(t)
	setListModels(t, func(context.Context, *http.Client, string, string) ([]llm.ModelInfo, error) {
		return nil, fmt.Errorf("x: %w", llm.ErrUnauthorized)
	})
	m := newModel(nil)
	ruLang(t)
	s := m.vibeAIP.m
	s.act(stage.LoadModels{URL: "https://openrouter.ai/api/v1", Key: "k1"})
	cmd := s.flush()
	if cmd == nil {
		t.Fatal("LoadModels must ship as a command")
	}
	msg, ok := cmd().(stageModelsMsg)
	if !ok {
		t.Fatalf("flush returned %T, want stageModelsMsg", msg)
	}
	if msg.err != "ключ не подошёл" {
		t.Fatalf("err = %q, want the wrong-key error", msg.err)
	}
}

func TestStageLoadModelsNoTools(t *testing.T) {
	isolatedHome(t)
	setListModels(t, func(context.Context, *http.Client, string, string) ([]llm.ModelInfo, error) {
		return []llm.ModelInfo{{ID: "b/y", Known: true}}, nil
	})
	m := newModel(nil)
	ruLang(t)
	s := m.vibeAIP.m
	s.act(stage.LoadModels{URL: "https://openrouter.ai/api/v1", Key: "k1"})
	cmd := s.flush()
	if cmd == nil {
		t.Fatal("LoadModels must ship as a command")
	}
	msg, ok := cmd().(stageModelsMsg)
	if !ok {
		t.Fatalf("flush returned %T, want stageModelsMsg", msg)
	}
	if msg.err != "у провайдера нет моделей с инструментами" {
		t.Fatalf("err = %q, want the no-tools-models error", msg.err)
	}
}

func TestStageModelsReachScene(t *testing.T) {
	isolatedHome(t)
	setListModels(t, func(context.Context, *http.Client, string, string) ([]llm.ModelInfo, error) {
		return []llm.ModelInfo{{ID: "a/x", Tools: true, Known: true}}, nil
	})
	cfg := testCfg()
	cfg.VibeProvider, cfg.VibeProviders = "", nil
	m := New(cfg, &mockProvider{}, nil, Options{})
	s := m.vibeAIP.m
	st := s.st
	for range 182 { // ≈6 s, past obReady
		st.Step(0.033)
	}
	if _, _, _, ok := st.Onboarding(); !ok {
		t.Fatal("onboarding is not on screen after the intro")
	}
	st.Key("enter", "") // the language step
	obStepUntil(st, 2, func() bool { step, _, _, ok := st.Onboarding(); return ok && step == 1 })
	step, _, _, ok := st.Onboarding()
	if !ok || step != 1 {
		t.Fatalf("step after the language enter = %d (ok %v), want 1", step, ok)
	}
	st.Key("enter", "") // the provider list, OpenCode Go is first
	st.Key("", "k")     // the agent key
	st.Key("enter", "") // confirm → LoadModels
	cmd := s.flush()
	if cmd == nil {
		t.Fatal("no command after the agent key was confirmed")
	}
	m.handleVibeAIMsg(cmd())
	for range 46 { // 1.5 s: the loading substep gives way to the model list
		st.Step(0.033)
	}
	_, sub, _, ok := st.Onboarding()
	if !ok || sub != stage.SubModel {
		t.Fatalf("after the model list sub = %d (ok %v), want SubModel", sub, ok)
	}
}

func TestStageSetupSaves(t *testing.T) {
	isolatedHome(t)
	m := newModel(nil)
	s := m.vibeAIP.m
	s.act(stage.Setup{Lang: "en", Provider: "openrouter", URL: "https://openrouter.ai/api/v1", Key: "k1", Model: "a/x", Effort: "high"})
	want := config.LLMProvider{APIKey: "k1", Model: "a/x", Effort: "high"}
	if got := m.cfg.VibeProviders["openrouter"]; got != want || m.cfg.VibeProvider != "openrouter" || m.cfg.VibeLang != "en" {
		t.Fatalf("profile after setup = %+v (active %q, lang %q), want %+v/openrouter/en",
			got, m.cfg.VibeProvider, m.cfg.VibeLang, want)
	}
	if got := vibeAIConfig(m.cfg).LLM.Effort; got != "high" {
		t.Fatalf("engine effort = %q, want high", got)
	}
	data, err := os.ReadFile(savedConfigPath(t))
	if err != nil {
		t.Fatalf("reading the saved config: %v", err)
	}
	for _, want := range []string{`"vibe_providers"`, `"vibe_lang": "en"`} {
		if !strings.Contains(string(data), want) {
			t.Fatalf("the saved config misses %s:\n%s", want, data)
		}
	}
}

func TestStageSetupKeepsEmpty(t *testing.T) {
	isolatedHome(t)
	cfg := testCfg()
	cfg.SetLLM("opencode-go", config.LLMProvider{APIKey: "test-key", Model: "old"})
	m := New(cfg, &mockProvider{}, nil, Options{})
	m.vibeAIP.m.act(stage.Setup{Lang: "ru"})
	if got := cfg.VibeProviders["opencode-go"].Model; got != "old" {
		t.Fatalf("profile model = %q, want old", got)
	}
	if cfg.VibeLang != "ru" {
		t.Fatalf("VibeLang = %q, want ru", cfg.VibeLang)
	}
}

// A12: a first run without an agent key still onboards, a key does not, and the agent
// with no key is marked.
func TestStageOptionsAgentOptional(t *testing.T) {
	o := stageOptions(&config.Config{VibeLang: "ru"}, false)
	if o.Onboard || !o.NoAgent {
		t.Fatalf("finished onboarding without an agent key: onboard=%v noAgent=%v, want false/true",
			o.Onboard, o.NoAgent)
	}
	o = stageOptions(&config.Config{}, false)
	if !o.Onboard || !o.NoAgent {
		t.Fatalf("first run without a key: onboard=%v noAgent=%v, want true/true", o.Onboard, o.NoAgent)
	}
	o = stageOptions(llmConfig("k"), false)
	if o.Onboard || o.NoAgent {
		t.Fatalf("first run with a key: onboard=%v noAgent=%v, want false/false", o.Onboard, o.NoAgent)
	}
}

// A13: a Setup without a model keeps the saved effort; a new model writes it.
func TestStageSetupKeepsEffort(t *testing.T) {
	isolatedHome(t)
	cfg := testCfg()
	cfg.SetLLM("opencode-go", config.LLMProvider{APIKey: "test-key", Effort: "high"})
	m := New(cfg, &mockProvider{}, nil, Options{})
	m.vibeAIP.m.act(stage.Setup{Lang: "ru"})
	if got := cfg.VibeProviders["opencode-go"].Effort; got != "high" {
		t.Fatalf("effort after a skipped agent = %q, want high", got)
	}
	m.vibeAIP.m.act(stage.Setup{Provider: "openrouter", Model: "a/x"})
	if got := cfg.VibeProviders["openrouter"].Effort; got != "" {
		t.Fatalf("effort after a new model = %q, want empty", got)
	}
}

func TestStageLastfmConnect(t *testing.T) {
	isolatedHome(t)
	setLastfmAuth(t, func(context.Context, string, string) (string, error) { return "sess", nil })
	cfg := testCfg()
	cfg.LastfmAPIKey, cfg.LastfmAPISecret = "k", "s"
	m := New(cfg, &mockProvider{}, nil, Options{})
	s := m.vibeAIP.m
	s.act(stage.ConnectLastfm{})
	cmd := s.flush()
	if cmd == nil {
		t.Fatal("ConnectLastfm must ship as a command")
	}
	m.handleVibeAIMsg(cmd())
	if m.cfg.LastfmSessionKey != "sess" {
		t.Fatalf("session key = %q, want sess", m.cfg.LastfmSessionKey)
	}
	data, err := os.ReadFile(savedConfigPath(t))
	if err != nil {
		t.Fatalf("reading the saved config: %v", err)
	}
	if !strings.Contains(string(data), `"lastfm_session_key": "sess"`) {
		t.Fatalf("the saved config misses the session key:\n%s", data)
	}
}

func TestStageLastfmNoKeys(t *testing.T) {
	isolatedHome(t)
	called := false
	setLastfmAuth(t, func(context.Context, string, string) (string, error) {
		called = true
		return "", nil
	})
	m := newModel(nil)
	ruLang(t)
	s := m.vibeAIP.m
	s.act(stage.ConnectLastfm{})
	cmd := s.flush()
	if cmd == nil {
		t.Fatal("ConnectLastfm must still ship a command without app keys")
	}
	msgs := stageMsgs(t, cmd)
	if len(msgs) != 1 {
		t.Fatalf("msgs = %#v, want one", msgs)
	}
	sm, ok := msgs[0].(stageStepMsg)
	if !ok || sm.step != 2 || sm.session != "" || sm.err != "нет ключа приложения Last.fm" {
		t.Fatalf("msg = %#v, want step 2 with the app-key error", msgs[0])
	}
	if called {
		t.Fatal("the auth flow must not run without app keys")
	}
}

type fakeAuther struct {
	token, url, session string
	results             []error // per GetSession call, nil → success
	failAll             bool
	calls               int
}

func (f *fakeAuther) GetToken() (string, error)        { return f.token, nil }
func (f *fakeAuther) AuthorizeURL(token string) string { return f.url + "?" + token }
func (f *fakeAuther) GetSession(token string) (string, error) {
	i := f.calls
	f.calls++
	if f.failAll || (i < len(f.results) && f.results[i] != nil) {
		return "", errors.New("lastfm: not yet")
	}
	return f.session, nil
}

func TestLastfmAuthPolls(t *testing.T) {
	f := &fakeAuther{token: "t", url: "u", session: "sess", results: []error{errors.New("a"), errors.New("b")}}
	var opens []string
	session, err := lastfmAuth(context.Background(), f, func(u string) error {
		opens = append(opens, u)
		return errors.New("no browser in tests")
	}, time.Millisecond)
	if err != nil || session != "sess" {
		t.Fatalf("lastfmAuth = %q, %v, want sess, nil", session, err)
	}
	if len(opens) != 1 || opens[0] != "u?t" {
		t.Fatalf("open calls = %v, want one with u?t", opens)
	}
	if f.calls != 3 {
		t.Fatalf("GetSession calls = %d, want 3", f.calls)
	}
}

func TestLastfmAuthTimeout(t *testing.T) {
	f := &fakeAuther{token: "t", url: "u", failAll: true}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, err := lastfmAuth(ctx, f, func(string) error { return nil }, time.Millisecond)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want DeadlineExceeded", err)
	}
}

func TestStageAppleConnect(t *testing.T) {
	isolatedHome(t)
	m := newModel(nil)
	s := m.vibeAIP.m
	s.act(stage.ConnectApple{})
	cmd := s.flush()
	if cmd == nil {
		t.Fatal("ConnectApple must ship as a command")
	}
	sm, ok := cmd().(stageStepMsg)
	if !ok || sm.step != 0 || sm.session != "" || sm.err != "" {
		t.Fatalf("msg = %#v, want stageStepMsg{step: 0}", sm)
	}
}

// R1: tab on the AUX intro opens Music; ctrl+s opens the settings overlay over it.
func TestStageTabOpensSettings(t *testing.T) {
	isolatedHome(t)
	m := newModel(nil)
	st := m.vibeAIP.m.st
	if st.Phase() != stage.PhIntro {
		t.Fatalf("phase = %d, want intro", st.Phase())
	}
	m.vibeAIP.m.HandleKey(tea.KeyPressMsg{Code: tea.KeyTab})
	if !st.MusicOpen() {
		t.Fatal("tab did not open Music")
	}
	m.vibeAIP.m.HandleKey(tea.KeyPressMsg{Code: tea.KeyEsc})
	m.vibeAIP.m.HandleKey(tea.KeyPressMsg{Code: 's', Mod: tea.ModCtrl})
	if !st.SettingsOpen() {
		t.Fatal("ctrl+s did not open the settings overlay")
	}
	if st.Phase() != stage.PhIntro {
		t.Fatalf("phase after ctrl+s = %d, want the intro under the overlay", st.Phase())
	}
}

// R6: the keys typed on the Last.fm step reach both the config and the sign-in.
func TestStageLastfmTypedKeys(t *testing.T) {
	isolatedHome(t)
	var gotKey, gotSecret string
	setLastfmAuth(t, func(_ context.Context, key, secret string) (string, error) {
		gotKey, gotSecret = key, secret
		return "sess", nil
	})
	m := New(testCfg(), &mockProvider{}, nil, Options{})
	s := m.vibeAIP.m
	s.act(stage.ConnectLastfm{Key: "k", Secret: "s"})
	m.handleVibeAIMsg(s.flush()())
	if gotKey != "k" || gotSecret != "s" {
		t.Fatalf("authorization with (%q,%q), want (k,s)", gotKey, gotSecret)
	}
	if m.cfg.LastfmAPIKey != "k" || m.cfg.LastfmAPISecret != "s" || m.cfg.LastfmSessionKey != "sess" {
		t.Fatalf("cfg = (%q,%q,%q), want (k,s,sess)",
			m.cfg.LastfmAPIKey, m.cfg.LastfmAPISecret, m.cfg.LastfmSessionKey)
	}
	data, err := os.ReadFile(savedConfigPath(t))
	if err != nil {
		t.Fatalf("reading the saved config: %v", err)
	}
	if !strings.Contains(string(data), `"lastfm_api_secret": "s"`) {
		t.Fatalf("the saved config misses the secret:\n%s", data)
	}
}

// R6: the step asks for the keys exactly when one of them is missing.
func TestStageOptionsLastfmAsk(t *testing.T) {
	o := stageOptions(&config.Config{LastfmAPIKey: "k"}, false)
	if !o.LastfmAskKeys || o.LastfmKey != "k" {
		t.Fatalf("key without secret: ask=%v key=%q, want true/k", o.LastfmAskKeys, o.LastfmKey)
	}
	o = stageOptions(&config.Config{LastfmAPIKey: "k", LastfmAPISecret: "s"}, false)
	if o.LastfmAskKeys {
		t.Fatalf("key and secret: ask=%v, want false", o.LastfmAskKeys)
	}
}

// The eggs switch lands in the config and on disk right away.
func TestStageEggsSaves(t *testing.T) {
	isolatedHome(t)
	m := newModel(nil)
	s := m.vibeAIP.m
	s.act(stage.Eggs{On: false})
	if m.cfg.VibeEggs == nil || *m.cfg.VibeEggs {
		t.Fatalf("VibeEggs = %v, want false", m.cfg.VibeEggs)
	}
	data, err := os.ReadFile(savedConfigPath(t))
	if err != nil {
		t.Fatalf("reading the saved config: %v", err)
	}
	if !strings.Contains(string(data), `"vibe_eggs": false`) {
		t.Fatalf("the saved config misses \"vibe_eggs\": false:\n%s", data)
	}
	s.act(stage.Eggs{On: true})
	if m.cfg.VibeEggs == nil || !*m.cfg.VibeEggs {
		t.Fatalf("VibeEggs = %v, want true", m.cfg.VibeEggs)
	}
}
