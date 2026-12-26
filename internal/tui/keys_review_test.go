package tui

import (
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
)

func TestFrameReviewDvorakCtrlS(t *testing.T) {
	mp := newMockPlayer()
	m := newModel(mp)
	stageIntoPlayer(m)
	key := tea.KeyPressMsg{Code: 's', BaseCode: ';', Mod: tea.ModCtrl}
	m.Update(key)
	if !m.vibeAIP.m.st.SettingsOpen() {
		t.Fatal("a Dvorak ctrl+s with a base code did not open Settings")
	}
}

func TestFrameReviewTransportParity(t *testing.T) {
	playing := func() (*mockPlayer, *Model) {
		mp := newMockPlayer()
		m := newModel(mp)
		stageIntoPlayer(m)
		m.playerState.Playing = true
		return mp, m
	}

	mp, m := playing()
	_ = stageMsgs(t, press(m, "space"))
	if !mp.pauseCalled {
		t.Fatal("direct space did not pause")
	}

	mp, m = playing()
	press(m, "?")
	_ = stageMsgs(t, press(m, "enter"))
	if !mp.pauseCalled {
		t.Fatal("space from the action list did not pause")
	}

	mp, m = playing()
	_ = stageMsgs(t, press(m, "n"))
	if !mp.nextCalled {
		t.Fatal("direct n did not reach the player")
	}

	mp, m = playing()
	press(m, "?")
	press(m, "down")
	_ = stageMsgs(t, press(m, "enter"))
	if !mp.nextCalled {
		t.Fatal("next from the action list did not reach the player")
	}
}

func TestFrameReviewQuitRealWindow(t *testing.T) {
	mp := newMockPlayer()
	m := newModel(mp)
	stageIntoPlayer(m)
	press(m, "q")
	press(m, "q")
	if !mp.closeCalled {
		t.Fatal("two quick q presses did not quit")
	}

	mp2 := newMockPlayer()
	m2 := newModel(mp2)
	stageIntoPlayer(m2)
	press(m2, "q")
	time.Sleep(2200 * time.Millisecond)
	press(m2, "q")
	if mp2.closeCalled {
		t.Fatal("q pressed again after more than two real seconds quit")
	}
}
