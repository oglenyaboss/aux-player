package tui

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/oglenyaboss/aux-player/internal/provider"
	"github.com/oglenyaboss/aux-player/internal/stage"
	"github.com/oglenyaboss/aux-player/internal/vibeai"
)

func stageKeyMsg(k string) tea.KeyPressMsg {
	switch k {
	case "esc":
		return tea.KeyPressMsg{Code: tea.KeyEsc}
	case "enter":
		return tea.KeyPressMsg{Code: tea.KeyEnter}
	case "space":
		return tea.KeyPressMsg{Code: tea.KeySpace}
	case "left":
		return tea.KeyPressMsg{Code: tea.KeyLeft}
	case "right":
		return tea.KeyPressMsg{Code: tea.KeyRight}
	case "up":
		return tea.KeyPressMsg{Code: tea.KeyUp}
	case "down":
		return tea.KeyPressMsg{Code: tea.KeyDown}
	case "tab":
		return tea.KeyPressMsg{Code: tea.KeyTab}
	case "ctrl+o", "ctrl+e", "ctrl+k", "ctrl+l", "ctrl+f", "ctrl+s", "ctrl+n", "ctrl+r", "ctrl+c":
		return tea.KeyPressMsg{Code: []rune(k)[5], Mod: tea.ModCtrl}
	}
	return tea.KeyPressMsg{Code: []rune(k)[0], Text: k}
}

// stageMsgs flattens the cmd the stage produced: single messages and BatchMsg
// alike; tick commands execute into a timeout msg and are skipped. Every
// command executes exactly once.
func stageMsgs(t *testing.T, cmd tea.Cmd) []tea.Msg {
	t.Helper()
	if cmd == nil {
		return nil
	}
	return flattenStageMsg(t, cmd())
}

func flattenStageMsg(t *testing.T, msg tea.Msg) []tea.Msg {
	t.Helper()
	if _, isTick := msg.(stageTickMsg); isTick {
		return nil
	}
	if batch, ok := msg.(tea.BatchMsg); ok {
		var out []tea.Msg
		for _, c := range batch {
			if c == nil {
				continue
			}
			out = append(out, flattenStageMsg(t, c())...)
		}
		return out
	}
	return []tea.Msg{msg}
}

// stageIntoPlayer drops the scene into its player phase on the fixed tracks.
func stageIntoPlayer(m *Model) {
	ts := vibeTracks()
	tracks := make([]stage.Track, len(ts))
	for i, t := range ts {
		tracks[i] = stageTrack(t, t.Artist+" — "+t.Title)
	}
	m.vibeAIP.m.st.JumpPlay(tracks, 0, 0)
}

func TestStageFullScreen(t *testing.T) {
	m := newModel(nil)
	m.width, m.height = 100, 30
	lines := strings.Split(m.View().Content, "\n")
	if len(lines) != 30 {
		t.Fatalf("frame has %d lines, want 30", len(lines))
	}
	for i, line := range lines {
		if w := ansi.StringWidth(line); w > 100 {
			t.Errorf("line %d width %d exceeds %d: %q", i, w, 100, ansi.Strip(line))
		}
	}
}

func TestStageTrackAlbumReleased(t *testing.T) {
	tr := stageTrack(vibeai.Track{ID: "1", Artist: "Playboi Carti", Title: "Sky", Album: "Whole Lotta Red", Released: "2020-12-25", DurationMs: 61000}, "")
	if tr.Album != "Whole Lotta Red" || tr.Released != "2020-12-25" {
		t.Errorf("Album/Released = %q %q, want Whole Lotta Red / 2020-12-25", tr.Album, tr.Released)
	}
	if tr.Dur != 61 {
		t.Errorf("Dur = %v, want 61 seconds", tr.Dur)
	}
}

func TestStageEscStays(t *testing.T) {
	m := newModel(nil)
	if phase := m.vibeAIP.m.st.Phase(); phase != stage.PhIntro {
		t.Fatalf("phase = %d, want the aux screen open at intro", phase)
	}
	press(m, "esc")
	if phase := m.vibeAIP.m.st.Phase(); phase != stage.PhIntro {
		t.Fatalf("phase = %d, want intro: esc on the input must not close the aux screen", phase)
	}
}

