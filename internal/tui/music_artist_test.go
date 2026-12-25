package tui

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/oglenyaboss/aux-player/internal/provider"
	"github.com/oglenyaboss/aux-player/internal/stage"
)

// artistCatalogProvider records the catalog playlist loader the stage reaches
// through the ordinary library album/playlist paths.
type artistCatalogProvider struct {
	*musicProvider
	catalogTracks map[string][]provider.Track
}

func (p *artistCatalogProvider) GetCatalogPlaylistTracks(_ context.Context, id string) ([]provider.Track, error) {
	p.calls = append(p.calls, "GetCatalogPlaylistTracks:"+id)
	return p.catalogTracks[id], nil
}

// artistProvider is the catalog fake with the optional detailed artist endpoint.
type artistProvider struct {
	*artistCatalogProvider
	detail    *provider.ArtistDetail
	detailErr error
}

func (p *artistProvider) GetArtist(_ context.Context, id string) (*provider.ArtistDetail, error) {
	p.calls = append(p.calls, "GetArtist:"+id)
	return p.detail, p.detailErr
}

// albumsArtistProvider has no GetArtist: it must take the older albums-only path.
type albumsArtistProvider struct {
	*artistCatalogProvider
	albums []provider.Album
}

func (p *albumsArtistProvider) GetArtistAlbums(_ context.Context, id string) ([]provider.Album, error) {
	p.calls = append(p.calls, "GetArtistAlbums:"+id)
	return p.albums, nil
}

func artistSearchResult() *provider.SearchResult {
	return &provider.SearchResult{Artists: []provider.Artist{{
		ID: "549236696", Name: "Travis Scott", ArtworkURL: "https://example.test/search.jpg",
		Genres: []string{"Hip-Hop/Rap"},
	}}}
}

func artistDetailResult() *provider.ArtistDetail {
	return &provider.ArtistDetail{
		Artist: provider.Artist{
			ID: "549236696", Name: "Travis Scott", ArtworkURL: "https://example.test/detail.jpg",
			Genres: []string{"Hip-Hop/Rap"},
		},
		FeaturedPlaylists: []provider.Playlist{{
			ID: "pl.essentials", Name: "Travis Scott Essentials", Curator: "Apple Music Hip-Hop",
			TrackCount: 45, ArtworkURL: "https://example.test/playlist.jpg",
		}},
		FeaturedAlbums: []provider.Album{{
			ID: "1421241217", Title: "ASTROWORLD", Artist: "Travis Scott", TrackCount: 17,
			ReleaseDate: "2018-08-03", ArtworkURL: "https://example.test/astroworld.jpg",
		}},
		LatestRelease: []provider.Album{{
			ID: "1699712635", Title: "UTOPIA", Artist: "Travis Scott", TrackCount: 19,
			ReleaseDate: "2023-07-28", ArtworkURL: "https://example.test/utopia.jpg",
		}},
		Albums: []provider.Album{{
			ID: "1699712635", Title: "UTOPIA", Artist: "Travis Scott", TrackCount: 19,
			ReleaseDate: "2023-07-28", ArtworkURL: "https://example.test/utopia.jpg",
		}},
	}
}

func artistTestProvider() *artistProvider {
	base := newMusicProvider()
	base.searchRes = artistSearchResult()
	base.collTracks["1699712635"] = []provider.Track{
		{ID: "1699712637", Title: "HYAENA", Artist: "Travis Scott", Album: "UTOPIA"},
		{ID: "1699712638", Title: "THANK GOD", Artist: "Travis Scott", Album: "UTOPIA"},
	}
	catalog := &artistCatalogProvider{musicProvider: base, catalogTracks: map[string][]provider.Track{
		"pl.essentials": {{ID: "1805923441", Title: "4X4", Artist: "Travis Scott", Album: "UTOPIA"}},
	}}
	return &artistProvider{artistCatalogProvider: catalog, detail: artistDetailResult()}
}

func artistTestModel(t *testing.T, p provider.Provider) (*Model, *mockPlayer) {
	t.Helper()
	mp := newMockPlayer()
	m := saveTestModel(t, p, mp)
	stage.SetLang("en")
	t.Cleanup(func() { stage.SetLang("en") })
	return m, mp
}

// artistTypeQuery types one query through the real palette and waits for its answer.
func artistTypeQuery(t *testing.T, m *Model, query string) {
	t.Helper()
	for _, r := range query {
		musicFeed(t, m, press(m, string(r)))
	}
	m.vibeAIP.m.st.Step(0.3)
	musicFeed(t, m, m.vibeAIP.m.flush())
}

