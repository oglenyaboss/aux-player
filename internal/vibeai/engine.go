package vibeai

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/oglenyaboss/aux-player/internal/vibeai/llm"
	"github.com/oglenyaboss/aux-player/internal/vibeai/memory"
)

type Config struct {
	AppleDeveloperToken string
	AppleUserToken      string
	Storefront          string
	LastfmKey           string // empty → similar_artists and tags answer with an error, the agent still works
	LLM                 llm.Config
	Tokens              llm.Tokens       // a subscription sign-in instead of an API key
	OnLimits            func(llm.Limits) // usage headers from the subscription client
	MemoryPath          string           // memory file
	CacheDir            string           // library and Favorites cache
	RunsDir             string           // session logs; "" — do not write
	AutoMixDebug        io.Writer
	SignalsPath         string // signals log; "" — in memory only
	CacheMaxAge         time.Duration
	PortionSize         int
	ContextLimit        int
	Lang                string
	// LoadLibrary, when set, serves the library and Favorites instead of the
	// agent's own cache in CacheDir.
	LoadLibrary func(ctx context.Context) (library, favorites []Song, err error)
}

type Track struct {
	ID, Artist, Title, Album, Year, ArtworkURL, Why string
	Released                                        string
	DurationMs                                      int
	Favorite                                        bool
	BPM                                             float64 // cached tempo; zero means unknown
	Energy                                          float64 // cached RMS level in dBFS; zero means unknown
}

// AutoMixContext is the immutable per-turn hint snapshot. The TUI builds it on
// its owner thread so a reused engine never keeps a previous turn's opt-in.
type AutoMixContext struct {
	Enabled          bool
	CurrentCatalogID string
	CacheDir         string
}

type Portion struct {
	Tracks   []Track
	Note     string
	Later    *Question
	Playlist *PlaylistPlan
}

type Engine struct {
	agent      *Agent
	session    *Session
	sig        *Signals
	mem        *memory.Store
	log        *runLog
	api        *appleAPI
	cfg        Config
	query      string
	label      string
	start      time.Time
	sessionID  string
	turns      int
	portions   [][]Track
	replies    []reply
	asked      []string
	skipped    []string
	laterAsked bool
	spent      tokenTally
	delivered  int
	announced  int
	changed    []string
	outcomes   map[string]Outcome
	notes      []string
}

type reply struct {
	after int
	text  string
}

func (c Config) Validate() error {
	if c.AppleDeveloperToken == "" || c.AppleUserToken == "" {
		return errors.New("vibe: no Apple tokens — sign in to Apple Music")
	}
	if c.LLM.APIKey == "" && c.Tokens == nil {
		return errors.New("vibe: no LLM key (choose a provider in the settings)")
	}
	return nil
}

// newChatter builds the client the agent talks to: a subscription sign-in speaks the
// Responses API, a stored key the OpenAI-compatible chat API.
func newChatter(cfg Config) chatter {
	h := &http.Client{Timeout: 120 * time.Second}
	if cfg.Tokens != nil {
		return llm.NewResponses(cfg.LLM, cfg.Tokens, h, cfg.OnLimits)
	}
	return llm.New(cfg.LLM, h)
}

func Start(ctx context.Context, cfg Config, ui UI) (*Engine, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if cfg.Storefront == "" {
		cfg.Storefront = "us"
	}
	if cfg.CacheMaxAge == 0 {
		cfg.CacheMaxAge = defaultCacheMaxAge
	}
	if cfg.PortionSize == 0 {
		cfg.PortionSize = 5
	}
	api := &appleAPI{http: &http.Client{Timeout: 30 * time.Second}, dev: cfg.AppleDeveloperToken, user: cfg.AppleUserToken}
	var progress func(string)
	if ui != nil {
		progress = ui.Progress
	}
	var library, favs []Song
	var err error
	if cfg.LoadLibrary != nil {
		library, favs, err = cfg.LoadLibrary(ctx)
	} else {
		library, favs, err = loadCaches(ctx, api, cfg.CacheDir, cfg.CacheMaxAge, progress)
	}
	if err != nil {
		return nil, err
	}
	lfm := &lastfmClient{http: api.http, key: cfg.LastfmKey}
	mem, err := memory.Open(cfg.MemoryPath, memory.DefaultLimit)
	if err != nil {
		return nil, err
	}
	sig, err := OpenSignals(cfg.SignalsPath)
	if err != nil {
		return nil, err
	}
	session := NewSession(library, favs, cfg.PortionSize)
	start := time.Now()
	e := &Engine{
		session:   session,
		mem:       mem,
		sig:       sig,
		log:       &runLog{},
		api:       api,
		cfg:       cfg,
		start:     start,
		sessionID: start.Format(time.RFC3339Nano),
	}
	session.SetSignals(sig, e.sessionID)
	e.agent = NewAgent(newChatter(cfg), &liveBackend{api: api, lfm: lfm, sf: cfg.Storefront}, session, mem, ui, e.log, favs, cfg.Lang)
	e.agent.ContextLimit = cfg.ContextLimit
	if e.agent.ContextLimit <= 0 {
		e.agent.ContextLimit = 200000
	}
	e.agent.State = e.history
	return e, nil
}

