package stage

import (
	"strings"
	"testing"
	"time"
)

func TestFrameReviewFailedSearchEnterRetries(t *testing.T) {
	t.Cleanup(func() { SetLang("ru") })
	SetLang("en")
	m, r := frameKeysPlayer(t, false)
	m.Key("m", "m")
	mlType(m, "calm jazz")
	steps(m, 0.4)
	m.MusicRows(mlLastLoad(t, r).Gen, nil, "boom")
	if !strings.Contains(stripANSI(m.View()), "enter retry") {
		t.Fatal("the failed search does not offer enter retry")
	}
	before := len(recorded[MusicLoad](r))
	m.Key("down", "")
	m.Key("enter", "")
	if len(recorded[MusicLoad](r)) != before+1 {
		t.Fatalf("enter on the failed search sent no retry load: %v", r.acts)
	}
	if len(recorded[Say](r)) != 0 {
		t.Fatalf("enter on the failed search asked the agent: %v", r.acts)
	}
}

func TestFrameReviewSpaceInSettingsDeclines(t *testing.T) {
	m, r := ratedSetup(t)
	m.SetRated([]RatedSong{{ID: "1", Artist: "A", Title: "T1", Kind: "more"}}, "")
	if m.Key("space", " ") {
		t.Fatal("space in the ratings was taken by the stage, want it declined to the host")
	}
	if len(recorded[RatedSet](r)) != 0 {
		t.Fatalf("space changed a rating: %v", r.acts)
	}
	m.Key("enter", "")
	if sets := recorded[RatedSet](r); len(sets) != 1 || sets[0].Kind != "less" {
		t.Fatalf("enter in the ratings = %+v, want the rating flipped", sets)
	}
	m.Key("esc", "")
	if !m.SettingsOpen() {
		t.Fatal("esc from the ratings did not return to the settings list")
	}
	if m.Key("space", " ") {
		t.Fatal("space on the settings list was taken by the stage, want it declined to the host")
	}
}

func TestFrameReviewSettingsRussianNav(t *testing.T) {
	m, _ := frameKeysPlayer(t, false)
	m.OpenSettings(settingsInfo())
	m.Key("о", "о")
	if got := m.settings.sel; got != 1 {
		t.Fatalf("о on the settings list: sel = %d, want 1 (the j key)", got)
	}

	m2, _ := memSetup(t)
	m2.SetMemory([]MemoryEntry{{Text: "hello"}}, "")
	m2.Key("enter", "")
	m2.Key("о", "о")
	if s := m2.settings.mem; s == nil || !strings.Contains(string(s.buf), "о") {
		t.Fatalf("о in the memory editor: buf = %q, want о typed as text", string(s.buf))
	}
}

func TestFrameReviewCtrlKOverSettings(t *testing.T) {
	t.Cleanup(func() { SetLang("ru") })
	SetLang("en")
	m, _ := frameKeysPlayer(t, false)
	m.Key("m", "m")
	m.OpenSettings(settingsInfo())
	before := settingsFrame(m)
	m.Key("ctrl+k", "")
	if !m.help {
		t.Fatal("ctrl+k over the palette with settings open did not open the action list")
	}
	frame := settingsFrame(m)
	if frame == before || !strings.Contains(frame, "close settings") {
		t.Fatalf("the action list over settings is not visible:\n%s", frame)
	}
	for _, e := range m.frameEntries() {
		if e.key == "enter" && e.label == "play / open" {
			t.Fatalf("settings over the palette listed palette entries: %v", m.frameEntries())
		}
	}
	m.Key("esc", "")
	if m.help || !m.SettingsOpen() || !m.MusicOpen() {
		t.Fatal("esc did not leave the settings and the palette standing")
	}
	m.Key("esc", "")
	if m.SettingsOpen() || !m.MusicOpen() {
		t.Fatal("second esc did not close the settings over the palette")
	}
}

func TestFrameReviewCtrlKInTextFields(t *testing.T) {
	m, _ := memSetup(t)
	m.SetMemory([]MemoryEntry{{Text: "hello world"}}, "")
	m.Key("enter", "")
	m.Key("home", "")
	m.Key("ctrl+л", "")
	if !m.help {
		t.Fatal("ctrl+л in the memory editor did not open the action list")
	}
	if s := m.settings.mem; string(s.buf) != "hello world" {
		t.Fatalf("ctrl+k erased the edit: buf = %q", string(s.buf))
	}
	m.Key("esc", "")
	if m.help || m.settings == nil || m.settings.mem == nil || !m.settings.mem.editing {
		t.Fatal("esc did not return to the memory edit")
	}

	m2, _ := frameKeysPlayer(t, false)
	m2.reset()
	askCard(t, m2, []Question{trackQ(1)})
	steps(m2, 1)
	m2.Key("/", "/")
	if !m2.cardTyping {
		t.Fatal("/ did not start the own-words field")
	}
	m2.Key("ctrl+k", "")
	if !m2.help {
		t.Fatal("ctrl+k in the card field did not open the action list")
	}
}

