package tui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/oglenyaboss/aux-player/internal/config"
	"github.com/oglenyaboss/aux-player/internal/lyrics"
	"github.com/oglenyaboss/aux-player/internal/player"
	"github.com/oglenyaboss/aux-player/internal/provider"
	"github.com/oglenyaboss/aux-player/internal/provider/apple"
	"github.com/oglenyaboss/aux-player/internal/stage"
)

// --- fakes ---

type fakeLyricsProvider struct {
	mockProvider
	mu      sync.Mutex
	tracks  []provider.Track
	doc     *lyrics.Document
	docFor  func(provider.Track) *lyrics.Document
	err     error
	gate    chan struct{}
	started chan provider.Track
}

func (f *fakeLyricsProvider) Lyrics(_ context.Context, track provider.Track) (*lyrics.Document, error) {
	f.mu.Lock()
	f.tracks = append(f.tracks, track)
	doc, err, gate := f.doc, f.err, f.gate
	if f.docFor != nil {
		doc = f.docFor(track)
	}
	f.mu.Unlock()
	if f.started != nil {
		select {
		case f.started <- track:
		default:
		}
	}
	if gate != nil {
		<-gate // deliberately ignores ctx: a late answer must be dropped by the host
	}
	return doc, err
}

func (f *fakeLyricsProvider) calls() []provider.Track {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]provider.Track(nil), f.tracks...)
}

func (f *fakeLyricsProvider) setDocErr(doc *lyrics.Document, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.doc, f.err = doc, err
}

type lineSeekPlayer struct {
	*mockPlayer
	mu      sync.Mutex
	gens    []uint64
	targets []time.Duration
	err     error
}

func (p *lineSeekPlayer) SeekLine(gen uint64, target time.Duration) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.gens = append(p.gens, gen)
	p.targets = append(p.targets, target)
	return p.err
}

func (p *lineSeekPlayer) calls() ([]uint64, []time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]uint64(nil), p.gens...), append([]time.Duration(nil), p.targets...)
}

// lineSeekIDPlayer is the correlated fake: SeekLineWithID returns dispatch
// acceptance only, and the presented/failed outcome arrives later on the
// player state under the same host sequence, as the browserless player does.
type lineSeekIDPlayer struct {
	*mockPlayer
	mu      sync.Mutex
	gens    []uint64
	targets []time.Duration
	ids     []uint64
	err     error
}

func (p *lineSeekIDPlayer) SeekLineWithID(gen uint64, target time.Duration, id uint64) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.gens = append(p.gens, gen)
	p.targets = append(p.targets, target)
	p.ids = append(p.ids, id)
	return p.err
}

func (p *lineSeekIDPlayer) SeekLine(gen uint64, target time.Duration) error {
	return p.SeekLineWithID(gen, target, 0)
}

func (p *lineSeekIDPlayer) idCalls() ([]uint64, []time.Duration, []uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]uint64(nil), p.gens...), append([]time.Duration(nil), p.targets...), append([]uint64(nil), p.ids...)
}

// --- helpers ---

func newLyricsModel(t *testing.T, prov provider.Provider, plyr player.Player) *Model {
	t.Helper()
	isolatedHome(t)
	cfg := testCfg()
	cfg.VibeLang = "en"
	return New(cfg, prov, plyr, Options{})
}

func lyricsPlayState(id string, pos time.Duration, gen uint64) player.State {
	titles := map[string][2]string{"1": {"A", "One"}, "2": {"B", "Two"}, "3": {"C", "Three"}}
	tt := titles[id]
	return player.State{
		Track:      &provider.Track{ID: id, Artist: tt[0], Title: tt[1], Duration: 3 * time.Minute},
		Position:   pos,
		Playing:    true,
		Generation: gen,
	}
}

type lyricCue struct {
	at   time.Duration
	text string
}

func lyricsTestDoc(cues ...lyricCue) *lyrics.Document {
	doc := &lyrics.Document{Duration: 3 * time.Minute}
	for _, c := range cues {
		doc.Paragraphs = append(doc.Paragraphs, lyrics.Paragraph{
			Start: c.at, End: c.at + 4*time.Second, HasStart: true, HasEnd: true,
			Fragments: []lyrics.Fragment{{Text: c.text, Start: c.at, End: c.at + 4*time.Second, HasStart: true, HasEnd: true}},
		})
	}
	return doc
}

var chorusDoc = lyricsTestDoc(
	lyricCue{10 * time.Second, "chorus words"},
	lyricCue{14 * time.Second, "bridge words"},
	lyricCue{102 * time.Second, "chorus words"},
)

// driveLyricsCmd runs a command tree and feeds the host messages it produces
// (finished lookups, player errors) back through Update, as Bubble Tea would.
func driveLyricsCmd(t *testing.T, m *Model, cmd tea.Cmd) {
	t.Helper()
	for _, msg := range stageMsgs(t, cmd) {
		switch msg.(type) {
		case lyricsDoneMsg, lyricsJumpDoneMsg, errMsg, queueDoneMsg:
			_, next := m.Update(msg)
			driveLyricsCmd(t, m, next)
		}
	}
}

func pressLyricsKey(t *testing.T, m *Model, k string) tea.Cmd {
	t.Helper()
	cmd := auxPress(m, k)
	driveLyricsCmd(t, m, cmd)
	return cmd
}

func runFetchAsync(cmd tea.Cmd) chan tea.Msg {
	ch := make(chan tea.Msg, 16)
	go func() {
		var walk func(tea.Cmd)
		walk = func(c tea.Cmd) {
			if c == nil {
				return
			}
			msg := c()
			if batch, ok := msg.(tea.BatchMsg); ok {
				for _, sub := range batch {
					walk(sub)
				}
				return
			}
			if msg != nil {
				ch <- msg
			}
		}
		walk(cmd)
		close(ch)
	}()
	return ch
}

