package stage

import (
	"math"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/oglenyaboss/aux-player/internal/lyrics"
)

// LyricsRequest asks the host to fetch the lyrics of the track occurrence it
// names: Key is the stage track key and Gen the occurrence generation the host
// echoes back through SetLyrics or LyricsFailed. The host owns the cancellable
// lookup behind it; a newer request supersedes an older one.
type LyricsRequest struct {
	Key string
	Gen uint64
}

// LyricsClosed tells the host the lyrics view closed: the host cancels the
// lookup named by Key and Gen instead of answering it later.
type LyricsClosed struct {
	Key string
	Gen uint64
}

// LyricsJump asks the host to move playback to Pos, the absolute authored
// start of the browsed line of the occurrence named by Key and Gen. The host
// runs it through the same latest-wins seek sequence as the arrow seeks and
// only the player reports back, through Now, whether it landed.
type LyricsJump struct {
	Key string
	Gen uint64
	Seq uint64
	Pos time.Duration
}

// LyricsErrorKind is how a failed lyrics lookup is named on screen. Only
// LyricsErrInstrumental is positive evidence that the recording has no words;
// the host maps its provider errors onto the other kinds.
type LyricsErrorKind int

const (
	LyricsErrNone LyricsErrorKind = iota
	LyricsErrMissing
	LyricsErrInaccessible
	LyricsErrTemporary
	LyricsErrInstrumental
)

// lyricsView is the open Sleeve: the document of one track occurrence, the
// follow/browsing state over it and the freshest player sample the vocals
// anchor on. It never drives the scene's own position clock.
type lyricsView struct {
	open    bool
	key     string
	gen     uint64
	doc     *lyrics.Document
	loading bool
	errKind LyricsErrorKind
	precise bool

	browse bool
	sel    int // paragraph the cursor sits on; -1 unless browsing
	scroll int // plain mode: first visible wrapped row
	scrolP int // plain mode: paragraph at the top of the scroll, for resize
	lastW  int // plain mode: text width the scroll was computed at, 0 = unset

	anchorPos float64
	anchorT   float64
	anchorSet bool
	playing   bool

	samplePos     float64
	samplePlaying bool
	sampleSet     bool

	pendPos time.Duration
	pendSeq uint64
	hasPend bool
	pendOld []time.Duration
	jumpErr bool
}

func (m *Model) LyricsOpen() bool { return m.ly.open }

// SetLyricsSeekPrecise records whether the active backend can land a jump on
// the authored line. Without it the stage still reads and follows, but offers
// no jump hint and dispatches none. SelfPlay always can.
func (m *Model) SetLyricsSeekPrecise(on bool) { m.ly.precise = on }

func (m *Model) lyricsSeekPrecise() bool { return m.o.SelfPlay || m.ly.precise }

// SetLyrics delivers the document for the occurrence named by gen; a stale
// generation, a closed view or a second answer for a loaded occurrence is
// dropped. The text is sanitized on the way in.
func (m *Model) SetLyrics(gen uint64, doc *lyrics.Document) {
	if !m.ly.open || gen != m.ly.gen || m.ly.doc != nil {
		return
	}
	m.ly.loading = false
	m.ly.errKind = LyricsErrNone
	clean := sanitizeLyrics(doc)
	if clean == nil || len(clean.Paragraphs) == 0 {
		m.ly.errKind = LyricsErrMissing
		return
	}
	m.ly.doc = clean
	m.ly.browse = false
	m.ly.sel = -1
	m.ly.jumpErr = false
	m.ly.scroll, m.ly.scrolP, m.ly.lastW = 0, -1, 0
}

// LyricsJumpDone settles a pending jump: ok is the host's correlated
// outcome for this exact sequence (the player presented the jump, or it
// failed), never dispatch acceptance or a nearby playhead sample. Only a
// confirmed outcome returns to following; a failure keeps the selection
// and asks for a retry.
func (m *Model) LyricsJumpDone(key string, gen, seq uint64, ok bool) {
	if !m.ly.open || !m.ly.hasPend || key != m.ly.key || gen != m.ly.gen || seq != m.ly.pendSeq {
		return
	}
	m.ly.hasPend = false
	m.ly.pendOld = nil
	if !ok {
		m.ly.jumpErr = true
		return
	}
	m.ly.browse = false
	m.ly.sel = -1
	m.ly.jumpErr = false
}

