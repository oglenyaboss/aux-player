package stage

import (
	"image"
	"math"
	"strconv"
	"unicode"
)

type lyricPart struct {
	at   float64
	text string
}

type lyricCue struct {
	parts []lyricPart
	back  bool
}

func (c lyricCue) start() float64 { return c.parts[0].at }

const lyricDuration = 49

var lyricScore = []lyricCue{
	{[]lyricPart{{0, "Раз"}, {0.4, "во"}, {0.7, "ра"}, {1.25, "чи"}, {1.55, "вай "}, {2.25, "ре"}, {2.75, "ку "}, {3.4, "на "}, {3.8, "свет"}}, false},
	{[]lyricPart{{5, "Под "}, {5.4, "моста"}, {6.1, "ми "}, {6.6, "зажглись "}, {7.7, "ок"}, {8.4, "на"}}, false},
	{[]lyricPart{{9, "Это "}, {9.7, "город "}, {10.5, "плы"}, {11, "вёт "}, {11.6, "за "}, {12, "нами"}}, false},
	{[]lyricPart{{13, "(За "}, {13.4, "на"}, {14, "ми)"}}, true},
	{[]lyricPart{{15, "И "}, {15.35, "не "}, {15.7, "помнит, "}, {16.9, "где "}, {17.5, "бе"}, {18.25, "рег"}}, false},
	{[]lyricPart{{19, "Мы "}, {19.5, "поло"}, {20.1, "жим "}, {20.6, "на дно "}, {21.6, "карма"}, {22.4, "на"}}, false},
	{[]lyricPart{{23, "Два "}, {23.6, "билета "}, {24.7, "на "}, {25, "первый "}, {26, "лёд"}}, false},
	{[]lyricPart{{27, "● ● ●"}}, false},
	{[]lyricPart{{30, "Раз"}, {30.45, "во"}, {30.8, "ра"}, {31.3, "чи"}, {31.6, "вай "}, {32.3, "ре"}, {32.9, "ку "}, {33.5, "на "}, {34, "свет"}}, false},
	{[]lyricPart{{35, "Пусть "}, {35.7, "течёт "}, {36.6, "у меня "}, {37.5, "по "}, {38, "рукам"}}, false},
	{[]lyricPart{{39, "(По "}, {39.5, "ру"}, {40, "кам)"}}, true},
	{[]lyricPart{{41, "Всё, "}, {41.5, "что я "}, {42.3, "не "}, {42.7, "успел "}, {43.7, "сказать"}}, false},
	{[]lyricPart{{45, "Доплы"}, {45.8, "вёт "}, {46.4, "до тебя "}, {47.5, "к ут"}, {48.2, "ру"}}, false},
}

type lyricsPrototype struct {
	*Model
	variant int
	browse  int
}

func NewLyricsPrototype(variant int, cover image.Image) *lyricsPrototype {
	track := Track{Title: "Встречный свет", Artist: "Тёплый лёд", Dur: lyricDuration}
	m := New(Options{})
	m.SetCover(track.Key(), cover)
	m.JumpPlay([]Track{track}, 0, 0)
	m.playing = true
	return &lyricsPrototype{Model: m, variant: min(3, max(1, variant)), browse: -1}
}

func (p *lyricsPrototype) Step(dt float64) {
	if p.playing {
		p.pos = math.Mod(p.pos+dt, lyricDuration)
		p.t += dt
	}
}

func (p *lyricsPrototype) live() int {
	for i := len(lyricScore) - 1; i > 0; i-- {
		if p.pos >= lyricScore[i].start() {
			return i
		}
	}
	return 0
}

func (p *lyricsPrototype) focus() int {
	if p.browse >= 0 {
		return p.browse
	}
	return p.live()
}

