package tui

import (
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/oglenyaboss/aux-player/internal/player"
)

const seekStep = 10 * time.Second
const seekBurstWindow = 600 * time.Millisecond

type seekState struct {
	mu      sync.Mutex
	execMu  sync.Mutex
	trackID string
	target  time.Duration
	until   time.Time
	seq     uint64
}

func clampSeek(pos, dur time.Duration) time.Duration {
	if pos < 0 {
		return 0
	}
	if dur > 0 && pos > dur {
		return dur
	}
	return pos
}

func (s *seekState) clearLocked() {
	s.trackID = ""
	s.target = 0
	s.until = time.Time{}
}

func (s *seekState) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.clearLocked()
	s.seq++
}

func (m *Model) nextSeekTarget(right bool) (time.Duration, uint64, bool) {
	track := m.playerState.Track
	if track == nil {
		return 0, 0, false
	}
	s := &m.seek
	step := -seekStep
	if right {
		step = seekStep
	}
	id := PlaybackID(*track)
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	base := clampSeek(m.playerState.Position, track.Duration)
	if s.trackID == id && !s.until.IsZero() && now.Before(s.until) {
		base = clampSeek(s.target, track.Duration)
	} else {
		s.trackID = id
	}
	pos := clampSeek(base+step, track.Duration)
	s.target = pos
	s.until = now.Add(seekBurstWindow)
	s.seq++
	return pos, s.seq, true
}

func (m *Model) seekPlayerCmd(pos time.Duration, seq uint64) tea.Cmd {
	s := &m.seek
	return m.playerCmd(func(p player.Player) error {
		s.execMu.Lock()
		defer s.execMu.Unlock()
		s.mu.Lock()
		latest := s.seq
		s.mu.Unlock()
		if seq != latest {
			return nil
		}
		if err := p.Seek(pos); err != nil {
			s.mu.Lock()
			if s.seq == seq {
				s.clearLocked()
				s.seq++
			}
			s.mu.Unlock()
			return err
		}
		return nil
	})
}