func (v *lyricsView) pendLanded(pos float64) bool {
	t := v.pendPos.Seconds()
	return pos >= t-0.6 && pos <= t+2.5
}

func (v *lyricsView) pendOldLanded(pos float64) bool {
	for _, t := range v.pendOld {
		s := t.Seconds()
		if pos >= s-0.6 && pos <= s+2.5 {
			return true
		}
	}
	return false
}

func (m *Model) ClearLyricsOccurrence() {
	m.ly.doc = nil
	m.ly.loading = m.ly.open
	m.ly.errKind = LyricsErrNone
	m.ly.browse = false
	m.ly.sel = -1
	m.ly.scroll, m.ly.scrolP, m.ly.lastW = 0, -1, 0
	m.ly.hasPend = false
	m.ly.jumpErr = false
	m.ly.anchorPos = 0
	m.ly.anchorT = m.t
	m.ly.anchorSet = false
	m.ly.playing = m.playing
	m.ly.sampleSet = false
}

// LyricsFailed delivers a failed lookup for the occurrence named by gen,
// under the same guards as SetLyrics.
func (m *Model) LyricsFailed(gen uint64, kind LyricsErrorKind) {
	if !m.ly.open || gen != m.ly.gen || m.ly.doc != nil {
		return
	}
	m.ly.loading = false
	if kind <= LyricsErrNone || kind > LyricsErrInstrumental {
		kind = LyricsErrTemporary
	}
	m.ly.errKind = kind
}

func sanitizeLyrics(doc *lyrics.Document) *lyrics.Document {
	if doc == nil {
		return nil
	}
	out := &lyrics.Document{Duration: doc.Duration}
	for _, p := range doc.Paragraphs {
		np := lyrics.Paragraph{Start: p.Start, End: p.End, HasStart: p.HasStart, HasEnd: p.HasEnd}
		for _, fr := range p.Fragments {
			nf := fr
			nf.Text = sanitizeLyricText(fr.Text)
			np.Fragments = append(np.Fragments, nf)
		}
		if strings.TrimSpace(np.Text()) != "" {
			out.Paragraphs = append(out.Paragraphs, np)
		}
	}
	return out
}

// sanitizeLyricText strips ANSI/OSC escape sequences and control runes from
// lyric text, keeping line breaks and tabs as spaces collapse.
func sanitizeLyricText(s string) string {
	r := []rune(s)
	var b strings.Builder
	b.Grow(len(r))
	for i := 0; i < len(r); i++ {
		c := r[i]
		if c == 0x1b {
			if i+1 < len(r) && r[i+1] == '[' {
				i += 2
				for i < len(r) {
					fin := r[i] >= 0x40 && r[i] <= 0x7e
					i++
					if fin {
						break
					}
				}
				i--
				continue
			}
			if i+1 < len(r) && r[i+1] == ']' {
				i += 2
				for i < len(r) && r[i] != 0x07 {
					if r[i] == 0x1b && i+1 < len(r) && r[i+1] == '\\' {
						i++
						break
					}
					i++
				}
				continue
			}
			i++ // drop the escape and the rune it introduces
			continue
		}
		switch {
		case c == '\n':
			b.WriteByte('\n')
		case c == '\t':
			b.WriteByte(' ')
		case unicode.IsControl(c):
			// dropped
		default:
			b.WriteRune(c)
		}
	}
	return b.String()
}

func (m *Model) toggleLyrics() {
	if m.ly.open {
		m.closeLyrics()
		return
	}
	if m.ph != PhPlay || len(m.queue) == 0 {
		return
	}
	tk := m.curTrack()
	if m.ly.key != tk.Key() {
		m.lyricsOnTrack(tk.Key())
	}
	m.ly.open = true
	m.help = false
	m.recentOpen = false
	m.ly.browse = false
	m.ly.sel = -1
	if m.ly.doc == nil && !m.ly.loading {
		m.ly.loading = true
		m.ly.errKind = LyricsErrNone
		m.send(LyricsRequest{Key: tk.Key(), Gen: m.ly.gen})
	}
}

func (m *Model) closeLyrics() {
	if !m.ly.open {
		return
	}
	m.ly.open = false
	m.ly.loading = false
	m.ly.browse = false
	m.ly.sel = -1
	m.ly.hasPend = false
	m.ly.jumpErr = false
	m.send(LyricsClosed{Key: m.ly.key, Gen: m.ly.gen})
}

