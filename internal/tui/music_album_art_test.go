package tui

import (
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/oglenyaboss/aux-player/internal/player"
	"github.com/oglenyaboss/aux-player/internal/provider"
	"github.com/oglenyaboss/aux-player/internal/stage"
	"github.com/oglenyaboss/aux-player/internal/tui/art"
)

// albumArtHits counts cover requests by their first path segment, so each test
// can tell the album image from the different song images.
type albumArtHits struct {
	mu   sync.Mutex
	seen map[string]int
}

func (h *albumArtHits) count(key string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.seen[key]
}

func albumArtServer(t *testing.T, colours map[string]color.RGBA) (*httptest.Server, *albumArtHits) {
	t.Helper()
	hits := &albumArtHits{seen: map[string]int{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		hits.mu.Lock()
		hits.seen[parts[0]]++
		hits.mu.Unlock()
		c, ok := colours[parts[0]]
		if !ok {
			http.NotFound(w, r)
			return
		}
		img := image.NewRGBA(image.Rect(0, 0, 8, 8))
		for y := range 8 {
			for x := range 8 {
				img.Set(x, y, c)
			}
		}
		w.Header().Set("Content-Type", "image/png")
		if err := png.Encode(w, img); err != nil {
			t.Errorf("encode cover: %v", err)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, hits
}

// albumArtColours uses visibly different images: a mock URL comparison could
// never show that the album cover, not either song cover, is on screen.
func albumArtColours() map[string]color.RGBA {
	return map[string]color.RGBA{
		"555": {R: 220, A: 255},
		"303": {R: 40, G: 180, A: 255},
		"201": {R: 40, G: 60, B: 220, A: 255},
		"202": {R: 20, G: 200, B: 90, A: 255},
		"556": {R: 200, G: 100, B: 40, A: 255},
		"601": {R: 60, G: 30, B: 200, A: 255},
		"602": {R: 200, G: 30, B: 60, A: 255},
	}
}

func albumArtModel(t *testing.T, p *musicProvider, srv *httptest.Server) (*Model, *mockPlayer) {
	t.Helper()
	m, mp := musicTestModel(t, p)
	m.supportsArtColor = func() bool { return true }
	m.artHTTP = srv.Client()
	m.vibeAIP.m.art = art.NewCache(t.TempDir(), 256<<20)
	return m, mp
}

// albumArtFrame draws through the stage, drains the covers it asks for and
// delivers the fetch answers back through Update.
func albumArtFrame(t *testing.T, m *Model) {
	t.Helper()
	v := m.vibeAIP.m
	_ = v.Frame(160, 45)
	v.drainWanted()
	cmd := v.coverCmds(m.artHTTP)
	if cmd == nil {
		return
	}
	for _, cover := range coverMessages(t, cmd) {
		_, _ = m.Update(cover)
	}
}

func loadAlbumArt(t *testing.T, m *Model, key, url string) {
	t.Helper()
	v := m.vibeAIP.m
	v.noteArt(key, url)
	v.wantArt(key, url)
	cmd := v.coverCmds(m.artHTTP)
	if cmd == nil {
		t.Fatal("no album cover command was started")
	}
	for _, cover := range coverMessages(t, cmd) {
		if cover.err != nil {
			t.Fatalf("album cover fetch: %v", cover.err)
		}
		_, _ = m.Update(cover)
	}
}

func albumArtText(m *Model) string {
	return ansi.Strip(m.vibeAIP.m.Frame(160, 45))
}

func albumArtTracks() []provider.Track {
	return []provider.Track{
		{ID: "201", CatalogID: "201", Title: "Nikes", Artist: "Frank Ocean", Album: "Blonde", Duration: 314 * time.Second},
		{ID: "202", CatalogID: "202", Title: "Ivy", Artist: "Frank Ocean", Album: "Blonde", Duration: 249 * time.Second},
	}
}

func albumArtSearch(t *testing.T, album provider.Album, tracks []provider.Track, srv *httptest.Server) (*Model, *mockPlayer, *musicProvider) {
	t.Helper()
	p := newMusicProvider()
	p.searchRes.Tracks = nil
	p.searchRes.Albums = []provider.Album{album}
	p.collTracks[album.ID] = tracks
	m, mp := albumArtModel(t, p, srv)
	musicFeed(t, m, press(m, "ctrl+o"))
	musicFeed(t, m, press(m, "b"))
	m.vibeAIP.m.st.Step(0.4)
	musicFeed(t, m, m.vibeAIP.m.flush())
	return m, mp, p
}

func assertNoTrackArt(t *testing.T, m *Model, hits *albumArtHits) {
	t.Helper()
	_ = m.vibeAIP.m.Frame(160, 45)
	if wants := m.vibeAIP.m.st.WantedCovers(); len(wants) != 0 {
		t.Fatalf("WantedCovers = %v, want none: the album tracks still wait for their own art", wants)
	}
	albumArtFrame(t, m)
	for _, key := range []string{"201", "202"} {
		if n := hits.count(key); n != 0 {
			t.Errorf("song %s artwork requests = %d, want 0", key, n)
		}
	}
}

// R1: album 555's red cover is already loaded; playing two of its songs, with
// different song artwork, must reuse that decoded cover and keep track IDs.
func TestMusicAlbumArtReusedOnManualPlay(t *testing.T) {
	for _, tc := range []struct {
		name   string
		opened bool
	}{
		{"opened track", true},
		{"play all menu", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, hits := albumArtServer(t, albumArtColours())
			album := provider.Album{ID: "555", Title: "Blonde", Artist: "Frank Ocean",
				ArtworkURL: srv.URL + "/555/{w}x{h}.jpg", TrackCount: 2}
			tracks := albumArtTracks()
			tracks[0].ArtworkURL = srv.URL + "/201/{w}x{h}.jpg"
			tracks[1].ArtworkURL = srv.URL + "/202/{w}x{h}.jpg"
			m, mp, p := albumArtSearch(t, album, tracks, srv)
			albumArtFrame(t, m)
			if n := hits.count("555"); n != 1 {
				t.Fatalf("album artwork requests = %d, want 1", n)
			}
			_ = m.vibeAIP.m.Frame(160, 45)
			if wants := m.vibeAIP.m.st.WantedCovers(); len(wants) != 0 {
				t.Fatalf("the loaded album cover was still wanted: %v", wants)
			}

			if tc.opened {
				musicFeed(t, m, press(m, "enter"))
				musicFeed(t, m, press(m, "enter"))
			} else {
				musicFeed(t, m, press(m, "ctrl+k"))
				musicFeed(t, m, press(m, "down"))
				musicFeed(t, m, press(m, "enter"))
			}
			if got := mp.setQueueIDs; len(got) != 2 || got[0] != "201" || got[1] != "202" {
				t.Fatalf("setQueueIDs = %v, want [201 202]", got)
			}
			for range 5 {
				if !m.vibeAIP.m.st.MusicOpen() {
					break
				}
				musicFeed(t, m, press(m, "esc"))
			}
			for range 30 {
				m.vibeAIP.m.st.Step(0.033)
			}
			_ = m.vibeAIP.m.st.WantedCovers()
			assertNoTrackArt(t, m, hits)

			_, _ = m.Update(playerStateMsg(player.State{
				Track: &provider.Track{ID: "202", CatalogID: "202", Title: "Ivy", Artist: "Frank Ocean",
					Album: "Blonde", Duration: 249 * time.Second},
				Playing: true,
			}))
			musicStep(m, 1.2)
			if frame := albumArtText(m); !strings.Contains(frame, "4:09") {
				t.Fatalf("Now Playing did not advance to Ivy:\n%s", frame)
			}
			assertNoTrackArt(t, m, hits)
			for i, tr := range p.collTracks["555"] {
				want := srv.URL + "/" + []string{"201", "202"}[i] + "/{w}x{h}.jpg"
				if tr.ArtworkURL != want {
					t.Errorf("provider track %s artwork was changed to %q", tr.ID, tr.ArtworkURL)
				}
			}
		})
	}
}

// R2: appending album 555 to a live queue, and from idle, uses the album's
// loaded cover for both appended songs; the standalone song keeps its own art.
func TestMusicAlbumArtReusedOnAppend(t *testing.T) {
	for _, tc := range []struct {
		name string
		live bool
	}{
		{"live queue", true},
		{"idle queue", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, hits := albumArtServer(t, albumArtColours())
			p := newMusicProvider()
			p.albums = []provider.Album{{ID: "555", Title: "Blonde", Artist: "Frank Ocean",
				ArtworkURL: srv.URL + "/555/{w}x{h}.jpg", TrackCount: 2}}
			tracks := albumArtTracks()
			tracks[0].ArtworkURL = srv.URL + "/201/{w}x{h}.jpg"
			tracks[1].ArtworkURL = srv.URL + "/202/{w}x{h}.jpg"
			p.collTracks["555"] = tracks
			p.favTracks = []provider.Track{{ID: "303", CatalogID: "303", Title: "Haze", Artist: "Solo",
				ArtworkURL: srv.URL + "/303/{w}x{h}.jpg", Favorite: true}}
			m, mp := albumArtModel(t, p, srv)
			if tc.live {
				openFavorites(t, m)
				musicFeed(t, m, press(m, "enter"))
				albumArtFrame(t, m)
				if n := hits.count("303"); n == 0 {
					t.Fatal("the standalone song did not request its own artwork")
				}
				if m.vibeAIP.m.st.Phase() != stage.PhPlay {
					t.Fatalf("phase = %v, want the player", m.vibeAIP.m.st.Phase())
				}
				for range 5 {
					if !m.vibeAIP.m.st.MusicOpen() {
						break
					}
					musicFeed(t, m, press(m, "esc"))
				}
				loadAlbumArt(t, m, "555", srv.URL+"/555/{w}x{h}.jpg")
			} else {
				m.vibeAIP.m.st.Onboard([3]bool{})
				openSection(t, m, 2)
				loadAlbumArt(t, m, "555", srv.URL+"/555/{w}x{h}.jpg")
			}
			albumArtFrame(t, m)
			if n := hits.count("555"); n != 1 {
				t.Fatalf("album artwork requests = %d, want 1", n)
			}
			if !tc.live {
				m.vibeAIP.m.st.Onboard([3]bool{})
			}
			_, cmd := m.Update(musicAppendMsg{item: musicAlbumItem(p.albums[0])})
			musicFeed(t, m, cmd)
			if tc.live {
				got := mp.appendQueueIDs[len(mp.appendQueueIDs)-1]
				if len(got) != 2 || got[0] != "201" || got[1] != "202" {
					t.Fatalf("appendQueueIDs = %v, want [201 202]", mp.appendQueueIDs)
				}
			} else if got := mp.setQueueIDs; len(got) != 2 || got[0] != "201" || got[1] != "202" {
				t.Fatalf("setQueueIDs = %v, want [201 202]", got)
			}
			assertNoTrackArt(t, m, hits)
			_, _ = m.Update(playerStateMsg(player.State{
				Track: &provider.Track{ID: "202", CatalogID: "202", Title: "Ivy", Artist: "Frank Ocean",
					Album: "Blonde", Duration: 249 * time.Second},
				Playing: true,
			}))
			musicStep(m, 1.2)
			if frame := albumArtText(m); !strings.Contains(frame, "4:09") {
				t.Fatalf("the appended songs did not play Ivy:\n%s", frame)
			}
			assertNoTrackArt(t, m, hits)
		})
	}
}

// R2: without an album artwork URL the existing per-track artwork path stays.
func TestMusicAlbumWithoutArtUsesTrackArt(t *testing.T) {
	srv, hits := albumArtServer(t, albumArtColours())
	tracks := []provider.Track{
		{ID: "601", CatalogID: "601", Title: "First", Artist: "A", Album: "No art",
			ArtworkURL: srv.URL + "/601/{w}x{h}.jpg", Duration: 100 * time.Second},
		{ID: "602", CatalogID: "602", Title: "Second", Artist: "A", Album: "No art",
			ArtworkURL: srv.URL + "/602/{w}x{h}.jpg", Duration: 100 * time.Second},
	}
	m, mp, _ := albumArtSearch(t, provider.Album{ID: "556", Title: "No art", Artist: "A"}, tracks, srv)
	musicFeed(t, m, press(m, "ctrl+k"))
	musicFeed(t, m, press(m, "down"))
	musicFeed(t, m, press(m, "enter"))
	if got := mp.setQueueIDs; len(got) != 2 || got[0] != "601" {
		t.Fatalf("setQueueIDs = %v, want the album's tracks", got)
	}
	albumArtFrame(t, m)
	if n := hits.count("556"); n != 0 {
		t.Errorf("an album without artwork requested %d covers", n)
	}
	if n := hits.count("601"); n != 1 {
		t.Errorf("track 601 artwork requests = %d, want 1", n)
	}
}