func TestStagePassesSpace(t *testing.T) {
	m := openVibeWithPortion(t)
	stageIntoPlayer(m)
	if _, handled := m.vibeAIP.m.HandleKey(tea.KeyPressMsg{Code: tea.KeySpace}); handled {
		t.Fatal("the scene must pass space through so AUX can pause")
	}
}

func TestStageRateIndex(t *testing.T) {
	m := openVibeWithPortion(t)
	stageIntoPlayer(m)
	m.playerState.Track = &provider.Track{ID: "2"}
	cmd := press(m, "+")
	if cmd == nil {
		t.Fatal("+ must send the rating")
	}
	if got := cmd(); got != (VibeAIRateMsg{Index: 1, Rating: 1}) {
		t.Fatalf("got %#v, want rate index 1 (+1)", got)
	}
}

func TestStageRateNoTrack(t *testing.T) {
	m := openVibeWithPortion(t)
	stageIntoPlayer(m)
	m.playerState.Track = nil
	if cmd := press(m, "+"); cmd != nil {
		t.Fatalf("rate without a playing track must send nothing, got %#v", cmd())
	}
}

func TestStageProgressPhrase(t *testing.T) {
	ruLang(t)
	cfg := testCfg()
	cfg.VibeLang = "ru"
	m := New(cfg, &mockProvider{}, nil, Options{})
	press(m, "enter") // the example query launches the scene
	m.vibeAIP.m.st.Step(2.5)
	if m.vibeAIP.m.st.Phase() != stage.PhLaunch {
		t.Fatalf("phase = %d, want the orb to hold", m.vibeAIP.m.st.Phase())
	}
	m.vibeAIP.m.AddProgress("·describe album Blonde")
	frame := ansi.Strip(m.vibeAIP.m.Frame(110, 32))
	if !strings.Contains(frame, "читаю про Blonde") {
		t.Errorf("frame must show the thought:\n%s", frame)
	}
}

func TestThinkingPhraseLang(t *testing.T) {
	stage.SetLang("en")
	t.Cleanup(func() { stage.SetLang("ru") })
	if got := thinkingPhrase("set_plan"); got != "sketched a plan" {
		t.Errorf("en set_plan = %q", got)
	}
	if got := thinkingPhrase("describe artist Frank Ocean"); got != "reading about Frank Ocean" {
		t.Errorf("en describe = %q", got)
	}
	stage.SetLang("ru")
	if got := thinkingPhrase("set_plan"); got != "наметил план" {
		t.Errorf("ru set_plan = %q", got)
	}
}

func TestStageCoverOnce(t *testing.T) {
	m := newModel(nil)
	tr := vibeai.Track{ID: "1", Artist: "A", Title: "One", ArtworkURL: "https://x/{w}x{h}.jpg"}
	m.vibeAIP.m.AddPick(tr, "A — One", true, "")
	m.vibeAIP.m.AddPick(tr, "A — One", true, "")
	if len(m.vibeAIP.m.want) != 1 {
		t.Fatalf("queued cover fetches = %d, want 1", len(m.vibeAIP.m.want))
	}
	c := m.vibeAIP.m.want[0]
	if c.key != "1" || c.url != "https://x/300x300.jpg" {
		t.Errorf("cover request = %+v, want key 1 at https://x/300x300.jpg", c)
	}
}

func TestStageTickStops(t *testing.T) {
	m := newModel(nil)
	if m.stageWake() == nil {
		t.Fatal("opening the screen must start the tick chain")
	}
	if m.stageWake() != nil {
		t.Fatal("a second wake must not duplicate the chain")
	}
	m.vibeAIP.m.act(stage.Quit{})
	if m.vibeAIP.m.ticking {
		t.Fatal("quit must stop the screen tick chain")
	}
	if cmd := m.handleVibeAIMsg(stageTickMsg(time.Now())); cmd != nil {
		t.Errorf("a tick with the screen closed must end the chain, got %v", cmd)
	}
	if m.vibeAIP.m.ticking {
		t.Error("ticking must be off after the screen closed")
	}
}

