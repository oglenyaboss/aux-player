package stage

import (
	"fmt"
	"image"
	"image/color"
	"strings"
	"testing"
)

func mlShelfRow(id string, kind MusicKind, title, sub string, shelf ArtistShelf, count int) MusicItem {
	return MusicItem{ID: id, Kind: kind, Title: title, Sub: sub, Shelf: shelf, Count: count}
}

// mlArtistSearchRows is a search with one exact artist, a prefix playlist and an
// ordinary album: the artist is the hero and still gets its own named group.
func mlArtistSearchRows() []MusicItem {
	return []MusicItem{
		mlShelfRow("pl.prefix", MusicPlaylist, "Travis Scott Mix", "Apple Music", 0, 12),
		{ID: "549236696", Kind: MusicArtist, Title: "Travis Scott", Sub: "Hip-Hop/Rap"},
		mlShelfRow("alb.other", MusicAlbum, "Huncho Jack", "2017", 0, 13),
	}
}

// mlArtistRows is the host's six tagged shelves. UTOPIA appears twice on purpose.
func mlArtistRows() []MusicItem {
	return []MusicItem{
		mlShelfRow("pl.essentials", MusicPlaylist, "Travis Scott Essentials", "Apple Music", ArtistFeaturedPlaylists, 45),
		mlShelfRow("pl.video", MusicPlaylist, "Travis Scott Video Essentials", "Apple Music", ArtistFeaturedPlaylists, 5),
		mlShelfRow("pl.astro", MusicPlaylist, "Travis Scott's Astronomical Set List", "Apple Music", ArtistFeaturedPlaylists, 5),
		mlShelfRow("pl.utopia", MusicPlaylist, "Travis Scott's Utopia Tour Presents", "Apple Music", ArtistFeaturedPlaylists, 22),
		mlShelfRow("pl.flipped", MusicPlaylist, "Travis Scott: Flipped", "Apple Music", ArtistFeaturedPlaylists, 40),
		mlShelfRow("pl.sing", MusicPlaylist, "Travis Scott: Sing", "Apple Music", ArtistFeaturedPlaylists, 15),
		mlShelfRow("1421241217", MusicAlbum, "ASTROWORLD", "2018", ArtistFeaturedAlbums, 17),
		mlShelfRow("alb.birds", MusicAlbum, "Birds In The Trap Sing McKnight", "2016", ArtistFeaturedAlbums, 14),
		{ID: "1699712635", Kind: MusicAlbum, Title: "UTOPIA", Artist: "Travis Scott", Sub: "2023", Shelf: ArtistLatestRelease, Count: 19},
		mlShelfRow("1150135924", MusicSong, "goosebumps", "ASTROWORLD", ArtistTopSongs, 0),
		mlShelfRow("s.sicko", MusicSong, "SICKO MODE", "ASTROWORLD", ArtistTopSongs, 0),
		mlShelfRow("1699712635", MusicAlbum, "UTOPIA", "2023", ArtistAlbums, 19),
		mlShelfRow("1792323325", MusicAlbum, "SICKO MODE Single", "2019", ArtistSingles, 2),
	}
}

// mlArtistSearch opens the palette and lands the query that leads to the artist.
func mlArtistSearch(t *testing.T) (*Model, *recorder) {
	t.Helper()
	m, r := paletteRU(t, 160, 45)
	m.JumpPlay(threeTracks(), 0, 0)
	m.Key("m", "m")
	steps(m, 0.2)
	mlType(m, "travis scott")
	steps(m, 0.4)
	m.MusicRows(mlLastLoad(t, r).Gen, mlArtistSearchRows(), "")
	return m, r
}

// mlEnterArtist opens the highlighted artist and lands its shelves.
func mlEnterArtist(t *testing.T, m *Model, r *recorder, rows []MusicItem) int {
	t.Helper()
	if l, ok := m.mlSelected(); !ok || l.it.Kind != MusicArtist || l.it.ID != "549236696" {
		t.Fatalf("selection = %+v, want the Travis Scott artist row", l)
	}
	m.Key("enter", "")
	load := mlLastLoad(t, r)
	if load.Parent == nil || load.Parent.Kind != MusicArtist || load.Parent.ID != "549236696" {
		t.Fatalf("load = %+v, want the artist parent 549236696", load)
	}
	m.MusicRows(load.Gen, rows, "")
	steps(m, 0.3)
	return load.Gen
}

func mlSelectArtistRow(t *testing.T, m *Model, shelf ArtistShelf, id string) {
	t.Helper()
	for range len(m.mlLines()) {
		if l, ok := m.mlSelected(); ok && l.it.ID == id && l.it.Shelf == shelf {
			return
		}
		m.Key("down", "")
	}
	t.Fatalf("no row %q of shelf %d under the highlight", id, shelf)
}

func mlSolidCover(t *testing.T, m *Model, key string, r, g, b uint8) {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 16, 16))
	for y := range 16 {
		for x := range 16 {
			img.Set(x, y, color.RGBA{R: r, G: g, B: b, A: 255})
		}
	}
	m.SetCover(key, img)
}

func mlHeads(lines []mlLine) []string {
	var out []string
	for _, l := range lines {
		if l.kind == mlHead {
			out = append(out, l.text)
		}
	}
	return out
}

// R1: the artist joins search as its own first group, once selectable, with the
// hero treatment; enter opens it and artist rows offer no playback or queue.
func TestPaletteArtistSearchGroup(t *testing.T) {
	m, r := mlArtistSearch(t)
	lines := m.mlLines()
	heads := mlHeads(lines)
	if len(heads) == 0 || heads[0] != "артисты" {
		t.Fatalf("search heads = %q, want the artists group first", heads)
	}
	if l, ok := m.mlSelected(); !ok || l.it.ID != "549236696" || !l.hero || l.h != m.mlHeroH() {
		t.Fatalf("selection = %+v, want the artist hero", l)
	}
	n := 0
	for _, l := range lines {
		if mlSelectable(l.kind) && l.it.ID == "549236696" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("the artist is %d selectable rows, want one", n)
	}
	if frame := stripANSI(m.View()); !strings.Contains(frame, "артисты") || !strings.Contains(frame, "Travis Scott") {
		t.Fatalf("the artist group is not visible:\n%s", frame)
	}

	m.Key("ctrl+k", "")
	menu := stripANSI(m.View())
	for _, want := range []string{"открыть", "настройки"} {
		if !strings.Contains(menu, want) {
			t.Errorf("the artist menu loses %q:\n%s", want, menu)
		}
	}
	for _, gone := range []string{"играть всё", "в очередь"} {
		if strings.Contains(menu, gone) {
			t.Errorf("the artist menu still offers %q:\n%s", gone, menu)
		}
	}
	if strings.Contains(stripANSI(m.View()), "ctrl+e") {
		t.Errorf("the artist bar still offers queue:\n%s", stripANSI(m.View()))
	}
	m.Key("enter", "")
	if load := mlLastLoad(t, r); load.Parent == nil || load.Parent.ID != "549236696" {
		t.Fatalf("the art menu's open = %+v, want the artist", load)
	}
	if got := recorded[MusicPlayAll](r); len(got) != 0 {
		t.Errorf("the art menu played all %+v", got)
	}
	m.Key("esc", "")
	before := len(recorded[MusicLoad](r))
	m.Key("enter", "")
	load := mlLastLoad(t, r)
	if len(recorded[MusicLoad](r)) != before+1 || load.Parent == nil || load.Parent.Kind != MusicArtist || load.Parent.ID != "549236696" {
		t.Fatalf("load = %+v, want one MusicLoad of the artist", load)
	}
	if got := recorded[MusicPlay](r); len(got) != 0 {
		t.Errorf("the artist played %+v, want no playback", got)
	}
	if got := recorded[MusicPlayAll](r); len(got) != 0 {
		t.Errorf("the artist played all %+v, want no playback", got)
	}
	if got := recorded[MusicAppend](r); len(got) != 0 {
		t.Errorf("the artist queued %+v, want no queue", got)
	}
	if got := recorded[MusicFollow](r); len(got) != 0 {
		t.Errorf("the artist sent %+v, want no follow prompt", got)
	}
}