// recvLyricsDone reads one finished lookup off a fetch channel, ignoring
// the batch companions (state waits and ticks) a player-state command carries.
func recvLyricsDone(t *testing.T, ch chan tea.Msg) lyricsDoneMsg {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for {
		select {
		case msg := <-ch:
			if done, ok := msg.(lyricsDoneMsg); ok {
				return done
			}
		case <-deadline:
			t.Fatal("lookup result did not arrive")
			return lyricsDoneMsg{}
		}
	}
}

func waitStarted(t *testing.T, f *fakeLyricsProvider) provider.Track {
	t.Helper()
	select {
	case tr := <-f.started:
		return tr
	case <-time.After(2 * time.Second):
		t.Fatal("lyrics fetch did not start")
		return provider.Track{}
	}
}

// --- R3: fetch only the viewed recording, once, over the pinned AMP path ---

func TestLyricsFetchesViewedRecordingOnce(t *testing.T) {
	var mu sync.Mutex
	var calls int
	var path, auth, userToken string
	var bodyLen int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		path, auth, userToken, bodyLen = r.URL.Path, r.Header.Get("Authorization"), r.Header.Get("Music-User-Token"), r.ContentLength
		mu.Unlock()
		ttml := `<tt xmlns="http://www.w3.org/ns/ttml"><body><div><p begin="10s" end="14s">moonlight words</p></div></body></tt>`
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []any{map[string]any{"attributes": map[string]any{"ttml": ttml}}},
		})
	}))
	defer srv.Close()

	provCfg := &config.Config{ //nolint:gosec // dummy test credentials
		AppleDeveloperToken: "dummy-dev-token",
		AppleUserToken:      "dummy-user-token",
		StoreFront:          "us",
	}
	appleProv := apple.New(provCfg)
	appleProv.SetBaseURL(srv.URL)

	m := newLyricsModel(t, appleProv, newMockPlayer())
	m.vibeAIP.m.st.JumpPlay([]stage.Track{
		{ID: "i.abc", Artist: "A", Title: "One", Dur: 180},
		{ID: "789", Artist: "A", Title: "One", Dur: 180},
	}, 0, 0)
	m.playerState = player.State{
		Track:      &provider.Track{ID: "i.abc", CatalogID: "123", Artist: "A", Title: "One", Duration: 3 * time.Minute},
		Position:   12 * time.Second,
		Playing:    true,
		Generation: 3,
	}

	for range 5 {
		m.Update(stageTickMsg(time.Now()))
	}
	mu.Lock()
	if calls != 0 {
		t.Fatalf("lyrics calls before open = %d, want 0 (closed view fetches nothing)", calls)
	}
	mu.Unlock()

	pressLyricsKey(t, m, "t")
	if !m.vibeAIP.m.st.LyricsOpen() {
		t.Fatal("lyrics view did not open")
	}

	for range 100 {
		m.Update(tickMsg(time.Now()))
		m.Update(stageTickMsg(time.Now()))
	}
	mu.Lock()
	defer mu.Unlock()
	if calls != 1 {
		t.Fatalf("lyrics calls after open + 100 ticks = %d, want exactly 1", calls)
	}
	if !strings.HasSuffix(path, "/catalog/us/songs/123/syllable-lyrics") {
		t.Errorf("path = %q, want pinned AMP path for catalog 123", path)
	}
	if strings.Contains(path, "789") {
		t.Errorf("path %q mentions the queued same-title recording", path)
	}
	if auth != "Bearer dummy-dev-token" || userToken != "dummy-user-token" {
		t.Errorf("credentials not sent to the lyrics endpoint: auth=%q user=%q", auth, userToken)
	}
	if bodyLen != 0 {
		t.Errorf("request carried a body of %d bytes, want none (no title query, no audio)", bodyLen)
	}
	frame := auxFrame(m, 110, 32)
	if !strings.Contains(frame, "moonlight words") {
		t.Errorf("frame does not show the fetched words:\n%s", frame)
	}
	if strings.Join(m.debugLog, "\n") != "" && strings.Contains(strings.Join(m.debugLog, "\n"), "dummy-") {
		t.Error("debug log carries a credential")
	}
}

// --- R5: help, toggle in ordinary and album scenes, transport keys, typing ---

