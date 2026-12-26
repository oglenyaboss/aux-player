// Package stage draws the AUX screen: onboarding, the agent at work and the player, as a scene with motion.
package stage

import (
	"fmt"
	"image"
	"math"
	"math/rand"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// Track is one song on the screen; Key is its identity for the queue, ArtworkKey
// the identity of the cover it shares with other tracks of one album.
type Track struct {
	ID, Artist, Title, Why string
	Album                  string
	ArtworkKey             string
	Released               string  // release date as Apple gives it: "2020-12-25"
	Dur                    float64 // seconds
}

// Key: ID when set, otherwise Artist + " " + Title. Queue slots and egg rules are keyed by it.
func (t Track) Key() string {
	if t.ID != "" {
		return t.ID
	}
	return t.Artist + " " + t.Title
}

// coverKey is the key of the artwork to draw: an album's row key when the track
// belongs to one with known artwork, its own key otherwise.
func (t Track) coverKey() string {
	if t.ArtworkKey != "" {
		return t.ArtworkKey
	}
	return t.Key()
}

// Question is a warm-up card or a mid-stream toast question.
type Question struct {
	Title       string
	Options     []string // choice question
	Tracks      []Track  // option tracks of a card with covers, parallel to Options
	Scale       bool
	Left, Right string // scale ends
	Def         int    // default option index, or default scale step
	Steps       int    // scale length, 0 = 5
	Chip        string // short label of the answer chip
}

// scaleSteps is the length of the scale: 5 when Steps is unset or unusable.
func (q Question) scaleSteps() int {
	if q.Steps < 2 {
		return 5
	}
	return q.Steps
}

func (q Question) trackCard() bool {
	return !q.Scale && len(q.Tracks) > 0 && len(q.Tracks) == len(q.Options)
}

// Chip is one plan word on the top line: Token is the query word it grew from, Label what is drawn.
type Chip struct{ Token, Label string }

// Action is what the screen sends to the host through Options.OnAction.
type Action any

// Query is the line typed on the intro input, sent on enter.
type Query struct{ Text string }

// Answers carries one entry per warm-up card: the option or scale step picked, 1..N;
// "all" for the all-of-them answer on a track card; an empty string means the default answer.
type Answers struct{ Raw []string }

// Say is a line typed after "/" in the player.
type Say struct{ Text string }

// NewStream is a line typed after "r" in the player: a fresh stream gathered
// beside the one playing, swapped in when its first portion is ready.
type NewStream struct{ Text string }

// StopGathering drops the new stream being gathered, from the action list.
type StopGathering struct{}

// LaterPick is the 1-based option picked in the mid-stream question.
type LaterPick struct{ N int }

// Rate is the + / - gesture; - sends it after the 0.35s gesture window.
type Rate struct{ Up bool }

// Save is the w key: the host writes the queue as a playlist and answers via Toast.
type Save struct{}

// Listen is enter on a finished playlist: the host plays the side.
type Listen struct{}

// SaveTrack is the l / f key: the host saves the track with ID, or the playing track when ID is empty.
type SaveTrack struct {
	ID        string
	Favorites bool
}

// QueuePlay is enter on the queue cursor row: the host plays Index, whose
// playback ID is ID.
type QueuePlay struct {
	Index int
	ID    string
}

// QueueRemove is d on the queue cursor row: the host removes Index, whose
// playback ID is ID.
type QueueRemove struct {
	Index int
	ID    string
}

// ConnectApple is enter on the Apple Music step: the host signs the user in in the browser.
type ConnectApple struct{}

// ConnectLastfm is enter on the Last.fm step; Key and Secret are set when the step asked for them.
type ConnectLastfm struct{ Key, Secret string }

// LoadModels is the agent key confirmed: the host fetches the provider's models;
// Key "" means the stored key of that provider.
type LoadModels struct{ Provider, URL, Key string }

// Setup is what the onboarding settled, sent once when the needle drops.
type Setup struct {
	Lang     string // "ru" or "en"
	Provider string // provider id; "" when no model was picked
	URL      string // agent API base URL with scheme
	Key      string
	Model    string
	Effort   string // "low", "medium", "high"; "" when the model has no effort step
	Lastfm   bool   // Last.fm connected (not skipped)
}

// Quit is esc / q where the screen used to quit the program.
type Quit struct{}

// Restart is the r key.
type Restart struct{}

// Settings is tab on the intro: the host opens the settings overlay with OpenSettings.
type Settings struct{}

// AgentSet is the settings' change of the agent: Key "" keeps the stored key,
// Model "" keeps the stored model and effort.
type AgentSet struct{ Provider, URL, Key, Model, Effort string }

// AgentForget drops the stored key of the provider.
type AgentForget struct{ Provider string }

// LangSet is the language switch of the settings: "ru" or "en".
type LangSet struct{ Lang string }

// Eggs is the easter-eggs switch in the settings: On false turns every egg off.
type Eggs struct{ On bool }

// AppleSignOut drops the Apple Music sign-in; the host quits aux.
type AppleSignOut struct{}

// LastfmDisconnect drops the Last.fm session.
type LastfmDisconnect struct{}

// DiscordSet switches Discord Rich Presence.
type DiscordSet struct{ On bool }

// AutoMixSet switches the AutoMix preference; the host ignores it when the
// active player backend cannot run AutoMix.
type AutoMixSet struct{ On bool }

// LoadMemory is enter on the memory row of the settings: the host reads the picker
// agent's memory and answers with SetMemory.
type LoadMemory struct{}

// MemoryAdd is a new line typed into the memory sub-screen.
type MemoryAdd struct{ Text string }

// MemoryEdit is a changed line of the memory sub-screen, Index as SetMemory listed it.
type MemoryEdit struct {
	Index int
	Text  string
}

// MemoryDelete drops the memory line at Index, as SetMemory listed it.
type MemoryDelete struct{ Index int }

// LoadRated is enter on the ratings row of the settings: the host reads the liked and
// disliked tracks and answers with SetRated.
type LoadRated struct{}

// RatedSet moves a track between liked ("more") and disliked ("less"), or clears the
// rating with Kind "rate_clear".
type RatedSet struct{ ID, Artist, Title, Kind string }

// Phase is what the screen currently draws.
type Phase int

const (
	PhIntro   Phase = iota // the AUX logo and the clear input
	PhLaunch               // the input scatters into chips, the agent orb appears
	PhAsk                  // warm-up cards
	PhScan                 // the candidate stream and the slots
	PhDone                 // the portion is ready, on the way to the player
	PhPlay                 // the player
	PhOnboard              // the first-run onboarding
)

const (
	phIntro   = PhIntro
	phLaunch  = PhLaunch
	phAsk     = PhAsk
	phScan    = PhScan
	phDone    = PhDone
	phPlay    = PhPlay
	phOnboard = PhOnboard
)

// Options wires the screen to its host.
type Options struct {
	Onboard       bool                      // start with the first-run onboarding
	SelfPlay      bool                      // no player behind the screen: the stage itself skips, seeks and moves on at track end
	Hook          func(dt float64)          // called at the start of every Step, where drive() used to be called
	OnAction      func(Action)              // called synchronously, inside Key or Step
	Example       func() string             // hint under the input; enter on an empty input sends it as the query
	Chips         func(query string) []Chip // plan chips for a query; nil result → words of the query
	Connected     [3]bool                   // steps already connected: 0 Apple Music, 1 agent, 2 Last.fm
	LastfmAskKeys bool                      // the Last.fm app key or secret is missing: the Last.fm step asks for both
	LastfmKey     string                    // the Last.fm API key already known, prefilled in that field
	NoEggs        bool                      // no easter eggs
	NoAgent       bool                      // no agent key: the intro and the palette open the agent step of the onboarding
	Slots         int                       // tracks on side A in the scan; 0 means 20
	MusicStyle    string                    // the look of the music screen: "palette" (default), "drawer" or "full"
}

type chip struct {
	label string
	born  float64
}

type cand struct {
	tr      Track
	ok      bool
	reason  string
	born    float64 // stepped on stage
	verdict float64 // seconds after born the verdict lands
	decided float64
	leave   float64 // steps off stage
	pace    float64 // its timeline runs this many times faster than nominal, queue permitting
	slot    int     // side A row it went into, -1 for none
}

type slot struct {
	tr     Track
	fillAt float64
	landAt float64 // the record lands in its side A row
}

type nextState int

const (
	nextOff nextState = iota
	nextGathering
	nextReady
	nextFailed
)

type nextPortion struct {
	state  nextState
	reply  string
	tracks []Track
	born   []float64
	gone   []Track
	goneAt float64
	at     float64
}

type toast struct {
	text   string
	q      *Question
	born   float64
	x      spring
	picked int
	pickT  float64
	ttl    float64
}

type Model struct {
	w, h   int
	t, pt  float64
	dt     float64
	ph     Phase
	th, to theme
	dim    spring
	bloom  float64

	input []rune
	query string
	err   string
	chips []chip
	parts []*particle
	logo  []*particle
	ob    *onboard
	o     Options

	qi            int
	qT            float64
	sel, knob     spring
	selIdx, knobI int
	answered      bool
	ansT          float64
	ansFree       bool
	cardTyping    bool
	cardText      []rune
	warmups       []Question
	raw           []string

	cands     []*cand
	inbox     []*cand
	status    string
	journal   []journalLine
	spin      float64
	spinV     float64
	seatKey   string  // the record on the platter, "" for none
	seatSpin  float64 // platter angle when it was put on
	thinking  bool
	launchOut float64
	slots     []*slot
	filled    int
	checked   int
	rejected  int
	doneAt    float64
	portionNo int

	note      string
	portion   []Track
	confirmed []Track
	pDone     bool
	playlist  bool
	savedLine string

	snap   *fb
	transT float64

	queue    []Track
	cur      int
	qsel     int // queue cursor row, -1 for none; absolute, so it stays on its track as playback moves
	prev     int
	trackT   float64
	pos      float64
	playing  bool
	mixing   bool
	mixAt    float64
	pause    float64 // 0 playing … 1 paused: the play screen fades to black
	idleT    float64 // seconds the player has not been playing; a gap between tracks stays lit
	nowKey   string
	nowPos   float64
	skipT    float64
	skipArm  int // how many times the minus timer was armed; a host tells an arming key from a passing one
	eggDone  bool
	likeT    float64
	queueT   float64
	toasts   []*toast
	typing   bool
	lastShot *fb
	help     bool
	helpSel  int
	quitArm  bool
	quitAt   float64
	quitWall time.Time
	ly       lyricsView
	settings *settingsUI

	recent []Track

	mu   music
	held []string

	covers     map[string]image.Image
	pix        map[string]*pixgrid
	themes     map[string]theme
	coverOrder []string        // the covers in the order they arrived, oldest first
	coverAsked map[string]bool // keys already asked for through WantedCovers
	coverWant  []string        // keys drawn without a cover since the last WantedCovers

	eggMemo map[string]*egg // eggOf runs the egg rules once per track key

	titleBox   image.Rectangle // where the title sits on the player, in pixels; set by every play frame
	barBox     image.Rectangle // where the progress bar sits, in cells; set by every play frame
	next       nextPortion     // the portion the agent is picking after the current one
	freshOn    bool            // a new stream is gathering beside the playing one
	freshReply string
	playedOK   bool // the host confirmed a pick of the open portion is playing

	dstep int
}

// New builds the screen; call SetCover for each cover before the first frame.
func New(o Options) *Model {
	m := &Model{w: 160, h: 45, th: night, to: night, o: o,
		covers: map[string]image.Image{}, pix: map[string]*pixgrid{}, themes: map[string]theme{},
		coverAsked: map[string]bool{}, eggMemo: map[string]*egg{}}
	m.dim = spring{x: 1, to: 1}
	m.reset()
	if o.Onboard {
		m.ph, m.ob = PhOnboard, newOnboard()
		m.ob.lfKey = []rune(m.o.LastfmKey)
	}
	return m
}

// Onboard reopens the onboarding over the intro; connected marks the steps it closes by itself.
func (m *Model) Onboard(connected [3]bool) {
	m.reset()
	m.o.Connected = connected
	m.ph, m.ob = PhOnboard, newOnboard()
	m.ob.lfKey = []rune(m.o.LastfmKey)
	m.ob.eggsAsk, m.ob.eggsOn = true, !m.o.NoEggs
}

// OnboardAgent opens the onboarding on the agent step over whatever is on screen and
// returns to it after the needle; the steps before it are already done.
func (m *Model) OnboardAgent() {
	m.ob = newOnboard()
	m.ob.t = obReady - 0.8
	m.ob.langDone = true
	m.ob.eggsAsk = false
	m.ob.step = 1
	m.ob.done[0] = 0
	m.ob.agentOnly = true
	m.ob.back = m.ph
	m.ob.lfKey = []rune(m.o.LastfmKey)
	m.ph = PhOnboard
}

func (m *Model) reset() {
	*m = Model{w: m.w, h: m.h, th: night, to: night, o: m.o, covers: m.covers,
		recent: m.recent, mu: m.mu, held: m.held, pix: m.pix, themes: m.themes, eggMemo: m.eggMemo,
		coverOrder: m.coverOrder, coverAsked: m.coverAsked, ly: lyricsView{gen: m.ly.gen, precise: m.ly.precise},
		dim: spring{x: 1, to: 1}, portionNo: 1, qsel: -1}
	m.mu.shut = false
	m.slots = make([]*slot, m.portionSize())
	for i := range m.slots {
		m.slots[i] = &slot{fillAt: -1}
	}
	m.buildLogo()
	if m.mu.open && m.musicStyle() == musicStylePalette {
		m.dim.to = musicPaletteDim
	}
}

func (m *Model) portionSize() int {
	if m.o.Slots > 0 {
		return m.o.Slots
	}
	return 20
}

func (m *Model) setPhase(p Phase) { m.ph, m.pt, m.dstep = p, 0, 0 }

func (m *Model) send(a Action) {
	if m.o.OnAction != nil {
		m.o.OnAction(a)
	}
}

// SetSize is the window resize: new size and the logo rebuilt for it; a same-size
// call does nothing, a host may call it on every frame.
func (m *Model) SetSize(w, h int) {
	if w == m.w && h == m.h {
		return
	}
	m.w, m.h = w, h
	m.lyricsResized()
	m.buildLogo()
	if m.mu.open && m.musicStyle() != musicStyleFull {
		m.mlSettle()
		m.mlClampGrid()
	}
}

// Step moves the scene one tick; the host's Hook runs where drive() used to run.
func (m *Model) Step(dt float64) {
	m.dt = dt
	m.t += dt
	m.pt += dt
	if m.o.Hook != nil {
		m.o.Hook(dt)
	}
	m.th = m.th.lerp(m.to, 1-math.Exp(-dt*2.2))
	m.dim.step(dt)
	m.bloom *= math.Exp(-dt * 4)
	m.sel.step(dt)
	m.knob.step(dt)
	for _, t := range m.toasts {
		t.x.step(dt)
	}
	alive := m.parts[:0]
	for _, p := range m.parts {
		if p.step(dt) {
			alive = append(alive, p)
		}
	}
	m.parts = alive
	for _, p := range m.logo {
		if !p.home {
			p.step(dt)
		}
	}
	if m.snap != nil {
		m.transT += dt
		if m.transT > 1.1 {
			m.snap = nil
		}
	}

	switch m.ph {
	case PhOnboard:
		m.onboardStep(dt)
	case PhLaunch:
		if m.launchOut < 0 && m.pt > 1.85 && (len(m.warmups) > 0 || len(m.inbox) > 0 || m.pDone) {
			m.launchOut = m.pt
		}
		if m.launchOut >= 0 && m.pt > m.launchOut+0.25 {
			if len(m.warmups) > 0 {
				m.startAsk(0)
			} else {
				m.dim.to = 1
				m.setPhase(PhScan)
				m.thinking = true
			}
		}
	case PhAsk:
		m.qT += dt
		if m.answered {
			m.ansT += dt
			if m.ansT > 0.8 {
				if m.qi+1 < len(m.warmups) {
					m.startAsk(m.qi + 1)
				} else {
					m.send(Answers{Raw: m.raw})
					m.dim.to = 1
					m.setPhase(PhScan)
					m.thinking = true
				}
			}
		}
	case PhScan:
		m.spinStep(dt)
		m.scanStep(dt)
	case PhDone:
		m.spinStep(dt)
		m.scanStep(dt)
		if m.pt > 3.2 && !m.playlist {
			m.toPlay()
		}
	case PhPlay:
		m.playStep(dt)
	}
	if m.settings != nil && m.settings.form != nil {
		m.settings.form.step(dt)
	}
	m.musicStep()
}

// ---------- host side ----------

// SetCover stocks a cover for the track key and invalidates its thumbnails and theme;
// for the track that is playing the theme is derived again at once. Past coverCap
// covers the oldest ones leave, never the keys the queue still plays.
func (m *Model) SetCover(key string, img image.Image) {
	m.covers[key] = img
	if !slices.Contains(m.coverOrder, key) {
		m.coverOrder = append(m.coverOrder, key)
	}
	for k := range m.pix {
		if k == key || strings.HasPrefix(k, key+"|") {
			delete(m.pix, k)
		}
	}
	delete(m.themes, key)
	m.evictCovers()
	if m.ph == PhPlay && len(m.queue) > 0 && key == m.curTrack().coverKey() {
		m.to = m.themeFor(*m.curTrack())
	}
}

// WantedCovers returns the keys drawn without a cover since the last call, in draw order.
func (m *Model) WantedCovers() []string {
	keys := m.coverWant
	m.coverWant = nil
	return keys
}

// Ask hands over the warm-up cards; the flow asks them when it reaches that point,
// and straight away if the stream is already running. In the player the defaults
// answer for the agent, and the host learns about it from the empty Answers.
func (m *Model) Ask(qs []Question) {
	if len(qs) == 0 {
		return
	}
	if m.ph == PhPlay {
		m.send(Answers{Raw: make([]string, len(qs))})
		m.say(tr("агент спросил — оставил по умолчанию", "the agent asked — kept the defaults"))
		return
	}
	m.warmups = qs
	m.raw = nil
	if m.ph == PhScan {
		m.startAsk(0)
	}
}

// Candidate queues one audition; a rejected one only visits with its reason. In the
// player phase the candidates of the coming portions are ignored — they land via
// PortionDone. The scan takes them on stage one at a time.
func (m *Model) Candidate(t Track, ok bool, reason string) {
	if m.ph == PhPlay {
		return
	}
	m.inbox = append(m.inbox, &cand{tr: t, ok: ok, reason: reason, decided: -1, slot: -1})
}

// SetThinking shows or hides the "agent is looking" line.
func (m *Model) SetThinking(on bool) { m.thinking = on }

// Progress shows what the agent is busy with: the line replaces the standing hint
// while the screen waits.
func (m *Model) Progress(line string) {
	m.status = strings.TrimSpace(line)
	m.thinking = true
	if m.status == "" || len(m.journal) > 0 && m.journal[len(m.journal)-1].text == m.status {
		return
	}
	m.journal = append(m.journal, journalLine{text: m.status, at: m.t})
	if len(m.journal) > 12 {
		m.journal = m.journal[1:]
	}
}

// NextGathering opens the next portion: the agent is picking it now, reply is the owner's
// words it rebuilds for, empty for the standing flow.
func (m *Model) NextGathering(reply string) { m.nextGathering(reply, false) }

func (m *Model) NextGatheringFresh(reply string) { m.nextGathering(reply, true) }

func (m *Model) nextGathering(reply string, fresh bool) {
	if fresh {
		m.freshOn, m.freshReply = true, strings.TrimSpace(reply)
		m.status = ""
		return
	}
	if len(m.next.tracks) > 0 {
		m.next.gone, m.next.goneAt = m.next.tracks, m.t
	}
	m.next.tracks, m.next.born = nil, nil
	m.next.state = nextGathering
	m.next.reply = strings.TrimSpace(reply)
	m.next.at = m.t
	m.status = ""
}

// NextPick adds one track the agent has taken for the next portion; a duplicate or
// one over the portion size is dropped.
func (m *Model) NextPick(t Track) {
	if m.next.state != nextGathering || len(m.next.tracks) >= m.portionSize() {
		return
	}
	for _, q := range m.next.tracks {
		if q.Key() == t.Key() {
			return
		}
	}
	m.next.tracks = append(m.next.tracks, t)
	m.next.born = append(m.next.born, m.t)
}

// NextReady: the portion is gathered and waits for the queue; tracks keeps the reveal
// time of the ones already shown.
func (m *Model) NextReady(tracks []Track) {
	if len(tracks) > m.portionSize() {
		tracks = tracks[:m.portionSize()]
	}
	born := make([]float64, len(tracks))
	for i, tr := range tracks {
		born[i] = m.t
		for j, q := range m.next.tracks {
			if q.Key() == tr.Key() {
				born[i] = m.next.born[j]
				break
			}
		}
	}
	m.next.tracks, m.next.born = append([]Track(nil), tracks...), born
	m.next.state = nextReady
	m.next.at = m.t
}

// NextFailed: the turn fell through and no next portion is coming.
func (m *Model) NextFailed() {
	if len(m.next.tracks) > 0 {
		m.next.gone, m.next.goneAt = m.next.tracks, m.t
	}
	m.next.tracks, m.next.born = nil, nil
	m.next.state = nextFailed
	m.next.at = m.t
}

// NextClear drops the next portion: it has gone to the queue or the flow has stopped.
func (m *Model) NextClear() { m.next = nextPortion{} }

// NextGatheringClear drops a still-gathering marker (its turn was
// cancelled); a ready portion keeps its line.
func (m *Model) NextGatheringClear() {
	if m.next.state == nextGathering {
		m.next = nextPortion{}
	}
}

// NextFreshClear drops the fresh gathering status; the old next portion is untouched.
func (m *Model) NextFreshClear() { m.freshOn, m.freshReply = false, "" }

// MinusArmed reports whether the minus gesture timer is running and how
// many times it was armed.
func (m *Model) MinusArmed() (bool, int) { return m.skipT > 0, m.skipArm }

// PortionDone ends the portion: note is spoken when it lands, tracks becomes the player
// queue. In the player it only tops the queue up with the tracks it doesn't have yet.
func (m *Model) PortionDone(tracks []Track, note string) {
	if m.ph == PhIntro {
		return
	}
	if m.ph == PhPlay {
		if len(tracks) > 0 {
			m.queue = append(m.queue, tracks...)
			m.queueT = m.t
			m.say(fmt.Sprintf(tr("+%d в очереди", "+%d queued"), len(tracks)))
		}
		return
	}
	m.note = note
	m.portion = append([]Track(nil), tracks...)
	m.pDone = true
}

// SetPortionPlayed records that the host confirmed a pick of the portion
// being gathered from the intro is playing: esc then opens the player on
// the picks so far instead of cancelling back to the intro.
func (m *Model) SetPortionPlayed() { m.playedOK = true }

func (m *Model) ClearPortionPlayed() { m.playedOK = false }

// SetPortion records the accepted picks of the open portion, so opening the
// player on them needs no scan state.
func (m *Model) SetPortion(cards []Track) { m.portion = append([]Track(nil), cards...) }

// AppendQueueCards adds cards to the player queue while it is on screen.
func (m *Model) AppendQueueCards(cards []Track) {
	if m.ph != PhPlay {
		return
	}
	m.queue = append(m.queue, cards...)
	m.queueT = m.t
}

// OpenPortionCards opens the player on cards without the scan in between.
func (m *Model) OpenPortionCards(cards []Track) {
	if len(cards) == 0 {
		return
	}
	m.portion = append([]Track(nil), cards...)
	m.playedOK = false
	if m.ph != PhPlay {
		m.toPlay()
	}
}

// PlaylistMode grows side A to the playlist size; the filled rows keep their tracks.
func (m *Model) PlaylistMode(size int) {
	m.playlist = true
	for len(m.slots) < size {
		m.slots = append(m.slots, &slot{fillAt: -1})
	}
}

// PlaylistSaved is the save status drawn on the done screen of a playlist.
func (m *Model) PlaylistSaved(line string) {
	m.savedLine = line
	if m.ph == PhPlay {
		m.say(line)
	}
}

func (m *Model) ClearLater() {
	var kept []*toast
	for _, t := range m.toasts {
		if t.q == nil {
			kept = append(kept, t)
		}
	}
	m.toasts = kept
}

// AskLater pops a toast question; a newer question replaces an unanswered one;
// an unanswered question leaves after 45 s.
func (m *Model) AskLater(q Question) {
	if t := m.laterToast(); t != nil {
		if t.picked < 0 {
			t.x.to = 80
		} else {
			return
		}
	}
	m.toasts = append(m.toasts, &toast{q: &q, born: m.t, x: spring{x: 70}, picked: -1, ttl: 45})
}

// Ahead lists the keys of the tracks queued after the current one.
func (m *Model) Ahead() []string {
	var out []string
	for i := m.cur + 1; i < len(m.queue); i++ {
		out = append(out, m.queue[i].Key())
	}
	return out
}

// SetAhead puts those tracks after the current one, in this order, and starts the queue ripple.
func (m *Model) SetAhead(keys []string) {
	rest := append([]Track(nil), m.queue[m.cur+1:]...)
	used := make([]bool, len(rest))
	out := make([]Track, 0, len(rest))
	for _, k := range keys {
		for j, tr := range rest {
			if !used[j] && tr.Key() == k {
				used[j] = true
				out = append(out, tr)
				break
			}
		}
	}
	for j, tr := range rest {
		if !used[j] {
			out = append(out, tr)
		}
	}
	copy(m.queue[m.cur+1:], out)
	m.queueT = m.t
}

// QueueTracks is a copy of the screen's queue.
func (m *Model) QueueTracks() []Track { return append([]Track(nil), m.queue...) }

// PortionTracks is a copy of the queue the screen is scanning toward play;
// before the player opens it holds the cards SetQueue recorded.
func (m *Model) PortionTracks() []Track { return append([]Track(nil), m.portion...) }

// QueueKeysMatch reports whether the screen's queue (or the portion
// scanning toward play) already holds exactly these track keys, in order.
// It compares in place, so a per-tick sync allocates nothing when the
// queue is unchanged.
func (m *Model) QueueKeysMatch(keys []string) bool {
	q := m.queue
	if len(q) == 0 {
		q = m.portion
	}
	if len(q) != len(keys) {
		return false
	}
	for i := range q {
		if q[i].Key() != keys[i] {
			return false
		}
	}
	return true
}

// QueueCursor is the queue cursor row, -1 for none.
func (m *Model) QueueCursor() int { return m.qsel }

// SetQueueCursor puts the queue cursor on idx, or drops it when idx is not
// a waiting row. The host uses it to move the cursor through a landed edit
// by occurrence, which SetQueue's ID scan cannot tell apart for duplicates.
func (m *Model) SetQueueCursor(idx int) {
	if idx < 0 || idx <= m.cur || idx >= len(m.queue) {
		m.qsel = -1
		return
	}
	m.qsel = idx
}

// SetQueue replaces the screen's queue with the host's full list and puts cur
// on the playing row. The queue cursor follows its track occurrence, or
// drops when that occurrence is gone or is not ahead of the playing row.
// Outside the player the list is only recorded for the transition to play;
// the scan is not fast-forwarded.
func (m *Model) SetQueue(tracks []Track, cur int) {
	var cursorKey string
	hasCursor, occ := false, 0
	if m.qsel >= 0 && m.qsel < len(m.queue) {
		hasCursor = true
		cursorKey = m.queue[m.qsel].Key()
		for i := 0; i <= m.qsel; i++ {
			if m.queue[i].Key() == cursorKey {
				occ++
			}
		}
	}
	if len(tracks) == 0 {
		m.queue, m.cur, m.qsel = nil, 0, -1
		m.confirmed = nil
		return
	}
	cur = max(0, min(cur, len(tracks)-1))
	if m.ph != PhPlay {
		m.qsel = -1
		m.confirmed = append([]Track(nil), tracks...)
		m.portion = append([]Track(nil), tracks...)
		return
	}
	prevKey := ""
	if m.cur >= 0 && m.cur < len(m.queue) {
		prevKey = m.queue[m.cur].Key()
	}
	m.confirmed = append([]Track(nil), tracks...)
	m.queue = append([]Track(nil), tracks...)
	if m.prev < 0 || m.prev >= len(m.queue) {
		m.prev = cur
	}
	if m.cur < 0 || m.cur >= len(m.queue) {
		m.cur = cur
	}
	m.qsel = -1
	if hasCursor {
		seen := 0
		for i, tr := range m.queue {
			if tr.Key() == cursorKey {
				seen++
				if seen == occ && i > cur {
					m.qsel = i
					break
				}
			}
		}
	}
	if cur != m.cur || m.queue[cur].Key() != prevKey {
		m.startTrack(cur)
	} else {
		m.cur = cur
	}
	m.queueT = m.t
}

// InsertNext puts tracks right behind the playing one; with no player on
// screen it opens the player on them. It is the self-play host's queue edit.
func (m *Model) InsertNext(tracks []Track) {
	if len(tracks) == 0 {
		return
	}
	if m.ph != PhPlay || len(m.queue) == 0 {
		m.JumpPlay(tracks, 0, 0)
		return
	}
	out := make([]Track, 0, len(m.queue)+len(tracks))
	out = append(out, m.queue[:m.cur+1]...)
	out = append(out, tracks...)
	m.queue = append(out, m.queue[m.cur+1:]...)
	if m.qsel > m.cur {
		m.qsel += len(tracks)
	}
	m.queueT = m.t
}

// JumpPlay opens the player on track i seeked to pos, without the scan in between.
func (m *Model) JumpPlay(tracks []Track, i int, pos float64) {
	m.ob = nil
	m.confirmed = append([]Track(nil), tracks...)
	m.portion = append([]Track(nil), tracks...)
	if !m.toPlay() {
		return
	}
	m.snap = nil
	m.startTrack(i)
	m.prev = m.cur
	m.th = m.to
	m.pos = pos
	m.lyricsAnchorTo(pos)
}

// Phase is what the screen draws right now.
func (m *Model) Phase() Phase { return m.ph }

// PhaseTime is the time since the phase started.
func (m *Model) PhaseTime() float64 { return m.pt }

// pauseSettle is how long the paused fade takes before the play screen can
// hold a single frame.
const pauseSettle = 2.0

// moving reports whether the spring is still on its way to its target.
func (s spring) moving() bool { return math.Abs(s.x-s.to) > 1e-3 || math.Abs(s.v) > 1e-3 }

// near reports whether two colours are close enough that a frame would not
// tell them apart.
func (c col) near(o col) bool {
	const eps = 0.01
	return math.Abs(c.r-o.r) < eps && math.Abs(c.g-o.g) < eps && math.Abs(c.b-o.b) < eps
}

// near reports whether the theme fade has reached its target closely enough
// that another frame would look the same.
func (t theme) near(o theme) bool {
	return t.bg.near(o.bg) && t.a1.near(o.a1) && t.a2.near(o.a2) && t.a3.near(o.a3) &&
		t.text.near(o.text) && t.dim.near(o.dim) && t.bad.near(o.bad)
}

// Animating reports whether the scene still changes on its own at this tick:
// a playing or starting screen, the pause fade, a transition, a toast, or an
// overlay. The host reuses the last frame only while it is false.
func (m *Model) Animating() bool {
	if m.ph != PhPlay || m.playing || len(m.queue) == 0 {
		return true
	}
	if m.idleT < pauseSettle || m.pause < 0.999 {
		return true
	}
	if m.trackT < 1.6 || !m.th.near(m.to) {
		return true
	}
	if len(m.toasts) > 0 || m.snap != nil || len(m.parts) > 0 || m.bloom > 0.005 {
		return true
	}
	if m.sel.moving() || m.knob.moving() || m.dim.moving() {
		return true
	}
	if m.settings != nil || m.mu.open || m.mu.shut || m.help || m.ly.open {
		return true
	}
	if m.freshOn {
		return true
	}
	switch m.next.state {
	case nextGathering:
		return true
	case nextReady:
		if m.t-m.next.at < 0.6 {
			return true
		}
		for _, born := range m.next.born {
			if m.t-born < 0.6 {
				return true
			}
		}
	case nextFailed:
		if m.t-m.next.at < 6 {
			return true
		}
	}
	return false
}

// OnTrack reports whether key is the track the player screen draws.
func (m *Model) OnTrack(key string) bool {
	return m.ph == PhPlay && len(m.queue) > 0 && m.curTrack().Key() == key
}

// Input is the current line typed.
func (m *Model) Input() string { return string(m.input) }

// Asking is the warm-up card on screen and whether it has been answered.
func (m *Model) Asking() (Question, bool) {
	if m.qi < len(m.warmups) {
		return m.warmups[m.qi], m.answered
	}
	return Question{}, false
}

// At runs f once when the demo walk reaches second n of the phase.
func (m *Model) At(n int, t float64, f func()) {
	if m.dstep == n && m.pt >= t {
		m.dstep++
		f()
	}
}

// View renders the frame with its ANSI colours.
func (m *Model) View() string { return m.render().String() }

// PNG renders the frame and writes it as a file.
func (m *Model) PNG(path string) error { return m.render().png(path) }

// ---------- intro & launch ----------

func (m *Model) buildLogo() {
	if m.ph != PhIntro && m.ph != PhOnboard {
		return
	}
	word := "AUX"
	sc := 2
	if m.h < 26 || m.w < 60 {
		sc = 1
	}
	width := len(word)*5*sc + (len(word)-1)*3
	x0 := (m.w - width) / 2
	y0 := (m.h/2 - 4 - 5*sc/2) * 2
	m.logo = m.logo[:0]
	rng := rand.New(rand.NewSource(3)) //nolint:gosec // G404: the intro particle jitter is deterministic on purpose
	for i, r := range word {
		g := font5[r]
		for gy, row := range g {
			for gx, b := range row {
				if b != '#' {
					continue
				}
				for sy := 0; sy < sc; sy++ {
					for sx := 0; sx < sc; sx++ {
						tx := float64(x0 + i*(5*sc+3) + gx*sc + sx)
						ty := float64(y0 + gy*sc + sy)
						m.logo = append(m.logo, &particle{home: true, pixel: true, sx: tx, sy: ty + 2, tx: tx, ty: ty,
							delay: 0.1 + rng.Float64()*0.25 + (tx-float64(x0))/float64(width)*0.3, life: 0.55, x: tx, y: ty})
					}
				}
			}
		}
	}
}

func (m *Model) inputBox() (x, y, w int) {
	w = min(64, m.w-6)
	return (m.w - w) / 2, m.h/2 + 1, w
}

func (m *Model) typeRune(r rune) { m.input = append(m.input, r) }

func (m *Model) chipX(i int) int {
	x := 3
	for j := 0; j < i && j < len(m.chips); j++ {
		x += len([]rune(m.chips[j].label)) + 3
	}
	return x
}

// wordChips splits the query into words and keeps up to three long ones as plan chips.
func (m *Model) wordChips(query string) []Chip {
	var out []Chip
	for _, w := range strings.FieldsFunc(query, func(r rune) bool { return strings.ContainsRune(" ,.—-", r) }) {
		if len([]rune(w)) >= 4 && len(out) < 3 {
			out = append(out, Chip{w, w})
		}
	}
	return out
}

func (m *Model) launch() {
	if m.o.NoAgent {
		m.OnboardAgent()
		return
	}
	m.query = strings.TrimSpace(string(m.input))
	if m.query == "" && m.o.Example != nil {
		if x := m.o.Example(); x != "" {
			m.query = x
			m.input = []rune(x)
		}
	}
	if m.query == "" {
		return
	}
	srcs := []Chip(nil)
	if m.o.Chips != nil {
		srcs = m.o.Chips(m.query)
	}
	if srcs == nil {
		srcs = m.wordChips(m.query)
	}
	m.chips = nil
	for _, s := range srcs {
		m.chips = append(m.chips, chip{label: s.Label, born: m.t + 1.1})
	}
	bx, by, _ := m.inputBox()
	qr := []rune(m.query)
	owner := make([]int, len(qr))
	offset := make([]int, len(qr))
	for i := range owner {
		owner[i] = -1
	}
	for ci, s := range srcs {
		if at := strings.Index(m.query, s.Token); at >= 0 {
			start := len([]rune(m.query[:at]))
			n := len([]rune(s.Token))
			for k := range n {
				owner[start+k] = ci
				offset[start+k] = k * len([]rune(s.Label)) / n
			}
		}
	}
	for i, r := range qr {
		x, y := float64(bx+3+i), float64(by+1)
		if r == ' ' {
			continue
		}
		if ci := owner[i]; ci >= 0 {
			lab := []rune(m.chips[ci].label)
			m.parts = append(m.parts, &particle{home: true, x: x, y: y, sx: x, sy: y,
				tx: float64(m.chipX(ci) + 1 + offset[i]), ty: 1, delay: 0.1 + float64(i)*0.01, life: 0.8,
				arc: 0.8, ch: r, tch: lab[min(offset[i], len(lab)-1)], c: m.th.a2})
			continue
		}
		m.parts = append(m.parts, &particle{x: x, y: y, ch: r, c: m.th.text, life: 0.35})
	}
	cx, cy := float64(m.w)/2, float64(m.h)
	for _, p := range m.logo {
		p.home = false
		p.x, p.y = p.tx, p.ty
		p.vx, p.vy = (cx-p.tx)*2.7, (cy-p.ty)*2.7
		p.life, p.drag, p.grav, p.age = 0.75, 0.9, 0, 0
	}
	m.bloom = 0.35
	m.launchOut = -1
	m.setPhase(PhLaunch)
	m.send(Query{Text: m.query})
}

// ---------- warm-up cards ----------

func (m *Model) startAsk(i int) {
	m.setPhase(PhAsk)
	m.qi, m.qT, m.answered, m.ansT = i, 0, false, 0
	m.ansFree, m.cardTyping, m.cardText = false, false, nil
	m.dim.to = 0.45
	q := m.warmups[i]
	if !q.Scale && len(q.Options) > 0 {
		d := min(max(q.Def, 0), len(q.Options)-1)
		m.selIdx = d
		m.sel = spring{x: float64(d), to: float64(d)}
	} else {
		m.selIdx = 0
		m.sel = spring{}
	}
	m.knobI = q.Def
	m.knob = spring{x: float64(q.Def), to: float64(q.Def)}
}

func trackCols(w, n int) (colW, cw, ch int) {
	colW = (w - 6 - 2*(n-1)) / n
	cw = min(12, colW)
	ch = cw / 2
	return
}

func (m *Model) card() (x, y, w, h int) {
	q := m.warmups[m.qi]
	w = min(64, m.w-6)
	h = 8 + len(q.Options)
	switch {
	case q.Scale:
		h = 9
	case q.trackCard():
		colW, _, ch := trackCols(w, len(q.Tracks))
		if colW < 8 {
			h = 8 + 2*len(q.Tracks)
		} else {
			h = ch + 10
		}
	}
	return (m.w - w) / 2, (m.h - h) / 2, w, h
}

func (m *Model) answer() {
	if m.answered || m.qT < 0.7 {
		return
	}
	q := m.warmups[m.qi]
	m.answered, m.ansT = true, 0
	var label string
	if q.Scale {
		m.raw = append(m.raw, strconv.Itoa(m.knobI+1))
		label = strings.Repeat("▮", m.knobI+1) + strings.Repeat("▯", q.scaleSteps()-1-m.knobI)
	} else {
		m.raw = append(m.raw, strconv.Itoa(m.selIdx+1))
		label = q.Options[m.selIdx]
	}
	if q.Chip != "" && q.Scale {
		label = q.Chip + " " + label
	} else if q.Chip != "" {
		label = q.Chip + ": " + label
	}
	m.chips = append(m.chips, chip{label: label, born: m.t + 0.3})
	m.bloom = 0.25
}

func (m *Model) answerAll() {
	if m.answered || m.qT < 0.7 {
		return
	}
	q := m.warmups[m.qi]
	if !q.trackCard() {
		return
	}
	m.answered, m.ansT = true, 0
	m.raw = append(m.raw, "all")
	m.chips = append(m.chips, chip{label: tr("всё вместе", "all of them"), born: m.t + 0.3})
	m.bloom = 0.25
}

func (m *Model) answerFree(raw, label string) {
	if m.answered || m.qT < 0.7 {
		return
	}
	m.answered, m.ansT = true, 0
	m.ansFree = true
	m.raw = append(m.raw, raw)
	m.chips = append(m.chips, chip{label: label, born: m.t + 0.3})
	m.bloom = 0.25
}

func (m *Model) track(x, y, w int) (tx, ty, tw int) { return x + 5, y + 5, w - 10 }

// ---------- play ----------

func (m *Model) toPlay() bool {
	m.snap = m.lastShot
	m.transT = 0
	switch {
	case len(m.confirmed) > 0:
		m.queue = append([]Track(nil), m.confirmed...)
	case m.portion != nil:
		m.queue = m.portion
	default:
		for _, s := range m.slots {
			if s.fillAt >= 0 {
				m.queue = append(m.queue, s.tr)
			}
		}
	}
	if len(m.queue) == 0 {
		m.Fail(tr("ничего не нашлось — попробуй сказать иначе", "found nothing — try saying it another way"))
		return false
	}
	start, found := 0, false
	for i, tk := range m.queue {
		if tk.Key() == m.nowKey {
			start, found = i, true
			break
		}
	}
	m.setPhase(PhPlay)
	m.playedOK = false
	for _, s := range m.held {
		m.say(s)
	}
	m.held = nil
	m.startTrack(start)
	if found {
		m.pos = m.nowPos
	}
	return true
}

func (m *Model) curTrack() *Track { return &m.queue[m.cur] }

// themeFor caches the cover palette by artwork key; an egg's own theme stays a
// per-track override and never enters the shared cache. SetCover drops the palette.
func (m *Model) themeFor(t Track) theme {
	k := t.coverKey()
	th, ok := m.themes[k]
	if !ok {
		th = themeOf(m.cover(k, 24, 24))
		m.themes[k] = th
	}
	if e := m.eggOf(t); e != nil && e.theme != nil {
		return *e.theme
	}
	return th
}

func (m *Model) startTrack(i int) {
	if m.cur >= 0 && m.cur < len(m.queue) {
		m.prev = m.cur
	} else {
		m.prev = 0
	}
	m.cur = i % len(m.queue)
	if m.prev >= len(m.queue) {
		m.prev = m.cur
	}
	if m.qsel >= 0 && m.qsel <= m.cur {
		m.qsel = -1
	}
	m.trackT, m.pos, m.eggDone = 0, 0, false
	m.mixing = false
	m.to = m.themeFor(*m.curTrack())
	m.lyricsOnTrack(m.queue[m.cur].Key())
	m.lyricsRestart()
}

func (m *Model) playStep(dt float64) {
	m.trackT += dt
	if m.o.SelfPlay || m.playing {
		m.pos += dt
	}
	m.idleT += dt
	if m.o.SelfPlay || m.playing {
		m.idleT = 0
	}
	want := 0.0
	if m.idleT > 0.4 {
		want = 1
	}
	m.pause += (want - m.pause) * (1 - math.Exp(-dt*5))
	if d := m.curTrack().Dur; d > 0 {
		m.pos = min(m.pos, d)
	}
	m.eggStep()
	if d := m.curTrack().Dur; d > 0 && m.pos >= d && m.o.SelfPlay {
		m.startTrack(m.cur + 1)
	}
	if m.skipT > 0 && m.t-m.skipT > 0.35 {
		m.skipT = 0
		m.send(Rate{Up: false})
		if m.o.SelfPlay {
			m.startTrack(m.cur + 1)
		}
	}
	kept := m.toasts[:0]
	for _, t := range m.toasts {
		age := m.t - t.born
		if t.ttl > 0 && age > t.ttl {
			t.x.to = 80
		}
		if t.picked >= 0 && t.pickT > 0 && m.t-t.pickT > 0.6 {
			t.x.to = 80
		}
		if !(t.x.to == 80 && t.x.x > 70) {
			kept = append(kept, t)
		}
	}
	m.toasts = kept
}

func (m *Model) say(s string) {
	m.toasts = append(m.toasts, &toast{text: s, born: m.t, x: spring{x: 70}, picked: -1, ttl: 2.6})
}

func (m *Model) like(up bool) {
	if up {
		m.likeT = m.t
		m.bloom = 0.25
		m.say(tr("запомню: больше такого", "noted: more like this"))
		return
	}
	m.skipT = m.t
	m.skipArm++
	m.say(tr("ухожу от этого звучания", "moving away from this sound"))
}

// Now is the state of the real player: the stage follows its track, corrects its own
// position when the player reports drift and freezes while it is paused. It reports
// whether anything visible changed.
func (m *Model) Now(key string, pos float64, playing bool) bool {
	changed := m.playing != playing
	m.playing = playing
	lyChanged := m.lyricsNow(key, pos, playing)
	if m.ph != PhPlay {
		if m.nowKey != key || m.nowPos != pos {
			changed = true
		}
		m.nowKey, m.nowPos = key, pos
		return changed || lyChanged
	}
	if len(m.queue) == 0 {
		return changed || lyChanged
	}
	if key == m.curTrack().Key() {
		if math.Abs(pos-m.pos) > 1.5 {
			m.pos = pos
			changed = true
		}
		return changed || lyChanged
	}
	for i, tk := range m.queue {
		if tk.Key() == key {
			m.startTrack(i)
			m.pos = pos
			return true
		}
	}
	return changed
}

// NowAt is Now by row: idx is the playing row the host reports, so a repeated
// track lands on its own occurrence, not the first with its key.
func (m *Model) NowAt(idx int, pos float64, playing bool) bool {
	if idx < 0 || idx >= len(m.queue) {
		return false
	}
	changed := m.playing != playing
	m.playing = playing
	key := m.queue[idx].Key()
	lyChanged := m.lyricsNow(key, pos, playing)
	if m.ph != PhPlay {
		if m.nowKey != key || m.nowPos != pos {
			changed = true
		}
		m.nowKey, m.nowPos = key, pos
		return changed || lyChanged
	}
	if idx == m.cur {
		if math.Abs(pos-m.pos) > 1.5 {
			m.pos = pos
			changed = true
		}
		return changed || lyChanged
	}
	m.startTrack(idx)
	m.pos = pos
	return true
}

// queueCursorMove walks the cursor over the waiting rows; down from no cursor
// lands on the first waiting row, up from the first waiting row drops it.
func (m *Model) queueCursorMove(d int) bool {
	if m.cur+1 >= len(m.queue) && m.qsel < 0 {
		return false
	}
	switch {
	case d > 0 && m.qsel < 0:
		m.qsel = m.cur + 1
	case d > 0:
		m.qsel = min(m.qsel+1, len(m.queue)-1)
	case d < 0 && m.qsel < 0:
		m.qsel = len(m.queue) - 1
	case d < 0 && m.qsel > m.cur+1:
		m.qsel--
	case d < 0:
		m.qsel = -1
	default:
		return false
	}
	return true
}

func (m *Model) SetAutoMixing(on bool) bool {
	if m.mixing == on {
		return false
	}
	m.mixing, m.mixAt = on, m.t
	return true
}

// Fail reports a host-side failure: in the player it becomes a toast, anywhere else
// the stage returns to the intro with the error on screen and the query preserved.
func (m *Model) Fail(msg string) {
	if m.ph == PhPlay {
		m.say(msg)
		return
	}
	q := m.query
	m.reset()
	m.input = []rune(q)
	m.err = msg
}

// Toast shows a host line in the player; outside it the line waits for the next play.
func (m *Model) Toast(s string) {
	if m.ph == PhPlay {
		m.say(s)
		return
	}
	m.held = append(m.held, s)
}

// SetRecent replaces the recent tracks; a selected recent row follows its track, and losing it closes the row menu.
func (m *Model) SetRecent(tracks []Track) {
	key := ""
	if m.mu.open && m.mlState().root {
		if l, ok := m.mlSelected(); ok && l.kind == mlSong {
			key = l.it.Key()
		}
	}
	m.recent = slices.Clone(tracks)
	if key == "" || !m.mu.open {
		return
	}
	for i, l := range m.mlLines() {
		if mlSelectable(l.kind) && l.it.Key() == key {
			m.mu.list.sel = i
			return
		}
	}
	m.mu.menu.open = false
	m.mu.list.sel = mlFirstSel(m.mlLines(), 1)
}

// ---------- input ----------

// Paste types pasted text into the field in focus as one line: the edges are trimmed,
// line breaks and tabs become spaces, other control characters are dropped.
func (m *Model) Paste(text string) {
	line := strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\r' || r == '\t':
			return ' '
		case unicode.IsControl(r):
			return -1
		}
		return r
	}, strings.TrimSpace(text))
	if line != "" {
		m.Key("", line)
	}
}