// R1: an exact artist passes a prefix collection, but an exactly named album
// still takes the top result over the artist.
func TestPaletteArtistHeroPrecedence(t *testing.T) {
	m, r := mlArtistSearch(t)
	if l, ok := m.mlSelected(); !ok || l.it.ID != "549236696" {
		t.Fatalf("selection = %+v, want the exact artist over the prefix playlist", l)
	}

	rows := []MusicItem{
		mlShelfRow("pl.prefix", MusicPlaylist, "Travis Scott Mix", "Apple Music", 0, 12),
		mlShelfRow("alb.exact", MusicAlbum, "Travis Scott", "2023", 0, 19),
		{ID: "549236696", Kind: MusicArtist, Title: "Travis Scott", Sub: "Hip-Hop/Rap"},
	}
	m2, _ := mlSearchWithRows(t, "travis scott", rows)
	if l, ok := m2.mlSelected(); !ok || l.it.ID != "alb.exact" {
		t.Fatalf("selection = %+v, want the exact album", l)
	}
	if got := recorded[MusicPlayAll](r); len(got) != 0 {
		t.Errorf("the search itself played all: %+v", got)
	}
}

// R2/B: the scene keeps a square portrait rail, every tagged shelf in editorial
// order, a featured first release, and the shared input and action bar.
func TestArtistSceneShelvesAndPortrait(t *testing.T) {
	m, r := mlArtistSearch(t)
	mlSolidCover(t, m, "549236696", 255, 0, 0)
	mlEnterArtist(t, m, r, mlArtistRows())

	frame := stripANSI(m.View())
	for _, want := range []string{"Travis Scott", "Hip-Hop/Rap", "плейлисты артиста", "лучшие альбомы", "последний релиз", "ctrl+k", "ctrl+n"} {
		if !strings.Contains(frame, want) {
			t.Errorf("the scene loses %q:\n%s", want, frame)
		}
	}
	wantHeads := []string{
		"последний релиз", "плейлисты артиста", "лучшие альбомы",
		"лучшие песни", "альбомы", "синглы и EP",
	}
	if got := mlHeads(m.mlLines()); !eqStrings(got, wantHeads) {
		t.Fatalf("shelf heads = %q, want %q", got, wantHeads)
	}
	counts := map[ArtistShelf]int{}
	for _, l := range m.mlLines() {
		if l.kind == mlSong && l.it.Shelf != 0 {
			counts[l.it.Shelf]++
			if l.note != l.it.Sub {
				t.Errorf("row %q note = %q, want %q", l.it.Title, l.note, l.it.Sub)
			}
		}
	}
	for shelf, want := range map[ArtistShelf]int{
		ArtistFeaturedPlaylists: 6, ArtistFeaturedAlbums: 2, ArtistLatestRelease: 1,
		ArtistTopSongs: 2, ArtistAlbums: 1, ArtistSingles: 1,
	} {
		if counts[shelf] != want {
			t.Errorf("shelf %d has %d rows, want %d", shelf, counts[shelf], want)
		}
	}

	x, y, w, h := m.mlArtistSceneGeom()
	_, _, pw, ph := m.mlPaletteGeom()
	if w <= pw || h <= ph {
		t.Fatalf("scene geom = %dx%d, want wider/taller than the palette %dx%d", w, h, pw, ph)
	}
	f := m.render()
	red := 0
	for yy := y + 3; yy < y+3+13; yy++ {
		for xx := x + 2; xx < x+28; xx++ {
			if c := f.at(xx, yy); c != nil && c.pix && c.fg.r > 0.9 && c.fg.g < 0.1 && c.fg.b < 0.1 {
				red++
			}
		}
	}
	if red < 300 {
		t.Fatalf("the rail shows %d cells of the artist's cover, want a square pixel block", red)
	}
	lines := m.mlLines()
	hero := -1
	for i, l := range lines {
		if l.kind == mlSong && l.it.Shelf == ArtistLatestRelease {
			hero = i
			break
		}
	}
	if hero < 0 {
		t.Fatal("no Latest Release line in the artist scene")
	}
	if hero != 1 || !lines[hero].hero || lines[hero].h != m.mlHeroH() {
		t.Fatalf("the lead release line = %+v at %d, want one hero under the first heading", lines[hero], hero)
	}
	railW := min(30, max(22, w/4))
	listX := x + 1 + railW + 2
	heroY := y + 4
	pix := 0
	for yy := heroY; yy < heroY+4; yy++ {
		for xx := listX + 2; xx < listX+10; xx++ {
			if c := f.at(xx, yy); c != nil && c.pix {
				pix++
			}
		}
	}
	if pix != 32 {
		t.Errorf("the featured cover covers %d cells, want 32", pix)
	}
	for _, want := range []struct {
		text string
		row  int
	}{
		{"UTOPIA ›", heroY},
		{"Travis Scott", heroY + 1},
		{"2023 · альбом · 19", heroY + 2},
	} {
		if got := rowText(f, want.row, listX+12, m.w-listX-12); !strings.Contains(got, want.text) {
			t.Errorf("the featured card row %d = %q, want %q", want.row, got, want.text)
		}
	}

	row := mlRowOf(m, "ASTROWORLD")
	if row < 0 || !strings.Contains(rowText(f, row+1, x, w), "2018 · альбом · 17") {
		t.Errorf("ASTROWORLD loses its year and count:\n%s", frame)
	}
	row = mlRowOf(m, "Travis Scott Essentials")
	if row < 0 || !strings.Contains(rowText(f, row+1, x, w), "Apple Music · плейлист · 45") {
		t.Errorf("the Essentials playlist loses its curator and count:\n%s", frame)
	}
}