func TestLyricsHelpToggleAndTransportKeys(t *testing.T) {
	fake := &fakeLyricsProvider{doc: chorusDoc}
	mp := newMockPlayer()
	m := newLyricsModel(t, fake, mp)
	stageIntoPlayer(m)
	m.playerState = lyricsPlayState("1", 12*time.Second, 7)

	pressLyricsKey(t, m, "?")
	if frame := auxFrame(m, 110, 32); !strings.Contains(frame, "lyrics") {
		t.Fatalf("help does not list t / lyrics:\n%s", frame)
	}
	pressLyricsKey(t, m, "?")

	pressLyricsKey(t, m, "t")
	if !m.vibeAIP.m.st.LyricsOpen() {
		t.Fatal("t did not open lyrics")
	}
	if frame := auxFrame(m, 110, 32); !strings.Contains(frame, "chorus words") {
		t.Fatalf("open lyrics does not show the words:\n%s", frame)
	}

	pressLyricsKey(t, m, "space")
	if !mp.pauseCalled {
		t.Error("Space in lyrics must pause, not switch layout")
	}
	pressLyricsKey(t, m, "n")
	if !mp.nextCalled {
		t.Error("n in lyrics must go to the next track")
	}
	pressLyricsKey(t, m, "p")
	if !mp.prevCalled {
		t.Error("p in lyrics must go to the previous track")
	}
	pressLyricsKey(t, m, "right")
	if !mp.seekCalled || mp.seekPos != 22*time.Second {
		t.Errorf("right in lyrics: seekCalled=%v pos=%v, want ±10s seek to 22s", mp.seekCalled, mp.seekPos)
	}

	cmd := auxPress(m, "l")
	var saved *SaveTrackMsg
	for _, msg := range stageMsgs(t, cmd) {
		if sm, ok := msg.(SaveTrackMsg); ok {
			s := sm
			saved = &s
		}
	}
	if saved == nil || saved.Track.ID != "1" {
		t.Errorf("l in lyrics: saved = %+v, want the playing track 1", saved)
	}

	pressLyricsKey(t, m, "down") // browsing
	pressLyricsKey(t, m, "t")    // close even while browsing
	if m.vibeAIP.m.st.LyricsOpen() {
		t.Fatal("t while browsing must close the view")
	}
	if m.playerState.Position != 12*time.Second {
		t.Errorf("position moved: %v, want unchanged 12s (no restart)", m.playerState.Position)
	}
	if mp.setQueueIDs != nil {
		t.Errorf("queue mutated: %v, want untouched", mp.setQueueIDs)
	}
	if phase := m.vibeAIP.m.st.Phase(); phase != stage.PhPlay {
		t.Errorf("phase = %d, want the same play scene", phase)
	}
}

func TestLyricsToggleInAlbumScene(t *testing.T) {
	fake := &fakeLyricsProvider{doc: chorusDoc}
	m := newLyricsModel(t, fake, newMockPlayer())
	m.vibeAIP.m.st.JumpPlay([]stage.Track{
		{ID: "al1", Artist: "A", Title: "Album One", Dur: 180},
		{ID: "al2", Artist: "A", Title: "Album Two", Dur: 180},
	}, 0, 0)
	m.playerState = player.State{
		Track:      &provider.Track{ID: "al1", Artist: "A", Title: "Album One", Duration: 3 * time.Minute},
		Position:   30 * time.Second,
		Playing:    true,
		Generation: 1,
	}
	pressLyricsKey(t, m, "t")
	if !m.vibeAIP.m.st.LyricsOpen() {
		t.Fatal("t in album playback must open lyrics")
	}
	pressLyricsKey(t, m, "esc")
	if m.vibeAIP.m.st.LyricsOpen() {
		t.Fatal("esc in follow must close lyrics back to the album scene")
	}
	if got := fake.calls(); len(got) != 1 || got[0].ID != "al1" {
		t.Errorf("fetched tracks = %+v, want only the playing al1", got)
	}
}

func TestLyricsTypingKeepsT(t *testing.T) {
	m := newLyricsModel(t, &fakeLyricsProvider{doc: chorusDoc}, newMockPlayer())
	pressLyricsKey(t, m, "t")
	if got := m.vibeAIP.m.st.Input(); got != "t" {
		t.Fatalf("input = %q, want literal t typed into the search field", got)
	}
	if m.vibeAIP.m.st.LyricsOpen() {
		t.Fatal("t while typing must not open lyrics")
	}
}

// --- R8: jump to the selected occurrence through SeekLine, latest wins ---

func openChorusLyrics(t *testing.T, plyr player.Player) *Model {
	t.Helper()
	fake := &fakeLyricsProvider{doc: chorusDoc}
	m := newLyricsModel(t, fake, plyr)
	m.vibeAIP.m.st.JumpPlay([]stage.Track{
		{ID: "1", Artist: "A", Title: "One", Dur: 180},
		{ID: "2", Artist: "B", Title: "Two", Dur: 180},
		{ID: "3", Artist: "C", Title: "Three", Dur: 180},
	}, 0, 0)
	m.playerState = lyricsPlayState("1", 12*time.Second, 7)
	m.vibeAIP.m.st.Now("1", 12, true)
	pressLyricsKey(t, m, "t")
	return m
}

func TestLyricsJumpSelectsSecondChorus(t *testing.T) {
	lp := &lineSeekPlayer{mockPlayer: newMockPlayer()}
	m := openChorusLyrics(t, lp)

	pressLyricsKey(t, m, "down") // 14s bridge
	pressLyricsKey(t, m, "down") // second chorus occurrence at 102s
	if frame := auxFrame(m, 110, 32); !strings.Contains(frame, "1:42") {
		t.Fatalf("browse selection does not show 1:42:\n%s", frame)
	}
	pressLyricsKey(t, m, "enter")

	gens, targets := lp.calls()
	if len(gens) != 1 || gens[0] != 7 || targets[0] != 102*time.Second {
		t.Fatalf("SeekLine calls = gens %v targets %v, want one (7, 102s)", gens, targets)
	}
	if lp.seekCalled {
		t.Errorf("lyrics jump used ordinary Seek to %v, want SeekLine only", lp.seekPos)
	}
}

