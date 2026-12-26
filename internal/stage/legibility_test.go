package stage

import (
	"image"
	"image/color"
	"math"
	"strings"
	"testing"
)

func legibilityLum(c col) float64 {
	lin := func(v float64) float64 {
		v = clamp01(v)
		if v <= 0.04045 {
			return v / 12.92
		}
		return math.Pow((v+0.055)/1.055, 2.4)
	}
	return 0.2126*lin(c.r) + 0.7152*lin(c.g) + 0.0722*lin(c.b)
}

func legibilityContrast(a, b col) float64 {
	la, lb := legibilityLum(a), legibilityLum(b)
	if la < lb {
		la, lb = lb, la
	}
	return (la + 0.05) / (lb + 0.05)
}

func legibilitySimpleContrast(a, b col) float64 {
	la, lb := a.lum(), b.lum()
	if la < lb {
		la, lb = lb, la
	}
	return (la + 0.05) / (lb + 0.05)
}

func legibilityAssert(t *testing.T, what string, fg, bg col) {
	t.Helper()
	if got := legibilityContrast(fg, bg); got < 4.5 {
		t.Errorf("%s: WCAG contrast %.2f < 4.5 (fg %s on bg %s)", what, got, fg.css(), bg.css())
	}
	if got := legibilitySimpleContrast(fg, bg); got < 4.5 {
		t.Errorf("%s: simple contrast %.2f < 4.5 (fg %s on bg %s)", what, got, fg.css(), bg.css())
	}
}

func legibilityCover(c color.RGBA) image.Image {
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	for y := range 8 {
		for x := range 8 {
			img.Set(x, y, c)
		}
	}
	return img
}

func legibilityFind(f *fb, s string) (int, int) {
	want := []rune(s)
	for y := range f.h {
		row := []rune(rowText(f, y, 0, f.w))
		for x := 0; x+len(want) <= len(row); x++ {
			if string(row[x:x+len(want)]) == s {
				return x, y
			}
		}
	}
	return -1, -1
}

func legibilityRunContrast(t *testing.T, m *Model, s string) {
	t.Helper()
	f := m.render()
	x, y := legibilityFind(f, s)
	if x < 0 {
		t.Fatalf("%q is not in the frame:\n%s", s, stripANSI(m.View()))
	}
	for i, r := range []rune(s) {
		if r == ' ' {
			continue
		}
		c := f.at(x+i, y)
		if c == nil {
			t.Fatalf("%q cell %d is off the frame", s, i)
		}
		legibilityAssert(t, s, c.fg, c.bg)
	}
}

func legibilityRunWCAG(t *testing.T, m *Model, s string) {
	t.Helper()
	f := m.render()
	x, y := legibilityFind(f, s)
	if x < 0 {
		t.Fatalf("%q is not in the frame:\n%s", s, stripANSI(m.View()))
	}
	for i, r := range []rune(s) {
		if r == ' ' {
			continue
		}
		c := f.at(x+i, y)
		if c == nil {
			t.Fatalf("%q cell %d is off the frame", s, i)
		}
		if got := legibilityContrast(c.fg, c.bg); got < 4.5 {
			t.Errorf("%s: WCAG contrast %.2f < 4.5 (fg %s on bg %s)", s, got, c.fg.css(), c.bg.css())
		}
	}
}

// legibilitySongBar opens the palette on one song in the given cover and size.
func legibilitySongBar(t *testing.T, ru bool, w, h int, cover color.RGBA) *Model {
	t.Helper()
	return legibilitySongBarTracks(t, ru, w, h, cover, threeTracks(), false)
}

func legibilitySongBarTracks(t *testing.T, ru bool, w, h int, cover color.RGBA, tr []Track, playing bool) *Model {
	t.Helper()
	var m *Model
	var r *recorder
	if ru {
		m, r = paletteRU(t, w, h)
	} else {
		m, r = paletteSetup(t, w, h, "palette")
	}
	m.SetCover(tr[0].coverKey(), legibilityCover(cover))
	m.JumpPlay(tr, 0, 0)
	if playing {
		m.NowAt(0, 0, true)
	}
	steps(m, 2)
	m.Key("m", "m")
	steps(m, 0.2)
	m.Key("enter", "")
	m.MusicRows(mlLastLoad(t, r).Gen, []MusicItem{musicSong("s1", "Alpha", "One", 200)}, "")
	steps(m, 0.3)
	return m
}

