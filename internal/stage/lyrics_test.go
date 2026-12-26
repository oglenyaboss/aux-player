package stage

import (
	"encoding/xml"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/oglenyaboss/aux-player/internal/lyrics"
)

func lyLang(t *testing.T, l string) {
	t.Helper()
	prev := lang
	SetLang(l)
	t.Cleanup(func() { SetLang(prev) })
}

func lyTracks() []Track {
	return []Track{
		{ID: "a1", Artist: "Alpha", Title: "One", Dur: 200},
		{ID: "b2", Artist: "Beta", Title: "Two", Dur: 200},
		{ID: "c3", Artist: "Gamma", Title: "Three", Dur: 200},
	}
}

// lyOpen plays tracks[0], opens the Sleeve at pos and returns the model, the
// recorder and the generation of the request the stage sent the host.
func lyOpen(t *testing.T, tracks []Track, pos float64, playing bool) (*Model, *recorder, uint64) {
	t.Helper()
	r := &recorder{}
	m := New(Options{OnAction: r.on})
	m.SetSize(100, 30)
	m.JumpPlay(tracks, 0, 0)
	m.Now(tracks[0].Key(), pos, playing)
	if !m.Key("t", "t") {
		t.Fatal("t did not open the lyrics")
	}
	if !m.LyricsOpen() {
		t.Fatal("lyrics view is not open after t")
	}
	reqs := recorded[LyricsRequest](r)
	if len(reqs) != 1 || reqs[0].Key != tracks[0].Key() {
		t.Fatalf("want one LyricsRequest for %q, recorded %v", tracks[0].Key(), r.acts)
	}
	return m, r, reqs[0].Gen
}

func lyDoc(t *testing.T, ttml string, dur time.Duration) *lyrics.Document {
	t.Helper()
	doc, err := lyrics.ParseTTML([]byte(ttml), dur)
	if err != nil {
		t.Fatalf("ParseTTML: %v", err)
	}
	return doc
}

func lyLines(m *Model) []string {
	return strings.Split(stripANSI(m.View()), "\n")
}

func lyFrame(m *Model) string { return stripANSI(m.View()) }

const lyCuesTTML = `<tt><body><div>` +
	`<p begin="10s" end="14s">first line</p>` +
	`<p begin="14s" end="16s">second line</p>` +
	`<p begin="18.5s" end="20s">third line</p>` +
	`</div></body></tt>`

const lyChorusTTML = `<tt><body><div>` +
	`<p begin="10s" end="12s">chorus words</p>` +
	`<p begin="30s" end="32s">verse words</p>` +
	`<p begin="102s" end="104s">chorus words</p>` +
	`<p begin="110s" end="112s">tail words</p>` +
	`</div></body></tt>`

// R5: t is listed in help, opens and closes the Sleeve over the playing scene
// without touching the queue, and stays literal text while typing a query.
func TestLyricsToggleHelpAndClose(t *testing.T) {
	lyLang(t, "en")
	tr := lyTracks()
	m, r, _ := lyOpen(t, tr, 5, true)

	m.Key("?", "?")
	frame := lyFrame(m)
	helpRow := false
	for _, line := range lyLines(m) {
		if strings.Contains(line, "lyrics") && strings.Contains(line, "t") {
			helpRow = true
		}
	}
	if !helpRow {
		t.Errorf("help does not list t for lyrics:\n%s", frame)
	}
	m.Key("?", "?")

	if got := m.Ahead(); !eqStrings(got, []string{tr[1].Key(), tr[2].Key()}) {
		t.Fatalf("Ahead()=%v, want the queue untouched", got)
	}
	if !m.Key("t", "t") || m.LyricsOpen() {
		t.Fatal("t did not close the lyrics")
	}
	if m.Phase() != PhPlay || m.pos != 5 {
		t.Errorf("after close phase=%v pos=%v, want the same scene at 5", m.Phase(), m.pos)
	}
	if closed := recorded[LyricsClosed](r); len(closed) != 1 {
		t.Fatalf("want one LyricsClosed, recorded %v", r.acts)
	}
	// Esc in follow closes too.
	m.Key("t", "t")
	m.Key("esc", "")
	if m.LyricsOpen() {
		t.Error("esc in follow did not close the lyrics")
	}

	typing := New(Options{OnAction: r.on})
	typing.SetSize(100, 30)
	typing.Key("", "t")
	if typing.Input() != "t" || typing.LyricsOpen() {
		t.Errorf("t while typing: input=%q open=%v, want literal text", typing.Input(), typing.LyricsOpen())
	}
}

