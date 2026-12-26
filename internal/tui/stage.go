package tui

import (
	"context"
	"errors"
	"fmt"
	"image"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/oglenyaboss/aux-player/internal/chatgpt"
	"github.com/oglenyaboss/aux-player/internal/config"
	"github.com/oglenyaboss/aux-player/internal/lastfm"
	"github.com/oglenyaboss/aux-player/internal/openurl"
	"github.com/oglenyaboss/aux-player/internal/player"
	"github.com/oglenyaboss/aux-player/internal/stage"
	"github.com/oglenyaboss/aux-player/internal/tui/art"
	"github.com/oglenyaboss/aux-player/internal/vibeai"
	"github.com/oglenyaboss/aux-player/internal/vibeai/llm"
	"github.com/oglenyaboss/aux-player/internal/vibeai/memory"
)

type stageScreen struct {
	st         *stage.Model
	host       *Model
	feed       *vibeFeed // the bridge's feed, shared by pointer: the bridge writes, the screen reads
	out        []tea.Msg // actions collected from OnAction, turned into commands
	cmds       []tea.Cmd // commands for actions that need I/O, flushed beside the messages
	query      string
	ticking    bool
	last       time.Time
	cache      renderCache       // the last frame and when the next one is due
	pendingArt map[string]bool   // keys whose cover fetch is queued or in flight
	want       []stageCover      // covers to fetch on the next tick
	art        *art.Cache        // on-disk cover cache; nil fetches uncached
	artURL     map[string]string // track keys to their raw artwork URLs, for the covers the screen asks for
	needsArt   map[string]bool   // drawn keys waiting for their artwork URL
	artTries   map[string]int    // failed fetches per key, bounding the automatic retry

	minus        *minusGesture // an outstanding minus gesture, captured at keypress against its run and track
	askRun       *vibeAIRun    // the run whose warm-up question is on screen, if not the live one
	laterRun     *vibeAIRun
	laterSession int
	laterQ       *vibeai.Question
	initErr      string           // launch error the scene shows on the next tick
	lastErr      string           // host error already shown in the player, so a new one toasts once
	notice       *UpdateNoticeMsg // update word waiting for the player page to land on
	quit         bool             // the scene asked to leave the program; the tick chain stops
	inflight     int              // cover fetches started and not yet answered
}

type stageCover struct{ key, url string }

func newStageScreen(host *Model) *stageScreen {
	s := &stageScreen{host: host, feed: host.vibeAI.feed, pendingArt: map[string]bool{}, artURL: map[string]string{},
		needsArt: map[string]bool{}, artTries: map[string]int{}}
	if dir, err := os.UserCacheDir(); err == nil {
		s.art = art.NewCache(filepath.Join(dir, "aux", "art"), 256<<20)
		// ponytail: pruned once per launch; a long session can overshoot the cap by its own downloads.
		go func() { _ = s.art.Prune() }()
	}
	if lang := host.cfg.VibeLang; lang != "" {
		stage.SetLang(lang)
	} else {
		stage.SetLang(stage.DefaultLang())
	}
	opts := stageOptions(host.cfg, host.appleLogin != nil)
	opts.OnAction = s.act
	s.st = stage.New(opts)
	return s
}

// stageOptions reads the scene's opening state from the config: onboarding
// while the agent key is empty or the Apple sign-in waits for the ask,
// the steps already connected, the eggs opt-out.
func stageOptions(cfg *config.Config, appleLogin bool) stage.Options {
	apple := !appleLogin || cfg.AppleUserToken != ""
	_, ready := agentReady(cfg)
	return stage.Options{
		Onboard:       !apple || (cfg.VibeLang == "" && !ready),
		Connected:     [3]bool{apple, ready, cfg.LastfmSessionKey != ""},
		Slots:         vibeAIPortion,
		LastfmAskKeys: cfg.LastfmAPIKey == "" || cfg.LastfmAPISecret == "",
		LastfmKey:     cfg.LastfmAPIKey,
		NoEggs:        cfg.VibeEggs != nil && !*cfg.VibeEggs,
		NoAgent:       !ready,
		Example:       func() string { return stage.Tr("в духе HARDSTONE PSYCHO", "like HARDSTONE PSYCHO") },
	}
}

// ── adapter surface: what the agent bridge calls ──────────────────────────

func (s *stageScreen) Query() string { return s.query }
func (s *stageScreen) View() string  { return s.st.View() }