func TestLyricsJumpLatestWinsOutOfOrder(t *testing.T) {
	lp := &lineSeekPlayer{mockPlayer: newMockPlayer()}
	m := openChorusLyrics(t, lp)

	pressLyricsKey(t, m, "down")
	pressLyricsKey(t, m, "down") // browsed: 102s
	cmdJump102 := auxPress(m, "enter")
	cmdArrow := auxPress(m, "right") // older arrow seek queued after the jump
	pressLyricsKey(t, m, "up")       // browsed: 14s
	cmdJump14 := auxPress(m, "enter")

	var wg sync.WaitGroup
	for _, cmd := range []tea.Cmd{cmdJump14, cmdArrow, cmdJump102} {
		wg.Add(1)
		go func(cmd tea.Cmd) {
			defer wg.Done()
			runAll(cmd)
		}(cmd)
	}
	wg.Wait()

	gens, targets := lp.calls()
	if len(gens) != 1 || gens[0] != 7 || targets[0] != 14*time.Second {
		t.Fatalf("SeekLine calls = gens %v targets %v, want only the final (7, 14s)", gens, targets)
	}
	if lp.seekCalled {
		t.Errorf("ordinary Seek dispatched to %v, want none (superseded)", lp.seekPos)
	}
}

func TestLyricsJumpWithoutPreciseBackend(t *testing.T) {
	mp := newMockPlayer()
	m := openChorusLyrics(t, mp)

	pressLyricsKey(t, m, "down")
	frame := auxFrame(m, 110, 32)
	if strings.Contains(frame, "Enter jump") {
		t.Fatalf("no-precise backend must not offer a jump hint:\n%s", frame)
	}
	if !strings.Contains(frame, "Esc") {
		t.Fatalf("frame lost the follow hint:\n%s", frame)
	}
	pressLyricsKey(t, m, "enter")
	if mp.seekCalled {
		t.Errorf("enter dispatched an ordinary seek to %v on a backend without SeekLine", mp.seekPos)
	}
}

func TestLyricsPendingJumpDroppedAfterTrackSwitch(t *testing.T) {
	lp := &lineSeekPlayer{mockPlayer: newMockPlayer()}
	m := openChorusLyrics(t, lp)

	pressLyricsKey(t, m, "down")
	cmdJump := auxPress(m, "enter") // registered, not yet run
	m.Update(playerStateMsg(lyricsPlayState("2", 0, 8)))
	runAll(cmdJump)

	if gens, targets := lp.calls(); len(gens) != 0 {
		t.Fatalf("pending A jump dispatched after the switch: gens %v targets %v", gens, targets)
	}
	frame := auxFrame(m, 110, 32)
	if !m.vibeAIP.m.st.LyricsOpen() {
		t.Error("lyrics view closed across the switch")
	}
	if strings.Contains(frame, "bridge words") {
		t.Errorf("stale A browse state survived the switch:\n%s", frame)
	}
}

// F2: dispatch acceptance from SeekLineWithID settles nothing — the sleeve
// stays browsing until the correlated outcome arrives on the player state.
func TestLyricsSeekLineWithIDWaitsForOutcome(t *testing.T) {
	lp := &lineSeekIDPlayer{mockPlayer: newMockPlayer()}
	m := openChorusLyrics(t, lp)

	pressLyricsKey(t, m, "down") // 14s bridge line
	pressLyricsKey(t, m, "enter")
	gens, targets, ids := lp.idCalls()
	if len(gens) != 1 || gens[0] != 7 || targets[0] != 14*time.Second || ids[0] == 0 {
		t.Fatalf("SeekLineWithID calls = gens %v targets %v ids %v, want one (7, 14s, host seq)", gens, targets, ids)
	}
	frame := auxFrame(m, 110, 32)
	if !strings.Contains(frame, "›") || !strings.Contains(frame, "Enter jump") {
		t.Fatalf("dispatch acceptance ended browsing:\n%s", frame)
	}
	// A nearby playhead sample still is not confirmation.
	near := lyricsPlayState("1", 13500*time.Millisecond, 7)
	m.Update(playerStateMsg(near))
	if frame = auxFrame(m, 110, 32); !strings.Contains(frame, "›") {
		t.Fatalf("near-target sample ended browsing:\n%s", frame)
	}
	// The correlated confirmation returns to follow.
	landed := lyricsPlayState("1", 14200*time.Millisecond, 7)
	landed.SeekLineID = ids[0]
	landed.SeekLineOK = true
	m.Update(playerStateMsg(landed))
	frame = auxFrame(m, 110, 32)
	if strings.Contains(frame, "›") || strings.Contains(frame, "Enter jump") {
		t.Errorf("confirmed outcome did not return to follow:\n%s", frame)
	}
	// A repeated poll broadcast of the same outcome settles nothing twice.
	m.Update(playerStateMsg(landed))
	if frame = auxFrame(m, 110, 32); strings.Contains(frame, "Enter jump") {
		t.Errorf("repeated outcome reopened the jump:\n%s", frame)
	}
}

// F2: an async presentation failure arrives as the correlated outcome — the
// sleeve keeps the cursor, shows the localized retry and never the raw
// host error; Enter retries the same line.
func TestLyricsSeekLineAsyncFailureLocalizedRetry(t *testing.T) {
	stage.SetLang("ru")
	t.Cleanup(func() { stage.SetLang(stage.DefaultLang()) })
	lp := &lineSeekIDPlayer{mockPlayer: newMockPlayer()}
	m := openChorusLyrics(t, lp)
	stage.SetLang("ru")

	pressLyricsKey(t, m, "down")
	pressLyricsKey(t, m, "enter")
	_, _, ids := lp.idCalls()
	if len(ids) != 1 || ids[0] == 0 {
		t.Fatalf("ids=%v, want one dispatched jump", ids)
	}
	failed := lyricsPlayState("1", 13500*time.Millisecond, 7)
	failed.SeekLineID = ids[0]
	failed.SeekLineOK = false
	failed.Error = "stream A: segment 3/4: fetch error"
	m.Update(playerStateMsg(failed))

	if m.errMsg != "" {
		t.Fatalf("async failure surfaced the raw host error %q, want the localized stage failure", m.errMsg)
	}
	frame := auxFrame(m, 110, 32)
	if !strings.Contains(frame, "переход не удался") || !strings.Contains(frame, "повторить") {
		t.Errorf("frame lacks the RU localized retry:\n%s", frame)
	}
	if !strings.Contains(frame, "›") {
		t.Errorf("async failure dropped the browse cursor:\n%s", frame)
	}

	pressLyricsKey(t, m, "enter") // retry the same browsed line
	gens, targets, ids2 := lp.idCalls()
	if len(gens) != 2 || targets[1] != 14*time.Second || ids2[1] == ids[0] {
		t.Fatalf("retry calls = gens %v targets %v ids %v, want a second jump to 14s under a new host seq", gens, targets, ids2)
	}
}

