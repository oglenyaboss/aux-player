package tui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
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
	gen  int
	line string
}

type vibeAIAskMsg struct {
	gen int
	qs  []vibeai.Question
}

type vibeAIPickMsg struct {
	gen  int
	pick vibeai.Pick
}

type vibeAIPlaylistMsg struct {
	gen  int
	plan vibeai.PlaylistPlan
}

type vibeAIDoneMsg struct {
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
	gen      int
	id, name string
	n        int
	created  bool
	err      error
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
	mu          sync.Mutex
	engine      *vibeai.Engine
	turnCtx     context.Context
	turnGen     int
	undelivered bool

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

func newVibeAIRun() *vibeAIRun {
	return &vibeAIRun{feed: &vibeFeed{}, events: make(chan tea.Msg, 64), answers: make(chan []string), served: make(map[string]vibeai.Track), stream: true, fresh: true}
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

func (b vibeAIBridge) Progress(line string) {
	b.r.events <- vibeAIProgressMsg{gen: b.r.turnGen, line: line}
}

func (b vibeAIBridge) Ask(qs []vibeai.Question) []string {
	b.r.events <- vibeAIAskMsg{gen: b.r.turnGen, qs: qs}
	select {
	case a := <-b.r.answers:
		return a
	case <-b.r.turnCtx.Done():
		return nil
	}
}

func (b vibeAIBridge) Picked(p vibeai.Pick) {
	b.r.events <- vibeAIPickMsg{gen: b.r.turnGen, pick: p}
}

func (b vibeAIBridge) Playlist(p vibeai.PlaylistPlan) {
	b.r.events <- vibeAIPlaylistMsg{gen: b.r.turnGen, plan: p}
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
	return m.vibeAITurnForTrack(text, fresh, refill, nil)
}

func (m *Model) vibeAITurnForTrack(text string, fresh, refill bool, track *provider.Track) tea.Cmd {
	r := m.vibeAI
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
	pending := r.pending
	r.pending = nil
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
		r.autoplay, r.autoplayID, r.autoplaySetGen, r.later, r.laterAnswers = true, "", 0, nil, nil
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
		r.mu.Lock()
		defer r.mu.Unlock()
		r.turnCtx, r.turnGen = ctx, gen
		if fresh && r.engine != nil {
			if len(pending) > 0 {
				_ = r.engine.Record(pending)
				pending = nil
			}
			_, _ = r.engine.Close()
			r.engine = nil
			r.undelivered = false
		}
		if r.engine == nil {
			e, err := vibeai.Start(ctx, cfg, vibeAIBridge{r})
			if err != nil {
				return vibeAIDoneMsg{gen: gen, err: err, refill: refill}
			}
			r.engine = e
		} else if !fresh {
			r.engine.SetLLM(cfg)
		}
		primeFollow(r.engine, name, given)
		noteSavedSongs(r.engine, saved)
		if drop || r.undelivered {
			r.engine.DropLast()
		}
		r.undelivered = false
		if len(pending) > 0 {
			_ = r.engine.Record(pending)
		}
		for _, a := range answers {
			r.engine.Answer(a.q, a.raw)
		}
		p, err := r.engine.TurnWithAutoMix(ctx, text, autoMix)
		r.undelivered = err == nil && !fresh
		return vibeAIDoneMsg{gen: gen, tracks: p.Tracks, note: p.Note, later: p.Later, playlist: p.Playlist, err: err, elapsed: time.Since(start), refill: refill}
	}
	// The result rides the event channel behind the turn's picks: the screen
	// sees every pick before the portion closes.
	return func() tea.Msg {
		select {
		case r.events <- turn():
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
		if len(r.pending) > 0 {
			_ = r.engine.Record(r.pending)
			r.pending = nil
		}
		_, _ = r.engine.Close()
		r.engine = nil
	}
}

func (m *Model) cancelVibeAI() {
	r := m.vibeAI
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
	m.vibeAIP.m.NextClear()
	m.appendLog("[vibe] cancelled")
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
		if msg.gen == r.gen {
			v.AddProgress(msg.line)
		}
		return waitVibeAI(r.events)

	case vibeAIPickMsg:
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
			if r.autoplay && !r.refill && r.autoplayID == "" {
				r.autoplayID = msg.pick.Track.ID
				play := m.vibeAIPlay([]vibeai.Track{msg.pick.Track})
				r.autoplaySetGen = m.musicPlayGen // the set this enqueue just stamped
				return tea.Batch(waitVibeAI(r.events), play)
			}
		}
		return waitVibeAI(r.events)

	case vibeAIPlaylistMsg:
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
		if r.later != nil {
			r.laterAnswers = append(r.laterAnswers, vibeaiLaterAnswer{q: *r.later, raw: msg.Raw})
			r.later = nil
			m.appendLog("[vibe] later answer " + msg.Raw)
		}

	case VibeAISubmitMsg:
		if msg.Fresh {
			r.follow = false
		}
		if !msg.Fresh && r.staged != nil && !r.stagedInflight {
			// An inflight handoff is already with the player: steering must
			// not drop it from the agent's history or the feed.
			r.staged = nil
			r.dropStaged = true
			m.appendLog("[vibe] staged portion dropped: owner reply")
		}
		if !msg.Fresh {
			v.NextGathering(msg.Text)
		}
		return m.vibeAITurnCmd(msg.Text, msg.Fresh, false)

	case VibeAICancelMsg:
		m.cancelVibeAI()

	case vibeAIDoneMsg:
		return tea.Batch(waitVibeAI(r.events), m.vibeAIDone(msg))

	case VibeAIActionMsg:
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
		if msg.Index < 0 || msg.Index >= len(r.feed.tracks) {
			return nil
		}
		t := r.feed.tracks[msg.Index]
		kind := "rate_clear"
		switch msg.Rating {
		case 1:
			kind = "more"
		case -1:
			kind = "less"
		default:
			v.SetNotice(stage.Tr("оценка снята", "rating cleared"))
		}
		r.pending = append(r.pending, vibeai.Outcome{ID: t.ID, Artist: t.Artist, Title: t.Title, Kind: kind})
		m.appendLog(fmt.Sprintf("[vibe] %s — %s: %s", t.Artist, t.Title, kind))
		if msg.Rating == -1 && t.ID == r.heardID {
			r.heardID, r.heardPos, r.heardTrack = "", 0, provider.Track{}
			r.heardQueuePos, r.heardGen = 0, 0
			m.appendLog("[player] next")
			m.seek.reset()
			m.playerState.Loading = true
			return m.enqueueQueueOp(queueOp{kind: queueNext})
		}
		return nil

	case vibeAISavedMsg:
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

// vibeAIDone lands a finished turn: the fresh portion plays, a continuation
// portion stages in the host until the player queue runs dry.
func (m *Model) vibeAIDone(msg vibeAIDoneMsg) tea.Cmd {
	r := m.vibeAI
	v := m.vibeAIP.m
	if msg.gen != r.gen {
		return nil
	}
	r.mu.Lock()
	r.undelivered = false
	r.mu.Unlock()
	r.busy = false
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
	r.feed.land(msg.tracks)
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
		rest := make([]vibeai.Track, 0, len(msg.tracks))
		for _, t := range msg.tracks {
			if t.ID != r.autoplayID {
				rest = append(rest, t)
			}
		}
		return m.vibeAIAppendBound(rest, r.autoplaySetGen)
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
	saveRefill := st.refill && r.playlistID != ""
	r.stagedInflight = true // the marker stays until the append lands, holding off extra refills
	discard := func() {
		r.stagedInflight = false
		if r.staged == st {
			r.staged = nil
		}
	}
	cmd := m.enqueueQueueOp(queueOp{kind: queueAppend, tracks: vibeAIProviderTracks(tracks), stageCards: vibeAIStageCards(tracks), sessGen: sess, done: func() tea.Cmd {
		r.stagedInflight = false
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
		if saveRefill {
			_ = m.appendQueueDone(len(tracks))()
			return m.vibeAISaveCmd()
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
		r.pending = append(r.pending, out)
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

// vibeAIAppend puts ts at the end of the player queue. Enqueued behind a
// set that started the portion, the append is bound to that set: a refused
// set drops the rest instead of appending it to the old queue.
func (m *Model) vibeAIAppend(ts []vibeai.Track) tea.Cmd {
	if len(ts) == 0 {
		return nil
	}
	op := queueOp{kind: queueAppend, tracks: vibeAIProviderTracks(ts), stageCards: vibeAIStageCards(ts), vibeGen: m.vibeAI.gen}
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
	return m.enqueueQueueOp(queueOp{kind: queueAppend, tracks: vibeAIProviderTracks(ts), stageCards: vibeAIStageCards(ts), vibeGen: m.vibeAI.gen, setGen: setGen})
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
	ids, tracks := m.vibeAI.pendingIDs, m.vibeAI.pendingTracks
	if len(ids) == 0 || m.player == nil {
		return nil
	}
	m.vibeAI.pendingIDs, m.vibeAI.pendingTracks = nil, nil
	sel := m.musicLast
	curIdx := m.currentQueueIndex(m.playerState)
	var curID string
	if curIdx >= 0 && curIdx < len(m.queueTracks) {
		curID = PlaybackID(m.queueTracks[curIdx])
	}
	return m.enqueueQueueOp(queueOp{kind: queueSet, tracks: tracks, done: func() tea.Cmd {
		if sel != nil {
			m.musicLast = sel
		}
		if curIdx > 0 && curID != "" && curIdx > m.currentQueueIndex(m.playerState) {
			return m.enqueueQueueOpFront(queueOp{kind: queuePlayAt, idx: curIdx, id: curID})
		}
		return nil
	}})
}

func (m *Model) vibeAISaveCmd() tea.Cmd {
	r := m.vibeAI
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
			return vibeAISavedMsg{gen: gen, err: fmt.Errorf("no vibe session")}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if id == "" {
			newID, err := r.engine.SavePlaylist(ctx, name, description, tracks)
			return vibeAISavedMsg{gen: gen, id: newID, name: name, n: len(tracks), created: true, err: err}
		}
		err := r.engine.AppendPlaylist(ctx, id, tracks)
		return vibeAISavedMsg{gen: gen, id: id, name: name, n: len(tracks), err: err}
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
