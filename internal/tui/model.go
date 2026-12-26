package tui

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/oglenyaboss/aux-player/internal/chatgpt"
	"github.com/oglenyaboss/aux-player/internal/config"
	"github.com/oglenyaboss/aux-player/internal/library"
	"github.com/oglenyaboss/aux-player/internal/player"
	"github.com/oglenyaboss/aux-player/internal/provider"
	"github.com/oglenyaboss/aux-player/internal/stage"
	"github.com/oglenyaboss/aux-player/internal/tui/art"
	"github.com/oglenyaboss/aux-player/internal/vibeai/llm"
)

// ── Messages ──────────────────────────────────────────────────────────────

type playerStateMsg player.State
type tickMsg time.Time
type glowTickMsg time.Time
type errMsg struct{ err error }

type SessionExpiredMsg struct{}
type SessionRestoredMsg struct{}

// ── Model ─────────────────────────────────────────────────────────────────

// Model hosts the AUX scene: it owns the player bridge, the agent bridge and
// the screen, renders the scene full-screen and forwards keys to it.
type Model struct {
	cfg      *config.Config
	provider provider.Provider
	player   player.Player

	width, height int
	blurred       bool // the terminal reported lost focus; without a report the scene stays animated

	playerState player.State
	stateCh     <-chan player.State
	seek        seekState
	lyrics      lyricsState

	queueIDs      []string                  // current playback queue IDs
	queueTracks   []provider.Track          // full track objects for the agent's stream top-up
	qOps          []queueOp                 // queue mutations waiting for the FIFO worker
	qActive       bool                      // a queue mutation is with the player
	qKind         queueOpKind               // kind of the mutation with the player
	qGen          int                       // structural queue version; index ops from an older version are stale
	queueSetGen   int                       // confirmed queue replacements; a queue save belongs to one generation
	queueSave     saveQueueState            // the playlist the confirmed queue was saved into, with its saved prefix
	saveSerial    int                       // serial of the latest queue save; older completions are stale
	saveFlight    bool                      // a queue save is with the provider
	saveRefill    []string                  // queue snapshot of a refill that landed while a save was in flight
	qFailedSetGen int                       // musicPlayGen of the last refused set; appends bound to it drop
	pendingGather *pendingConfirm           // a gather set held apart from the pending queue for the delayed flush
	pendingPick   *pendingConfirm           // a first-pick set held for the delayed flush to confirm or refuse
	pendingStates []player.State            // snapshots held while a queue op is in flight, reconciled when it lands
	stateGenFloor uint64                    // newest player generation of the queue a set replaced; older snapshots never apply
	awaitingState bool                      // a transport op landed; the playing row is stale until the next state arrives
	lastInsertAt  int                       // index the last confirmed insert landed at; -1 when none is current
	recentTracks  []provider.Track          // tracks played this launch, newest first
	musicTracks   map[string]provider.Track // the music screen's song rows, keyed by their item ID
	library       *library.Store            // the library on disk; nil until musicLibrary opens it
	libraryOf     string                    // the provider type and token the store was opened for
	musicChecks   int                       // background library refreshes in flight
	musicFound    map[string]musicSearchHit // recent searches by query
	musicPlayGen  int
	userSerial    int             // host serial of user agent requests: new stream (held included), typed steer, fresh turn
	retiringMu    sync.Mutex      // guards retiring runs detached from the live/gather slots until their close lands
	retiring      []*vibeAIRun    // detached runs whose engines still close; quit visits them until the close removes them
	musicLast     *musicSelection // the manual selection the queue holds; nil once replaced
	saves         map[string]saveState

	artHTTP          *http.Client
	supportsArtColor func() bool

	// Agent session and the scene that draws it.
	vibeAI  *vibeAIRun
	vibeAIP *vibeAIPanel

	// appleLogin carries the asks from the Apple Music onboarding step;
	// lastfm and discord are the host's switches for scrobbling and presence.
	appleLogin chan<- struct{}
	lastfm     func(string)
	discord    func(bool)

	// The settings overlay's ChatGPT state: the sign-in store opens lazily under
	// its mutex, the usage limits come from the engine goroutine through the
	// atomic pointer.
	chatgptMu   sync.Mutex
	chatgpt     *chatgpt.Store
	limits      atomic.Pointer[llm.Limits]
	settingsErr string

	// Errors / status messages
	errMsg    string
	errExpiry time.Time

	// Debug log
	debugLog []string
	logW     io.Writer
}