func TestStageTickFlushesAnswers(t *testing.T) {
	m := newModel(nil)
	vibeAITypeText(m, "первый запрос")
	m.vibeAIP.m.st.Step(2.5)
	m.handleVibeAIMsg(vibeAIAskMsg{gen: m.vibeAI.gen, qs: []vibeai.Question{{Question: "что по духу?", Options: []string{"новое", "знакомое"}}}})
	m.vibeAIP.m.st.Step(0.3) // the orb takes a quarter second to go
	m.vibeAIP.m.st.Step(0.3)
	if m.vibeAIP.m.st.Phase() != stage.PhAsk {
		t.Fatalf("phase = %d, want ask", m.vibeAIP.m.st.Phase())
	}
	m.vibeAIP.m.st.Step(0.8) // the card accepts an answer only after 0.7s
	if cmd := press(m, "enter"); cmd != nil {
		t.Fatalf("press enter must be silent: %v", stageMsgs(t, cmd))
	}
	base := time.Now()
	found := false
	for i := 0; i < 40 && !found; i++ {
		for _, msg := range stageMsgs(t, m.handleVibeAIMsg(stageTickMsg(base.Add(time.Duration(i)*33*time.Millisecond)))) {
			ans, ok := msg.(VibeAIAnswersMsg)
			if !ok {
				continue
			}
			want := VibeAIAnswersMsg{Answers: []string{"1"}}
			if !reflect.DeepEqual(ans, want) {
				t.Fatalf("answers = %#v, want %#v", ans, want)
			}
			found = true
		}
	}
	if !found {
		t.Error("the answer must reach the bridge via the tick flush")
	}
}

// trackCardQuestion is the two-track question card the bridge hands the scene: options and tracks are parallel, the default is option 2.
func trackCardQuestion() vibeai.Question {
	return vibeai.Question{
		Question: "куда?",
		Options:  []string{"воздух", "соул"},
		Tracks: []vibeai.Track{
			{ID: "t1", Artist: "Frank Ocean", Title: "Self Control", ArtworkURL: "https://x/{w}x{h}.jpg"},
			{ID: "t2", Artist: "Dijon", Title: "Annie"},
		},
		Default: "2",
	}
}

func TestStageTrackCardAll(t *testing.T) {
	ruLang(t)
	cfg := testCfg()
	cfg.VibeLang = "ru"
	m := New(cfg, &mockProvider{}, nil, Options{})
	vibeAITypeText(m, "первый запрос")
	m.vibeAIP.m.st.Step(2.5)
	m.handleVibeAIMsg(vibeAIAskMsg{gen: m.vibeAI.gen, qs: []vibeai.Question{trackCardQuestion()}})
	m.vibeAIP.m.st.Step(0.3) // the orb takes a quarter second to go
	m.vibeAIP.m.st.Step(0.3)
	if m.vibeAIP.m.st.Phase() != stage.PhAsk {
		t.Fatalf("phase = %d, want ask", m.vibeAIP.m.st.Phase())
	}
	frame := ansi.Strip(m.vibeAIP.m.Frame(110, 32))
	for i := 0; i < 30 && (!strings.Contains(frame, "Frank Ocean") || !strings.Contains(frame, "a всё вместе")); i++ {
		m.vibeAIP.m.st.Step(0.3)
		frame = ansi.Strip(m.vibeAIP.m.Frame(110, 32))
	}
	if !strings.Contains(frame, "Frank Ocean") || !strings.Contains(frame, "a всё вместе") {
		t.Fatalf("frame without the track card:\n%s", frame)
	}
	want1 := false
	for _, c := range m.vibeAIP.m.want {
		if c.key == "t1" {
			want1 = true
		}
	}
	if !want1 {
		t.Fatalf("option covers were not requested: want = %+v", m.vibeAIP.m.want)
	}
	m.vibeAIP.m.st.Step(0.8) // the card accepts an answer only after 0.7s
	press(m, "a")
	base := time.Now()
	found := false
	for i := 0; i < 60 && !found; i++ {
		for _, msg := range stageMsgs(t, m.handleVibeAIMsg(stageTickMsg(base.Add(time.Duration(i)*33*time.Millisecond)))) {
			ans, ok := msg.(VibeAIAnswersMsg)
			if !ok {
				continue
			}
			want := VibeAIAnswersMsg{Answers: []string{"all"}}
			if !reflect.DeepEqual(ans, want) {
				t.Fatalf("answers = %#v, want %#v", ans, want)
			}
			found = true
		}
	}
	if !found {
		t.Error("the all answer must reach the bridge via the tick flush")
	}
}

