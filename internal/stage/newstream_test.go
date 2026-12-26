package stage

import (
	"strings"
	"testing"
)

func newStreamLangEN(t *testing.T) {
	t.Helper()
	t.Cleanup(func() { SetLang("ru") })
	SetLang("en")
}

func typeTextGT(m *Model, s string) {
	for _, r := range s {
		m.Key(string(r), string(r))
	}
}

func TestNewStreamRKeyOpensPaletteAndEscReturns(t *testing.T) {
	newStreamLangEN(t)
	m, r := frameKeysPlayer(t, false)
	before := m.Ahead()
	m.Key("down", "")
	m.Key("r", "r")
	if !m.MusicOpen() || m.mu.mode != mlModeAgent {
		t.Fatalf("r: music open=%v mode=%d, want agent palette", m.MusicOpen(), m.mu.mode)
	}
	if m.Phase() != PhPlay {
		t.Fatalf("r: phase=%v, want PhPlay", m.Phase())
	}
	if len(recorded[Restart](r)) != 0 {
		t.Fatalf("r sent Restart: %v", r.acts)
	}
	m.Key("esc", "")
	if m.MusicOpen() {
		t.Fatal("esc did not close the palette")
	}
	if m.Phase() != PhPlay {
		t.Fatalf("esc: phase=%v, want PhPlay", m.Phase())
	}
	if got := m.Ahead(); len(got) != len(before) {
		t.Fatalf("esc: queue changed to %v, want %v", got, before)
	}
}

func TestNewStreamPaletteRowsAndDefaults(t *testing.T) {
	newStreamLangEN(t)
	for _, tc := range []struct {
		key  string
		want mlKind
	}{
		{"/", mlQuery},
		{"r", mlFresh},
	} {
		m, r := frameKeysPlayer(t, false)
		m.Key(tc.key, tc.key)
		typeTextGT(m, "darker")
		steps(m, 0.5)
		frame := stripANSI(m.View())
		if !strings.Contains(frame, "steer this stream") {
			t.Fatalf("%s: frame lacks the steer row:\n%s", tc.key, frame)
		}
		if !strings.Contains(frame, "new stream") {
			t.Fatalf("%s: frame lacks the new stream row:\n%s", tc.key, frame)
		}
		l, ok := m.mlSelected()
		if !ok || l.kind != tc.want {
			t.Fatalf("%s: selected = %+v, want kind %d preselected", tc.key, l, tc.want)
		}
		m.Key("enter", "")
		if tc.want == mlQuery {
			if got := recorded[Say](r); len(got) != 1 || got[0].Text != "darker" {
				t.Fatalf("%s: want one Say darker, got %v", tc.key, r.acts)
			}
		} else {
			if got := recorded[NewStream](r); len(got) != 1 || got[0].Text != "darker" {
				t.Fatalf("%s: want one NewStream darker, got %v", tc.key, r.acts)
			}
		}
	}
}

func TestNewStreamGatheringLineAndStopEntry(t *testing.T) {
	newStreamLangEN(t)
	m, r := frameKeysPlayer(t, false)
	m.NextGatheringFresh("darker")
	if s, ok := m.nextLineText(); !ok || !strings.Contains(s, "gathering a new stream") {
		t.Fatalf("next line = %q,%v, want the gathering line", s, ok)
	}
	entries := m.frameEntries()
	idx := -1
	for i, e := range entries {
		if e.kind == "stopGather" {
			idx = i
		}
	}
	if idx < 0 {
		t.Fatalf("no stop-gathering entry in %v", entries)
	}
	m.Key("ctrl+k", "")
	if !m.help {
		t.Fatal("ctrl+k did not open the action list")
	}
	for range idx {
		m.Key("down", "")
	}
	m.Key("enter", "")
	if len(recorded[StopGathering](r)) != 1 {
		t.Fatalf("stop entry actions = %v, want one StopGathering", r.acts)
	}
}

func TestNewStreamEscOpensPlayerOnPlayedPortion(t *testing.T) {
	newStreamLangEN(t)
	r := &recorder{}
	m := New(Options{OnAction: r.on})
	m.SetSize(110, 32)
	toScan(t, m)
	m.Candidate(threeTracks()[0], true, "")
	m.SetPortion([]Track{threeTracks()[0]})
	m.SetPortionPlayed()
	before := len(recorded[Restart](r))
	m.Key("esc", "")
	if m.Phase() != PhPlay {
		t.Fatalf("esc with a played pick: phase=%v, want PhPlay", m.Phase())
	}
	if len(recorded[Restart](r)) != before {
		t.Fatalf("esc with a played pick sent Restart: %v", r.acts)
	}

	r2 := &recorder{}
	m2 := New(Options{OnAction: r2.on})
	m2.SetSize(110, 32)
	toScan(t, m2)
	m2.Candidate(threeTracks()[0], true, "")
	m2.Key("esc", "")
	if m2.Phase() != PhIntro {
		t.Fatalf("esc without a played pick: phase=%v, want PhIntro", m2.Phase())
	}
}

func TestNewStreamFIFORScanKeepsGathering(t *testing.T) {
	newStreamLangEN(t)
	r := &recorder{}
	m := New(Options{OnAction: r.on})
	m.SetSize(110, 32)
	toScan(t, m)
	m.Candidate(threeTracks()[0], true, "")
	m.SetPortion([]Track{threeTracks()[0]})
	m.SetPortionPlayed()
	before := len(recorded[Restart](r))
	for _, e := range m.frameEntries() {
		if e.key == "r" {
			t.Fatalf("scan action list still offers r: %v", m.frameEntries())
		}
		if e.key == "esc" && e.label != "return to player" {
			t.Fatalf("esc label=%q, want return to player while a pick is played", e.label)
		}
	}
	m.Key("r", "r")
	if m.Phase() != PhScan {
		t.Fatalf("r in scan: phase=%v, want PhScan (still gathering)", m.Phase())
	}
	if len(recorded[Restart](r)) != before {
		t.Fatalf("r in scan sent Restart: %v", r.acts)
	}
	if len(m.PortionTracks()) == 0 {
		t.Fatal("r in scan reset the portion")
	}
}

func TestNewStreamFIFOPlaylistDoneRStillRestarts(t *testing.T) {
	newStreamLangEN(t)
	r := &recorder{}
	m := New(Options{Slots: 5, OnAction: r.on})
	m.SetSize(110, 32)
	playlistDone(t, m, 12)
	found := false
	for _, e := range m.frameEntries() {
		if e.key == "r" && e.label == "start over" {
			found = true
		}
	}
	if !found {
		t.Fatalf("playlist done action list lacks the r start-over entry: %v", m.frameEntries())
	}
	m.Key("r", "")
	if len(recorded[Restart](r)) != 1 {
		t.Fatalf("r on playlist done sent %d Restarts, want 1", len(recorded[Restart](r)))
	}
}

func TestNewStreamFIFOIntroTypingKeepsR(t *testing.T) {
	newStreamLangEN(t)
	m := New(Options{})
	m.SetSize(110, 32)
	m.Key("r", "r")
	if m.Phase() != PhIntro || m.Input() != "r" {
		t.Fatalf("intro r: phase=%v input=%q, want the letter typed", m.Phase(), m.Input())
	}
}

func TestNewStreamActionListEntryLabels(t *testing.T) {
	newStreamLangEN(t)
	m, _ := frameKeysPlayer(t, false)
	for _, e := range m.frameEntries() {
		if e.key == "r" && e.label == "new stream" {
			return
		}
	}
	t.Fatal("the player action list lacks the r new-stream entry")
}