func New(cfg *config.Config, prov provider.Provider, plyr player.Player, opts Options) *Model {
	m := &Model{
		cfg:      cfg,
		provider: prov,
		player:   plyr,
		artHTTP:  &http.Client{Timeout: 5 * time.Second},
		// Album covers need at least a 256-colour terminal to look reasonable;
		// on 16-colour/ASCII terminals the scene skips the download entirely.
		supportsArtColor: art.SupportsColor,
		appleLogin:       opts.AppleLogin,
		lastfm:           opts.Lastfm,
		discord:          opts.Discord,
		saves:            map[string]saveState{},
		lastInsertAt:     -1,
	}
	if plyr != nil {
		m.stateCh = plyr.Subscribe()
	}
	m.vibeAI = newVibeAIRun()
	m.vibeAIP = &vibeAIPanel{m: newStageScreen(m)}
	m.syncLyricsSeekPrecise()
	m.logW = opts.DebugLog
	for _, line := range opts.InitialLogs {
		m.appendLog(line)
	}
	if opts.Backend != "" {
		m.appendLog("[engine] backend: " + opts.Backend)
	}
	if opts.ScanNotice != "" {
		m.appendLog("[local] " + opts.ScanNotice)
		if len(opts.InitialTracks) == 0 {
			m.errMsg = opts.ScanNotice
			m.errExpiry = time.Now().Add(30 * time.Second)
		}
	}
	if opts.UpdateNotice != nil {
		m.appendLog("[updater] " + opts.UpdateNotice.text())
		m.vibeAIP.m.notice = opts.UpdateNotice
	}
	if len(opts.InitialTracks) > 0 {
		ids := make([]string, len(opts.InitialTracks))
		for i, t := range opts.InitialTracks {
			ids[i] = PlaybackID(t)
		}
		m.queueTracks = append([]provider.Track{}, opts.InitialTracks...)
		m.queueIDs = ids
	}
	return m
}

func (m *Model) Init() tea.Cmd {
	cmds := []tea.Cmd{
		tick(),
		glowTick(),
		waitVibeAI(m.vibeAI.events),
	}
	if m.stateCh != nil {
		cmds = append(cmds, waitForState(m.stateCh))
	}
	if m.player != nil {
		cmds = append(cmds, m.restoreAudioSettings()...)
	}
	return tea.Batch(cmds...)
}

func (m *Model) restoreAudioSettings() []tea.Cmd {
	var cmds []tea.Cmd
	if m.cfg.Volume != nil {
		v := m.cfg.VolumeOrDefault()
		cmds = append(cmds, m.playerCmd(func(p player.Player) error {
			return p.SetVolume(v)
		}))
		m.appendLog(fmt.Sprintf("[vol] restored %.0f%% from config", v*100))
	}
	if len(m.cfg.EQBands) > 0 {
		bands := configEQBandsToPlayer(m.cfg.EQBands)
		cmds = append(cmds, m.playerCmd(func(p player.Player) error {
			return p.SetEqualizer(bands)
		}))
		m.appendLog("[eq] restored from config")
	}
	return cmds
}

// ── Timers ────────────────────────────────────────────────────────────────

func tick() tea.Cmd {
	return tea.Tick(time.Second, func(t time.Time) tea.Msg { return tickMsg(t) })
}

func glowTick() tea.Cmd {
	return tea.Tick(100*time.Millisecond, func(t time.Time) tea.Msg { return glowTickMsg(t) })
}

func waitForState(ch <-chan player.State) tea.Cmd {
	return func() tea.Msg {
		s, ok := <-ch
		if !ok {
			return nil
		}
		// Drain any additional buffered states, keeping only the most recent.
		// During a track transition the player fires a rapid burst of events
		// (paused → buffering → playing). Processing each one floods the event
		// loop and starves glowTick, causing the animation to freeze. Collapsing
		// the burst into a single Update cycle keeps the UI responsive.
		for {
			if strings.Contains(s.Error, "CONTENT_RESTRICTED") {
				return playerStateMsg(s)
			}
			select {
			case newer, ok := <-ch:
				if !ok {
					return playerStateMsg(s)
				}
				s = newer
			default:
				return playerStateMsg(s)
			}
		}
	}
}

// ── Update ────────────────────────────────────────────────────────────────

