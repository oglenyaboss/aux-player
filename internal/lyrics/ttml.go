package lyrics

import (
	"bytes"
	"encoding/xml"
	"errors"
	"io"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

var ErrInvalidTTML = errors.New("lyrics: invalid TTML")

type Fragment struct {
	Text       string
	Start      time.Duration
	End        time.Duration
	HasStart   bool
	HasEnd     bool
	Background bool
	Break      bool
}

type Paragraph struct {
	Fragments []Fragment
	Start     time.Duration
	End       time.Duration
	HasStart  bool
	HasEnd    bool
}

func (p Paragraph) Text() string {
	var b strings.Builder
	for _, f := range p.Fragments {
		if f.Break {
			b.WriteString("\n")
			continue
		}
		b.WriteString(f.Text)
	}
	return b.String()
}

func (p Paragraph) EffectiveStart() (time.Duration, bool) {
	if p.HasStart {
		return p.Start, true
	}
	for _, f := range p.Fragments {
		if f.HasStart {
			return f.Start, true
		}
	}
	return 0, false
}

func (p Paragraph) SeekTarget(duration time.Duration) (time.Duration, bool) {
	t, ok := p.EffectiveStart()
	if !ok || t < 0 {
		return 0, false
	}
	if duration > 0 && t >= duration {
		return 0, false
	}
	return t, true
}

func (p Paragraph) EffectiveEnd(nextStart time.Duration, hasNext bool, duration time.Duration) (time.Duration, bool) {
	start, ok := p.EffectiveStart()
	if !ok {
		return 0, false
	}
	var end time.Duration
	switch {
	case p.HasEnd:
		end = p.End
	case hasNext && nextStart > start:
		end = nextStart
	case duration > start:
		end = duration
	default:
		return 0, false
	}
	if duration > 0 && end > duration {
		end = duration
	}
	if end <= start {
		return 0, false
	}
	return end, true
}

func (p Paragraph) ActiveFragment(at time.Duration, duration time.Duration) int {
	if at < 0 {
		return -1
	}
	var latestStarted, latestOverall time.Duration
	hasLatestStarted, hasLatestOverall := false, false
	for _, f := range p.Fragments {
		if !f.HasStart {
			continue
		}
		if !hasLatestOverall || f.Start > latestOverall {
			latestOverall, hasLatestOverall = f.Start, true
		}
		if f.Start <= at && (!hasLatestStarted || f.Start > latestStarted) {
			latestStarted, hasLatestStarted = f.Start, true
		}
	}
	for i, f := range p.Fragments {
		if f.Break || !f.HasStart || at < f.Start {
			continue
		}
		if f.HasEnd {
			if at < f.End && (duration <= 0 || at < duration) {
				return i
			}
			continue
		}
		if !hasLatestStarted || f.Start != latestStarted || (duration > 0 && at >= duration) {
			continue
		}
		if hasLatestOverall && latestOverall > f.Start {
			return i
		}
		end, bounded := p.End, p.HasEnd && p.End > f.Start
		if !bounded && duration > f.Start {
			end, bounded = duration, true
		}
		if !bounded || at < end {
			return i
		}
	}
	return -1
}

type Document struct {
	Paragraphs []Paragraph
	Duration   time.Duration

	indexedPtr *Paragraph
	indexedLen int
	effStarts  []time.Duration
	effOK      []bool
	distinct   []time.Duration
	nextStarts []time.Duration
	nextOK     []bool
}

func (d *Document) SeekTargets(duration time.Duration) []time.Duration {
	if d == nil {
		return nil
	}
	dur := duration
	if dur <= 0 {
		dur = d.Duration
	}
	seen := make(map[time.Duration]bool)
	var targets []time.Duration
	for _, p := range d.Paragraphs {
		t, ok := p.SeekTarget(dur)
		if ok && !seen[t] {
			seen[t] = true
			targets = append(targets, t)
		}
	}
	return targets
}

func (d *Document) ActiveParagraph(at time.Duration, duration time.Duration) int {
	if d == nil || at < 0 {
		return -1
	}
	dur := duration
	if dur <= 0 {
		dur = d.Duration
	}
	d.ensureIndex()
	for i := range d.Paragraphs {
		if !d.effOK[i] {
			continue
		}
		start := d.effStarts[i]
		if at < start || (dur > 0 && start >= dur) {
			continue
		}
		end, bounded := d.Paragraphs[i].EffectiveEnd(d.nextStarts[i], d.nextOK[i], dur)
		if bounded && at >= end {
			continue
		}
		return i
	}
	return -1
}

func (d *Document) ensureIndex() {
	var first *Paragraph
	if len(d.Paragraphs) > 0 {
		first = &d.Paragraphs[0]
	}
	if d.indexedLen == len(d.Paragraphs) && d.indexedPtr == first {
		return
	}
	n := len(d.Paragraphs)
	d.effStarts = make([]time.Duration, n)
	d.effOK = make([]bool, n)
	var starts []time.Duration
	for i := range d.Paragraphs {
		if start, ok := d.Paragraphs[i].EffectiveStart(); ok {
			d.effStarts[i] = start
			d.effOK[i] = true
			starts = append(starts, start)
		}
	}
	d.distinct = distinctDurations(starts)
	d.nextStarts = make([]time.Duration, n)
	d.nextOK = make([]bool, n)
	for i := range d.Paragraphs {
		if !d.effOK[i] {
			continue
		}
		if next, ok := nextDistinct(d.distinct, d.effStarts[i]); ok {
			d.nextStarts[i] = next
			d.nextOK[i] = true
		}
	}
	d.indexedPtr = first
	d.indexedLen = n
}

func distinctDurations(values []time.Duration) []time.Duration {
	slices.Sort(values)
	out := values[:0]
	for _, v := range values {
		if len(out) == 0 || out[len(out)-1] != v {
			out = append(out, v)
		}
	}
	return out
}

func nextDistinct(sorted []time.Duration, start time.Duration) (time.Duration, bool) {
	i := sort.Search(len(sorted), func(j int) bool { return sorted[j] > start })
	if i >= len(sorted) {
		return 0, false
	}
	return sorted[i], true
}

type timingState int

const (
	timingNone timingState = iota
	timingValid
	timingInvalid
)

type authoredTiming struct {
	state    timingState
	start    time.Duration
	end      time.Duration
	hasStart bool
	hasEnd   bool
}

type spanContext struct {
	timing     authoredTiming
	background bool
}

func ParseTTML(raw []byte, duration time.Duration) (*Document, error) {
	if duration < 0 {
		duration = 0
	}
	dec := xml.NewDecoder(bytes.NewReader(raw))
	doc := &Document{Duration: duration}
	var current *Paragraph
	var currentTiming authoredTiming
	var spans []spanContext
	var blanks []time.Duration
	invalidSpan := false
	excluded := 0
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			finishDocument(doc, blanks)
			if len(doc.Paragraphs) > 0 {
				return doc, nil
			}
			return nil, ErrInvalidTTML
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "head", "metadata":
				excluded++
			case "p":
				if excluded == 0 && current == nil {
					current = &Paragraph{}
					currentTiming = resolveTiming(t, duration)
					spans = nil
					invalidSpan = false
				}
			case "span":
				if current != nil && excluded == 0 {
					ctx := spanContextFor(t, spans, duration)
					if ctx.timing.state == timingInvalid {
						invalidSpan = true
					}
					spans = append(spans, ctx)
				}
			case "br":
				if current != nil && excluded == 0 {
					current.Fragments = append(current.Fragments, Fragment{Break: true})
				}
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "head", "metadata":
				if excluded > 0 {
					excluded--
				}
			case "p":
				if current != nil && excluded == 0 {
					boundary, hasBoundary := blankBoundary(current, currentTiming, invalidSpan)
					finishParagraph(current, currentTiming, invalidSpan)
					if strings.TrimSpace(current.Text()) != "" {
						doc.Paragraphs = append(doc.Paragraphs, *current)
					} else if hasBoundary {
						blanks = append(blanks, boundary)
					}
					current = nil
					spans = nil
					invalidSpan = false
				}
			case "span":
				if current != nil && len(spans) > 0 {
					spans = spans[:len(spans)-1]
				}
			}
		case xml.CharData:
			if current == nil || excluded > 0 {
				continue
			}
			text := string(t)
			if text == "" {
				continue
			}
			frag := fragmentFor(text, spans)
			if n := len(current.Fragments); n > 0 {
				last := &current.Fragments[n-1]
				if !last.Break && sameFragmentTiming(*last, frag) {
					last.Text += frag.Text
					continue
				}
			}
			current.Fragments = append(current.Fragments, frag)
		}
	}
	finishDocument(doc, blanks)
	if len(doc.Paragraphs) == 0 {
		return nil, ErrInvalidTTML
	}
	return doc, nil
}