// R6: the active line follows the fresh player sample with interpolation
// between samples, freezes while paused and re-anchors on a correction.
func TestLyricsFollowActiveLine(t *testing.T) {
	lyLang(t, "en")
	tr := lyTracks()
	m, _, gen := lyOpen(t, tr, 9.99, true)
	m.SetLyrics(gen, lyDoc(t, lyCuesTTML, 200*time.Second))
	if para, _ := m.lyricsActive(); para != -1 {
		t.Fatalf("at 9.99 active=%d, want none before the first cue", para)
	}
	if frame := lyFrame(m); !strings.Contains(frame, "first line") || !strings.Contains(frame, "second line") {
		t.Fatalf("context lines missing:\n%s", frame)
	}

	m.Now(tr[0].Key(), 14.0, true)
	if para, _ := m.lyricsActive(); para != 1 {
		t.Fatalf("at 14.00 active=%d, want the second line", para)
	}
	for _, line := range lyLines(m) {
		if strings.Contains(line, "second line") && strings.Contains(line, "●") {
			t.Errorf("playing line carries a dot: %q", line)
		}
	}
	if frame := lyFrame(m); !strings.Contains(frame, "0:14") {
		t.Errorf("clock under the cover missing 0:14:\n%s", frame)
	}

	m.Now(tr[0].Key(), 13.9, true)
	steps(m, 0.2) // interpolation between fresh samples crosses into the second line
	if para, _ := m.lyricsActive(); para != 1 {
		t.Fatalf("13.9 + 0.2s of play: active=%d, want the second line", para)
	}
	m.Now(tr[0].Key(), 13.95, true)
	if para, _ := m.lyricsActive(); para != 0 {
		t.Fatalf("corrected to 13.95: active=%d, want the first line", para)
	}

	m.Now(tr[0].Key(), 14.2, false)
	steps(m, 10)
	if para, _ := m.lyricsActive(); para != 1 {
		t.Fatalf("paused 10s at 14.2: active=%d, want the second line unchanged", para)
	}

	m.Now(tr[0].Key(), 16.5, true)
	if para, _ := m.lyricsActive(); para != -1 {
		t.Fatalf("in the timed blank at 16.5: active=%d, want none", para)
	}
	m.Now(tr[0].Key(), 18.5, true)
	if para, _ := m.lyricsActive(); para != 2 {
		t.Fatalf("at 18.50: active=%d, want the third line", para)
	}
}

// R4/R6: fragment timing emphasises word by word without a synthetic sweep on
// line-only cues; backing vocals stay in the line.
func TestLyricsFragmentsAndLineOnly(t *testing.T) {
	lyLang(t, "en")
	tr := lyTracks()
	m, _, gen := lyOpen(t, tr, 10.2, true)
	m.SetLyrics(gen, lyDoc(t, `<tt><body><div>`+
		`<p begin="10s" end="11s"><span begin="10s" end="10.4s">лу</span><span begin="10.4s" end="11s">на</span><span role="x-bg" begin="10.4s" end="11s"> (эхо)</span></p>`+
		`</div></body></tt>`, 200*time.Second))
	para, frag := m.lyricsActive()
	if para != 0 || frag != 0 {
		t.Fatalf("at 10.2 para=%d frag=%d, want 0/0", para, frag)
	}
	m.Now(tr[0].Key(), 10.4, true)
	if _, frag = m.lyricsActive(); frag != 1 {
		t.Fatalf("at 10.4 frag=%d, want 1", frag)
	}
	frame := lyFrame(m)
	if !strings.Contains(frame, "луна") || !strings.Contains(frame, "эхо") {
		t.Errorf("contiguous word and backing vocal missing:\n%s", frame)
	}

	m2, _, gen2 := lyOpen(t, tr, 6, true)
	m2.SetLyrics(gen2, lyDoc(t, `<tt><body><div><p begin="5s" end="7s"><span>hello </span><span>world</span></p></div></body></tt>`, 200*time.Second))
	para, frag = m2.lyricsActive()
	if para != 0 || frag != -1 {
		t.Fatalf("line-only at 6s para=%d frag=%d, want 0/-1 (whole-line emphasis)", para, frag)
	}
}