// Frame renders the screen at full terminal size, bypassing the frame cache;
// tests and the scene lab call it.
func (s *stageScreen) Frame(w, h int) string {
	s.st.SetSize(w, h)
	return s.st.View()
}

// frame renders through the cache: Model.View() calls it on every message and
// gets the last frame back while the scene is still.
func (s *stageScreen) frame(w, h int, blurred, still bool) string {
	return s.cache.frame(w, h, blurred, still, func() string {
		s.st.SetSize(w, h)
		return s.st.View()
	})
}

func (s *stageScreen) AddProgress(line string) {
	line = strings.TrimSpace(line)
	if line == "" {
		return
	}
	if rest, ok := strings.CutPrefix(line, "·"); ok {
		s.st.Progress(thinkingPhrase(strings.TrimSpace(rest)))
		return
	}
	s.st.Progress(line)
}

func (s *stageScreen) Ask(qs []vibeai.Question) {
	cards := make([]stage.Question, len(qs))
	for i, q := range qs {
		cards[i] = stageQuestion(q)
	}
	s.st.Ask(cards)
	for _, q := range qs {
		for _, t := range q.Tracks {
			s.wantCover(t)
		}
	}
}

func (s *stageScreen) AskLater(q vibeai.Question) {
	s.st.AskLater(stageQuestion(q))
	s.laterRun, s.laterSession, s.laterQ = s.host.vibeAI, 0, nil
	if s.laterRun != nil {
		s.laterSession = s.laterRun.session
		if s.laterRun.later != nil && s.laterRun.later.Question == q.Question {
			s.laterQ = s.laterRun.later
		}
	}
	for _, t := range q.Tracks {
		s.wantCover(t)
	}
}

// AddPick shows one stream row; the accepted track joins the open portion in
// the feed, which only the bridge writes.
func (s *stageScreen) AddPick(t vibeai.Track, name string, accepted bool, reason string) {
	s.st.Candidate(stageTrack(t, name), accepted, reason)
	s.wantCover(t)
}

// PortionDone shows the landed portion; the feed itself is landed by the bridge.
// In the player the host sync owns the queue, so the stage only registers the
// covers here; outside it the portion still drives the play transition.
func (s *stageScreen) PortionDone(tracks []vibeai.Track, note string) {
	cards := make([]stage.Track, len(tracks))
	for i, t := range tracks {
		cards[i] = stageTrack(t, "")
		s.wantCover(t)
	}
	if s.st.Phase() == stage.PhPlay {
		return
	}
	s.st.PortionDone(cards, note)
}

func (s *stageScreen) NextGathering(reply string)      { s.st.NextGathering(reply) }
func (s *stageScreen) NextGatheringFresh(reply string) { s.st.NextGatheringFresh(reply) }
func (s *stageScreen) NextGatheringClear()             { s.st.NextGatheringClear() }

// minusGesture is a minus keypress whose delayed rating has not landed:
// the run and track it was pressed on, settled at a takeover.
type minusGesture struct {
	run     *vibeAIRun
	index   int // feed position rateTarget named at capture; -1 when the playing track had no feed row
	id      string
	settled bool
}

func (s *stageScreen) ClearLaterQuestion() {
	s.st.ClearLater()
	s.laterRun, s.laterSession, s.laterQ = nil, 0, nil
}

func (s *stageScreen) SetPortionCards(cards []stage.Track) { s.st.SetPortion(cards) }
func (s *stageScreen) SetPortionPlayed()                   { s.st.SetPortionPlayed() }
func (s *stageScreen) ClearPortionPlayed()                 { s.st.ClearPortionPlayed() }
func (s *stageScreen) OpenPortionCards(cards []stage.Track) {
	s.st.OpenPortionCards(cards)
}

func (s *stageScreen) NextPick(t vibeai.Track) {
	s.st.NextPick(stageTrack(t, ""))
	s.wantCover(t)
}

func (s *stageScreen) NextReady(tracks []vibeai.Track) {
	cards := make([]stage.Track, len(tracks))
	for i, t := range tracks {
		cards[i] = stageTrack(t, "")
		s.wantCover(t)
	}
	s.st.NextReady(cards)
}

func (s *stageScreen) NextFailed() { s.st.NextFailed() }

func (s *stageScreen) NextClear() { s.st.NextClear() }

func (s *stageScreen) NextFreshClear() { s.st.NextFreshClear() }