// lyricsOnTrack moves the view to a new occurrence of a track: the document,
// the cursor and a pending jump of the old one are cleared at once, and an
// open view asks the host for the new track's lyrics under a fresh generation.
func (m *Model) lyricsOnTrack(key string) {
	if key == "" || key == m.ly.key {
		return
	}
	wasOpen := m.ly.open
	m.ly.key = key
	m.ly.gen++
	m.ly.doc = nil
	m.ly.loading = false
	m.ly.errKind = LyricsErrNone
	m.ly.browse = false
	m.ly.sel = -1
	m.ly.scroll, m.ly.scrolP, m.ly.lastW = 0, -1, 0
	m.ly.hasPend = false
	m.ly.jumpErr = false
	m.ly.anchorPos = 0
	m.ly.anchorT = m.t
	m.ly.anchorSet = false
	m.ly.playing = m.playing
	m.ly.sampleSet = false
	if wasOpen {
		m.ly.loading = true
		m.send(LyricsRequest{Key: key, Gen: m.ly.gen})
	}
}

func (m *Model) lyricsResized() { m.ly.lastW = 0 }

// lyricsRestart drops the anchor and a pending jump when the scene (re)starts
// a track; a document of the same key stays valid for the new start.
func (m *Model) lyricsRestart() {
	if m.ly.key == "" {
		return
	}
	m.ly.anchorPos = 0
	m.ly.anchorT = m.t
	m.ly.anchorSet = true
	m.ly.hasPend = false
	m.ly.jumpErr = false
	m.ly.sampleSet = false
}

func (m *Model) lyricsAnchorTo(pos float64) {
	m.ly.anchorPos = pos
	m.ly.anchorT = m.t
	m.ly.anchorSet = true
	m.ly.samplePos = pos
	m.ly.samplePlaying = m.playing
	m.ly.sampleSet = true
}

// lyricsNow anchors the vocals on a fresh player sample. It reports whether
// the visible line changed, so a paused frame refreshes on discontinuity.
func (m *Model) lyricsNow(key string, pos float64, playing bool) bool {
	if key == "" {
		return false
	}
	prevAt := time.Duration(m.lyricsPos() * float64(time.Second))
	prevPara, _ := m.lyricsActiveAt(prevAt)
	if key != m.ly.key {
		m.lyricsOnTrack(key)
	}
	if m.ly.sampleSet && m.ly.samplePos == pos && m.ly.samplePlaying == playing {
		return false
	}
	if m.ly.hasPend {
		switch {
		case m.ly.pendLanded(pos), m.ly.pendOldLanded(pos):
			// Near the target is not confirmation: follow returns only on
			// the correlated outcome in LyricsJumpDone. A superseded
			// jump landing first is not a newer seek either: its
			// position update must not drop the pending sequence.
		case math.Abs(pos-prevAt.Seconds()) > 1.5:
			m.ly.hasPend = false
			m.ly.pendOld = nil
		}
	}
	m.ly.anchorPos = pos
	m.ly.anchorT = m.t
	m.ly.anchorSet = true
	m.ly.samplePos = pos
	m.ly.samplePlaying = playing
	m.ly.sampleSet = true
	m.ly.playing = playing
	if !m.ly.open || m.ly.doc == nil {
		return false
	}
	para, _ := m.lyricsActiveAt(time.Duration(pos * float64(time.Second)))
	return para != prevPara
}

// lyricsPos is the playhead the vocals follow: the freshest player sample,
// extrapolated only while actually playing and only up to the next sample's
// due. In SelfPlay the scene's own position is the sample.
func (m *Model) lyricsPos() float64 {
	if m.o.SelfPlay {
		return m.pos
	}
	if !m.ly.anchorSet {
		return m.pos
	}
	pos := m.ly.anchorPos
	if m.ly.playing {
		pos += math.Min(max(0, m.t-m.ly.anchorT), 1.0)
	}
	if pos < 0 {
		pos = 0
	}
	if d := m.lyricsDur().Seconds(); d > 0 && pos > d {
		pos = d
	}
	return pos
}

func (m *Model) lyricsDur() time.Duration {
	if m.ph == PhPlay && len(m.queue) > 0 && m.cur >= 0 && m.cur < len(m.queue) &&
		m.curTrack().Key() == m.ly.key {
		if d := m.curTrack().Dur; d > 0 {
			return time.Duration(d * float64(time.Second))
		}
	}
	if m.ly.doc != nil {
		return m.ly.doc.Duration
	}
	return 0
}