func TestFrameReviewCardListRightStaysLocal(t *testing.T) {
	r := &recorder{}
	m := New(Options{OnAction: r.on})
	m.JumpPlay(threeTracks(), 0, 0)
	m.Step(eventDT)
	m.reset()
	askCard(t, m, []Question{trackQ(1)})
	steps(m, 1)
	m.Key("ctrl+k", "")
	before := m.selIdx
	m.Key("right", "")
	if m.selIdx != before+1 {
		t.Fatalf("right from the list: sel = %d, want %d", m.selIdx, before+1)
	}
	if got := recorded[Transport](r); len(got) != 0 {
		t.Fatalf("right from the card list reached the host: %v", got)
	}
	m.Key("ctrl+k", "")
	m.Key("left", "")
	if m.selIdx != before {
		t.Fatalf("left from the list: sel = %d, want %d", m.selIdx, before)
	}
	if got := recorded[Transport](r); len(got) != 0 {
		t.Fatalf("left from the card list reached the host: %v", got)
	}
}

func TestFrameReviewPaletteRefreshGateAndFollow(t *testing.T) {
	m, _ := mlSearchSetup(t, "bl")
	for _, it := range m.mlMenuItems() {
		if it.kind == mlMenuRefresh {
			t.Fatal("a loaded search offers refresh, which retries nothing")
		}
	}

	m2, r2 := frameKeysPlayer(t, false)
	SetLang("en")
	defer SetLang("ru")
	m2.Key("m", "m")
	mlOpenSection(t, m2, MusicSongs)
	m2.MusicRows(mlLastLoad(t, r2).Gen, nil, "boom")
	runMenuKind(t, m2, mlMenuFollow)
	if !m2.Following() {
		t.Fatal("agent-continues did not toggle on the failed section")
	}
	if got := recorded[MusicFollow](r2); len(got) != 1 || !got[0].On {
		t.Fatalf("MusicFollow = %+v, want one on", got)
	}
}

func TestFrameReviewPlaylistEntries(t *testing.T) {
	m, r := paletteSetup(t, 120, 40, "palette")
	playlistDone(t, m, 3)
	keys := map[string]bool{}
	for _, e := range m.frameEntries() {
		keys[e.key] = true
	}
	if !keys["enter"] || !keys["w"] {
		t.Fatalf("the playlist list = %v, want enter and w entries", m.frameEntries())
	}
	m.Key("ctrl+k", "")
	m.Key("enter", "")
	if len(recorded[Listen](r)) != 1 {
		t.Fatalf("the listen entry sent %v, want one Listen", r.acts)
	}
	m.Key("w", "w")
	if len(recorded[Save](r)) != 1 {
		t.Fatalf("w on the playlist sent %v, want one Save", r.acts)
	}
}

func TestFrameReviewLyricsBrowseEntries(t *testing.T) {
	t.Cleanup(func() { SetLang("ru") })
	SetLang("en")
	m, _, gen := lyOpen(t, lyTracks(), 10.5, true)
	m.SetLyricsSeekPrecise(true)
	m.SetLyrics(gen, lyDoc(t, lyChorusTTML, 200*time.Second))
	m.Key("down", "")
	if !m.ly.browse {
		t.Fatal("down did not start browsing the lyrics")
	}
	keys := map[string]keyEntry{}
	for _, e := range m.frameEntries() {
		keys[e.key] = e
	}
	for _, want := range []string{"up", "down", "enter"} {
		if _, ok := keys[want]; !ok {
			t.Fatalf("the browsing lyrics list = %v, want a %s entry", m.frameEntries(), want)
		}
	}
	if got := keys["esc"].label; got == "close lyrics" {
		t.Fatalf("esc while browsing is labelled %q, want following", got)
	}
	m.Key("ctrl+k", "")
	for i, e := range m.frameEntries() {
		if e.key == "esc" {
			for range i {
				m.Key("down", "")
			}
		}
	}
	m.Key("enter", "")
	if m.ly.browse || !m.LyricsOpen() {
		t.Fatal("the esc entry while browsing did not return to following")
	}
}