// Key handles one key press and reports whether the screen took it: a host with its
// own player passes the untaken keys through. Quitting became OnAction(Quit{}); esc
// never quits, it steps back or clears. A paste arrives with an empty key name and
// is typed as text, never mapped to a command.
func (m *Model) Key(k, text string) bool {
	if k != "" {
		k, text = m.mapKey(k, text)
	}
	if k == "ctrl+c" {
		m.send(Quit{})
		return true
	}
	if k != "" && m.help {
		if handled, result := m.actListKey(k); handled {
			return result
		}
	}
	if k == "ctrl+k" && m.ph != phOnboard && (m.settings != nil || !m.mu.open) {
		if m.openActList() {
			return true
		}
	}
	if k == "?" && m.ph == phPlay && m.settings == nil && !m.mu.open {
		if m.openActList() {
			return true
		}
	}
	return m.dispatchKey(k, text)
}

func (m *Model) dispatchKey(k, text string) bool {
	if m.settings != nil {
		if k == "space" && !m.settingsTyping() {
			return false
		}
		m.settingsKey(k, text)
		return true
	}
	if m.ph != phOnboard {
		if m.mu.open {
			return m.musicKey(k, text)
		}
		if m.ph == phPlay && k == "m" {
			m.closeLyrics()
			m.OpenMusic()
			return true
		}
		if m.ph == phPlay && k == "/" && m.musicStyle() == musicStylePalette {
			m.openAgentPalette(false)
			return true
		}
		if m.ph == phPlay && k == "r" && m.musicStyle() == musicStylePalette {
			m.openAgentPalette(true)
			return true
		}
	}
	switch m.ph {
	case PhOnboard:
		m.onboardKey(k, text)
		return true
	case PhIntro:
		m.err = ""
		switch k {
		case "esc":
			m.input = nil
		case "enter":
			m.launch()
		case "tab":
			m.OpenMusic()
		case "ctrl+s":
			m.send(Settings{})
		case "backspace":
			if len(m.input) > 0 {
				m.input = m.input[:len(m.input)-1]
			}
		default:
			for _, r := range text {
				m.typeRune(r)
			}
		}
		return true
	case PhAsk:
		q := m.warmups[m.qi]
		if m.cardTyping {
			switch k {
			case "esc":
				m.cardTyping, m.cardText = false, nil
			case "enter":
				if s := strings.TrimSpace(string(m.cardText)); s != "" {
					m.answerFree(s, tr("своё: ", "own: ")+trunc(s, 24))
				}
				m.cardTyping, m.cardText = false, nil
			case "backspace":
				if len(m.cardText) > 0 {
					m.cardText = m.cardText[:len(m.cardText)-1]
				}
			default:
				m.cardText = append(m.cardText, []rune(text)...)
			}
			return true
		}
		if k == "space" {
			return false
		}
		if q.trackCard() && !m.answered && m.qT >= 0.7 {
			switch k {
			case "/":
				m.cardTyping, m.cardText = true, nil
				return true
			case "esc":
				m.answerFree("none", tr("мимо", "none of these"))
				return true
			}
		}
		switch k {
		case "up", "k":
			if !q.Scale && m.selIdx > 0 {
				m.selIdx--
			}
		case "down", "j":
			if !q.Scale && m.selIdx < len(q.Options)-1 {
				m.selIdx++
			}
		case "left":
			switch {
			case q.Scale && m.knobI > 0:
				m.knobI--
			case q.trackCard() && m.selIdx > 0:
				m.selIdx--
			}
		case "right":
			switch {
			case q.Scale && m.knobI < q.scaleSteps()-1:
				m.knobI++
			case q.trackCard() && m.selIdx < len(q.Options)-1:
				m.selIdx++
			}
		case "enter":
			m.answer()
		case "a":
			m.answerAll()
		default:
			if n, err := strconv.Atoi(k); err == nil && !q.Scale && n >= 1 && n <= len(q.Options) {
				m.selIdx = n - 1
				m.answer()
			}
		}
		m.sel.to = float64(m.selIdx)
		m.knob.to = float64(m.knobI)
		return true
	case PhPlay:
		return m.playKey(k, text)
	case PhDone:
		if m.playlist && k == "enter" {
			if m.toPlay() {
				m.send(Listen{})
			}
			return true
		}
		fallthrough
	default:
		if m.ph == PhDone && m.playlist && k == "w" {
			m.send(Save{})
			return true
		}
		switch k {
		case "esc":
			if m.playedOK && !m.playlist {
				m.toPlay()
				return true
			}
			q := m.query
			m.reset()
			m.input = []rune(q)
			m.send(Restart{})
		case "q":
			m.send(Quit{})
		case "r":
			if m.ph == PhDone && m.playlist {
				m.reset()
				m.send(Restart{})
			}
		case "+", "=", "up", "-", "down", "/", "?", "w":
			return true
		default:
			return false
		}
		return true
	}
}