// R7/R8: browsing by occurrence to the second identical chorus, Enter jumps
// to its own start and follow returns only on the confirmed playhead.
func TestLyricsBrowseAndJump(t *testing.T) {
	lyLang(t, "en")
	tr := lyTracks()
	m, r, gen := lyOpen(t, tr, 10.5, true)
	m.SetLyricsSeekPrecise(true)
	m.SetLyrics(gen, lyDoc(t, lyChorusTTML, 200*time.Second))

	m.Key("down", "")
	m.Key("down", "")
	if !m.ly.browse {
		t.Fatal("down did not enter browsing")
	}
	target, ok := m.lyricsTarget(m.ly.sel)
	if !ok || target != 102*time.Second {
		t.Fatalf("selected target=%v,%v, want the second chorus at 102s", target, ok)
	}
	frame := lyFrame(m)
	if !strings.Contains(frame, "›") || !strings.Contains(frame, "1:42") {
		t.Errorf("cursor and selected time missing:\n%s", frame)
	}

	// While the second chorus is only browsed, singing moves on behind it.
	m.Now(tr[0].Key(), 110.5, true)
	if got, _ := m.lyricsTarget(m.ly.sel); got != 102*time.Second || !m.ly.browse {
		t.Errorf("selection moved with playback: sel=%v browse=%v", got, m.ly.browse)
	}
	if jumps := recorded[LyricsJump](r); len(jumps) != 0 {
		t.Fatalf("browsing sent jumps %v, want none", jumps)
	}
	m.Now(tr[0].Key(), 10.5, true)

	m.Key("enter", "")
	jumps := recorded[LyricsJump](r)
	if len(jumps) != 1 || jumps[0].Pos != 102*time.Second || jumps[0].Key != tr[0].Key() || jumps[0].Gen != gen {
		t.Fatalf("Enter jumps=%+v, want one to 102s for this occurrence", jumps)
	}
	if !m.ly.browse {
		t.Error("follow returned on the speculative jump, want browsing until confirmed")
	}
	// A newer seek elsewhere wins: the pending jump is dropped, browsing stays.
	m.Now(tr[0].Key(), 20, true)
	if m.ly.hasPend {
		t.Error("pending jump survived a discontinuity to 20s")
	}
	m.Key("enter", "")
	jumps = recorded[LyricsJump](r)
	m.Now(tr[0].Key(), 102, true)
	if !m.ly.browse {
		t.Fatal("follow returned before the host confirmed the jump")
	}
	m.LyricsJumpDone(tr[0].Key(), gen, jumps[len(jumps)-1].Seq, true)
	if m.ly.browse {
		t.Error("confirmed playhead at 102s did not return to follow")
	}
	if got := m.Ahead(); !eqStrings(got, []string{tr[1].Key(), tr[2].Key()}) {
		t.Fatalf("Ahead()=%v after the jump, want the queue untouched", got)
	}

	// Esc from browsing returns to following without a seek.
	m.Key("down", "")
	m.Key("esc", "")
	if n := len(recorded[LyricsJump](r)); n != 2 {
		t.Fatalf("jumps=%d after esc, want no new jump", n)
	}
	if m.ly.browse {
		t.Error("esc in browsing did not return to follow")
	}

	// Edges stop the cursor.
	m.Key("down", "")
	for range 10 {
		m.Key("down", "")
	}
	if got, _ := m.lyricsTarget(m.ly.sel); got != 110*time.Second {
		t.Errorf("down past the edge: sel=%v, want the last target 110s", got)
	}
	for range 10 {
		m.Key("up", "")
	}
	if got, _ := m.lyricsTarget(m.ly.sel); got != 10*time.Second {
		t.Errorf("up past the edge: sel=%v, want the first target 10s", got)
	}
}

