package tui

import (
	"image"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/oglenyaboss/aux-player/internal/player"
	"github.com/oglenyaboss/aux-player/internal/provider"
	"github.com/oglenyaboss/aux-player/internal/stage"
)

const stageFrameStep = time.Second / 30

// playModel opens the player on the first vibe track with the real player
// reporting it as playing; the stage clock starts at a fixed time so every
// test drives the same timeline.
func playModel(t *testing.T) *Model {
	t.Helper()
	m := newModel(nil)
	m.width, m.height = 100, 30
	stageIntoPlayer(m)
	m.playerState = player.State{
		Track:    &provider.Track{ID: "1", Artist: "A", Title: "One", Duration: 61 * time.Second},
		Position: 0,
		Playing:  true,
	}
	m.vibeAIP.m.st.Now("1", 0, true)
	m.vibeAIP.m.ticking = true
	base := time.Unix(1000, 0)
	m.vibeAIP.m.last = base
	m.vibeAIP.m.cache.tick(base)
	m.View()
	return m
}

// frozenPlayer settles a paused player: a short playback run, the pause and
// then more than the two seconds the fade needs.
func frozenPlayer(t *testing.T) (*Model, time.Time) {
	t.Helper()
	m := playModel(t)
	at := m.vibeAIP.m.cache.now
	tick := func() {
		at = at.Add(stageFrameStep)
		m.Update(stageTickMsg(at))
		m.Update(glowTickMsg(at))
		m.View()
	}
	for range 30 {
		tick()
	}
	m.playerState.Playing = false
	m.Update(playerStateMsg(m.playerState))
	for range 72 {
		tick()
	}
	if m.vibeAIP.m.st.Animating() {
		t.Fatal("scene still animates after the pause settled")
	}
	if !m.stageSettledPaused() {
		t.Fatal("host does not see a settled paused player")
	}
	return m, at
}

func TestRenderAutoMixCue(t *testing.T) {
	m := playModel(t)
	m.width, m.height = 44, 26
	at := m.vibeAIP.m.cache.now
	frame := func() string {
		for range 6 {
			at = at.Add(stageFrameStep)
			m.Update(stageTickMsg(at))
		}
		return ansi.Strip(m.View().Content)
	}
	label := stage.Tr("Микс", "Mix")
	if got := frame(); strings.Contains(got, label) {
		t.Fatal("ordinary playback showed the mix cue")
	}
	m.playerState.AutoMixing = true
	m.Update(playerStateMsg(m.playerState))
	first, next := frame(), frame()
	if !strings.Contains(first, "▄▆▃ "+label) || !strings.Contains(next, "▆▃▂ "+label) {
		t.Fatalf("expected two moving mix frames:\n%s\n%s", first, next)
	}
	m.playerState.Playing = false
	m.Update(playerStateMsg(m.playerState))
	if got := frame(); strings.Contains(got, label) {
		t.Fatal("pause did not hide the mix cue")
	}
	m.playerState.Playing = true
	m.Update(playerStateMsg(m.playerState))
	if got := frame(); !strings.Contains(got, label) {
		t.Fatal("resuming the transition did not restore the mix cue")
	}
	m.playerState.AutoMixing = false
	m.Update(playerStateMsg(m.playerState))
	if got := frame(); strings.Contains(got, label) {
		t.Fatal("ending the transition did not hide the mix cue")
	}
}

func TestRenderFocusedPlaysAtStageRate(t *testing.T) {
	m := playModel(t)
	base := m.vibeAIP.m.cache.now
	m.vibeAIP.m.cache.frames = 0
	for i := 1; i <= 90; i++ {
		at := base.Add(time.Duration(i)*stageFrameStep + time.Duration(i%2)*time.Millisecond)
		m.Update(stageTickMsg(at))
		m.Update(glowTickMsg(at))
		m.Update(playerStateMsg(m.playerState))
		m.View()
	}
	if got := m.vibeAIP.m.cache.frames; got != 90 {
		t.Fatalf("focused playing built %d frames in 3s, want 90", got)
	}
	if !m.View().ReportFocus {
		t.Fatal("focused view must keep terminal focus reporting on")
	}
}

