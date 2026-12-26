package stage

import (
	"fmt"
	"os"
	"strings"
	"testing"
)

func frameKeysPlayer(t *testing.T, selfPlay bool) (*Model, *recorder) {
	t.Helper()
	r := &recorder{}
	m := New(Options{OnAction: r.on, SelfPlay: selfPlay})
	m.SetSize(120, 40)
	m.JumpPlay(threeTracks(), 0, 0)
	m.Step(eventDT)
	return m, r
}

// R1: on the Russian layout the player keys act as the Latin keys on the same
// physical keys, and ctrl+с quits.
func TestFrameKeysRussianPlayer(t *testing.T) {
	m, _ := frameKeysPlayer(t, true)
	m.Key("т", "т")
	if got := m.Ahead(); len(got) != 1 {
		t.Fatalf("т: Ahead() = %v, want one track left after Next", got)
	}
	m.Key("з", "з")
	if got := m.Ahead(); len(got) != 2 {
		t.Fatalf("з: Ahead() = %v, want two tracks after Previous", got)
	}
	m.Key("ь", "ь")
	if !m.MusicOpen() {
		t.Fatal("ь in the player did not open Music (the m key)")
	}
	m.Key("esc", "")

	m.Key("е", "е")
	if !m.LyricsOpen() {
		t.Fatal("е in the player did not open lyrics (the t key)")
	}
	m.Key("е", "е")
	if m.LyricsOpen() {
		t.Fatal("е did not close lyrics again")
	}

	m, r := frameKeysPlayer(t, true)
	m.Key(".", ".")
	if !m.MusicOpen() || m.mu.mode != mlModeAgent {
		t.Fatal(". in the player did not open the agent palette (the / key)")
	}
	m.Key("esc", "")
	m.Key(",", ",")
	if !m.help {
		t.Fatal(", in the player did not open the key list (the ? key)")
	}
	m.Key("esc", "")
	m.Key("ctrl+с", "")
	if len(recorded[Quit](r)) != 1 {
		t.Fatalf("ctrl+с: actions = %v, want one Quit", r.acts)
	}
}

// R1: in a text field a plain Cyrillic letter is text, never a command.
func TestFrameKeysRussianTyping(t *testing.T) {
	m, r := frameKeysPlayer(t, true)
	m.Key("m", "m")
	if !m.MusicOpen() {
		t.Fatal("m did not open the palette")
	}
	before := len(m.Ahead())
	m.Key("т", "т")
	m.Key(".", ".")
	m.Key(",", ",")
	m.Key("к", "к")
	if got := m.mu.list.query; got != "т.,к" {
		t.Fatalf("palette query = %q, want т.,к typed as text, never a command", got)
	}
	if len(m.Ahead()) != before {
		t.Fatal("т in the palette moved the queue")
	}
	if len(recorded[Quit](r)) != 0 {
		t.Fatalf("typing sent %v", r.acts)
	}

	m2, _ := frameKeysPlayer(t, true)
	m2.reset()
	m2.Key("т", "т")
	if got := m2.Input(); got != "т" {
		t.Fatalf("intro input = %q, want т typed as text", got)
	}
}

// R2: space on a card is declined to the host (pause), the card stays unanswered.
func TestFrameKeysSpaceOnCard(t *testing.T) {
	r := &recorder{}
	m := New(Options{OnAction: r.on})
	askCard(t, m, []Question{trackQ(1)})
	steps(m, 1)
	if m.Key("space", " ") {
		t.Fatal("space on a card was taken by the stage, want it declined to the host")
	}
	steps(m, 1)
	if n := len(recorded[Answers](r)); n != 0 {
		t.Fatalf("space answered the card: %v", r.acts)
	}
	if m.answered {
		t.Fatal("space marked the card answered")
	}
}