func TestLyricsJumpFailureIsHonestAndRetryable(t *testing.T) {
	lp := &lineSeekPlayer{mockPlayer: newMockPlayer(), err: errors.New("stream open refused")}
	m := openChorusLyrics(t, lp)

	pressLyricsKey(t, m, "down")
	pressLyricsKey(t, m, "enter") // refused
	if m.errMsg != "" {
		t.Fatalf("a refused jump surfaced the raw host error %q, want the localized stage failure", m.errMsg)
	}
	frame := auxFrame(m, 110, 32)
	if !strings.Contains(frame, "jump refused") {
		t.Errorf("frame lacks the localized refusal:\n%s", frame)
	}
	if !strings.Contains(frame, "›") {
		t.Errorf("refusal dropped the browse cursor:\n%s", frame)
	}
	if m.playerState.Position != 12*time.Second {
		t.Errorf("position shows %v after a refused jump, want the real 12s", m.playerState.Position)
	}

	lp.mu.Lock()
	lp.err = nil
	lp.mu.Unlock()
	pressLyricsKey(t, m, "enter") // retry the same browsed line
	gens, targets := lp.calls()
	if len(gens) != 2 || targets[1] != 14*time.Second {
		t.Fatalf("SeekLine calls = %v %v, want two attempts ending at 14s", gens, targets)
	}
}

// --- R9: stale results, close while loading, failure kinds, retry ---

func TestLyricsLateResultAfterTrackSwitchDropped(t *testing.T) {
	fake := &fakeLyricsProvider{
		gate:    make(chan struct{}),
		started: make(chan provider.Track, 4),
		docFor: func(tr provider.Track) *lyrics.Document {
			if tr.ID == "2" {
				return lyricsTestDoc(lyricCue{5 * time.Second, "beta words"})
			}
			return lyricsTestDoc(lyricCue{10 * time.Second, "alpha words"})
		},
	}
	m := newLyricsModel(t, fake, newMockPlayer())
	stageIntoPlayer(m)
	m.playerState = lyricsPlayState("1", 12*time.Second, 7)

	msgChA := runFetchAsync(auxPress(m, "t"))
	if got := waitStarted(t, fake); got.ID != "1" {
		t.Fatalf("first fetch = %q, want track 1", got.ID)
	}

	_, cmdSwitch := m.Update(playerStateMsg(lyricsPlayState("2", 0, 8)))
	msgChB := runFetchAsync(cmdSwitch) // the player update itself asks for B
	if got := waitStarted(t, fake); got.ID != "2" {
		t.Fatalf("second fetch = %q, want track 2", got.ID)
	}

	close(fake.gate)
	doneA := recvLyricsDone(t, msgChA)
	doneB := recvLyricsDone(t, msgChB)
	m.Update(doneA) // late A: must not land on B
	m.Update(doneB)

	if !m.vibeAIP.m.st.LyricsOpen() {
		t.Fatal("lyrics view closed across the track switch")
	}
	frame := auxFrame(m, 110, 32)
	if !strings.Contains(frame, "beta words") {
		t.Errorf("frame after switch does not show B:\n%s", frame)
	}
	if strings.Contains(frame, "alpha words") {
		t.Errorf("stale A words landed on B:\n%s", frame)
	}
	var ids []string
	for _, tr := range fake.calls() {
		ids = append(ids, tr.ID)
	}
	if fmt.Sprint(ids) != "[1 2]" {
		t.Errorf("fetch track order = %v, want [1 2]", ids)
	}
}

func TestLyricsCloseWhileLoading(t *testing.T) {
	fake := &fakeLyricsProvider{
		doc:     lyricsTestDoc(lyricCue{10 * time.Second, "alpha words"}),
		gate:    make(chan struct{}),
		started: make(chan provider.Track, 4),
	}
	mp := newMockPlayer()
	m := newLyricsModel(t, fake, mp)
	stageIntoPlayer(m)
	m.playerState = lyricsPlayState("1", 12*time.Second, 7)

	msgCh := runFetchAsync(auxPress(m, "t"))
	waitStarted(t, fake)

	pressLyricsKey(t, m, "space")
	if !mp.pauseCalled {
		t.Error("Space during a stalled lookup must still pause")
	}
	pressLyricsKey(t, m, "n")
	if !mp.nextCalled {
		t.Error("n during a stalled lookup must still skip")
	}
	pressLyricsKey(t, m, "t")
	if m.vibeAIP.m.st.LyricsOpen() {
		t.Fatal("t during loading must close the view")
	}

	close(fake.gate)
	select {
	case msg := <-msgCh:
		m.Update(msg) // the late answer to a closed view
	case <-time.After(2 * time.Second):
		t.Fatal("lookup never returned")
	}

	m.Update(playerStateMsg(lyricsPlayState("2", 0, 8)))
	m.vibeAIP.m.st.Now("2", 0, true)
	if cmd := m.vibeAIP.m.flush(); cmd != nil {
		driveLyricsCmd(t, m, cmd)
	}
	for range 10 {
		m.Update(stageTickMsg(time.Now()))
	}
	if m.vibeAIP.m.st.LyricsOpen() {
		t.Fatal("lyrics reopened without a new toggle")
	}
	if got := fake.calls(); len(got) != 1 {
		t.Errorf("fetches = %d tracks %+v, want only the closed A lookup", len(got), got)
	}
	if frame := auxFrame(m, 110, 32); strings.Contains(frame, "alpha words") {
		t.Errorf("words from the closed lookup leaked into the play scene:\n%s", frame)
	}
}

