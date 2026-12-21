package lyrics_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/oglenyaboss/aux-player/internal/lyrics"
)

const adjacentTTML = `<?xml version="1.0" encoding="UTF-8"?>
<tt xmlns="http://www.w3.org/ns/ttml" xmlns:ttm="http://www.w3.org/ns/ttml#metadata">
<head><metadata><ttm:title>secret title words</ttm:title></metadata></head>
<body><div>` +
	`<p begin="10s" end="11s"><span begin="10s" end="10.4s">лу</span><span begin="10.4s" end="11s">на</span><span ttm:role="x-bg" begin="10.4s" end="11s"> (<span begin="10.4s" end="11s">эхо</span>)</span></p>` +
	`<p begin="10s" end="11s">гармония</p>` +
	`</div></body></tt>`

func TestParseTTMLAdjacentSpansAndBackingVocals(t *testing.T) {
	doc, err := lyrics.ParseTTML([]byte(adjacentTTML), 60*time.Second)
	if err != nil {
		t.Fatalf("ParseTTML: %v", err)
	}
	if len(doc.Paragraphs) != 2 {
		t.Fatalf("paragraphs = %d, want 2: %+v", len(doc.Paragraphs), doc.Paragraphs)
	}
	if strings.Contains(doc.Paragraphs[0].Text(), "secret title") {
		t.Fatalf("metadata leaked into paragraph text: %q", doc.Paragraphs[0].Text())
	}
	if !strings.Contains(doc.Paragraphs[0].Text(), "луна") {
		t.Errorf("text = %q, want contiguous луна", doc.Paragraphs[0].Text())
	}
	if !strings.Contains(doc.Paragraphs[0].Text(), "эхо") {
		t.Errorf("text = %q, want backing vocal retained", doc.Paragraphs[0].Text())
	}
	if len(doc.Paragraphs[0].Fragments) < 3 {
		t.Fatalf("fragments = %+v", doc.Paragraphs[0].Fragments)
	}
	second := doc.Paragraphs[0].Fragments[1]
	if second.Text != "на" || second.Start != 10400*time.Millisecond || !second.HasStart {
		t.Errorf("second fragment = %+v, want на at 10.4s", second)
	}
	foundBackground := false
	for _, f := range doc.Paragraphs[0].Fragments {
		if strings.Contains(f.Text, "эхо") && f.Background {
			foundBackground = true
		}
	}
	if !foundBackground {
		t.Errorf("nested x-bg fragment not marked background: %+v", doc.Paragraphs[0].Fragments)
	}
	if targets := doc.SeekTargets(60 * time.Second); len(targets) != 1 || targets[0] != 10*time.Second {
		t.Errorf("SeekTargets = %v, want grouped [10s]", targets)
	}
	if got := doc.Paragraphs[0].ActiveFragment(10400*time.Millisecond, 60*time.Second); got != 1 {
		t.Errorf("ActiveFragment(10.4s) = %d, want 1 (no extra jump)", got)
	}
	if got := doc.ActiveParagraph(10900*time.Millisecond, 0); got != 0 {
		t.Errorf("ActiveParagraph(10.9s) = %d, want 0", got)
	}
	if got := doc.ActiveParagraph(11*time.Second, 0); got != -1 {
		t.Errorf("ActiveParagraph(11s) = %d, want -1 at exclusive end", got)
	}
}

func TestParseTTMLLineOnlyHasNoFragmentTiming(t *testing.T) {
	doc, err := lyrics.ParseTTML([]byte(
		`<tt><body><div><p begin="5s" end="7s"><span>hello </span><span>world</span></p></div></body></tt>`),
		60*time.Second)
	if err != nil {
		t.Fatalf("ParseTTML: %v", err)
	}
	p := doc.Paragraphs[0]
	if p.Text() != "hello world" {
		t.Errorf("Text() = %q, want preserved spacing %q", p.Text(), "hello world")
	}
	for _, f := range p.Fragments {
		if f.HasStart || f.HasEnd {
			t.Errorf("line-only fragment carries synthetic timing: %+v", f)
		}
	}
	if target, ok := p.SeekTarget(60 * time.Second); !ok || target != 5*time.Second {
		t.Errorf("SeekTarget = %v,%v, want 5s,true", target, ok)
	}
	if got := p.ActiveFragment(6*time.Second, 60*time.Second); got != -1 {
		t.Errorf("ActiveFragment = %d, want -1 for whole-line emphasis", got)
	}
}

