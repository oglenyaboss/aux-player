package tui

import (
	"context"
	"errors"

	tea "charm.land/bubbletea/v2"
	"github.com/oglenyaboss/aux-player/internal/lyrics"
	"github.com/oglenyaboss/aux-player/internal/player"
	"github.com/oglenyaboss/aux-player/internal/provider"
	"github.com/oglenyaboss/aux-player/internal/provider/apple"
	"github.com/oglenyaboss/aux-player/internal/stage"
)

// lyricsFetcher is the optional provider capability behind the Lyrics view:
// only the Apple provider fetches syllable lyrics, for the track it is handed.
type lyricsFetcher interface {
	Lyrics(ctx context.Context, track provider.Track) (*lyrics.Document, error)
}

// lyricsState is the host's one lookup at a time: the stage occurrence it
// answers (Key, Gen), the playback generation captured when it started and
// the cancel that ends it. A missing lyrics provider never starts one.
type lyricsState struct {
	seq      uint64
	key      string
	gen      uint64
	pgen     uint64
	cancel   context.CancelFunc
	inflight bool
	settled  bool
	awaiting bool
}

type lyricsJumpDoneMsg struct {
	key string
	gen uint64
	seq uint64
	ok  bool
}

func (m *Model) lyricsStage() *stage.Model {
	if m.vibeAIP == nil || m.vibeAIP.m == nil {
		return nil
	}
	return m.vibeAIP.m.st
}

// lyricsDoneMsg carries a finished lookup back to Update, where stale
// answers (closed, superseded, previous playback occurrence) are dropped.
type lyricsDoneMsg struct {
	seq  uint64
	key  string
	gen  uint64
	pgen uint64
	doc  *lyrics.Document
	kind stage.LyricsErrorKind
}

// syncLyricsSeekPrecise tells the stage whether the active backend can land
// a jump on the authored line; without a LineSeeker the stage still reads
// and follows but offers no jump.
func (m *Model) syncLyricsSeekPrecise() {
	if m.vibeAIP == nil || m.vibeAIP.m == nil || m.vibeAIP.m.st == nil {
		return
	}
	_, withID := m.player.(player.LineSeekerWithID)
	_, line := m.player.(player.LineSeeker)
	m.vibeAIP.m.st.SetLyricsSeekPrecise(withID || line)
}

// lyricsTrackMatches reports whether track is the recording the stage named:
// by playback ID, or by the artist-title key a nameless stage track carries.
func lyricsTrackMatches(key string, track *provider.Track) bool {
	if key == "" || track == nil {
		return false
	}
	return PlaybackID(*track) == key || track.Artist+" "+track.Title == key
}

func (m *Model) currentLyricsTrack(key string) (provider.Track, bool) {
	if !lyricsTrackMatches(key, m.playerState.Track) {
		return provider.Track{}, false
	}
	return *m.playerState.Track, true
}

// startLyricsLookup begins the cancellable fetch the stage asked for. Only
// the recording the player is on now is fetched, under the occurrence the
// stage named; a repeat request for the lookup already running is dropped,
// and an unresolved or unsupported request fails at once without a call.
func (m *Model) startLyricsLookup(req stage.LyricsRequest) tea.Cmd {
	pgen := m.playerState.Generation
	if m.lyrics.inflight && m.lyrics.key == req.Key && m.lyrics.gen == req.Gen && m.lyrics.pgen == pgen {
		return nil
	}
	if m.lyrics.settled && m.lyrics.key == req.Key && m.lyrics.gen == req.Gen && m.lyrics.pgen == pgen {
		return nil
	}
	m.cancelLyrics()
	m.lyrics.seq++
	seq := m.lyrics.seq
	m.lyrics.key, m.lyrics.gen, m.lyrics.pgen = req.Key, req.Gen, pgen
	m.lyrics.settled = false
	m.lyrics.awaiting = false

	fail := func(kind stage.LyricsErrorKind) tea.Cmd {
		m.lyrics.inflight = true
		return func() tea.Msg {
			return lyricsDoneMsg{seq: seq, key: req.Key, gen: req.Gen, pgen: pgen, kind: kind}
		}
	}
	fetcher, ok := m.provider.(lyricsFetcher)
	if !ok {
		return fail(stage.LyricsErrMissing)
	}
	track, ok := m.currentLyricsTrack(req.Key)
	if !ok {
		m.lyrics.awaiting = true
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background()) //nolint:gosec // G118: cancel is stored on the lookup and called by cancelLyrics
	m.lyrics.cancel = cancel
	m.lyrics.inflight = true
	return func() tea.Msg {
		doc, err := fetcher.Lyrics(ctx, track)
		switch {
		case err != nil:
			return lyricsDoneMsg{seq: seq, key: req.Key, gen: req.Gen, pgen: pgen, kind: lyricsErrKind(err)}
		case doc == nil:
			return lyricsDoneMsg{seq: seq, key: req.Key, gen: req.Gen, pgen: pgen, kind: stage.LyricsErrMissing}
		default:
			return lyricsDoneMsg{seq: seq, key: req.Key, gen: req.Gen, pgen: pgen, doc: doc}
		}
	}
}

// cancelLyricsLookup ends the lookup for one stage occurrence, as the stage
// asks when its view closes; a newer occurrence is left running.
func (m *Model) cancelLyricsLookup(key string, gen uint64) {
	if m.lyrics.key != key || m.lyrics.gen != gen {
		return
	}
	m.cancelLyrics()
	m.lyrics.seq++
	m.lyrics.settled = false
	m.lyrics.awaiting = false
}

