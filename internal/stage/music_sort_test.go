package stage

import (
	"strings"
	"testing"
)

// sortSongs is the host's rows in fetch order: the library comes back newest
// first, which is the fresh sort.
func sortSongs() []MusicItem {
	rows := []MusicItem{
		musicSong("s1", "Beta", "Two", 200),
		musicSong("s2", "Alpha", "one", 201),
		musicSong("s3", "Celine", "Three", 202),
		musicSong("s4", "Alpha", "Two Half", 203),
	}
	rows[2].Fav = true
	return rows
}

func sortTitles(m *Model) []string {
	out := []string{}
	for _, it := range m.mlState().items {
		out = append(out, it.Title)
	}
	return out
}

// cycleSortMenu runs the sort entry of the actions menu once.
func cycleSortMenu(t *testing.T, m *Model) {
	t.Helper()
	m.Key("ctrl+k", "")
	idx := -1
	for i, it := range m.mlMenuItems() {
		if it.kind == mlMenuSort {
			idx = i
		}
	}
	if idx < 0 {
		t.Fatal("the menu has no sort entry")
	}
	for range idx {
		m.Key("down", "")
	}
	m.Key("enter", "")
}

// cycleSortList runs the sort entry of the action list (the full look) once.
func cycleSortList(t *testing.T, m *Model) {
	t.Helper()
	m.Key("ctrl+k", "")
	idx := -1
	for i, e := range m.frameEntries() {
		if e.kind == "sort" {
			idx = i
		}
	}
	if idx < 0 {
		t.Fatal("the action list has no sort entry")
	}
	for range idx {
		m.Key("down", "")
	}
	m.Key("enter", "")
}

func wantTitles(t *testing.T, m *Model, want ...string) {
	t.Helper()
	got := sortTitles(m)
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("rows = %v, want %v", got, want)
	}
}

// B1: the menu sort entry cycles the song tab's sort: fresh (the host's order), title, artist,
// favorites first, and the crumb names the mode.
func TestMusicSortCycle(t *testing.T) {
	m, r := paletteSetup(t, 160, 45, "palette")
	m.JumpPlay(threeTracks(), 0, 0)
	m.Key("m", "m")
	steps(m, 0.2)
	for range 3 {
		m.Key("down", "")
	}
	m.Key("enter", "")
	m.MusicRows(mlLastLoad(t, r).Gen, sortSongs(), "")
	wantTitles(t, m, "Two", "one", "Three", "Two Half")
	if got := m.mlCrumb(); got != "songs · recent" {
		t.Fatalf("crumb = %q, want the fresh sort named", got)
	}
	cycleSortMenu(t, m)
	wantTitles(t, m, "one", "Three", "Two", "Two Half")
	if got := m.mlCrumb(); got != "songs · title" {
		t.Fatalf("crumb = %q, want the title sort named", got)
	}
	cycleSortMenu(t, m)
	wantTitles(t, m, "one", "Two Half", "Two", "Three")
	if got := m.mlCrumb(); got != "songs · artist" {
		t.Fatalf("crumb = %q, want the artist sort named", got)
	}
	cycleSortMenu(t, m)
	wantTitles(t, m, "Three", "Two", "one", "Two Half")
	if got := m.mlCrumb(); got != "songs · favorites" {
		t.Fatalf("crumb = %q, want the favorites sort named", got)
	}
	cycleSortMenu(t, m)
	wantTitles(t, m, "Two", "one", "Three", "Two Half")
	if got := m.mlCrumb(); got != "songs · recent" {
		t.Fatalf("crumb = %q, want the cycle back to fresh", got)
	}
}