func TestParseTTMLInvalidSpanFallsBackToLine(t *testing.T) {
	doc, err := lyrics.ParseTTML([]byte(
		`<tt><body><div><p begin="5s" end="7s"><span begin="bogus" end="6s">bad</span><span begin="6s" end="7s">good</span></p></div></body></tt>`),
		60*time.Second)
	if err != nil {
		t.Fatalf("ParseTTML: %v", err)
	}
	p := doc.Paragraphs[0]
	if p.Text() != "badgood" {
		t.Errorf("Text() = %q, want readable text preserved", p.Text())
	}
	for i, f := range p.Fragments {
		if f.HasStart || f.HasEnd {
			t.Errorf("fragment %d kept fragment timing after malformed span: %+v, want line-only fallback", i, f)
		}
	}
	if got := p.ActiveFragment(6500*time.Millisecond, 60*time.Second); got != -1 {
		t.Errorf("ActiveFragment(6.5s) = %d, want -1 for whole-line emphasis (no partial sweep)", got)
	}
	if target, ok := p.SeekTarget(60 * time.Second); !ok || target != 5*time.Second {
		t.Errorf("SeekTarget = %v,%v, want line 5s", target, ok)
	}
	if got := doc.ActiveParagraph(6500*time.Millisecond, 0); got != 0 {
		t.Errorf("ActiveParagraph(6.5s) = %d, want 0 (valid line stays active)", got)
	}
}

func TestParseTTMLUntimedAndUntrustworthyParagraphsStayReadable(t *testing.T) {
	cases := []string{
		`<tt><body><div><p>plain line</p></div></body></tt>`,
		`<tt><body><div><p begin="bogus" end="7s"><span begin="5s" end="6s">bad clock</span></p></div></body></tt>`,
		`<tt><body><div><p begin="-3s" end="7s">negative start</p></div></body></tt>`,
	}
	for _, raw := range cases {
		doc, err := lyrics.ParseTTML([]byte(raw), 60*time.Second)
		if err != nil {
			t.Fatalf("ParseTTML(%q): %v", raw, err)
		}
		if len(doc.Paragraphs) != 1 || strings.TrimSpace(doc.Paragraphs[0].Text()) == "" {
			t.Fatalf("ParseTTML(%q) paragraphs = %+v", raw, doc.Paragraphs)
		}
		if targets := doc.SeekTargets(60 * time.Second); len(targets) != 0 {
			t.Errorf("ParseTTML(%q) SeekTargets = %v, want none", raw, targets)
		}
		if got := doc.ActiveParagraph(5*time.Second, 0); got != -1 {
			t.Errorf("ParseTTML(%q) ActiveParagraph = %d, want -1", raw, got)
		}
	}
}

func TestParseTTMLInvalidStartsAreNotSeekTargets(t *testing.T) {
	raw := `<tt><body><div>` +
		`<p begin="-1s" end="2s">negative</p>` +
		`<p begin="" end="2s">empty</p>` +
		`<p begin="abc" end="2s">nonnumeric</p>` +
		`<p begin="70s" end="71s">beyond</p>` +
		`<p begin="10s" end="10s">empty range</p>` +
		`</div></body></tt>`
	doc, err := lyrics.ParseTTML([]byte(raw), 60*time.Second)
	if err != nil {
		t.Fatalf("ParseTTML: %v", err)
	}
	if len(doc.Paragraphs) != 5 {
		t.Fatalf("paragraphs = %d, want all readable lines kept", len(doc.Paragraphs))
	}
	if targets := doc.SeekTargets(60 * time.Second); len(targets) != 0 {
		t.Errorf("SeekTargets = %v, want none", targets)
	}
	for at := time.Duration(0); at < 60*time.Second; at += time.Second {
		if got := doc.ActiveParagraph(at, 0); got != -1 {
			t.Fatalf("ActiveParagraph(%v) = %d, want -1", at, got)
		}
	}
	wantText := []string{"negative", "empty", "nonnumeric", "beyond", "empty range"}
	for i, want := range wantText {
		if doc.Paragraphs[i].Text() != want {
			t.Errorf("paragraph %d text = %q, want %q", i, doc.Paragraphs[i].Text(), want)
		}
	}
}