// R7: paragraphs sharing a start are one navigation stop.
func TestLyricsSimultaneousLinesShareTarget(t *testing.T) {
	lyLang(t, "en")
	tr := lyTracks()
	m, r, gen := lyOpen(t, tr, 10.5, true)
	m.SetLyricsSeekPrecise(true)
	m.SetLyrics(gen, lyDoc(t, `<tt><body><div>`+
		`<p begin="10s" end="12s">first</p>`+
		`<p begin="30s" end="32s">simul one</p>`+
		`<p begin="30s" end="32s">simul two</p>`+
		`<p begin="40s" end="42s">last</p>`+
		`</div></body></tt>`, 200*time.Second))
	m.Key("down", "")
	if got, _ := m.lyricsTarget(m.ly.sel); got != 30*time.Second {
		t.Fatalf("first stop after 10s = %v, want the shared 30s", got)
	}
	m.Key("down", "")
	if got, _ := m.lyricsTarget(m.ly.sel); got != 40*time.Second {
		t.Fatalf("next stop after the shared 30s = %v, want 40s (one target)", got)
	}
	m.Key("up", "")
	m.Key("enter", "")
	jumps := recorded[LyricsJump](r)
	if len(jumps) != 1 || jumps[0].Pos != 30*time.Second {
		t.Fatalf("jumps=%+v, want one to the shared 30s", jumps)
	}
}

// R8: without a precise backend there is no jump hint and no dispatch; the
// SelfPlay stage jumps itself.
func TestLyricsEnterGatedOnPreciseSeek(t *testing.T) {
	lyLang(t, "en")
	tr := lyTracks()
	m, r, gen := lyOpen(t, tr, 10.5, true)
	m.SetLyrics(gen, lyDoc(t, lyChorusTTML, 200*time.Second))
	m.Key("down", "")
	m.Key("enter", "")
	if jumps := recorded[LyricsJump](r); len(jumps) != 0 {
		t.Fatalf("imprecise backend dispatched %+v, want none", jumps)
	}
	if hints := lyLines(m)[m.h-1]; strings.Contains(hints, "Enter") {
		t.Errorf("jump hint shown without a precise backend: %q", hints)
	}

	sr := &recorder{}
	sm := New(Options{OnAction: sr.on, SelfPlay: true})
	sm.SetSize(100, 30)
	sm.JumpPlay([]Track{{ID: "s1", Artist: "Solo", Title: "One", Dur: 200}}, 0, 10.5)
	sm.Key("t", "t")
	reqs := recorded[LyricsRequest](sr)
	if len(reqs) != 1 {
		t.Fatalf("SelfPlay requests=%v, want one", reqs)
	}
	sm.SetLyrics(reqs[0].Gen, lyDoc(t, lyChorusTTML, 200*time.Second))
	sm.Key("down", "")
	sm.Key("down", "")
	sm.Key("enter", "")
	if sm.pos != 102 || sm.ly.browse {
		t.Errorf("SelfPlay jump: pos=%v browse=%v, want 102 and following", sm.pos, sm.ly.browse)
	}
	if jumps := recorded[LyricsJump](sr); len(jumps) != 0 {
		t.Errorf("SelfPlay sent a host jump %+v, want a local move", jumps)
	}
}

// R5: transport and save keys keep their player meaning inside the Sleeve.
func TestLyricsTransportKeysPassThrough(t *testing.T) {
	lyLang(t, "en")
	tr := lyTracks()
	m, r, gen := lyOpen(t, tr, 10.5, true)
	m.SetLyricsSeekPrecise(true)
	m.SetLyrics(gen, lyDoc(t, lyChorusTTML, 200*time.Second))
	for _, k := range []string{"space", "left", "right", "n", "p"} {
		if m.Key(k, "") {
			t.Errorf("%s was taken by the Sleeve, want pass-through to the host", k)
		}
	}
	if !m.Key("l", "l") {
		t.Error("l was not taken for save")
	}
	if saves := recorded[SaveTrack](r); len(saves) != 1 {
		t.Fatalf("l saves=%v, want the current track saved once", saves)
	}
	if !m.Key("+", "+") {
		t.Error("+ was not taken inside the Sleeve")
	}
	if rates := recorded[Rate](r); len(rates) != 1 || !rates[0].Up {
		t.Fatalf("rates=%v, want one up", rates)
	}
}