// R2/B: absent shelves leave no heading, and a narrow frame still scrolls to
// the later shelves without losing the rail or the action bar.
func TestArtistSceneMissingShelvesAndScroll(t *testing.T) {
	m, r := mlArtistSearch(t)
	rows := []MusicItem{
		mlShelfRow("pl.essentials", MusicPlaylist, "Travis Scott Essentials", "Apple Music", ArtistFeaturedPlaylists, 45),
		mlShelfRow("1421241217", MusicAlbum, "ASTROWORLD", "2018", ArtistFeaturedAlbums, 17),
		mlShelfRow("1150135924", MusicSong, "goosebumps", "ASTROWORLD", ArtistTopSongs, 0),
		mlShelfRow("1699712635", MusicAlbum, "UTOPIA", "2023", ArtistAlbums, 19),
	}
	mlEnterArtist(t, m, r, rows)
	frame := stripANSI(m.View())
	for _, gone := range []string{"последний релиз", "синглы и EP"} {
		if strings.Contains(frame, gone) {
			t.Errorf("the absent shelf still has a heading %q:\n%s", gone, frame)
		}
	}
	if got, want := mlHeads(m.mlLines()), []string{"плейлисты артиста", "лучшие альбомы", "лучшие песни", "альбомы"}; !eqStrings(got, want) {
		t.Fatalf("shelf heads = %q, want %q", got, want)
	}

	narrow, nr := paletteRU(t, 100, 30)
	narrow.JumpPlay(threeTracks(), 0, 0)
	narrow.Key("m", "m")
	steps(narrow, 0.2)
	mlType(narrow, "travis scott")
	steps(narrow, 0.4)
	narrow.MusicRows(mlLastLoad(t, nr).Gen, mlArtistSearchRows(), "")
	mlEnterArtist(t, narrow, nr, mlArtistRows())
	mlSelectArtistRow(t, narrow, ArtistAlbums, "1699712635")
	steps(narrow, 0.3)
	frame = stripANSI(narrow.View())
	for _, want := range []string{"Travis Scott", "Hip-Hop/Rap", "лучшие песни", "альбомы", "ctrl+k", "ctrl+n"} {
		if !strings.Contains(frame, want) {
			t.Errorf("the narrow scene loses %q:\n%s", want, frame)
		}
	}
	x, y, _, _ := narrow.mlArtistSceneGeom()
	f := narrow.render()
	pix := 0
	for yy := y + 3; yy < y+3+12; yy++ {
		for xx := x + 2; xx < x+26; xx++ {
			if c := f.at(xx, yy); c != nil && c.pix {
				pix++
			}
		}
	}
	if pix < 200 {
		t.Errorf("the narrow scene has only %d portrait pixels", pix)
	}
}

// R3: an album of a direct search, an artist shelf or the release card opens its
// tracks on enter; ctrl+k keeps Open then Play All, and ctrl+e still queues it.
func TestArtistAlbumActionsOpenLikeSearch(t *testing.T) {
	for _, origin := range []string{"search", "artist", "release"} {
		t.Run(origin, func(t *testing.T) {
			newModel := func() (*Model, *recorder) {
				switch origin {
				case "search":
					return mlSearchWithRows(t, "utopia", []MusicItem{
						mlShelfRow("1699712635", MusicAlbum, "UTOPIA", "2023", 0, 19),
					})
				case "release":
					m, r := mlArtistSearch(t)
					mlEnterArtist(t, m, r, mlArtistRows())
					mlSelectArtistRow(t, m, ArtistLatestRelease, "1699712635")
					return m, r
				default:
					m, r := mlArtistSearch(t)
					mlEnterArtist(t, m, r, mlArtistRows())
					mlSelectArtistRow(t, m, ArtistAlbums, "1699712635")
					return m, r
				}
			}

			m, r := newModel()
			m.Key("enter", "")
			load := mlLastLoad(t, r)
			if load.Parent == nil || load.Parent.ID != "1699712635" {
				t.Fatalf("load = %+v, want the UTOPIA tracklist", load)
			}
			if got := recorded[MusicPlayAll](r); len(got) != 0 {
				t.Errorf("enter played all %+v, want no playback", got)
			}
			if got := recorded[MusicPlay](r); len(got) != 0 {
				t.Errorf("enter played %+v, want no playback", got)
			}

			m, r = newModel()
			m.Key("ctrl+k", "")
			m.Key("enter", "")
			load = mlLastLoad(t, r)
			if load.Parent == nil || load.Parent.ID != "1699712635" {
				t.Fatalf("load = %+v, want the UTOPIA tracklist", load)
			}
			if got := recorded[MusicPlayAll](r); len(got) != 0 {
				t.Errorf("opening played all %+v", got)
			}
			if got := recorded[MusicPlay](r); len(got) != 0 {
				t.Errorf("opening played %+v", got)
			}

			m, r = newModel()
			mlPlayAllFromMenu(m)
			alls := recorded[MusicPlayAll](r)
			if len(alls) != 1 || alls[0].Item.ID != "1699712635" {
				t.Fatalf("play all = %+v, want UTOPIA 1699712635", r.acts)
			}

			m, r = newModel()
			m.Key("ctrl+e", "")
			apps := recorded[MusicAppend](r)
			if len(apps) != 1 || apps[0].Item.ID != "1699712635" {
				t.Fatalf("appends = %+v, want MusicAppend{1699712635}", r.acts)
			}
		})
	}
}

// R2: narrow windows keep the usual single-line row even for the lead release.
func TestArtistLatestReleaseCompactFallback(t *testing.T) {
	m, r := mlArtistSearch(t)
	mlEnterArtist(t, m, r, mlArtistRows())
	m.SetSize(64, 30)
	steps(m, 0.3)
	if !m.mlCompact() {
		t.Fatal("the 64-column scene is not compact")
	}
	lines := m.mlLines()
	var lead mlLine
	for _, l := range lines {
		if l.kind == mlSong && l.it.Shelf == ArtistLatestRelease {
			lead = l
			break
		}
	}
	if !lead.hero || lead.h != m.mlRowH() {
		t.Fatalf("lead release = %+v, want a hero line collapsed to the row height %d", lead, m.mlRowH())
	}
	x, y, w, _ := m.mlArtistSceneGeom()
	railW := min(30, max(22, w/4))
	listX := x + 1 + railW + 2
	f := m.render()
	pix := 0
	for yy := y + 3; yy < y+7; yy++ {
		for xx := listX + 2; xx < listX+10; xx++ {
			if c := f.at(xx, yy); c != nil && c.pix {
				pix++
			}
		}
	}
	if pix != 0 {
		t.Errorf("the compact release still draws %d cover cells, want the ordinary row", pix)
	}
	if frame := stripANSI(m.View()); !strings.Contains(frame, "UTOPIA") {
		t.Errorf("the compact scene lost the release card:\n%s", frame)
	}
}

