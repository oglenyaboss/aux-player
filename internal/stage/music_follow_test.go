package stage

import (
	"strings"
	"testing"
)

// followMenuIdx is where the actions menu keeps the follow switch.
func followMenuIdx(t *testing.T, m *Model) int {
	t.Helper()
	for i, it := range m.mlMenuItems() {
		if it.kind == mlMenuFollow {
			return i
		}
	}
	t.Fatal("the menu has no follow entry")
	return -1
}

func toggleFollowMenu(t *testing.T, m *Model) {
	t.Helper()
	m.Key("ctrl+k", "")
	for range followMenuIdx(t, m) {
		m.Key("down", "")
	}
	m.Key("enter", "")
}

func closePalette(m *Model) {
	for m.MusicOpen() {
		m.Key("esc", "")
	}
}

// The switch starts off, the menu entry flips it, and it outlives closing the screen.
func TestMusicFollowToggle(t *testing.T) {
	m, r := paletteSetup(t, 160, 45, musicStylePalette)
	if m.Following() {
		t.Fatal("the switch is on at launch")
	}
	refreshSongs(m, r, t, musicSong("a", "A", "Alpha", 100))
	toggleFollowMenu(t, m)
	if !m.Following() {
		t.Fatal("the menu entry did not turn the switch on")
	}
	closePalette(m)
	m.OpenMusic()
	mlOpenSection(t, m, MusicSongs)
	if !m.Following() {
		t.Fatal("the switch did not survive closing the screen")
	}
	toggleFollowMenu(t, m)
	if m.Following() {
		t.Fatal("the second menu run did not turn the switch off")
	}
	got := recorded[MusicFollow](r)
	if len(got) != 2 || !got[0].On || got[1].On {
		t.Fatalf("MusicFollow = %+v, want on then off", got)
	}
}

// The menu names the switch with its state on a playable row, and no bar
// caption names a key for it.
func TestMusicFollowInBar(t *testing.T) {
	m, r := paletteSetup(t, 160, 45, musicStylePalette)
	refreshSongs(m, r, t, musicSong("a", "A", "Alpha", 100))
	if txt := m.renderText(); !strings.Contains(txt, "ctrl+n") {
		t.Fatalf("the bar does not name ctrl+n for play next:\n%s", txt)
	}
	m.Key("ctrl+n", "")
	if got := recorded[MusicNext](r); len(got) != 1 || got[0].Item.ID != "a" {
		t.Fatalf("ctrl+n sent %+v, want MusicNext for the song", r.acts)
	}
	if got := recorded[MusicFollow](r); len(got) != 0 || m.Following() {
		t.Fatalf("ctrl+n touched the follow switch: %+v following=%v", got, m.Following())
	}
	m.Key("ctrl+k", "")
	if txt := m.renderText(); !strings.Contains(txt, "agent continues: off") {
		t.Fatalf("the menu does not offer the switch off:\n%s", txt)
	}
	m.Key("esc", "")
	toggleFollowMenu(t, m)
	m.Key("ctrl+k", "")
	if txt := m.renderText(); !strings.Contains(txt, "agent continues: on") {
		t.Fatalf("the menu does not show the switch on:\n%s", txt)
	}
}

// The actions menu of a collection carries the switch too.
func TestMusicFollowMenu(t *testing.T) {
	m, r := paletteSetup(t, 160, 45, musicStylePalette)
	m.OpenMusic()
	mlOpenSection(t, m, MusicAlbums)
	m.MusicRows(mlLastLoad(t, r).Gen, []MusicItem{musicAlbum("l.1", "A", "Album", 2)}, "")
	m.Key("ctrl+k", "")
	items := m.mlMenuItems()
	if len(items) < 2 || items[len(items)-1].kind != mlMenuSettings {
		t.Fatalf("menu = %+v, want the settings last", items)
	}
	fidx := -1
	for i, it := range items {
		if it.kind == mlMenuFollow {
			fidx = i
			if !strings.Contains(it.label, "agent continues: off") {
				t.Fatalf("menu = %+v, want the switch off", items)
			}
		}
	}
	if fidx < 0 {
		t.Fatalf("menu = %+v, want the switch carried", items)
	}
	for range fidx {
		m.Key("down", "")
	}
	m.Key("enter", "")
	if !m.Following() {
		t.Fatal("the menu entry did not turn the switch on")
	}
}

// Without an agent the switch stays off and the agent step of the onboarding opens.
func TestMusicFollowNoAgent(t *testing.T) {
	m, r := paletteSetup(t, 160, 45, musicStylePalette)
	m.o.NoAgent = true
	refreshSongs(m, r, t, musicSong("a", "A", "Alpha", 100))
	toggleFollowMenu(t, m)
	if m.Following() {
		t.Fatal("the switch turned on without an agent")
	}
	if m.ph != PhOnboard {
		t.Fatalf("phase = %v, want the onboarding", m.ph)
	}
	if got := recorded[MusicFollow](r); len(got) != 0 {
		t.Fatalf("MusicFollow = %+v, want none", got)
	}
}