// SetLLM swaps the chatter of a running session when the listener changed the agent
// settings; an unchanged agent keeps its client, and the session itself stays.
func (e *Engine) SetLLM(c Config) {
	if c.LLM == e.cfg.LLM && c.Tokens == e.cfg.Tokens {
		return
	}
	e.agent.LLM = newChatter(c)
	e.cfg.LLM, e.cfg.Tokens, e.cfg.OnLimits = c.LLM, c.Tokens, c.OnLimits
}

// ReloadMemory re-reads the memory file after an edit outside the engine (the
// settings overlay) and hands the fresh store to the agent.
func (e *Engine) ReloadMemory() error {
	if e == nil || e.cfg.MemoryPath == "" {
		return nil
	}
	mem, err := memory.Open(e.cfg.MemoryPath, memory.DefaultLimit)
	if err != nil {
		return err
	}
	e.mem = mem
	if e.agent != nil {
		e.agent.Memory = mem
	}
	return nil
}

// ReloadSignals re-reads the signals log after an edit outside the engine.
func (e *Engine) ReloadSignals() error {
	if e == nil || e.cfg.SignalsPath == "" {
		return nil
	}
	sig, err := OpenSignals(e.cfg.SignalsPath)
	if err != nil {
		return err
	}
	e.sig = sig
	return nil
}

func (e *Engine) Turn(ctx context.Context, text string) (Portion, error) {
	return e.TurnWithAutoMix(ctx, text, AutoMixContext{})
}

// TurnWithAutoMix runs one turn with cached transition hints scoped to it.
func (e *Engine) TurnWithAutoMix(ctx context.Context, text string, am AutoMixContext) (Portion, error) {
	meta := newTrackMetaLookup(am)
	if meta != nil {
		meta.measure = e.cfg.AutoMixDebug != nil
	}
	message := text
	if e.query == "" {
		e.query = text
		e.log.f("# vibe ask %s", text)
		e.log.f("time: %s", e.start.Format(time.RFC3339))
		e.log.f("memory at start: %d/%d", e.mem.Size(), e.mem.Limit)
		if block := globalBlock(e.sig.globalSkips()); block != "" {
			message += "\n\n" + block
		}
		if block := skippedBlock(e.sig.skippedElsewhere(e.sessionID)); block != "" {
			message += "\n\n" + block
		}
	} else {
		if text == "" {
			e.log.f("## listener: (stream)")
		} else {
			e.log.f("## listener: %s", text)
		}
		e.session.ResetPortion()
		tail := "Continue the stream: the next portion. Hold the core of the request. ▲ is the main referent, look for something close in sound; played through is a weak plus; move away from ▼ and skipped."
		if text != "" {
			tail = "New reply from the listener: \"" + text + "\". Take it into account in the next portion."
			e.session.ClearReserve()
		}
		if text == "" && len(e.skipped) >= 2 {
			tail += "\n\nSkipped since the last question: " + strings.Join(e.skipped, "; ") + ". If you see a fork — one played through, the other skipped — call ask_later: options are played-through tracks by their numbers above."
		}
		if e.delivered == 0 {
			message = e.history() + "\n\n" + tail
		} else if delta := e.renderDelta(); delta != "" {
			message = delta + "\n\n" + tail
		} else {
			message = tail
		}
		if text != "" {
			e.replies = append(e.replies, reply{after: len(e.portions), text: text})
		}
	}
	guidance := automixTurnGuidance(am, meta)
	if guidance != "" {
		message += "\n\n" + guidance
	}
	e.turns++
	history := make([]Track, 0)
	for _, p := range e.portions {
		history = append(history, p...)
	}
	e.agent.History = history
	turnStart := time.Now()
	entries, err := e.agent.turn(ctx, message, meta)
	turnDuration := time.Since(turnStart)
	if e.cfg.AutoMixDebug != nil && am.Enabled {
		var lookups, hits int
		var lookupTime time.Duration
		if meta != nil {
			lookups, lookupTime = len(meta.entries), meta.lookupTime
			for _, entry := range meta.entries {
				if entry.hit {
					hits++
				}
			}
		}
		_, _ = fmt.Fprintf(e.cfg.AutoMixDebug, "%s  [automix] picker turn=%d current_hint=%t cache_hits=%d cache_misses=%d cache_ms=%.3f turn_ms=%d selected=%d ok=%t\n",
			time.Now().Format("2006-01-02 15:04:05.000"), e.turns, guidance != "", hits, lookups-hits, float64(lookupTime)/float64(time.Millisecond), turnDuration.Milliseconds(), len(entries), err == nil)
	}
	e.spent.plus(e.agent.spent)
	if err != nil {
		return Portion{}, err
	}
	e.delivered++
	e.announced = len(e.portions)
	e.changed = nil
	e.outcomes = nil
	e.notes = nil
	if e.agent.Later != nil {
		e.skipped = nil
	}
	for _, r := range e.agent.Warmup {
		e.replies = append(e.replies, reply{after: 0, text: "to the question \"" + r.Question + "\" — " + r.Answer})
	}
	e.agent.Warmup = nil
	e.laterAsked = e.agent.Later != nil
	if e.laterAsked {
		e.asked = append(e.asked, e.agent.Later.Question)
	}
	e.log.f("## portion %d", e.turns)
	for _, en := range entries {
		e.log.f("%s — %s", en.Song.Artist, en.Song.Title)
	}
	tracks := toTracks(entries)
	copyCachedTrackMeta(tracks, meta)
	e.portions = append(e.portions, tracks)
	if e.agent.Note != "" {
		e.log.f("note: %s", e.agent.Note)
	}
	if e.agent.Later != nil {
		e.log.f("later question: %s %v", e.agent.Later.Question, e.agent.Later.Options)
	}
	e.log.f("turn total: steps %d, in %d, cached %s, out %d, reasoning %d, %.1f s",
		e.agent.spent.Steps, e.agent.spent.In, cachedText(e.agent.spent.Cached, e.agent.spent.CachedKnown),
		e.agent.spent.Out, e.agent.spent.Reasoning, turnDuration.Seconds())
	return Portion{Tracks: tracks, Note: e.agent.Note, Later: e.agent.Later, Playlist: e.session.Playlist()}, nil
}