func TestFrameReviewUnplayableSaveAgrees(t *testing.T) {
	t.Cleanup(func() { SetLang("ru") })
	SetLang("en")
	m, r := frameKeysPlayer(t, false)
	m.Key("m", "m")
	mlOpenSection(t, m, MusicSongs)
	m.MusicRows(mlLastLoad(t, r).Gen, []MusicItem{{ID: "i.1", Kind: MusicSong, Title: "uploaded", Unplayable: "no match"}}, "")
	m.Key("ctrl+f", "")
	if len(recorded[MusicSave](r)) != 0 {
		t.Fatalf("the shortcut saved an unplayable row: %v", r.acts)
	}
	if m.mu.notice != "no match" {
		t.Fatalf("the shortcut notice = %q, want the unplayable reason", m.mu.notice)
	}
	runMenuKind(t, m, mlMenuFavorite)
	if len(recorded[MusicSave](r)) != 0 {
		t.Fatalf("the menu saved an unplayable row: %v", r.acts)
	}
	if m.mu.notice != "no match" {
		t.Fatalf("the menu notice = %q, want the unplayable reason", m.mu.notice)
	}
}

func TestFrameReviewAgentEnterGate(t *testing.T) {
	t.Cleanup(func() { SetLang("ru") })
	SetLang("en")
	m, _ := frameKeysPlayer(t, false)
	m.Key("/", "/")
	m.Key("ctrl+k", "")
	for _, e := range m.frameEntries() {
		if e.key == "enter" {
			t.Fatalf("the empty agent palette lists send on the status row: %v", m.frameEntries())
		}
	}
	m.Key("esc", "")
	m.Key("down", "")
	m.Key("down", "")
	m.Key("ctrl+k", "")
	found := false
	for _, e := range m.frameEntries() {
		if e.key == "enter" {
			found = true
		}
	}
	if !found {
		t.Fatalf("a quick word selected: the agent list = %v, want a send entry", m.frameEntries())
	}
}

func TestFrameReviewMenuSpaceDeclines(t *testing.T) {
	m, _ := frameKeysPlayer(t, false)
	m.Key("m", "m")
	mlType(m, "jazz")
	m.Key("ctrl+k", "")
	if !m.mu.menu.open {
		t.Fatal("ctrl+k did not open the palette menu")
	}
	if m.Key("space", " ") {
		t.Fatal("space in the palette menu was taken by the stage, want it declined to the host")
	}
	if got := m.mu.list.query; got != "jazz" {
		t.Fatalf("space edited the query behind the menu: %q", got)
	}
	if !m.mu.menu.open {
		t.Fatal("space closed the palette menu")
	}
}

func TestFrameReviewInstantCancelClearsClose(t *testing.T) {
	m, _ := paletteSetup(t, 120, 40, "palette")
	steps(m, 10)
	m.Key("tab", "")
	m.Key("tab", "")
	mlType(m, "hello")
	steps(m, 0.5)
	m.Key("enter", "")
	steps(m, 0.05)
	m.Key("esc", "")
	steps(m, 3)
	if m.Phase() != PhIntro {
		t.Fatalf("phase = %v, want PhIntro after the instant cancel", m.Phase())
	}
	if got := m.mlProgress(); got != 0 {
		t.Fatalf("the closed palette still covers the intro: progress = %.1f", got)
	}
}

func TestFrameReviewRecentIdentity(t *testing.T) {
	m, r := frameKeysPlayer(t, false)
	m.Key("m", "m")
	m.SetRecent([]Track{recentTrack("a", "A", "One"), recentTrack("b", "B", "Two")})
	for range 4 {
		m.Key("down", "")
	}
	if l, ok := m.mlSelected(); !ok || l.it.Title != "One" {
		t.Fatalf("selected = %+v, want the One recent row", l)
	}
	m.Key("ctrl+k", "")
	m.SetRecent([]Track{recentTrack("b", "B", "Two"), recentTrack("a", "A", "One")})
	if l, ok := m.mlSelected(); !ok || l.it.Title != "One" {
		t.Fatalf("after the reorder the selected row = %+v, want One followed by identity", l)
	}
	m.Key("ctrl+f", "")
	if saves := recorded[MusicSave](r); len(saves) != 1 || saves[0].Item.Title != "One" {
		t.Fatalf("ctrl+f saved %+v, want the selected One", saves)
	}

	m.Key("ctrl+k", "")
	m.SetRecent([]Track{recentTrack("b", "B", "Two"), recentTrack("c", "C", "Three")})
	if m.mu.menu.open {
		t.Fatal("evicting the selected recent row left its menu open")
	}
	l, ok := m.mlSelected()
	if !ok || l.kind == mlSong {
		t.Fatalf("after the eviction the selected row = %+v, want the highlight settled on a non-song root row", l)
	}
	m.Key("ctrl+f", "")
	if saves := recorded[MusicSave](r); len(saves) != 1 {
		t.Fatalf("ctrl+f after the eviction saved %+v, want no save of another track", saves)
	}
	m.Key("ctrl+l", "")
	if saves := recorded[MusicSave](r); len(saves) != 1 {
		t.Fatalf("ctrl+l after the eviction saved %+v, want no save of another track", saves)
	}
}