// R2: only the lead of a populated Latest Release shelf gets the large card; the
// other releases stay ordinary rows above the rest of the shelves.
func TestArtistLatestReleaseOnlyFirstIsHero(t *testing.T) {
	m, r := mlArtistSearch(t)
	rows := []MusicItem{
		{ID: "rel.1", Kind: MusicAlbum, Title: "First", Artist: "Travis Scott", Shelf: ArtistLatestRelease, Count: 10},
		{ID: "rel.2", Kind: MusicAlbum, Title: "Second", Artist: "Travis Scott", Sub: "2023", Shelf: ArtistLatestRelease, Count: 9},
		mlShelfRow("pl.essentials", MusicPlaylist, "Travis Scott Essentials", "Apple Music", ArtistFeaturedPlaylists, 45),
	}
	mlEnterArtist(t, m, r, rows)
	if got, want := mlHeads(m.mlLines()), []string{"последний релиз", "плейлисты артиста"}; !eqStrings(got, want) {
		t.Fatalf("shelf heads = %q, want %q", got, want)
	}
	var releases []mlLine
	for _, l := range m.mlLines() {
		if l.kind == mlSong && l.it.Shelf == ArtistLatestRelease {
			releases = append(releases, l)
		}
	}
	if len(releases) != 2 {
		t.Fatalf("Latest Release has %d lines, want two", len(releases))
	}
	if !releases[0].hero || releases[0].h != m.mlHeroH() {
		t.Errorf("the first release = %+v, want the hero card", releases[0])
	}
	if releases[1].hero || releases[1].h != m.mlRowH() {
		t.Errorf("the second release = %+v, want an ordinary row", releases[1])
	}
	x, y, w, _ := m.mlArtistSceneGeom()
	railW := min(30, max(22, w/4))
	listX := x + 1 + railW + 2
	f := m.render()
	count := func(top int) int {
		n := 0
		for yy := top; yy < top+4; yy++ {
			for xx := listX + 2; xx < listX+10; xx++ {
				if c := f.at(xx, yy); c != nil && c.pix {
					n++
				}
			}
		}
		return n
	}
	if got := count(y + 4); got != 32 {
		t.Errorf("the first release covers %d cells, want 32", got)
	}
	if got := count(y + 8); got != 8 {
		t.Errorf("the second release covers %d cells, want the ordinary 4x2 cover", got)
	}
	if got := rowText(f, y+6, listX+12, m.w-listX-12); !strings.Contains(got, "альбом · 10") {
		t.Errorf("the hero metadata = %q, want альбом · 10", got)
	}
}

// R3: an editorial playlist opens its tracks without playing, and a top song
// plays alone instead of the whole shelf.
func TestArtistPlaylistAndTopSongActions(t *testing.T) {
	m, r := mlArtistSearch(t)
	mlEnterArtist(t, m, r, mlArtistRows())
	mlSelectArtistRow(t, m, ArtistFeaturedPlaylists, "pl.essentials")
	m.Key("enter", "")
	load := mlLastLoad(t, r)
	if load.Parent == nil || load.Parent.Kind != MusicPlaylist || load.Parent.ID != "pl.essentials" {
		t.Fatalf("load = %+v, want the Essentials tracklist", load)
	}
	if got := recorded[MusicPlayAll](r); len(got) != 0 {
		t.Errorf("the playlist played all %+v", got)
	}
	if got := recorded[MusicPlay](r); len(got) != 0 {
		t.Errorf("the playlist played %+v", got)
	}

	m2, r2 := mlArtistSearch(t)
	mlEnterArtist(t, m2, r2, mlArtistRows())
	mlSelectArtistRow(t, m2, ArtistTopSongs, "1150135924")
	m2.Key("enter", "")
	plays := recorded[MusicPlay](r2)
	if len(plays) != 1 || len(plays[0].Items) != 1 || plays[0].Items[0].ID != "1150135924" || plays[0].Start != 0 {
		t.Fatalf("plays = %+v, want the one goosebumps track at start 0", r2.acts)
	}
	if got := recorded[MusicPlayAll](r2); len(got) != 0 {
		t.Errorf("the top song played the whole shelf: %+v", got)
	}
}

// R4: leaving a child opened from the artist restores the exact shelf row, and
// a child answer arriving after esc cannot replace the shelves.
func TestArtistBackDropsLateChild(t *testing.T) {
	m, r := mlArtistSearch(t)
	mlEnterArtist(t, m, r, mlArtistRows())
	mlSelectArtistRow(t, m, ArtistAlbums, "1699712635")
	m.Key("ctrl+k", "")
	m.Key("enter", "")
	child := mlLastLoad(t, r)
	if child.Parent == nil || child.Parent.ID != "1699712635" {
		t.Fatalf("load = %+v, want the album tracklist", child)
	}

	m.Key("esc", "")
	if c := m.mu.coll; c == nil || c.parent.Kind != MusicArtist || c.back != nil {
		t.Fatalf("collection after esc = %+v, want the artist root", c)
	}
	if l, ok := m.mlSelected(); !ok || l.it.ID != "1699712635" || l.it.Shelf != ArtistAlbums {
		t.Fatalf("selection after esc = %+v, want the exact UTOPIA shelf row", l)
	}
	m.MusicRows(child.Gen, []MusicItem{mlShelfRow("s.hyaena", MusicSong, "HYAENA", "UTOPIA", 0, 0)}, "")
	if frame := stripANSI(m.View()); strings.Contains(frame, "HYAENA") {
		t.Errorf("the late child answer reached the artist shelf:\n%s", frame)
	}
	if l, ok := m.mlSelected(); !ok || l.it.ID != "1699712635" || l.it.Shelf != ArtistAlbums {
		t.Fatalf("selection after the late answer = %+v", l)
	}

	m.Key("esc", "")
	if m.mu.coll != nil || m.mu.list.query != "travis scott" {
		t.Fatalf("after the second esc: coll=%+v query=%q", m.mu.coll, m.mu.list.query)
	}
	if l, ok := m.mlSelected(); !ok || l.it.ID != "549236696" {
		t.Fatalf("selection = %+v, want the artist in the original search", l)
	}
}

// R4: a temporary query inside the artist has its own restore step before the
// shelf row and the original search come back.
func TestArtistNestedQueryBackChain(t *testing.T) {
	m, r := mlArtistSearch(t)
	mlEnterArtist(t, m, r, mlArtistRows())
	mlSelectArtistRow(t, m, ArtistFeaturedAlbums, "1421241217")
	mlType(m, "utopia")
	steps(m, 0.4)
	q := mlLastLoad(t, r)
	if q.Parent != nil || q.Query != "utopia" {
		t.Fatalf("load = %+v, want the temporary utopia search", q)
	}
	m.MusicRows(q.Gen, []MusicItem{mlShelfRow("1699712635", MusicAlbum, "UTOPIA", "2023", 0, 19)}, "")
	m.Key("home", "")
	mlSelectRow(t, m, "1699712635")
	m.Key("ctrl+k", "")
	m.Key("enter", "")
	child := mlLastLoad(t, r)
	if child.Parent == nil || child.Parent.ID != "1699712635" {
		t.Fatalf("load = %+v, want the UTOPIA tracklist", child)
	}

	loadsBeforeBack := len(recorded[MusicLoad](r))
	m.Key("esc", "")
	if m.mu.list.query != "utopia" {
		t.Fatalf("query after the first esc = %q, want utopia", m.mu.list.query)
	}
	if got := len(recorded[MusicLoad](r)); got != loadsBeforeBack {
		t.Fatalf("leaving the child sent %d loads, want none for a completed query", got-loadsBeforeBack)
	}
	if l, ok := m.mlSelected(); !ok || l.it.ID != "1699712635" {
		t.Fatalf("selection after the first esc = %+v, want UTOPIA", l)
	}

	m.Key("esc", "")
	if m.mu.list.query != "" || m.mu.coll == nil || m.mu.coll.parent.Kind != MusicArtist {
		t.Fatalf("after the second esc: query=%q coll=%+v", m.mu.list.query, m.mu.coll)
	}
	if got := len(recorded[MusicLoad](r)); got != loadsBeforeBack {
		t.Fatalf("restoring a completed query sent %d loads, want none", got-loadsBeforeBack)
	}
	if l, ok := m.mlSelected(); !ok || l.it.ID != "1421241217" || l.it.Shelf != ArtistFeaturedAlbums {
		t.Fatalf("selection after the second esc = %+v, want the original shelf row", l)
	}
	m.MusicRows(child.Gen, []MusicItem{mlShelfRow("s.late", MusicSong, "Late track", "UTOPIA", 0, 0)}, "")
	if frame := stripANSI(m.View()); strings.Contains(frame, "Late track") {
		t.Errorf("the late child answer replaced the artist rows:\n%s", frame)
	}

	m.Key("esc", "")
	if m.mu.coll != nil || m.mu.list.query != "travis scott" {
		t.Fatalf("after the third esc: coll=%+v query=%q", m.mu.coll, m.mu.list.query)
	}
	if l, ok := m.mlSelected(); !ok || l.it.ID != "549236696" {
		t.Fatalf("selection = %+v, want the artist in the original search", l)
	}
}