func (e *Engine) DropLast() {
	if len(e.portions) == 0 {
		return
	}
	e.notes = append(e.notes, fmt.Sprintf("portion %d was dropped before it played: the listener replied", len(e.portions)))
	e.portions = e.portions[:len(e.portions)-1]
	if e.laterAsked {
		e.asked = e.asked[:len(e.asked)-1]
		e.laterAsked = false
	}
	e.session.DropLast()
	e.log.f("## portion %d dropped: listener reply", len(e.portions)+1)
}

func (e *Engine) Answer(q Question, raw string) {
	ans := resolveAnswer(q, raw)
	e.log.f("## listener answer: \"%s\" → %s", q.Question, ans)
	e.replies = append(e.replies, reply{after: len(e.portions), text: "to the question \"" + q.Question + "\" — " + ans})
	e.notes = append(e.notes, "answer to the question \""+q.Question+"\": "+ans)
}

func (e *Engine) NoteSaved(song Song, favorite bool) {
	alreadyFavorite := favorite && e.session.favs.Has(song)
	e.session.NoteSaved(song, favorite)
	where := "the library"
	if favorite {
		where = "Favorites"
	}
	e.notes = append(e.notes, fmt.Sprintf("saved to %s: %s — %s", where, song.Artist, song.Title))
	if favorite && !alreadyFavorite {
		e.agent.noteFavorite(song)
	}
}

// Label names the session in signals, playlist descriptions and the run log
// instead of its first request, which then only goes to the agent.
func (e *Engine) Label(name string) { e.label = name }

// name is what the session is called outside the agent's prompt.
func (e *Engine) name() string {
	if e.label != "" {
		return e.label
	}
	return e.query
}

// Served marks songs the listener already has queued: the picker does not offer them.
func (e *Engine) Served(songs []Song) { e.session.Give(songs) }

