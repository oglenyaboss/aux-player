package stage

// The artist level keeps the palette's input, keys, now playing and action bar.
// Its left rail pins the portrait and identity; its list holds every shelf.

func (m *Model) artistRoot() bool {
	if !m.mu.open || m.mu.mode != mlModeMusic || m.mu.list.query != "" {
		return false
	}
	c := m.mu.coll
	return c != nil && c.parent.Kind == MusicArtist
}

func (m *Model) artistDescendant() bool {
	for c := m.mu.coll; c != nil; c = c.back {
		if c.parent.Kind == MusicArtist {
			return true
		}
	}
	return false
}

func artistShelfLabel(s ArtistShelf) string {
	switch s {
	case ArtistFeaturedPlaylists:
		return tr("плейлисты артиста", "artist playlists")
	case ArtistFeaturedAlbums:
		return tr("лучшие альбомы", "essential albums")
	case ArtistLatestRelease:
		return tr("последний релиз", "latest release")
	case ArtistTopSongs:
		return tr("лучшие песни", "top songs")
	case ArtistAlbums:
		return tr("альбомы", "albums")
	case ArtistSingles:
		return tr("синглы и EP", "singles & EPs")
	}
	return ""
}

var artistShelfOrder = [...]ArtistShelf{
	ArtistLatestRelease,
	ArtistFeaturedPlaylists,
	ArtistFeaturedAlbums,
	ArtistTopSongs,
	ArtistAlbums,
	ArtistSingles,
}

// mlArtistLines lays out the shelves in the host's order. Missing shelves leave
// no heading, and no shelf is capped: the list scrolls through every row.
func (m *Model) mlArtistLines(c mlState) []mlLine {
	var out []mlLine
	for _, shelf := range artistShelfOrder {
		var rows []int
		for i, it := range c.items {
			if it.Shelf == shelf {
				rows = append(rows, i)
			}
		}
		if len(rows) == 0 {
			continue
		}
		if len(out) > 0 {
			out = append(out, mlLine{kind: mlGap, h: 1})
		}
		out = append(out, mlLine{kind: mlHead, h: 1, text: artistShelfLabel(shelf)})
		for j, i := range rows {
			line := mlLine{kind: mlSong, h: m.mlRowH(), it: c.items[i], pos: i, note: c.items[i].Sub}
			if shelf == ArtistLatestRelease && j == 0 {
				line.h, line.hero = m.mlHeroH(), true
			}
			out = append(out, line)
		}
	}
	if len(out) == 0 {
		return []mlLine{{kind: mlEmpty, h: 1}}
	}
	return out
}

// mlArtistSceneGeom is the wide panel: the player and a thin edge stay in sight
// behind it. A frame too small for a rail falls back to the normal palette.
func (m *Model) mlArtistSceneGeom() (x, y, w, h int) {
	if m.w < 64 || m.h < 22 {
		return m.mlPaletteGeom()
	}
	w = min(m.w-4, 148)
	x = max(0, (m.w-w)/2)
	y = musicPaletteY
	h = min(36, m.h-y-2)
	return x, y, w, h
}

func (m *Model) mlSceneFits() bool {
	_, _, w, h := m.mlArtistSceneGeom()
	_, _, pw, ph := m.mlPaletteGeom()
	return w != pw || h != ph
}

// mlDrawArtistSceneRail pins a square portrait and the identity in the left
// column. A pixel column is one cell wide and a pixel row is half a cell tall.
func (m *Model) mlDrawArtistSceneRail(f *fb, x, y, railW, h int) {
	pw := min(26, max(22, railW-3), (h-8)*2)
	if pw < 1 {
		return
	}
	px := x + max(0, (railW-pw)/2)
	g := m.cover(m.mu.coll.parent.Key(), pw, pw)
	for py := range pw {
		for p := range pw {
			f.pixel(px+p, y*2+py, g.at(p, py))
		}
	}
	ty := y + (pw+1)/2 + 1
	if ty >= y+h {
		return
	}
	c := m.mu.coll
	f.textS(x, ty, trunc(c.parent.Title, railW), m.th.text, true, false)
	if c.parent.Sub != "" && ty+1 < y+h {
		f.text(x, ty+1, trunc(c.parent.Sub, railW), m.th.dim)
	}
}

// mlScenePanel is the palette frame with the artist rail instead of a detail cover.
func (m *Model) mlScenePanel(f *fb, lines []mlLine, sel int) {
	w, h := f.w, f.h
	f.fill(0, 0, w, h, m.th.bg.lerp(m.th.text, 0.07))
	m.glowBox(f, 0, 0, w, h, 1)
	m.mlDrawInput(f, 1, 1, w-2)
	m.mlRule(f, 1, 2, w-2)
	railW := min(30, max(22, w/4))
	listX := 1 + railW + 2
	detailX := w - 1 - musicDetailW
	detailOn := w >= 136 && h >= 20
	listRight := w - 1
	if detailOn {
		listRight = detailX - musicDetailGap
	}
	m.mlDrawArtistSceneRail(f, 2, 3, railW, h-6)
	m.mlDrawBody(f, listX, 3, max(8, listRight-listX), h-6, lines, sel)
	if detailOn {
		m.mlDrawDetail(f, detailX, 3, musicCoverX, h-6)
	}
	if h >= 6 {
		m.mlRule(f, 1, h-3, w-2)
		m.mlDrawBar(f, 1, h-2, w-2)
	}
	m.mlDrawMenu(f)
}