func TestStageTrackCardDefault(t *testing.T) {
	ruLang(t)
	cfg := testCfg()
	cfg.VibeLang = "ru"
	m := New(cfg, &mockProvider{}, nil, Options{})
	vibeAITypeText(m, "первый запрос")
	m.vibeAIP.m.st.Step(2.5)
	m.handleVibeAIMsg(vibeAIAskMsg{gen: m.vibeAI.gen, qs: []vibeai.Question{trackCardQuestion()}})
	m.vibeAIP.m.st.Step(0.3)
	m.vibeAIP.m.st.Step(0.3)
	m.vibeAIP.m.st.Step(0.8)
	if press(m, "enter") != nil {
		t.Error("enter must be accepted silently, the answer rides the ticks")
	}
	base := time.Now()
	found := false
	for i := 0; i < 60 && !found; i++ {
		for _, msg := range stageMsgs(t, m.handleVibeAIMsg(stageTickMsg(base.Add(time.Duration(i)*33*time.Millisecond)))) {
			ans, ok := msg.(VibeAIAnswersMsg)
			if !ok {
				continue
			}
			want := VibeAIAnswersMsg{Answers: []string{"2"}}
			if !reflect.DeepEqual(ans, want) {
				t.Fatalf("answers = %#v, want %#v", ans, want)
			}
			found = true
		}
	}
	if !found {
		t.Error("the default answer must reach the bridge via the tick flush")
	}
}

func TestStageSeekPassesThrough(t *testing.T) {
	plyr := newMockPlayer()
	m := newModel(plyr)
	vibeAITypeText(m, "первый запрос")
	m.playerState.Track = &provider.Track{ID: "1"}
	m.playerState.Position = 30 * time.Second
	cmd := press(m, "left")
	if cmd == nil {
		t.Fatal("left: the scene declines it, the host must keep seeking")
	}
	_ = cmd()
	if !plyr.seekCalled || plyr.seekPos != 20*time.Second {
		t.Errorf("seek: called=%v pos=%v, want 20s back", plyr.seekCalled, plyr.seekPos)
	}
	cmd = press(m, "right")
	if cmd == nil {
		t.Fatal("right: the scene declines it, the host must keep seeking")
	}
	_ = cmd()
	if !plyr.seekCalled || plyr.seekPos != 30*time.Second {
		t.Errorf("seek: called=%v pos=%v, want 30s forward", plyr.seekCalled, plyr.seekPos)
	}
}