func TestLyricsRepeatGenerationRestartsLookup(t *testing.T) {
	fake := &fakeLyricsProvider{
		doc:     lyricsTestDoc(lyricCue{10 * time.Second, "alpha words"}),
		gate:    make(chan struct{}),
		started: make(chan provider.Track, 4),
	}
	m := newLyricsModel(t, fake, newMockPlayer())
	stageIntoPlayer(m)
	m.playerState = lyricsPlayState("1", 12*time.Second, 7)

	msgCh1 := runFetchAsync(auxPress(m, "t"))
	waitStarted(t, fake)

	_, cmd2 := m.Update(playerStateMsg(lyricsPlayState("1", 0, 8))) // repeat: new occurrence, same recording
	msgCh2 := runFetchAsync(cmd2)
	waitStarted(t, fake)

	close(fake.gate)
	m.Update(recvLyricsDone(t, msgCh1)) // superseded occurrence
	m.Update(recvLyricsDone(t, msgCh2)) // restarted occurrence
	if frame := auxFrame(m, 110, 32); !strings.Contains(frame, "alpha words") {
		t.Fatalf("restarted occurrence does not show the words:\n%s", frame)
	}
	if got := fake.calls(); len(got) != 2 {
		t.Errorf("fetches = %d, want the superseded one plus the restarted one", len(got))
	}
}

func TestLyricsFailureKinds(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"missing", fmt.Errorf("nope: %w", apple.ErrLyricsMissing), "no lyrics found"},
		{"inaccessible", fmt.Errorf("nope: %w", apple.ErrLyricsInaccessible), "lyrics unavailable"},
		{"temporary", fmt.Errorf("nope: %w", apple.ErrLyricsTemporary), "temporarily unavailable"},
		{"unknown is temporary", errors.New("boom"), "temporarily unavailable"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeLyricsProvider{err: tc.err}
			m := newLyricsModel(t, fake, newMockPlayer())
			stageIntoPlayer(m)
			m.playerState = lyricsPlayState("1", 12*time.Second, 7)

			pressLyricsKey(t, m, "t")
			for range 10 {
				m.Update(tickMsg(time.Now()))
			}
			if got := len(fake.calls()); got != 1 {
				t.Fatalf("fetches = %d, want 1 (no automatic retry loop)", got)
			}
			frame := auxFrame(m, 110, 32)
			if !strings.Contains(frame, tc.want) {
				t.Errorf("frame does not show %q:\n%s", tc.want, frame)
			}
			if !m.vibeAIP.m.st.LyricsOpen() {
				t.Error("a failed lookup must keep the view open on its failure line")
			}
		})
	}
}

func TestLyricsTemporaryFailureRetry(t *testing.T) {
	fake := &fakeLyricsProvider{err: fmt.Errorf("down: %w", apple.ErrLyricsTemporary)}
	mp := newMockPlayer()
	m := newLyricsModel(t, fake, mp)
	stageIntoPlayer(m)
	m.playerState = lyricsPlayState("1", 12*time.Second, 7)

	pressLyricsKey(t, m, "t")
	if frame := auxFrame(m, 110, 32); !strings.Contains(frame, "temporarily unavailable") {
		t.Fatalf("temporary failure not shown:\n%s", frame)
	}

	fake.setDocErr(lyricsTestDoc(lyricCue{10 * time.Second, "alpha words"}), nil)
	pressLyricsKey(t, m, "enter")
	if frame := auxFrame(m, 110, 32); !strings.Contains(frame, "alpha words") {
		t.Fatalf("retry did not load the words:\n%s", frame)
	}
	if got := fake.calls(); len(got) != 2 {
		t.Errorf("fetches = %d, want exactly one retry", len(got))
	}
	if mp.nextCalled || mp.seekCalled {
		t.Error("retry must not restart or move playback")
	}
	if m.playerState.Position != 12*time.Second {
		t.Errorf("position = %v, want unchanged 12s", m.playerState.Position)
	}
}

func TestLyricsInstrumentalDeliveredKind(t *testing.T) {
	fake := &fakeLyricsProvider{
		doc:     lyricsTestDoc(lyricCue{10 * time.Second, "alpha words"}),
		gate:    make(chan struct{}),
		started: make(chan provider.Track, 4),
	}
	m := newLyricsModel(t, fake, newMockPlayer())
	stageIntoPlayer(m)
	m.playerState = lyricsPlayState("1", 12*time.Second, 7)

	_ = runFetchAsync(auxPress(m, "t"))
	waitStarted(t, fake)
	m.Update(lyricsDoneMsg{
		seq: m.lyrics.seq, key: m.lyrics.key, gen: m.lyrics.gen, pgen: m.lyrics.pgen,
		kind: stage.LyricsErrInstrumental,
	})
	if frame := auxFrame(m, 110, 32); !strings.Contains(frame, "instrumental") {
		t.Fatalf("explicit instrumental evidence not shown:\n%s", frame)
	}
	close(fake.gate)
}