func (m *Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	var cmds []tea.Cmd

	switch msg := msg.(type) {

	case tea.FocusMsg:
		if m.blurred && m.logW != nil {
			m.appendLog("[render] focus gained")
		}
		m.blurred = false
		m.syncStageNow()
		m.vibeAIP.m.cache.redraw()

	case tea.BlurMsg:
		if !m.blurred && m.logW != nil {
			m.appendLog("[render] focus lost")
		}
		m.blurred = true

	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height

	case vibeAIProgressMsg, vibeAIAskMsg, vibeAIPickMsg, vibeAIPlaylistMsg, vibeAIDoneMsg, vibeAISavedMsg, saveQueueDoneMsg, stageTickMsg, stageCoverMsg, stageStepMsg, stageModelsMsg, stageMemoryMsg, stageRatedMsg, AppleLoginMsg,
		VibeAIAnswersMsg, VibeAISubmitMsg, VibeAINewStreamMsg, VibeAIStopGatherMsg, VibeAICancelMsg, VibeAIActionMsg, VibeAILaterMsg, VibeAIRateMsg:
		cmds = append(cmds, m.handleVibeAIMsg(msg))

	case queueDoneMsg:
		cmds = append(cmds, m.handleQueueDone(msg))

	case SaveTrackMsg, saveTrackDoneMsg:
		cmds = append(cmds, m.handleSaveMsg(msg))

	case musicLoadMsg, musicRowsMsg, musicPlayMsg, musicPlayAllMsg, musicCollectionMsg, musicAppendMsg, musicAppendTracksMsg, musicNextMsg, musicNextTracksMsg, musicFollowMsg,
		musicRefreshMsg, musicCheckedMsg:
		cmds = append(cmds, m.handleMusicMsg(msg))

	case tickMsg:
		if m.errMsg != "" && time.Now().After(m.errExpiry) {
			m.errMsg = ""
			m.vibeAIP.m.cache.invalidate()
		}
		cmds = append(cmds, tick())

	case glowTickMsg:
		cmds = append(cmds, glowTick())
		cmds = append(cmds, m.stageWake())

	case playerStateMsg:
		wasPlaying := m.playerState.Playing
		prevTrack := m.playerState.Track
		prevLoading := m.playerState.Loading
		prevErr := m.errMsg
		s := player.State(msg)
		stateErr := s.Error != ""
		seekSettled := false
		for _, line := range s.Logs {
			m.appendLog(line)
		}
		s.Logs = nil
		if key, gen, seq, ok, matched, stale := m.takeSeekLineOutcome(s); matched || stale {
			if matched {
				seekSettled = true
				// The correlated settler of the browsed jump: follow or the
				// localized retry, never the raw stream error on screen.
				if st := m.lyricsStage(); st != nil {
					st.LyricsJumpDone(key, gen, seq, ok)
				}
				if s.Error != "" {
					m.appendLog("[error] " + s.Error)
				}
			}
			// A stale outcome (superseded, or a repeat broadcast of one
			// already delivered) drops its raw error entirely and must
			// not reset the seek burst a newer jump owns.
			s.Error = ""
			stateErr = false
		}
		staleState := m.stateStaleForQueue(s)
		if staleState || m.earlySetSnapshot(s) {
			m.holdState(s)
		} else {
			cmds = append(cmds, m.applyPlayerState(s)...)
		}
		if cmd := m.vibeAIP.m.flush(); cmd != nil {
			cmds = append(cmds, cmd)
		}
		if !wasPlaying && m.playerState.Playing {
			m.appendLog("[player] playing")
		} else if wasPlaying && !m.playerState.Playing && !m.playerState.Loading {
			m.appendLog("[player] paused")
		}
		if seekSettled || stateErr || !samePlaybackTrack(prevTrack, s.Track) || prevLoading != s.Loading || wasPlaying != s.Playing || prevErr != m.errMsg {
			m.vibeAIP.m.cache.invalidate()
		}
		if m.stateCh != nil {
			cmds = append(cmds, waitForState(m.stateCh))
		}

	case DebugLogMsg:
		m.appendLog(string(msg))

	case UpdateNoticeMsg:
		m.appendLog("[updater] " + msg.text())
		m.vibeAIP.m.notice = &msg

	case lyricsDoneMsg:
		m.handleLyricsDone(msg)

	case lyricsJumpDoneMsg:
		m.handleLyricsJumpDone(msg)

	case EngineReadyMsg:
		m.seek.reset()
		m.player = msg.Player
		m.provider = msg.Provider
		m.syncLyricsSeekPrecise()
		if cmd := m.lyricsOnEngineReady(); cmd != nil {
			cmds = append(cmds, cmd)
		}
		m.library = nil
		m.stateCh = msg.Player.Subscribe()
		m.appendLog("[engine] backend: " + msg.Backend)
		cmds = append(cmds, waitForState(m.stateCh))
		cmds = append(cmds, m.vibeAIFlushPending())
		cmds = append(cmds, m.restoreAudioSettings()...)
		if _, ok := msg.Player.(player.AutoMixController); ok && m.vibeAIP.m.st.SettingsOpen() {
			m.vibeAIP.m.refreshSettings()
		}

	case InitErrMsg:
		m.appendLog("[init error] " + msg.Err.Error())
		m.errMsg = msg.Err.Error()
		m.errExpiry = time.Now().Add(30 * time.Second)
		m.vibeAIP.m.initErr = msg.Err.Error()

	case errMsg:
		m.appendLog("[error] " + msg.err.Error())
		m.errMsg = msg.err.Error()
		m.errExpiry = time.Now().Add(3 * time.Second)

	case SessionExpiredMsg:
		m.errMsg = "Session expired — opening browser to re-authenticate…"
		m.errExpiry = time.Now().Add(365 * 24 * time.Hour) // persists until restored

	case SessionRestoredMsg:
		m.errMsg = "✓ Re-authenticated with Apple Music"
		m.errExpiry = time.Now().Add(5 * time.Second)

	case RestartMsg:
		return m, tea.Quit

	case tea.KeyPressMsg:
		cmds = append(cmds, m.handleKey(msg))

	case tea.PasteMsg:
		cmds = append(cmds, m.vibeAIP.m.Paste(msg.Content))
	}

	if !stageQuiet(msg) {
		m.vibeAIP.m.cache.invalidate()
	}
	return m, tea.Batch(cmds...)
}