// TestStagePlayActions walks the player-phase gestures the bridge listens to.
func TestStagePlayActions(t *testing.T) {
	m := openVibeWithPortion(t)
	stageIntoPlayer(m)
	m.playerState.Track = &provider.Track{ID: "1", Title: "One"}
	_ = press(m, "/")
	for _, r := range "меньше русского" {
		_ = press(m, string(r))
	}
	msgs := stageMsgs(t, press(m, "enter"))
	if len(msgs) != 1 {
		t.Fatalf("/ reply msgs = %#v, want one", msgs)
	}
	say, ok := msgs[0].(VibeAISubmitMsg)
	if !ok || say.Text != "меньше русского" || say.Fresh {
		t.Fatalf("/ reply = %#v, want a non-fresh submit", say)
	}
	m.handleVibeAIMsg(vibeAIDoneMsg{gen: m.vibeAI.gen, tracks: vibeTracks(), later: &vibeai.Question{Question: "убрать хоррор?", Options: []string{"да", "нет"}}})
	msgs = stageMsgs(t, press(m, "1"))
	if len(msgs) != 1 {
		t.Fatalf("toast answer msgs = %#v, want one", msgs)
	}
	later, ok := msgs[0].(VibeAILaterMsg)
	if !ok || later.Raw != "1" {
		t.Fatalf("toast answer = %#v, want raw 1", later)
	}
	p := &sqFakeProvider{}
	m.provider = p
	cmd := press(m, "w")
	if cmd == nil {
		t.Fatal("w in the player produced no save command")
	}
	if len(p.creates) != 0 {
		t.Fatalf("creates = %+v, want no provider IO inside Update", p.creates)
	}
	msgs = stageMsgs(t, cmd)
	if len(p.creates) != 1 || sqIDs(p.creates[0].ids) != "1,2,3" {
		t.Fatalf("creates = %+v, want the confirmed queue 1,2,3", p.creates)
	}
	if len(msgs) != 1 {
		t.Fatalf("save msgs = %#v, want one", msgs)
	}
	done, ok := msgs[0].(saveQueueDoneMsg)
	if !ok {
		t.Fatalf("save result = %#v, want saveQueueDoneMsg", msgs[0])
	}
	_, next := m.Update(done)
	musicFeed(t, m, next)
	// r in the player opens the agent palette for a new stream; nothing is
	// sent and the player stays on screen.
	msgs = stageMsgs(t, press(m, "r"))
	if len(msgs) != 0 {
		t.Fatalf("r msgs = %#v, want none until a request is sent", msgs)
	}
	if !m.vibeAIP.m.st.MusicOpen() {
		t.Fatal("r did not open the agent palette")
	}
	if m.vibeAIP.m.st.Phase() != stage.PhPlay {
		t.Errorf("phase = %d, want play after r", m.vibeAIP.m.st.Phase())
	}
	_ = press(m, "esc")
	if m.vibeAIP.m.st.MusicOpen() || m.vibeAIP.m.st.Phase() != stage.PhPlay {
		t.Error("esc did not return to the same player")
	}
}

// enLang pins the scene language for the English assertions and restores it after.
func enLang(t *testing.T) {
	t.Helper()
	stage.SetLang("en")
	t.Cleanup(func() { stage.SetLang(stage.DefaultLang()) })
}

func TestUpdateNoticeText(t *testing.T) {
	enLang(t)
	if got := (UpdateNoticeMsg{Installed: true, Tag: "v1.2.3"}).text(); got != "AUX updated to v1.2.3" {
		t.Errorf("installed text = %q, want %q", got, "AUX updated to v1.2.3")
	}
	if got := (UpdateNoticeMsg{Tag: "v2.0.0"}).text(); got != "AUX v2.0.0 is available" {
		t.Errorf("available text = %q, want %q", got, "AUX v2.0.0 is available")
	}
}

// The startup notice from Options must reach the screen and wait there.
func TestNew_CarriesUpdateNotice(t *testing.T) {
	m := New(testCfg(), &mockProvider{}, nil, Options{UpdateNotice: &UpdateNoticeMsg{Installed: true, Tag: "v1.2.3"}})
	if m.vibeAIP.m.notice == nil || !m.vibeAIP.m.notice.Installed || m.vibeAIP.m.notice.Tag != "v1.2.3" {
		t.Fatalf("notice = %#v, want the installed v1.2.3 waiting on the screen", m.vibeAIP.m.notice)
	}
}

// stepScene advances the scene by total in 60fps steps, the pace its springs
// are tuned for; one big Step throws them off.
func stepScene(m *Model, total float64) {
	const dt = 1.0 / 60
	for t := 0.0; t < total; t += dt {
		m.vibeAIP.m.st.Step(dt)
	}
}