// SetError reports a failed turn; the bridge trims the open portion in the feed.
func (s *stageScreen) SetError(err error) {
	var limit *llm.LimitError
	switch {
	case errors.As(err, &limit):
		text := stage.Tr("лимит подписки ChatGPT исчерпан", "the ChatGPT subscription limit is reached")
		if limit.ResetsIn > 0 {
			text += stage.Tr(", сброс через ", ", resets in ") + limit.ResetsIn.Round(time.Minute).String()
		}
		s.st.Fail(text)
	case errors.Is(err, chatgpt.ErrSignedOut):
		s.st.Fail(stage.Tr("вход в ChatGPT истёк — войди снова в настройках (s)", "the ChatGPT sign-in expired, sign in again in the settings (s)"))
	default:
		s.st.Fail(err.Error())
	}
}

func (s *stageScreen) SetNotice(text string) { s.st.Toast(text) }

func (s *stageScreen) SetRecent(tracks []stage.Track) { s.st.SetRecent(tracks) }

func keyName(msg tea.KeyPressMsg) string {
	msg.BaseCode = 0
	return msg.String()
}

// HandleKey hands the key to the scene first; keys the scene declines reach the
// AUX globals (pause, next, seek). Actions collected meanwhile ship as a cmd.
func (s *stageScreen) HandleKey(msg tea.KeyPressMsg) (tea.Cmd, bool) {
	s.cache.redraw()
	_, armBefore := s.st.MinusArmed()
	handled := s.st.Key(keyName(msg), msg.Text)
	if handled && s.host.vibeAI != nil {
		if armed, arm := s.st.MinusArmed(); armed && arm != armBefore {
			gest := &minusGesture{run: s.host.vibeAI, index: -1}
			if i, ok := s.rateTarget(); ok {
				gest.index = i
				gest.id = s.host.vibeAI.feed.tracks[i].ID
			}
			s.minus = gest
		}
	}
	return s.flush(), handled
}

// Paste hands the scene a bracketed paste, which arrives apart from key presses.
func (s *stageScreen) Paste(text string) tea.Cmd {
	s.cache.redraw()
	s.st.Paste(text)
	return s.flush()
}

// seekCmd seeks the AUX player: the scene declines left/right (they belong to
// the player, not the screen), and the host forwards them to the active panel.
func (s *stageScreen) seekCmd(right bool) tea.Cmd {
	h := s.host
	pos, seq, ok := h.nextSeekTarget(right)
	if !ok {
		return nil
	}
	dir := "←"
	if right {
		dir = "→"
	}
	h.appendLog(fmt.Sprintf("[player] seek %s %s", dir, FormatDuration(pos)))
	return h.seekPlayerCmd(pos, seq)
}

// ── actions → messages ────────────────────────────────────────────────────