// F7: a repeat generation invalidates a loaded, browsed view at once and
// refetches, instead of relabelling the old cursor with the new occurrence.
func TestLyricsRepeatGenerationClearsLoadedBrowse(t *testing.T) {
	fake := &fakeLyricsProvider{doc: chorusDoc}
	m := newLyricsModel(t, fake, newMockPlayer())
	stageIntoPlayer(m)
	m.playerState = lyricsPlayState("1", 12*time.Second, 7)
	m.vibeAIP.m.st.Now("1", 12, true)

	pressLyricsKey(t, m, "t")
	pressLyricsKey(t, m, "down")
	if frame := auxFrame(m, 110, 32); !strings.Contains(frame, "0:14") {
		t.Fatalf("browse selection missing before repeat:\n%s", frame)
	}

	fake.mu.Lock()
	fake.gate = make(chan struct{})
	fake.started = make(chan provider.Track, 4)
	fake.mu.Unlock()

	_, cmd := m.Update(playerStateMsg(lyricsPlayState("1", 0, 8)))
	ch := runFetchAsync(cmd)
	if got := waitStarted(t, fake); got.ID != "1" {
		t.Fatalf("refetch after repeat = %q, want track 1", got.ID)
	}
	frame := auxFrame(m, 110, 32)
	if !m.vibeAIP.m.st.LyricsOpen() {
		t.Fatal("lyrics view closed across the repeat")
	}
	if strings.Contains(frame, "chorus words") {
		t.Errorf("loaded words survived the repeat generation:\n%s", frame)
	}
	if strings.Contains(frame, "bridge words") {
		t.Errorf("loaded words survived the repeat generation:\n%s", frame)
	}

	close(fake.gate)
	m.Update(recvLyricsDone(t, ch))
	frame = auxFrame(m, 110, 32)
	if !strings.Contains(frame, "chorus words") {
		t.Fatalf("restarted occurrence does not show the words:\n%s", frame)
	}
	if strings.Contains(frame, "›") {
		t.Errorf("cursor came back with the restarted occurrence:\n%s", frame)
	}
	if got := fake.calls(); len(got) != 2 {
		t.Errorf("fetches = %d, want the first load plus the repeat refetch", len(got))
	}
}

// F7: losing the track mid-lookup cancels it, and the same track returning
// restarts the lookup instead of leaving the view loading forever.
func TestLyricsNilTrackThenReturnRestartsLookup(t *testing.T) {
	fake := &fakeLyricsProvider{
		doc:     lyricsTestDoc(lyricCue{10 * time.Second, "alpha words"}),
		gate:    make(chan struct{}),
		started: make(chan provider.Track, 4),
	}
	m := newLyricsModel(t, fake, newMockPlayer())
	stageIntoPlayer(m)
	m.playerState = lyricsPlayState("1", 12*time.Second, 7)

	chA := runFetchAsync(auxPress(m, "t"))
	waitStarted(t, fake)

	m.Update(playerStateMsg(player.State{Generation: 8}))
	if frame := auxFrame(m, 110, 32); strings.Contains(frame, "alpha words") {
		t.Fatalf("words shown with no track:\n%s", frame)
	}

	_, cmdBack := m.Update(playerStateMsg(lyricsPlayState("1", 12*time.Second, 9)))
	chB := runFetchAsync(cmdBack)
	if got := waitStarted(t, fake); got.ID != "1" {
		t.Fatalf("restarted fetch = %q, want track 1", got.ID)
	}

	close(fake.gate)
	m.Update(recvLyricsDone(t, chA))
	m.Update(recvLyricsDone(t, chB))
	frame := auxFrame(m, 110, 32)
	if !strings.Contains(frame, "alpha words") {
		t.Fatalf("view stuck after the track returned:\n%s", frame)
	}
	if got := fake.calls(); len(got) != 2 {
		t.Errorf("fetches = %d, want the cancelled one plus the restarted one", len(got))
	}
}

// F3: a failed outcome for a superseded jump (a newer line jump owns the
// burst) must be dropped silently — no raw host error on screen and no
// reset of the newer seek, so its outcome still returns to follow.
func TestLyricsSupersededSeekLineFailureDropped(t *testing.T) {
	lp := &lineSeekIDPlayer{mockPlayer: newMockPlayer()}
	m := openChorusLyrics(t, lp)

	pressLyricsKey(t, m, "down") // 14s bridge line
	pressLyricsKey(t, m, "enter")
	pressLyricsKey(t, m, "down") // 102s chorus two
	pressLyricsKey(t, m, "enter")
	_, targets, ids := lp.idCalls()
	if len(ids) != 2 || targets[1] != 102*time.Second {
		t.Fatalf("calls targets=%v ids=%v, want jumps to 14s then 102s", targets, ids)
	}
	m.seek.mu.Lock()
	seqBefore := m.seek.seq
	m.seek.mu.Unlock()

	stale := lyricsPlayState("1", 12*time.Second, 7)
	stale.SeekLineID = ids[0]
	stale.SeekLineOK = false
	stale.Error = "stream A: segment 3/4: fetch error"
	m.Update(playerStateMsg(stale))

	if m.errMsg != "" {
		t.Fatalf("superseded failure surfaced raw error %q", m.errMsg)
	}
	m.seek.mu.Lock()
	seqAfter := m.seek.seq
	m.seek.mu.Unlock()
	if seqAfter != seqBefore {
		t.Fatalf("superseded failure reset the newest seek: seq %d -> %d", seqBefore, seqAfter)
	}
	frame := auxFrame(m, 110, 32)
	if !strings.Contains(frame, "›") || strings.Contains(frame, "fetch error") {
		t.Fatalf("superseded failure disturbed the browsing jump:\n%s", frame)
	}

	landed := lyricsPlayState("1", 102*time.Second, 7)
	landed.SeekLineID = ids[1]
	landed.SeekLineOK = true
	m.Update(playerStateMsg(landed))
	frame = auxFrame(m, 110, 32)
	if strings.Contains(frame, "›") || strings.Contains(frame, "Enter jump") {
		t.Errorf("newest jump outcome no longer returns to follow after the stale failure:\n%s", frame)
	}
}