func TestFrameReviewSettingsListEnterEntry(t *testing.T) {
	m, r := frameKeysPlayer(t, false)
	m.OpenSettings(settingsInfo())
	n := 0
	for _, l := range m.settings.lines() {
		if l.row < 0 {
			continue
		}
		if l.row == setRowEggs {
			m.settings.sel = n
		}
		n++
	}
	m.Key("ctrl+k", "")
	idx := -1
	for i, e := range m.frameEntries() {
		if e.key == "enter" {
			idx = i
		}
	}
	if idx < 0 {
		t.Fatalf("the top settings list = %v, want a runnable enter entry", m.frameEntries())
	}
	for range idx {
		m.Key("down", "")
	}
	m.Key("enter", "")
	if got := recorded[Eggs](r); len(got) != 1 {
		t.Fatalf("the enter entry sent %+v, want the selected row run", r.acts)
	}
}

func TestFrameReviewHelpSpaceOverTextField(t *testing.T) {
	r := &recorder{}
	m := New(Options{OnAction: r.on})
	m.SetSize(110, 32)
	for _, ch := range "calm" {
		m.Key(string(ch), string(ch))
	}
	m.Key("ctrl+k", "")
	if !m.help {
		t.Fatal("ctrl+k on the intro did not open the action list")
	}
	if m.Key("space", " ") {
		t.Fatal("space with the list over a text field was taken by the stage, want it declined to the host")
	}
	if !m.help {
		t.Fatal("space closed the action list over the text field")
	}
	if got := m.Input(); got != "calm" {
		t.Fatalf("space edited the text behind the list: input = %q", got)
	}
	m.Key("esc", "")
	if m.help {
		t.Fatal("esc did not close the action list")
	}
	if got := m.Input(); got != "calm" {
		t.Fatalf("after esc the input = %q, want calm kept", got)
	}
}

func TestFrameReviewCtrlSFromMusicKeepsPalette(t *testing.T) {
	m, r := frameKeysPlayer(t, false)
	m.Key("m", "m")
	mlType(m, "jazz")
	m.Key("ctrl+s", "")
	if len(recorded[Settings](r)) != 1 {
		t.Fatalf("ctrl+s in Music sent %v, want one Settings", r.acts)
	}
	if !m.MusicOpen() || m.mu.list.query != "jazz" {
		t.Fatal("ctrl+s closed the palette or lost its query before settings opened")
	}
	m.OpenSettings(settingsInfo())
	m.Key("esc", "")
	if m.SettingsOpen() || !m.MusicOpen() || m.mu.list.query != "jazz" {
		t.Fatal("esc from settings did not return to the palette with its query")
	}

	runMenuKind(t, m, mlMenuSettings)
	if len(recorded[Settings](r)) != 2 {
		t.Fatalf("the settings menu entry sent %v, want a Settings", r.acts)
	}
	if !m.MusicOpen() || m.mu.list.query != "jazz" {
		t.Fatal("the settings menu entry closed the palette or lost its query")
	}
}

func TestFrameReviewQuitWallClock(t *testing.T) {
	m, r := frameKeysPlayer(t, false)
	m.Key("q", "q")
	m.quitWall = time.Now().Add(-3 * time.Second)
	m.Key("q", "q")
	if len(recorded[Quit](r)) != 0 {
		t.Fatalf("q after three real seconds quit: %v", r.acts)
	}
	m.Key("q", "q")
	if len(recorded[Quit](r)) != 1 {
		t.Fatalf("the re-armed second q did not quit: %v", r.acts)
	}
}