func (s *stageScreen) act(a stage.Action) {
	switch a := a.(type) {
	case stage.Query:
		s.query = a.Text
		s.out = append(s.out, VibeAISubmitMsg{Text: a.Text, Fresh: true})
	case stage.NewStream:
		s.out = append(s.out, VibeAINewStreamMsg{Text: a.Text})
	case stage.StopGathering:
		s.out = append(s.out, VibeAIStopGatherMsg{})
	case stage.Answers:
		if s.askRun != nil {
			run := s.askRun
			s.askRun = nil
			select {
			case run.answers <- a.Raw:
			default:
				s.out = append(s.out, VibeAIAnswersMsg{Answers: a.Raw})
			}
			break
		}
		s.out = append(s.out, VibeAIAnswersMsg{Answers: a.Raw})
	case stage.Say:
		if s.host.vibeAI != nil && s.host.vibeAI.gather != nil {
			if cmd := s.host.vibeAISubmit(VibeAISubmitMsg{Text: a.Text}); cmd != nil {
				s.cmds = append(s.cmds, cmd)
			}
			break
		}
		s.out = append(s.out, VibeAISubmitMsg{Text: a.Text})
	case stage.LaterPick:
		s.out = append(s.out, VibeAILaterMsg{Raw: strconv.Itoa(a.N), Run: s.laterRun, Session: s.laterSession, Q: s.laterQ})
	case stage.Rate:
		if !a.Up && s.minus != nil {
			gest := s.minus
			s.minus = nil
			if gest.settled {
				break // settled against its own track at the takeover; never the new one
			}
			if s.host.vibeAI == gest.run && gest.index >= 0 && gest.index < len(gest.run.feed.tracks) && gest.run.feed.tracks[gest.index].ID == gest.id {
				if cmd := s.host.vibeAIRateRun(gest.run, gest.index, -1); cmd != nil {
					s.cmds = append(s.cmds, cmd)
				}
			}
			break
		}
		if i, ok := s.rateTarget(); ok {
			rating := -1
			if a.Up {
				rating = 1
			}
			msg := VibeAIRateMsg{Index: i, Rating: rating}
			if s.host.vibeAI != nil && s.host.vibeAI.gather != nil {
				if cmd := s.host.handleVibeAIMsg(msg); cmd != nil {
					s.cmds = append(s.cmds, cmd)
				}
				break
			}
			s.out = append(s.out, msg)
		}
	case stage.Save:
		if s.st.Phase() == stage.PhPlay {
			if cmd := s.host.startSaveQueue(false); cmd != nil {
				s.cmds = append(s.cmds, cmd)
			}
		} else {
			s.out = append(s.out, VibeAIActionMsg{Action: VibeAISave})
		}
	case stage.Listen:
		s.out = append(s.out, VibeAIActionMsg{Action: VibeAIListen})
	case stage.LyricsRequest:
		if cmd := s.host.startLyricsLookup(a); cmd != nil {
			s.cmds = append(s.cmds, cmd)
		}
	case stage.LyricsClosed:
		s.host.cancelLyricsLookup(a.Key, a.Gen)
	case stage.LyricsJump:
		if cmd := s.host.lyricsJumpCmd(a); cmd != nil {
			s.cmds = append(s.cmds, cmd)
		}
	case stage.Transport:
		s.cmds = append(s.cmds, s.host.transportCmd(a.Key))
	case stage.QueuePlay:
		s.cmds = append(s.cmds, s.host.queuePlayAt(a.Index, a.ID))
	case stage.QueueRemove:
		s.cmds = append(s.cmds, s.host.queueRemoveAt(a.Index, a.ID))
	case stage.SaveTrack:
		if a.ID == "" {
			if s.host.playerState.Track == nil {
				s.st.Toast(stage.Tr("сейчас ничего не играет", "nothing is playing"))
				break
			}
			s.out = append(s.out, SaveTrackMsg{Track: *s.host.playerState.Track, Favorite: a.Favorites})
			break
		}
		found := false
		for _, t := range s.host.queueTracks {
			if PlaybackID(t) == a.ID {
				s.out = append(s.out, SaveTrackMsg{Track: t, Favorite: a.Favorites})
				found = true
				break
			}
		}
		if found {
			break
		}
		for _, t := range s.host.recentTracks {
			if PlaybackID(t) == a.ID {
				s.out = append(s.out, SaveTrackMsg{Track: t, Favorite: a.Favorites})
				found = true
				break
			}
		}
		if !found {
			s.st.Toast(stage.Tr("трек выпал из списка недавних", "that track left the recent list"))
		}
	case stage.MusicLoad:
		s.out = append(s.out, musicLoadMsg{gen: a.Gen, sec: a.Section, query: a.Query, parent: a.Parent})
	case stage.MusicPlay:
		s.out = append(s.out, musicPlayMsg{items: a.Items, start: a.Start, from: a.From})
	case stage.MusicFollow:
		s.out = append(s.out, musicFollowMsg{on: a.On})
	case stage.MusicRefresh:
		s.out = append(s.out, musicRefreshMsg{sec: a.Section, parent: a.Parent, all: a.All})
	case stage.MusicPlayAll:
		s.out = append(s.out, musicPlayAllMsg{item: a.Item})
	case stage.MusicAppend:
		s.out = append(s.out, musicAppendMsg{item: a.Item})
	case stage.MusicNext:
		s.out = append(s.out, musicNextMsg{item: a.Item})
	case stage.MusicSave:
		s.out = append(s.out, SaveTrackMsg{Track: s.host.musicTrackFor(a.Item), Favorite: a.Favorites})
	case stage.Restart:
		if s.host.vibeAI != nil {
			if cmd := s.host.cancelVibeAI(); cmd != nil {
				s.cmds = append(s.cmds, cmd)
			}
		}
	case stage.Settings:
		s.st.OpenSettings(s.host.settingsInfo())
	case stage.AgentSet:
		cfg := s.host.cfg
		p := cfg.VibeProviders[a.Provider]
		if a.Key != "" {
			p.APIKey = a.Key
		}
		if a.Model != "" {
			p.Model, p.Effort = a.Model, a.Effort
		}
		if a.Provider == config.CustomProvider && a.URL != "" {
			p.BaseURL = a.URL
		}
		cfg.SetLLM(a.Provider, p)
		s.host.saveConfig()
		s.refreshSettings()
	case stage.AgentForget:
		cfg := s.host.cfg
		if a.Provider == config.ChatGPTProvider {
			store, err := s.host.chatGPT()
			if err == nil {
				err = store.Logout()
			}
			if err != nil {
				s.host.appendLog(fmt.Sprintf("[vibe] chatgpt sign-out: %v", err))
			}
		} else if p, ok := cfg.VibeProviders[a.Provider]; ok {
			p.APIKey = ""
			if cfg.VibeProvider == a.Provider {
				cfg.SetLLM(a.Provider, p)
			} else {
				cfg.VibeProviders[a.Provider] = p
			}
		}
		s.host.saveConfig()
		s.refreshSettings()
	case stage.LangSet:
		s.host.cfg.VibeLang = a.Lang
		s.host.saveConfig()
		s.refreshSettings()
	case stage.LastfmDisconnect:
		s.host.cfg.LastfmSessionKey = ""
		s.host.saveConfig()
		if s.host.lastfm != nil {
			s.host.lastfm("")
		}
		s.refreshSettings()
	case stage.DiscordSet:
		on := a.On
		s.host.cfg.DiscordRPC = &on
		s.host.saveConfig()
		if s.host.discord != nil {
			s.host.discord(on)
		}
		s.refreshSettings()
	case stage.AutoMixSet:
		ctrl := s.host.autoMixController()
		if ctrl == nil {
			if s.st.SettingsOpen() {
				s.refreshSettings()
			}
			break
		}
		s.host.cfg.SetAutoMixEnabled(a.On)
		ctrl.SetAutoMixEnabled(a.On)
		s.host.saveConfig()
		s.refreshSettings()
	case stage.AppleSignOut:
		s.host.cfg.AppleUserToken = ""
		s.host.saveConfig()
		s.quitProgram()
	case stage.Eggs:
		on := a.On
		cfg := s.host.cfg
		cfg.VibeEggs = &on
		if err := cfg.Save(""); err != nil {
			s.host.appendLog(fmt.Sprintf("[vibe] config save error: %v", err))
		}
	case stage.LoadMemory:
		s.cmds = append(s.cmds, s.host.loadMemoryCmd())
	case stage.MemoryAdd:
		s.cmds = append(s.cmds, s.host.mutateMemoryCmd(func(st *memory.Store) error {
			return st.Add(a.Text, "edited in settings")
		}))
	case stage.MemoryEdit:
		s.cmds = append(s.cmds, s.host.mutateMemoryCmd(func(st *memory.Store) error {
			ev := "edited in settings"
			if entries := st.Entries(); a.Index >= 0 && a.Index < len(entries) && entries[a.Index].Evidence != "" {
				ev = entries[a.Index].Evidence
			}
			return st.ReplaceAt(a.Index, a.Text, ev)
		}))
	case stage.MemoryDelete:
		s.cmds = append(s.cmds, s.host.mutateMemoryCmd(func(st *memory.Store) error {
			return st.RemoveAt(a.Index)
		}))
	case stage.LoadRated:
		s.cmds = append(s.cmds, s.host.loadRatedCmd())
	case stage.RatedSet:
		s.cmds = append(s.cmds, s.host.setRatedCmd(a))
	case stage.ConnectApple:
		if s.host.appleLogin != nil {
			// The sign-in waits for the onboarding to ask; the answer lands
			// later through AppleLoginMsg, nothing ships right away. A buffer
			// of one keeps a repeated enter from queuing a second login.
			select {
			case s.host.appleLogin <- struct{}{}:
			default:
			}
			break
		}
		s.cmds = append(s.cmds, func() tea.Msg { return stageStepMsg{step: 0} })
	case stage.ConnectLastfm:
		cfg := s.host.cfg
		if a.Key != "" && a.Secret != "" {
			cfg.LastfmAPIKey, cfg.LastfmAPISecret = a.Key, a.Secret
			if err := cfg.Save(""); err != nil {
				s.host.appendLog(fmt.Sprintf("[vibe] config save error: %v", err))
			}
		}
		key, secret := cfg.LastfmAPIKey, cfg.LastfmAPISecret
		if key == "" || secret == "" {
			s.cmds = append(s.cmds, func() tea.Msg {
				return stageStepMsg{step: 2, err: stage.Tr("нет ключа приложения Last.fm", "no Last.fm app key")}
			})
			break
		}
		s.cmds = append(s.cmds, func() tea.Msg {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			session, err := stageLastfmAuth(ctx, key, secret)
			switch {
			case err == nil:
				return stageStepMsg{step: 2, session: session}
			case errors.Is(err, context.DeadlineExceeded):
				return stageStepMsg{step: 2, err: stage.Tr("не дождался ответа Last.fm", "Last.fm did not answer in time")}
			default:
				return stageStepMsg{step: 2, err: err.Error()}
			}
		})
	case stage.LoadModels:
		if a.Provider == config.ChatGPTProvider {
			s.cmds = append(s.cmds, s.host.chatgptModelsCmd())
			break
		}
		url, key := a.URL, a.Key
		if key == "" {
			key = s.host.cfg.VibeProviders[a.Provider].APIKey
		}
		if key == "" {
			s.cmds = append(s.cmds, func() tea.Msg {
				return stageModelsMsg{err: stage.Tr("ключ не подошёл", "key rejected")}
			})
			break
		}
		s.cmds = append(s.cmds, func() tea.Msg {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			all, err := stageListModels(ctx, nil, url, key)
			return stageModelsReply(all, err)
		})
	case stage.Setup:
		cfg := s.host.cfg
		if a.Model != "" && a.Provider != "" {
			p := cfg.VibeProviders[a.Provider]
			if a.Key != "" {
				p.APIKey = a.Key
			}
			p.Model, p.Effort = a.Model, a.Effort
			if a.Provider == config.CustomProvider {
				p.BaseURL = a.URL
			}
			cfg.SetLLM(a.Provider, p)
		}
		cfg.VibeLang = a.Lang
		if err := cfg.Save(""); err != nil {
			s.host.appendLog(fmt.Sprintf("[vibe] config save error: %v", err))
		}
	case stage.Quit:
		s.quitProgram()
	}
}