func (m *Model) lyricsActiveAt(at time.Duration) (int, int) {
	if m.ly.doc == nil {
		return -1, -1
	}
	para := m.ly.doc.ActiveParagraph(at, m.lyricsDur())
	if para < 0 {
		return -1, -1
	}
	return para, m.ly.doc.Paragraphs[para].ActiveFragment(at, m.lyricsDur())
}

func (m *Model) lyricsActive() (int, int) {
	return m.lyricsActiveAt(time.Duration(m.lyricsPos() * float64(time.Second)))
}

// lyricsGroups lists the paragraph leading each distinct seek target, in
// target order: paragraphs sharing a start are one navigation stop.
func (m *Model) lyricsGroups() []int {
	if m.ly.doc == nil {
		return nil
	}
	dur := m.lyricsDur()
	seen := map[time.Duration]bool{}
	var leaders []int
	for i := range m.ly.doc.Paragraphs {
		t, ok := m.ly.doc.Paragraphs[i].SeekTarget(dur)
		if ok && !seen[t] {
			seen[t] = true
			leaders = append(leaders, i)
		}
	}
	slices.SortStableFunc(leaders, func(a, b int) int {
		ta, _ := m.ly.doc.Paragraphs[a].SeekTarget(dur)
		tb, _ := m.ly.doc.Paragraphs[b].SeekTarget(dur)
		switch {
		case ta < tb:
			return -1
		case ta > tb:
			return 1
		}
		return 0
	})
	return leaders
}

func (m *Model) lyricsTarget(para int) (time.Duration, bool) {
	if m.ly.doc == nil || para < 0 || para >= len(m.ly.doc.Paragraphs) {
		return 0, false
	}
	return m.ly.doc.Paragraphs[para].SeekTarget(m.lyricsDur())
}

func (m *Model) lyricsLeaderOf(para int) int {
	t, ok := m.lyricsTarget(para)
	if !ok {
		return -1
	}
	for _, l := range m.lyricsGroups() {
		if lt, lok := m.lyricsTarget(l); lok && lt == t {
			return l
		}
	}
	return -1
}

// lyricsKey handles the keys the Sleeve owns while it is open. Transport keys
// pass through to the host (second result), the rest falls through to the
// player screen (both false) — l still saves the playing track there.
func (m *Model) lyricsKey(k string) (handled, pass bool) {
	switch k {
	case "t":
		m.closeLyrics()
		return true, false
	case "esc":
		if m.ly.browse {
			m.ly.browse = false
			m.ly.sel = -1
			m.ly.hasPend = false
			m.ly.jumpErr = false
		} else {
			m.closeLyrics()
		}
		return true, false
	case "up", "k":
		m.lyricsMove(-1)
		return true, false
	case "down", "j":
		m.lyricsMove(1)
		return true, false
	case "enter":
		m.lyricsEnter()
		return true, false
	case "space", " ", "n", "p", "left", "right":
		if !m.o.SelfPlay {
			return false, true
		}
		return false, false
	case "h":
		m.closeLyrics()
		return false, false
	}
	return false, false
}

func (m *Model) lyricsMove(dir int) {
	m.ly.jumpErr = false
	if m.ly.doc == nil || m.ly.errKind != LyricsErrNone {
		return
	}
	leaders := m.lyricsGroups()
	if len(leaders) == 0 {
		L := m.lyricsLayout()
		rows := m.lyricsRows(L.textW)
		top := min(max(m.ly.scroll+dir, 0), max(0, len(rows)-L.viewH))
		m.ly.scroll = top
		if top < len(rows) {
			m.ly.scrolP = rows[top].para
		}
		return
	}
	if !m.ly.browse {
		m.ly.browse = true
		active, _ := m.lyricsActive()
		m.ly.sel = lyricsBrowseFrom(m.ly.doc, m.lyricsDur(), leaders, active, dir)
		return
	}
	leader := m.lyricsLeaderOf(m.ly.sel)
	idx := max(slices.Index(leaders, leader), 0)
	m.ly.sel = leaders[min(max(idx+dir, 0), len(leaders)-1)]
}

