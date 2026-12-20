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
	gen     uint64 // playback generation of a pending SeekLine; 0 for arrow seeks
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
	s.gen = 0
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
	s.gen = 0
	s.seq++
	return pos, s.seq, true
}

// registerLyricsSeek enters an absolute line target into the same burst the
// arrow seeks accumulate on, so a following arrow continues from the line
// and a newer target of either kind supersedes this one.
func (m *Model) registerLyricsSeek(trackID string, pos time.Duration, gen uint64) uint64 {
	s := &m.seek
	s.mu.Lock()
	defer s.mu.Unlock()
	s.trackID = trackID
	s.target = pos
	s.until = time.Now().Add(seekBurstWindow)
	s.gen = gen
	s.seq++
	return s.seq
}

// seekLinePlayerCmd lands playback on pos for playback generation gen
// through the player's precise line seek, under the same execution lock and
// latest-sequence check as the arrow seeks: a superseded command never
// dispatches, and a failure clears the burst so a retry rebases on reality.
func (m *Model) seekLinePlayerCmd(key string, sgen, sseq uint64, pos time.Duration, seq, gen uint64) tea.Cmd {
	s := &m.seek
	p := m.player
	return func() tea.Msg {
		done := func(ok bool) tea.Msg {
			return lyricsJumpDoneMsg{key: key, gen: sgen, seq: sseq, ok: ok}
		}
		if p == nil {
			return done(false)
		}
		ls, ok := p.(player.LineSeeker)
		if !ok {
			return done(false)
		}
		s.execMu.Lock()
		defer s.execMu.Unlock()
		s.mu.Lock()
		latest := s.seq == seq && s.gen == gen
		s.mu.Unlock()
		if !latest {
			return nil
		}
		if err := ls.SeekLine(gen, pos); err != nil {
			s.mu.Lock()
			if s.seq == seq {
				s.clearLocked()
				s.seq++
			}
			s.mu.Unlock()
			return done(false)
		}
		return done(true)
	}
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