func legibilityBarLabelWCAG(t *testing.T, m *Model, label string) {
	t.Helper()
	_, y := legibilityBarRow(t, m)
	f := m.render()
	row := []rune(rowText(f, y, 0, f.w))
	want := []rune(label)
	x := -1
	for i := 0; i+len(want) <= len(row); i++ {
		if string(row[i:i+len(want)]) == label {
			x = i
			break
		}
	}
	if x < 0 {
		t.Fatalf("label %q is not in the bar row", label)
	}
	for i, r := range want {
		if r == ' ' {
			continue
		}
		c := f.at(x+i, y)
		if got := legibilityContrast(c.fg, c.bg); got < 4.5 {
			t.Errorf("bar label %s: WCAG contrast %.2f < 4.5 (fg %s on bg %s)", label, got, c.fg.css(), c.bg.css())
		}
	}
}

func legibilityBarRow(t *testing.T, m *Model) (string, int) {
	t.Helper()
	f := m.render()
	for y := range f.h {
		row := rowText(f, y, 0, f.w)
		if strings.Contains(row, "ctrl+n") || strings.Contains(row, "↵") && strings.Contains(row, "ctrl+k") {
			return row, y
		}
	}
	t.Fatalf("no music bar row:\n%s", stripANSI(m.View()))
	return "", -1
}

// R1: every visible_music cap reaches 4.5 on white, black and saturated covers.
func TestLegibilityKeyCapsOnCovers(t *testing.T) {
	covers := map[string]color.RGBA{
		"white": {R: 255, G: 255, B: 255, A: 255},
		"black": {R: 0, G: 0, B: 0, A: 255},
		"red":   {R: 255, G: 32, B: 32, A: 255},
	}
	for _, cover := range covers {
		m := legibilitySongBar(t, false, 160, 45, cover)
		for _, key := range []string{"↵", "ctrl+n", "ctrl+k", "tab"} {
			if x, _ := legibilityFind(m.render(), key); x < 0 {
				t.Errorf("cap %q is not in the bar", key)
				continue
			}
			legibilityRunContrast(t, m, key)
		}
	}
	// The white cover at the other supported sizes, both languages.
	for _, sz := range [][2]int{{120, 35}, {80, 24}} {
		for _, ru := range []bool{false, true} {
			m := legibilitySongBar(t, ru, sz[0], sz[1], covers["white"])
			legibilityRunContrast(t, m, "ctrl+n")
			legibilityRunContrast(t, m, "↵")
		}
	}
}

