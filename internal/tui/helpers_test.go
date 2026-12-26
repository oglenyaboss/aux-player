package tui

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/oglenyaboss/aux-player/internal/config"
	"github.com/oglenyaboss/aux-player/internal/player"
	"github.com/oglenyaboss/aux-player/internal/provider"
)

// --- mock player ---

type mockPlayer struct {
	state              player.State
	playCalled         bool
	pauseCalled        bool
	nextCalled         bool
	nextCalls          int
	prevCalled         bool
	closeCalled        bool
	seekCalled         bool
	seekPos            time.Duration
	bitrateKbps        int
	setQueueIDs        []string   // last IDs passed to SetQueue
	appendQueueIDs     [][]string // all calls to AppendQueue (each call appended)
	moveInQueueCalls   []struct{ From, To int }
	removeFromQueueIdx []int // all calls to RemoveFromQueue, in call order
	err                error
	stateCh            chan player.State
}

func newMockPlayer() *mockPlayer {
	return &mockPlayer{stateCh: make(chan player.State, 4)}
}

func (m *mockPlayer) Play() error  { m.playCalled = true; return m.err }
func (m *mockPlayer) Pause() error { m.pauseCalled = true; return m.err }
func (m *mockPlayer) Stop() error  { return m.err }
func (m *mockPlayer) Next() error {
	m.nextCalled = true
	m.nextCalls++
	return m.err
}
func (m *mockPlayer) Previous() error { m.prevCalled = true; return m.err }
func (m *mockPlayer) Seek(pos time.Duration) error {
	m.seekCalled = true
	m.seekPos = pos
	return m.err
}
func (m *mockPlayer) SetVolume(_ float64) error { return m.err }
func (m *mockPlayer) SetAudioBitrate(kbps int) error {
	m.bitrateKbps = kbps
	return m.err
}
func (m *mockPlayer) SetRepeat(_ int) error                { return m.err }
func (m *mockPlayer) SetShuffle(_ bool) error              { return m.err }
func (m *mockPlayer) SetEqualizer(_ []player.EQBand) error { return m.err }
func (m *mockPlayer) SetQueue(ids []string) error          { m.setQueueIDs = ids; return m.err }
func (m *mockPlayer) SetPlaylist(_ string, _ int) error    { return m.err }
func (m *mockPlayer) AppendQueue(ids []string) error {
	m.appendQueueIDs = append(m.appendQueueIDs, ids)
	return m.err
}
func (m *mockPlayer) RemoveFromQueue(idx int) error {
	m.removeFromQueueIdx = append(m.removeFromQueueIdx, idx)
	return m.err
}
func (m *mockPlayer) MoveInQueue(from, to int) error {
	m.moveInQueueCalls = append(m.moveInQueueCalls, struct{ From, To int }{from, to})
	return m.err
}
func (m *mockPlayer) ClearQueue() error { return m.err }
func (m *mockPlayer) GetState() (*player.State, error) {
	s := m.state
	return &s, m.err
}
func (m *mockPlayer) Subscribe() <-chan player.State { return m.stateCh }

// queueEditorFake is a player that owns its queue and can edit it by
// position, like the real QueueEditor engines. calls records every edit.
type queueEditorFake struct {
	*mockPlayer
	queue        []provider.Track
	curIdx       int
	committedIdx int // -1: no committed successor; otherwise InsertNext lands after it
	insertErr    error
	removeErr    error
	playErr      error
	setErr       error
	appendErr    error
	calls        []string
	inserts      [][]provider.Track
	removes      []struct {
		Idx int
		ID  string
	}
	playAts []struct {
		Idx int
		ID  string
	}
}

func newQueueEditorFake(tracks []provider.Track) *queueEditorFake {
	return &queueEditorFake{mockPlayer: newMockPlayer(), queue: append([]provider.Track(nil), tracks...), committedIdx: -1}
}

func fakeTracksByID(ids []string) []provider.Track {
	out := make([]provider.Track, len(ids))
	for i, id := range ids {
		out[i] = provider.Track{ID: id}
	}
	return out
}

func (f *queueEditorFake) SetQueue(ids []string) error {
	f.queue = fakeTracksByID(ids)
	f.curIdx = 0
	return f.mockPlayer.SetQueue(ids)
}

func (f *queueEditorFake) SetQueueTracks(tracks []provider.Track) error {
	if f.setErr != nil {
		return f.setErr
	}
	f.queue = append([]provider.Track(nil), tracks...)
	f.curIdx = 0
	ids := make([]string, len(tracks))
	for i, t := range tracks {
		ids[i] = PlaybackID(t)
	}
	f.setQueueIDs = ids
	return nil
}

func (f *queueEditorFake) AppendQueue(ids []string) error {
	f.queue = append(f.queue, fakeTracksByID(ids)...)
	return f.mockPlayer.AppendQueue(ids)
}

func (f *queueEditorFake) AppendQueueTracks(tracks []provider.Track) error {
	if f.appendErr != nil {
		return f.appendErr
	}
	f.queue = append(f.queue, tracks...)
	ids := make([]string, len(tracks))
	for i, t := range tracks {
		ids[i] = PlaybackID(t)
	}
	f.appendQueueIDs = append(f.appendQueueIDs, ids)
	return nil
}