// R7: untimed text scrolls manually, shows as unsynced and never jumps.
func TestLyricsPlainUnsynced(t *testing.T) {
	lyLang(t, "en")
	var b strings.Builder
	b.WriteString("<tt><body><div>")
	for i := range 40 {
		fmt.Fprintf(&b, "<p>plain line %d</p>", i)
	}
	b.WriteString("</div></body></tt>")
	tr := lyTracks()
	m, r, gen := lyOpen(t, tr, 30, true)
	m.SetLyrics(gen, lyDoc(t, b.String(), 200*time.Second))
	frame := lyFrame(m)
	if !strings.Contains(frame, "Unsynced") {
		t.Fatalf("plain mode does not say Unsynced:\n%s", frame)
	}
	if para, _ := m.lyricsActive(); para != -1 {
		t.Fatalf("plain active=%d, want none", para)
	}
	m.Key("down", "")
	if m.ly.scroll == 0 {
		t.Error("down did not scroll the plain text")
	}
	m.Key("enter", "")
	if jumps := recorded[LyricsJump](r); len(jumps) != 0 {
		t.Fatalf("Enter in plain mode sent %+v, want scroll only", jumps)
	}
	if hints := lyLines(m)[m.h-1]; strings.Contains(hints, "Enter") {
		t.Errorf("plain hints carry a jump hint: %q", hints)
	}
	if frame = lyFrame(m); !strings.Contains(frame, "Unsynced") {
		t.Errorf("plain mode lost its Unsynced mark after Enter:\n%s", frame)
	}
}

// R9: a track change clears the view at once and a late answer for the old
// occurrence — even a recurring track — cannot land.
func TestLyricsTrackChangeClears(t *testing.T) {
	lyLang(t, "en")
	tr := lyTracks()
	m, r, genA := lyOpen(t, tr, 10.5, true)
	m.SetLyrics(genA, lyDoc(t, lyChorusTTML, 200*time.Second))

	m.Now(tr[1].Key(), 3, true)
	if !m.LyricsOpen() || m.ly.doc != nil || !m.ly.loading {
		t.Fatalf("after switch to B: open=%v doc=%v loading=%v, want open/loading/cleared",
			m.LyricsOpen(), m.ly.doc != nil, m.ly.loading)
	}
	reqs := recorded[LyricsRequest](r)
	if len(reqs) != 2 || reqs[1].Key != tr[1].Key() || reqs[1].Gen == genA {
		t.Fatalf("requests=%+v, want a fresh one for B", reqs)
	}
	genB := reqs[1].Gen
	m.SetLyrics(genA, lyDoc(t, lyChorusTTML, 200*time.Second))
	if m.ly.doc != nil {
		t.Fatal("a late A result landed on B")
	}
	m.SetLyrics(genB, lyDoc(t, lyCuesTTML, 200*time.Second))
	if m.ly.doc == nil {
		t.Fatal("the B result was dropped")
	}

	// A again is a new occurrence: the first A generation stays stale.
	m.Now(tr[0].Key(), 1, true)
	reqs = recorded[LyricsRequest](r)
	m.SetLyrics(genA, lyDoc(t, lyChorusTTML, 200*time.Second))
	if m.ly.doc != nil || len(reqs) != 3 || reqs[2].Gen == genA {
		t.Errorf("recurring A accepted the first generation: doc=%v requests=%+v", m.ly.doc != nil, reqs)
	}

	// Closing while loading drops the late answer and asks nothing further.
	m.Key("t", "t")
	before := len(recorded[LyricsRequest](r))
	m.SetLyrics(reqs[2].Gen, lyDoc(t, lyChorusTTML, 200*time.Second))
	m.Now(tr[1].Key(), 1, true)
	if m.ly.doc != nil || m.LyricsOpen() {
		t.Error("a result landed after close")
	}
	if after := recorded[LyricsRequest](r); len(after) != before {
		t.Errorf("requests after close: %d, want %d", len(after), before)
	}
}