// R3: esc removes one layer at a time: menu, then palette, then nothing.
func TestFrameKeysEscLayers(t *testing.T) {
	m, r := frameKeysPlayer(t, false)
	refreshSongs(m, r, t, musicSong("s1", "Alpha", "One", 200))
	m.Key("ctrl+k", "")
	if !m.mu.menu.open {
		t.Fatal("ctrl+k did not open the menu")
	}
	m.Key("esc", "")
	if m.mu.menu.open {
		t.Fatal("first esc did not close the menu")
	}
	if !m.MusicOpen() {
		t.Fatal("first esc closed the palette too")
	}
	m.Key("esc", "")
	if !m.MusicOpen() || !m.mu.list.root {
		t.Fatal("second esc did not pop the section level")
	}
	m.Key("esc", "")
	if m.MusicOpen() {
		t.Fatal("third esc did not close the palette")
	}
	if m.Phase() != PhPlay {
		t.Fatalf("phase = %v, want PhPlay", m.Phase())
	}
	want := []string{"Beta Two", "Gamma Three"}
	if got := m.Ahead(); !eqStrings(got, want) {
		t.Fatalf("Ahead() = %v, want the same queue %v", got, want)
	}
	m.Key("esc", "")
	if m.Phase() != PhPlay || len(recorded[Quit](r)) != 0 {
		t.Fatal("esc in the bare player did something")
	}
}

// R3: esc while a request from the intro is gathering cancels it back to the
// intro with the text kept.
func TestFrameKeysEscCancelsGathering(t *testing.T) {
	r := &recorder{}
	m := New(Options{OnAction: r.on})
	m.SetSize(110, 32)
	for _, ch := range "calm jazz" {
		m.Key(string(ch), string(ch))
	}
	m.Key("enter", "")
	m.Ask([]Question{{Title: "q", Options: []string{"a", "b"}}})
	if !runTo(m, PhAsk, 300) {
		t.Fatalf("phase %v, want PhAsk", m.Phase())
	}
	steps(m, 0.8)
	m.Key("enter", "")
	if !runTo(m, PhScan, 300) {
		t.Fatalf("phase %v, want PhScan", m.Phase())
	}
	n := len(recorded[Restart](r))
	m.Key("esc", "")
	if m.Phase() != PhIntro {
		t.Fatalf("phase = %v, want PhIntro after esc in the scan", m.Phase())
	}
	if got := m.Input(); got != "calm jazz" {
		t.Fatalf("intro input = %q, want the kept text «calm jazz»", got)
	}
	if len(recorded[Restart](r)) != n+1 {
		t.Fatalf("esc did not cancel the turn: %v", r.acts)
	}
}

// R4: ? opens the action list, down+enter runs the next entry, and an entry's
// own key runs it from the list too.
func TestFrameKeysActionListPlayer(t *testing.T) {
	m, _ := frameKeysPlayer(t, true)
	m.Key("?", "?")
	if !m.help {
		t.Fatal("? did not open the action list")
	}
	m.Key("down", "")
	m.Key("enter", "")
	if m.help {
		t.Fatal("enter did not close the action list")
	}
	if got := m.Ahead(); len(got) != 1 {
		t.Fatalf("the next entry: Ahead() = %v, want Next run once", got)
	}
	m.Key("?", "?")
	m.Key("p", "p")
	if got := m.Ahead(); len(got) != 2 {
		t.Fatalf("own key p from the list: Ahead() = %v, want Previous run once", got)
	}
	m.Key("?", "?")
	m.Key("j", "j")
	if m.helpSel != 1 {
		t.Fatalf("j in the list: sel = %d, want 1", m.helpSel)
	}
	m.Key("k", "k")
	if m.helpSel != 0 {
		t.Fatalf("k in the list: sel = %d, want 0", m.helpSel)
	}
	m.Key("esc", "")
	if m.help {
		t.Fatal("esc did not close the action list")
	}
}