// artistSearch types the Travis Scott query through the real palette.
func artistSearch(t *testing.T, m *Model) {
	t.Helper()
	artistTypeQuery(t, m, "travis scott")
}

func artistRetry(m *Model) tea.Cmd {
	_, cmd := m.Update(tea.KeyPressMsg{Code: 'r', Mod: tea.ModCtrl})
	return cmd
}

// R1: search artists become selectable rows with their own artwork, and the
// repeated query reads the remembered result instead of searching again.
func TestMusicArtistSearchRowsCached(t *testing.T) {
	p := artistTestProvider()
	m, _ := artistTestModel(t, p)
	musicFeed(t, m, press(m, "ctrl+o"))
	artistSearch(t, m)

	frame := musicFrame(m, 0.4)
	for _, want := range []string{"artists", "Travis Scott"} {
		if !strings.Contains(frame, want) {
			t.Errorf("the search loses %q:\n%s", want, frame)
		}
	}
	if got := m.vibeAIP.m.artURL["549236696"]; got != "https://example.test/search.jpg" {
		t.Fatalf("search artwork = %q, want the artist's search URL", got)
	}
	if got := p.callCount("Search:travis scott"); got != 1 {
		t.Fatalf("Search calls = %d, want one: %v", got, p.calls)
	}

	// A distinct debounced query clears the stage's last-sent query so the
	// repeated Travis Scott search really goes through the host's cache branch.
	musicFeed(t, m, press(m, "esc"))
	artistTypeQuery(t, m, "x")
	if got := p.callCount("Search:x"); got != 1 {
		t.Fatalf("distinct search made %d calls, want one: %v", got, p.calls)
	}
	musicFeed(t, m, press(m, "esc"))
	artistTypeQuery(t, m, "travis scott")
	frame = musicFrame(m, 0.4)
	for _, want := range []string{"artists", "Travis Scott"} {
		if !strings.Contains(frame, want) {
			t.Errorf("the cached search loses %q:\n%s", want, frame)
		}
	}
	if got := m.vibeAIP.m.artURL["549236696"]; got != "https://example.test/search.jpg" {
		t.Errorf("cached artwork = %q, want the original search URL", got)
	}
	if got := p.callCount("Search:x"); got != 1 {
		t.Errorf("the distinct search made %d provider calls, want one: %v", got, p.calls)
	}
	if got := p.callCount("Search:travis scott"); got != 1 {
		t.Fatalf("repeated search made %d provider calls, want one: %v", got, p.calls)
	}
}

