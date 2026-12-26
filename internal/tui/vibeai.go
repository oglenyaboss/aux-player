package tui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/oglenyaboss/aux-player/internal/config"
	"github.com/oglenyaboss/aux-player/internal/library"
	"github.com/oglenyaboss/aux-player/internal/player"
	"github.com/oglenyaboss/aux-player/internal/provider"
	"github.com/oglenyaboss/aux-player/internal/stage"
	"github.com/oglenyaboss/aux-player/internal/vibeai"
	"github.com/oglenyaboss/aux-player/internal/vibeai/llm"
)

type vibeAIPanel struct{ m *stageScreen }

type vibeAIProgressMsg struct {
	run  *vibeAIRun
	gen  int
	line string
}

type vibeAIAskMsg struct {
	run *vibeAIRun
	gen int
	qs  []vibeai.Question
}

type vibeAIPickMsg struct {
	run  *vibeAIRun
	gen  int
	pick vibeai.Pick
}

type vibeAIPlaylistMsg struct {
	run  *vibeAIRun
	gen  int
	plan vibeai.PlaylistPlan
}

type vibeAIDoneMsg struct {
	run      *vibeAIRun
	gen      int
	tracks   []vibeai.Track
	note     string
	later    *vibeai.Question
	playlist *vibeai.PlaylistPlan
	err      error
	elapsed  time.Duration
	refill   bool
}

type vibeAISavedMsg struct {
	run      *vibeAIRun
	gen      int
	id, name string
	n        int
	created  bool
	err      error
}

// vibeEngine is the picker engine a run turns on; the tests swap in fakes
// through vibeEngineStart.
type vibeEngine interface {
	TurnWithAutoMix(ctx context.Context, text string, am vibeai.AutoMixContext) (vibeai.Portion, error)
	Record(outs []vibeai.Outcome) error
	Close() (string, error)
	DropLast()
	Answer(q vibeai.Question, raw string)
	NoteSaved(song vibeai.Song, favorite bool)
	Label(name string)
	Served(songs []vibeai.Song)
	SetLLM(cfg vibeai.Config)
	ReloadMemory() error
	ReloadSignals() error
	SavePlaylist(ctx context.Context, name, description string, tracks []vibeai.Track) (string, error)
	AppendPlaylist(ctx context.Context, playlistID string, tracks []vibeai.Track) error
}

var vibeEngineStart = func(ctx context.Context, cfg vibeai.Config, ui vibeai.UI) (vibeEngine, error) {
	e, err := vibeai.Start(ctx, cfg, ui)
	if err != nil {
		return nil, err
	}
	return e, nil
}

// stageMemoryMsg answers the settings' memory row: the entries as they stand
// after the load or edit, or why the file could not be touched.
type stageMemoryMsg struct {
	entries []stage.MemoryEntry
	err     string
}

// stageRatedMsg answers the settings' ratings row: the liked and disliked tracks
// as they stand after the load or change, or why the log could not be touched.
type stageRatedMsg struct {
	songs []stage.RatedSong
	err   string
}

// vibeAIRun is the agent session behind the vibe screen. The engine runs in
// command goroutines; mu serialises them, everything else is owned by Update.
type vibeAIRun struct {
	mu             sync.Mutex
	engine         vibeEngine
	turnCtx        context.Context
	turnGen        int
	undelivered    bool
	turnShared     *sync.Mutex // serialises turns (and their memory writes) across runs
	dead           atomic.Bool
	autoAsk        atomic.Bool // a retired run answers warm-up questions with the defaults itself
	pendingMu      sync.Mutex  // owns pending and inflight: a scheduled turn records its slice exactly once, close or adoption flushes what is left
	isGather       bool        // a new stream gathered beside the live run
	gather         *vibeAIRun
	reqText        string
	ready          bool
	steerQueue     []string
	swapAfterSteer bool
	playedPick     bool
	pickSetFailed  bool
	portionLanded  bool
	pickSeq        int // bumped per first-pick set and per invalidation; a stale set callback mismatches
	pickSwap       *swapToken
	tailPublished  int
	tailPending    bool
	tailGen        int
	tailDeferred   bool
	tailDoneTracks []vibeai.Track
	tailDoneOpen   []vibeai.Track
	tailDoneSet    bool
	tailFailErr    error
	tailFailSet    bool
	pickSetPending bool // the first pick's set has not confirmed or refused yet
	pickSetHeld    bool // that set waits in the pending queue for a player instead of flying to one
	introFailErr   error
	introFailSet   bool // a turn failure deferred behind the first pick's set
	swapToken      *swapToken
	pendingNewText string
	pendingNew     bool // a new-stream request held behind a started swap

	events  chan tea.Msg
	answers chan []string
	cancel  context.CancelFunc
	gen     int
	session int // bumped by fresh turns and cancels only; steering keeps it
	busy    bool
	refill  bool
	fresh   bool

	tracks         []vibeai.Track
	feed           *vibeFeed
	staged         *vibeAIStaged
	dropStaged     bool
	served         map[string]vibeai.Track
	pending        []vibeai.Outcome
	inflight       []vibeai.Outcome // outcomes a scheduled turn has not recorded yet
	inflightID     int              // owner of inflight; 0 when no turn owns unrecorded outcomes
	inflightSeq    int
	pendingIDs     []string
	pendingTracks  []provider.Track
	savedSongs     []vibeAISavedSong
	heardID        string
	heardPos       time.Duration
	heardTrack     provider.Track
	heardQueuePos  int    // QueuePos of the heard occurrence; repeats of one ID stay distinct
	heardGen       uint64 // player generation of the heard occurrence
	portion        int
	playlist       *vibeai.PlaylistPlan
	playlistID     string
	playlistName   string
	savedPortion   int
	autoplay       bool
	autoplayID     string
	autoplaySetGen int // musicPlayGen of the autoplay pick's set; the portion rest is bound to it
	later          *vibeai.Question
	laterAnswers   []vibeaiLaterAnswer
	stream         bool
	streamForID    string
	streamForPos   int           // QueuePos the refill last fired for; repeats of one ID stay distinct rows
	stagedInflight bool          // a handoff append for staged is with the FIFO; the marker stays until it lands
	follow         bool          // the session continues a manual selection: its first portion waits behind it
	followSongs    []vibeai.Song // the selection, handed to the next fresh session as served
	followName     string        // the selection's title, naming the next fresh session
}

type vibeaiLaterAnswer struct {
	q   vibeai.Question
	raw string
}

// vibeAIStaged is a finished continuation portion held in the host until the
// player queue runs dry; the owner's reply may drop it before it lands.
// refill marks the original stream top-up, whose tracks are saved to Apple Music.
type vibeAIStaged struct {
	tracks []vibeai.Track
	note   string
	later  *vibeai.Question
	refill bool
}

func (r *vibeAIRun) schedulePending() ([]vibeai.Outcome, int) {
	r.pendingMu.Lock()
	defer r.pendingMu.Unlock()
	combined := append(append([]vibeai.Outcome(nil), r.inflight...), r.pending...)
	r.pending = nil
	r.inflight = combined
	r.inflightSeq++
	r.inflightID = r.inflightSeq
	return combined, r.inflightID
}

func (r *vibeAIRun) takePending() []vibeai.Outcome {
	r.pendingMu.Lock()
	defer r.pendingMu.Unlock()
	out := append(append([]vibeai.Outcome(nil), r.inflight...), r.pending...)
	r.inflight, r.pending = nil, nil
	r.inflightID = 0
	return out
}

func (r *vibeAIRun) addPending(outs ...vibeai.Outcome) {
	r.pendingMu.Lock()
	defer r.pendingMu.Unlock()
	r.pending = append(r.pending, outs...)
}

func newVibeAIRun() *vibeAIRun {
	return &vibeAIRun{feed: &vibeFeed{}, events: make(chan tea.Msg, 64), answers: make(chan []string, 1), served: make(map[string]vibeai.Track), stream: true, fresh: true, turnShared: &sync.Mutex{}}
}

// vibeFeed is the single copy of what the listener has been served: accepted
// picks and landed portions, newest last. The bridge writes it, the screen
// reads it; open is where the portion being gathered starts, so a desync
// between the two cannot exist.
type vibeFeed struct {
	tracks []vibeai.Track
	open   int
}

// add appends one accepted pick to the open portion.
func (f *vibeFeed) add(t vibeai.Track) { f.tracks = append(f.tracks, t) }

// beginPortion marks where the next gathered portion starts.
func (f *vibeFeed) beginPortion() { f.open = len(f.tracks) }

// land replaces the open portion with the final tracks it turned into.
func (f *vibeFeed) land(ts []vibeai.Track) {
	f.tracks = append(f.tracks[:f.open], ts...)
	f.open = len(f.tracks)
}

// trim drops the open portion, keeping the landed ones.
func (f *vibeFeed) trim() { f.tracks = f.tracks[:f.open] }

