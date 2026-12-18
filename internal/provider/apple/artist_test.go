package apple_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/oglenyaboss/aux-player/internal/provider"
)

func artistJSON(id, name string) map[string]any {
	return map[string]any{"id": id, "attributes": map[string]any{"name": name}}
}

func artistJSONWithMetadata(id, name, artURL string, genres ...string) map[string]any {
	a := artistJSON(id, name)
	attrs := a["attributes"].(map[string]any)
	attrs["artwork"] = map[string]any{"url": artURL}
	attrs["genreNames"] = genres
	return a
}

func playlistWithCuratorJSON(id, name, curator string) map[string]any {
	p := playlistJSON(id, name, 45)
	p["attributes"].(map[string]any)["curatorName"] = curator
	return p
}

func typedSongJSON(id, typ, name string) map[string]any {
	s := songJSON(id, name, "Travis Scott", "UTOPIA", 200000, "https://example.test/{w}x{h}.jpg")
	s["type"] = typ
	return s
}

func viewJSON(rows ...any) map[string]any {
	return map[string]any{"data": rows}
}

func detailJSON(views map[string]any) map[string]any {
	artist := artistJSONWithMetadata("549236696", "Travis Scott", "https://example.test/{w}x{h}.jpg", "Hip-Hop/Rap")
	if views != nil {
		artist["views"] = views
	}
	return map[string]any{"data": []any{artist}}
}

func fullArtistViewsJSON() map[string]any {
	return map[string]any{
		"featured-playlists": viewJSON(playlistWithCuratorJSON("pl.essentials", "Travis Scott Essentials", "Apple Music Hip-Hop")),
		"featured-albums":    viewJSON(albumJSON("1421241217", "ASTROWORLD", "Travis Scott", 17)),
		"latest-release":     viewJSON(albumJSON("9001", "Latest Release", "Travis Scott", 1)),
		"top-songs": viewJSON(
			songJSON("1150135924", "goosebumps", "Travis Scott", "UTOPIA", 204000, "https://example.test/{w}x{h}.jpg"),
			typedSongJSON("555", "music-videos", "Some Video"),
		),
		"full-albums": viewJSON(albumJSON("1699712635", "UTOPIA", "Travis Scott", 19)),
		"singles":     viewJSON(albumJSON("1792323325", "Single", "Travis Scott", 1)),
	}
}

func datedAlbumJSON(id, name, released string) map[string]any {
	a := albumJSON(id, name, "Artist", 10)
	a["attributes"].(map[string]any)["releaseDate"] = released
	return a
}

func TestSearch_ArtistsCappedAtFive(t *testing.T) {
	artists := []any{artistJSONWithMetadata("A1", "Artist A1", "https://example.test/{w}x{h}.jpg", "Hip-Hop/Rap")}
	for _, n := range []string{"A2", "A3", "A4", "A5", "A6", "A7"} {
		artists = append(artists, artistJSON(n, "Artist "+n))
	}
	libResp := map[string]any{"results": map[string]any{}}
	catResp := map[string]any{"results": map[string]any{
		"artists":   map[string]any{"data": artists},
		"playlists": map[string]any{"data": []any{playlistWithCuratorJSON("pl.essentials", "Artist Essentials", "Apple Music Hip-Hop")}},
	}}
	var sawArtistsType bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Query().Get("types"), "artists") {
			sawArtistsType = true
		}
		searchHandler(t, w, r, libResp, catResp)
	}))
	defer srv.Close()

	result, err := newTestProvider(t, srv).Search(context.Background(), "artist")
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if !sawArtistsType {
		t.Error("no catalog search asked for artists")
	}
	if len(result.Artists) != 5 {
		t.Fatalf("Artists: got %d, want 5", len(result.Artists))
	}
	var ids []string
	for _, a := range result.Artists {
		ids = append(ids, a.ID)
	}
	if strings.Join(ids, ",") != "A1,A2,A3,A4,A5" {
		t.Errorf("artist IDs = %v, want A1..A5 in Apple's order", ids)
	}
	a := result.Artists[0]
	if a.Name != "Artist A1" || a.ArtworkURL != "https://example.test/300x300.jpg" {
		t.Errorf("Artists[0] = %+v, want Artist A1 and a 300px portrait", a)
	}
	if strings.Join(a.Genres, ",") != "Hip-Hop/Rap" {
		t.Errorf("Artists[0].Genres = %v, want [Hip-Hop/Rap]", a.Genres)
	}
	if len(result.Playlists) != 1 || result.Playlists[0].Curator != "Apple Music Hip-Hop" {
		t.Errorf("Playlists = %+v, want the catalog playlist to keep its curator", result.Playlists)
	}
}