func sameFragmentTiming(a, b Fragment) bool {
	return a.Background == b.Background && a.HasStart == b.HasStart && a.HasEnd == b.HasEnd &&
		(!a.HasStart || (a.Start == b.Start && (!a.HasEnd || a.End == b.End)))
}

func blankBoundary(p *Paragraph, timing authoredTiming, invalidSpan bool) (time.Duration, bool) {
	switch timing.state {
	case timingValid:
		return timing.start, true
	case timingNone:
		if invalidSpan {
			return 0, false
		}
		return p.EffectiveStart()
	default:
		return 0, false
	}
}

func finishDocument(doc *Document, blanks []time.Duration) {
	if len(blanks) > 0 {
		sorted := distinctDurations(append([]time.Duration(nil), blanks...))
		var starts []time.Duration
		for i := range doc.Paragraphs {
			if start, ok := doc.Paragraphs[i].EffectiveStart(); ok {
				starts = append(starts, start)
			}
		}
		distinct := distinctDurations(starts)
		for i := range doc.Paragraphs {
			p := &doc.Paragraphs[i]
			if p.HasEnd {
				continue
			}
			start, ok := p.EffectiveStart()
			if !ok {
				continue
			}
			blank, hasBlank := nextDistinct(sorted, start)
			if !hasBlank {
				continue
			}
			if next, hasNext := nextDistinct(distinct, start); hasNext && blank >= next {
				continue
			}
			p.End = blank
			p.HasEnd = true
		}
	}
	doc.ensureIndex()
}