func mlDetailText(m *Model) string {
	x, y, w, h := m.mlPaletteGeom()
	if m.artistRoot() && m.mlSceneFits() {
		x, y, w, h = m.mlArtistSceneGeom()
		x += w - 1 - musicDetailW
	} else {
		x += 1 + m.mlListW(w-2) + musicDetailGap
	}
	f := m.render()
	var out strings.Builder
	for yy := y + 3; yy < y+h-3 && yy < f.h; yy++ {
		out.WriteString(rowText(f, yy, x, musicDetailW))
		out.WriteString("\n")
	}
	return out.String()
}

// R2/B: the right pane follows the artist's selection, while a child tracklist
// keeps the collection cover instead of the selected song.
func TestArtistDetailFollowsSelection(t *testing.T) {
	m, r := mlArtistSearch(t)
	mlEnterArtist(t, m, r, mlArtistRows())
	mlSelectArtistRow(t, m, ArtistFeaturedAlbums, "1421241217")
	steps(m, 0.4)
	if got := mlDetailText(m); !strings.Contains(got, "ASTROWORLD") {
		t.Fatalf("the detail pane does not follow the album:\n%s", got)
	}
	mlSelectArtistRow(t, m, ArtistAlbums, "1699712635")
	steps(m, 0.4)
	if got := mlDetailText(m); !strings.Contains(got, "UTOPIA") || strings.Contains(got, "ASTROWORLD") {
		t.Fatalf("the detail pane kept the old album:\n%s", got)
	}

	mlType(m, "utopia")
	steps(m, 0.4)
	q := mlLastLoad(t, r)
	m.MusicRows(q.Gen, []MusicItem{mlShelfRow("1699712635", MusicAlbum, "UTOPIA", "2023", 0, 19)}, "")
	m.Key("home", "")
	steps(m, 0.4)
	if got := mlDetailText(m); !strings.Contains(got, "UTOPIA") {
		t.Fatalf("the detail pane left the query's selection:\n%s", got)
	}

	m.Key("ctrl+k", "")
	m.Key("enter", "")
	child := mlLastLoad(t, r)
	m.MusicRows(child.Gen, []MusicItem{mlShelfRow("s.hyaena", MusicSong, "HYAENA", "UTOPIA", 0, 0)}, "")
	steps(m, 0.4)
	if got := mlDetailText(m); !strings.Contains(got, "UTOPIA") || strings.Contains(got, "HYAENA") {
		t.Fatalf("the tracklist detail pane is not the parent album:\n%s", got)
	}
}

// The exact-artist preference must not change a query that has no exact artist:
// the first non-song prefix still leads, even when a song title matches exactly.
func TestArtistHeroKeepsNonArtistSearch(t *testing.T) {
	rows := []MusicItem{
		musicSong("s.utopia", "Travis Scott", "UTOPIA", 200),
		mlShelfRow("alb.deluxe", MusicAlbum, "UTOPIA Deluxe", "2023", 0, 19),
		{ID: "artist.one", Kind: MusicArtist, Title: "Other Artist", Sub: "Rock"},
		{ID: "artist.two", Kind: MusicArtist, Title: "Another Artist", Sub: "Pop"},
	}
	m, r := mlSearchWithRows(t, "utopia", rows)
	if l, ok := m.mlSelected(); !ok || l.it.ID != "alb.deluxe" || !l.hero {
		t.Fatalf("selection = %+v, want the UTOPIA Deluxe album hero", l)
	}
	m.Key("enter", "")
	load := mlLastLoad(t, r)
	if load.Parent == nil || load.Parent.ID != "alb.deluxe" {
		t.Fatalf("load = %+v, want the album prefix hero's tracks", load)
	}
	if got := recorded[MusicPlayAll](r); len(got) != 0 {
		t.Errorf("the hero played all %+v, want no playback", got)
	}

	m2, r2 := mlSearchWithRows(t, "utopia", rows)
	mlPlayAllFromMenu(m2)
	alls := recorded[MusicPlayAll](r2)
	if len(alls) != 1 || alls[0].Item.ID != "alb.deluxe" {
		t.Fatalf("play all = %+v, want the album prefix hero", r2.acts)
	}
}

// An exact album of the same name keeps the top result when an exact artist is
// also present.
func TestArtistHeroExactAlbumWins(t *testing.T) {
	rows := []MusicItem{
		{ID: "artist.549", Kind: MusicArtist, Title: "UTOPIA", Sub: "Hip-Hop/Rap"},
		mlShelfRow("alb.exact", MusicAlbum, "UTOPIA", "2023", 0, 19),
	}
	m, _ := mlSearchWithRows(t, "utopia", rows)
	if l, ok := m.mlSelected(); !ok || l.it.ID != "alb.exact" {
		t.Fatalf("selection = %+v, want the exact album over the exact artist", l)
	}
}

// A featured artist returned late in the host order is moved to the front of
// its group before the cap, so it is the one highlighted and shown just once.
func TestArtistHeroFifthIsFirstInGroup(t *testing.T) {
	rows := make([]MusicItem, 0, 8)
	for i := 1; i <= 4; i++ {
		rows = append(rows, MusicItem{ID: fmt.Sprintf("artist.%d", i), Kind: MusicArtist, Title: fmt.Sprintf("Other %d", i), Sub: "Rock"})
	}
	rows = append(rows, MusicItem{ID: "549236696", Kind: MusicArtist, Title: "Travis Scott", Sub: "Hip-Hop/Rap"})
	for i := 6; i <= 8; i++ {
		rows = append(rows, MusicItem{ID: fmt.Sprintf("artist.%d", i), Kind: MusicArtist, Title: fmt.Sprintf("Other %d", i), Sub: "Rock"})
	}
	m, _ := mlSearchWithRows(t, "travis scott", rows)
	lines := m.mlLines()
	first := -1
	for i, l := range lines {
		if mlSelectable(l.kind) && l.it.Kind == MusicArtist {
			first = i
			break
		}
	}
	if first < 0 || lines[first].it.ID != "549236696" || !lines[first].hero {
		t.Fatalf("first artist row = %+v, want the exact hero at the front", lines[first])
	}
	if l, ok := m.mlSelected(); !ok || l.it.ID != "549236696" {
		t.Fatalf("selection = %+v, want the moved hero highlighted", l)
	}
	n := 0
	for _, l := range lines {
		if mlSelectable(l.kind) && l.it.ID == "549236696" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("the hero is %d selectable rows, want one", n)
	}
	more := -1
	for i, l := range lines {
		if l.kind == mlMore {
			more = i
		}
	}
	if more < 0 || lines[more].pos != 4 || lines[more].it.Kind != MusicArtist {
		t.Fatalf("show-more = %+v, want four hidden artists", lines[more])
	}
	if frame := stripANSI(m.View()); !strings.Contains(frame, "ещё 4 ›") {
		t.Errorf("the view has no show-more for the other four:\n%s", frame)
	}
	for {
		if l, ok := m.mlSelected(); ok && l.kind == mlMore {
			break
		}
		m.Key("down", "")
	}
	m.Key("enter", "")
	shown := 0
	for _, l := range m.mlLines() {
		if l.kind == mlSong && l.it.Kind == MusicArtist {
			shown++
		}
	}
	if shown != 8 {
		t.Errorf("expanded group shows %d artists, want all 8", shown)
	}
}

