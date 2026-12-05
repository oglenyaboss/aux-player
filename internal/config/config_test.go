package config_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/oglenyaboss/aux-player/internal/config"
)

// writeCfg writes a JSON config to a temp file and returns the path.
func writeCfg(t *testing.T, v any) string {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "config-*.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.NewEncoder(f).Encode(v); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return f.Name()
}

func TestConfigPath_Override(t *testing.T) {
	want := "/custom/path/config.json"
	got, err := config.ConfigPath(want)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestConfigPath_Default(t *testing.T) {
	got, err := config.ConfigPath("")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	home, _ := os.UserHomeDir()
	want := filepath.Join(home, ".config", "aux", "config.json")
	if runtime.GOOS == "windows" {
		dir, err := os.UserConfigDir()
		if err != nil {
			t.Fatal(err)
		}
		want = filepath.Join(dir, "aux", "config.json")
	}
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestLoad_CreatesDefaultWhenMissing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "new-dir", "config.json")

	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if cfg.StoreFront != "" {
		t.Errorf("StoreFront = %q, want %q (auto-detected from Apple)", cfg.StoreFront, "")
	}
	if cfg.AuthPort != 7777 {
		t.Errorf("AuthPort = %d, want %d", cfg.AuthPort, 7777)
	}

	// File must have been written.
	if _, err := os.Stat(path); err != nil {
		t.Errorf("config file not created: %v", err)
	}
}

func TestLoad_ReadsExistingConfig(t *testing.T) {
	path := writeCfg(t, map[string]any{
		"apple_developer_token": "dev-tok",
		"apple_user_token":      "usr-tok",
		"storefront":            "it",
		"auth_port":             9999,
	})

	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if cfg.AppleDeveloperToken != "dev-tok" {
		t.Errorf("AppleDeveloperToken = %q", cfg.AppleDeveloperToken)
	}
	if cfg.AppleUserToken != "usr-tok" {
		t.Errorf("AppleUserToken = %q", cfg.AppleUserToken)
	}
	if cfg.StoreFront != "it" {
		t.Errorf("StoreFront = %q", cfg.StoreFront)
	}
	if cfg.AuthPort != 9999 {
		t.Errorf("AuthPort = %d", cfg.AuthPort)
	}
}

func TestLoad_DefaultsPreservedForMissingKeys(t *testing.T) {
	// Only override one field; defaults should fill the rest.
	path := writeCfg(t, map[string]any{
		"storefront": "gb",
	})

	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if cfg.StoreFront != "gb" {
		t.Errorf("StoreFront = %q, want %q", cfg.StoreFront, "gb")
	}
	if cfg.AuthPort != 7777 {
		t.Errorf("AuthPort = %d, want default 7777", cfg.AuthPort)
	}
}

func TestLoad_InvalidJSON(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(path, []byte("{not valid json"), 0o600); err != nil {
		t.Fatal(err)
	}

	_, err := config.Load(path)
	if err == nil {
		t.Fatal("expected error for invalid JSON, got nil")
	}
}

func TestSave_RoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")

	original := &config.Config{
		AppleDeveloperToken: "devtoken",
		AppleUserToken:      "usertoken",
		StoreFront:          "de",
		AuthPort:            8888,
	}

	if err := original.Save(path); err != nil {
		t.Fatalf("Save: %v", err)
	}

	loaded, err := config.Load(path)
	if err != nil {
		t.Fatalf("Load after Save: %v", err)
	}

	if loaded.AppleDeveloperToken != original.AppleDeveloperToken {
		t.Errorf("AppleDeveloperToken mismatch")
	}
	if loaded.AppleUserToken != original.AppleUserToken {
		t.Errorf("AppleUserToken mismatch")
	}
	if loaded.StoreFront != original.StoreFront {
		t.Errorf("StoreFront mismatch")
	}
	if loaded.AuthPort != original.AuthPort {
		t.Errorf("AuthPort mismatch")
	}
}