func TestParseTTMLGroupsEqualStartsAndRespectsGaps(t *testing.T) {
	raw := `<tt><body><div>` +
		`<p begin="10s" end="12s">first</p>` +
		`<p begin="10s" end="12s">same start other words</p>` +
		`<p begin="20s">later</p>` +
		`</div></body></tt>`
	doc, err := lyrics.ParseTTML([]byte(raw), 60*time.Second)
	if err != nil {
		t.Fatalf("ParseTTML: %v", err)
	}
	targets := doc.SeekTargets(0)
	if len(targets) != 2 || targets[0] != 10*time.Second || targets[1] != 20*time.Second {
		t.Fatalf("SeekTargets = %v, want [10s 20s]", targets)
	}
	if got := doc.ActiveParagraph(11*time.Second, 0); got != 0 {
		t.Errorf("ActiveParagraph(11s) = %d, want 0", got)
	}
	if got := doc.ActiveParagraph(15*time.Second, 0); got != -1 {
		t.Errorf("ActiveParagraph(15s) = %d, want -1 in explicit gap", got)
	}
	if got := doc.ActiveParagraph(59*time.Second, 0); got != 2 {
		t.Errorf("ActiveParagraph(59s) = %d, want 2 with next-start/duration end", got)
	}
	if got := doc.ActiveParagraph(60*time.Second, 0); got != -1 {
		t.Errorf("ActiveParagraph(60s) = %d, want -1 at duration", got)
	}
}

func TestParseTTMLClockTimesAndBreaks(t *testing.T) {
	raw := `<tt><body><div><p begin="00:00:10.400" end="00:00:12">first<br/>second</p></div></body></tt>`
	doc, err := lyrics.ParseTTML([]byte(raw), 60*time.Second)
	if err != nil {
		t.Fatalf("ParseTTML: %v", err)
	}
	p := doc.Paragraphs[0]
	if target, ok := p.SeekTarget(60 * time.Second); !ok || target != 10400*time.Millisecond {
		t.Errorf("SeekTarget = %v,%v, want 10.4s", target, ok)
	}
	if p.Text() != "first\nsecond" {
		t.Errorf("Text() = %q, want break preserved", p.Text())
	}
}

func TestParseTTMLUnparseableReturnsUnavailableNotMarkup(t *testing.T) {
	for _, raw := range []string{
		"not xml <<<",
		`<tt><body><div><p>missing close`,
	} {
		doc, err := lyrics.ParseTTML([]byte(raw), 60*time.Second)
		if !errors.Is(err, lyrics.ErrInvalidTTML) {
			t.Errorf("ParseTTML(%q) err = %v, want ErrInvalidTTML", raw, err)
		}
		if doc != nil {
			t.Errorf("ParseTTML(%q) doc = %+v, want nil", raw, doc)
		}
		if err != nil && strings.Contains(err.Error(), "missing close") {
			t.Errorf("error leaks raw input: %v", err)
		}
	}
}