// stateStaleForQueue reports whether a snapshot cannot belong to the
// confirmed host queue: it names a different track at its position, runs
// past the queue end, or carries a generation from before the last set.
func (m *Model) stateStaleForQueue(s player.State) bool {
	if s.Generation > 0 && m.stateGenFloor > 0 && s.Generation <= m.stateGenFloor {
		return true
	}
	return !m.stateMatchesQueue(s)
}

// holdState keeps a snapshot that arrived while a queue mutation is in
// flight: the mutation may make it belong to the queue being confirmed, in
// which case replayPendingStates applies it then instead of losing it.
// earlySetSnapshot reports a snapshot from a playback generation the host
// has not confirmed a queue for yet, while a set is pending: the player
// broadcasts the new queue's first track before the set result lands, and
// accepting it would raise the generation floor to the new generation and
// reject every later snapshot of it. Held until the set confirms, even
// when the new queue shares its first track (or the old queue was empty).
func (m *Model) earlySetSnapshot(s player.State) bool {
	return s.Generation > 0 && s.Generation > m.playerState.Generation && m.queueHasSet()
}

func (m *Model) holdState(s player.State) {
	if !m.qActive && len(m.qOps) == 0 {
		return
	}
	if s.Generation > 0 && m.stateGenFloor > 0 && s.Generation <= m.stateGenFloor {
		return
	}
	m.pendingStates = append(m.pendingStates, s)
	if len(m.pendingStates) > 16 {
		m.pendingStates = m.pendingStates[len(m.pendingStates)-16:]
	}
}

// replayPendingStates applies held snapshots that belong to the queue just
// confirmed, in arrival order. Ones still unmatched stay held only while
// further mutations are queued behind the one that just landed.
func (m *Model) replayPendingStates() []tea.Cmd {
	if len(m.pendingStates) == 0 {
		return nil
	}
	held := m.pendingStates
	m.pendingStates = nil
	var cmds []tea.Cmd
	var keep []player.State
	for _, s := range held {
		if m.stateStaleForQueue(s) || m.earlySetSnapshot(s) {
			if len(m.qOps) > 0 && !m.stateGenStale(s) {
				keep = append(keep, s)
			}
			continue
		}
		cmds = append(cmds, m.applyPlayerState(s)...)
	}
	m.pendingStates = append(keep, m.pendingStates...)
	return cmds
}

func (m *Model) stateGenStale(s player.State) bool {
	return s.Generation > 0 && m.stateGenFloor > 0 && s.Generation <= m.stateGenFloor
}