func TestSave_CreatesDirectories(t *testing.T) {
	path := filepath.Join(t.TempDir(), "deep", "nested", "dir", "config.json")
	cfg := &config.Config{StoreFront: "fr", AuthPort: 7777}

	if err := cfg.Save(path); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("file not created: %v", err)
	}
}

func TestSave_FilePermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows uses inherited profile ACLs, not Unix permission bits")
	}
	path := filepath.Join(t.TempDir(), "config.json")
	cfg := &config.Config{StoreFront: "us", AuthPort: 7777}

	if err := cfg.Save(path); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("file permissions = %o, want 600", info.Mode().Perm())
	}
}

func TestLoad_FileIsDirectory(t *testing.T) {
	// Using a directory path as the config file should cause a read error.
	dirPath := t.TempDir()
	_, err := config.Load(dirPath)
	if err == nil {
		t.Fatal("expected error when config path is a directory, got nil")
	}
}

func TestConfigPath_UsesPlatformDirectory(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	t.Setenv("APPDATA", tmpHome)
	got, err := config.ConfigPath("")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.HasPrefix(got, tmpHome) {
		t.Errorf("ConfigPath should use the platform config directory, got %q", got)
	}
}

func TestSave_WriteError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	cfg := &config.Config{StoreFront: "us", AuthPort: 7777}
	if err := cfg.Save(path); err != nil {
		t.Fatalf("initial Save: %v", err)
	}
	// A regular file cannot be used as the containing directory on any OS.
	if err := cfg.Save(filepath.Join(path, "config.json")); err == nil {
		t.Fatal("expected an error when the parent is a regular file")
	}
}

// --- normalize called via Load ---

func TestLoad_NormalizesOnLoad(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")

	// Write a config with 0 AuthPort — normalize should fix it.
	raw := `{"auth_port": 0, "storefront": "us"}`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil { //nolint:gosec // test fixture
		t.Fatal(err)
	}

	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.AuthPort != 7777 {
		t.Errorf("AuthPort = %d, want 7777 (normalize should have set it)", cfg.AuthPort)
	}
}

// --- Save with override path ---

func TestSave_WithOverridePath(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "override-config.json")
	cfg := &config.Config{AuthPort: 1234, StoreFront: "gb"}
	if err := cfg.Save(path); err != nil {
		t.Fatalf("Save: %v", err)
	}
	// Verify file exists and is valid JSON.
	data, err := os.ReadFile(path) //nolint:gosec // test fixture
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	var loaded config.Config
	if err := json.Unmarshal(data, &loaded); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if loaded.AuthPort != 1234 {
		t.Errorf("AuthPort = %d, want 1234", loaded.AuthPort)
	}
}

func TestSave_UsesLoadedOverrideWhenPathOmitted(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("APPDATA", t.TempDir())
	override := writeCfg(t, map[string]any{
		"storefront": "us",
		"auth_port":  7777,
	})

	cfg, err := config.Load(override)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	cfg.StoreFront = "gb"
	if err := cfg.Save(""); err != nil {
		t.Fatalf("Save: %v", err)
	}

	data, err := os.ReadFile(override) //nolint:gosec // test fixture
	if err != nil {
		t.Fatalf("reading override: %v", err)
	}
	if !strings.Contains(string(data), `"storefront": "gb"`) {
		t.Fatalf("override was not updated: %s", data)
	}

	defaultPath, err := config.ConfigPath("")
	if err != nil {
		t.Fatalf("ConfigPath: %v", err)
	}
	if _, err := os.Stat(defaultPath); !os.IsNotExist(err) {
		t.Fatalf("Save created default config %q; stat error = %v", defaultPath, err)
	}
}

func TestAudioQualityDefaultsHigh(t *testing.T) {
	path := writeCfg(t, map[string]any{"storefront": "us"})
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	got, err := cfg.AudioBitrateKbps()
	if err != nil || got != 256 {
		t.Fatalf("AudioBitrateKbps = %d, %v; want 256, nil", got, err)
	}
}