// quitProgram leaves aux: the AUX is the whole app.
func (s *stageScreen) quitProgram() {
	s.quit = true
	s.ticking = false
	s.host.vibeAINoteLeave()
	s.host.closeVibeAIRuns()
	if s.host.player != nil {
		_ = s.host.player.Close()
	}
	s.cmds = append(s.cmds, tea.Quit)
}

// stageModelsReply maps the provider's answer onto the model step: only the
// models that can call tools, with deepseek-v4.1-flash marked as recommended.
func stageModelsReply(all []llm.ModelInfo, err error) stageModelsMsg {
	if err != nil {
		if errors.Is(err, llm.ErrUnauthorized) {
			return stageModelsMsg{err: stage.Tr("ключ не подошёл", "key rejected")}
		}
		return stageModelsMsg{err: stage.Tr("не достучался: ", "unreachable: ") + err.Error()}
	}
	var list []stage.ModelInfo
	for _, mi := range all {
		if mi.Tools || !mi.Known {
			list = append(list, stage.ModelInfo{ID: mi.ID, Reasoning: mi.Reasoning,
				Rec: strings.HasSuffix(mi.ID, "deepseek-v4.1-flash")})
		}
	}
	if len(list) == 0 {
		return stageModelsMsg{total: len(all),
			err: stage.Tr("у провайдера нет моделей с инструментами", "the provider has no models with tools")}
	}
	return stageModelsMsg{list: list, total: len(all)}
}