func finishParagraph(p *Paragraph, timing authoredTiming, invalidSpan bool) {
	if timing.state == timingInvalid || invalidSpan {
		for i := range p.Fragments {
			p.Fragments[i].Start = 0
			p.Fragments[i].End = 0
			p.Fragments[i].HasStart = false
			p.Fragments[i].HasEnd = false
		}
	}
	if timing.state == timingValid {
		p.HasStart = true
		p.Start = timing.start
		if timing.hasEnd {
			p.HasEnd = true
			p.End = timing.end
		}
	}
	frags := p.Fragments
	for len(frags) > 0 && isEdgeFragment(frags[0]) {
		frags = frags[1:]
	}
	for len(frags) > 0 && isEdgeFragment(frags[len(frags)-1]) {
		frags = frags[:len(frags)-1]
	}
	p.Fragments = frags
}

func isEdgeFragment(f Fragment) bool {
	return f.Break || strings.TrimSpace(f.Text) == ""
}

func spanContextFor(start xml.StartElement, parents []spanContext, duration time.Duration) spanContext {
	background := false
	if len(parents) > 0 {
		background = parents[len(parents)-1].background
	}
	if role, ok := attrValue(start, "role"); ok && strings.TrimSpace(role) == "x-bg" {
		background = true
	}
	return spanContext{timing: resolveTiming(start, duration), background: background}
}

func fragmentFor(text string, spans []spanContext) Fragment {
	frag := Fragment{Text: text}
	if len(spans) > 0 {
		frag.Background = spans[len(spans)-1].background
	}
	for i := len(spans) - 1; i >= 0; i-- {
		timing := spans[i].timing
		if timing.state == timingNone {
			continue
		}
		if timing.state == timingValid {
			frag.HasStart = true
			frag.Start = timing.start
			if timing.hasEnd {
				frag.HasEnd = true
				frag.End = timing.end
			}
		}
		break
	}
	return frag
}

