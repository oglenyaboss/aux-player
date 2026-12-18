package tui

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/oglenyaboss/aux-player/internal/automix"
	"github.com/oglenyaboss/aux-player/internal/provider"
	"github.com/oglenyaboss/aux-player/internal/vibeai"
)

type automixCapablePlayer struct {
	*mockPlayer
	supported bool
}

func (p *automixCapablePlayer) AutoMixSupported() bool { return p.supported }
func (p *automixCapablePlayer) SetAutoMixEnabled(bool) {}

type vibePromptTransport struct{ body string }

func (t *vibePromptTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	b, _ := io.ReadAll(req.Body)
	t.body = string(b)
	return &http.Response{
		StatusCode: http.StatusBadRequest,
		Body:       io.NopCloser(strings.NewReader("stopped by test")),
		Header:     http.Header{},
	}, nil
}

func vibeAutoMixFixture(t *testing.T, dir, id string, bpm int) {
	t.Helper()
	idHash := sha256.Sum256([]byte(id))
	renditionHash := sha256.Sum256([]byte("head"))
	path := filepath.Join(dir, fmt.Sprintf("v%d-%x-%x-head.json", automix.CacheVersion, idHash[:8], renditionHash[:8]))
	raw := fmt.Sprintf(`{"version":%d,"catalog_id":%q,"rendition":"head","window":"head","sample_rate":44100,"frames":44100,"start_sample":0,"total_samples":441000,"duration_s":1,"bpm":%d,"energy_db":-18,"beats":[],"downbeats":[],"onsets_10ms":0,"intro_end":0,"levels":{}}`, automix.CacheVersion, id, bpm)
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	if _, ok := automix.ReadCachedMeta(dir, id); !ok {
		t.Fatalf("fixture unreadable for %q", id)
	}
}

func TestVibeAIAutoMixRefillUsesTriggeringTrack(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("XDG_CONFIG_HOME", tmp)
	t.Setenv("XDG_CACHE_HOME", tmp)
	m := openVibeWithPortion(t)
	m.player = &automixCapablePlayer{mockPlayer: newMockPlayer(), supported: true}
	m.cfg.SetAutoMixEnabled(true)
	m.cfg.AutoMixCacheDir = tmp
	for i, bpm := range []int{90, 128} {
		vibeAutoMixFixture(t, tmp, fmt.Sprint(i+1), bpm)
	}
	cfg := m.agentConfig()
	cfg.AppleDeveloperToken = "fake"
	cfg.AppleUserToken = "fake"
	cfg.LoadLibrary = func(context.Context) ([]vibeai.Song, []vibeai.Song, error) { return nil, nil, nil }
	e, err := vibeai.Start(context.Background(), cfg, nil)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	m.vibeAI.engine = e
	m.playerState.Track = &provider.Track{ID: "1", Title: "One"}

	transport := &vibePromptTransport{}
	saved := http.DefaultTransport
	http.DefaultTransport = transport
	defer func() { http.DefaultTransport = saved }()

	_, cmd := m.Update(playerStateMsg{Track: &provider.Track{ID: "2", Title: "Two"}, Playing: true})
	if cmd == nil || !m.vibeAI.refill {
		t.Fatal("the player-state update did not start a stream refill")
	}
	cmd()
	if m.vibeAI.streamForID != "2" || m.playerState.Track == nil || m.playerState.Track.ID != "2" {
		t.Fatalf("trigger = %q, now playing = %+v, want track 2", m.vibeAI.streamForID, m.playerState.Track)
	}
	start := strings.Index(transport.body, "AutoMix transition context:")
	if start < 0 {
		t.Fatalf("no AutoMix guidance in the outgoing model request: %s", transport.body)
	}
	guidance := strings.SplitN(transport.body[start:], ". In submit_candidates", 2)[0]
	if !strings.Contains(guidance, "128 BPM") || strings.Contains(guidance, "90 BPM") {
		t.Fatalf("trigger ID=2, now playing=2 (128 BPM); outbound=%s", guidance)
	}
}

func TestVibeAIAutoMixSnapshot(t *testing.T) {
	cache := t.TempDir()
	p := &automixCapablePlayer{mockPlayer: newMockPlayer(), supported: true}
	m := newModel(p)
	m.cfg.SetAutoMixEnabled(true)
	m.cfg.AutoMixCacheDir = cache
	m.playerState.Track = &provider.Track{ID: "i.9", CatalogID: "1234", Title: "Now", Artist: "A"}

	want := vibeai.AutoMixContext{Enabled: true, CurrentCatalogID: "1234", CacheDir: cache}
	if got := m.vibeAIAutoMixContext(); got != want {
		t.Fatalf("snapshot = %+v, want %+v", got, want)
	}

	m.cfg.SetAutoMixEnabled(false)
	if got := m.vibeAIAutoMixContext(); got != (vibeai.AutoMixContext{}) {
		t.Fatalf("disabled snapshot = %+v, want zero", got)
	}

	m.cfg.SetAutoMixEnabled(true)
	p.supported = false
	if got := m.vibeAIAutoMixContext(); got != (vibeai.AutoMixContext{}) {
		t.Fatalf("unsupported snapshot = %+v, want zero", got)
	}
}

func TestVibeAIAutoMixSnapshotUsesOnlyCatalogIDs(t *testing.T) {
	cache := t.TempDir()
	p := &automixCapablePlayer{mockPlayer: newMockPlayer(), supported: true}
	m := newModel(p)
	m.cfg.SetAutoMixEnabled(true)
	m.cfg.AutoMixCacheDir = cache

	m.playerState.Track = &provider.Track{ID: "999", Title: "Catalog"}
	if got := m.vibeAIAutoMixContext(); got.CurrentCatalogID != "999" {
		t.Fatalf("catalog ID = %q, want 999", got.CurrentCatalogID)
	}

	m.playerState.Track = &provider.Track{ID: "i.9", Title: "Library only"}
	got := m.vibeAIAutoMixContext()
	if !got.Enabled || got.CurrentCatalogID != "" || got.CacheDir != cache {
		t.Fatalf("library-only snapshot = %+v, want enabled with no current catalog ID", got)
	}
}