func (p *lyricsPrototype) Key(k, _ string) bool {
	switch k {
	case "1", "2", "3":
		p.variant = int(k[0] - '0')
	case "left":
		p.variant = (p.variant+1)%3 + 1
	case "right":
		p.variant = p.variant%3 + 1
	case "up", "k":
		p.browse = max(0, p.focus()-1)
	case "down", "j":
		p.browse = min(len(lyricScore)-1, p.focus()+1)
	case "enter":
		p.pos = lyricScore[p.focus()].start()
		p.browse = -1
	case "esc":
		p.browse = -1
	case "space", " ":
		p.playing = !p.playing
	default:
		return false
	}
	return true
}

func (p *lyricsPrototype) View() string { return p.frame().String() }

func (p *lyricsPrototype) PNG(path string) error { return p.frame().png(path) }

func (p *lyricsPrototype) frame() *fb {
	f := newFB(max(1, p.w), max(1, p.h))
	p.backdrop(f)
	switch p.variant {
	case 1:
		p.spread(f)
	case 2:
		p.sheet(f)
	case 3:
		p.spotlight(f)
	}
	p.hints(f)
	return f
}

func (p *lyricsPrototype) phrase(f *fb, i, x, y, stride int) {
	cue := lyricScore[i]
	active := i == p.live()
	end := float64(lyricDuration)
	if i+1 < len(lyricScore) {
		end = lyricScore[i+1].start()
	}
	var letters []rune
	var front float64
	for j, part := range cue.parts {
		until := end
		if j+1 < len(cue.parts) {
			until = cue.parts[j+1].at
		}
		n := len(letters)
		letters = append(letters, []rune(part.text)...)
		front += float64(len(letters)-n) * clamp01((p.pos-part.at)/(until-part.at))
	}
	if x < 0 {
		x = (f.w - (len(letters)-1)*stride) / 2
	}
	if active && letters[0] != '●' {
		for cell := range len(letters) * stride {
			d := float64(cell)/float64(stride) - front
			f.tint(x+cell, y, p.th.a1, 0.24*math.Exp(-d*d/3))
		}
	}
	if active && p.variant == 3 && i != p.focus() {
		f.put(x-2, y, '●', p.th.a1)
	}
	for j, r := range letters {
		if r == ' ' {
			continue
		}
		if stride > 1 {
			r = unicode.ToUpper(r)
		}
		fg := p.th.dim.lerp(p.th.text, 0.2)
		if i == p.browse {
			fg = p.th.text
		}
		if active {
			d := front - float64(j)
			fg = p.th.text.mul(0.86).lerp(p.th.a1, smooth(d)).lerp(white, math.Exp(-d*d/2))
			if r == '●' {
				fg = p.th.dim.lerp(p.th.a1, 0.5+0.5*math.Cos(p.pos*math.Pi*2-float64(j)))
			}
		}
		if cue.back {
			fg = fg.lerp(p.th.dim, 0.42)
		}
		f.style(x+j*stride, y, r, fg, (active || i == p.browse) && !cue.back, cue.back)
	}
}

func (p *lyricsPrototype) stamp(f *fb, i, x, y int) {
	fg := p.th.dim
	if i == p.live() {
		fg = p.th.a1
		f.put(x-2, y, '●', fg)
	}
	if i == p.browse {
		fg = p.th.text
		f.style(x+4, y, '›', fg, true, false)
	}
	f.text(x, y, fmtDur(lyricScore[i].start()), fg)
}

func (p *lyricsPrototype) clock(f *fb, x, y, w int) {
	mark := "▶"
	if !p.playing {
		mark = "Ⅱ"
	}
	f.text(x, y, mark+" "+fmtDur(p.pos), p.th.text)
	f.text(x+w-4, y, fmtDur(lyricDuration), p.th.a2)
	width := w - 12
	pos := int(p.pos / lyricDuration * float64(width))
	for i := range width {
		switch {
		case i < pos:
			f.put(x+7+i, y, '━', p.th.a1)
		case i == pos:
			f.put(x+7+i, y, '●', p.th.a1)
		default:
			f.put(x+7+i, y, '─', p.th.dim.mul(0.65))
		}
	}
}