func TestRenderBlurredCapsAtOneFramePerSecond(t *testing.T) {
	m := playModel(t)
	m.Update(tea.BlurMsg{})
	base := m.vibeAIP.m.cache.now
	m.vibeAIP.m.cache.frames = 0
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	for i := 1; i <= 96; i++ {
		at := base.Add(time.Duration(i) * stageFrameStep)
		m.Update(stageTickMsg(at))
		m.Update(glowTickMsg(at))
		m.Update(playerStateMsg(m.playerState))
		if i%10 == 0 {
			m.Update(stageCoverMsg{key: "1", img: img})
		}
		m.View()
	}
	if got := m.vibeAIP.m.cache.frames; got != 3 {
		t.Fatalf("blurred playing built %d frames in 3.2s, want 3", got)
	}
}

func TestRenderFocusGainDrawsCurrentPosition(t *testing.T) {
	m := playModel(t)
	m.Update(tea.BlurMsg{})
	base := m.vibeAIP.m.cache.now
	for i := 1; i <= 31; i++ {
		at := base.Add(time.Duration(i) * stageFrameStep)
		m.Update(stageTickMsg(at))
		m.View()
	}
	frames := m.vibeAIP.m.cache.frames
	m.playerState.Position = 30 * time.Second
	m.Update(tea.FocusMsg{})
	view := m.View()
	if got := m.vibeAIP.m.cache.frames; got != frames+1 {
		t.Fatalf("focus gain built %d frames, want 1", got-frames)
	}
	if !strings.Contains(ansi.Strip(view.Content), "0:30 / 1:01") {
		t.Fatalf("focus frame does not show the current position:\n%s", ansi.Strip(view.Content))
	}
	if !view.ReportFocus {
		t.Fatal("focus gain must keep terminal focus reporting on")
	}
}

func TestRenderReportsFocusInEmptyAndCachedViews(t *testing.T) {
	m := newModel(nil)
	if !m.View().ReportFocus {
		t.Fatal("empty view must keep terminal focus reporting on")
	}
	m.width, m.height = 80, 24
	if !m.View().ReportFocus {
		t.Fatal("first sized view must keep terminal focus reporting on")
	}
	m.Update(tea.BlurMsg{})
	if !m.View().ReportFocus {
		t.Fatal("cached blurred view must keep terminal focus reporting on")
	}
}

func TestRenderPausedPlayerHoldsStaticFrame(t *testing.T) {
	m, at := frozenPlayer(t)
	frames := m.vibeAIP.m.cache.frames
	for i := 1; i <= 90; i++ {
		at = at.Add(stageFrameStep)
		m.Update(stageTickMsg(at))
		m.Update(glowTickMsg(at))
		m.Update(playerStateMsg(m.playerState))
		if i%30 == 0 {
			m.Update(tickMsg(at))
		}
		m.View()
	}
	if got := m.vibeAIP.m.cache.frames; got != frames {
		t.Fatalf("idle ticks rebuilt %d frames after the pause settled, want 0", got-frames)
	}
}

func TestRenderBlurredPausedPlayerHoldsStaticFrame(t *testing.T) {
	m, at := frozenPlayer(t)
	m.Update(tea.BlurMsg{})
	frames := m.vibeAIP.m.cache.frames
	for i := 1; i <= 90; i++ {
		at = at.Add(stageFrameStep)
		m.Update(stageTickMsg(at))
		m.Update(glowTickMsg(at))
		m.Update(playerStateMsg(m.playerState))
		if i%30 == 0 {
			m.Update(tickMsg(at))
		}
		m.View()
	}
	if got := m.vibeAIP.m.cache.frames; got != frames {
		t.Fatalf("blurred idle ticks rebuilt %d frames after the pause settled, want 0", got-frames)
	}
}