// R2: a detailed provider supplies one artist call with real typed shelves and a
// portrait; a provider without detail support gets only its Albums shelf.
func TestMusicArtistDetailAndFallback(t *testing.T) {
	t.Run("detail", func(t *testing.T) {
		p := artistTestProvider()
		m, _ := artistTestModel(t, p)
		musicFeed(t, m, press(m, "ctrl+o"))
		artistSearch(t, m)
		musicFeed(t, m, press(m, "enter"))

		if got := p.callCount("GetArtist:549236696"); got != 1 {
			t.Fatalf("GetArtist calls = %d, want one: %v", got, p.calls)
		}
		frame := musicFrame(m, 0.4)
		for _, want := range []string{
			"latest release", "artist playlists", "Travis Scott Essentials", "essential albums", "ASTROWORLD",
			"albums", "UTOPIA", "Apple Music Hip-Hop",
		} {
			if !strings.Contains(frame, want) {
				t.Errorf("the artist scene loses %q:\n%s", want, frame)
			}
		}
		latest := strings.Index(frame, "latest release")
		playlists := strings.Index(frame, "artist playlists")
		if latest < 0 || playlists < 0 || latest > playlists {
			t.Fatalf("latest release at %d, artist playlists at %d; want the release first:\n%s", latest, playlists, frame)
		}
		if got := m.vibeAIP.m.artURL["549236696"]; got != "https://example.test/detail.jpg" {
			t.Fatalf("detail artwork = %q, want the detail portrait", got)
		}
		if n := strings.Count(frame, "UTOPIA"); n < 2 {
			t.Errorf("UTOPIA appears %d times, want both genuine shelves", n)
		}
		if !strings.Contains(frame, "2018 · album · 17") {
			t.Errorf("ASTROWORLD loses its year and count, or repeats the kind:\n%s", frame)
		}
		if !strings.Contains(frame, "2023 · album · 19") {
			t.Errorf("the featured UTOPIA card loses its year and count:\n%s", frame)
		}
		if strings.Contains(frame, "album · album") {
			t.Errorf("an artist album row repeats the kind:\n%s", frame)
		}
	})

	t.Run("nil detail", func(t *testing.T) {
		p := artistTestProvider()
		p.detail = nil
		m, _ := artistTestModel(t, p)
		musicFeed(t, m, press(m, "ctrl+o"))
		artistSearch(t, m)
		musicFeed(t, m, press(m, "enter"))

		if got := p.callCount("GetArtist:549236696"); got != 1 {
			t.Fatalf("GetArtist calls = %d, want one empty answer: %v", got, p.calls)
		}
		if frame := musicFrame(m, 0.3); strings.Contains(frame, "artist playlists") {
			t.Errorf("a nil detail invented a shelf:\n%s", frame)
		}
	})

	t.Run("albums only", func(t *testing.T) {
		base := newMusicProvider()
		base.searchRes = artistSearchResult()
		p := &albumsArtistProvider{
			artistCatalogProvider: &artistCatalogProvider{musicProvider: base},
			albums: []provider.Album{{ID: "1699712635", Title: "UTOPIA", Artist: "Travis Scott",
				TrackCount: 19, ReleaseDate: "2023-07-28"}},
		}
		m, _ := artistTestModel(t, p)
		musicFeed(t, m, press(m, "ctrl+o"))
		artistSearch(t, m)
		musicFeed(t, m, press(m, "enter"))

		if !slices.Contains(p.calls, "GetArtistAlbums:549236696") {
			t.Fatalf("provider calls = %v, want the artist albums fallback", p.calls)
		}
		frame := musicFrame(m, 0.4)
		if !strings.Contains(frame, "albums") || !strings.Contains(frame, "UTOPIA") {
			t.Errorf("the fallback hides the albums:\n%s", frame)
		}
		for _, gone := range []string{"artist playlists", "essential albums", "latest release"} {
			if strings.Contains(frame, gone) {
				t.Errorf("the fallback invents %q:\n%s", gone, frame)
			}
		}
	})
}