// reset empties the feed for a fresh request.
func (f *vibeFeed) reset() { f.tracks, f.open = nil, 0 }

type vibeAIBridge struct{ r *vibeAIRun }

func (b vibeAIBridge) emit(msg tea.Msg) {
	if b.r.autoAsk.Load() {
		return
	}
	if b.r.turnCtx != nil {
		select {
		case b.r.events <- msg:
		case <-b.r.turnCtx.Done():
		}
		return
	}
	b.r.events <- msg
}

func (b vibeAIBridge) Progress(line string) {
	b.emit(vibeAIProgressMsg{run: b.r, gen: b.r.turnGen, line: line})
}

func (b vibeAIBridge) Ask(qs []vibeai.Question) []string {
	if b.r.autoAsk.Load() {
		return make([]string, len(qs))
	}
	b.emit(vibeAIAskMsg{run: b.r, gen: b.r.turnGen, qs: qs})
	select {
	case a := <-b.r.answers:
		return a
	case <-b.r.turnCtx.Done():
		return nil
	}
}

func (b vibeAIBridge) Picked(p vibeai.Pick) {
	b.emit(vibeAIPickMsg{run: b.r, gen: b.r.turnGen, pick: p})
}

func (b vibeAIBridge) Playlist(p vibeai.PlaylistPlan) {
	b.emit(vibeAIPlaylistMsg{run: b.r, gen: b.r.turnGen, plan: p})
}

func waitVibeAI(ch <-chan tea.Msg) tea.Cmd {
	return func() tea.Msg { return <-ch }
}

// vibeMemDir is where the picker's memory and signals live: beside the config
// when it has a home, under the cache directory otherwise.
func vibeMemDir() string {
	if p, err := config.ConfigPath(""); err == nil {
		return filepath.Dir(p)
	}
	cacheDir, err := os.UserCacheDir()
	if err != nil {
		cacheDir = os.TempDir()
	}
	return filepath.Join(cacheDir, "aux", "vibe")
}

func vibeAIConfig(cfg *config.Config) vibeai.Config {
	cacheDir, err := os.UserCacheDir()
	if err != nil {
		cacheDir = os.TempDir()
	}
	cacheDir = filepath.Join(cacheDir, "aux", "vibe")
	lang := cfg.VibeLang
	if lang == "" {
		lang = stage.DefaultLang()
	}
	id, profile, baseURL := cfg.ActiveLLM()
	llmCfg := llm.Config{BaseURL: baseURL, APIKey: profile.APIKey, Model: profile.Model, Effort: profile.Effort}
	if id == config.ChatGPTProvider {
		llmCfg = llm.Config{BaseURL: llm.ChatGPTBaseURL, Model: profile.Model, Effort: profile.Effort}
	}
	return vibeai.Config{
		AppleDeveloperToken: cfg.AppleDeveloperToken,
		AppleUserToken:      cfg.AppleUserToken,
		Storefront:          cfg.StoreFront,
		LastfmKey:           cfg.LastfmAPIKey,
		LLM:                 llmCfg,
		PortionSize:         vibeAIPortion,
		ContextLimit:        cfg.VibeContextLimit,
		Lang:                lang,
		MemoryPath:          vibeMemoryPath(),
		SignalsPath:         vibeSignalsPath(),
		CacheDir:            cacheDir,
		RunsDir:             filepath.Join(cacheDir, "runs"),
	}
}

func (m *Model) vibeAIAutoMixContext() vibeai.AutoMixContext {
	return m.vibeAIAutoMixContextFor(nil)
}

func (m *Model) vibeAIAutoMixContextFor(track *provider.Track) vibeai.AutoMixContext {
	if !m.cfg.AutoMixEnabled() || m.autoMixController() == nil {
		return vibeai.AutoMixContext{}
	}
	if track == nil {
		track = m.playerState.Track
	}
	id := ""
	if track != nil {
		if track.CatalogID != "" {
			id = track.CatalogID
		} else if !strings.HasPrefix(track.ID, "i.") {
			id = track.ID
		}
	}
	return vibeai.AutoMixContext{
		Enabled:          true,
		CurrentCatalogID: id,
		CacheDir:         m.cfg.ResolvedAutoMixCacheDir(),
	}
}

// vibeAITurnCmd runs one agent turn. fresh closes the previous session and
// starts a new one for a new request (and arms one-shot autoplay of the first
// accepted candidate); text "" continues the flow; refill marks a stream
// top-up whose tracks go to the end of the queue instead of the screen's play
// actions. Listening outcomes accumulated since the last turn and answers to
// a mid-stream question asked earlier in the same session are handed to the
// engine before it turns. A reply carrying a staged portion has the turn's
// goroutine forget that portion in the engine first; a fresh turn throws the
// staged portion away altogether.
func (m *Model) vibeAITurnCmd(text string, fresh, refill bool) tea.Cmd {
	if fresh {
		m.userSerial++
	}
	return m.vibeAITurnForTrack(text, fresh, refill, nil)
}

func (m *Model) vibeAITurnForTrack(text string, fresh, refill bool, track *provider.Track) tea.Cmd {
	return m.turnForRun(m.vibeAI, text, fresh, refill, track)
}