// R9: failures are distinct, only the temporary one retries on Enter, and the
// transport stays responsive while a lookup runs.
func TestLyricsFailures(t *testing.T) {
	lyLang(t, "en")
	tr := lyTracks()
	cases := []struct {
		kind LyricsErrorKind
		want string
	}{
		{LyricsErrMissing, "no lyrics found"},
		{LyricsErrInaccessible, "lyrics unavailable"},
		{LyricsErrTemporary, "temporarily unavailable"},
		{LyricsErrInstrumental, "instrumental"},
	}
	for _, c := range cases {
		m, r, gen := lyOpen(t, tr, 10, true)
		m.LyricsFailed(gen, c.kind)
		if frame := lyFrame(m); !strings.Contains(frame, c.want) {
			t.Errorf("kind %v: frame lacks %q:\n%s", c.kind, c.want, frame)
		}
		if c.kind != LyricsErrTemporary {
			continue
		}
		before := len(recorded[LyricsRequest](r))
		m.Key("enter", "")
		if reqs := recorded[LyricsRequest](r); len(reqs) != before+1 || !m.ly.loading {
			t.Fatalf("Enter on temporary failure: requests=%d loading=%v, want one retry", len(reqs), m.ly.loading)
		}
		m.Key("enter", "")
		if reqs := recorded[LyricsRequest](r); len(reqs) != before+1 {
			t.Fatalf("second Enter while loading: requests=%d, want still one retry", len(reqs))
		}
		if m.Key("space", "") {
			t.Error("space taken while loading, want pass-through")
		}
		if m.Key("n", "") {
			t.Error("n taken while loading, want pass-through")
		}
	}
}

// R10: control sequences in lyric text never reach the frame, breaks survive,
// and a resize while browsing keeps the selection and the hints on screen.
func TestLyricsSanitizeAndResize(t *testing.T) {
	lyLang(t, "ru")
	tr := lyTracks()
	m, _, gen := lyOpen(t, tr, 10.5, true)
	m.SetLyricsSeekPrecise(true)
	paras := []lyrics.Paragraph{{
		Fragments: []lyrics.Fragment{
			{Text: "Привет 世界 \x1b[31mred\x1b]8;;http://example.com\x07tail"},
			{Break: true},
			{Text: "вторая строка"},
		},
		Start: 10 * time.Second, End: 12 * time.Second, HasStart: true, HasEnd: true,
	}}
	for i := 1; i <= 10; i++ {
		paras = append(paras, lyrics.Paragraph{
			Fragments: []lyrics.Fragment{{Text: fmt.Sprintf("строка номер %d", i)}},
			Start:     time.Duration(10+10*i) * time.Second, End: time.Duration(12+10*i) * time.Second,
			HasStart: true, HasEnd: true,
		})
	}
	m.SetLyrics(gen, &lyrics.Document{Paragraphs: paras, Duration: 200 * time.Second})

	frame := lyFrame(m)
	for _, want := range []string{"Привет 世界", "red", "tail", "вторая строка"} {
		if !strings.Contains(frame, want) {
			t.Errorf("frame lacks %q:\n%s", want, frame)
		}
	}
	for _, bad := range []string{"[31m", "example.com", "\x1b]8"} {
		if strings.Contains(frame, bad) {
			t.Errorf("frame carries control junk %q:\n%s", bad, frame)
		}
	}
	breakRow := false
	for _, line := range lyLines(m) {
		if strings.Contains(line, "вторая строка") && !strings.Contains(line, "Привет") {
			breakRow = true
		}
	}
	if !breakRow {
		t.Errorf("the line break did not give the second part its own row:\n%s", frame)
	}

	for range 4 {
		m.Key("down", "")
	}
	sel := m.ly.sel
	m.SetSize(60, 16)
	if m.ly.sel != sel {
		t.Errorf("resize moved the selection %d -> %d", sel, m.ly.sel)
	}
	for i, line := range lyLines(m) {
		if n := len([]rune(line)); n > 60 {
			t.Errorf("row %d overflows 60 columns (%d runes): %q", i, n, line)
		}
		if w := ansi.StringWidth(line); w > 60 {
			t.Errorf("row %d overflows 60 columns (%d cells): %q", i, w, line)
		}
	}
	hints := lyLines(m)[m.h-1]
	if !strings.Contains(hints, "Enter") {
		t.Errorf("hints lost at 60x16: %q", hints)
	}
	docBefore := m.ly.doc
	m.SetCover(tr[0].Key(), plainCover())
	if m.ly.sel != sel || m.ly.doc != docBefore {
		t.Errorf("cover arrival reset the view: sel %d->%d doc changed=%v", sel, m.ly.sel, m.ly.doc != docBefore)
	}
}

