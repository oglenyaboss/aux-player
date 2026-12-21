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

	// The stage jump this burst belongs to (lyID is its host seq): the
	// player's correlated SeekLineID outcome is delivered back against
	// these. outcomeID is the last delivered outcome, kept across resets
	// so a repeated poll broadcast never settles the same jump twice.
	lyID       uint64
	lyKey      string
	lyGen      uint64
	lySeq      uint64
	outcomeID  uint64
	outcomeErr string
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
	s.lyID = 0
	s.lyKey = ""
	s.lyGen = 0
	s.lySeq = 0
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
	s.lyID = 0
	s.lyKey = ""
	s.lyGen = 0
	s.lySeq = 0
	s.seq++
	return pos, s.seq, true
}

// registerLyricsSeek enters an absolute line target into the same burst the
// arrow seeks accumulate on, so a following arrow continues from the line
// and a newer target of either kind supersedes this one. It also records
// the stage jump (key/gen/seq) the correlated player outcome answers.
func (m *Model) registerLyricsSeek(trackID string, pos time.Duration, gen uint64, lyKey string, lyGen, lySeq uint64) uint64 {
	s := &m.seek
	s.mu.Lock()
	defer s.mu.Unlock()
	s.trackID = trackID
	s.target = pos
	s.until = time.Now().Add(seekBurstWindow)
	s.gen = gen
	s.seq++
	s.lyID = s.seq
	s.lyKey = lyKey
	s.lyGen = lyGen
	s.lySeq = lySeq
	return s.seq
}

// takeSeekLineOutcome consumes the correlated outcome of the registered
// stage jump from a player state, once per host sequence. A matched
// failure clears the burst so a retry rebases on the real position. An
// outcome for a superseded or already-delivered jump is stale: it is
// consumed silently so its raw error never surfaces and the newer burst
// it arrives behind is never reset.
func (m *Model) takeSeekLineOutcome(s player.State) (key string, gen, seq uint64, ok bool, matched bool, stale bool) {
	if s.SeekLineID == 0 {
		return "", 0, 0, false, false, false
	}
	ss := &m.seek
	ss.mu.Lock()
	defer ss.mu.Unlock()
	if s.SeekLineID == ss.outcomeID {
		if s.Error != "" && s.Error != ss.outcomeErr {
			// The ID only names the last settled jump; a different
			// error carrying it is a new failure (e.g. the stream
			// died after a confirmed jump), not a repeat of the old
			// outcome, so let the caller surface it.
			return "", 0, 0, false, false, false
		}
		return "", 0, 0, false, false, true
	}
	ss.outcomeID = s.SeekLineID
	ss.outcomeErr = s.Error
	if ss.lyID == 0 || ss.lyID != s.SeekLineID {
		return "", 0, 0, false, false, true
	}
	key, gen, seq, ok = ss.lyKey, ss.lyGen, ss.lySeq, s.SeekLineOK
	if !ok {
		ss.clearLocked()
		ss.seq++
	} else {
		ss.lyID = 0
		ss.lyKey = ""
		ss.lyGen = 0
		ss.lySeq = 0
	}
	return key, gen, seq, ok, true, false
}

// seekLinePlayerCmd lands playback on pos for playback generation gen
// through the player's precise line seek, under the same execution lock and
// latest-sequence check as the arrow seeks: a superseded command never
// dispatches, and a failure clears the burst so a retry rebases on reality.
// A player with the correlated form reports the outcome on its state once
// the jump presents (or fails), so a nil dispatch alone settles nothing
// here; players without it keep the dispatch verdict.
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
		withID, hasWithID := p.(player.LineSeekerWithID)
		ls, hasLine := p.(player.LineSeeker)
		if !hasWithID && !hasLine {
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
		fail := func(err error) tea.Msg {
			s.mu.Lock()
			if s.seq == seq {
				s.clearLocked()
				s.seq++
			}
			s.mu.Unlock()
			return done(false)
		}
		if hasWithID {
			if err := withID.SeekLineWithID(gen, pos, seq); err != nil {
				return fail(err)
			}
			return nil
		}
		if err := ls.SeekLine(gen, pos); err != nil {
			return fail(err)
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