func TestGetArtistAlbums_PaginatesAndSortsNewestFirst(t *testing.T) {
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.RequestURI())
		if r.URL.Query().Get("offset") == "" {
			writeJSON(t, w, map[string]any{
				"data": []any{datedAlbumJSON("old", "Debut", "2001-05-01"), datedAlbumJSON("yr", "Year Only", "2010")},
				"next": "/v1/catalog/us/artists/42/albums?offset=2",
			})
			return
		}
		writeJSON(t, w, map[string]any{
			"data": []any{datedAlbumJSON("new", "Latest", "2024-03-08"), datedAlbumJSON("mid", "Middle", "2010-06-01")},
		})
	}))
	defer srv.Close()

	albums, err := newTestProvider(t, srv).GetArtistAlbums(context.Background(), "42")
	if err != nil {
		t.Fatalf("GetArtistAlbums: %v", err)
	}
	if len(paths) != 2 || !strings.Contains(paths[0], "/catalog/us/artists/42/albums") {
		t.Fatalf("requests = %v, want the artist's albums and then the next page", paths)
	}
	var got []string
	for _, a := range albums {
		got = append(got, a.ID)
	}
	if strings.Join(got, ",") != "new,mid,yr,old" {
		t.Errorf("order = %v, want new,mid,yr,old (newest first, across pages)", got)
	}
	if albums[0].ReleaseDate != "2024-03-08" {
		t.Errorf("ReleaseDate = %q, want 2024-03-08", albums[0].ReleaseDate)
	}
}

func TestGetArtistAlbums_FailedPageFailsTheCall(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("offset") == "" {
			writeJSON(t, w, map[string]any{
				"data": []any{datedAlbumJSON("a", "A", "2020-01-01")},
				"next": "/v1/catalog/us/artists/42/albums?offset=1",
			})
			return
		}
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()

	albums, err := newTestProvider(t, srv).GetArtistAlbums(context.Background(), "42")
	if err == nil {
		t.Fatalf("GetArtistAlbums = %d album(s), nil error; want an error, not a list that looks complete", len(albums))
	}
}

func TestGetArtistAlbums_EndlessNextIsBounded(t *testing.T) {
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		writeJSON(t, w, map[string]any{
			"data": []any{datedAlbumJSON("a", "A", "2020-01-01")},
			"next": "/v1/catalog/us/artists/42/albums?offset=1",
		})
	}))
	defer srv.Close()

	if _, err := newTestProvider(t, srv).GetArtistAlbums(context.Background(), "42"); err == nil {
		t.Fatal("GetArtistAlbums = nil error; want an error once the page cap is hit")
	}
	if requests != 20 {
		t.Errorf("requests = %d, want 20 (the page cap)", requests)
	}
}

func TestGetArtist_SixTypedShelves(t *testing.T) {
	var requestURI string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestURI = r.URL.RequestURI()
		if r.URL.Path != "/catalog/us/artists/549236696" {
			t.Errorf("path = %q, want /catalog/us/artists/549236696", r.URL.Path)
		}
		if got := r.URL.Query().Get("views"); got != "featured-playlists,featured-albums,latest-release,top-songs,full-albums,singles" {
			t.Errorf("views = %q", got)
		}
		if _, ok := r.URL.Query()["l"]; ok {
			t.Errorf("request sent a hardcoded locale: %s", requestURI)
		}
		writeJSON(t, w, detailJSON(fullArtistViewsJSON()))
	}))
	defer srv.Close()

	d, err := newTestProvider(t, srv).GetArtist(context.Background(), "549236696")
	if err != nil {
		t.Fatalf("GetArtist: %v", err)
	}
	if d.ID != "549236696" || d.Name != "Travis Scott" {
		t.Errorf("artist = %+v, want 549236696 / Travis Scott", d.Artist)
	}
	if d.ArtworkURL != "https://example.test/300x300.jpg" {
		t.Errorf("ArtworkURL = %q, want the 300px portrait", d.ArtworkURL)
	}
	if strings.Join(d.Genres, ",") != "Hip-Hop/Rap" {
		t.Errorf("Genres = %v, want [Hip-Hop/Rap]", d.Genres)
	}
	if len(d.FeaturedPlaylists) != 1 || d.FeaturedPlaylists[0].ID != "pl.essentials" || d.FeaturedPlaylists[0].Curator != "Apple Music Hip-Hop" {
		t.Errorf("FeaturedPlaylists = %+v, want pl.essentials with its curator", d.FeaturedPlaylists)
	}
	for _, tc := range []struct {
		name  string
		shelf []provider.Album
		id    string
	}{
		{"FeaturedAlbums", d.FeaturedAlbums, "1421241217"},
		{"LatestRelease", d.LatestRelease, "9001"},
		{"Albums", d.Albums, "1699712635"},
		{"Singles", d.Singles, "1792323325"},
	} {
		if len(tc.shelf) != 1 || tc.shelf[0].ID != tc.id {
			t.Errorf("%s = %+v, want exactly [%s]", tc.name, tc.shelf, tc.id)
		}
	}
	if len(d.TopSongs) != 1 || d.TopSongs[0].ID != "1150135924" || d.TopSongs[0].Title != "goosebumps" {
		t.Errorf("TopSongs = %+v, want only the playable song 1150135924", d.TopSongs)
	}
}

