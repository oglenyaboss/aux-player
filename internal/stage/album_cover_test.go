package stage

import (
	"fmt"
	"image"
	"image/color"
	"testing"
)

func albumCoverImage(c color.RGBA) image.Image {
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	for y := range 8 {
		for x := range 8 {
			img.Set(x, y, c)
		}
	}
	return img
}

func albumCoverTracks(secondArt string) []Track {
	return []Track{
		{ID: "201", Artist: "Alpha", Title: "One", ArtworkKey: "555", Dur: 60},
		{ID: "202", Artist: "Alpha", Title: "Two", ArtworkKey: secondArt, Dur: 60},
	}
}

// albumCoverAdvance plays to the second track and leaves the first frame of it up.
func albumCoverAdvance(t *testing.T, m *Model) {
	t.Helper()
	for range 2500 {
		if m.cur != 0 && m.trackT >= 0.05 {
			return
		}
		m.Step(0.033)
	}
	t.Fatalf("the player did not advance to the second title: cur=%d trackT=%v", m.cur, m.trackT)
}

// albumCoverCell finds the cover pixel furthest into the wipe, which is the one
// a dimmed previous frame or a bright sweep edge changes on a track switch.
func albumCoverCell(m *Model) (int, int, float64) {
	g := m.geom()
	px, py, maxThr := g.cw/2, g.ch*2-2, -1.0
	for y := 1; y < g.ch*2-1; y += 2 {
		for x := 0; x < g.cw; x++ {
			thr := hash(x/2, y/2, m.cur)*0.65 + float64(y)/float64(g.ch*2)*0.35
			if thr > maxThr {
				px, py, maxThr = x, y, thr
			}
		}
	}
	return px, py, maxThr
}

func albumCoverFrame(m *Model, px, py int) col {
	g := m.geom()
	c := m.render().at(g.cx+px, (g.cy*2+py)/2)
	if c == nil || !c.pix {
		return col{}
	}
	if py%2 == 0 {
		return c.fg
	}
	return c.bg
}

func colNear(a, b col) bool {
	const eps = 0.02
	return abs(a.r-b.r) < eps && abs(a.g-b.g) < eps && abs(a.b-b.b) < eps
}

func abs(x float64) float64 {
	if x < 0 {
		return -x
	}
	return x
}

// R1: two tracks with different IDs but one album artwork key share the loaded
// cover. The natural advance to the next title keeps it stable in the very first
// frame, with no request or dim/bright wipe for the second track's own art.
func TestAlbumArtworkSharedCoverNoWipe(t *testing.T) {
	m := New(Options{SelfPlay: true, NoEggs: true})
	m.SetSize(160, 45)
	m.SetCover("555", albumCoverImage(color.RGBA{R: 220, A: 255}))
	m.JumpPlay(albumCoverTracks("555"), 0, 0)
	steps(m, 1)
	if wants := m.WantedCovers(); len(wants) != 0 {
		t.Fatalf("the first frame asked for %v, want no cover requests", wants)
	}

	albumCoverAdvance(t, m)
	if m.cur != 1 || m.curTrack().Title != "Two" {
		t.Fatalf("the player did not advance to the second title: cur=%d", m.cur)
	}
	px, py, thr := albumCoverCell(m)
	reveal := easeOut(prog(m.trackT, 0, 1.1))
	if thr < reveal+0.05 {
		t.Fatalf("chosen pixel threshold %v is inside the reveal %v", thr, reveal)
	}
	want := m.cover("555", m.geom().cw, m.geom().ch*2).at(px, py)
	if got := albumCoverFrame(m, px, py); !colNear(got, want) {
		t.Errorf("first frame cover pixel = %+v, want the unchanged album cover %+v", got, want)
	}
	if wants := m.WantedCovers(); len(wants) != 0 {
		t.Fatalf("the switch asked for %v, want no cover requests", wants)
	}
	steps(m, 2)
	if got := albumCoverFrame(m, px, py); !colNear(got, want) {
		t.Errorf("settled frame cover pixel = %+v, want the same album cover %+v", got, want)
	}
	if wants := m.WantedCovers(); len(wants) != 0 {
		t.Fatalf("the settled frames asked for %v, want none", wants)
	}
}

// R1: the artwork key, not the track ID, is what the queue keeps past eviction.
func TestAlbumArtworkCoverPinnedInQueue(t *testing.T) {
	m := New(Options{})
	m.SetSize(160, 45)
	m.JumpPlay([]Track{{ID: "201", Artist: "Alpha", Title: "One", ArtworkKey: "555", Dur: 60}}, 0, 0)
	m.SetCover("555", albumCoverImage(color.RGBA{R: 220, A: 255}))
	for i := range 301 {
		m.SetCover(fmt.Sprintf("other.%d", i), albumCoverImage(color.RGBA{A: 255}))
	}
	if _, ok := m.covers["555"]; !ok {
		t.Fatal("the queued album artwork key was evicted")
	}
}

// D2: a real change of artwork still wipes between two different covers.
func TestAlbumArtworkDifferentCoverStillWipes(t *testing.T) {
	m := New(Options{SelfPlay: true, NoEggs: true})
	m.SetSize(160, 45)
	m.SetCover("555", albumCoverImage(color.RGBA{R: 220, A: 255}))
	m.SetCover("777", albumCoverImage(color.RGBA{B: 220, A: 255}))
	m.JumpPlay(albumCoverTracks("777"), 0, 0)
	steps(m, 1)
	albumCoverAdvance(t, m)
	px, py, thr := albumCoverCell(m)
	if thr < easeOut(prog(m.trackT, 0, 1.1))+0.05 {
		t.Fatalf("chosen pixel is inside the settled part of the wipe: %v", thr)
	}
	want := m.cover("777", m.geom().cw, m.geom().ch*2).at(px, py)
	if got := albumCoverFrame(m, px, py); colNear(got, want) {
		t.Errorf("a different cover was drawn without a wipe: %+v", got)
	}
}