// R5: q in the player needs a second press within two seconds.
func TestFrameKeysDoubleQuit(t *testing.T) {
	t.Cleanup(func() { SetLang("ru") })
	SetLang("en")
	m, r := frameKeysPlayer(t, false)
	m.Key("q", "q")
	if len(recorded[Quit](r)) != 0 {
		t.Fatalf("first q quit: %v", r.acts)
	}
	steps(m, 0.8)
	if frame := stripANSI(m.View()); !strings.Contains(frame, "q again to quit") {
		t.Fatalf("frame after first q lacks the hint:\n%s", frame)
	}
	m.Key("q", "q")
	if len(recorded[Quit](r)) != 1 {
		t.Fatalf("second q within 2 s: actions = %v, want one Quit", r.acts)
	}

	m2, r2 := frameKeysPlayer(t, false)
	m2.Key("q", "q")
	steps(m2, 3)
	m2.Key("q", "q")
	if len(recorded[Quit](r2)) != 0 {
		t.Fatalf("q after 3 s quit: %v", r2.acts)
	}
}

// R6: tab on the intro opens Music; ctrl+s sends Settings on the intro and in
// the player.
func TestFrameKeysIntroTabAndCtrlS(t *testing.T) {
	r := &recorder{}
	m := New(Options{OnAction: r.on})
	m.SetSize(110, 32)
	m.Key("tab", "")
	if !m.MusicOpen() {
		t.Fatal("tab on the intro did not open Music")
	}
	m.Key("esc", "")
	m.Key("ctrl+s", "")
	if len(recorded[Settings](r)) != 1 {
		t.Fatalf("ctrl+s on the intro: actions = %v, want one Settings", r.acts)
	}

	m2, r2 := frameKeysPlayer(t, false)
	m2.Key("ctrl+s", "")
	if len(recorded[Settings](r2)) != 1 {
		t.Fatalf("ctrl+s in the player: actions = %v, want one Settings", r2.acts)
	}
	if len(recorded[Settings](r)) != 1 {
		t.Fatal("ctrl+s on the intro was sent twice")
	}
}

// R7: ctrl+f / ctrl+l save the selected track, ctrl+e queues it last, ctrl+s
// is settings (sort unchanged), and the menu carries follow, sort and refresh.
func TestFrameKeysPaletteSaveKeys(t *testing.T) {
	m, r := paletteSetup(t, 160, 45, "palette")
	refreshSongs(m, r, t, musicSong("s1", "Alpha", "One", 200), musicSong("s2", "Beta", "Two", 200))
	crumb := m.mlCrumb()
	m.Key("ctrl+f", "")
	saves := recorded[MusicSave](r)
	if len(saves) != 1 || saves[0].Item.ID != "s1" || !saves[0].Favorites {
		t.Fatalf("ctrl+f: saves = %+v, want MusicSave{s1, favorites}", r.acts)
	}
	m.Key("ctrl+l", "")
	saves = recorded[MusicSave](r)
	if len(saves) != 2 || saves[1].Item.ID != "s1" || saves[1].Favorites {
		t.Fatalf("ctrl+l: saves = %+v, want MusicSave{s1, library}", r.acts)
	}
	m.Key("ctrl+e", "")
	if apps := recorded[MusicAppend](r); len(apps) != 1 || apps[0].Item.ID != "s1" {
		t.Fatalf("ctrl+e: appends = %+v, want MusicAppend{s1}", r.acts)
	}
	m.Key("ctrl+n", "")
	if f := recorded[MusicFollow](r); len(f) != 0 {
		t.Fatalf("ctrl+n still toggles follow: %v", f)
	}
	m.Key("ctrl+r", "")
	if refs := recorded[MusicRefresh](r); len(refs) != 0 {
		t.Fatalf("ctrl+r still refreshes directly: %v", refs)
	}
	// The menu carries agent-continues, sort and refresh.
	m.Key("ctrl+k", "")
	if !m.mu.menu.open {
		t.Fatal("ctrl+k did not open the palette menu")
	}
	var kinds []mlMenuKind
	for _, it := range m.mlMenuItems() {
		kinds = append(kinds, it.kind)
	}
	for _, want := range []mlMenuKind{mlMenuFollow, mlMenuSort, mlMenuRefresh} {
		found := false
		for _, k := range kinds {
			if k == want {
				found = true
			}
		}
		if !found {
			t.Fatalf("menu kinds = %v, want one %v", kinds, want)
		}
	}
	m.Key("esc", "")

	m.Key("ctrl+s", "")
	if len(recorded[Settings](r)) != 1 {
		t.Fatalf("ctrl+s in the palette: actions = %v, want one Settings", r.acts)
	}
	if got := m.mlCrumb(); got != crumb {
		t.Fatalf("ctrl+s changed the sort: crumb %q, want %q", got, crumb)
	}
}