// lyricsBrowseFrom picks the first browse stop from the following line: the
// next or previous distinct target around the active paragraph's start,
// clamped at the edges.
func lyricsBrowseFrom(doc *lyrics.Document, dur time.Duration, leaders []int, active, dir int) int {
	if active < 0 || active >= len(doc.Paragraphs) {
		return leaders[0]
	}
	start, ok := doc.Paragraphs[active].EffectiveStart()
	if !ok {
		if dir > 0 {
			return leaders[0]
		}
		return leaders[len(leaders)-1]
	}
	if dir > 0 {
		for _, l := range leaders {
			if t, tok := doc.Paragraphs[l].SeekTarget(dur); tok && t > start {
				return l
			}
		}
	} else {
		for i := len(leaders) - 1; i >= 0; i-- {
			if t, tok := doc.Paragraphs[leaders[i]].SeekTarget(dur); tok && t < start {
				return leaders[i]
			}
		}
	}
	for _, l := range leaders {
		if t, tok := doc.Paragraphs[l].SeekTarget(dur); tok && t == start {
			return l
		}
	}
	if dir > 0 {
		return leaders[0]
	}
	return leaders[len(leaders)-1]
}

func (m *Model) lyricsEnter() {
	if m.ly.errKind == LyricsErrTemporary && m.ly.doc == nil && !m.ly.loading {
		m.ly.loading = true
		m.ly.errKind = LyricsErrNone
		m.send(LyricsRequest{Key: m.ly.key, Gen: m.ly.gen})
		return
	}
	if !m.ly.browse || m.ly.doc == nil || m.ly.errKind != LyricsErrNone {
		return
	}
	target, ok := m.lyricsTarget(m.ly.sel)
	if !ok || !m.lyricsSeekPrecise() {
		return
	}
	if m.o.SelfPlay {
		m.pos = target.Seconds()
		m.ly.anchorPos = m.pos
		m.ly.anchorT = m.t
		m.ly.anchorSet = true
		m.ly.samplePos = m.pos
		m.ly.samplePlaying = m.playing
		m.ly.sampleSet = true
		m.ly.playing = m.playing
		m.ly.browse = false
		m.ly.sel = -1
		m.ly.hasPend = false
		m.ly.jumpErr = false
		return
	}
	if m.ly.hasPend {
		m.ly.pendOld = append(m.ly.pendOld, m.ly.pendPos)
	} else {
		m.ly.pendOld = nil
	}
	m.ly.pendSeq++
	m.send(LyricsJump{Key: m.ly.key, Gen: m.ly.gen, Seq: m.ly.pendSeq, Pos: target})
	m.ly.pendPos = target
	m.ly.hasPend = true
	m.ly.jumpErr = false
}

type lyricsLayout struct {
	margin          int
	coverX, coverY  int
	coverW, coverH  int
	textX, textW    int
	textY, viewH    int
	statusY, hintsY int
}

// lyricsLayout is the Sleeve geometry: the cover with its title, artist,
// clock and progress in the left column, a stable reading area beside it and
// the status and hints rows pinned at the bottom.
func (m *Model) lyricsLayout() lyricsLayout {
	w, h := m.w, m.h
	margin := 3
	gap := 3
	if w < 50 {
		margin = 1
		gap = 2
	}
	top := 2
	if h < 10 {
		top = 1
	}
	L := lyricsLayout{margin: margin, coverX: margin, coverY: top,
		textY: top, statusY: h - 2, hintsY: h - 1}
	L.viewH = max(1, L.statusY-top)
	var coverW, coverH int
	if w >= 64 && h >= 16 {
		coverH = min(22, max(3, h-9))
		coverW = 2 * coverH
		if maxW := (w - 2*margin - gap) * 2 / 5; coverW > maxW {
			coverW = max(2, maxW-maxW%2)
			coverH = max(1, coverW/2)
		}
	} else {
		coverH = max(3, min(8, h-9))
		coverW = 2 * coverH
		if maxW := w - 2*margin - gap; coverW > maxW {
			coverW = max(2, maxW-maxW%2)
			coverH = max(1, coverW/2)
		}
	}
	L.coverW, L.coverH = coverW, coverH
	L.textX = L.coverX + coverW + gap
	L.textW = w - L.textX - margin
	if L.textW < 10 { // narrow windows: the reading area takes the full width under the column
		L.textX = margin
		L.textW = max(1, w-2*margin)
		L.textY = min(top+coverH+5, L.statusY)
		L.viewH = max(1, L.statusY-L.textY+1)
	}
	return L
}