func (m *Model) cancelLyrics() {
	if m.lyrics.cancel != nil {
		m.lyrics.cancel()
		m.lyrics.cancel = nil
	}
	m.lyrics.inflight = false
}

// lyricsErrKind maps a provider failure onto the stage's kinds. Only the
// provider's typed missing outcome is missing; everything else unknown is
// temporary, and no outcome but a positive one is ever instrumental here.
func lyricsErrKind(err error) stage.LyricsErrorKind {
	switch {
	case errors.Is(err, apple.ErrLyricsMissing):
		return stage.LyricsErrMissing
	case errors.Is(err, apple.ErrLyricsInaccessible):
		return stage.LyricsErrInaccessible
	default:
		return stage.LyricsErrTemporary
	}
}

// handleLyricsDone delivers a finished lookup to the stage, unless it was
// superseded, cancelled or the player has moved to another recording.
func (m *Model) handleLyricsDone(msg lyricsDoneMsg) {
	if !m.lyrics.inflight || msg.seq != m.lyrics.seq || msg.key != m.lyrics.key ||
		msg.gen != m.lyrics.gen || msg.pgen != m.lyrics.pgen {
		return
	}
	m.cancelLyrics()
	m.lyrics.settled = msg.doc != nil
	m.lyrics.awaiting = false
	if !lyricsTrackMatches(msg.key, m.playerState.Track) {
		return
	}
	st := m.vibeAIP.m.st
	if msg.doc != nil {
		st.SetLyrics(msg.gen, msg.doc)
	} else {
		st.LyricsFailed(msg.gen, msg.kind)
	}
}

// lyricsOnState keeps the lookup tied to the playback it started for: a
// different recording cancels it at once so its answer can never land, and
// a new occurrence of the same recording (repeat, restart) starts over
// under the stage generation that is still open.
func (m *Model) lyricsOnState(s player.State) tea.Cmd {
	if m.lyrics.key == "" {
		return nil
	}
	st := m.lyricsStage()
	open := st != nil && st.LyricsOpen()
	if !lyricsTrackMatches(m.lyrics.key, s.Track) {
		m.cancelLyrics()
		m.lyrics.seq++
		m.lyrics.settled = false
		m.lyrics.awaiting = open
		if st != nil {
			st.ClearLyricsOccurrence()
		}
		if s.Generation != 0 {
			m.lyrics.pgen = s.Generation
		}
		return nil
	}
	if !open {
		if m.lyrics.inflight {
			m.cancelLyrics()
			m.lyrics.seq++
			m.lyrics.settled = false
			m.lyrics.awaiting = false
			return nil
		}
		if s.Generation != 0 && s.Generation != m.lyrics.pgen {
			m.lyrics.settled = false
			m.lyrics.awaiting = false
			m.lyrics.pgen = s.Generation
			if st != nil {
				st.ClearLyricsOccurrence()
			}
		}
		return nil
	}
	if m.lyrics.awaiting && !m.lyrics.inflight {
		return m.startLyricsLookup(stage.LyricsRequest{Key: m.lyrics.key, Gen: m.lyrics.gen})
	}
	if s.Generation != 0 && s.Generation != m.lyrics.pgen {
		m.cancelLyrics()
		m.lyrics.seq++
		m.lyrics.settled = false
		m.lyrics.awaiting = true
		if st != nil {
			st.ClearLyricsOccurrence()
		}
		return m.startLyricsLookup(stage.LyricsRequest{Key: m.lyrics.key, Gen: m.lyrics.gen})
	}
	return nil
}

// lyricsOnEngineReady restarts an in-flight lookup on the new engine's
// playback generation when the view is still open on the same recording.
func (m *Model) lyricsOnEngineReady() tea.Cmd {
	if m.lyrics.key == "" {
		return nil
	}
	req := stage.LyricsRequest{Key: m.lyrics.key, Gen: m.lyrics.gen}
	st := m.lyricsStage()
	open := st != nil && st.LyricsOpen()
	m.cancelLyrics()
	m.lyrics.seq++
	m.lyrics.settled = false
	if st != nil {
		st.ClearLyricsOccurrence()
	}
	if !open {
		m.lyrics.awaiting = false
		return nil
	}
	m.lyrics.awaiting = true
	return m.startLyricsLookup(req)
}

func (m *Model) handleLyricsJumpDone(msg lyricsJumpDoneMsg) {
	if st := m.lyricsStage(); st != nil {
		st.LyricsJumpDone(msg.key, msg.gen, msg.seq, msg.ok)
	}
}

// lyricsJumpCmd submits the browsed line's absolute start through the same
// latest-wins sequence as the arrow seeks, landing with SeekLine for the
// playback occurrence the player is on now. A backend without precise
// landing, a stale stage occurrence or another recording gets no dispatch.
func (m *Model) lyricsJumpCmd(j stage.LyricsJump) tea.Cmd {
	track, ok := m.currentLyricsTrack(j.Key)
	if !ok || j.Key != m.lyrics.key || j.Gen != m.lyrics.gen {
		return nil
	}
	_, withID := m.player.(player.LineSeekerWithID)
	_, line := m.player.(player.LineSeeker)
	if !withID && !line {
		return func() tea.Msg {
			return lyricsJumpDoneMsg{key: j.Key, gen: j.Gen, seq: j.Seq, ok: false}
		}
	}
	pos := clampSeek(j.Pos, track.Duration)
	seq := m.registerLyricsSeek(PlaybackID(track), pos, m.playerState.Generation, j.Key, j.Gen, j.Seq)
	return m.seekLinePlayerCmd(j.Key, j.Gen, j.Seq, pos, seq, m.playerState.Generation)
}