// A notice sent while the scene is up waits for the player page, toasts there
// exactly once, and never comes back.
func TestUpdateNotice_ToastsOnceInThePlayer(t *testing.T) {
	enLang(t)
	m := newModel(nil)
	m.width, m.height = 160, 45
	base := time.Now()

	m.Update(UpdateNoticeMsg{Installed: true, Tag: "v1.2.3"})
	m.handleVibeAIMsg(stageTickMsg(base))
	if m.vibeAIP.m.notice == nil {
		t.Fatal("a tick outside the player must not spend the notice")
	}

	stageIntoPlayer(m)
	m.handleVibeAIMsg(stageTickMsg(base.Add(time.Second)))
	if m.vibeAIP.m.notice != nil {
		t.Fatal("the player page must spend the notice")
	}
	stepScene(m, 1)
	if frame := ansi.Strip(m.vibeAIP.m.Frame(160, 45)); !strings.Contains(frame, "AUX updated to v1.2.3") {
		t.Fatal("the notice must be on screen in the player")
	}

	// Past the toast's life the line is gone, and no later tick brings it back.
	stepScene(m, 3)
	m.handleVibeAIMsg(stageTickMsg(base.Add(5 * time.Second)))
	stepScene(m, 1)
	if frame := ansi.Strip(m.vibeAIP.m.Frame(160, 45)); strings.Contains(frame, "AUX updated to v1.2.3") {
		t.Fatal("the notice must show exactly once")
	}
}

// FrameKeys R4: ? then down then enter runs the next entry, calling the
// player's Next exactly once.
func TestFrameKeysListNextCallsPlayer(t *testing.T) {
	mp := newMockPlayer()
	m := newModel(mp)
	stageIntoPlayer(m)
	m.playerState.Track = &provider.Track{ID: "1", Title: "One"}
	press(m, "?")
	press(m, "down")
	cmd := press(m, "enter")
	if cmd == nil {
		t.Fatal("enter on the next entry sent nothing")
	}
	_ = stageMsgs(t, cmd)
	if !mp.nextCalled {
		t.Fatal("the next entry did not reach the player")
	}
}

// FrameKeys R2: space on a card reaches the host player as pause and does
// not answer the card.
func TestFrameKeysSpaceOnCardPauses(t *testing.T) {
	mp := newMockPlayer()
	m := newModel(mp)
	m.playerState.Track = &provider.Track{ID: "1", Title: "One"}
	m.playerState.Playing = true
	vibeAITypeText(m, "x")
	m.vibeAIP.m.st.Ask([]stage.Question{{
		Title:   "куда?",
		Options: []string{"воздух", "соул"},
		Tracks: []stage.Track{
			{ID: "t1", Artist: "Frank Ocean", Title: "Self Control"},
			{ID: "t2", Artist: "Dijon", Title: "Annie"},
		},
	}})
	stepScene(m, 3)
	if m.vibeAIP.m.st.Phase() != stage.PhAsk {
		t.Fatalf("phase = %v, want PhAsk", m.vibeAIP.m.st.Phase())
	}
	cmd := press(m, "space")
	if cmd == nil {
		t.Fatal("space on a card sent nothing to the host")
	}
	for _, msg := range stageMsgs(t, cmd) {
		if _, ok := msg.(VibeAIAnswersMsg); ok {
			t.Fatalf("space answered the card: %#v", msg)
		}
	}
	if !mp.pauseCalled {
		t.Fatal("space on a card did not pause the player")
	}
	if _, answered := m.vibeAIP.m.st.Asking(); answered || m.vibeAIP.m.st.Phase() != stage.PhAsk {
		t.Fatal("the card is no longer up after space")
	}
}

// FrameKeys R1: Russian-layout keys reach the host player (т = next), and
// ctrl+с quits at once.
func TestFrameKeysRussianHostKeys(t *testing.T) {
	mp := newMockPlayer()
	m := newModel(mp)
	stageIntoPlayer(m)
	m.playerState.Track = &provider.Track{ID: "1", Title: "One"}
	cmd := press(m, "т")
	if cmd == nil {
		t.Fatal("т on the Russian layout sent nothing")
	}
	_ = stageMsgs(t, cmd)
	if !mp.nextCalled {
		t.Fatal("т did not reach the player as next")
	}

	_, cmd = m.Update(tea.KeyPressMsg{Code: 'с', Mod: tea.ModCtrl})
	if cmd == nil {
		t.Fatal("ctrl+с sent nothing")
	}
	if got := cmd(); got == nil {
		t.Fatal("ctrl+с produced no quit message")
	} else if name := fmt.Sprintf("%T", got); !strings.Contains(name, "Quit") {
		t.Fatalf("ctrl+с produced %T, want a quit", got)
	}
}