type lyRune struct {
	r    rune
	frag int
	bg   bool
}

type lyRow struct {
	para  int
	runes []lyRune
	first bool
}

// lyricsRows wraps every paragraph of the document at width into styled rows;
// wrapped continuations and simultaneous paragraphs keep their paragraph, so
// one target never splits into two stops.
func (m *Model) lyricsRows(width int) []lyRow {
	if m.ly.doc == nil || width <= 0 {
		return nil
	}
	var rows []lyRow
	for pi := range m.ly.doc.Paragraphs {
		p := &m.ly.doc.Paragraphs[pi]
		var lines [][]lyRune
		cur := []lyRune{}
		flush := func() {
			lines = append(lines, cur)
			cur = []lyRune{}
		}
		for fi, fr := range p.Fragments {
			if fr.Break {
				flush()
				continue
			}
			for _, r := range fr.Text {
				switch r {
				case '\n':
					flush()
				case '\t':
					cur = append(cur, lyRune{' ', fi, fr.Background})
				default:
					if !unicode.IsControl(r) {
						cur = append(cur, lyRune{r, fi, fr.Background})
					}
				}
			}
		}
		flush()
		for len(lines) > 0 && len(lines[len(lines)-1]) == 0 {
			lines = lines[:len(lines)-1]
		}
		if len(lines) == 0 {
			lines = [][]lyRune{{}}
		}
		first := true
		for _, line := range lines {
			for _, wr := range wrapLyRunes(line, width) {
				rows = append(rows, lyRow{para: pi, runes: wr, first: first})
				first = false
			}
		}
	}
	return rows
}

func lyCells(rs []lyRune) int {
	n := 0
	for _, r := range rs {
		n += runeCells(r.r)
	}
	return n
}

func wrapLyRunes(line []lyRune, width int) [][]lyRune {
	if len(line) == 0 {
		return [][]lyRune{{}}
	}
	if width < 1 {
		width = 1
	}
	var out [][]lyRune
	for i := 0; i < len(line); {
		start := i
		w := 0
		for i < len(line) {
			cw := runeCells(line[i].r)
			if w > 0 && w+cw > width {
				break
			}
			i++
			w += cw
		}
		chunk := line[start:i]
		if i >= len(line) {
			out = append(out, chunk)
			break
		}
		sp := -1
		for j := len(chunk) - 1; j > 0; j-- {
			if chunk[j].r == ' ' {
				sp = j
				break
			}
		}
		if sp > 0 {
			out = append(out, trimLyTrailing(chunk[:sp]))
			i = start + sp + 1
			for i < len(line) && line[i].r == ' ' {
				i++
			}
		} else {
			out = append(out, chunk)
		}
	}
	if len(out) == 0 {
		out = [][]lyRune{{}}
	}
	return out
}

func trimLyTrailing(rs []lyRune) []lyRune {
	for len(rs) > 0 && rs[len(rs)-1].r == ' ' {
		rs = rs[:len(rs)-1]
	}
	return rs
}

func (m *Model) drawLyrics(f *fb) {
	tk := m.curTrack()
	L := m.lyricsLayout()
	m.drawCover(f, playGeom{cx: L.coverX, cy: L.coverY, cw: L.coverW, ch: L.coverH}, tk, nil, 1)

	titleY := L.coverY + L.coverH + 1
	if titleY+3 <= L.statusY {
		f.textS(L.coverX, titleY, trunc(sanitizeLyricText(tk.Title), L.coverW), m.th.text, true, false)
		f.text(L.coverX, titleY+1, trunc(sanitizeLyricText(tk.Artist), L.coverW), m.th.a2)
		pos := m.lyricsPos()
		mark := "❚❚"
		if m.playing || m.o.SelfPlay {
			mark = "▶"
		}
		clock := mark + " " + fmtDur(pos) + " / " + fmtDur(m.lyricsDur().Seconds())
		if tk.Dur > 0 && m.ly.key == tk.Key() {
			clock = mark + " " + fmtDur(pos) + " / " + fmtDur(tk.Dur)
		}
		f.text(L.coverX, titleY+2, trunc(clock, L.coverW), m.th.text)
		frac := 0.0
		if d := m.lyricsDur().Seconds(); d > 0 {
			frac = clamp01(pos / d)
		}
		for i := range L.coverW {
			ch, c := '─', m.th.dim.mul(0.55)
			if float64(i)/float64(L.coverW) < frac {
				ch, c = '━', m.th.a1
			}
			f.put(L.coverX+i, titleY+3, ch, c)
		}
		f.style(L.coverX+min(L.coverW-1, int(frac*float64(L.coverW))), titleY+3, '●', m.th.text, true, false)
	}

	if m.ly.doc == nil {
		msg := m.lyricsStateText()
		if msg != "" {
			x := L.textX + max(0, (L.textW-cellsWidth(msg))/2)
			f.fade(x, L.textY+L.viewH/2, trunc(msg, L.textW), m.th.dim.lerp(m.th.text, 0.6), 1, false)
		}
	} else {
		m.drawLyricsText(f, L)
	}
	m.drawLyricsStatus(f, L)
	m.drawLyricsHints(f, L)
	m.drawToasts(f)
}

