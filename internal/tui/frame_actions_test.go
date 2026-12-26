package tui

import (
	"strings"
	"testing"

	"github.com/oglenyaboss/aux-player/internal/player"
	demo "github.com/oglenyaboss/aux-player/internal/player/demo"
	dp "github.com/oglenyaboss/aux-player/internal/provider/demo"
	"github.com/oglenyaboss/aux-player/internal/stage"
)

func TestFrameActionsDemoInsertNextOpensPlayer(t *testing.T) {
	p := demo.New()
	defer func() { _ = p.Close() }()
	m := New(testCfg(), dp.Provider{}, p, Options{})
	stage.SetLang("en")
	m.stateCh = nil
	s, _ := p.GetState()
	before := p.Queue()
	m.Update(playerStateMsg(*s))
	livePress(t, m, "tab")
	for _, k := range "Redbone" {
		livePress(t, m, string(k))
	}
	musicStep(m, .5)
	musicFeed(t, m, m.vibeAIP.m.flush())
	livePress(t, m, "ctrl+n")
	after := p.Queue()
	if len(after) != len(before)+1 {
		t.Fatalf("demo queue = %v, want the initial queue plus one inserted track", liveIDs(after))
	}
	if after[0].Title != before[0].Title || after[1].Title != "Redbone" || after[2].Title != before[1].Title {
		t.Fatalf("demo queue titles = %q/%q/%q, want %q/Redbone/%q", after[0].Title, after[1].Title, after[2].Title, before[0].Title, before[1].Title)
	}
	if got, want := liveTitles(m.queueTracks), liveTitles(after); got != want {
		t.Fatalf("host queue = %q, want the confirmed player order %q", got, want)
	}
	if !m.vibeAIP.m.st.MusicOpen() {
		t.Fatal("the palette closed after ctrl+n")
	}
	if frame := musicFrame(m, .7); !strings.Contains(frame, "next: Redbone") {
		t.Fatalf("palette bar lacks the insert notice:\n%s", frame)
	}
	for range 4 {
		press(m, "esc")
	}
	if m.vibeAIP.m.st.Phase() != stage.PhPlay {
		t.Fatalf("phase after backing out = %v, want PhPlay", m.vibeAIP.m.st.Phase())
	}
	musicFeed(t, m, press(m, "space"))
	st, _ := p.GetState()
	if st.Playing {
		t.Fatal("space did not pause the demo player")
	}
}

func TestFrameActionsStartedInsertNotice(t *testing.T) {
	m, f := nsQueueModel(t, "Alpha")
	m.provider = newMusicProvider()
	m.playerState.Playing = false
	openFavorites(t, m)
	_, live := m.Update(press(m, "ctrl+n")())
	result := live()
	x := f.Queue()[1]
	f.state = player.State{Track: &x, QueuePos: 2, Loading: true, Generation: 2}
	m.Update(playerStateMsg(f.state))
	m.Update(result)
	frame := musicFrame(m, .7)
	if !strings.Contains(frame, "playing: Nikes") {
		t.Fatalf("bar does not name the started insert as playing:\n%s", frame)
	}
	if strings.Contains(frame, "next: Alpha") {
		t.Fatalf("bar names the ended track as next:\n%s", frame)
	}
	if m.playerState.QueuePos != 2 || m.playerState.Track == nil || m.playerState.Track.Title != "Nikes" {
		t.Fatalf("playing row = %d title=%+v, want row 2 Nikes", m.playerState.QueuePos, m.playerState.Track)
	}
}

func TestFrameActionsStopGatherLabel(t *testing.T) {
	m, _ := nsQueueModel(t, "A", "B")
	nsSendNewStream(m, "fresh")
	if m.vibeAI.gather == nil {
		t.Fatal("precondition: no gathering run")
	}
	press(m, "?")
	for range 16 {
		press(m, "down")
	}
	frame := musicFrame(m, .7)
	line := ""
	for l := range strings.SplitSeq(frame, "\n") {
		if strings.Contains(l, "stop gathering") {
			line = l
		}
	}
	if line == "" {
		t.Fatalf("action list lacks the stop-gathering row:\n%s", frame)
	}
	if !strings.Contains(line, "enter") || strings.Contains(line, "ctrl+k") {
		t.Fatalf("stop-gathering row = %q, want it to advertise enter", strings.TrimSpace(line))
	}
	livePress(t, m, "enter")
	if m.vibeAI.gather != nil {
		t.Fatal("selecting the stop row via enter did not cancel the gather")
	}
}