// R7: a failed load is retried with enter.
func TestFrameKeysPaletteEnterRetries(t *testing.T) {
	m, r := paletteSetup(t, 160, 45, "palette")
	m.OpenMusic()
	mlOpenSection(t, m, MusicSongs)
	gen := mlLastLoad(t, r).Gen
	m.MusicRows(gen, nil, "boom")
	before := len(recorded[MusicLoad](r))
	m.Key("enter", "")
	if len(recorded[MusicLoad](r)) != before+1 {
		t.Fatalf("enter on a failed load sent no retry load: %v", r.acts)
	}
}

// Removed keys do nothing: h and ctrl+o open nothing, h/l are not card arrows.
func TestFrameKeysRemovedKeys(t *testing.T) {
	m, _ := frameKeysPlayer(t, false)
	m.SetRecent(threeTracks())
	m.Key("h", "h")
	if m.MusicOpen() || m.help {
		t.Fatal("h opened something in the player")
	}
	m.Key("ctrl+o", "")
	if m.MusicOpen() {
		t.Fatal("ctrl+o opened Music in the player")
	}

	r := &recorder{}
	c := New(Options{OnAction: r.on})
	askCard(t, c, []Question{trackQ(2)})
	steps(c, 1)
	c.Key("h", "h")
	c.Key("l", "l")
	if c.selIdx != 2 {
		t.Fatalf("h/l moved the card selection to %d, want it kept at 2", c.selIdx)
	}
}

// Trap: a paste reaches Key with an empty key name and is never a command.
func TestFrameKeysPasteIsText(t *testing.T) {
	r := &recorder{}
	m := New(Options{OnAction: r.on})
	m.SetSize(110, 32)
	m.Paste("q")
	if got := m.Input(); got != "q" {
		t.Fatalf("paste of q on the intro: input = %q, want q", got)
	}
	if len(recorded[Quit](r)) != 0 {
		t.Fatalf("paste quit: %v", r.acts)
	}
}

func frameKeysFingerprint(m *Model, r *recorder) string {
	var b strings.Builder
	fmt.Fprintf(&b, "ph=%d in=%q q=%q sel=%d knob=%d cur=%d qsel=%d ahead=%v pos=%.0f open=%v mode=%d help=%v set=%v ly=%v ans=%v free=%v ctype=%v raw=%v posts=%d acts=%v toasts=", m.Phase(), m.Input(), m.mu.list.query, m.selIdx, m.knobI, m.cur, m.qsel, m.Ahead(), m.pos, m.MusicOpen(), m.mu.mode, m.help, m.SettingsOpen(), m.LyricsOpen(), m.answered, m.ansFree, m.cardTyping, m.raw, len(m.toasts), r.acts)
	for _, t := range m.toasts {
		b.WriteString(t.text)
		b.WriteByte(';')
	}
	if l, ok := m.mlSelected(); ok {
		b.WriteString("row=" + l.it.Key())
	}
	fmt.Fprintf(&b, "crumb=%s mlSel=%d menu=%v", m.mlCrumb(), m.mu.list.sel, m.mu.menu.open)
	return b.String()
}