func (m *Model) lyricsStateText() string {
	switch {
	case m.ly.loading:
		return tr("ищу слова…", "looking up lyrics…")
	case m.ly.errKind == LyricsErrInstrumental:
		return tr("инструментальная версия — слов нет", "instrumental — no lyrics")
	case m.ly.errKind == LyricsErrInaccessible:
		return tr("слова недоступны — проверь вход в Apple Music", "lyrics unavailable — check your Apple Music sign-in")
	case m.ly.errKind == LyricsErrTemporary:
		return tr("слова временно недоступны — enter повторить", "lyrics temporarily unavailable — enter to retry")
	case m.ly.errKind == LyricsErrMissing:
		return tr("слова не нашлись", "no lyrics found")
	}
	return tr("ищу слова…", "looking up lyrics…")
}

func (m *Model) drawLyricsText(f *fb, lay lyricsLayout) {
	rows := m.lyricsRows(lay.textW)
	if len(rows) == 0 {
		return
	}
	leaders := m.lyricsGroups()
	plain := len(leaders) == 0
	active, activeFrag := m.lyricsActive()
	if plain {
		active, activeFrag = -1, -1
	}
	var selTarget time.Duration
	selOK := false
	if m.ly.browse {
		selTarget, selOK = m.lyricsTarget(m.ly.sel)
	}

	focus := -1
	switch {
	case plain:
		// the scroll below is the focus
	case m.ly.browse:
		focus = m.ly.sel
	case active >= 0:
		focus = active
	default:
		focus = m.lyricsUpcoming(m.lyricsPos())
	}

	top := 0
	if plain {
		if m.ly.lastW != lay.textW {
			m.ly.lastW = lay.textW
			if m.ly.scrolP >= 0 {
				for i, r := range rows {
					if r.para >= m.ly.scrolP {
						m.ly.scroll = i
						break
					}
				}
			}
		}
		top = min(max(m.ly.scroll, 0), max(0, len(rows)-lay.viewH))
		m.ly.scroll = top
		if top < len(rows) {
			m.ly.scrolP = rows[top].para
		}
	} else {
		focusRow := 0
		for i, r := range rows {
			if r.para == focus {
				focusRow = i
				break
			}
		}
		top = min(max(focusRow-lay.viewH/2, 0), max(0, len(rows)-lay.viewH))
	}

	visible := rows[top:min(len(rows), top+lay.viewH)]
	startY := lay.textY
	if len(rows) <= lay.viewH {
		startY += (lay.viewH - len(rows)) / 2
	}
	for vi, row := range visible {
		y := startY + vi
		if y > lay.statusY-1 || y >= f.h {
			break
		}
		_, rowSel := m.lyricsTarget(row.para)
		isSelGroup := m.ly.browse && selOK && rowSel
		if isSelGroup {
			if t, _ := m.lyricsTarget(row.para); t != selTarget {
				isSelGroup = false
			}
		}
		if m.ly.browse && rowSel && row.para == m.ly.sel && row.first {
			f.style(lay.textX-2, y, '›', m.th.a1, true, false)
			tstr := fmtDur(selTarget.Seconds())
			if tx := lay.textX + lay.textW - cellsWidth(tstr); tx > lay.textX+lyCells(row.runes)+1 {
				f.text(tx, y, tstr, m.th.a1)
			}
		}
		cx := lay.textX
		for _, lr := range row.runes {
			cw := runeCells(lr.r)
			if lr.r != ' ' {
				fg, bold, ital := m.lyricsRuneColor(row.para, lr, active, activeFrag, isSelGroup, plain)
				f.style(cx, y, lr.r, fg, bold, ital)
			}
			cx += cw
		}
	}
}

