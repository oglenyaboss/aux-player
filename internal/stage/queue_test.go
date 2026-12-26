package stage

import (
	"fmt"
	"strings"
	"testing"
)

func queueTracks(n int) []Track {
	out := make([]Track, n)
	for i := range out {
		out[i] = Track{ID: fmt.Sprintf("q%d", i), Artist: fmt.Sprintf("Artist%d", i), Title: fmt.Sprintf("Title%d", i), Dur: 120}
	}
	return out
}

func queuePlayer(t *testing.T, selfPlay bool, n int) (*Model, *recorder) {
	t.Helper()
	r := &recorder{}
	m := New(Options{OnAction: r.on, SelfPlay: selfPlay})
	m.SetSize(120, 40)
	m.JumpPlay(queueTracks(n), 0, 0)
	steps(m, 1)
	return m, r
}

// R1: down/j and up/k walk the waiting rows; enter and d name the cursor row.
func TestQueueCursorActions(t *testing.T) {
	m, r := queuePlayer(t, false, 4)
	m.Key("down", "")
	m.Key("j", "")
	if m.qsel != 2 {
		t.Fatalf("qsel = %d, want 2 after down+j", m.qsel)
	}
	m.Key("k", "")
	if m.qsel != 1 {
		t.Fatalf("qsel = %d, want 1 after k", m.qsel)
	}
	m.Key("enter", "")
	plays := recorded[QueuePlay](r)
	if len(plays) != 1 || plays[0].Index != 1 || plays[0].ID != "q1" {
		t.Fatalf("QueuePlay = %+v, want row 1", plays)
	}
	m.Key("d", "")
	removes := recorded[QueueRemove](r)
	if len(removes) != 1 || removes[0].Index != 1 || removes[0].ID != "q1" {
		t.Fatalf("QueueRemove = %+v, want row 1", removes)
	}
	m.Key("esc", "")
	if m.qsel != -1 {
		t.Fatalf("qsel = %d, want -1 after esc", m.qsel)
	}
	m.Key("enter", "")
	if len(recorded[QueuePlay](r)) != 1 {
		t.Fatalf("enter after esc played again: %+v", recorded[QueuePlay](r))
	}
}

// R1/R3: l and f name the cursor row, else the playing track.
func TestQueueCursorSaveTarget(t *testing.T) {
	m, r := queuePlayer(t, false, 3)
	m.Key("l", "")
	m.Key("down", "")
	m.Key("f", "")
	saves := recorded[SaveTrack](r)
	if len(saves) != 2 || saves[0].ID != "" || saves[1].ID != "q1" || !saves[1].Favorites {
		t.Fatalf("SaveTrack = %+v, want playing then q1 favorite", saves)
	}
}

// R6: the cursor follows its track as playback advances and drops on arrival.
func TestQueueCursorFollowsTrack(t *testing.T) {
	m, _ := queuePlayer(t, false, 4)
	m.Key("down", "")
	m.Key("down", "")
	m.NowAt(1, 0, true)
	if m.qsel != 2 || m.cur != 1 {
		t.Fatalf("after advance qsel=%d cur=%d, want cursor still on row 2", m.qsel, m.cur)
	}
	m.NowAt(2, 0, true)
	if m.qsel != -1 {
		t.Fatalf("qsel = %d, want dropped when its track plays", m.qsel)
	}
}

// D2: SetQueue by row lands a repeated track on its own occurrence.
func TestQueueSetQueueByRow(t *testing.T) {
	m, _ := queuePlayer(t, false, 3)
	a := Track{ID: "dup", Artist: "A", Title: "Same", Dur: 120}
	b := Track{ID: "mid", Artist: "B", Title: "Mid", Dur: 120}
	m.SetQueue([]Track{a, b, a}, 2)
	if got := m.Ahead(); len(got) != 0 {
		t.Fatalf("Ahead() = %v, want nothing waiting at the last row", got)
	}
	if m.cur != 2 {
		t.Fatalf("cur = %d, want 2", m.cur)
	}
}

// R1: a cursor past the visible rows scrolls the queue window to it.
func TestQueueCursorScrolls(t *testing.T) {
	m, _ := queuePlayer(t, false, 12)
	m.SetSize(120, 26)
	for range 10 {
		m.Key("down", "")
	}
	steps(m, 1)
	frame := stripANSI(m.View())
	if !strings.Contains(frame, "Title10") {
		t.Fatalf("frame without the cursor row Title10:\n%s", frame)
	}
}