func (p *lyricsPrototype) spread(f *fb) {
	track := p.curTrack()
	gap := max(3, f.w/14)
	h := max(1, min(f.h-7, f.w/5, (f.w-gap-38)/2))
	x := (f.w - 2*h - gap - 34) / 2
	y := (f.h - h - 5) / 2
	p.drawCover(f, playGeom{cx: x, cy: y, cw: 2 * h, ch: h}, track, nil, 1)
	f.textS(x, y+h+1, track.Title, p.th.text, true, false)
	f.text(x, y+h+2, track.Artist, p.th.a2)
	p.clock(f, x, y+h+3, 2*h)
	p.verse(f, x+2*h+gap, 1, 2, false)
}

func (p *lyricsPrototype) sheet(f *fb) {
	track := p.curTrack()
	pad := max(2, f.w/16)
	f.textS(pad, 1, track.Title, p.th.text, true, false)
	f.text(pad+16, 1, track.Artist, p.th.a2)
	p.clock(f, f.w-pad-f.w/3, 1, f.w/3)
	p.verse(f, pad, 3, max(2, f.h/8), true)
}

func (p *lyricsPrototype) verse(f *fb, x, top, step int, sheet bool) {
	rows := min(len(lyricScore), max(1, (f.h-3-top)/step+1))
	start := min(max(0, p.focus()-rows/2), len(lyricScore)-rows)
	y := top + (f.h-3-top-(rows-1)*step)/2
	for i := start; i < start+rows; i++ {
		left := x + 8
		if sheet {
			left += (f.w - 2*x - 36) * []int{0, 1, 2, 3, 2, 1}[i%6] / 3
		}
		if sheet || i == p.live() || i == p.browse {
			p.stamp(f, i, x+2, y)
		}
		p.phrase(f, i, left, y, 1)
		y += step
	}
}

func (p *lyricsPrototype) spotlight(f *fb) {
	track := p.curTrack()
	art := p.cover(track.Key(), f.w, f.w)
	h := 2 * (f.h * 2 / 5)
	for y := range h {
		fade := smooth(float64(h-y) / float64(h) * 2.5)
		for x := range f.w {
			sky := art.at(x, f.w/2+y-h/2)
			f.pixel(x, y, f.pixelAt(x, y).lerp(sky, fade))
		}
	}
	i := p.focus()
	y := (f.h - 1) / 2
	p.stamp(f, i, f.w/2-2, y)
	p.phrase(f, i, -1, y+2, 2)
	next := (i + 1) % len(lyricScore)
	if i != p.live() {
		next = p.live()
	}
	p.phrase(f, next, -1, y+4, 1)
	pad := max(2, f.w/16)
	f.textS(pad, f.h-3, track.Artist+" — "+track.Title, p.th.text, true, false)
	p.clock(f, f.w/2+1, f.h-3, f.w/2-pad-1)
}

func (p *lyricsPrototype) hints(f *fb) {
	y := f.h - 1
	f.fill(0, y, f.w, 1, p.th.bg)
	action := tr("↑↓ строки", "↑↓ browse")
	if p.browse >= 0 {
		action = tr("↑↓  Enter сюда  Esc назад", "↑↓  Enter jump  Esc back")
	}
	pause := tr("пауза", "pause")
	if !p.playing {
		pause = tr("играть", "play")
	}
	keys := action + "  Space " + pause + tr("  q выход", "  q quit")
	name := ""
	if f.w >= 80 {
		name = []string{tr("Разворот", "Sleeve"), tr("Лист", "Sheet"), tr("Свет", "Spotlight")}[p.variant-1] + "   "
	}
	x := max(0, (f.w-11-len([]rune(name+keys)))/2)
	f.text(x, y, "← 1 2 3 →", p.th.a2)
	f.fill(x+2*p.variant-1, y, 3, 1, p.th.a1)
	f.textS(x+2*p.variant, y, strconv.Itoa(p.variant), p.th.bg, true, false)
	f.text(x+11, y, name, p.th.a1)
	f.text(x+11+len([]rune(name)), y, keys, p.th.text)
}