// B1: a grid tab keeps its own order; ctrl+s is settings there and the menu has no sort entry.
func TestMusicSortSkipsGridTabs(t *testing.T) {
	m, r := paletteSetup(t, 160, 45, "palette")
	m.JumpPlay(threeTracks(), 0, 0)
	m.Key("m", "m")
	steps(m, 0.2)
	m.Key("down", "")
	m.Key("down", "")
	m.Key("enter", "")
	rows := []MusicItem{musicAlbum("a1", "Beta", "Zeta", 2), musicAlbum("a2", "Alpha", "Able", 3)}
	m.MusicRows(mlLastLoad(t, r).Gen, rows, "")
	if got := m.mlCrumb(); got != "albums" {
		t.Fatalf("crumb = %q, want no sort named on a grid tab", got)
	}
	m.Key("ctrl+k", "")
	for _, it := range m.mlMenuItems() {
		if it.kind == mlMenuSort {
			t.Fatal("the menu offers sort on a grid tab")
		}
	}
	m.Key("esc", "")
	if len(m.mlState().items) != 2 || m.mlState().items[0].Title != "Zeta" {
		t.Fatalf("rows = %v, want the host's order untouched", m.mlState().items)
	}
	m.Key("ctrl+s", "")
	if len(recorded[Settings](r)) != 1 {
		t.Fatalf("ctrl+s on a grid tab: actions = %v, want Settings, not sort", r.acts)
	}
	if len(m.mlState().items) != 2 || m.mlState().items[0].Title != "Zeta" {
		t.Fatalf("rows after ctrl+s = %v, want the host's order untouched", m.mlState().items)
	}
}

// B1: turning the sort keeps the highlight on its row.
func TestMusicSortKeepsHighlight(t *testing.T) {
	m, r := paletteSetup(t, 160, 45, "palette")
	m.JumpPlay(threeTracks(), 0, 0)
	m.Key("m", "m")
	steps(m, 0.2)
	for range 3 {
		m.Key("down", "")
	}
	m.Key("enter", "")
	m.MusicRows(mlLastLoad(t, r).Gen, sortSongs(), "")
	m.Key("down", "")
	if got := mlMarked(m); !strings.Contains(got, "one") {
		t.Fatalf("highlight = %q, want the second row", got)
	}
	cycleSortMenu(t, m)
	if got := mlMarked(m); !strings.Contains(got, "one") {
		t.Fatalf("highlight = %q, want the same row after the sort", got)
	}
}

// B1: refreshed rows land in the host's order but the tab stays in the picked
// sort, and fresh still shows the host's order.
func TestMusicUpdateKeepsSort(t *testing.T) {
	m, r := paletteSetup(t, 160, 45, "palette")
	m.JumpPlay(threeTracks(), 0, 0)
	m.Key("m", "m")
	steps(m, 0.2)
	for range 3 {
		m.Key("down", "")
	}
	m.Key("enter", "")
	m.MusicRows(mlLastLoad(t, r).Gen, sortSongs(), "")
	cycleSortMenu(t, m)
	m.MusicUpdate(MusicSongs, "", []MusicItem{
		musicSong("s9", "Zeta", "Wan", 100),
		musicSong("s1", "Beta", "Two", 200),
	})
	wantTitles(t, m, "Two", "Wan")
	cycleSortMenu(t, m)
	cycleSortMenu(t, m)
	cycleSortMenu(t, m)
	wantTitles(t, m, "Wan", "Two")
}

// B1: the full look sorts from the action list and names the mode on its tab.
func TestMusicSortFullStyle(t *testing.T) {
	m, r := musicSetup(t, 110, 32)
	m.JumpPlay(threeTracks(), 0, 0)
	m.Key("m", "m")
	for range 3 {
		m.Key("right", "")
	}
	m.MusicRows(mlLastLoad(t, r).Gen, sortSongs(), "")
	m.Key("down", "")
	if got := musicSelected(m); !strings.Contains(got, "one") {
		t.Fatalf("selection = %q, want the second row before the sort", got)
	}
	cycleSortList(t, m)
	var got []string
	for _, it := range m.musicViewState().items {
		got = append(got, it.Title)
	}
	if strings.Join(got, "|") != "one|Three|Two|Two Half" {
		t.Fatalf("rows = %v, want the title sort", got)
	}
	if sel := musicSelected(m); !strings.Contains(sel, "one") {
		t.Fatalf("selection = %q, want the same row after the sort", sel)
	}
	frame := stripANSI(m.View())
	if !strings.Contains(frame, "songs · title") {
		t.Errorf("the tab does not name the sort:\n%s", frame)
	}
}
