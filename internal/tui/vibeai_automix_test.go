package tui

import (
	"testing"

	"github.com/oglenyaboss/aux-player/internal/provider"
	"github.com/oglenyaboss/aux-player/internal/vibeai"
)

type automixCapablePlayer struct {
	*mockPlayer
	supported bool
}

func (p *automixCapablePlayer) AutoMixSupported() bool { return p.supported }
func (p *automixCapablePlayer) SetAutoMixEnabled(bool) {}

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
