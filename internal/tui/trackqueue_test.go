package tui

import (
	"reflect"
	"testing"

	"github.com/oglenyaboss/aux-player/internal/player"
	"github.com/oglenyaboss/aux-player/internal/provider"
	"github.com/oglenyaboss/aux-player/internal/stage"
)

type trackQueueMockPlayer struct {
	*mockPlayer
	setQueueTracks    [][]provider.Track
	appendQueueTracks [][]provider.Track
}

func (p *trackQueueMockPlayer) SetQueueTracks(tracks []provider.Track) error {
	p.setQueueTracks = append(p.setQueueTracks, tracks)
	return p.err
}

func (p *trackQueueMockPlayer) AppendQueueTracks(tracks []provider.Track) error {
	p.appendQueueTracks = append(p.appendQueueTracks, tracks)
	return p.err
}

func libraryFixture() provider.Track {
	return provider.Track{ID: "i.example", CatalogID: "1607993324", Title: "Library Song", Artist: "Artist", Album: "Album"}
}

// R1: a library selection keeps both IDs at the host: the queue IDs stay on the
// library ID for the legacy path, and the full track keeps the catalog ID.
func TestSetQueueKeepsLibraryTrackIdentity(t *testing.T) {
	lib := libraryFixture()
	mp := &trackQueueMockPlayer{mockPlayer: newMockPlayer()}
	m := newModel(mp)
	cmd := m.setQueue([]provider.Track{lib})
	if cmd == nil {
		t.Fatal("setQueue returned no command with a player")
	}
	_, _ = m.Update(cmd())
	if len(mp.setQueueTracks) != 1 {
		t.Fatalf("track-aware calls = %d, want 1", len(mp.setQueueTracks))
	}
	got := mp.setQueueTracks[0][0]
	if got.ID != "i.example" || got.CatalogID != "1607993324" {
		t.Fatalf("queued track = ID %q, CatalogID %q; want i.example and 1607993324", got.ID, got.CatalogID)
	}
	if len(mp.setQueueIDs) != 0 {
		t.Fatalf("the ID-only call ran too: %v", mp.setQueueIDs)
	}
	if !reflect.DeepEqual(m.queueIDs, []string{"i.example"}) {
		t.Fatalf("queueIDs = %v, want the library ID", m.queueIDs)
	}
}

// R1: a selection made before the engine starts keeps the whole track until the
// player arrives, then hands Browserless both IDs.
func TestDelayedEngineFlushKeepsLibraryTrackIdentity(t *testing.T) {
	lib := libraryFixture()
	m := newModel(nil)
	m.setQueue([]provider.Track{lib})
	if len(m.vibeAI.pendingTracks) != 1 || m.vibeAI.pendingTracks[0].CatalogID != "1607993324" {
		t.Fatalf("pendingTracks = %+v, want the catalog ID kept while the player is absent", m.vibeAI.pendingTracks)
	}
	if !reflect.DeepEqual(m.vibeAI.pendingIDs, []string{"i.example"}) {
		t.Fatalf("pendingIDs = %v, want the library ID", m.vibeAI.pendingIDs)
	}
	mp := &trackQueueMockPlayer{mockPlayer: newMockPlayer()}
	m.player = mp
	cmd := m.vibeAIFlushPending()
	if cmd == nil {
		t.Fatal("the flush returned no command once the player arrived")
	}
	_, _ = m.Update(cmd())
	if len(mp.setQueueTracks) != 1 || mp.setQueueTracks[0][0].CatalogID != "1607993324" {
		t.Fatalf("flushed tracks = %+v, want the catalog ID", mp.setQueueTracks)
	}
	if len(m.vibeAI.pendingIDs) != 0 || len(m.vibeAI.pendingTracks) != 0 {
		t.Fatalf("pending after flush = %v / %+v, want empty", m.vibeAI.pendingIDs, m.vibeAI.pendingTracks)
	}
}

// R1: a legacy engine keeps receiving the library ID it plays today.
func TestSetQueueGivesLegacyEngineLibraryID(t *testing.T) {
	mp := newMockPlayer()
	m := newModel(mp)
	cmd := m.setQueue([]provider.Track{libraryFixture()})
	if cmd == nil {
		t.Fatal("setQueue returned no command")
	}
	_, _ = m.Update(cmd())
	if !reflect.DeepEqual(mp.setQueueIDs, []string{"i.example"}) {
		t.Fatalf("legacy IDs = %v, want i.example", mp.setQueueIDs)
	}
}