// F3: the same failed outcome arriving again (a repeated state broadcast,
// e.g. after a volume change) stays one-shot: no raw error, the localized
// stage retry survives and Enter still retries under a new host sequence.
func TestLyricsRepeatedSeekLineFailureStaysLocalized(t *testing.T) {
	lp := &lineSeekIDPlayer{mockPlayer: newMockPlayer()}
	m := openChorusLyrics(t, lp)

	pressLyricsKey(t, m, "down")
	pressLyricsKey(t, m, "enter")
	_, _, ids := lp.idCalls()
	if len(ids) != 1 {
		t.Fatalf("ids=%v, want one dispatched jump", ids)
	}
	failed := lyricsPlayState("1", 12*time.Second, 7)
	failed.SeekLineID = ids[0]
	failed.SeekLineOK = false
	failed.Error = "stream A: segment 3/4: fetch error"
	m.Update(playerStateMsg(failed))
	if m.errMsg != "" {
		t.Fatalf("matched failure surfaced raw error %q", m.errMsg)
	}

	m.Update(playerStateMsg(failed)) // repeated broadcast of the same outcome
	if m.errMsg != "" {
		t.Fatalf("repeated failure resurfaced raw error %q", m.errMsg)
	}
	frame := auxFrame(m, 110, 32)
	if !strings.Contains(frame, "jump refused") || strings.Contains(frame, "fetch error") {
		t.Errorf("repeated failure lost the localized retry:\n%s", frame)
	}

	pressLyricsKey(t, m, "enter")
	_, targets, ids2 := lp.idCalls()
	if len(targets) != 2 || targets[1] != 14*time.Second || ids2[1] == ids[0] {
		t.Fatalf("retry after repeated failure = targets %v ids %v, want a second 14s jump under a new seq", targets, ids2)
	}
}

// An older jump's success landing after a newer jump was registered is
// stale for the stage outcome, but its position update must not drop the
// newer pending jump: the newest confirmation still returns to follow.
func TestLyricsStaleSuccessKeepsNewerPending(t *testing.T) {
	lp := &lineSeekIDPlayer{mockPlayer: newMockPlayer()}
	m := openChorusLyrics(t, lp)

	pressLyricsKey(t, m, "down") // 14s bridge
	pressLyricsKey(t, m, "enter")
	pressLyricsKey(t, m, "down") // second chorus at 102s
	cmd := auxPress(m, "enter")  // registered, not yet run
	_, _, ids := lp.idCalls()
	if len(ids) != 1 {
		t.Fatalf("ids=%v, want the first jump dispatched", ids)
	}

	old := lyricsPlayState("1", 14200*time.Millisecond, 7)
	old.SeekLineID = ids[0]
	old.SeekLineOK = true
	m.Update(playerStateMsg(old))
	runAll(cmd)
	_, tg, ids := lp.idCalls()
	if len(tg) != 2 || tg[1] != 102*time.Second {
		t.Fatalf("targets=%v, want [14s 102s]", tg)
	}

	landed := lyricsPlayState("1", 102*time.Second, 7)
	landed.SeekLineID = ids[1]
	landed.SeekLineOK = true
	m.Update(playerStateMsg(landed))
	frame := auxFrame(m, 110, 32)
	if strings.Contains(frame, "›") || strings.Contains(frame, "Enter jump") {
		t.Errorf("newest confirmed jump did not return to follow after the stale success:\n%s", frame)
	}
	if m.playerState.Position != 102*time.Second {
		t.Errorf("position=%v, want the confirmed 102s", m.playerState.Position)
	}
}

// After a jump succeeds, its ID stays on the player state. A later,
// unrelated stream failure carrying that same ID must surface instead of
// being swallowed as a repeat of the settled outcome.
func TestLyricsNewFailureAfterSuccessfulJumpSurfaces(t *testing.T) {
	lp := &lineSeekIDPlayer{mockPlayer: newMockPlayer()}
	m := openChorusLyrics(t, lp)

	pressLyricsKey(t, m, "down")
	pressLyricsKey(t, m, "enter")
	_, _, ids := lp.idCalls()
	if len(ids) != 1 {
		t.Fatalf("ids=%v, want one dispatched jump", ids)
	}

	landed := lyricsPlayState("1", 14*time.Second, 7)
	landed.SeekLineID = ids[0]
	landed.SeekLineOK = true
	m.Update(playerStateMsg(landed))
	if m.errMsg != "" {
		t.Fatalf("successful jump surfaced error %q", m.errMsg)
	}

	failed := landed
	failed.Playing = false
	failed.Error = "audio device lost"
	m.Update(playerStateMsg(failed))
	if m.errMsg != "audio device lost" {
		t.Fatalf("new failure after the confirmed jump surfaced as %q, want the raw stream error", m.errMsg)
	}
	if m.playerState.Playing {
		t.Error("player state still claims playing after the failure")
	}
}