// rateTarget locates the playing vibe track in the feed the bridge owns;
// without it the rating has nowhere to land.
func (s *stageScreen) rateTarget() (int, bool) {
	if s.host.playerState.Track == nil {
		return 0, false
	}
	id := PlaybackID(*s.host.playerState.Track)
	for i := len(s.feed.tracks) - 1; i >= 0; i-- {
		if s.feed.tracks[i].ID == id {
			return i, true
		}
	}
	return 0, false
}

// flush drains the collected actions and I/O commands: a single item ships
// as itself, several as a batch; the tests unwrap both alike.
func (s *stageScreen) flush() tea.Cmd {
	msgs, cmds := s.out, s.cmds
	s.out, s.cmds = nil, nil
	if len(msgs)+len(cmds) == 0 {
		return nil
	}
	if len(msgs)+len(cmds) == 1 {
		if len(msgs) == 1 {
			return func() tea.Msg { return msgs[0] }
		}
		return cmds[0]
	}
	all := make([]tea.Cmd, 0, len(msgs)+len(cmds))
	for i := range msgs {
		all = append(all, func() tea.Msg { return msgs[i] })
	}
	return tea.Batch(append(all, cmds...)...)
}

// ── helpers moved from the old views screen ───────────────────────────────

func stageTrack(t vibeai.Track, name string) stage.Track {
	if t.ID == "" {
		artist, title, ok := strings.Cut(name, " — ")
		if !ok {
			return stage.Track{Title: name}
		}
		return stage.Track{Artist: artist, Title: title}
	}
	return stage.Track{ID: t.ID, Artist: t.Artist, Title: t.Title, Album: t.Album, Released: t.Released, Why: t.Why, Dur: float64(t.DurationMs) / 1000}
}