// R1: append keeps the catalog ID too, including through the delayed flush.
func TestAppendKeepsLibraryTrackIdentity(t *testing.T) {
	lib := libraryFixture()
	mp := &trackQueueMockPlayer{mockPlayer: newMockPlayer()}
	m := newModel(nil)
	m.appendQueue([]provider.Track{lib})
	if len(m.vibeAI.pendingTracks) != 1 || m.vibeAI.pendingTracks[0].CatalogID != "1607993324" {
		t.Fatalf("pendingTracks = %+v, want the catalog ID kept", m.vibeAI.pendingTracks)
	}
	m.player = mp
	_, _ = m.Update(m.vibeAIFlushPending()())
	if len(mp.setQueueTracks) != 1 || mp.setQueueTracks[0][0].ID != "i.example" || mp.setQueueTracks[0][0].CatalogID != "1607993324" {
		t.Fatalf("flushed tracks = %+v, want both IDs", mp.setQueueTracks)
	}

	mp2 := &trackQueueMockPlayer{mockPlayer: newMockPlayer()}
	m2 := newModel(mp2)
	_, _ = m2.Update(m2.appendQueue([]provider.Track{lib})())
	_, _ = m2.Update(m2.appendQueue([]provider.Track{lib})())
	if len(mp2.appendQueueTracks) != 2 {
		t.Fatalf("append track-aware calls = %d, want 2", len(mp2.appendQueueTracks))
	}
	if got := mp2.appendQueueTracks[1][0].CatalogID; got != "1607993324" {
		t.Fatalf("appended CatalogID = %q, want 1607993324", got)
	}
}

// R1: a selection rebuilt from the music screen keeps the known catalog ID
// instead of falling back to the library ID.
func TestMusicTrackForKeepsKnownCatalogID(t *testing.T) {
	m := newModel(nil)
	m.musicRemember(libraryFixture())
	got := m.musicTrackFor(stage.MusicItem{ID: "i.example", Kind: stage.MusicSong, Title: "Library Song"})
	if got.ID != "i.example" || got.CatalogID != "1607993324" {
		t.Fatalf("musicTrackFor = ID %q, CatalogID %q; want i.example and 1607993324", got.ID, got.CatalogID)
	}
}

// R1: replaying the Recent row of a library track keeps the catalog ID captured
// when it played, instead of rebuilding the row from its library ID alone.
func TestRecentReplayKeepsKnownCatalogID(t *testing.T) {
	lib := libraryFixture()
	mp := &trackQueueMockPlayer{mockPlayer: newMockPlayer()}
	m := newModel(mp)
	m.noteRecent(player.State{Track: &lib})
	item := stage.MusicItem{ID: PlaybackID(lib), Kind: stage.MusicSong, Title: lib.Title, Artist: lib.Artist}
	cmd := m.handleMusicMsg(musicPlayMsg{items: []stage.MusicItem{item}})
	if cmd == nil {
		t.Fatal("replaying the recent row produced no queue command")
	}
	_, _ = m.Update(cmd())
	if len(mp.setQueueTracks) != 1 {
		t.Fatalf("track-aware calls = %d, want 1", len(mp.setQueueTracks))
	}
	got := mp.setQueueTracks[0][0]
	if got.ID != "i.example" || got.CatalogID != "1607993324" {
		t.Fatalf("recent replay = ID %q, CatalogID %q; want both IDs", got.ID, got.CatalogID)
	}
}

// R1: a recent state that only carries the library ID does not clobber the full
// track remembered from a music load.
func TestRecentReplayKeepsRememberedCatalogID(t *testing.T) {
	lib := libraryFixture()
	mp := &trackQueueMockPlayer{mockPlayer: newMockPlayer()}
	m := newModel(mp)
	m.musicRemember(lib)
	bare := provider.Track{ID: "i.example", Title: lib.Title, Artist: lib.Artist}
	m.noteRecent(player.State{Track: &bare})
	item := stage.MusicItem{ID: PlaybackID(lib), Kind: stage.MusicSong, Title: lib.Title, Artist: lib.Artist}
	cmd := m.handleMusicMsg(musicPlayMsg{items: []stage.MusicItem{item}})
	if cmd == nil {
		t.Fatal("replaying the recent row produced no queue command")
	}
	_, _ = m.Update(cmd())
	got := mp.setQueueTracks[0][0]
	if got.ID != "i.example" || got.CatalogID != "1607993324" {
		t.Fatalf("recent replay = ID %q, CatalogID %q; want the remembered catalog ID", got.ID, got.CatalogID)
	}
}

// R1: a rebuilt library row without a remembered track leaves CatalogID empty so
// resolution stays truthful instead of treating the library ID as a catalog one.
func TestMusicTrackForLeavesUnknownCatalogEmpty(t *testing.T) {
	m := newModel(nil)
	got := m.musicTrackFor(stage.MusicItem{ID: "i.orphan", Kind: stage.MusicSong, Title: "Lost"})
	if got.ID != "i.orphan" || got.CatalogID != "" {
		t.Fatalf("musicTrackFor = ID %q, CatalogID %q; want an empty CatalogID", got.ID, got.CatalogID)
	}
}
