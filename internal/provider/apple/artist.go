package apple

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"

	"github.com/oglenyaboss/aux-player/internal/provider"
)

// artistDetailViews are the documented catalog artist views AUX renders as
// shelves. Apple's storefront supplies the language, so no locale is sent.
const artistDetailViews = "featured-playlists,featured-albums,latest-release,top-songs,full-albums,singles"

// maxArtistViewPages bounds every view at 20 pages including the first one,
// so a "next" link that never ends cannot loop forever.
const maxArtistViewPages = 20

type artistDetailResponse struct {
	Data []artistDetailResource `json:"data"`
}

type artistDetailResource struct {
	ID         string           `json:"id"`
	Attributes artistAttributes `json:"attributes"`
	Views      struct {
		FeaturedPlaylists paginatedPlaylists `json:"featured-playlists"`
		FeaturedAlbums    paginatedAlbums    `json:"featured-albums"`
		LatestRelease     paginatedAlbums    `json:"latest-release"`
		TopSongs          paginatedSongs     `json:"top-songs"`
		FullAlbums        paginatedAlbums    `json:"full-albums"`
		Singles           paginatedAlbums    `json:"singles"`
	} `json:"views"`
}

func toArtist(id string, attrs artistAttributes) provider.Artist {
	return provider.Artist{
		ID:         id,
		Name:       provider.Clean(attrs.Name),
		ArtworkURL: attrs.Artwork.formatted(300),
		Genres:     provider.CleanAll(slices.Clone(attrs.GenreNames)),
	}
}

func isAudioResource(r songResource) bool {
	return r.Type == "" || r.Type == "songs"
}

// collectArtistView follows a view's "next" links in Apple's order and
// converts the resources into one shelf. A failed page fails the whole detail
// call: returning the rows fetched so far would look like a complete shelf.
func collectArtistView[T any, U any](ctx context.Context, a *AppleProvider, label, next string, first []T, convert func(T) (U, bool)) ([]U, error) {
	rows := first
	for pages := 1; next != ""; pages++ {
		if pages >= maxArtistViewPages {
			return nil, fmt.Errorf("GetArtist: %s: more than %d pages", label, maxArtistViewPages)
		}
		req, err := a.newRequest(ctx, http.MethodGet, next)
		if err != nil {
			return nil, fmt.Errorf("GetArtist: %s: %w", label, err)
		}
		var page struct {
			Data []T    `json:"data"`
			Next string `json:"next"`
		}
		if err := a.do(req, &page); err != nil {
			return nil, fmt.Errorf("GetArtist: %s: %w", label, err)
		}
		rows = append(rows, page.Data...)
		next = page.Next
	}

	shelf := make([]U, 0, len(rows))
	for _, r := range rows {
		if item, ok := convert(r); ok {
			shelf = append(shelf, item)
		}
	}
	return shelf, nil
}

func artistViewAlbum(r albumResource) (provider.Album, bool) { return toAlbum(r), true }

func artistViewPlaylist(r playlistResource) (provider.Playlist, bool) { return toPlaylist(r), true }

func artistViewTopSong(s songResource) (provider.Track, bool) {
	if !isAudioResource(s) {
		return provider.Track{}, false
	}
	if s.Attributes.PlayParams == nil || s.Attributes.PlayParams.Kind != "song" {
		return provider.Track{}, false
	}
	return toTrack(s), true
}

// rankedTopSongs takes only the first top-songs page from the artist
// response. Its next link walks a long ranked list, not a collection shelf.
func rankedTopSongs(rows []songResource) []provider.Track {
	songs := make([]provider.Track, 0, len(rows))
	for _, s := range rows {
		if song, ok := artistViewTopSong(s); ok {
			songs = append(songs, song)
		}
	}
	return songs
}

// GetArtist fetches a catalog artist with the shelves Apple returns for them.
// Missing views are legitimate; an artist with no data is not.
func (a *AppleProvider) GetArtist(ctx context.Context, id string) (*provider.ArtistDetail, error) {
	sf, err := a.storefront(ctx)
	if err != nil {
		return nil, fmt.Errorf("GetArtist: %w", err)
	}
	endpoint := fmt.Sprintf("/catalog/%s/artists/%s?views=%s", sf, url.PathEscape(id), artistDetailViews)
	req, err := a.newRequest(ctx, http.MethodGet, endpoint)
	if err != nil {
		return nil, fmt.Errorf("GetArtist: %w", err)
	}
	var resp artistDetailResponse
	if err := a.do(req, &resp); err != nil {
		return nil, fmt.Errorf("GetArtist: %w", err)
	}
	if len(resp.Data) == 0 {
		return nil, fmt.Errorf("GetArtist: no artist data for id %q", id)
	}

	r := resp.Data[0]
	detail := &provider.ArtistDetail{Artist: toArtist(r.ID, r.Attributes)}
	views := r.Views

	if detail.FeaturedPlaylists, err = collectArtistView(ctx, a, "featured-playlists", views.FeaturedPlaylists.Next, views.FeaturedPlaylists.Data, artistViewPlaylist); err != nil {
		return nil, err
	}
	if detail.FeaturedAlbums, err = collectArtistView(ctx, a, "featured-albums", views.FeaturedAlbums.Next, views.FeaturedAlbums.Data, artistViewAlbum); err != nil {
		return nil, err
	}
	if detail.LatestRelease, err = collectArtistView(ctx, a, "latest-release", views.LatestRelease.Next, views.LatestRelease.Data, artistViewAlbum); err != nil {
		return nil, err
	}
	detail.TopSongs = rankedTopSongs(views.TopSongs.Data)
	if detail.Albums, err = collectArtistView(ctx, a, "full-albums", views.FullAlbums.Next, views.FullAlbums.Data, artistViewAlbum); err != nil {
		return nil, err
	}
	if detail.Singles, err = collectArtistView(ctx, a, "singles", views.Singles.Next, views.Singles.Data, artistViewAlbum); err != nil {
		return nil, err
	}
	return detail, nil
}