func TestParseTTMLTimedBlankEndsPreviousLine(t *testing.T) {
	blanks := []string{
		`<p begin="16s" end="17s"></p>`,
		`<p begin="16s" end="17s"> </p>`,
		`<p><span begin="16s" end="17s"> </span></p>`,
	}
	for _, blank := range blanks {
		raw := `<tt><body><div>` +
			`<p begin="10s">first line</p>` + blank +
			`<p begin="18s" end="20s">next line</p>` +
			`</div></body></tt>`
		doc, err := lyrics.ParseTTML([]byte(raw), 60*time.Second)
		if err != nil {
			t.Fatalf("ParseTTML(blank %q): %v", blank, err)
		}
		if len(doc.Paragraphs) != 2 {
			t.Fatalf("blank %q: paragraphs = %d, want 2 lyric lines (blank is not a navigation stop): %+v", blank, len(doc.Paragraphs), doc.Paragraphs)
		}
		if !doc.Paragraphs[0].HasEnd || doc.Paragraphs[0].End != 16*time.Second {
			t.Errorf("blank %q: first paragraph end = %v,%v, want boundary 16s", blank, doc.Paragraphs[0].End, doc.Paragraphs[0].HasEnd)
		}
		if targets := doc.SeekTargets(60 * time.Second); len(targets) != 2 || targets[0] != 10*time.Second || targets[1] != 18*time.Second {
			t.Errorf("blank %q: SeekTargets = %v, want [10s 18s] with no stop at the blank", blank, targets)
		}
		if got := doc.ActiveParagraph(15*time.Second, 0); got != 0 {
			t.Errorf("blank %q: ActiveParagraph(15s) = %d, want 0", blank, got)
		}
		for _, at := range []time.Duration{16 * time.Second, 17 * time.Second} {
			if got := doc.ActiveParagraph(at, 0); got != -1 {
				t.Errorf("blank %q: ActiveParagraph(%v) = %d, want -1 after timed blank", blank, at, got)
			}
		}
		if got := doc.ActiveParagraph(19*time.Second, 0); got != 1 {
			t.Errorf("blank %q: ActiveParagraph(19s) = %d, want 1", blank, got)
		}
	}
}

func TestParseTTMLActiveFragmentBeginOnlySemantics(t *testing.T) {
	beginOnly := func(start time.Duration) lyrics.Fragment {
		return lyrics.Fragment{Text: "w", Start: start, HasStart: true}
	}
	bounded := func(start, end time.Duration) lyrics.Fragment {
		return lyrics.Fragment{Text: "w", Start: start, End: end, HasStart: true, HasEnd: true}
	}
	cases := []struct {
		name string
		p    lyrics.Paragraph
		at   time.Duration
		dur  time.Duration
		want int
	}{
		{"unsorted inside later start", lyrics.Paragraph{Fragments: []lyrics.Fragment{beginOnly(20 * time.Second), beginOnly(10 * time.Second), beginOnly(30 * time.Second)}}, 25 * time.Second, 60 * time.Second, 0},
		{"unsorted inside middle start", lyrics.Paragraph{Fragments: []lyrics.Fragment{beginOnly(20 * time.Second), beginOnly(10 * time.Second), beginOnly(30 * time.Second)}}, 15 * time.Second, 60 * time.Second, 1},
		{"duplicate starts keep first fragment", lyrics.Paragraph{Fragments: []lyrics.Fragment{beginOnly(10 * time.Second), beginOnly(10 * time.Second), beginOnly(20 * time.Second)}}, 15 * time.Second, 60 * time.Second, 0},
		{"explicit end leaves a gap", lyrics.Paragraph{Fragments: []lyrics.Fragment{bounded(10*time.Second, 12*time.Second), beginOnly(20 * time.Second)}}, 15 * time.Second, 60 * time.Second, -1},
		{"paragraph end bounds the last begin-only fragment", lyrics.Paragraph{Start: 10 * time.Second, End: 25 * time.Second, HasStart: true, HasEnd: true, Fragments: []lyrics.Fragment{beginOnly(10 * time.Second), beginOnly(20 * time.Second)}}, 24 * time.Second, 60 * time.Second, 1},
		{"paragraph end after last begin-only fragment", lyrics.Paragraph{Start: 10 * time.Second, End: 25 * time.Second, HasStart: true, HasEnd: true, Fragments: []lyrics.Fragment{beginOnly(10 * time.Second), beginOnly(20 * time.Second)}}, 26 * time.Second, 60 * time.Second, -1},
		{"next fragment start bounds before paragraph end", lyrics.Paragraph{Start: 10 * time.Second, End: 15 * time.Second, HasStart: true, HasEnd: true, Fragments: []lyrics.Fragment{beginOnly(10 * time.Second), beginOnly(20 * time.Second)}}, 17 * time.Second, 60 * time.Second, 0},
		{"duration clamps begin-only fragment", lyrics.Paragraph{Fragments: []lyrics.Fragment{beginOnly(10 * time.Second), beginOnly(20 * time.Second)}}, 19 * time.Second, 18 * time.Second, -1},
		{"before first fragment", lyrics.Paragraph{Fragments: []lyrics.Fragment{beginOnly(10 * time.Second)}}, 9 * time.Second, 60 * time.Second, -1},
	}
	for _, tc := range cases {
		if got := tc.p.ActiveFragment(tc.at, tc.dur); got != tc.want {
			t.Errorf("%s: ActiveFragment(%v, %v) = %d, want %d", tc.name, tc.at, tc.dur, got, tc.want)
		}
	}
}