// R3: a catalog playlist keeps its own loader and no playback, two esc keys walk
// back to the artist and the original search, and albums open without playback
// while the menu's Play All still queues them.
func TestMusicArtistNestedOpenAndPlayback(t *testing.T) {
	t.Run("playlist", func(t *testing.T) {
		p := artistTestProvider()
		m, mp := artistTestModel(t, p)
		musicFeed(t, m, press(m, "ctrl+o"))
		artistSearch(t, m)
		musicFeed(t, m, press(m, "enter"))
		musicFeed(t, m, press(m, "down"))
		musicFeed(t, m, press(m, "enter"))

		if !p.called("GetCatalogPlaylistTracks:pl.essentials") {
			t.Fatalf("provider calls = %v, want the catalog playlist tracks", p.calls)
		}
		if len(mp.setQueueIDs) != 0 {
			t.Fatalf("setQueueIDs = %v, want no playback", mp.setQueueIDs)
		}
		if frame := musicFrame(m, 0.3); !strings.Contains(frame, "4X4") {
			t.Fatalf("the playlist's tracks are missing:\n%s", frame)
		}

		musicFeed(t, m, press(m, "esc"))
		if frame := musicFrame(m, 0.3); !strings.Contains(frame, "artist playlists") ||
			!strings.Contains(frame, "Travis Scott Essentials") {
			t.Fatalf("one esc did not reselect the artist:\n%s", frame)
		}
		musicFeed(t, m, press(m, "esc"))
		frame := musicFrame(m, 0.3)
		for _, want := range []string{"travis scott", "artists", "Travis Scott"} {
			if !strings.Contains(frame, want) {
				t.Errorf("the second esc loses %q:\n%s", want, frame)
			}
		}
	})

	t.Run("video only playlist", func(t *testing.T) {
		p := artistTestProvider()
		p.detail.FeaturedPlaylists = append(p.detail.FeaturedPlaylists, provider.Playlist{
			ID: "pl.video", Name: "Travis Scott Video Essentials", TrackCount: 5,
		})
		m, mp := artistTestModel(t, p)
		musicFeed(t, m, press(m, "ctrl+o"))
		artistSearch(t, m)
		musicFeed(t, m, press(m, "enter"))
		musicFeed(t, m, press(m, "down"))
		musicFeed(t, m, press(m, "down"))
		musicFeed(t, m, press(m, "enter"))

		if !p.called("GetCatalogPlaylistTracks:pl.video") {
			t.Fatalf("provider calls = %v, want the video playlist loader", p.calls)
		}
		if len(mp.setQueueIDs) != 0 {
			t.Fatalf("setQueueIDs = %v, want no playback for a video-only playlist", mp.setQueueIDs)
		}
		if frame := musicFrame(m, 0.3); !strings.Contains(frame, "nothing here") {
			t.Errorf("the empty collection view is missing:\n%s", frame)
		}
	})

	artistAlbum := func(t *testing.T, action func(*Model)) (*artistProvider, *Model, *mockPlayer) {
		t.Helper()
		p := artistTestProvider()
		m, mp := artistTestModel(t, p)
		musicFeed(t, m, press(m, "ctrl+o"))
		artistSearch(t, m)
		musicFeed(t, m, press(m, "enter"))
		action(m)
		return p, m, mp
	}

	t.Run("album shelf", func(t *testing.T) {
		p, m, mp := artistAlbum(t, func(m *Model) {
			for range 3 {
				musicFeed(t, m, press(m, "down"))
			}
			musicFeed(t, m, press(m, "enter"))
		})

		if !p.called("GetAlbumTracks:1699712635") {
			t.Fatalf("provider calls = %v, want the catalog album tracks", p.calls)
		}
		if len(mp.setQueueIDs) != 0 {
			t.Fatalf("setQueueIDs = %v, want no playback", mp.setQueueIDs)
		}
		if frame := musicFrame(m, 0.3); !strings.Contains(frame, "HYAENA") || !strings.Contains(frame, "THANK GOD") {
			t.Fatalf("the album tracks are missing:\n%s", frame)
		}
	})

	t.Run("latest release", func(t *testing.T) {
		p, m, mp := artistAlbum(t, func(m *Model) {
			musicFeed(t, m, press(m, "enter"))
		})

		if !p.called("GetAlbumTracks:1699712635") {
			t.Fatalf("provider calls = %v, want the catalog album tracks", p.calls)
		}
		if len(mp.setQueueIDs) != 0 {
			t.Fatalf("setQueueIDs = %v, want no playback from the release card", mp.setQueueIDs)
		}
		if frame := musicFrame(m, 0.3); !strings.Contains(frame, "HYAENA") || !strings.Contains(frame, "THANK GOD") {
			t.Fatalf("the release card did not open its tracks:\n%s", frame)
		}
	})

	t.Run("play all", func(t *testing.T) {
		p, _, mp := artistAlbum(t, func(m *Model) {
			musicFeed(t, m, press(m, "ctrl+k"))
			musicFeed(t, m, press(m, "down"))
			musicFeed(t, m, press(m, "enter"))
		})

		if !p.called("GetAlbumTracks:1699712635") {
			t.Fatalf("provider calls = %v, want the catalog album tracks", p.calls)
		}
		want := []string{"1699712637", "1699712638"}
		if !slices.Equal(mp.setQueueIDs, want) {
			t.Fatalf("setQueueIDs = %v, want %v", mp.setQueueIDs, want)
		}
	})
}

// R4: a failed artist load reaches the ordinary error view, and ctrl+r asks for
// the same artist again before showing the shelves.
func TestMusicArtistLoadErrorRetry(t *testing.T) {
	p := artistTestProvider()
	p.detailErr = errors.New("catalog unavailable")
	m, _ := artistTestModel(t, p)
	musicFeed(t, m, press(m, "ctrl+o"))
	artistSearch(t, m)
	musicFeed(t, m, press(m, "enter"))

	frame := musicFrame(m, 0.2)
	if !strings.Contains(frame, "catalog unavailable") || !strings.Contains(frame, "ctrl+r") {
		t.Fatalf("the artist error has no retry:\n%s", frame)
	}

	p.detailErr = nil
	musicFeed(t, m, artistRetry(m))
	if got := p.callCount("GetArtist:549236696"); got != 2 {
		t.Fatalf("GetArtist calls = %d, want two: %v", got, p.calls)
	}
	if frame := musicFrame(m, 0.4); !strings.Contains(frame, "artist playlists") ||
		!strings.Contains(frame, "ASTROWORLD") {
		t.Fatalf("the retry did not fill the shelves:\n%s", frame)
	}
}
