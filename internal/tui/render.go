package tui

import (
	"time"

	"github.com/oglenyaboss/aux-player/internal/provider"
	"github.com/oglenyaboss/aux-player/internal/stage"
)

const blurredFrameInterval = time.Second

// renderCache keeps the last scene frame and decides when View builds the next
// one. The stage tick drives its clock: while the scene animates it draws once
// per tick, while the terminal is blurred at most once per second, and when
// the scene holds still it draws only after a visible change.
type renderCache struct {
	content string
	w, h    int
	drawn   bool
	drawnAt time.Time
	now     time.Time
	dirty   bool
	force   bool
	frames  int // frames built; tests assert the render frequency
}

// tick moves the cache clock to the stage tick's time.
func (c *renderCache) tick(now time.Time) { c.now = now }

// invalidate marks the scene changed since the last frame; the next tick draws
// it, so several events inside one tick still cost one frame.
func (c *renderCache) invalidate() { c.dirty = true }

// redraw asks the next View to build a frame regardless of the tick clock.
// Input and focus changes use it; a blurred view still keeps its one-second cap.
func (c *renderCache) redraw() { c.force = true }

// frame returns the cached content while it is still current and calls draw
// otherwise. w and h are the terminal size of the calling view; still marks a
// scene that holds a static frame until something changes.
func (c *renderCache) frame(w, h int, blurred, still bool, draw func() string) string {
	if !c.due(w, h, blurred, still) {
		return c.content
	}
	c.content = draw()
	c.w, c.h = w, h
	c.drawn = true
	c.dirty = false
	c.force = false
	c.drawnAt = c.now
	c.frames++
	return c.content
}

func (c *renderCache) due(w, h int, blurred, still bool) bool {
	if !c.drawn || w != c.w || h != c.h {
		return true
	}
	if blurred {
		if c.now.Sub(c.drawnAt) < blurredFrameInterval {
			return false
		}
		return !still || c.dirty || c.force
	}
	if c.force {
		return true
	}
	if !c.dirty {
		return false
	}
	return c.now.IsZero() || c.now.After(c.drawnAt)
}

// stageSettledPaused reports a playback screen paused on the track it draws:
// only there may the scene hold its last frame.
func (m *Model) stageSettledPaused() bool {
	s := m.playerState
	if s.Track == nil || s.Playing || s.Loading || m.vibeAIP.m.st.Phase() != stage.PhPlay {
		return false
	}
	return m.vibeAIP.m.st.OnTrack(PlaybackID(*s.Track))
}

// samePlaybackTrack reports whether both states name the same track; nil and
// nil match, a nil and a track do not.
func samePlaybackTrack(a, b *provider.Track) bool {
	if a == nil || b == nil {
		return a == b
	}
	return PlaybackID(*a) == PlaybackID(*b)
}