// A nested artist has the same scene and Enter defaults as a top-level one, and
// esc walks back through its temporary query to the artist it was opened from.
func TestArtistNestedArtistKeepsScene(t *testing.T) {
	m, r := mlArtistSearch(t)
	mlEnterArtist(t, m, r, mlArtistRows())
	mlSelectArtistRow(t, m, ArtistFeaturedAlbums, "1421241217")
	mlType(m, "kid cudi")
	steps(m, 0.4)
	q := mlLastLoad(t, r)
	if q.Parent != nil || q.Query != "kid cudi" {
		t.Fatalf("load = %+v, want the temporary artist query", q)
	}
	m.MusicRows(q.Gen, []MusicItem{
		{ID: "987654321", Kind: MusicArtist, Title: "Kid Cudi", Sub: "Alternative"},
		mlShelfRow("alb.other", MusicAlbum, "Other Album", "2020", 0, 9),
	}, "")
	m.Key("home", "")
	mlSelectRow(t, m, "987654321")
	m.Key("enter", "")
	load := mlLastLoad(t, r)
	if load.Parent == nil || load.Parent.Kind != MusicArtist || load.Parent.ID != "987654321" {
		t.Fatalf("load = %+v, want the Kid Cudi artist", load)
	}
	m.MusicRows(load.Gen, []MusicItem{
		mlShelfRow("pl.cudi", MusicPlaylist, "Cudi Essentials", "Apple Music", ArtistFeaturedPlaylists, 12),
		mlShelfRow("alb.cudi", MusicAlbum, "Satellite Flight", "2014", ArtistAlbums, 11),
		mlShelfRow("s.cudi", MusicSong, "Pursuit of Happiness", "Man on the Moon", ArtistTopSongs, 0),
	}, "")
	steps(m, 0.3)
	frame := stripANSI(m.View())
	for _, want := range []string{"Kid Cudi", "Alternative", "плейлисты артиста", "альбомы", "лучшие песни"} {
		if !strings.Contains(frame, want) {
			t.Errorf("the nested scene loses %q:\n%s", want, frame)
		}
	}
	_, _, sceneW, _ := m.mlArtistSceneGeom()
	_, _, paletteW, _ := m.mlPaletteGeom()
	if sceneW <= paletteW {
		t.Fatalf("the nested artist fell back to the flat panel: %d vs %d", sceneW, paletteW)
	}

	mlSelectArtistRow(t, m, ArtistAlbums, "alb.cudi")
	m.Key("enter", "")
	child := mlLastLoad(t, r)
	if child.Parent == nil || child.Parent.ID != "alb.cudi" {
		t.Fatalf("load = %+v, want the nested artist's album tracks", child)
	}
	if got := recorded[MusicPlayAll](r); len(got) != 0 {
		t.Errorf("the nested artist album played all %+v", got)
	}
	if got := recorded[MusicPlay](r); len(got) != 0 {
		t.Errorf("the nested artist album played %+v", got)
	}

	loadsBeforeBack := len(recorded[MusicLoad](r))
	m.Key("esc", "")
	if m.mu.coll == nil || m.mu.coll.parent.ID != "987654321" {
		t.Fatalf("collection after leaving the album = %+v, want the nested artist", m.mu.coll)
	}
	if l, ok := m.mlSelected(); !ok || l.it.ID != "alb.cudi" || l.it.Shelf != ArtistAlbums {
		t.Fatalf("selection after leaving the album = %+v, want the album shelf row", l)
	}
	m.Key("esc", "")
	if m.mu.list.query != "kid cudi" {
		t.Fatalf("query after esc = %q, want the temporary artist search", m.mu.list.query)
	}
	if got := len(recorded[MusicLoad](r)); got != loadsBeforeBack {
		t.Fatalf("leaving the nested artist sent %d loads, want none for a completed query", got-loadsBeforeBack)
	}
	if l, ok := m.mlSelected(); !ok || l.it.ID != "987654321" {
		t.Fatalf("selection after esc = %+v, want the artist B row", l)
	}
	m.Key("esc", "")
	if m.mu.list.query != "" || m.mu.coll == nil || m.mu.coll.parent.ID != "549236696" {
		t.Fatalf("after the second esc: query=%q coll=%+v", m.mu.list.query, m.mu.coll)
	}
	if got := len(recorded[MusicLoad](r)); got != loadsBeforeBack {
		t.Fatalf("restoring the completed artist query sent %d loads, want none", got-loadsBeforeBack)
	}
	if l, ok := m.mlSelected(); !ok || l.it.ID != "1421241217" {
		t.Fatalf("selection = %+v, want the original row in artist A", l)
	}
	frame = stripANSI(m.View())
	if !strings.Contains(frame, "Travis Scott") || !strings.Contains(frame, "плейлисты артиста") {
		t.Errorf("artist A did not come back as a scene:\n%s", frame)
	}
}

// R5: a failed artist load keeps the error line, enter re-sends the same artist
// and a successful empty answer shows the normal empty affordance.
func TestArtistErrorRetryAndEmpty(t *testing.T) {
	m, r := mlArtistSearch(t)
	search := mlLastLoad(t, r)
	m.Key("enter", "")
	load := mlLastLoad(t, r)
	if load.Parent == nil || load.Parent.ID != "549236696" {
		t.Fatalf("load = %+v, want the artist load", load)
	}
	if load.Gen == search.Gen {
		t.Fatal("opening the artist did not send a fresh load")
	}
	m.MusicRows(load.Gen, nil, "Apple Music: unavailable")
	if frame := stripANSI(m.View()); !strings.Contains(frame, "Apple Music: unavailable") || !strings.Contains(frame, "enter") {
		t.Fatalf("the artist error is not shown:\n%s", frame)
	}

	m.Key("enter", "")
	retry := mlLastLoad(t, r)
	if retry.Parent == nil || retry.Parent.Kind != MusicArtist || retry.Parent.ID != "549236696" {
		t.Fatalf("retry = %+v, want another MusicLoad of the artist", retry)
	}
	if retry.Gen == load.Gen {
		t.Fatalf("retry gen = %d, want a new generation", retry.Gen)
	}

	m.MusicRows(retry.Gen, nil, "")
	frame := stripANSI(m.View())
	if !strings.Contains(frame, "пусто") {
		t.Errorf("an empty artist has no empty affordance:\n%s", frame)
	}
	for _, heading := range []string{"плейлисты артиста", "альбомы", "лучшие песни"} {
		if strings.Contains(frame, heading) {
			t.Errorf("an empty artist shows a fake %q heading:\n%s", heading, frame)
		}
	}
}

