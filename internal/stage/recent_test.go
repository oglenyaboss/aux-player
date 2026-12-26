package stage

import (
	"strings"
	"testing"
)

func recentTrack(id, artist, title string) Track {
	return Track{ID: id, Artist: artist, Title: title}
}

func TestSaveTrackPlaying(t *testing.T) {
	r := &recorder{}
	m := New(Options{OnAction: r.on})
	m.SetSize(110, 32)
	m.JumpPlay(threeTracks(), 0, 0)
	m.Key("l", "l")
	m.Key("f", "f")
	saves := recorded[SaveTrack](r)
	if len(saves) != 2 {
		t.Fatalf("save actions = %v, want two", r.acts)
	}
	if saves[0].ID != "" || saves[0].Favorites {
		t.Errorf("l = %+v, want the playing track for the library", saves[0])
	}
	if saves[1].ID != "" || !saves[1].Favorites {
		t.Errorf("f = %+v, want the playing track for Favorites", saves[1])
	}
}

func TestSaveTrackTypingWins(t *testing.T) {
	r := &recorder{}
	m := New(Options{OnAction: r.on})
	m.SetSize(110, 32)
	m.JumpPlay(threeTracks(), 0, 0)
	m.Key("/", "/")
	m.Key("l", "l")
	if saves := recorded[SaveTrack](r); len(saves) != 0 {
		t.Fatalf("typing l sent %v, want no save", saves)
	}
	if got := m.mu.list.query; got != "l" {
		t.Fatalf("query = %q, want l typed into the agent palette", got)
	}
}

// The recent tracks are rows of the Music root now; h opens nothing.
func TestRecentInMusicRoot(t *testing.T) {
	t.Cleanup(func() { SetLang("ru") })
	SetLang("en")
	r := &recorder{}
	m := New(Options{OnAction: r.on})
	m.SetSize(160, 45)
	m.JumpPlay(threeTracks(), 0, 0)
	steps(m, 0.2)
	m.SetRecent([]Track{recentTrack("a", "A", "One"), recentTrack("b", "B", "Two")})
	m.Key("h", "h")
	if m.MusicOpen() || m.help {
		t.Fatal("h opened something; the recent list lives in Music now")
	}
	m.Key("m", "m")
	steps(m, 0.3)
	frame := stripANSI(m.View())
	if !strings.Contains(frame, "recent") {
		t.Fatalf("the Music root does not offer the recent tracks:\n%s", frame)
	}
	m.Key("l", "l")
	if saves := recorded[SaveTrack](r); len(saves) != 0 {
		t.Fatalf("l in the palette query typed or saved: %v, want no SaveTrack", saves)
	}
}

func TestRecentSelectionClamps(t *testing.T) {
	r := &recorder{}
	m := New(Options{OnAction: r.on})
	m.SetSize(160, 45)
	m.JumpPlay(threeTracks(), 0, 0)
	steps(m, 0.2)
	m.SetRecent([]Track{recentTrack("a", "A", "One"), recentTrack("b", "B", "Two")})
	m.Key("m", "m")
	steps(m, 0.3)
	first, ok := m.mlSelected()
	if !ok || first.kind != mlEntry {
		t.Fatalf("first selected row = %+v, want a root entry", first)
	}
	m.Key("up", "")
	if l, _ := m.mlSelected(); l.sec != first.sec {
		t.Fatalf("up from the first row selected %v, want it kept at %v", l.sec, first.sec)
	}
	for range 10 {
		m.Key("down", "")
	}
	if l, ok := m.mlSelected(); !ok || l.it.Title != "Two" {
		t.Fatalf("down past the last row selected %+v, want the last recent row kept", l)
	}
}

func TestRecentLongTitleBounded(t *testing.T) {
	m, _ := frameKeysPlayer(t, false)
	m.SetRecent([]Track{{ID: "long", Artist: "Artist", Title: strings.Repeat("X", 200)}})
	m.Key("m", "m")
	steps(m, 0.3)
	for i, line := range strings.Split(stripANSI(m.View()), "\n") {
		if n := len([]rune(line)); n > 120 {
			t.Errorf("line %d is %d cells wide, want at most 120", i, n)
		}
	}
}

func toastCount(m *Model, text string) int {
	n := 0
	for _, t := range m.toasts {
		if t.text == text {
			n++
		}
	}
	return n
}

// F3/R1: a host line said outside the player waits for the next play and is not repeated.
func TestToastHeldUntilPlay(t *testing.T) {
	m := New(Options{})
	m.SetSize(110, 32)
	m.Toast("held line")
	if n := toastCount(m, "held line"); n != 0 {
		t.Fatalf("toasts before the player = %d, want none", n)
	}
	m.JumpPlay(threeTracks(), 0, 0)
	if n := toastCount(m, "held line"); n != 1 {
		t.Fatalf("toasts in the player = %d, want one", n)
	}
	m.JumpPlay(threeTracks(), 1, 0)
	if n := toastCount(m, "held line"); n != 1 {
		t.Fatalf("re-entering the player repeated the line: %d toasts", n)
	}
	steps(m, 6)
	m.JumpPlay(threeTracks(), 2, 0)
	if n := toastCount(m, "held line"); n != 0 {
		t.Fatalf("an old line came back after it timed out: %d toasts", n)
	}
}

// F3/R1: a line said after a reset is not lost with it. (r in the player
// opens the agent palette now, so the reset itself is driven directly.)
func TestToastHeldAcrossReset(t *testing.T) {
	m := New(Options{})
	m.SetSize(110, 32)
	m.JumpPlay(threeTracks(), 0, 0)
	m.reset()
	m.Toast("after reset")
	if n := toastCount(m, "after reset"); n != 0 {
		t.Fatalf("toasts outside the player = %d, want none", n)
	}
	m.JumpPlay(threeTracks(), 0, 0)
	if n := toastCount(m, "after reset"); n != 1 {
		t.Fatalf("toasts in the player = %d, want one", n)
	}
}