func TestGetArtist_FollowsViewNextInOrder(t *testing.T) {
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.RequestURI())
		if r.URL.Path == "/catalog/us/artists/549236696" {
			views := fullArtistViewsJSON()
			page := views["full-albums"].(map[string]any)
			page["next"] = "/v1/catalog/us/artists/549236696/view/full-albums?offset=1"
			writeJSON(t, w, detailJSON(views))
			return
		}
		if r.URL.Path != "/catalog/us/artists/549236696/view/full-albums" || r.URL.Query().Get("offset") != "1" {
			t.Errorf("unexpected next page: %s", r.URL.RequestURI())
		}
		writeJSON(t, w, viewJSON(albumJSON("1421241217", "ASTROWORLD", "Travis Scott", 17)))
	}))
	defer srv.Close()

	d, err := newTestProvider(t, srv).GetArtist(context.Background(), "549236696")
	if err != nil {
		t.Fatalf("GetArtist: %v", err)
	}
	var ids []string
	for _, a := range d.Albums {
		ids = append(ids, a.ID)
	}
	if strings.Join(ids, ",") != "1699712635,1421241217" {
		t.Errorf("Albums = %v, want 1699712635,1421241217 in page order", ids)
	}
	if len(paths) != 2 {
		t.Errorf("requests = %v, want the detail page and its next page", paths)
	}
}

func TestGetArtist_FailedPageFailsTheCall(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/catalog/us/artists/549236696" {
			views := fullArtistViewsJSON()
			views["full-albums"].(map[string]any)["next"] = "/v1/catalog/us/artists/549236696/view/full-albums?offset=1"
			writeJSON(t, w, detailJSON(views))
			return
		}
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()

	d, err := newTestProvider(t, srv).GetArtist(context.Background(), "549236696")
	if err == nil {
		t.Fatalf("GetArtist = %d album(s), nil error; want an error, not a partial shelf", len(d.Albums))
	}
}

// A continuation page that sends headers but stalls until the deadline must
// fail the whole detail call, not yield a shelf that looks complete.
func TestGetArtist_StalledContinuationBodyFailsTheCall(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/catalog/us/artists/549236696" {
			views := fullArtistViewsJSON()
			views["full-albums"].(map[string]any)["next"] = "/v1/catalog/us/artists/549236696/view/full-albums?offset=1"
			writeJSON(t, w, detailJSON(views))
			return
		}
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	d, err := newTestProvider(t, srv).GetArtist(ctx, "549236696")
	if d != nil {
		t.Fatalf("GetArtist returned detail %+v, want nil after a stalled page", d)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("GetArtist error = %v, want a wrapped context.DeadlineExceeded", err)
	}
}

func TestGetArtist_MissingViewsAreEmptyShelves(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, map[string]any{"data": []any{artistJSON("549236696", "Travis Scott")}})
	}))
	defer srv.Close()

	d, err := newTestProvider(t, srv).GetArtist(context.Background(), "549236696")
	if err != nil {
		t.Fatalf("GetArtist: %v", err)
	}
	if d.Name != "Travis Scott" {
		t.Errorf("Name = %q, want Travis Scott", d.Name)
	}
	if len(d.FeaturedPlaylists) != 0 || len(d.FeaturedAlbums) != 0 || len(d.LatestRelease) != 0 ||
		len(d.TopSongs) != 0 || len(d.Albums) != 0 || len(d.Singles) != 0 {
		t.Errorf("shelves are not empty: %+v", d)
	}
}

func TestGetArtist_EmptyDataFailsTheCall(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, map[string]any{"data": []any{}})
	}))
	defer srv.Close()

	if _, err := newTestProvider(t, srv).GetArtist(context.Background(), "549236696"); err == nil {
		t.Fatal("GetArtist = nil error; want an error for an artist with no data")
	}
}