func stageQuestion(q vibeai.Question) stage.Question {
	tracks := make([]stage.Track, len(q.Tracks))
	for i, t := range q.Tracks {
		tracks[i] = stageTrack(t, "")
	}
	return stage.Question{Title: q.Question, Options: q.Options, Tracks: tracks, Def: questionDefault(q)}
}

func questionDefault(q vibeai.Question) int {
	if n, err := strconv.Atoi(q.Default); err == nil && n >= 1 && n <= len(q.Options) {
		return n - 1
	}
	return 0
}

func thinkingPhrase(rest string) string {
	name, args, _ := strings.Cut(rest, " ")
	switch name {
	case "describe":
		_, what, _ := strings.Cut(args, " ")
		if what == "" {
			what = args
		}
		return stage.Tr("читаю про ", "reading about ") + what
	case "set_plan":
		return stage.Tr("наметил план", "sketched a plan")
	case "similar_artists":
		return stage.Tr("смотрю соседей ", "checking neighbors of ") + args
	case "submit":
		return stage.Tr("проверяю в Apple Music…", "checking Apple Music…")
	case "ask_user":
		return stage.Tr("спросил тебя", "asked you")
	case "ask_later":
		return stage.Tr("придумал вопрос", "came up with a question")
	case "memory_add", "memory_replace":
		return stage.Tr("запомнил: ", "remembered: ") + args
	case "memory_remove":
		return stage.Tr("забыл: ", "forgot: ") + args
	case "memory_consolidate":
		return stage.Tr("навожу порядок в памяти", "tidying up memory")
	}
	return rest
}

// ── covers ────────────────────────────────────────────────────────────────

func (s *stageScreen) wantCover(t vibeai.Track) {
	s.wantArt(t.ID, t.ArtworkURL)
	s.noteArt(t.ID, t.ArtworkURL)
}

// noteArt remembers where a key's artwork lives, for the cover the screen asks
// for once it draws the key. A key drawn before its URL arrived is fetched now.
func (s *stageScreen) noteArt(key, artworkURL string) {
	if key == "" || artworkURL == "" {
		return
	}
	s.artURL[key] = artworkURL
	if s.needsArt[key] {
		delete(s.needsArt, key)
		s.wantArt(key, artworkURL)
	}
}

// wantArt queues one cover fetch under key, at most once while a fetch for it
// waits or runs.
func (s *stageScreen) wantArt(key, artworkURL string) {
	if artworkURL == "" || s.pendingArt[key] {
		return
	}
	s.pendingArt[key] = true
	s.want = append(s.want, stageCover{key: key, url: coverURL(artworkURL)})
}

// coverRetryMax is how many failures a key may collect before the automatic
// retry stops; a later explicit demand or a fresh draw may still recover it.
const coverRetryMax = 1

// coverURL is the URL of the full-size artwork behind a template.
func coverURL(artworkURL string) string {
	return strings.NewReplacer("{w}", "300", "{h}", "300").Replace(artworkURL)
}

// drainWanted queues the covers of the keys the screen drew without one, in draw
// order at the front: the screen asks only for what it shows, and asks again
// once it evicted the cover. A key drawn before its URL is known waits here, and
// its missing URL is logged once.
func (s *stageScreen) drainWanted() {
	keys := s.st.WantedCovers()
	if len(keys) == 0 {
		return
	}
	var fresh []stageCover
	for _, k := range keys {
		u, ok := s.artURL[k]
		if !ok {
			if !s.needsArt[k] {
				s.needsArt[k] = true
				s.host.appendLog(fmt.Sprintf("[art] %s missing url", player.LogID(k)))
			}
			continue
		}
		if s.pendingArt[k] {
			continue
		}
		s.pendingArt[k] = true
		fresh = append(fresh, stageCover{key: k, url: coverURL(u)})
	}
	if len(fresh) > 0 {
		s.want = append(fresh, s.want...)
	}
}