func (m *Model) lyricsRuneColor(para int, lr lyRune, active, activeFrag int, selGroup, plain bool) (col, bool, bool) {
	var fg col
	bold, ital := false, false
	switch {
	case plain:
		fg = m.th.dim.lerp(m.th.text, 0.45)
	case para == active:
		switch {
		case activeFrag < 0:
			fg, bold = m.th.text.lerp(m.th.a1, 0.35), true
		case lr.frag < activeFrag:
			fg, bold = m.th.text.lerp(m.th.a1, 0.45), true
		case lr.frag == activeFrag:
			fg, bold = m.th.text.lerp(m.th.a1, 0.65).lerp(white, 0.25), true
		default:
			fg = m.th.dim.lerp(m.th.text, 0.3)
		}
	case selGroup && m.ly.browse:
		fg, bold = m.th.text, true
	default:
		fg = m.th.dim.lerp(m.th.text, 0.22)
	}
	if lr.bg {
		fg = fg.lerp(m.th.dim, 0.45)
		ital = true
		bold = false
	}
	return fg, bold, ital
}

// lyricsUpcoming is the first paragraph starting after pos, or the last one:
// where the reading area rests while nothing is being sung.
func (m *Model) lyricsUpcoming(pos float64) int {
	at := time.Duration(pos * float64(time.Second))
	last := len(m.ly.doc.Paragraphs) - 1
	for i := range m.ly.doc.Paragraphs {
		if s, ok := m.ly.doc.Paragraphs[i].EffectiveStart(); ok && s > at {
			return i
		}
	}
	return last
}

func (m *Model) drawLyricsStatus(f *fb, lay lyricsLayout) {
	if lay.statusY < 0 || lay.statusY >= f.h {
		return
	}
	s := ""
	switch {
	case m.ly.jumpErr && m.ly.doc != nil:
		s = tr("› переход не удался — Enter повторить", "› jump refused — Enter to retry")
	case m.ly.doc != nil && len(m.lyricsGroups()) == 0:
		s = tr("Без синхронизации", "Unsynced")
	case m.ly.browse && m.ly.doc != nil:
		if t, ok := m.lyricsTarget(m.ly.sel); ok {
			s = "› " + fmtDur(t.Seconds())
		}
	}
	if s != "" {
		f.fade(lay.margin, lay.statusY, trunc(s, max(1, f.w-2*lay.margin)), m.th.dim, 0.9, false)
	}
}

func (m *Model) drawLyricsHints(f *fb, lay lyricsLayout) {
	if lay.hintsY < 0 || lay.hintsY >= f.h {
		return
	}
	f.fill(0, lay.hintsY, f.w, 1, m.th.bg.lerp(m.th.text, 0.05))
	pause := tr("пауза", "pause")
	if !m.playing && !m.o.SelfPlay {
		pause = tr("играть", "play")
	}
	var hints string
	switch {
	case m.ly.loading:
		hints = "t " + tr("закрыть", "close") + " · Space " + pause
	case m.ly.errKind == LyricsErrTemporary:
		hints = "Enter " + tr("повторить", "retry") + " · t " + tr("закрыть", "close") + " · Space " + pause
	case m.ly.errKind != LyricsErrNone:
		hints = "t " + tr("закрыть", "close") + " · Space " + pause
	case m.ly.doc == nil:
		hints = "t " + tr("закрыть", "close") + " · Space " + pause
	case len(m.lyricsGroups()) == 0:
		hints = "↑↓ " + tr("листать", "scroll") + " · t " + tr("закрыть", "close") + " · Space " + pause
	case m.ly.browse:
		hints = "↑↓ "
		if m.lyricsSeekPrecise() {
			hints += "Enter " + tr("сюда", "jump") + " · "
		}
		hints += "Esc " + tr("следить", "follow") + " · t " + tr("закрыть", "close") + " · Space " + pause
	default:
		hints = "↑↓ " + tr("строки", "lines") + " · t " + tr("закрыть", "close") + " · Space " + pause
	}
	f.text(lay.margin, lay.hintsY, trunc(hints, max(1, f.w-2*lay.margin)), m.th.text.lerp(m.th.dim, 0.35))
}