func resolveTiming(start xml.StartElement, duration time.Duration) authoredTiming {
	begin, hasBegin := attrValue(start, "begin")
	end, hasEnd := attrValue(start, "end")
	if !hasBegin && !hasEnd {
		return authoredTiming{state: timingNone}
	}
	if !hasBegin {
		return authoredTiming{state: timingInvalid}
	}
	beginTime, err := parseTTMLTime(begin)
	if err != nil || (duration > 0 && beginTime >= duration) {
		return authoredTiming{state: timingInvalid}
	}
	timing := authoredTiming{state: timingValid, start: beginTime, hasStart: true}
	if hasEnd {
		endTime, err := parseTTMLTime(end)
		if err != nil || endTime <= beginTime {
			return authoredTiming{state: timingInvalid}
		}
		if duration > 0 && endTime > duration {
			endTime = duration
		}
		timing.end = endTime
		timing.hasEnd = true
	}
	return timing
}

func attrValue(start xml.StartElement, local string) (string, bool) {
	for _, attr := range start.Attr {
		if attr.Name.Local == local {
			return attr.Value, true
		}
	}
	return "", false
}

var errInvalidTime = errors.New("lyrics: invalid time")

func parseTTMLTime(value string) (time.Duration, error) {
	s := strings.TrimSpace(value)
	if s == "" {
		return 0, errInvalidTime
	}
	if strings.Contains(s, ":") {
		return parseClockTime(s)
	}
	factor := 1.0
	num := s
	for _, unit := range []struct {
		suffix string
		factor float64
	}{
		{"ms", 0.001},
		{"s", 1},
		{"m", 60},
		{"h", 3600},
	} {
		if before, ok := strings.CutSuffix(s, unit.suffix); ok {
			num = before
			factor = unit.factor
			break
		}
	}
	if num == "" {
		return 0, errInvalidTime
	}
	for _, r := range num {
		if (r < '0' || r > '9') && r != '.' && r != 'e' && r != 'E' && r != '+' && r != '-' {
			return 0, errInvalidTime
		}
	}
	seconds, err := strconv.ParseFloat(num, 64)
	if err != nil || math.IsNaN(seconds) || math.IsInf(seconds, 0) || seconds < 0 {
		return 0, errInvalidTime
	}
	return secondsToDuration(seconds * factor)
}

func parseClockTime(s string) (time.Duration, error) {
	parts := strings.Split(s, ":")
	if len(parts) != 2 && len(parts) != 3 {
		return 0, errInvalidTime
	}
	values := make([]float64, len(parts))
	for i, part := range parts {
		if part == "" {
			return 0, errInvalidTime
		}
		if i < len(parts)-1 {
			for _, r := range part {
				if r < '0' || r > '9' {
					return 0, errInvalidTime
				}
			}
			v, err := strconv.ParseFloat(part, 64)
			if err != nil {
				return 0, errInvalidTime
			}
			values[i] = v
			continue
		}
		digits := 0
		dots := 0
		for _, r := range part {
			switch {
			case r >= '0' && r <= '9':
				digits++
			case r == '.':
				dots++
			default:
				return 0, errInvalidTime
			}
		}
		if digits == 0 || dots > 1 {
			return 0, errInvalidTime
		}
		v, err := strconv.ParseFloat(part, 64)
		if err != nil {
			return 0, errInvalidTime
		}
		values[i] = v
	}
	var total float64
	if len(parts) == 3 {
		if values[1] >= 60 || values[2] >= 60 {
			return 0, errInvalidTime
		}
		total = values[0]*3600 + values[1]*60 + values[2]
	} else {
		if values[1] >= 60 {
			return 0, errInvalidTime
		}
		total = values[0]*60 + values[1]
	}
	return secondsToDuration(total)
}

func secondsToDuration(seconds float64) (time.Duration, error) {
	if seconds < 0 || math.IsNaN(seconds) || math.IsInf(seconds, 0) ||
		seconds > float64(math.MaxInt64)/float64(time.Second) {
		return 0, errInvalidTime
	}
	return time.Duration(seconds * float64(time.Second)), nil
}