// R1: a search typed before the artist arrives supersedes its generation; leaving
// that query must reissue the artist load, and the cancelled query must be sendable
// again without letting the stale answers into the visible shelves.
func TestArtistEscRestartsSupersededArtistLoad(t *testing.T) {
	m, r := mlArtistSearch(t)
	m.Key("enter", "")
	artist := mlLastLoad(t, r)
	if artist.Parent == nil || artist.Parent.ID != "549236696" {
		t.Fatalf("load = %+v, want the artist load", artist)
	}
	mlType(m, "utopia")
	steps(m, 0.4)
	search := mlLastLoad(t, r)
	if search.Parent != nil || search.Query != "utopia" {
		t.Fatalf("load = %+v, want the utopia search", search)
	}
	loadsBefore := len(recorded[MusicLoad](r))

	m.Key("esc", "")
	loads := recorded[MusicLoad](r)
	if len(loads) != loadsBefore+1 {
		t.Fatalf("leaving the query sent %d loads, want one artist restart: %+v", len(loads)-loadsBefore, loads)
	}
	restart := loads[len(loads)-1]
	if restart.Parent == nil || restart.Parent.Kind != MusicArtist || restart.Parent.ID != "549236696" {
		t.Fatalf("restart = %+v, want a fresh load of artist 549236696", restart)
	}
	if restart.Gen == artist.Gen || restart.Gen == search.Gen {
		t.Fatalf("restart gen = %d, want a new generation over %d and %d", restart.Gen, artist.Gen, search.Gen)
	}

	m.MusicRows(artist.Gen, []MusicItem{mlShelfRow("stale.artist", MusicPlaylist, "Stale artist shelf", "", 0, 1)}, "")
	m.MusicRows(search.Gen, []MusicItem{mlShelfRow("stale.search", MusicAlbum, "Stale search answer", "", 0, 1)}, "")
	frame := stripANSI(m.View())
	if strings.Contains(frame, "Stale artist shelf") || strings.Contains(frame, "Stale search answer") {
		t.Fatalf("a stale answer replaced the loading artist:\n%s", frame)
	}
	if !m.mu.coll.loading {
		t.Fatal("the restarted artist stopped loading before its answer arrived")
	}
	m.MusicRows(restart.Gen, mlArtistRows(), "")
	if m.mu.coll.loading {
		t.Fatal("the restarted artist is still loading after its answer")
	}
	frame = stripANSI(m.View())
	if !strings.Contains(frame, "Travis Scott Essentials") {
		t.Fatalf("the restarted artist lost its shelves:\n%s", frame)
	}

	mlType(m, "utopia")
	steps(m, 0.4)
	again := mlLastLoad(t, r)
	if again.Parent != nil || again.Query != "utopia" || again.Gen <= restart.Gen {
		t.Fatalf("retyped query load = %+v, want a fresh utopia search", again)
	}
	m.MusicRows(again.Gen, []MusicItem{mlShelfRow("1699712635", MusicAlbum, "UTOPIA", "2023", 0, 19)}, "")
	if frame = stripANSI(m.View()); !strings.Contains(frame, "UTOPIA") {
		t.Fatalf("the retyped query lost its answer:\n%s", frame)
	}
}

// R1: an undebounced query has not sent a request, so leaving it must not
// duplicate the artist load that is still in flight.
func TestArtistEscKeepsUndebouncedArtistLoad(t *testing.T) {
	m, r := mlArtistSearch(t)
	m.Key("enter", "")
	artist := mlLastLoad(t, r)
	mlType(m, "utopia")
	steps(m, 0.1)
	loadsBefore := len(recorded[MusicLoad](r))

	m.Key("esc", "")
	loads := recorded[MusicLoad](r)
	if len(loads) != loadsBefore || loads[len(loads)-1].Gen != artist.Gen {
		t.Fatalf("undebounced esc sent %d loads, want the original gen %d: %+v", len(loads)-loadsBefore, artist.Gen, loads)
	}
	m.MusicRows(artist.Gen, mlArtistRows(), "")
	if frame := stripANSI(m.View()); !strings.Contains(frame, "Travis Scott Essentials") {
		t.Fatalf("the original artist answer was lost:\n%s", frame)
	}
}

// R1: a child opened from a submitted but unanswered query remembers that the
// search is pending; back restores the query with a fresh request and keeps the
// rows and the highlight until the new answer arrives.
func TestArtistEscRestartsSavedPendingSearch(t *testing.T) {
	m, r := mlArtistSearch(t)
	mlEnterArtist(t, m, r, mlArtistRows())
	mlType(m, "utopia")
	steps(m, 0.4)
	search := mlLastLoad(t, r)
	if search.Query != "utopia" || search.Parent != nil {
		t.Fatalf("load = %+v, want the pending utopia search", search)
	}
	m.Key("home", "")
	m.Key("ctrl+k", "")
	m.Key("enter", "")
	child := mlLastLoad(t, r)
	if child.Parent == nil || child.Parent.ID != "pl.prefix" {
		t.Fatalf("load = %+v, want the playlist opened from the old rows", child)
	}
	loadsBefore := len(recorded[MusicLoad](r))

	m.Key("esc", "")
	loads := recorded[MusicLoad](r)
	if len(loads) != loadsBefore+1 {
		t.Fatalf("back sent %d loads, want one fresh search: %+v", len(loads)-loadsBefore, loads)
	}
	restart := loads[len(loads)-1]
	if restart.Parent != nil || restart.Query != "utopia" || restart.Gen <= child.Gen {
		t.Fatalf("restore = %+v, want a new utopia search load", restart)
	}
	if m.mu.list.query != "utopia" || !m.mu.tabs[MusicSearch].loading {
		t.Fatalf("query=%q loading=%v after restore, want a pending utopia search", m.mu.list.query, m.mu.tabs[MusicSearch].loading)
	}
	if l, ok := m.mlSelected(); !ok || l.it.ID != "pl.prefix" {
		t.Fatalf("selection = %+v, want the row kept from before the child", l)
	}

	m.MusicRows(child.Gen, []MusicItem{mlShelfRow("s.late", MusicSong, "Late child track", "", 0, 0)}, "")
	m.MusicRows(search.Gen, []MusicItem{mlShelfRow("stale.search", MusicAlbum, "Stale search answer", "", 0, 1)}, "")
	frame := stripANSI(m.View())
	if strings.Contains(frame, "Late child track") || strings.Contains(frame, "Stale search answer") {
		t.Fatalf("a stale answer replaced the restored search:\n%s", frame)
	}
	m.MusicRows(restart.Gen, []MusicItem{mlShelfRow("1699712635", MusicAlbum, "UTOPIA", "2023", 0, 19)}, "")
	if m.mu.tabs[MusicSearch].loading {
		t.Fatal("the restored search is still loading after its answer")
	}
	if l, ok := m.mlSelected(); !ok || l.it.ID != "1699712635" {
		t.Fatalf("selection = %+v, want the UTOPIA answer row", l)
	}
	frame = stripANSI(m.View())
	if !strings.Contains(frame, "UTOPIA") {
		t.Fatalf("the restored search answer is not visible:\n%s", frame)
	}
}