// R2: at 120 columns the Music bar keeps enter, ctrl+n, ctrl+k and tab in both
// languages, and carries neither ctrl+e nor esc.
func TestLegibilityMusicBarAt120(t *testing.T) {
	for _, ru := range []bool{false, true} {
		m := legibilitySongBar(t, ru, 120, 35, color.RGBA{R: 255, A: 255})
		frame := stripANSI(m.View())
		for _, want := range []string{"↵", "ctrl+n", "ctrl+k", "tab"} {
			if !strings.Contains(frame, want) {
				t.Errorf("ru=%v: bar has no %q:\n%s", ru, want, frame)
			}
		}
		row, _ := legibilityBarRow(t, m)
		for _, gone := range []string{"ctrl+e", "esc"} {
			if strings.Contains(row, gone) {
				t.Errorf("ru=%v: music bar still carries %q: %q", ru, gone, row)
			}
		}
	}
	for _, ru := range []bool{false, true} {
		m := legibilitySongBar(t, ru, 160, 45, color.RGBA{R: 255, A: 255})
		row, _ := legibilityBarRow(t, m)
		for _, want := range []string{"↵", "ctrl+n", "ctrl+k", "tab"} {
			if !strings.Contains(row, want) {
				t.Errorf("ru=%v: 160 bar has no %q: %q", ru, want, row)
			}
		}
		for _, gone := range []string{"ctrl+e", "ctrl+f", "ctrl+l", "ctrl+s", "esc"} {
			if strings.Contains(row, gone) {
				t.Errorf("ru=%v: 160 bar still carries extra %q: %q", ru, gone, row)
			}
		}
		legibilityRunContrast(t, m, "ctrl+k")
		legibilityRunContrast(t, m, "tab")
	}
	mDis, rDis := paletteRU(t, 160, 45)
	mDis.JumpPlay(threeTracks(), 0, 0)
	mDis.Key("m", "m")
	steps(mDis, 0.2)
	mDis.Key("enter", "")
	blocked := musicSong("s1", "Alpha", "One", 200)
	blocked.Unplayable = "нет прав"
	mDis.MusicRows(mlLastLoad(t, rDis).Gen, []MusicItem{blocked}, "")
	steps(mDis, 0.3)
	rowDis, _ := legibilityBarRow(t, mDis)
	if strings.Contains(rowDis, "ctrl+n") {
		t.Errorf("a disabled song offers ctrl+n: %q", rowDis)
	}
	for _, want := range []string{"↵", "ctrl+k", "tab"} {
		if !strings.Contains(rowDis, want) {
			t.Errorf("disabled song bar has no %q: %q", want, rowDis)
		}
	}
	legibilityRunContrast(t, mDis, "ctrl+k")
	legibilityRunContrast(t, mDis, "tab")
	// Drop order at 80: tab goes before ctrl+k, ctrl+k before ctrl+n.
	m := legibilitySongBar(t, true, 80, 24, color.RGBA{R: 255, A: 255})
	row, _ := legibilityBarRow(t, m)
	if !strings.Contains(row, "ctrl+n") {
		t.Errorf("80 RU bar lost ctrl+n: %q", row)
	}
	if strings.Contains(row, "tab") {
		t.Errorf("80 RU bar kept tab (it drops before ctrl+k): %q", row)
	}
	m.curTrack().Title = "One (Radio Edit)"
	row, _ = legibilityBarRow(t, m)
	if !strings.Contains(row, "ctrl+n") {
		t.Errorf("80 RU long-title bar lost ctrl+n: %q", row)
	}
	for _, gone := range []string{"ctrl+k", "tab"} {
		if strings.Contains(row, gone) {
			t.Errorf("80 RU long-title bar kept %q (ctrl+n drops last): %q", gone, row)
		}
	}
	for _, ru := range []bool{false, true} {
		tr := threeTracks()
		tr[0].Title = "The Long Way Home (Extended Version)"
		tr[0].Artist = "The Late Night Orchestra"
		mLong := legibilitySongBarTracks(t, ru, 120, 35, color.RGBA{R: 255, A: 255}, tr, false)
		rowLong, _ := legibilityBarRow(t, mLong)
		for _, want := range []string{"↵", "ctrl+n", "ctrl+k", "tab"} {
			if !strings.Contains(rowLong, want) {
				t.Errorf("ru=%v: 120 long-track bar lost %q: %q", ru, want, rowLong)
			}
		}
	}
	mMore, _ := mlSearchSetup(t, "bl")
	for range 32 {
		if l, ok := mMore.mlSelected(); ok && l.kind == mlMore {
			break
		}
		mMore.Key("down", "")
	}
	mMore.render()
	steps(mMore, 0.5)
	if l, ok := mMore.mlSelected(); !ok || l.kind != mlMore {
		t.Fatalf("selection = %+v, want the show-more row", l)
	}
	rowMore, _ := legibilityBarRow(t, mMore)
	if !strings.Contains(rowMore, "ctrl+k") {
		t.Errorf("show-more bar hides ctrl+k: %q", rowMore)
	}
	legibilityRunWCAG(t, mMore, "действия")
}

// R3: the empty intro shows the whole placeholder beside the cursor, settled
// at WCAG 4.5 in both languages.
func TestLegibilityIntroPlaceholder(t *testing.T) {
	m, _ := paletteRU(t, 120, 35)
	steps(m, 3)
	if frame := stripANSI(m.View()); !strings.Contains(frame, "что хочется послушать?") {
		t.Errorf("empty intro hides the placeholder:\n%s", frame)
	}
	legibilityRunWCAG(t, m, "что хочется послушать?")
	legibilityRunWCAG(t, m, "скажи, что хочешь услышать")
	legibilityRunWCAG(t, m, "tab музыка · ctrl+s настройки")
	m2, _ := paletteSetup(t, 120, 35, "palette")
	steps(m2, 3)
	if frame := stripANSI(m2.View()); !strings.Contains(frame, "what do you feel like hearing?") {
		t.Errorf("empty intro hides the placeholder:\n%s", frame)
	}
	legibilityRunWCAG(t, m2, "what do you feel like hearing?")
	legibilityRunWCAG(t, m2, "say what you want to hear")
	legibilityRunWCAG(t, m2, "tab music · ctrl+s settings")
}