// playKey is the player phase: toast answers and the rest of the keys; n/right/left/]/[
// belong to the real player and pass through when it is there.
func (m *Model) playKey(k, text string) bool {
	if m.ly.open {
		handled, pass := m.lyricsKey(k)
		if handled {
			return true
		}
		if pass {
			return false
		}
	}
	if k != "q" {
		m.quitArm = false
	}
	if t := m.laterToast(); t != nil {
		if n, err := strconv.Atoi(k); err == nil && n >= 1 && n <= len(t.q.Options) && t.picked < 0 {
			t.picked, t.pickT = n-1, m.t
			m.say(tr("▸ "+t.q.Options[n-1]+", перестраиваю дальше", "▸ "+t.q.Options[n-1]+", rebuilding the queue"))
			m.send(LaterPick{N: n})
			return true
		}
	}
	switch k {
	case "q":
		now := time.Now()
		if m.quitArm && m.t-m.quitAt < 2 && now.Sub(m.quitWall) < 2*time.Second {
			m.send(Quit{})
		} else {
			m.quitArm, m.quitAt, m.quitWall = true, m.t, now
			m.say(tr("q ещё раз — выход", "q again to quit"))
		}
	case "esc":
		m.help = false
		m.qsel = -1
	case "up", "k":
		return m.queueCursorMove(-1)
	case "down", "j":
		return m.queueCursorMove(1)
	case "enter":
		if m.ly.open || m.qsel <= m.cur || m.qsel >= len(m.queue) {
			return false
		}
		if m.o.SelfPlay {
			m.startTrack(m.qsel)
		} else {
			m.send(QueuePlay{Index: m.qsel, ID: m.queue[m.qsel].Key()})
		}
		return true
	case "d":
		if m.ly.open || m.qsel <= m.cur || m.qsel >= len(m.queue) {
			return false
		}
		if m.o.SelfPlay {
			gone := m.queue[m.qsel].Title
			m.queue = append(m.queue[:m.qsel], m.queue[m.qsel+1:]...)
			m.qsel = min(m.qsel, len(m.queue)-1)
			if m.qsel <= m.cur {
				m.qsel = -1
			}
			m.queueT = m.t
			m.say(tr("убрал: ", "removed: ") + gone)
		} else {
			m.send(QueueRemove{Index: m.qsel, ID: m.queue[m.qsel].Key()})
		}
		return true
	case "r":
		m.openAgentPalette(true)
	case "n", "right":
		if m.o.SelfPlay {
			m.startTrack(m.cur + 1)
			return true
		}
		return false
	case "p":
		if m.o.SelfPlay {
			m.startTrack(max(0, m.cur-1))
			return true
		}
		return false
	case "]":
		if m.o.SelfPlay {
			m.pos = max(0, min(m.pos+10, m.curTrack().Dur-1))
			return true
		}
		return false
	case "[":
		if m.o.SelfPlay {
			m.pos = max(0, m.pos-10)
			return true
		}
		return false
	case "+", "=":
		m.like(true)
		m.send(Rate{Up: true})
	case "-":
		m.like(false)
	case "t":
		m.toggleLyrics()
	case "w":
		m.send(Save{})
	case "s", "ctrl+s":
		m.send(Settings{})
	case "l":
		if !m.ly.open && m.qsel > m.cur && m.qsel < len(m.queue) {
			m.send(SaveTrack{ID: m.queue[m.qsel].Key()})
		} else {
			m.send(SaveTrack{})
		}
	case "f":
		if !m.ly.open && m.qsel > m.cur && m.qsel < len(m.queue) {
			m.send(SaveTrack{ID: m.queue[m.qsel].Key(), Favorites: true})
		} else {
			m.send(SaveTrack{Favorites: true})
		}
	default:
		return false
	}
	return true
}

func (m *Model) laterToast() *toast {
	for _, t := range m.toasts {
		if t.q != nil && t.x.to != 80 {
			return t
		}
	}
	return nil
}
