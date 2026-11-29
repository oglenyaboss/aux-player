package tui

import (
	"context"
	"errors"

	tea "charm.land/bubbletea/v2"
	"github.com/oglenyaboss/aux-player/internal/provider"
	"github.com/oglenyaboss/aux-player/internal/stage"
)

// musicArtistLoad reads one catalog artist on the command goroutine. The provider,
// ID, name and generation are captured here so the command never reads a changing
// model pointer. Artists have no library entry, so this bypasses the store.
func (m *Model) musicArtistLoad(gen int, parent *stage.MusicItem) tea.Cmd {
	prov := m.provider
	if prov == nil {
		return func() tea.Msg {
			return musicRowsMsg{gen: gen, err: errors.New(stage.Tr("Apple Music не подключён", "Apple Music is not connected"))}
		}
	}
	id, name := parent.ID, parent.Title
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), musicTimeout)
		defer cancel()
		if details, ok := prov.(provider.ArtistDetailProvider); ok {
			detail, err := details.GetArtist(ctx, id)
			if err != nil {
				return musicRowsMsg{gen: gen, err: err}
			}
			if detail == nil {
				detail = &provider.ArtistDetail{Artist: provider.Artist{ID: id, Name: name}}
			}
			return musicRowsMsg{gen: gen, artistDetail: detail, artistID: id}
		}
		albums, err := prov.GetArtistAlbums(ctx, id)
		if err != nil {
			return musicRowsMsg{gen: gen, err: err}
		}
		detail := &provider.ArtistDetail{Artist: provider.Artist{ID: id, Name: name}, Albums: albums}
		return musicRowsMsg{gen: gen, artistDetail: detail, artistID: id}
	}
}

// musicArtistSearchRows converts the artists of a search without issuing another
// query. Empty identities are skipped: a row that cannot be opened is not shown.
func (m *Model) musicArtistSearchRows(artists []provider.Artist) []stage.MusicItem {
	v := m.vibeAIP.m
	out := make([]stage.MusicItem, 0, len(artists))
	for _, a := range artists {
		if a.ID == "" || a.Name == "" {
			continue
		}
		it := stage.MusicItem{ID: a.ID, Kind: stage.MusicArtist, Title: a.Name}
		if len(a.Genres) > 0 {
			it.Sub = a.Genres[0]
		}
		out = append(out, it)
		v.noteArt(it.Key(), a.ArtworkURL)
	}
	return out
}

// musicArtistDetailRows keeps Apple's shelf order and makes every row an ordinary
// music row: the shared conversion remembers tracks and registers their artwork.
// The portrait is registered under the ID the search used, not a detail response ID.
func (m *Model) musicArtistDetailRows(detail *provider.ArtistDetail, id string) []stage.MusicItem {
	v := m.vibeAIP.m
	v.noteArt(id, detail.ArtworkURL)
	var out []stage.MusicItem
	add := func(shelf stage.ArtistShelf, items []stage.MusicItem) {
		for i := range items {
			items[i].Shelf = shelf
		}
		out = append(out, items...)
	}
	playlists := m.musicItems(nil, nil, detail.FeaturedPlaylists)
	for i, p := range detail.FeaturedPlaylists {
		playlists[i].Sub = p.Curator
	}
	add(stage.ArtistFeaturedPlaylists, playlists)
	add(stage.ArtistFeaturedAlbums, m.musicArtistAlbumRows(detail.FeaturedAlbums))
	add(stage.ArtistLatestRelease, m.musicArtistAlbumRows(detail.LatestRelease))
	add(stage.ArtistTopSongs, m.musicItems(detail.TopSongs, nil, nil))
	add(stage.ArtistAlbums, m.musicArtistAlbumRows(detail.Albums))
	add(stage.ArtistSingles, m.musicArtistAlbumRows(detail.Singles))
	return out
}

func (m *Model) musicArtistAlbumRows(albums []provider.Album) []stage.MusicItem {
	items := m.musicItems(nil, albums, nil)
	for i, a := range albums {
		if len(a.ReleaseDate) >= 4 {
			items[i].Sub = a.ReleaseDate[:4]
		} else {
			items[i].Sub = ""
		}
	}
	return items
}