// F5: repeated syncs of the same player sample must not re-anchor the
// vocals; interpolation runs on between fresh samples.
func TestLyricsRepeatedSyncDoesNotResetAnchor(t *testing.T) {
	lyLang(t, "en")
	tr := lyTracks()
	m, _, gen := lyOpen(t, tr, 10.0, true)
	m.SetLyrics(gen, lyDoc(t, `<tt><body><div>`+
		`<p begin="10s" end="11s"><span begin="10s" end="10.1s">aa</span><span begin="10.1s" end="10.5s">bb</span></p>`+
		`</div></body></tt>`, 200*time.Second))
	for range 6 {
		m.Now(tr[0].Key(), 10.0, true)
		m.Step(eventDT)
	}
	if pos := m.lyricsPos(); pos < 10.19 || pos > 10.21 {
		t.Fatalf("after six ticks on one sample pos=%v, want ~10.20", pos)
	}
	if _, frag := m.lyricsActive(); frag != 1 {
		t.Fatalf("at ~10.20 frag=%d, want the second fragment", frag)
	}
	m.Now(tr[0].Key(), 10.05, true)
	if pos := m.lyricsPos(); pos < 10.04 || pos > 10.06 {
		t.Fatalf("fresh correction sample pos=%v, want ~10.05", pos)
	}
	if _, frag := m.lyricsActive(); frag != 0 {
		t.Fatalf("after correction to 10.05 frag=%d, want the first fragment", frag)
	}
}

// F6: a jump follows only after the host confirms it; a refusal keeps the
// selection, clears the pending jump and shows a localized failure.
func TestLyricsJumpRefusedKeepsBrowse(t *testing.T) {
	lyLang(t, "en")
	tr := lyTracks()
	m, r, gen := lyOpen(t, tr, 13.5, true)
	m.SetLyricsSeekPrecise(true)
	m.SetLyrics(gen, lyDoc(t, lyCuesTTML, 200*time.Second))
	m.Key("down", "")
	if got, _ := m.lyricsTarget(m.ly.sel); got != 14*time.Second {
		t.Fatalf("selected=%v, want 14s", got)
	}
	m.Key("enter", "")
	jumps := recorded[LyricsJump](r)
	if len(jumps) != 1 || jumps[0].Seq == 0 {
		t.Fatalf("jumps=%+v, want one sequenced jump", jumps)
	}
	seq := jumps[0].Seq
	m.Now(tr[0].Key(), 13.5, true)
	m.Now(tr[0].Key(), 13.9, true)
	if !m.ly.browse {
		t.Fatal("follow returned before the host confirmed the jump")
	}
	m.LyricsJumpDone(tr[0].Key(), gen, seq+9, false)
	if !m.ly.hasPend || m.ly.jumpErr {
		t.Fatal("a stale jump result settled the pending jump")
	}
	m.LyricsJumpDone(tr[0].Key(), gen, seq, false)
	if m.ly.hasPend {
		t.Error("pending jump survived its refusal")
	}
	if !m.ly.browse {
		t.Fatal("refusal dropped the browse selection")
	}
	if got, _ := m.lyricsTarget(m.ly.sel); got != 14*time.Second {
		t.Errorf("selection after refusal=%v, want 14s retained", got)
	}
	if frame := lyFrame(m); !strings.Contains(frame, "jump refused") {
		t.Errorf("frame lacks the localized refusal:\n%s", frame)
	}
	m.Key("enter", "")
	jumps = recorded[LyricsJump](r)
	if len(jumps) != 2 {
		t.Fatalf("retry jumps=%d, want a second dispatch", len(jumps))
	}
	m.LyricsJumpDone(tr[0].Key(), gen, jumps[1].Seq, true)
	if m.ly.browse {
		t.Error("confirmed retry did not return to follow")
	}
}

// F2: a playhead already near the target is not confirmation — browsing
// survives proximity samples and ends only on the correlated outcome.
func TestLyricsJumpNearTargetWaitsForOutcome(t *testing.T) {
	lyLang(t, "en")
	tr := lyTracks()
	m, r, gen := lyOpen(t, tr, 13.5, true)
	m.SetLyricsSeekPrecise(true)
	m.SetLyrics(gen, lyDoc(t, lyCuesTTML, 200*time.Second))
	m.Key("down", "")
	if got, _ := m.lyricsTarget(m.ly.sel); got != 14*time.Second {
		t.Fatalf("selected=%v, want 14s", got)
	}
	m.Key("enter", "")
	jumps := recorded[LyricsJump](r)
	if len(jumps) != 1 {
		t.Fatalf("jumps=%+v, want one", jumps)
	}
	seq := jumps[0].Seq
	for _, pos := range []float64{13.5, 13.9, 14.0, 14.2} {
		m.Now(tr[0].Key(), pos, true)
		if !m.ly.browse {
			t.Fatalf("proximity sample at %v ended browsing without an outcome", pos)
		}
	}
	if frame := lyFrame(m); !strings.Contains(frame, "›") {
		t.Errorf("cursor lost before confirmation:\n%s", frame)
	}
	m.LyricsJumpDone(tr[0].Key(), gen, seq+9, true)
	if !m.ly.browse {
		t.Fatal("a stale outcome ended browsing")
	}
	m.LyricsJumpDone(tr[0].Key(), gen, seq, true)
	if m.ly.browse {
		t.Error("the correlated confirmation did not return to follow")
	}
}