func TestAudioQualityStandardRoundTrips(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	cfg := testConfigWithDefaults()
	if err := cfg.SetAudioBitrate(64); err != nil {
		t.Fatalf("SetAudioBitrate: %v", err)
	}
	if err := cfg.Save(path); err != nil {
		t.Fatalf("Save: %v", err)
	}
	loaded, err := config.Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	got, err := loaded.AudioBitrateKbps()
	if err != nil || got != 64 {
		t.Fatalf("AudioBitrateKbps = %d, %v; want 64, nil", got, err)
	}
}

func TestAudioQualityInvalidConfig(t *testing.T) {
	path := writeCfg(t, map[string]any{"audio_quality": "lossless"})
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	_, err = cfg.AudioBitrateKbps()
	if err == nil || !strings.Contains(err.Error(), "MusicKit JS/web playback max is 256 kbps AAC") {
		t.Fatalf("AudioBitrateKbps error = %v", err)
	}
}

func TestAudioCacheMBRoundTrips(t *testing.T) {
	path := writeCfg(t, map[string]any{"audio_cache_mb": 512})

	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.AudioCacheMB != 512 {
		t.Errorf("AudioCacheMB = %d, want 512", cfg.AudioCacheMB)
	}

	cfg.AudioCacheMB = -1
	if err := cfg.Save(path); err != nil {
		t.Fatalf("Save: %v", err)
	}
	loaded, err := config.Load(path)
	if err != nil {
		t.Fatalf("Load after Save: %v", err)
	}
	if loaded.AudioCacheMB != -1 {
		t.Errorf("AudioCacheMB after round trip = %d, want -1", loaded.AudioCacheMB)
	}
}

func TestVibeContextLimitRoundTrips(t *testing.T) {
	path := writeCfg(t, map[string]any{"vibe_context_limit": 8000})

	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.VibeContextLimit != 8000 {
		t.Errorf("VibeContextLimit = %d, want 8000", cfg.VibeContextLimit)
	}

	cfg.VibeContextLimit = 0
	if err := cfg.Save(path); err != nil {
		t.Fatalf("Save: %v", err)
	}
	data, err := os.ReadFile(path) //nolint:gosec // G304: a file inside the test's temp dir
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "vibe_context_limit") {
		t.Errorf("the saved config still carries vibe_context_limit:\n%s", data)
	}
	loaded, err := config.Load(path)
	if err != nil {
		t.Fatalf("Load after Save: %v", err)
	}
	if loaded.VibeContextLimit != 0 {
		t.Errorf("VibeContextLimit after round trip = %d, want 0", loaded.VibeContextLimit)
	}
}

func testConfigWithDefaults() *config.Config {
	return &config.Config{AuthPort: 7777}
}

// AutoMix is opt-in, and its preference and cache directory survive a round trip.
func TestAutoMixDefaultsOffAndRoundTrips(t *testing.T) {
	path := writeCfg(t, map[string]any{"storefront": "us"})
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.AutoMixEnabled() {
		t.Fatal("AutoMixEnabled = true for a config without automix")
	}

	cacheDir := filepath.Join(t.TempDir(), "mix-cache")
	cfg.AutoMix = true
	cfg.AutoMixCacheDir = cacheDir
	if err := cfg.Save(path); err != nil {
		t.Fatalf("Save: %v", err)
	}
	loaded, err := config.Load(path)
	if err != nil {
		t.Fatalf("Load after Save: %v", err)
	}
	if !loaded.AutoMixEnabled() {
		t.Fatal("AutoMixEnabled = false after saving true")
	}
	if loaded.AutoMixCacheDir != cacheDir {
		t.Fatalf("AutoMixCacheDir = %q, want %q", loaded.AutoMixCacheDir, cacheDir)
	}
	if got := loaded.ResolvedAutoMixCacheDir(); got != cacheDir {
		t.Fatalf("ResolvedAutoMixCacheDir = %q, want %q", got, cacheDir)
	}

	data, err := os.ReadFile(path) //nolint:gosec // test fixture in a temp dir
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	if raw["automix"] != true || raw["automix_cache_dir"] != cacheDir {
		t.Fatalf("saved JSON lacks the AutoMix fields: %s", data)
	}

	home, err := os.UserHomeDir()
	if err != nil {
		t.Skipf("no home directory: %v", err)
	}
	want := filepath.Join(home, ".cache", "aux", "automix")
	if got := (&config.Config{}).ResolvedAutoMixCacheDir(); got != want {
		t.Fatalf("default ResolvedAutoMixCacheDir = %q, want %q", got, want)
	}
}