func TestRenderPausedPlayerRedrawsOnChange(t *testing.T) {
	m, at := frozenPlayer(t)
	frames := m.vibeAIP.m.cache.frames

	m.Update(tea.WindowSizeMsg{Width: 120, Height: 40})
	view := m.View()
	if got := m.vibeAIP.m.cache.frames; got != frames+1 {
		t.Fatalf("resize built %d frames, want 1", got-frames)
	}
	if got := strings.Count(ansi.Strip(view.Content), "\n") + 1; got != 40 {
		t.Fatalf("resized frame has %d lines, want 40", got)
	}

	frames = m.vibeAIP.m.cache.frames
	m.Update(stageKeyMsg("?"))
	m.View()
	if got := m.vibeAIP.m.cache.frames; got != frames+1 {
		t.Fatalf("key input built %d frames, want 1", got-frames)
	}

	frames = m.vibeAIP.m.cache.frames
	m.Update(stageCoverMsg{key: "1", img: image.NewRGBA(image.Rect(0, 0, 4, 4))})
	m.View()
	if got := m.vibeAIP.m.cache.frames; got != frames+1 {
		t.Fatalf("cover arrival built %d frames, want 1", got-frames)
	}

	frames = m.vibeAIP.m.cache.frames
	m.playerState.Playing = true
	at = at.Add(stageFrameStep)
	m.Update(playerStateMsg(m.playerState))
	m.Update(stageTickMsg(at))
	m.View()
	if got := m.vibeAIP.m.cache.frames; got != frames+1 {
		t.Fatalf("resume built %d frames, want 1", got-frames)
	}

	frames = m.vibeAIP.m.cache.frames
	for range 30 {
		at = at.Add(stageFrameStep)
		m.Update(stageTickMsg(at))
		m.View()
	}
	if got := m.vibeAIP.m.cache.frames; got != frames+30 {
		t.Fatalf("resumed player built %d frames in 1s, want 30", got-frames)
	}
}

func TestRenderPausedToastAnimatesThenSettles(t *testing.T) {
	m, at := frozenPlayer(t)
	frames := m.vibeAIP.m.cache.frames
	m.Update(UpdateNoticeMsg{Tag: "9.9.9"})
	at = at.Add(stageFrameStep)
	m.Update(stageTickMsg(at))
	m.View()
	if got := m.vibeAIP.m.cache.frames; got == frames {
		t.Fatal("a toast while paused did not redraw the scene")
	}
	for range 120 {
		at = at.Add(stageFrameStep)
		m.Update(stageTickMsg(at))
		m.View()
	}
	frames = m.vibeAIP.m.cache.frames
	for range 60 {
		at = at.Add(stageFrameStep)
		m.Update(stageTickMsg(at))
		m.View()
	}
	if got := m.vibeAIP.m.cache.frames; got != frames {
		t.Fatalf("idle ticks rebuilt %d frames after the toast left, want 0", got-frames)
	}
}

func TestRenderIntroKeepsAnimating(t *testing.T) {
	m := newModel(nil)
	m.width, m.height = 100, 30
	m.vibeAIP.m.ticking = true
	base := time.Unix(1000, 0)
	m.vibeAIP.m.last = base
	m.vibeAIP.m.cache.tick(base)
	m.vibeAIP.m.cache.frames = 0
	for i := 1; i <= 60; i++ {
		m.Update(stageTickMsg(base.Add(time.Duration(i) * stageFrameStep)))
		m.View()
	}
	if got := m.vibeAIP.m.cache.frames; got != 60 {
		t.Fatalf("intro built %d frames in 2s, want 60", got)
	}
}

func TestRenderOnboardingKeepsAnimating(t *testing.T) {
	m := newModel(nil)
	m.vibeAIP.m.st.Onboard([3]bool{})
	if phase := m.vibeAIP.m.st.Phase(); phase != stage.PhOnboard {
		t.Fatalf("phase = %d, want onboarding", phase)
	}
	m.width, m.height = 100, 30
	m.vibeAIP.m.ticking = true
	base := time.Unix(1000, 0)
	m.vibeAIP.m.last = base
	m.vibeAIP.m.cache.tick(base)
	m.vibeAIP.m.cache.frames = 0
	for i := 1; i <= 60; i++ {
		m.Update(stageTickMsg(base.Add(time.Duration(i) * stageFrameStep)))
		m.View()
	}
	if got := m.vibeAIP.m.cache.frames; got != 60 {
		t.Fatalf("onboarding built %d frames in 2s, want 60", got)
	}
}