// Trap: every entry in each screen's action list, run by its own key, changes
// state or sends an action (host keys are declined for the host to run).
func TestFrameKeysEntriesRun(t *testing.T) {
	type setup struct {
		name string
		make func(t *testing.T) (*Model, *recorder)
	}
	player := func(selfPlay bool) func(t *testing.T) (*Model, *recorder) {
		return func(t *testing.T) (*Model, *recorder) {
			m, r := frameKeysPlayer(t, selfPlay)
			m.pos = 30
			m.Key("down", "") // a cursor row exists, so the row entries are offered and runnable
			return m, r
		}
	}
	screens := []setup{
		{"player", player(true)},
		{"player-host", player(false)},
		{"intro", func(t *testing.T) (*Model, *recorder) {
			r := &recorder{}
			m := New(Options{OnAction: r.on})
			m.SetSize(110, 32)
			m.Key("", "calm")
			return m, r
		}},
		{"card", func(t *testing.T) (*Model, *recorder) {
			r := &recorder{}
			m := New(Options{OnAction: r.on})
			askCard(t, m, []Question{trackQ(1)})
			steps(m, 1)
			return m, r
		}},
		{"scan", func(t *testing.T) (*Model, *recorder) {
			r := &recorder{}
			m := New(Options{OnAction: r.on})
			m.SetSize(110, 32)
			toScan(t, m)
			return m, r
		}},
		{"agent", func(t *testing.T) (*Model, *recorder) {
			m, r := frameKeysPlayer(t, false)
			m.Key("/", "/")
			mlType(m, "rock")
			return m, r
		}},
		{"lyrics", func(t *testing.T) (*Model, *recorder) {
			m, r := frameKeysPlayer(t, false)
			m.Key("t", "t")
			if !m.LyricsOpen() {
				t.Fatal("t did not open lyrics")
			}
			return m, r
		}},
	}
	for _, s := range screens {
		t.Run(s.name, func(t *testing.T) {
			m, _ := s.make(t)
			entries := m.frameEntries()
			if len(entries) == 0 {
				t.Fatalf("%s: no action entries", s.name)
			}
			for idx, e := range entries {
				m2, r2 := s.make(t)
				before := frameKeysFingerprint(m2, r2)
				var took bool
				if e.kind != "" {
					m2.Key("ctrl+k", "")
					for range idx {
						m2.Key("down", "")
					}
					took = m2.Key("enter", "")
				} else {
					took = m2.Key(e.key, "")
				}
				after := frameKeysFingerprint(m2, r2)
				if after == before && took {
					t.Errorf("%s entry %q (%s): running its key changed nothing", s.name, e.key, e.label)
				}
				if after == before && !took {
					// Declined to the host: the host runs transport keys.
					switch e.key {
					case "space", "n", "p", "left", "right":
					default:
						t.Errorf("%s entry %q (%s): declined and changed nothing", s.name, e.key, e.label)
					}
				}
			}
		})
	}
}

// R8: the README key tables name the new keys and none of the removed ones.
func TestFrameKeysREADME(t *testing.T) {
	data, err := os.ReadFile("../../README.md")
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	for _, banned := range []string{"Recently played", "ctrl+o", "tab settings", "`h` |"} {
		if strings.Contains(text, banned) {
			t.Errorf("README still contains %q", banned)
		}
	}
	for _, want := range []string{"`m`", "`t`", "`s`", "`ctrl+s`", "`ctrl+k`", "`ctrl+l`", "`ctrl+f`", "`ctrl+e`", "`ctrl+n`"} {
		if !strings.Contains(text, want) {
			t.Errorf("README lacks a row for %s", want)
		}
	}
	if strings.Contains(text, "`enter`, `space`") {
		t.Error("README still lists space as a card answer")
	}
}