func TestAutoMixSetEnabledConcurrentSave(t *testing.T) {
	path := writeCfg(t, map[string]any{"storefront": "us"})
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	var wg sync.WaitGroup
	wg.Add(1)
	defer wg.Wait()
	go func() {
		defer wg.Done()
		for i := range 64 {
			cfg.SetAutoMixEnabled(i%2 == 0)
		}
	}()
	for range 64 {
		_ = cfg.AutoMixEnabled()
		if err := cfg.Save(path); err != nil {
			t.Fatalf("Save: %v", err)
		}
	}
}

// A config written before AutoMix existed keeps every existing preference after
// normalization, migration of legacy LLM fields, and a save/reload cycle.
func TestSavePreservesPreferencesWithoutAutoMix(t *testing.T) {
	path := writeCfg(t, map[string]any{
		"apple_developer_token": "dev",
		"apple_user_token":      "usr",
		"storefront":            "de",
		"auth_port":             8888,
		"audio_quality":         "standard",
		"audio_cache_mb":        512,
		"volume":                0.42,
		"lastfm_api_key":        "lfm-key",
		"lastfm_api_secret":     "lfm-secret",
		"lastfm_session_key":    "lfm-session",
		"eq_bands":              []map[string]any{{"frequency": 32, "q": 1.46, "gain": 2}},
		"wsl":                   true,
		"music_dir":             "/music",
		"discord_rpc":           false,
		"discord_client_id":     "cid",
		"vibe_llm_base_url":     "https://api.commandcode.ai/provider/v1",
		"vibe_llm_api_key":      "legacy-key",
		"vibe_llm_model":        "legacy-model",
		"vibe_llm_effort":       "low",
		"vibe_lang":             "en",
		"vibe_eggs":             false,
		"vibe_context_limit":    8000,
	})
	first, err := config.Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if first.AutoMixEnabled() {
		t.Fatal("AutoMixEnabled = true for a legacy config without automix")
	}
	wantProvider := config.LLMProvider{APIKey: "legacy-key", Model: "legacy-model", Effort: "low"}
	if got := first.VibeProviders["commandcode"]; !reflect.DeepEqual(got, wantProvider) {
		t.Fatal("legacy LLM settings were not migrated")
	}
	if first.VibeLLMAPIKey != "" || first.VibeLLMModel != "" || first.VibeLLMEffort != "" {
		t.Fatal("legacy LLM fields were not cleared")
	}
	if err := first.Save(path); err != nil {
		t.Fatalf("Save: %v", err)
	}
	second, err := config.Load(path)
	if err != nil {
		t.Fatalf("Load after Save: %v", err)
	}
	if second.AutoMixEnabled() {
		t.Fatal("AutoMixEnabled = true after a save/reload of a legacy config")
	}
	if second.AppleDeveloperToken != "dev" || second.AppleUserToken != "usr" ||
		second.StoreFront != "de" || second.AuthPort != 8888 ||
		second.AudioQuality != "standard" || second.AudioCacheMB != 512 ||
		second.VolumeOrDefault() != 0.42 || second.LastfmAPIKey != "lfm-key" ||
		second.LastfmAPISecret != "lfm-secret" || second.LastfmSessionKey != "lfm-session" ||
		!reflect.DeepEqual(second.EQBands, first.EQBands) ||
		!second.WSL || second.MusicDir != "/music" || second.DiscordRPCEnabled() ||
		second.DiscordClientID != "cid" || second.VibeProvider != "commandcode" ||
		!reflect.DeepEqual(second.VibeProviders, first.VibeProviders) ||
		second.VibeLang != "en" || second.VibeEggs == nil || *second.VibeEggs ||
		second.VibeContextLimit != 8000 {
		t.Fatal("save/reload did not preserve the existing preference values")
	}
}