func (e *Engine) history() string {
	seeds := make([]string, 0, len(e.session.plan.Seeds))
	for _, sd := range e.session.plan.Seeds {
		seeds = append(seeds, sd.Artist+" ("+sd.Mode+")")
	}
	if len(seeds) == 0 {
		seeds = append(seeds, "none")
	}
	excl := e.session.plan.Exclusions
	if len(excl) == 0 {
		excl = append(excl, "none")
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Session: request \"%s\".\n", e.query)
	favMode := ""
	if e.session.plan.FromFavorites {
		favMode = "; favorites mode"
	}
	fmt.Fprintf(&b, "Plan is already set: referents: %s; exclusions: %s%s. set_plan — only if you change the direction.\n", strings.Join(seeds, ", "), strings.Join(excl, ", "), favMode)
	b.WriteString("Served (continuous numbering, as on the listener's screen):\n")
	n := 0
	for i, portion := range e.portions {
		fmt.Fprintf(&b, "Portion %d:\n", i+1)
		for _, t := range portion {
			n++
			fmt.Fprintf(&b, "%d. %s — %s — %s\n", n, t.Artist, t.Title, e.trackOutcome(t))
		}
	}
	if len(e.replies) > 0 {
		b.WriteString("Listener replies:\n")
		for _, r := range e.replies {
			fmt.Fprintf(&b, "- after portion %d: \"%s\"\n", r.after, r.text)
		}
	}
	if len(e.asked) > 0 {
		qs := make([]string, len(e.asked))
		for i, q := range e.asked {
			qs[i] = "\"" + q + "\""
		}
		fmt.Fprintf(&b, "Questions already asked (do not repeat): %s\n", strings.Join(qs, ", "))
	}
	if block := globalBlock(e.sig.globalSkips()); block != "" {
		b.WriteString("\n")
		b.WriteString(block)
	}
	if block := skippedBlock(e.sig.skippedElsewhere(e.sessionID)); block != "" {
		b.WriteString("\n")
		b.WriteString(block)
	}
	return strings.TrimSuffix(b.String(), "\n")
}

func (e *Engine) renderDelta() string {
	var b strings.Builder
	n := 0
	for i, portion := range e.portions {
		if i >= e.announced {
			fmt.Fprintf(&b, "Portion %d is served, numbered as on the listener's screen:\n", i+1)
		}
		for _, t := range portion {
			n++
			if i >= e.announced {
				fmt.Fprintf(&b, "%d. %s — %s\n", n, t.Artist, t.Title)
			}
		}
	}
	if len(e.changed) > 0 || len(e.notes) > 0 {
		b.WriteString("Since the last turn:\n")
		for _, id := range e.changed {
			fmt.Fprintf(&b, "- %s\n", e.changedLine(id))
		}
		for _, note := range e.notes {
			fmt.Fprintf(&b, "- %s\n", note)
		}
	}
	if ws := e.session.windowSummary(); ws != "" {
		b.WriteString(ws)
		b.WriteByte('\n')
	}
	return strings.TrimSuffix(b.String(), "\n")
}

func (e *Engine) changedLine(id string) string {
	n := 0
	for _, portion := range e.portions {
		for _, t := range portion {
			n++
			if t.ID != id {
				continue
			}
			return fmt.Sprintf("%d. %s — %s — %s", n, t.Artist, t.Title, e.trackOutcome(t))
		}
	}
	out := e.outcomes[id]
	return fmt.Sprintf("%s — %s — %s", out.Artist, out.Title, e.trackOutcome(Track{ID: id, Artist: out.Artist, Title: out.Title}))
}

func (e *Engine) trackOutcome(t Track) string {
	out := "not listened"
	if r, ok := e.sig.lastOutcome(e.sessionID, t.ID); ok {
		if r.Kind == "played" {
			out = "played through"
		} else {
			out = fmt.Sprintf("skipped at %d:%02d", r.PosSec/60, r.PosSec%60)
		}
	}
	switch e.sig.lastRating(e.sessionID, t.ID) {
	case "more":
		out += ", ▲ more of this"
	case "less":
		out += ", ▼ less of this"
	}
	return out
}

func globalBlock(stats []skipStat) string {
	if len(stats) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("Lasting skips from past sessions:")
	for _, st := range stats {
		fmt.Fprintf(&b, "\n- %s: early skips %d in %d sessions, played through %d", st.Artist, st.Early, st.Sessions, st.Played)
		if len(st.Queries) > 0 {
			qs := make([]string, len(st.Queries))
			for i, q := range st.Queries {
				qs[i] = "\"" + q + "\""
			}
			fmt.Fprintf(&b, "; queries: %s", strings.Join(qs, ", "))
		}
	}
	b.WriteString("\nIf they share a sound or a direction — write it to memory as one entry (memory_add or memory_replace), evidence — these numbers. Do not write about single artists to memory.")
	return b.String()
}