func (m *Model) turnForRun(r *vibeAIRun, text string, fresh, refill bool, track *provider.Track) tea.Cmd {
	if r.cancel != nil {
		r.cancel()
	}
	ctx, cancel := context.WithCancel(context.Background())
	r.cancel = cancel
	r.gen++
	r.busy = true
	r.refill = refill
	r.fresh = fresh
	gen := r.gen
	_, pendingID := r.schedulePending()
	saved := r.savedSongs
	r.savedSongs = nil
	cfg := m.agentConfig()
	cfg.LoadLibrary = m.vibeAILibrary()
	cfg.AutoMixDebug = m.logW
	autoMix := m.vibeAIAutoMixContextFor(track)
	if fresh {
		r.session++
		r.tracks, r.portion = nil, 0
		r.feed.reset()
		r.playlist = nil
		r.playlistID, r.playlistName, r.savedPortion = "", "", 0
		r.later, r.laterAnswers = nil, nil
		if r.isGather {
			r.autoplay, r.autoplayID, r.autoplaySetGen = false, "", 0
		} else {
			r.autoplay, r.autoplayID, r.autoplaySetGen = true, "", 0
			r.playedPick, r.pickSetFailed, r.portionLanded = false, false, false
		}
		if r.pickSwap != nil {
			r.pickSwap.revoke()
			r.pickSwap = nil
		}
		r.tailPublished = 0
		r.tailPending, r.tailDeferred, r.tailDoneSet, r.tailFailSet = false, false, false, false
		r.tailDoneTracks, r.tailDoneOpen, r.tailFailErr = nil, nil, nil
		r.tailGen = 0
		r.pickSeq++
		r.pickSetPending, r.pickSetHeld = false, false
		r.introFailErr, r.introFailSet = nil, false
		r.staged, r.dropStaged = nil, false
		r.stagedInflight = false
	} else {
		r.autoplay = false
	}
	drop := r.dropStaged
	r.dropStaged = false
	r.feed.beginPortion()
	answers := r.laterAnswers
	r.laterAnswers = nil
	given := r.followSongs
	r.followSongs = nil
	name := r.followName
	r.followName = ""
	m.appendLog(fmt.Sprintf("[vibe] turn %q (fresh=%v refill=%v)", text, fresh, refill))
	turn := func() vibeAIDoneMsg {
		start := time.Now()
		if r.turnShared != nil {
			r.turnShared.Lock()
			defer r.turnShared.Unlock()
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.dead.Load() {
			return vibeAIDoneMsg{run: r, gen: gen, err: context.Canceled, refill: refill}
		}
		if err := ctx.Err(); err != nil {
			return vibeAIDoneMsg{run: r, gen: gen, err: err, refill: refill}
		}
		r.turnCtx, r.turnGen = ctx, gen
		recorded := false
		recordPending := func() {
			if recorded {
				return
			}
			recorded = true
			r.pendingMu.Lock()
			if r.inflightID != pendingID || ctx.Err() != nil {
				r.pendingMu.Unlock()
				return
			}
			batch := r.inflight
			r.inflight, r.inflightID = nil, 0
			r.pendingMu.Unlock()
			if len(batch) > 0 && r.engine != nil {
				_ = r.engine.Record(batch)
			}
		}
		if fresh && r.engine != nil {
			recordPending()
			_, _ = r.engine.Close()
			r.engine = nil
			r.undelivered = false
		}
		if r.engine == nil {
			e, err := vibeEngineStart(ctx, cfg, vibeAIBridge{r})
			if err != nil {
				return vibeAIDoneMsg{run: r, gen: gen, err: err, refill: refill}
			}
			r.engine = e
		} else if !fresh {
			r.engine.SetLLM(cfg)
			if err := r.engine.ReloadMemory(); err != nil {
				return vibeAIDoneMsg{run: r, gen: gen, err: err, refill: refill}
			}
		}
		primeFollow(r.engine, name, given)
		noteSavedSongs(r.engine, saved)
		if drop || r.undelivered {
			r.engine.DropLast()
		}
		r.undelivered = false
		recordPending()
		for _, a := range answers {
			r.engine.Answer(a.q, a.raw)
		}
		p, err := r.engine.TurnWithAutoMix(ctx, text, autoMix)
		r.undelivered = err == nil && !fresh
		return vibeAIDoneMsg{run: r, gen: gen, tracks: p.Tracks, note: p.Note, later: p.Later, playlist: p.Playlist, err: err, elapsed: time.Since(start), refill: refill}
	}
	// The result rides the event channel behind the turn's picks: the screen
	// sees every pick before the portion closes. A cancelled turn abandons
	// the send instead of blocking a retired run's full channel; the live
	// run's listener stays with the next turn.
	return func() tea.Msg {
		if r.autoAsk.Load() {
			_ = turn()
			return nil
		}
		msg := turn()
		select {
		case r.events <- msg:
		case <-ctx.Done():
		}
		return nil
	}
}

// followPrimer takes a manual selection into a fresh session.
type followPrimer interface {
	Label(string)
	Served([]vibeai.Song)
}

func primeFollow(e followPrimer, name string, given []vibeai.Song) {
	if name != "" {
		e.Label(name)
	}
	if len(given) > 0 {
		e.Served(given)
	}
}

// savedNoter takes a confirmed save into the picker.
type savedNoter interface{ NoteSaved(vibeai.Song, bool) }

func noteSavedSongs(e savedNoter, saved []vibeAISavedSong) {
	for _, s := range saved {
		e.NoteSaved(s.song, s.favorite)
	}
}

// close saves the session log on quit; a turn still in flight is cancelled
// and waited for briefly, its log dropped only if it does not unwind in time.
func (r *vibeAIRun) close() {
	r.dead.Store(true)
	if r.cancel != nil {
		r.cancel()
	}
	deadline := time.Now().Add(vibeAICloseWait)
	for !r.mu.TryLock() {
		if time.Now().After(deadline) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	defer r.mu.Unlock()
	if r.engine != nil {
		if p := r.takePending(); len(p) > 0 {
			_ = r.engine.Record(p)
		}
		_, _ = r.engine.Close()
		r.engine = nil
	}
}

func (m *Model) cancelVibeAI() tea.Cmd {
	r := m.vibeAI
	if r.pickSwap != nil && !r.pickSwap.revokeOrStarted() {
		r.pickSwap = nil
	}
	var cmds []tea.Cmd
	if r.gather != nil {
		g := r.gather
		started := g.swapToken != nil && g.swapToken.revokeOrStarted()
		if !started {
			m.clearPendingGather(g)
			r.gather = nil
			if g.cancel != nil {
				g.cancel()
			}
			wakeRun(g)
			r.streamForID, r.streamForPos = "", 0
			r.steerQueue, r.swapAfterSteer = nil, false
			cmds = append(cmds, m.vibeAICloseRunCmd(g))
		}
	}
	if r.cancel != nil {
		r.cancel()
	}
	r.gen++
	r.session++
	r.busy = false
	r.feed.trim()
	r.staged = nil
	r.stagedInflight = false
	r.autoplay = false
	r.playedPick, r.pickSetFailed = false, false
	r.pickSeq++
	r.pickSetPending, r.pickSetHeld = false, false
	r.introFailErr, r.introFailSet = nil, false
	r.pendingNew, r.pendingNewText = false, ""
	r.later, r.tailPublished = nil, 0
	r.tailPending, r.tailDeferred, r.tailDoneSet, r.tailFailSet = false, false, false, false
	r.tailDoneTracks, r.tailDoneOpen, r.tailFailErr = nil, nil, nil
	r.tailGen = 0
	m.vibeAIP.m.ClearLaterQuestion()
	if m.vibeAIP.m != nil && m.vibeAIP.m.minus != nil && m.vibeAIP.m.minus.run == r {
		m.vibeAIP.m.minus.settled = true
	}
	m.clearPendingPick()
	m.vibeAIP.m.NextClear()
	m.vibeAIP.m.NextFreshClear()
	if m.vibeAIP.m != nil {
		m.vibeAIP.m.ClearPortionPlayed()
	}
	m.appendLog("[vibe] cancelled")
	if len(cmds) == 0 {
		return nil
	}
	return tea.Batch(cmds...)
}

func (m *Model) handleVibeAIMsg(msg tea.Msg) tea.Cmd {
	r := m.vibeAI
	v := m.vibeAIP.m
	if _, tick := msg.(stageTickMsg); !tick {
		v.cache.invalidate()
	}
	switch msg := msg.(type) {
	case stageTickMsg:
		now := time.Time(msg)
		if v.quit {
			return nil
		}
		v.cache.tick(now)
		dt := min(now.Sub(v.last), 100*time.Millisecond)
		v.last = now
		if e := v.initErr; e != "" {
			switch v.st.Phase() {
			case stage.PhIntro:
				v.st.Fail(e)
				v.initErr = ""
			case stage.PhPlay:
				v.st.Toast(e)
				v.initErr = ""
			}
		}
		// The update notice waits for the player page, the one surface the
		// scene has for a host line, and is spent the moment it is shown.
		if n := v.notice; n != nil && v.st.Phase() == stage.PhPlay {
			v.st.Toast(n.text())
			v.notice = nil
		}
		if m.errMsg != v.lastErr {
			v.lastErr = m.errMsg
			if m.errMsg != "" && v.st.Phase() == stage.PhPlay {
				v.st.Toast(m.errMsg)
			}
		}
		changed := m.syncStageNow()
		moving := v.st.Animating()
		v.st.Step(dt.Seconds())
		if changed || moving || v.st.Animating() || !m.stageSettledPaused() {
			v.cache.invalidate()
		}
		v.drainWanted()
		return tea.Batch(v.flush(), v.coverCmds(m.artHTTP), stageTick())

	case stageCoverMsg:
		if v.inflight > 0 {
			v.inflight--
		}
		delete(v.pendingArt, msg.key)
		if msg.err == nil && msg.img != nil {
			v.st.SetCover(msg.key, msg.img)
			delete(v.artTries, msg.key)
		} else if msg.err != nil {
			v.coverFailed(msg.key)
		}
		m.logCover(msg)
		v.cache.redraw()
		return nil

	case stageStepMsg:
		if msg.session != "" {
			m.cfg.LastfmSessionKey = msg.session
			if err := m.cfg.Save(""); err != nil {
				m.appendLog(fmt.Sprintf("[vibe] config save error: %v", err))
			}
			if m.lastfm != nil {
				m.lastfm(msg.session)
			}
		}
		v.st.StepDone(msg.step, msg.err)
		if v.st.SettingsOpen() {
			m.settingsErr = msg.err
			v.refreshSettings()
		}
		return nil

	case stageModelsMsg:
		v.st.Models(msg.list, msg.total, msg.err)
		return nil

	case stageMemoryMsg:
		v.st.SetMemory(msg.entries, msg.err)
		return nil

	case stageRatedMsg:
		v.st.SetRated(msg.songs, msg.err)
		return nil

	case AppleLoginMsg:
		errText := ""
		if msg.Err != nil {
			errText = msg.Err.Error()
		}
		v.st.StepDone(0, errText)
		return nil

	case vibeAIProgressMsg:
		run := msg.run
		if run == nil {
			run = r
		}
		if run == r {
			if msg.gen == r.gen {
				v.AddProgress(msg.line)
			}
			return waitVibeAI(r.events)
		}
		if r.gather == run {
			return waitVibeAI(run.events)
		}
		return nil

	case vibeAIPickMsg:
		run := msg.run
		if run == nil {
			run = r
		}
		if run != r {
			if r.gather == run {
				if msg.gen == run.gen && run.busy && msg.pick.Accepted {
					run.feed.add(msg.pick.Track)
					run.served[msg.pick.Track.ID] = msg.pick.Track
					v.wantCover(msg.pick.Track)
				}
				return waitVibeAI(run.events)
			}
			return nil
		}
		if msg.gen != r.gen || !r.busy {
			return waitVibeAI(r.events)
		}
		if !r.fresh || r.follow {
			if msg.pick.Accepted {
				v.NextPick(msg.pick.Track)
			}
			return waitVibeAI(r.events)
		}
		v.AddPick(msg.pick.Track, msg.pick.Name, msg.pick.Accepted, msg.pick.Reason)
		if msg.pick.Accepted {
			r.feed.add(msg.pick.Track)
			r.served[msg.pick.Track.ID] = msg.pick.Track
			if r.autoplay {
				v.SetPortionCards(vibeAIStageCards(r.feed.tracks[r.feed.open:]))
			}
			if r.autoplay && !r.refill && r.autoplayID == "" {
				r.autoplayID = msg.pick.Track.ID
				play := m.vibeAIPlayFirstPick(msg.pick.Track)
				r.autoplaySetGen = m.musicPlayGen // the set this enqueue just stamped
				return tea.Batch(waitVibeAI(r.events), play)
			}
			if r.autoplay && r.autoplayID != "" && !r.pickSetFailed {
				if cmd := m.publishUnpublishedTail(r); cmd != nil {
					return tea.Batch(waitVibeAI(r.events), cmd)
				}
			}
		}
		return waitVibeAI(r.events)

	case vibeAIPlaylistMsg:
		run := msg.run
		if run == nil {
			run = r
		}
		if run != r {
			if r.gather == run {
				if msg.gen == run.gen && run.busy {
					p := msg.plan
					run.playlist = &p
				}
				return waitVibeAI(run.events)
			}
			return nil
		}
		if msg.gen != r.gen || !r.busy || !r.fresh || r.follow {
			return waitVibeAI(r.events)
		}
		p := msg.plan
		r.playlist = &p
		r.autoplay = false
		v.st.PlaylistMode(p.Size)
		if r.autoplayID != "" {
			r.autoplayID = ""
			return tea.Batch(waitVibeAI(r.events), m.playerCmd(func(pl player.Player) error { return pl.Pause() }))
		}
		return waitVibeAI(r.events)

	case vibeAIAskMsg:
		run := msg.run
		if run == nil {
			run = r
		}
		if run != r {
			if r.gather == run {
				if msg.gen == run.gen && run.busy {
					v.askRun = run
					v.Ask(msg.qs)
					v.askRun = nil
				}
				return waitVibeAI(run.events)
			}
			return nil
		}
		if msg.gen != r.gen || !r.busy {
			return waitVibeAI(r.events)
		}
		v.Ask(msg.qs)
		return waitVibeAI(r.events)

	case VibeAIAnswersMsg:
		select {
		case r.answers <- msg.Answers:
		default:
		}

	case VibeAILaterMsg:
		if r.later != nil && (msg.Run == nil || (msg.Run == r && msg.Session == r.session && (msg.Q == nil || msg.Q == r.later))) {
			r.laterAnswers = append(r.laterAnswers, vibeaiLaterAnswer{q: *r.later, raw: msg.Raw})
			r.later = nil
			m.appendLog("[vibe] later answer " + msg.Raw)
		}

	case VibeAISubmitMsg:
		return m.vibeAISubmit(msg)

	case VibeAINewStreamMsg:
		return m.vibeAINewStreamSubmit(msg.Text)

	case VibeAIStopGatherMsg:
		return m.dropGather()

	case VibeAICancelMsg:
		return m.cancelVibeAI()

	case vibeAIDoneMsg:
		run := msg.run
		if run == nil {
			run = r
		}
		if run != r && r.gather == run {
			cmd := m.gatherDone(msg)
			if m.vibeAI.gather == run || m.vibeAI == run {
				return tea.Batch(waitVibeAI(run.events), cmd)
			}
			return cmd
		}
		if run != r {
			return m.vibeAIDone(msg)
		}
		return tea.Batch(waitVibeAI(r.events), m.vibeAIDone(msg))

	case VibeAIActionMsg:
		if msg.Action == VibeAISave && r.playlist == nil {
			return m.startSaveQueue(false)
		}
		if len(r.feed.tracks) == 0 {
			return nil
		}
		switch msg.Action {
		case VibeAIPlay:
			if msg.Index < 0 || msg.Index >= len(r.feed.tracks) {
				return nil
			}
			return m.vibeAIPlay(r.feed.tracks[msg.Index:])
		case VibeAIQueue:
			v.SetNotice(fmt.Sprintf(stage.Tr("+%d в очередь", "+%d queued"), len(r.tracks)))
			return m.vibeAIAppend(r.tracks)
		case VibeAISave:
			if r.savedPortion == r.portion {
				v.SetNotice(stage.Tr("эта порция уже в ♫ ", "this batch is already in ♫ ") + r.playlistName)
				return nil
			}
			v.SetNotice(stage.Tr("сохраняю в Apple Music…", "saving to Apple Music…"))
			return m.vibeAISaveCmd()
		case VibeAIStream:
			r.stream = !r.stream
			r.streamForID = ""
			r.streamForPos = 0
			if r.stream {
				v.SetNotice(stage.Tr("поток включён: новые порции сами встают в очередь", "stream on: new batches join the queue"))
			} else {
				v.SetNotice(stage.Tr("поток выключен", "stream off"))
			}
		case VibeAIListen:
			return m.vibeAIPlay(r.tracks)
		}

	case VibeAIRateMsg:
		return m.vibeAIRateRun(r, msg.Index, msg.Rating)

	case saveQueueDoneMsg:
		return m.handleSaveQueueDone(msg)

	case vibeAISavedMsg:
		if msg.run != nil && msg.run != r {
			if r.gather == msg.run {
				return m.gatherSaved(msg)
			}
			return nil
		}
		if msg.gen != r.gen {
			return nil
		}
		if msg.err != nil {
			m.appendLog(fmt.Sprintf("[vibe] playlist error: %v", msg.err))
			r.savedPortion = 0
			if r.playlist != nil {
				v.st.PlaylistSaved(fmt.Sprintf(stage.Tr("✗ не сохранилось: %s — w ещё раз", "✗ not saved: %s — w to retry"), msg.err.Error()))
				return nil
			}
			v.SetNotice(stage.Tr("✗ плейлист: ", "✗ playlist: ") + msg.err.Error())
			return nil
		}
		r.playlistID, r.playlistName = msg.id, msg.name
		switch {
		case r.playlist != nil:
			line := fmt.Sprintf(stage.Tr("сохранено ♫ %s · %d треков", "saved ♫ %s · %d tracks"), msg.name, msg.n)
			if msg.n < r.playlist.Size {
				line = fmt.Sprintf(stage.Tr("сохранено ♫ %s · %d из %d треков", "saved ♫ %s · %d of %d tracks"), msg.name, msg.n, r.playlist.Size)
			}
			v.st.PlaylistSaved(line)
		case msg.created:
			v.SetNotice(fmt.Sprintf(stage.Tr("создан ♫ %s · %d треков", "created ♫ %s · %d tracks"), msg.name, msg.n))
		default:
			v.SetNotice(fmt.Sprintf("+%d → ♫ %s", msg.n, msg.name))
		}
		m.appendLog(fmt.Sprintf("[vibe] playlist %q +%d", msg.name, msg.n))
		if store := m.musicLibrary(); store != nil {
			store.Forget(library.Playlist, msg.id)
			return m.musicCheck(musicTarget{kind: library.Playlists}, false)
		}
	}
	return nil
}

// vibeAIRateRun records a rating against a track of run's feed; a minus
// rating of the playing track skips like `n`, bound to a swap in flight
// so the skip is dropped once the swap lands and runs if it is refused.
func (m *Model) vibeAIRateRun(run *vibeAIRun, index, rating int) tea.Cmd {
	if run == nil || index < 0 || index >= len(run.feed.tracks) {
		return nil
	}
	t := run.feed.tracks[index]
	kind := "rate_clear"
	switch rating {
	case 1:
		kind = "more"
	case -1:
		kind = "less"
	default:
		m.vibeAIP.m.SetNotice(stage.Tr("оценка снята", "rating cleared"))
	}
	run.addPending(vibeai.Outcome{ID: t.ID, Artist: t.Artist, Title: t.Title, Kind: kind})
	m.appendLog(fmt.Sprintf("[vibe] %s — %s: %s", t.Artist, t.Title, kind))
	if rating == -1 && t.ID == run.heardID {
		run.heardID, run.heardPos, run.heardTrack = "", 0, provider.Track{}
		run.heardQueuePos, run.heardGen = 0, 0
		m.appendLog("[player] next")
		m.seek.reset()
		m.playerState.Loading = true
		return m.enqueueQueueOp(queueOp{kind: queueNext, swapBound: m.pendingSwapToken()})
	}
	return nil
}

// settleMinusAtTakeover rates an outstanding minus gesture against the
// track it was pressed on, on the run losing ownership; the delayed
// gesture delivery is swallowed there so no rating reaches the new run.
func (m *Model) settleMinusAtTakeover(old *vibeAIRun) {
	if m.vibeAIP == nil || m.vibeAIP.m == nil {
		return
	}
	gest := m.vibeAIP.m.minus
	if gest == nil || gest.run != old || gest.settled {
		return
	}
	gest.settled = true
	if gest.index >= 0 && gest.index < len(old.feed.tracks) && old.feed.tracks[gest.index].ID == gest.id {
		t := old.feed.tracks[gest.index]
		old.addPending(vibeai.Outcome{ID: t.ID, Artist: t.Artist, Title: t.Title, Kind: "less"})
		m.appendLog(fmt.Sprintf("[vibe] %s — %s: less", t.Artist, t.Title))
	}
}

// introFailureTail lands the picks accepted before an intro turn failed or
// came back empty: the autoplayed pick stays, the rest joins it through
// the bound FIFO tail, and the player opens on the picks.
func (m *Model) introFailureTail(r *vibeAIRun, err error) (tea.Cmd, bool) {
	if r.tailPending {
		r.tailFailErr, r.tailFailSet = err, true
		return nil, true
	}
	picks := append([]vibeai.Track(nil), r.feed.tracks[r.feed.open:]...)
	if len(picks) == 0 {
		return nil, false
	}
	v := m.vibeAIP.m
	published := r.publishedTail()
	r.feed.land(picks)
	r.portionLanded = true
	r.tracks, r.portion = picks, r.portion+1
	for _, t := range picks {
		r.served[t.ID] = t
	}
	rest := unpublishedPortionRest(picks, r.autoplayID, published)
	r.autoplay, r.playedPick = false, false
	cmd := m.vibeAIAppendBound(rest, r.autoplaySetGen)
	v.OpenPortionCards(vibeAIStageCards(picks))
	if err != nil {
		m.appendLog(fmt.Sprintf("[vibe] error after a played pick: %v", err))
		v.SetError(err)
	} else {
		v.SetNotice(stage.Tr("✦ агент ничего не подобрал", "✦ the agent found nothing"))
	}
	return cmd, true
}

// applyDeferredIntroFail settles a turn failure that arrived while the
// first pick's set was unresolved, once that set confirms or refuses.
func (m *Model) applyDeferredIntroFail(r *vibeAIRun) tea.Cmd {
	if !r.introFailSet || m.vibeAI != r {
		return nil
	}
	err := r.introFailErr
	r.introFailErr, r.introFailSet = nil, false
	v := m.vibeAIP.m
	if r.playedPick && !r.portionLanded {
		if cmd, ok := m.introFailureTail(r, err); ok {
			return cmd
		}
	}
	r.feed.trim()
	r.autoplay = false
	if err != nil {
		m.appendLog(fmt.Sprintf("[vibe] error: %v", err))
		v.SetError(err)
		if !r.fresh || r.follow {
			v.NextFailed()
		}
		if r.fresh && r.follow {
			v.st.MusicNotice(stage.Tr("✦ агент: ", "✦ agent: ") + err.Error())
		}
		return nil
	}
	v.SetNotice(stage.Tr("✦ агент ничего не подобрал", "✦ the agent found nothing"))
	return nil
}

// vibeAIDone lands a finished turn: the fresh portion plays, a continuation
// portion stages in the host until the player queue runs dry.
func (m *Model) vibeAIDone(msg vibeAIDoneMsg) tea.Cmd {
	r := m.vibeAI
	v := m.vibeAIP.m
	if msg.run != nil && msg.run != r {
		return nil
	}
	if msg.gen != r.gen {
		return nil
	}
	r.mu.Lock()
	r.undelivered = false
	r.mu.Unlock()
	r.busy = false
	if r.swapAfterSteer {
		r.swapAfterSteer = false
		if msg.err != nil {
			m.appendLog(fmt.Sprintf("[vibe] steer before swap failed: %v", msg.err))
			v.SetNotice(msg.err.Error())
			if g := r.gather; g != nil && g.ready {
				return m.swapGather(g)
			}
			return nil
		}
		m.appendLog("[vibe] steer before the new stream swap done")
		if g := r.gather; g != nil && g.ready {
			if len(msg.tracks) > 0 {
				// Stage independently of an append in flight: its landing
				// clears by pointer identity, so it cannot take this portion.
				r.staged = &vibeAIStaged{tracks: msg.tracks, note: msg.note, later: msg.later}
				v.NextReady(msg.tracks)
			}
			return m.swapGather(g)
		}
		// The gathering was replaced while the steer ran: the steered
		// portion now lands on the old queue as usual below.
	}
	if msg.err != nil && r.pickSetPending && r.pickSetHeld {
		r.pickSetPending, r.pickSetHeld = false, false
		if r.pickSwap != nil {
			r.pickSwap.revoke()
			r.pickSwap = nil
		}
		m.clearPendingPick()
	}
	if msg.err != nil && r.pickSetPending && !r.portionLanded {
		r.introFailErr, r.introFailSet = msg.err, true
		m.appendLog(fmt.Sprintf("[vibe] error deferred behind the first pick set: %v", msg.err))
		return nil
	}
	if msg.err != nil && r.playedPick && !r.portionLanded {
		if cmd, ok := m.introFailureTail(r, msg.err); ok {
			return cmd
		}
	}
	if msg.err != nil {
		r.feed.trim()
		r.autoplay = false
		m.appendLog(fmt.Sprintf("[vibe] error: %v", msg.err))
		v.SetError(msg.err)
		if !r.fresh || r.follow {
			v.NextFailed()
		}
		if r.fresh && r.follow {
			v.st.MusicNotice(stage.Tr("✦ агент: ", "✦ agent: ") + msg.err.Error())
		}
		return nil
	}
	if len(msg.tracks) == 0 && r.pickSetPending && r.pickSetHeld {
		r.pickSetPending, r.pickSetHeld = false, false
		if r.pickSwap != nil {
			r.pickSwap.revoke()
			r.pickSwap = nil
		}
		m.clearPendingPick()
	}
	if len(msg.tracks) == 0 && r.pickSetPending && !r.portionLanded {
		r.introFailErr, r.introFailSet = nil, true
		m.appendLog("[vibe] empty portion deferred behind the first pick set")
		return nil
	}
	if len(msg.tracks) == 0 && r.playedPick && !r.portionLanded {
		if cmd, ok := m.introFailureTail(r, nil); ok {
			return cmd
		}
	}
	if r.fresh && r.follow && len(msg.tracks) == 0 {
		m.appendLog("[vibe] the follow portion came back empty")
		v.NextFailed()
		empty := stage.Tr("✦ агент ничего не подобрал", "✦ the agent found nothing to follow")
		v.SetNotice(empty)
		v.st.MusicNotice(empty)
		return nil
	}
	if (r.fresh && r.follow) || (!r.fresh && (msg.refill || r.stream)) {
		r.staged = &vibeAIStaged{tracks: msg.tracks, note: msg.note, later: msg.later, refill: msg.refill}
		m.appendLog(fmt.Sprintf("[vibe] portion staged: %d tracks in %s", len(msg.tracks), msg.elapsed.Round(time.Second)))
		v.NextReady(msg.tracks)
		return m.vibeAIHandoff(m.playerState)
	}
	r.tracks = msg.tracks
	r.portion++
	for _, t := range msg.tracks {
		r.served[t.ID] = t
	}
	m.appendLog(fmt.Sprintf("[vibe] portion %d: %d tracks in %s", r.portion, len(msg.tracks), msg.elapsed.Round(time.Second)))
	openBefore := append([]vibeai.Track(nil), r.feed.tracks[r.feed.open:]...)
	published := r.publishedTail()
	r.feed.land(msg.tracks)
	r.portionLanded = true
	v.PortionDone(msg.tracks, msg.note)
	v.NextClear()
	if msg.later != nil {
		r.later = msg.later
		v.AskLater(*msg.later)
	}
	if msg.playlist != nil {
		r.playlist = msg.playlist
	}
	if r.fresh && r.playlist != nil {
		r.autoplay = false
		return m.vibeAISaveCmd()
	}
	if r.autoplay {
		r.autoplay = false
		if r.autoplayID == "" {
			return m.vibeAIPlay(msg.tracks)
		}
		if r.pickSetFailed {
			r.autoplayID, r.pickSetFailed = "", false
			return m.vibeAIPlay(msg.tracks)
		}
		if r.tailPending {
			r.tailDoneTracks = append([]vibeai.Track(nil), msg.tracks...)
			r.tailDoneOpen = openBefore
			r.tailDoneSet = true
			return nil
		}
		return m.vibeAIAppendBound(unpublishedPortionRest(msg.tracks, r.autoplayID, published), r.autoplaySetGen)
	}
	return nil
}

// vibeAIHandoff delivers the staged continuation portion to the screen and the
// player queue: right away when nothing plays or the playing track is outside
// the queue, otherwise once the player moved onto the queue's last track.
func (m *Model) vibeAIHandoff(s player.State) tea.Cmd {
	r := m.vibeAI
	if m.awaitingState {
		return nil // a transport op landed; its state has not, so the row is stale
	}
	if r.staged == nil || r.stagedInflight {
		return nil
	}
	if ahead, ok := m.vibeAIAhead(s); ok && ahead > 0 {
		return nil
	}
	if m.qActive || len(m.qOps) > 0 {
		return nil // queue edits settle first; the landing result calls back here
	}
	st := r.staged
	playGen := m.musicPlayGen
	sess := r.session
	m.vibeAIP.m.cache.invalidate()
	tracks := st.tracks
	if m.musicLast != nil {
		tracks = m.vibeAINotQueued(tracks)
	}
	hadLast := m.musicLast != nil
	v := m.vibeAIP.m
	r.stagedInflight = true // the marker stays until the append lands, holding off extra refills
	discard := func() {
		r.stagedInflight = false
		if r.staged == st {
			r.staged = nil
		}
	}
	cmd := m.enqueueQueueOp(queueOp{kind: queueAppend, tracks: vibeAIProviderTracks(tracks), stageCards: vibeAIStageCards(tracks), sessGen: sess, done: func() tea.Cmd {
		r.stagedInflight = false
		if m.vibeAI != r {
			return nil // a new stream swapped the session out from under this append
		}
		if r.session != sess {
			return nil // the session moved on; the landed rows stay out of its feed
		}
		if r.staged == st {
			r.staged = nil
		}
		if hadLast {
			m.musicLast = nil
		}
		r.tracks = tracks
		r.portion++
		for _, t := range tracks {
			r.served[t.ID] = t
		}
		r.feed.land(tracks)
		m.appendLog(fmt.Sprintf("[vibe] portion %d: %d tracks handed off", r.portion, len(tracks)))
		v.NextClear()
		if st.later != nil {
			r.later = st.later
			v.AskLater(*st.later)
		}
		if st.refill {
			_ = m.appendQueueDone(len(tracks))()
			return m.startSaveQueue(true)
		}
		return m.appendQueueDone(len(tracks))()
	}, fail: func() {
		r.stagedInflight = false
		if r.session != sess || m.musicPlayGen != playGen {
			if r.staged == st {
				r.staged = nil // a manual set or a new session owns the queue now
			}
		}
	}, drop: discard})
	return cmd
}

// vibeAINotQueued drops the tracks the player queue already holds, such as a song
// the listener queued by hand while the portion was gathered.
func (m *Model) vibeAINotQueued(ts []vibeai.Track) []vibeai.Track {
	held := make(map[string]bool, 2*len(m.queueTracks))
	for _, t := range m.queueTracks {
		held[t.ID], held[t.CatalogID] = true, true
	}
	var out []vibeai.Track
	for _, t := range ts {
		if !held[t.ID] {
			out = append(out, t)
		}
	}
	return out
}

// vibeAIAhead counts the tracks the queue still holds behind the playing one;
// ok is false when nothing plays or the playing track is outside the queue.
func (m *Model) vibeAIAhead(s player.State) (int, bool) {
	if s.Track == nil {
		return 0, false
	}
	idx := m.currentQueueIndex(s)
	if idx < 0 {
		return 0, false
	}
	return len(m.queueTracks) - 1 - idx, true
}

// vibeAIStreamTick starts a top-up turn while stream mode is on, no portion
// waits to hand off, and the currently playing vibe track has
// vibeAIStreamAhead or fewer tracks left behind it in the queue.
func (m *Model) vibeAIStreamTick(s player.State) tea.Cmd {
	r := m.vibeAI
	if m.awaitingState {
		return nil // a transport op landed; its state has not, so the row is stale
	}
	if m.qActive || len(m.qOps) > 0 {
		return nil
	}
	if !r.stream || r.playlist != nil || r.busy || s.Track == nil || r.staged != nil {
		return nil
	}
	if r.gather != nil {
		return nil // a new stream is gathering: no refill turn starts beside it
	}
	if m.musicLast != nil || (r.follow && !m.vibeAIP.m.st.Following()) {
		return nil
	}
	if r.streamForID == s.Track.ID && r.streamForPos == s.QueuePos {
		return nil
	}
	// The stream is engaged once the agent served anything still in the
	// queue; a track the listener put next by hand keeps it engaged.
	engaged := false
	for _, t := range m.queueTracks {
		if _, ok := r.served[PlaybackID(t)]; ok {
			engaged = true
			break
		}
	}
	if !engaged {
		return nil
	}
	ahead, ok := m.vibeAIAhead(s)
	if !ok || ahead > vibeAIStreamAhead {
		return nil
	}
	r.streamForID = s.Track.ID
	r.streamForPos = s.QueuePos
	trigger := *s.Track
	m.vibeAIP.m.cache.invalidate()
	m.vibeAIP.m.NextGathering("")
	return m.vibeAITurnForTrack("", false, true, &trigger)
}

const vibeAIPortion = 5

const vibeAIStreamAhead = 1

const vibeAICloseWait = 3 * time.Second

func vibeAIOutcome(t vibeai.Track, pos time.Duration) vibeai.Outcome {
	posSec := int(pos.Seconds())
	durSec := t.DurationMs / 1000
	kind := "skip_mid"
	switch {
	case (durSec > 0 && posSec*2 >= durSec) || (durSec == 0 && posSec >= 120):
		kind = "played"
	case posSec < 30:
		kind = "skip_early"
	}
	return vibeai.Outcome{ID: t.ID, Artist: t.Artist, Title: t.Title, Kind: kind, PosSec: posSec, DurSec: durSec}
}

// vibeAIOnState marks the playing track in the feed when it came from the
// vibe agent. Occurrences are told apart by queue position and player
// generation, so jumping to a repeat of the same track records the
// departure while an ordinary seek inside one occurrence does not.
func (m *Model) vibeAIOnState(s player.State) {
	if s.Track == nil {
		return
	}
	r := m.vibeAI
	id := PlaybackID(*s.Track)
	changed := id != r.heardID
	if !changed && r.heardID != "" {
		if s.Generation > 0 && r.heardGen > 0 {
			changed = s.Generation != r.heardGen // a known generation: a structural shift is not a departure
		} else if s.QueuePos > 0 && r.heardQueuePos > 0 && s.QueuePos != r.heardQueuePos {
			changed = true
		}
		if !changed {
			if s.QueuePos > 0 {
				r.heardQueuePos = s.QueuePos
			}
			if s.Generation > 0 {
				r.heardGen = s.Generation
			}
		}
	}
	if changed || r.heardID == "" {
		m.vibeAINoteLeave()
		r.heardID, r.heardPos = id, 0
		r.heardQueuePos = s.QueuePos
		r.heardGen = s.Generation
		r.heardTrack = *s.Track
	}
	if s.Position > 0 {
		r.heardPos = s.Position
	}
}

// vibeAINoteLeave writes the outcome for the heard track captured by vibeAIOnState, resetting it before any return.
// A track served by the agent lands in pending; one played by hand lands as a
// neutral manual line in the signals file, never as an outcome.
func (m *Model) vibeAINoteLeave() {
	r := m.vibeAI
	id, pos, heard := r.heardID, r.heardPos, r.heardTrack
	r.heardID, r.heardPos, r.heardTrack = "", 0, provider.Track{}
	r.heardQueuePos, r.heardGen = 0, 0
	if id == "" || pos < time.Second {
		return
	}
	if t, ok := r.served[id]; ok {
		out := vibeAIOutcome(t, pos)
		r.addPending(out)
		m.appendLog(fmt.Sprintf("[vibe] %s — %s: %s at %ds", t.Artist, t.Title, out.Kind, out.PosSec))
		return
	}
	out := vibeAIOutcome(vibeai.Track{ID: id, Artist: heard.Artist, Title: heard.Title, DurationMs: int(heard.Duration.Milliseconds())}, pos)
	if out.Kind != "played" {
		return
	}
	if err := vibeai.AppendManualPlay(vibeSignalsPath(), out, time.Now()); err != nil {
		m.appendLog(fmt.Sprintf("[vibe] manual play not saved: %v", err))
		return
	}
	m.appendLog(fmt.Sprintf("[vibe] manual play: %s — %s", out.Artist, out.Title))
}

// vibeAIStageCards are the screen cards for agent tracks, keeping the
// agent's Why and shared artwork the provider rows do not carry.
func vibeAIStageCards(ts []vibeai.Track) []stage.Track {
	cards := make([]stage.Track, len(ts))
	for i, t := range ts {
		cards[i] = stageTrack(t, "")
	}
	return cards
}

// vibeAIPlay replaces the player queue with ts and starts the first track.
func (m *Model) vibeAIPlay(ts []vibeai.Track) tea.Cmd {
	if len(ts) == 0 {
		return nil
	}
	tracks := vibeAIProviderTracks(ts)
	m.appendLog(fmt.Sprintf("[vibe] play %d tracks from %s — %s", len(tracks), tracks[0].Artist, tracks[0].Title))
	return m.enqueueQueueOp(queueOp{kind: queueSet, tracks: tracks, stageCards: vibeAIStageCards(ts)})
}

// vibeAIPlayFirstPick plays the first accepted pick of a fresh intro turn
// and records whether the player confirmed it: only a confirmed pick makes
// esc or a later turn failure open the player on the picks so far.
func (m *Model) vibeAIPlayFirstPick(t vibeai.Track) tea.Cmd {
	r := m.vibeAI
	ts := []vibeai.Track{t}
	tracks := vibeAIProviderTracks(ts)
	m.appendLog(fmt.Sprintf("[vibe] play %d tracks from %s — %s", len(tracks), tracks[0].Artist, tracks[0].Title))
	r.pickSeq++
	seq, gen, sess := r.pickSeq, r.gen, r.session
	r.pickSetPending = true
	r.pickSetHeld = m.player == nil
	tok := &swapToken{}
	r.pickSwap = tok
	current := func() bool {
		return m.vibeAI == r && r.pickSeq == seq && r.gen == gen && r.session == sess
	}
	setGen := new(int)
	op := queueOp{kind: queueSet, tracks: tracks, stageCards: vibeAIStageCards(ts), hold: true, swap: tok, vibeGen: gen, sessGen: sess, playGenRef: setGen,
		drop: func() {
			if *setGen != 0 && m.qFailedSetGen < *setGen {
				m.qFailedSetGen = *setGen
			}
			if r.pickSwap == tok {
				r.pickSwap = nil
			}
			if current() {
				r.pickSetPending, r.pickSetHeld = false, false
				r.pickSetFailed, r.playedPick = true, false
				m.vibeAIP.m.ClearPortionPlayed()
			}
		},
		done: func() tea.Cmd {
			if !current() {
				return m.reconcileCancelledPick(r, tok, *setGen)
			}
			r.pickSetPending, r.pickSetHeld = false, false
			if *setGen != 0 {
				r.autoplaySetGen = *setGen
			}
			if r.pickSwap == tok {
				r.pickSwap = nil
			}
			r.playedPick, r.pickSetFailed = true, false
			m.vibeAIP.m.SetPortionPlayed()
			var cmds []tea.Cmd
			if cmd := m.publishUnpublishedTail(r); cmd != nil {
				cmds = append(cmds, cmd)
			}
			if cmd := m.applyDeferredIntroFail(r); cmd != nil {
				cmds = append(cmds, cmd)
			}
			return tea.Batch(cmds...)
		},
		failCmd: func(err error) tea.Cmd {
			if !current() {
				return nil
			}
			r.pickSetPending, r.pickSetHeld = false, false
			if r.pickSwap == tok {
				r.pickSwap = nil
			}
			r.pickSetFailed, r.playedPick = true, false
			m.vibeAIP.m.ClearPortionPlayed()
			m.appendLog(fmt.Sprintf("[vibe] first pick not played: %v", err))
			return m.applyDeferredIntroFail(r)
		}}
	cmd := m.enqueueQueueOp(op)
	*setGen = m.musicPlayGen
	if m.player == nil {
		r.autoplaySetGen = *setGen
	}
	return cmd
}

func (m *Model) reconcileCancelledPick(r *vibeAIRun, tok *swapToken, setGen int) tea.Cmd {
	if m.vibeAI != r || r.pickSwap != tok || r.busy || len(m.queueTracks) == 0 || m.playerState.Track == nil {
		return nil
	}
	if setGen != 0 && m.musicPlayGen != setGen {
		return nil
	}
	cards := m.musicStageTracks(m.queueTracks, nil)
	old := m.vibeAIP.m.st.PortionTracks()
	if len(old) == 0 {
		old = m.vibeAIP.m.st.QueueTracks()
	}
	overlayCards(cards, old)
	r.playedPick, r.pickSetFailed = true, false
	r.portionLanded = true
	r.pickSwap = nil
	r.streamForID = PlaybackID(*m.playerState.Track)
	r.streamForPos = m.playerState.QueuePos
	idx := max(m.currentQueueIndex(m.playerState), 0)
	m.vibeAIP.m.st.JumpPlay(cards, idx, m.playerState.Position.Seconds())
	return nil
}

func (r *vibeAIRun) publishedTail() []vibeai.Track {
	return confirmedTail(r.feed.tracks[r.feed.open:], r.tailPublished)
}

func confirmedTail(open []vibeai.Track, n int) []vibeai.Track {
	if len(open) < 2 || n == 0 {
		return nil
	}
	n = min(n, len(open)-1)
	return append([]vibeai.Track(nil), open[1:1+n]...)
}

func unpublishedPortionRest(tracks []vibeai.Track, firstID string, published []vibeai.Track) []vibeai.Track {
	rest := append([]vibeai.Track(nil), tracks...)
	drop := func(id string) {
		for i, t := range rest {
			if t.ID == id {
				rest = append(rest[:i], rest[i+1:]...)
				return
			}
		}
	}
	if firstID != "" {
		drop(firstID)
	}
	for _, t := range published {
		drop(t.ID)
	}
	return rest
}

func (m *Model) publishUnpublishedTail(r *vibeAIRun) tea.Cmd {
	if m.player == nil || r.pickSetFailed || r.tailPending || r.tailDeferred {
		return nil
	}
	open := r.feed.tracks[r.feed.open:]
	from := 1 + r.tailPublished
	if len(open) < 2 || from >= len(open) {
		return nil
	}
	rest := append([]vibeai.Track(nil), open[from:]...)
	gen, sess, count := r.gen, r.session, len(rest)
	r.tailPending, r.tailGen = true, gen
	return m.enqueueQueueOp(queueOp{kind: queueAppend, tracks: vibeAIProviderTracks(rest), stageCards: vibeAIStageCards(rest), vibeGen: gen, sessGen: sess, ownerRun: r, setGen: r.autoplaySetGen,
		done:    func() tea.Cmd { return m.tailAppendDone(r, gen, sess, count) },
		failCmd: func(error) tea.Cmd { return m.tailAppendFailed(r, gen, sess) },
		dropCmd: func() tea.Cmd { return m.tailAppendFailed(r, gen, sess) },
	})
}

func (m *Model) tailAppendDone(r *vibeAIRun, gen, sess, count int) tea.Cmd {
	if m.vibeAI != r || r.gen != gen || r.session != sess {
		if m.vibeAI == r && r.tailGen == gen {
			r.tailPending = false
		}
		return nil
	}
	r.tailPending = false
	r.tailPublished += count
	if cmd, settled := m.settleTailPending(r); settled {
		return cmd
	}
	return m.publishUnpublishedTail(r)
}

func (m *Model) tailAppendFailed(r *vibeAIRun, gen, sess int) tea.Cmd {
	if m.vibeAI != r || r.gen != gen || r.session != sess {
		if m.vibeAI == r && r.tailGen == gen {
			r.tailPending = false
		}
		return nil
	}
	r.tailPending = false
	r.tailDeferred = true
	if cmd, settled := m.settleTailPending(r); settled {
		return cmd
	}
	return nil
}

func (m *Model) settleTailPending(r *vibeAIRun) (tea.Cmd, bool) {
	if r.tailDoneSet {
		tracks, open := r.tailDoneTracks, r.tailDoneOpen
		r.tailDoneSet, r.tailDoneTracks, r.tailDoneOpen = false, nil, nil
		return m.settleTailDone(r, tracks, open), true
	}
	if r.tailFailSet {
		err := r.tailFailErr
		r.tailFailSet, r.tailFailErr = false, nil
		cmd, _ := m.introFailureTail(r, err)
		return cmd, true
	}
	return nil, false
}

func (m *Model) settleTailDone(r *vibeAIRun, tracks, open []vibeai.Track) tea.Cmd {
	if r.pickSetFailed {
		r.autoplayID, r.pickSetFailed = "", false
		return m.vibeAIPlay(tracks)
	}
	return m.vibeAIAppendBound(unpublishedPortionRest(tracks, r.autoplayID, confirmedTail(open, r.tailPublished)), r.autoplaySetGen)
}

// vibeAIAppend puts ts at the end of the player queue. Enqueued behind a
// set that started the portion, the append is bound to that set: a refused
// set drops the rest instead of appending it to the old queue.
func (m *Model) vibeAIAppend(ts []vibeai.Track) tea.Cmd {
	if len(ts) == 0 {
		return nil
	}
	r := m.vibeAI
	op := queueOp{kind: queueAppend, tracks: vibeAIProviderTracks(ts), stageCards: vibeAIStageCards(ts), vibeGen: r.gen, sessGen: r.session, ownerRun: r}
	if m.queueHasSet() {
		op.setGen = m.musicPlayGen
	}
	return m.enqueueQueueOp(op)
}

// vibeAIAppendBound is vibeAIAppend with the governing set named explicitly:
// the rest of an autoplay portion binds to the pick's set itself, so it is
// dropped on that set's failure even when the failure landed before the
// portion arrived.
func (m *Model) vibeAIAppendBound(ts []vibeai.Track, setGen int) tea.Cmd {
	if len(ts) == 0 {
		return nil
	}
	r := m.vibeAI
	return m.enqueueQueueOp(queueOp{kind: queueAppend, tracks: vibeAIProviderTracks(ts), stageCards: vibeAIStageCards(ts), vibeGen: r.gen, sessGen: r.session, ownerRun: r, setGen: setGen})
}

// setQueue replaces the player queue with tracks and starts the first one.
func (m *Model) setQueue(tracks []provider.Track) tea.Cmd {
	return m.enqueueQueueOp(queueOp{kind: queueSet, tracks: tracks})
}

// appendQueue puts tracks at the end of the player queue.
func (m *Model) appendQueue(tracks []provider.Track) tea.Cmd {
	return m.enqueueQueueOp(queueOp{kind: queueAppend, tracks: tracks})
}

// appendQueueDone is the landed-append toast the stage used to speak from
// PortionDone; the host sync owns the queue now, the toast stays.
func (m *Model) appendQueueDone(n int) func() tea.Cmd {
	return func() tea.Cmd {
		if m.vibeAIP.m.st.Phase() == stage.PhPlay && n > 0 {
			m.vibeAIP.m.st.Toast(fmt.Sprintf(stage.Tr("+%d в очереди", "+%d queued"), n))
		}
		return nil
	}
}

// setPlayerQueue hands a whole track list to players that keep both IDs, and
// the playback IDs to the ID-only engines.
func setPlayerQueue(p player.Player, tracks []provider.Track, ids []string) error {
	if q, ok := p.(player.TrackQueuer); ok {
		return q.SetQueueTracks(tracks)
	}
	return p.SetQueue(ids)
}

func appendPlayerQueue(p player.Player, tracks []provider.Track, ids []string) error {
	if q, ok := p.(player.TrackQueuer); ok {
		return q.AppendQueueTracks(tracks)
	}
	return p.AppendQueue(ids)
}

// vibeAIFlushPending hands the player the queue that arrived before it was
// ready, then replays the selection and manual ownership the pending queue
// already recorded, so a jump chosen before the engine landed still plays
// and a manual first pick stays manual.
func (m *Model) vibeAIFlushPending() tea.Cmd {
	if m.player == nil {
		return nil
	}
	gather := m.pendingGather
	m.pendingGather = nil
	pick := m.pendingPick
	m.pendingPick = nil
	var cmds []tea.Cmd
	ids, tracks := m.vibeAI.pendingIDs, m.vibeAI.pendingTracks
	if len(ids) > 0 {
		m.vibeAI.pendingIDs, m.vibeAI.pendingTracks = nil, nil
		sel := m.musicLast
		curIdx := m.currentQueueIndex(m.playerState)
		var curID string
		if curIdx >= 0 && curIdx < len(m.queueTracks) {
			curID = PlaybackID(m.queueTracks[curIdx])
		}
		op := queueOp{kind: queueSet, tracks: tracks, replay: true}
		replay := func() tea.Cmd {
			if sel != nil {
				m.musicLast = sel
			}
			if curIdx > 0 && curID != "" && curIdx > m.currentQueueIndex(m.playerState) {
				return m.enqueueQueueOpFront(queueOp{kind: queuePlayAt, idx: curIdx, id: curID})
			}
			return nil
		}
		var replayGen *int
		if pick != nil {
			m.vibeAI.pickSetHeld = false
			pop := pick.op
			replayGen = new(int)
			op.swap = pop.swap
			op.drop = func() {
				if pop.drop != nil {
					pop.drop()
				}
				if *replayGen == 0 || *replayGen != pop.playGen+1 || m.musicPlayGen != *replayGen {
					return
				}
				if len(m.queueIDs) != len(ids) {
					return
				}
				for i, id := range ids {
					if m.queueIDs[i] != id {
						return
					}
				}
				m.vibeAI.pendingIDs = append([]string(nil), pick.priorIDs...)
				m.vibeAI.pendingTracks = append([]provider.Track(nil), pick.priorTracks...)
				m.queueTracks = append([]provider.Track(nil), pick.priorQueue...)
				m.queueIDs = append([]string(nil), pick.priorQueueIDs...)
				m.playerState = pick.priorState
				m.musicLast = pick.priorMusicLast
				m.vibeAI.streamForID, m.vibeAI.streamForPos = pick.priorStreamForID, pick.priorStreamForPos
				m.qGen = pick.priorQGen
				m.queueSetGen = pick.priorQueueSetGen
				m.stateGenFloor = pick.priorStateGenFloor
			}
			op.done = func() tea.Cmd {
				var cmds []tea.Cmd
				if pop.playGenRef != nil {
					*pop.playGenRef = *replayGen
				}
				if pop.done != nil {
					cmds = append(cmds, pop.done())
				}
				cmds = append(cmds, replay())
				return tea.Batch(cmds...)
			}
			op.failCmd = func(err error) tea.Cmd {
				if pop.failCmd != nil {
					return pop.failCmd(err)
				}
				return nil
			}
		} else {
			op.done = replay
		}
		flushCmd := m.enqueueQueueOp(op)
		if replayGen != nil {
			*replayGen = m.musicPlayGen
		}
		cmds = append(cmds, flushCmd)
	} else if pick != nil {
		m.vibeAI.pickSetHeld = false
		pop := pick.op
		replayGen := new(int)
		op := queueOp{kind: queueSet, tracks: pop.tracks, stageCards: pop.stageCards, swap: pop.swap, drop: pop.drop, failCmd: pop.failCmd, replay: true,
			done: func() tea.Cmd {
				if pop.playGenRef != nil {
					*pop.playGenRef = *replayGen
				}
				if pop.done != nil {
					return pop.done()
				}
				return nil
			}}
		flushCmd := m.enqueueQueueOp(op)
		*replayGen = m.musicPlayGen
		cmds = append(cmds, flushCmd)
	}
	if gather != nil {
		gop := gather.op
		cmds = append(cmds, m.enqueueQueueOp(queueOp{kind: queueSet, tracks: gop.tracks, stageCards: gop.stageCards, gatherRun: gop.gatherRun, swap: gop.swap, done: gop.done, failCmd: gop.failCmd}))
	}
	switch len(cmds) {
	case 0:
		return nil
	case 1:
		return cmds[0]
	}
	return tea.Batch(cmds...)
}

func (m *Model) vibeAISaveCmd() tea.Cmd { return m.vibeAISaveRunCmd(m.vibeAI) }

func (m *Model) vibeAISaveRunCmd(r *vibeAIRun) tea.Cmd {
	gen := r.gen
	tracks := r.tracks
	id, name, description := r.playlistID, r.playlistName, ""
	if id == "" {
		if r.playlist != nil {
			name, description = r.playlist.Name, r.playlist.Description
		} else {
			name = vibeAIPlaylistName(m.vibeAIP.m.Query())
		}
	}
	r.savedPortion = r.portion
	return func() tea.Msg {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.engine == nil {
			return vibeAISavedMsg{run: r, gen: gen, err: fmt.Errorf("no vibe session")}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if id == "" {
			newID, err := r.engine.SavePlaylist(ctx, name, description, tracks)
			return vibeAISavedMsg{run: r, gen: gen, id: newID, name: name, n: len(tracks), created: true, err: err}
		}
		err := r.engine.AppendPlaylist(ctx, id, tracks)
		return vibeAISavedMsg{run: r, gen: gen, id: id, name: name, n: len(tracks), err: err}
	}
}

func vibeAIPlaylistName(query string) string {
	q := []rune(strings.TrimSpace(query))
	if len(q) > 40 {
		q = append(q[:39], '…')
	}
	return "AUX · " + string(q)
}

func vibeAIProviderTracks(ts []vibeai.Track) []provider.Track {
	out := make([]provider.Track, len(ts))
	for i, t := range ts {
		art := strings.NewReplacer("{w}", "300", "{h}", "300").Replace(t.ArtworkURL)
		out[i] = provider.Track{
			ID:         t.ID,
			CatalogID:  t.ID,
			Title:      t.Title,
			Artist:     t.Artist,
			Album:      t.Album,
			Duration:   time.Duration(t.DurationMs) * time.Millisecond,
			ArtworkURL: art,
		}
	}
	return out
}

// vibeAILibrary serves the agent the library and Favorites from the store, catalog
// IDs first; stored data that is due gets refreshed behind the session.
func (m *Model) vibeAILibrary() func(ctx context.Context) ([]vibeai.Song, []vibeai.Song, error) {
	store := m.musicLibrary()
	return func(ctx context.Context) ([]vibeai.Song, []vibeai.Song, error) {
		if store == nil {
			return nil, nil, errors.New("vibe: Apple Music is not connected")
		}
		r, err := store.Load(ctx, library.Songs, "")
		if err != nil {
			return nil, nil, err
		}
		if r.Due {
			go func() {
				ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), musicCheckTimeout)
				defer cancel()
				_, _, _ = store.Refresh(ctx, library.Songs, "", false)
			}()
		}
		songs := make([]vibeai.Song, 0, len(r.Songs))
		var favs []vibeai.Song
		for _, t := range r.Songs {
			s := vibeai.Song{ID: saveTrackID(t), Artist: t.Artist, Title: t.Title, Album: t.Album}
			songs = append(songs, s)
			if t.Favorite {
				favs = append(favs, s)
			}
		}
		return songs, favs, nil
	}
}