// R4: the player's action list shows complete bindings and labels in both
// languages at every size, scrolling both ways at 80x24.
func TestLegibilityActionListScrolls(t *testing.T) {
	prev := lang
	SetLang("en")
	t.Cleanup(func() { SetLang(prev) })
	for _, ru := range []bool{false, true} {
		if ru {
			SetLang("ru")
		} else {
			SetLang("en")
		}
		for _, sz := range [][2]int{{80, 24}, {120, 35}, {160, 45}} {
			m := New(Options{})
			m.SetSize(sz[0], sz[1])
			m.JumpPlay(threeTracks(), 0, 0)
			steps(m, 1)
			m.Key("down", "")
			m.Key("?", "?")
			if !m.help {
				t.Fatalf("ru=%v %dx%d: ? did not open the action list", ru, sz[0], sz[1])
			}
			entries := m.frameEntries()
			last := len(entries) - 1
			for range 40 {
				m.Key("down", "")
			}
			f := m.render()
			legibilityCheckEntry(t, f, entries[last])
			legibilityCheckEntry(t, f, entries[quitIndex(t, entries)])
			if sz == [2]int{80, 24} {
				legibilityAbsentEntry(t, f, entries[0])
				for _, e := range entries[1:] {
					legibilityCheckEntry(t, f, e)
				}
			} else {
				for _, e := range entries {
					legibilityCheckEntry(t, f, e)
				}
			}
			for range 40 {
				m.Key("up", "")
			}
			f = m.render()
			legibilityCheckEntry(t, f, entries[0])
			legibilityCheckEntry(t, f, entries[quitIndex(t, entries)])
			if sz == [2]int{80, 24} {
				legibilityAbsentEntry(t, f, entries[last])
				for _, e := range entries[:last] {
					legibilityCheckEntry(t, f, e)
				}
			}
		}
	}
}

func quitIndex(t *testing.T, entries []keyEntry) int {
	t.Helper()
	for i, e := range entries {
		if strings.Contains(e.label, "quit") || strings.Contains(e.label, "выход") {
			return i
		}
	}
	t.Fatal("no quit entry")
	return -1
}

func legibilityCheckEntry(t *testing.T, f *fb, e keyEntry) {
	t.Helper()
	lx, ly := legibilityFind(f, e.label)
	if lx < 0 {
		t.Errorf("entry %q (%q) is not complete in the frame", e.caption, e.label)
		return
	}
	row := []rune(rowText(f, ly, 0, f.w))
	end, gap := lx-1, 0
	for end > 0 && row[end] == ' ' {
		end--
		gap++
	}
	start := end - len([]rune(e.caption)) + 1
	if gap < 1 || start < 0 || string(row[start:end+1]) != e.caption {
		t.Errorf("label %q starts at %d over caption %q (row %q)", e.label, lx, e.caption, string(row))
		return
	}
	for i, r := range []rune(e.caption) {
		c := f.at(start+i, ly)
		if c == nil || string(c.ch) != string(r) {
			t.Fatalf("caption %q cell mismatch at row %d", e.caption, ly)
		}
		legibilityAssert(t, "help caption "+e.caption, c.fg, c.bg)
	}
}

func legibilityAbsentEntry(t *testing.T, f *fb, e keyEntry) {
	t.Helper()
	if x, y := legibilityFind(f, e.label); x >= 0 {
		t.Errorf("entry %q should be scrolled off, found at %d,%d", e.label, x, y)
	}
}