// coverCmds starts the queued cover fetches, at most stageCoverMax in flight; the
// rest keep their place in s.want for the next tick. Terminals without colour
// support skip the download entirely.
func (s *stageScreen) coverCmds(client *http.Client) tea.Cmd {
	if g := s.host.supportsArtColor; g == nil || !g() {
		s.want = nil
		return nil
	}
	n := min(stageCoverMax-s.inflight, len(s.want))
	if n <= 0 {
		return nil
	}
	wanted := s.want[:n]
	s.want = s.want[n:]
	s.inflight += n
	cache := s.art
	var cmds []tea.Cmd
	for _, c := range wanted {
		key, url := c.key, c.url
		cmds = append(cmds, func() tea.Msg {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			img, src, err := cache.FetchTraced(ctx, client, url, 5<<20)
			if err == nil {
				img = art.Shrink(img, 160)
			}
			return stageCoverMsg{key: key, img: img, err: err, source: src, failure: art.FailureClass(err)}
		})
	}
	return tea.Batch(cmds...)
}

// coverFailed clears the requested mark so a later demand can recover the
// cover, and queues one automatic retry for the first failure.
func (s *stageScreen) coverFailed(key string) {
	delete(s.pendingArt, key)
	if s.artTries[key] >= coverRetryMax {
		return
	}
	s.artTries[key]++
	if u, ok := s.artURL[key]; ok {
		s.pendingArt[key] = true
		s.want = append(s.want, stageCover{key: key, url: coverURL(u)})
	}
}

// logCover records one finished artwork fetch: the key, its source and, on
// failure, the safe class. The key and URL never reach the log raw.
func (m *Model) logCover(msg stageCoverMsg) {
	if msg.key == "" {
		return
	}
	key := player.LogID(msg.key)
	if msg.err != nil {
		m.appendLog(fmt.Sprintf("[art] %s source=%s error=%s", key, msg.source, msg.failure))
		return
	}
	m.appendLog(fmt.Sprintf("[art] %s source=%s result=ok", key, msg.source))
}

// ── ticks ─────────────────────────────────────────────────────────────────

// stageCoverMax is how many cover fetches may be in flight at once.
const stageCoverMax = 8

type stageTickMsg time.Time

type stageCoverMsg struct {
	key     string
	img     image.Image
	err     error
	source  art.Source
	failure string // safe failure class for the debug log; empty on success
}

// stageStepMsg answers the Apple Music or Last.fm connect step: the session
// key on success, the failure text otherwise.
type stageStepMsg struct {
	step    int
	session string
	err     string
}

// stageModelsMsg answers LoadModels: the models that support tools, how many
// the provider has in all, or the failure for the key substep.
type stageModelsMsg struct {
	list  []stage.ModelInfo
	total int
	err   string
}

// stageListModels and stageLastfmAuth are the onboarding's I/O seams; the
// tests swap them so no test opens a browser or reaches the network.
var stageListModels = llm.ListModels

var stageLastfmAuth = func(ctx context.Context, key, secret string) (string, error) {
	return lastfmAuth(ctx, lastfm.NewClient(key, secret, ""), openurl.Open, 2*time.Second)
}

// lastfmAuther is the slice of the Last.fm client the onboarding needs.
type lastfmAuther interface {
	GetToken() (string, error)
	AuthorizeURL(token string) string
	GetSession(token string) (string, error)
}

// lastfmAuth opens the authorize page and polls for the session key until it
// shows up or the context runs out; an open error is ignored, the browser may
// not come up.
func lastfmAuth(ctx context.Context, c lastfmAuther, open func(string) error, every time.Duration) (string, error) {
	token, err := c.GetToken()
	if err != nil {
		return "", err
	}
	_ = open(c.AuthorizeURL(token))
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-tick.C:
			if session, err := c.GetSession(token); err == nil {
				return session, nil
			}
		}
	}
}

func stageTick() tea.Cmd {
	return tea.Tick(time.Second/30, func(t time.Time) tea.Msg { return stageTickMsg(t) })
}

// stageWake starts the 30 fps chain while the screen is open; glowTick calls it
// every 100 ms, the ticking flag keeps the chain from multiplying.
func (m *Model) stageWake() tea.Cmd {
	s := m.vibeAIP.m
	if s.ticking {
		return nil
	}
	s.ticking = true
	s.last = time.Now()
	return stageTick()
}