// applyPlayerState lands one accepted snapshot: a restricted track is
// skipped through the FIFO, outcomes and refills hear it, and the stage
// follows. Held snapshots replay through here without resubscribing stateCh.
func (m *Model) applyPlayerState(s player.State) []tea.Cmd {
	var cmds []tea.Cmd
	prevTrack := m.playerState.Track
	prevLoading := m.playerState.Loading
	prevGen := m.playerState.Generation
	stateErr := s.Error != ""
	if s.Error != "" {
		if strings.Contains(s.Error, "CONTENT_RESTRICTED") {
			title := "track"
			if s.Track != nil {
				if s.Track.Artist != "" && s.Track.Title != "" {
					title = s.Track.Artist + " — " + s.Track.Title
				} else if s.Track.Title != "" {
					title = s.Track.Title
				}
			}
			m.appendLog(fmt.Sprintf("[skip] restricted: %s", title))
			if s.Error == player.ExplicitRestrictedError {
				m.errMsg = stage.Tr("Разреши Explicit на music.apple.com", "Allow Explicit on music.apple.com")
				m.errExpiry = time.Now().Add(4 * time.Second)
				if m.vibeAIP != nil && m.vibeAIP.m != nil && m.vibeAIP.m.st != nil && m.vibeAIP.m.lastErr != m.errMsg {
					m.vibeAIP.m.st.Toast(m.errMsg)
					if m.vibeAIP.m.st.MusicOpen() {
						m.vibeAIP.m.st.MusicNotice(m.errMsg)
					}
					m.vibeAIP.m.lastErr = m.errMsg
				}
			} else if m.player != nil {
				m.vibeAIP.m.st.Toast(fmt.Sprintf(stage.Tr("недоступно — пропущено: %s", "unavailable — skipped: %s"), title))
				advance := s.AdvanceOnSkip
				s.AdvanceOnSkip = nil
				if advance == nil {
					advance = m.player.Next
				}
				cmds = append(cmds, m.enqueueQueueOp(queueOp{kind: queueSkip, skip: advance, swapBound: m.pendingSwapToken()}))
			}
		} else {
			m.appendLog("[error] " + s.Error)
			m.errMsg = s.Error
			m.errExpiry = time.Now().Add(4 * time.Second)
		}
		s.Error = ""
	}
	s.SkippedID = ""
	if s.Track != nil && (m.playerState.Track == nil || m.playerState.Track.Title != s.Track.Title) {
		m.appendLog("[playing] " + s.Track.Artist + " — " + s.Track.Title)
		trackType := "catalog"
		if strings.HasPrefix(s.Track.ID, "i.") {
			trackType = "library"
		}
		pp := fmt.Sprintf("[playParams] id=%s type=%s", s.Track.ID, trackType)
		if s.Track.CatalogID != "" {
			pp += " catalogId=" + s.Track.CatalogID
		}
		m.appendLog(pp)
	}
	m.awaitingState = false
	m.noteRecent(s)
	m.vibeAIOnState(s)
	cmds = append(cmds, m.vibeAIHandoff(s), m.vibeAIStreamTick(s))
	m.playerState = s
	if stateErr || s.Track == nil || !samePlaybackTrack(prevTrack, s.Track) || s.Loading || prevLoading || (s.Generation != 0 && s.Generation != prevGen) {
		m.seek.reset()
	}
	m.syncStageNow()
	if cmd := m.lyricsOnState(s); cmd != nil {
		cmds = append(cmds, cmd)
	}
	return cmds
}

// stageQuiet reports messages whose scene changes the cache tracks itself.
func stageQuiet(msg tea.Msg) bool {
	switch msg.(type) {
	case glowTickMsg, tickMsg, playerStateMsg, stageTickMsg, DebugLogMsg, tea.FocusMsg, tea.BlurMsg, tea.WindowSizeMsg, tea.KeyPressMsg, tea.PasteMsg:
		return true
	}
	return false
}

func (m *Model) handleKey(msg tea.KeyPressMsg) tea.Cmd {
	k := stage.MapKey(keyName(msg))

	// ctrl+c always quits
	if k == "ctrl+c" {
		m.vibeAINoteLeave()
		m.closeVibeAIRuns()
		if m.player != nil {
			_ = m.player.Close()
		}
		return tea.Quit
	}

	// The scene keys first; whatever it declines and is not a player gesture
	// stops here.
	cmd, handled := m.vibeAIP.m.HandleKey(msg)
	if handled {
		return cmd
	}
	switch k {
	case "space", "n", "p", "left", "right":
		return m.transportCmd(k)
	}
	return cmd
}