func TestGetArtist_EndlessNextIsBounded(t *testing.T) {
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		next := "/v1/catalog/us/artists/549236696/view/full-albums?offset=1"
		if r.URL.Path == "/catalog/us/artists/549236696" {
			views := fullArtistViewsJSON()
			views["full-albums"].(map[string]any)["next"] = next
			writeJSON(t, w, detailJSON(views))
			return
		}
		writeJSON(t, w, map[string]any{"data": []any{albumJSON("a", "A", "Artist", 1)}, "next": next})
	}))
	defer srv.Close()

	if _, err := newTestProvider(t, srv).GetArtist(context.Background(), "549236696"); err == nil {
		t.Fatal("GetArtist = nil error; want an error once the page cap is hit")
	}
	if requests != 20 {
		t.Errorf("requests = %d, want 20 (the per-view page cap)", requests)
	}
}

func TestGetArtist_ForeignNextIsRejected(t *testing.T) {
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		views := fullArtistViewsJSON()
		views["full-albums"].(map[string]any)["next"] = "https://elsewhere.example/v1/catalog/us/artists/549236696/view/full-albums"
		writeJSON(t, w, detailJSON(views))
	}))
	defer srv.Close()

	if _, err := newTestProvider(t, srv).GetArtist(context.Background(), "549236696"); err == nil {
		t.Fatal("GetArtist = nil error; want the foreign next link rejected")
	}
	if requests != 1 {
		t.Errorf("requests = %d, want only the first page", requests)
	}
}

func TestGetCatalogPlaylistTracks_FiltersTypedVideosAfterPaging(t *testing.T) {
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.RequestURI())
		if r.URL.Query().Get("offset") == "" {
			writeJSON(t, w, map[string]any{
				"data": []any{typedSongJSON("101", "songs", "Audio"), typedSongJSON("102", "music-videos", "Video")},
				"next": "/v1/catalog/us/playlists/pl.mixed/tracks?offset=2",
			})
			return
		}
		writeJSON(t, w, viewJSON(typedSongJSON("103", "songs", "More Audio")))
	}))
	defer srv.Close()

	tracks, err := newTestProvider(t, srv).GetCatalogPlaylistTracks(context.Background(), "pl.mixed")
	if err != nil {
		t.Fatalf("GetCatalogPlaylistTracks: %v", err)
	}
	var ids []string
	for _, tr := range tracks {
		ids = append(ids, tr.ID)
	}
	if strings.Join(ids, ",") != "101,103" {
		t.Errorf("track IDs = %v, want 101,103 (video 102 dropped, order kept)", ids)
	}
	if len(paths) != 2 {
		t.Errorf("requests = %v, want both pages before filtering", paths)
	}
}

func TestGetArtist_KeepsTheSameAlbumOnTwoShelves(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, detailJSON(map[string]any{
			"featured-albums": viewJSON(albumJSON("1421241217", "ASTROWORLD", "Travis Scott", 17)),
			"full-albums":     viewJSON(albumJSON("1421241217", "ASTROWORLD", "Travis Scott", 17)),
		}))
	}))
	defer srv.Close()

	d, err := newTestProvider(t, srv).GetArtist(context.Background(), "549236696")
	if err != nil {
		t.Fatalf("GetArtist: %v", err)
	}
	if len(d.FeaturedAlbums) != 1 || len(d.Albums) != 1 ||
		d.FeaturedAlbums[0].ID != "1421241217" || d.Albums[0].ID != "1421241217" {
		t.Errorf("FeaturedAlbums = %+v, Albums = %+v; want the shared album on both shelves", d.FeaturedAlbums, d.Albums)
	}
}

func TestGetArtist_TopSongsStayOnFirstRankedPage(t *testing.T) {
	var nextCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/catalog/us/artists/549236696" {
			nextCalls.Add(1)
			http.Error(w, "top-songs next page must not be fetched", http.StatusInternalServerError)
			return
		}
		views := fullArtistViewsJSON()
		top := viewJSON(songJSON("1150135924", "goosebumps", "Travis Scott", "UTOPIA", 204000, "https://example.test/{w}x{h}.jpg"))
		top["next"] = "/v1/catalog/us/artists/549236696/view/top-songs?offset=10"
		views["top-songs"] = top
		writeJSON(t, w, detailJSON(views))
	}))
	defer srv.Close()

	d, err := newTestProvider(t, srv).GetArtist(context.Background(), "549236696")
	if err != nil {
		t.Fatalf("GetArtist: %v (a top-songs next link must not fail the call)", err)
	}
	if len(d.TopSongs) != 1 || d.TopSongs[0].ID != "1150135924" {
		t.Errorf("TopSongs = %+v, want only 1150135924 from the first page", d.TopSongs)
	}
	if n := nextCalls.Load(); n != 0 {
		t.Errorf("top-songs next requests = %d, want 0", n)
	}
}