func TestParseTTMLBeginOnlyFragmentsTenThousandStaysFast(t *testing.T) {
	const count = 10000
	step := 19 * time.Millisecond
	var b strings.Builder
	b.WriteString(`<tt><body><div><p begin="0s" end="200s">`)
	for i := range count {
		fmt.Fprintf(&b, `<span begin="%.3fs">w</span>`, float64(i)*step.Seconds())
	}
	b.WriteString(`</p></div></body></tt>`)
	doc, err := lyrics.ParseTTML([]byte(b.String()), 300*time.Second)
	if err != nil {
		t.Fatalf("ParseTTML: %v", err)
	}
	if len(doc.Paragraphs) != 1 {
		t.Fatalf("paragraphs = %d, want 1", len(doc.Paragraphs))
	}
	p := doc.Paragraphs[0]
	if len(p.Fragments) != count {
		t.Fatalf("fragments = %d, want %d begin-only spans", len(p.Fragments), count)
	}
	for _, tc := range []struct {
		at   time.Duration
		want int
	}{
		{0, 0},
		{step, 1},
		{5000 * step, 5000},
		{5000*step - time.Millisecond, 4999},
		{190 * time.Second, count - 1},
		{200 * time.Second, -1},
	} {
		if got := p.ActiveFragment(tc.at, 300*time.Second); got != tc.want {
			t.Fatalf("ActiveFragment(%v) = %d, want %d", tc.at, got, tc.want)
		}
	}
	start := time.Now()
	for range 20 {
		if got := p.ActiveFragment(190*time.Second, 300*time.Second); got != count-1 {
			t.Fatalf("ActiveFragment(190s) = %d, want %d", got, count-1)
		}
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Errorf("20 ActiveFragment calls at 190s over %d begin-only spans took %v, want well under the quadratic cost", count, elapsed)
	}
}

func TestParseTTMLLargeDocumentLookupStaysFast(t *testing.T) {
	build := func(openEnded bool) *lyrics.Document {
		var b strings.Builder
		b.WriteString(`<tt><body><div>`)
		for i := range 5000 {
			if openEnded {
				fmt.Fprintf(&b, `<p begin="%ds">w%d</p>`, i, i)
			} else {
				fmt.Fprintf(&b, `<p begin="%ds" end="%ds">w%d</p>`, i, i+1, i)
			}
		}
		b.WriteString(`</div></body></tt>`)
		doc, err := lyrics.ParseTTML([]byte(b.String()), 6000*time.Second)
		if err != nil {
			t.Fatalf("ParseTTML(openEnded=%v): %v", openEnded, err)
		}
		return doc
	}
	manual := &lyrics.Document{Duration: 6000 * time.Second}
	for i := range 5000 {
		manual.Paragraphs = append(manual.Paragraphs, lyrics.Paragraph{
			Start: time.Duration(i) * time.Second, HasStart: true,
			Fragments: []lyrics.Fragment{{Text: "w"}},
		})
	}
	for _, tc := range []struct {
		name string
		doc  *lyrics.Document
	}{
		{"explicit ends", build(false)},
		{"open ended", build(true)},
		{"manual", manual},
	} {
		at := 4999*time.Second + 500*time.Millisecond
		start := time.Now()
		for range 10 {
			if got := tc.doc.ActiveParagraph(at, 0); got != 4999 {
				t.Fatalf("%s: ActiveParagraph near end = %d, want 4999", tc.name, got)
			}
		}
		if elapsed := time.Since(start); elapsed > 300*time.Millisecond {
			t.Errorf("%s: 10 lookups near end took %v, want indexed lookup well under a frame budget", tc.name, elapsed)
		}
	}
}