func (m *Model) transportCmd(k string) tea.Cmd {
	switch k {
	case "space":
		return m.togglePlayPause()
	case "n":
		m.appendLog("[player] next")
		m.seek.reset()
		m.playerState.Loading = true
		return m.enqueueQueueOp(queueOp{kind: queueNext, swapBound: m.pendingSwapToken()})
	case "p":
		m.appendLog("[player] previous")
		m.seek.reset()
		m.playerState.Loading = true
		return m.enqueueQueueOp(queueOp{kind: queuePrev, swapBound: m.pendingSwapToken()})
	case "left":
		return m.vibeAIP.m.seekCmd(false)
	case "right":
		return m.vibeAIP.m.seekCmd(true)
	}
	return nil
}

func (m *Model) togglePlayPause() tea.Cmd {
	p, playing := m.player, m.playerState.Playing
	return func() tea.Msg {
		if p == nil {
			return errMsg{fmt.Errorf("no player")}
		}
		var err error
		if playing {
			err = p.Pause()
		} else {
			err = p.Play()
		}
		if err != nil {
			return errMsg{err}
		}
		return nil
	}
}

func (m *Model) playerCmd(fn func(player.Player) error) tea.Cmd {
	p := m.player
	return func() tea.Msg {
		if p == nil {
			return errMsg{fmt.Errorf("no player")}
		}
		if err := fn(p); err != nil {
			return errMsg{err}
		}
		return nil
	}
}

// ── View ──────────────────────────────────────────────────────────────────

func (m *Model) View() tea.View {
	v := tea.View{AltScreen: true, ReportFocus: true}
	if m.width == 0 || m.height == 0 {
		return v
	}
	v.SetContent(m.vibeAIP.m.frame(m.width, m.height, m.blurred, m.stageStill()))
	return v
}

// stageStill reports a settled paused player: the scene may keep its last
// frame until the host or the agent changes something visible.
func (m *Model) stageStill() bool {
	return m.stageSettledPaused() && !m.vibeAIP.m.st.Animating()
}

// syncStageNow moves the scene to the player's current track and position;
// focus gain calls it so the first frame after blur is not stale.
func (m *Model) syncStageNow() bool {
	st, s := m.vibeAIP.m.st, m.playerState
	if s.Track == nil {
		st.ClearLyricsOccurrence()
		return st.SetAutoMixing(false)
	}
	key := PlaybackID(*s.Track)
	if idx := m.currentQueueIndex(s); idx >= 0 && len(m.queueTracks) > 0 {
		changed := false
		if !st.QueueKeysMatch(m.queueIDs) && !m.portionPlayedOpen() {
			cards := m.musicStageTracks(m.queueTracks, nil)
			prev := st.QueueTracks()
			if len(prev) == 0 {
				prev = st.PortionTracks()
			}
			overlayCards(cards, prev)
			st.SetQueue(cards, idx)
			changed = true
		}
		changed = st.NowAt(idx, s.Position.Seconds(), s.Playing) || changed
		mixChanged := st.SetAutoMixing(s.AutoMixing && s.Playing && !s.Loading && st.OnTrack(key))
		return changed || mixChanged
	}
	changed := st.Now(key, s.Position.Seconds(), s.Playing)
	mixChanged := st.SetAutoMixing(s.AutoMixing && s.Playing && !s.Loading && st.OnTrack(key))
	return changed || mixChanged
}

// appendLog adds a timestamped entry to the debug log, capped at 500 lines.
func (m *Model) appendLog(line string) {
	const maxLines = 500
	ts := time.Now().Format("15:04:05")
	m.debugLog = append(m.debugLog, ts+"  "+line)
	if m.logW != nil {
		_, _ = fmt.Fprintf(m.logW, "%s  %s\n", time.Now().Format("2006-01-02 15:04:05.000"), line)
	}
	if len(m.debugLog) > maxLines {
		m.debugLog = m.debugLog[len(m.debugLog)-maxLines:]
	}
}

func configEQBandsToPlayer(bands []config.EQBand) []player.EQBand {
	if len(bands) == 0 {
		return nil
	}
	out := make([]player.EQBand, len(bands))
	for i, b := range bands {
		out[i] = player.EQBand{Frequency: b.Frequency, Q: b.Q, Gain: b.Gain}
	}
	return out
}