// F8: a scene reset keeps the precise-seek capability, so line jumps
// stay offered on the next track of the same engine session. (r in the
// player opens the agent palette now, so drive the reset directly.)
func TestLyricsResetKeepsPreciseSeek(t *testing.T) {
	lyLang(t, "en")
	tr := lyTracks()
	m, r, gen := lyOpen(t, tr, 10.5, true)
	m.SetLyricsSeekPrecise(true)
	m.SetLyrics(gen, lyDoc(t, lyChorusTTML, 200*time.Second))

	m.reset()
	if !m.ly.precise {
		t.Fatal("precise seek lost across the scene reset")
	}
	m.JumpPlay(tr, 0, 10.5)
	m.Now(tr[0].Key(), 10.5, true)
	m.Key("t", "t")
	reqs := recorded[LyricsRequest](r)
	m.SetLyrics(reqs[len(reqs)-1].Gen, lyDoc(t, lyChorusTTML, 200*time.Second))
	m.Key("down", "")
	m.Key("down", "")
	m.Key("enter", "")
	jumps := recorded[LyricsJump](r)
	if len(jumps) != 1 || jumps[0].Pos != 102*time.Second {
		t.Fatalf("jumps after reset=%+v, want one to 102s", jumps)
	}
}

func TestLyricsSleeveScreenshots(t *testing.T) {
	shot := func(lang, active, ttml string) {
		t.Helper()
		lyLang(t, lang)
		tr := lyTracks()
		m, _, gen := lyOpen(t, tr, 14.0, true)
		m.SetCover(tr[0].Key(), plainCover())
		m.SetLyricsSeekPrecise(true)
		m.SetLyrics(gen, lyDoc(t, ttml, 200*time.Second))
		m.Step(1.0 / 60)
		if !strings.Contains(lyFrame(m), active) {
			t.Fatalf("%s: missing active line %q", lang, active)
		}
		var image struct {
			XMLName xml.Name `xml:"svg"`
			Text    []string `xml:"text"`
		}
		if err := xml.Unmarshal([]byte(m.render().svg()), &image); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(strings.Join(image.Text, ""), strings.ReplaceAll(active, " ", "")) {
			t.Fatalf("%s: active line missing from screenshot", lang)
		}
	}
	shot("en", "second line", lyCuesTTML)
	shot("ru", "вторая строка хора", `<tt><body><div>`+
		`<p begin="10s" end="14s">первая строка луны</p>`+
		`<p begin="14s" end="16s">вторая строка хора</p>`+
		`<p begin="18.5s" end="20s">третья строка эха</p>`+
		`</div></body></tt>`)
}

// F11: wide runes wrap and paint by display cells, so no rendered row is
// wider than the terminal.
func TestLyricsWideRunesWrapByCells(t *testing.T) {
	lyLang(t, "en")
	tr := lyTracks()
	m, _, gen := lyOpen(t, tr, 10.5, true)
	long := strings.Repeat("世界", 30)
	m.SetLyrics(gen, lyDoc(t, `<tt><body><div><p begin="10s" end="20s">`+long+`</p></div></body></tt>`, 200*time.Second))
	m.SetSize(60, 16)
	frame := lyFrame(m)
	if !strings.Contains(frame, "世界") {
		t.Fatalf("wide words missing from the frame:\n%s", frame)
	}
	for i, line := range lyLines(m) {
		if w := ansi.StringWidth(line); w > 60 {
			t.Errorf("row %d width=%d cells, want <=60: %q", i, w, line)
		}
	}
}