func (f *queueEditorFake) InsertNext(tracks []provider.Track) error {
	ids := make([]string, len(tracks))
	for i, t := range tracks {
		ids[i] = PlaybackID(t)
	}
	f.calls = append(f.calls, "InsertNext:"+joinIDs(ids))
	f.inserts = append(f.inserts, append([]provider.Track(nil), tracks...))
	if f.insertErr != nil {
		return f.insertErr
	}
	at := max(f.curIdx, f.committedIdx)
	if len(f.queue) == 0 {
		at = -1
	}
	out := make([]provider.Track, 0, len(f.queue)+len(tracks))
	out = append(out, f.queue[:at+1]...)
	out = append(out, tracks...)
	f.queue = append(out, f.queue[at+1:]...)
	return nil
}

func (f *queueEditorFake) RemoveAt(idx int, id string) error {
	f.calls = append(f.calls, fmt.Sprintf("RemoveAt:%d:%s", idx, id))
	f.removes = append(f.removes, struct {
		Idx int
		ID  string
	}{idx, id})
	if f.removeErr != nil {
		return f.removeErr
	}
	if idx < 0 || idx >= len(f.queue) || PlaybackID(f.queue[idx]) != id {
		return player.ErrQueueChanged
	}
	f.queue = append(f.queue[:idx], f.queue[idx+1:]...)
	if idx < f.curIdx {
		f.curIdx--
	}
	if f.curIdx >= len(f.queue) {
		f.curIdx = max(0, len(f.queue)-1)
	}
	return nil
}

func (f *queueEditorFake) PlayAt(idx int, id string) error {
	f.calls = append(f.calls, fmt.Sprintf("PlayAt:%d:%s", idx, id))
	f.playAts = append(f.playAts, struct {
		Idx int
		ID  string
	}{idx, id})
	if f.playErr != nil {
		return f.playErr
	}
	if idx < 0 || idx >= len(f.queue) || PlaybackID(f.queue[idx]) != id {
		return player.ErrQueueChanged
	}
	f.curIdx = idx
	return nil
}

func (f *queueEditorFake) Queue() []provider.Track {
	return append([]provider.Track(nil), f.queue...)
}

func joinIDs(ids []string) string  { return strings.Join(ids, ",") }
func (m *mockPlayer) Close() error { m.closeCalled = true; return m.err }

// --- mock provider ---

type mockProvider struct{}

func (m *mockProvider) Name() string { return "mock" }
func (m *mockProvider) Search(_ context.Context, _ string) (*provider.SearchResult, error) {
	return &provider.SearchResult{}, nil
}
func (m *mockProvider) GetLibraryTracks(_ context.Context) ([]provider.Track, error) {
	return nil, nil
}
func (m *mockProvider) GetLibraryPlaylists(_ context.Context) ([]provider.Playlist, error) {
	return nil, nil
}
func (m *mockProvider) GetLibraryAlbums(_ context.Context) ([]provider.Album, error) {
	return nil, nil
}
func (m *mockProvider) GetPlaylistTracks(_ context.Context, _ string) ([]provider.Track, error) {
	return nil, nil
}
func (m *mockProvider) GetAlbumTracks(_ context.Context, _ string) ([]provider.Track, error) {
	return nil, nil
}

func (m *mockProvider) GetLibraryAlbumTracks(_ context.Context, _ string) ([]provider.Track, error) {
	return nil, nil
}
func (m *mockProvider) GetCatalogPlaylistTracks(_ context.Context, _ string) ([]provider.Track, error) {
	return nil, nil
}
func (m *mockProvider) GetArtistAlbums(_ context.Context, _ string) ([]provider.Album, error) {
	return nil, nil
}
func (m *mockProvider) CreatePlaylist(_ context.Context, _ string, _ []string) (provider.Playlist, error) {
	return provider.Playlist{}, nil
}
func (m *mockProvider) LoveSong(_ context.Context, _ string, _ bool) error      { return nil }
func (m *mockProvider) GetSongRating(_ context.Context, _ string) (bool, error) { return false, nil }
func (m *mockProvider) AddToLibrary(_ context.Context, _ string) error          { return nil }
func (m *mockProvider) AddToFavorites(_ context.Context, _ string) error        { return nil }
func (m *mockProvider) IsAuthenticated() bool                                   { return true }
func (m *mockProvider) AddToPlaylist(_ context.Context, _, _ string) error      { return nil }
func (m *mockProvider) GetRecommendations(_ context.Context) ([]provider.RecommendationGroup, error) {
	return nil, nil
}
func (m *mockProvider) GetStationTracks(_ context.Context, _ string) ([]provider.Track, error) {
	return nil, nil
}

// --- helpers ---

func testCfg() *config.Config {
	return &config.Config{
		StoreFront:    "us",
		AuthPort:      7777,
		VibeProvider:  "opencode-go",
		VibeProviders: map[string]config.LLMProvider{"opencode-go": {APIKey: "test-key"}},
	}
}

// llmConfig is a config with opencode-go active and the given key.
func llmConfig(key string) *config.Config {
	cfg := &config.Config{}
	cfg.SetLLM("opencode-go", config.LLMProvider{APIKey: key})
	return cfg
}

func newModel(plyr player.Player) *Model {
	return New(testCfg(), &mockProvider{}, plyr, Options{})
}