// R2: a failed refresh keeps the old shelves and the highlight, but the error
// and its retry hint stay visible while that artist is on screen. The narrow
// frame scrolls to a late shelf so a scrolled-away or index-shifting error fails.
func TestArtistRefreshErrorKeepsShelves(t *testing.T) {
	m, r := mlArtistSearch(t)
	mlEnterArtist(t, m, r, mlArtistRows())
	m.SetSize(100, 30)
	mlSelectArtistRow(t, m, ArtistAlbums, "1699712635")
	beforeIndex := m.mu.list.sel
	before := m.mlLines()[beforeIndex]
	if before.it.ID != "1699712635" || before.it.Shelf != ArtistAlbums {
		t.Fatalf("line = %+v, want the Albums UTOPIA row", before)
	}
	runMenuKind(t, m, mlMenuRefresh)
	retry := mlLastLoad(t, r)
	if retry.Parent == nil || retry.Parent.Kind != MusicArtist || retry.Parent.ID != "549236696" {
		t.Fatalf("retry = %+v, want the artist reload", retry)
	}
	m.MusicRows(retry.Gen, nil, "Apple Music: unavailable")
	frame := stripANSI(m.View())
	for _, want := range []string{"Apple Music: unavailable", "enter", "альбомы", "UTOPIA"} {
		if !strings.Contains(frame, want) {
			t.Errorf("the failed refresh view loses %q:\n%s", want, frame)
		}
	}
	if got := len(m.mu.coll.items); got != len(mlArtistRows()) {
		t.Fatalf("the failed refresh kept %d shelf rows, want %d", got, len(mlArtistRows()))
	}
	afterIndex := m.mu.list.sel
	afterLines := m.mlLines()
	if afterIndex != beforeIndex || afterLines[afterIndex].it.ID != before.it.ID || afterLines[afterIndex].it.Shelf != ArtistAlbums {
		t.Fatalf("selection moved from %+v to %+v at %d", before, afterLines[afterIndex], afterIndex)
	}
	if marked := mlMarked(m); !strings.Contains(marked, "UTOPIA") {
		t.Errorf("the highlight is not on the kept Albums shelf: %q", marked)
	}

	m.MusicRows(mlLastLoad(t, r).Gen, mlArtistRows(), "")
	if frame = stripANSI(m.View()); strings.Contains(frame, "Apple Music: unavailable") {
		t.Errorf("a successful reload kept the old error:\n%s", frame)
	}
	if after := m.mu.list.sel; after != beforeIndex {
		t.Errorf("a successful reload moved the selection to %d, want %d", after, beforeIndex)
	}
}

// R3: a late update of an unrelated library tab must not reselect the same
// catalog ID on another artist shelf.
func TestArtistLateLibraryUpdateKeepsShelf(t *testing.T) {
	m, r := paletteRU(t, 160, 45)
	m.JumpPlay(threeTracks(), 0, 0)
	m.Key("m", "m")
	steps(m, 0.2)
	m.Key("enter", "")
	fav := mlLastLoad(t, r)
	m.MusicRows(fav.Gen, []MusicItem{mlShelfRow("s1", MusicSong, "One", "", 0, 0)}, "")
	mlType(m, "travis scott")
	steps(m, 0.4)
	m.MusicRows(mlLastLoad(t, r).Gen, mlArtistSearchRows(), "")
	mlEnterArtist(t, m, r, mlArtistRows())
	mlSelectArtistRow(t, m, ArtistAlbums, "1699712635")
	before, ok := m.mlSelected()
	if !ok || before.it.Shelf != ArtistAlbums {
		t.Fatalf("selection = %+v, want the UTOPIA album shelf", before)
	}

	m.MusicUpdate(MusicFavorites, "", []MusicItem{mlShelfRow("s2", MusicSong, "Two", "", 0, 0)})
	after, ok := m.mlSelected()
	if !ok || after.it.ID != before.it.ID || after.it.Shelf != ArtistAlbums {
		t.Fatalf("selection = %+v, want %+v", after, before)
	}
	frame := stripANSI(m.View())
	if !strings.Contains(frame, "альбомы") || !strings.Contains(frame, "UTOPIA") {
		t.Fatalf("the artist shelf is not visible after the update:\n%s", frame)
	}
	if marked := mlMarked(m); !strings.Contains(marked, "UTOPIA") {
		t.Errorf("the highlight jumped off UTOPIA: %q", marked)
	}
}

// R4: a Top Songs row on the artist level takes an artwork cell, not a number
// counted over all shelves, while a real tracklist keeps its ordinal numbers.
func TestArtistTopSongsUseArtwork(t *testing.T) {
	m, r := mlArtistSearch(t)
	mlEnterArtist(t, m, r, mlArtistRows())
	mlSelectArtistRow(t, m, ArtistTopSongs, "1150135924")
	mlSolidCover(t, m, "1150135924", 255, 0, 255)
	line, ok := m.mlSelected()
	if !ok || line.it.ID != "1150135924" {
		t.Fatalf("selection = %+v, want goosebumps", line)
	}
	if m.mlNumbered(line) {
		t.Fatal("a Top Songs row is numbered over the whole artist detail")
	}
	steps(m, 0.8) // let the row cascade finish before reading its artwork pixels
	f := m.render()
	artX, y := -1, -1
	for yy := m.h - 1; yy >= 0; yy-- {
		row := []rune(rowText(f, yy, 0, m.w))
		if !strings.Contains(string(row), "goosebumps") {
			continue
		}
		for i, ch := range row {
			if ch == '▀' {
				artX, y = i, yy
				break
			}
		}
		if y >= 0 {
			break
		}
	}
	if y < 0 {
		t.Fatal("goosebumps is not visible in the artist frame")
	}
	art := 0
	for px := artX; px < artX+4; px++ {
		for py := y * 2; py < y*2+4; py++ {
			c := f.pixelAt(px, py)
			if c.r > 0.8 && c.b > 0.8 && c.g < 0.2 {
				art++
			}
		}
	}
	if art == 0 {
		t.Fatalf("goosebumps has no artwork where its number used to be (row %d)", y)
	}
	for l := range strings.SplitSeq(stripANSI(m.View()), "\n") {
		if strings.Contains(l, "goosebumps") && strings.Contains(l, "10 goosebumps") {
			t.Fatalf("goosebumps kept its bogus rank: %q", l)
		}
	}

	mlSelectArtistRow(t, m, ArtistAlbums, "1699712635")
	m.Key("ctrl+k", "")
	m.Key("enter", "")
	child := mlLastLoad(t, r)
	m.MusicRows(child.Gen, []MusicItem{mlShelfRow("s.hyaena", MusicSong, "HYAENA", "UTOPIA", 0, 0)}, "")
	track, ok := m.mlSelected()
	if !ok || !m.mlNumbered(track) {
		t.Fatalf("track line = %+v, want a numbered child track", track)
	}
	if frame := stripANSI(m.View()); !strings.Contains(frame, "01 HYAENA") {
		t.Fatalf("the album track lost its number:\n%s", frame)
	}
}