// R5: title and artist of the selected queue row reach 4.5 on a white cover,
// in the full queue and in the narrow fallback line.
func TestLegibilitySelectedQueueRow(t *testing.T) {
	for _, sz := range [][2]int{{120, 35}, {80, 12}} {
		m, _ := paletteSetup(t, sz[0], sz[1], "palette")
		tr := queueTracks(4)
		m.SetCover(tr[0].coverKey(), legibilityCover(color.RGBA{R: 255, G: 255, B: 255, A: 255}))
		m.JumpPlay(tr, 0, 0)
		steps(m, 2)
		m.Key("down", "")
		if m.qsel != 1 {
			t.Fatalf("%dx%d: qsel = %d, want 1", sz[0], sz[1], m.qsel)
		}
		legibilityRunContrast(t, m, "Title1")
		legibilityRunContrast(t, m, "Artist1")
	}
	covers := []color.RGBA{
		{R: 255, G: 255, B: 255, A: 255},
		{G: 0, B: 0, A: 255},
		{R: 255, G: 32, B: 32, A: 255},
	}
	for _, cover := range covers {
		for _, sz := range [][2]int{{120, 35}, {80, 24}, {80, 12}} {
			m, _ := paletteSetup(t, sz[0], sz[1], "palette")
			tr := queueTracks(4)
			m.SetCover(tr[0].coverKey(), legibilityCover(cover))
			m.JumpPlay(tr, 0, 0)
			m.NowAt(0, 0, true)
			steps(m, 2)
			m.Key("down", "")
			if m.qsel != 1 {
				t.Fatalf("cover %v %dx%d: qsel = %d, want 1", cover, sz[0], sz[1], m.qsel)
			}
			legibilityRunWCAG(t, m, "Title1")
			legibilityRunWCAG(t, m, "Artist1")
		}
	}
}

// Active playback: caps and their adjacent labels reach WCAG 4.5 on rendered
// cells while the cover plays, in the player palette and over the intro.
func TestLegibilityActiveCapsAndLabels(t *testing.T) {
	covers := []color.RGBA{
		{R: 255, G: 255, B: 255, A: 255},
		{B: 0, A: 255},
		{R: 255, G: 32, B: 32, A: 255},
	}
	labels := map[bool][]string{
		false: {"play", "next", "actions", "agent"},
		true:  {"играть", "следующим", "действия", "агент"},
	}
	for _, cover := range covers {
		for _, ru := range []bool{false, true} {
			m := legibilitySongBarTracks(t, ru, 160, 45, cover, threeTracks(), true)
			for _, key := range []string{"↵", "ctrl+n", "ctrl+k", "tab"} {
				legibilityRunWCAG(t, m, key)
			}
			for _, label := range labels[ru] {
				legibilityBarLabelWCAG(t, m, label)
			}
		}
	}
	for _, ru := range []bool{false, true} {
		var m *Model
		var introLabels []string
		if ru {
			m, _ = paletteRU(t, 120, 35)
			introLabels = []string{"открыть", "действия", "агент"}
		} else {
			m, _ = paletteSetup(t, 120, 35, "palette")
			introLabels = []string{"open", "actions", "agent"}
		}
		steps(m, 3)
		m.Key("tab", "")
		steps(m, 1)
		for _, label := range introLabels {
			legibilityBarLabelWCAG(t, m, label)
		}
		if ru {
			legibilityRunWCAG(t, m, "найти трек")
		} else {
			legibilityRunWCAG(t, m, "search tracks")
		}
		legibilityRunWCAG(t, m, "ctrl+k")
		legibilityRunWCAG(t, m, "tab")
	}
	m := legibilitySongBar(t, false, 120, 35, color.RGBA{R: 255, A: 255})
	for _, label := range labels[false] {
		legibilityBarLabelWCAG(t, m, label)
	}
	mRu := legibilitySongBar(t, true, 120, 35, color.RGBA{R: 255, A: 255})
	for _, label := range labels[true] {
		legibilityBarLabelWCAG(t, mRu, label)
	}
}

// Trap: at 80x24 in Russian no two caps share a cell.
func TestLegibilityCapsDisjointAt80(t *testing.T) {
	m := legibilitySongBar(t, true, 80, 24, color.RGBA{R: 255, A: 255})
	f := m.render()
	row, y := legibilityBarRow(t, m)
	type span struct{ lo, hi int }
	var spans []span
	for _, key := range []string{"↵", "ctrl+n", "ctrl+k", "tab"} {
		x, yy := legibilityFind(f, key)
		if x < 0 || yy != y {
			continue
		}
		spans = append(spans, span{x - 1, x + len([]rune(key)) + 1})
	}
	for i := range spans {
		for j := i + 1; j < len(spans); j++ {
			if spans[i].lo < spans[j].hi && spans[j].lo < spans[i].hi {
				t.Errorf("caps %v and %v share a cell in %q", spans[i], spans[j], row)
			}
		}
	}
	if len(spans) == 0 {
		t.Fatalf("no caps in the bar row %q", row)
	}
}