func skippedBlock(songs []Song) string {
	if len(songs) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("In past sessions the listener dropped these before the middle:")
	idx := make(map[string]int, len(songs))
	artists := make([]string, 0, len(songs))
	titles := make([][]string, 0, len(songs))
	for _, s := range songs {
		i, ok := idx[s.Artist]
		if !ok {
			i = len(artists)
			idx[s.Artist] = i
			artists = append(artists, s.Artist)
			titles = append(titles, nil)
		}
		titles[i] = append(titles[i], s.Title)
	}
	for i, artist := range artists {
		fmt.Fprintf(&b, "\n- %s: %s", artist, strings.Join(titles[i], ", "))
	}
	return b.String()
}

func (e *Engine) Record(outs []Outcome) error {
	for _, out := range outs {
		if out.Kind == "skip_early" || out.Kind == "skip_mid" {
			e.skipped = append(e.skipped, out.Artist+" — "+out.Title)
		}
	}
	now := time.Now()
	recs := make([]signalRec, 0, len(outs))
	for _, out := range outs {
		switch out.Kind {
		case "played", "skip_early", "skip_mid", "more", "less", "rate_clear":
			e.noteChanged(out)
		default:
			continue
		}
		if e.sig == nil {
			continue
		}
		e.log.f("signal: %s — %s: %s %d/%d s", out.Artist, out.Title, out.Kind, out.PosSec, out.DurSec)
		recs = append(recs, signalRec{
			Time:    now,
			Session: e.sessionID,
			Query:   e.name(),
			Kind:    out.Kind,
			ID:      out.ID,
			Artist:  out.Artist,
			Title:   out.Title,
			PosSec:  out.PosSec,
			DurSec:  out.DurSec,
		})
	}
	if e.sig == nil {
		return nil
	}
	return e.sig.append(recs...)
}

func (e *Engine) noteChanged(out Outcome) {
	if e.outcomes == nil {
		e.outcomes = make(map[string]Outcome)
	}
	if _, ok := e.outcomes[out.ID]; !ok {
		e.changed = append(e.changed, out.ID)
	}
	e.outcomes[out.ID] = out
}

func (e *Engine) MemorySize() (used, limit int) {
	return e.mem.Size(), e.mem.Limit
}

func trackIDs(tracks []Track) []string {
	ids := make([]string, 0, len(tracks))
	for _, t := range tracks {
		ids = append(ids, t.ID)
	}
	return ids
}

func (e *Engine) SavePlaylist(ctx context.Context, name, description string, tracks []Track) (playlistID string, err error) {
	if description == "" {
		description = "AUX · «" + e.name() + "»"
	}
	id, err := createPlaylist(ctx, e.api, name, description, trackIDs(tracks))
	if err != nil {
		return "", err
	}
	e.log.f("playlist: %s (%d tracks)", name, len(tracks))
	return id, nil
}

func (e *Engine) AppendPlaylist(ctx context.Context, playlistID string, tracks []Track) error {
	if err := addToPlaylist(ctx, e.api, playlistID, trackIDs(tracks)); err != nil {
		return err
	}
	e.log.f("playlist +%d", len(tracks))
	return nil
}

func (e *Engine) Close() (logPath string, err error) {
	e.log.f("memory at end: %d/%d", e.mem.Size(), e.mem.Limit)
	e.log.f("session total: steps %d, in %d, cached %s, out %d, reasoning %d, wall %d s, compactions %d",
		e.spent.Steps, e.spent.In, cachedText(e.spent.Cached, e.spent.CachedKnown),
		e.spent.Out, e.spent.Reasoning, int(time.Since(e.start).Seconds()), e.agent.compactions)
	if e.cfg.RunsDir == "" {
		return "", nil
	}
	return e.log.save(e.cfg.RunsDir, e.name(), e.start)
}

func toTrack(en Entry) Track {
	return Track{
		ID:         en.Song.ID,
		Artist:     en.Song.Artist,
		Title:      en.Song.Title,
		Album:      en.Song.Album,
		Year:       en.Song.Year,
		Released:   en.Song.Released,
		ArtworkURL: en.Song.ArtworkURL,
		DurationMs: en.Song.DurationMs,
		Why:        en.Why,
		Favorite:   en.Favorite,
	}
}

func toTracks(entries []Entry) []Track {
	out := make([]Track, 0, len(entries))
	for _, en := range entries {
		out = append(out, toTrack(en))
	}
	return out
}

func copyCachedTrackMeta(tracks []Track, meta *trackMetaLookup) {
	if meta == nil {
		return
	}
	for i := range tracks {
		if m, ok := meta.peek(tracks[i].ID); ok {
			tracks[i].BPM, tracks[i].Energy = m.BPM, m.Energy
		}
	}
}
