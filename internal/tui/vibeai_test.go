package tui

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/oglenyaboss/aux-player/internal/config"
	"github.com/oglenyaboss/aux-player/internal/player"
	"github.com/oglenyaboss/aux-player/internal/provider"
	"github.com/oglenyaboss/aux-player/internal/stage"
	"github.com/oglenyaboss/aux-player/internal/vibeai"
)

func press(m *Model, k string) tea.Cmd {
	_, cmd := m.Update(stageKeyMsg(k))
	return cmd
}

func vibeTracks() []vibeai.Track {
	return []vibeai.Track{
		{ID: "1", Artist: "A", Title: "One", ArtworkURL: "https://x/{w}x{h}bb.jpg", DurationMs: 61000},
		{ID: "2", Artist: "B", Title: "Two", Favorite: true},
		{ID: "3", Artist: "C", Title: "Three"},
	}
}

func openVibeWithPortion(t *testing.T) *Model {
	t.Helper()
	m := newModel(nil)
	vibeAITypeText(m, "первый запрос")
	m.handleVibeAIMsg(vibeAIDoneMsg{gen: m.vibeAI.gen, tracks: vibeTracks(), elapsed: time.Second})
	return m
}

func startVibeTurn(m *Model) int {
	m.vibeAITurnCmd("", false, false)
	return m.vibeAI.gen
}

func acceptPick(m *Model, gen int, id, artist, title string) {
	m.handleVibeAIMsg(vibeAIPickMsg{gen: gen, pick: vibeai.Pick{
		Track:    vibeai.Track{ID: id, Artist: artist, Title: title},
		Name:     artist + " — " + title,
		Accepted: true,
	}})
}

// vibeAITypeText types a request and submits it, driving the panel through its
// real intro→feed flow.
func vibeAITypeText(m *Model, text string) {
	for _, k := range text {
		press(m, string(k))
	}
	if cmd := press(m, "enter"); cmd != nil {
		m.handleVibeAIMsg(cmd())
	}
}

func TestVibeAIConfigSignalsPath(t *testing.T) {
	cfg := vibeAIConfig(&config.Config{})
	if filepath.Base(cfg.SignalsPath) != "vibe-signals.jsonl" {
		t.Errorf("SignalsPath = %q, want …/vibe-signals.jsonl", cfg.SignalsPath)
	}
	if filepath.Dir(cfg.SignalsPath) != filepath.Dir(cfg.MemoryPath) {
		t.Errorf("SignalsPath dir %q != MemoryPath dir %q", filepath.Dir(cfg.SignalsPath), filepath.Dir(cfg.MemoryPath))
	}
}

func TestVibeAI_TypingDoesNotTriggerGlobals(t *testing.T) {
	m := newModel(nil)
	for _, k := range []string{"q", "l", "v", "/", ":"} {
		press(m, k)
	}
	if phase := m.vibeAIP.m.st.Phase(); phase != stage.PhIntro {
		t.Fatalf("typing in the vibe input leaked to globals: phase=%d", phase)
	}
	press(m, "esc")
	if phase := m.vibeAIP.m.st.Phase(); phase != stage.PhIntro {
		t.Error("esc must not close the vibe screen")
	}
}

func TestVibeAI_SubmitStartsFreshTurn(t *testing.T) {
	m := newModel(nil)
	for _, k := range []string{"j", "a", "z", "z"} {
		press(m, k)
	}
	cmd := press(m, "enter")
	if cmd == nil {
		t.Fatal("enter should submit the request")
	}
	sub, ok := cmd().(VibeAISubmitMsg)
	if !ok || sub.Text != "jazz" || !sub.Fresh {
		t.Fatalf("got %#v, want fresh submit of %q", sub, "jazz")
	}
	m.handleVibeAIMsg(sub)
	if m.vibeAIP.m.st.Phase() != stage.PhLaunch {
		t.Errorf("the scene should launch on the request, phase = %d", m.vibeAIP.m.st.Phase())
	}
}

func TestVibeAI_StaleDoneIgnored(t *testing.T) {
	m := newModel(nil)
	m.vibeAI.gen = 2
	m.handleVibeAIMsg(vibeAIDoneMsg{gen: 1, tracks: vibeTracks()})
	if len(m.vibeAI.tracks) != 0 {
		t.Error("a cancelled turn's result must not land")
	}
}

func TestVibeAI_StreamOnByDefault(t *testing.T) {
	m := newModel(nil)
	if !m.vibeAI.stream {
		t.Error("stream mode must be on by default")
	}
}

func TestVibeAI_AutoplayFromFirstPick(t *testing.T) {
	m := newModel(nil)
	m.vibeAITurnCmd("что-нибудь", true, false)
	gen := m.vibeAI.gen
	acceptPick(m, gen, "1", "A", "One")
	if len(m.queueIDs) != 1 || m.queueIDs[0] != "1" {
		t.Fatalf("queue = %v, want auto-start of the first pick", m.queueIDs)
	}
	if m.playerState.Track == nil || m.playerState.Track.ID != "1" {
		t.Fatalf("playing = %+v, want track 1", m.playerState.Track)
	}
	acceptPick(m, gen, "2", "B", "Two")
	if len(m.queueIDs) != 1 || m.queueIDs[0] != "1" {
		t.Errorf("a second autoplayer pick must not touch the queue, got %v", m.queueIDs)
	}
	m.handleVibeAIMsg(vibeAIDoneMsg{gen: gen, tracks: vibeTracks(), elapsed: time.Second})
	if want := []string{"1", "2", "3"}; len(m.queueIDs) != len(want) || !vibeAIEqual(want, m.queueIDs) {
		t.Errorf("queue = %v, want %v", m.queueIDs, want)
	}
	if len(m.vibeAI.feed.tracks) != 3 {
		t.Errorf("feed = %d tracks, want 3", len(m.vibeAI.feed.tracks))
	}
	if m.vibeAI.autoplay {
		t.Error("autoplay must be consumed by the first portion")
	}
}

func TestVibeAI_AutoplayWithoutPicks(t *testing.T) {
	m := newModel(nil)
	m.vibeAITurnCmd("что-нибудь", true, false)
	gen := m.vibeAI.gen
	m.handleVibeAIMsg(vibeAIDoneMsg{gen: gen, tracks: vibeTracks(), elapsed: time.Second})
	if want := []string{"1", "2", "3"}; len(m.queueIDs) != len(want) || !vibeAIEqual(want, m.queueIDs) {
		t.Fatalf("queue = %v, want %v — the first track must play", m.queueIDs, want)
	}
	if m.playerState.Track == nil || m.playerState.Track.ID != "1" {
		t.Errorf("playing = %+v, want track 1", m.playerState.Track)
	}
}

func TestVibeAI_StalePickIgnored(t *testing.T) {
	m := newModel(nil)
	m.vibeAITurnCmd("что-нибудь", true, false)
	if cmd := m.handleVibeAIMsg(vibeAIPickMsg{gen: m.vibeAI.gen - 1, pick: vibeai.Pick{
		Track:    vibeai.Track{ID: "1", Artist: "A", Title: "One"},
		Name:     "A — One",
		Accepted: true,
	}}); cmd == nil {
		t.Error("a stale pick must keep reading events, so waitVibeAI is expected")
	}
	if len(m.vibeAI.feed.tracks) != 0 {
		t.Errorf("feed = %d tracks, want 0: stale pick must not land", len(m.vibeAI.feed.tracks))
	}
	if len(m.queueIDs) != 0 {
		t.Errorf("queue = %v, want empty", m.queueIDs)
	}
}

func TestVibeAI_RejectedPick(t *testing.T) {
	m := newModel(nil)
	m.vibeAITurnCmd("что-нибудь", true, false)
	m.handleVibeAIMsg(vibeAIPickMsg{gen: m.vibeAI.gen, pick: vibeai.Pick{Name: "X — Y", Reason: "не нашлось в Apple Music"}})
	if len(m.vibeAI.feed.tracks) != 0 {
		t.Errorf("feed = %d tracks, want 0 after a rejected pick", len(m.vibeAI.feed.tracks))
	}
}

func TestVibeAILatePickAfterDoneIgnored(t *testing.T) {
	m := newModel(nil)
	vibeAITypeText(m, "первый запрос")
	gen := m.vibeAI.gen
	acceptPick(m, gen, "1", "A", "One")
	m.handleVibeAIMsg(vibeAIDoneMsg{gen: gen, tracks: vibeTracks(), elapsed: time.Second})
	if cmd := m.handleVibeAIMsg(vibeAIPickMsg{gen: gen, pick: vibeai.Pick{
		Track:    vibeai.Track{ID: "3", Artist: "C", Title: "Three"},
		Name:     "C — Three",
		Accepted: true,
	}}); cmd == nil {
		t.Fatal("a late pick must return waitVibeAI, otherwise reading the channel stops")
	}
	if len(m.vibeAI.feed.tracks) != 3 {
		t.Fatalf("feed = %d tracks, want 3: a late pick must not change the feed", len(m.vibeAI.feed.tracks))
	}
	if want := []string{"1", "2", "3"}; !vibeAIEqual(want, m.queueIDs) {
		t.Fatalf("queue = %v, want %v", m.queueIDs, want)
	}
	if m.vibeAIP.m.feed != m.vibeAI.feed {
		t.Errorf("the screen must read the bridge's feed, not a copy")
	}
}

func TestVibeAILateAskAfterDoneIgnored(t *testing.T) {
	m := newModel(nil)
	vibeAITypeText(m, "первый запрос")
	gen := m.vibeAI.gen
	acceptPick(m, gen, "1", "A", "One")
	m.handleVibeAIMsg(vibeAIDoneMsg{gen: gen, tracks: vibeTracks(), elapsed: time.Second})
	if cmd := m.handleVibeAIMsg(vibeAIAskMsg{gen: gen, qs: []vibeai.Question{{Question: "ещё?", Options: []string{"да", "нет"}}}}); cmd == nil {
		t.Fatal("a late question must return waitVibeAI, otherwise reading the channel stops")
	}
	if m.vibeAIP.m.st.Phase() == stage.PhAsk {
		t.Error("a late question must not capture keys")
	}
}

func TestVibeAI_StreamAppendsWhileOn(t *testing.T) {
	m := openVibeWithPortion(t)
	m.playerState.Track = &m.queueTracks[len(m.queueTracks)-1]
	m.playerState.QueuePos = len(m.queueTracks)
	next := []vibeai.Track{{ID: "4", Artist: "D", Title: "Four"}, {ID: "5", Artist: "E", Title: "Five"}}
	done := func() vibeAIDoneMsg {
		return vibeAIDoneMsg{gen: startVibeTurn(m), tracks: next, elapsed: time.Second}
	}
	m.handleVibeAIMsg(done())
	before := len(m.queueIDs)
	if before != 5 {
		t.Fatalf("the stream had to add 2 tracks to the queue, got %d", before)
	}
	m.handleVibeAIMsg(VibeAIActionMsg{Action: VibeAIStream})
	m.handleVibeAIMsg(done())
	if len(m.queueIDs) != before {
		t.Errorf("queue = %v, with the stream off it must stay unchanged", m.queueIDs)
	}
}

func TestVibeAI_PlayFromCursor(t *testing.T) {
	m := openVibeWithPortion(t)
	m.player = newMockPlayer()
	// The feed-cursor play gesture lived on the removed views screen; the bridge
	// contract itself is unchanged and drives the queue from any index.
	cmd := m.handleVibeAIMsg(VibeAIActionMsg{Action: VibeAIPlay, Index: 1})
	if cmd == nil {
		t.Fatal("play from an index must run")
	}
	_, _ = m.Update(cmd())
	if len(m.queueTracks) != 2 || m.queueIDs[0] != "2" || m.playerState.Track.Title != "Two" {
		t.Fatalf("queue = %v, now playing %v", m.queueIDs, m.playerState.Track)
	}
}

func TestVibeAI_QueueAppends(t *testing.T) {
	m := openVibeWithPortion(t)
	m.queueTracks = []provider.Track{{ID: "x"}}
	m.queueIDs = []string{"x"}
	m.handleVibeAIMsg(VibeAIActionMsg{Action: VibeAIQueue})
	if len(m.queueIDs) != 4 || m.queueIDs[3] != "3" {
		t.Fatalf("queue = %v", m.queueIDs)
	}
}

func TestVibeAI_ProviderTracks(t *testing.T) {
	got := vibeAIProviderTracks(vibeTracks())[0]
	if got.CatalogID != "1" || got.ArtworkURL != "https://x/300x300bb.jpg" || got.Duration != 61*time.Second {
		t.Fatalf("got %+v", got)
	}
	if PlaybackID(got) != "1" {
		t.Error("playback id should be the catalog id")
	}
}

func TestVibeAI_SaveTwiceSamePortion(t *testing.T) {
	m := openVibeWithPortion(t)
	p := &sqFakeProvider{}
	m.provider = p
	cmd := m.handleVibeAIMsg(VibeAIActionMsg{Action: VibeAISave})
	if cmd == nil {
		t.Fatal("first save should run")
	}
	musicFeed(t, m, cmd)
	if len(p.creates) != 1 || sqIDs(p.creates[0].ids) != "1,2,3" {
		t.Fatalf("creates = %+v, want the whole queue 1,2,3", p.creates)
	}
	if got := m.handleVibeAIMsg(VibeAIActionMsg{Action: VibeAISave}); got != nil {
		t.Error("saving the same queue twice should be a no-op")
	}
	m.vibeAITurnCmd("", false, false)
	m.queueTracks = append(m.queueTracks, provider.Track{ID: "4", CatalogID: "4", Title: "Four"})
	m.queueIDs = append(m.queueIDs, "4")
	cmd = m.handleVibeAIMsg(VibeAIActionMsg{Action: VibeAISave})
	if cmd == nil {
		t.Fatal("a new tail should append to the linked playlist")
	}
	musicFeed(t, m, cmd)
	if len(p.creates) != 1 || len(p.adds) != 1 || p.adds[0] != (sqAdd{playlistID: "p.1", trackID: "4"}) {
		t.Fatalf("creates = %+v adds = %+v, want 4 only appended", p.creates, p.adds)
	}
}

func TestVibeAI_Outcome(t *testing.T) {
	long := vibeai.Track{ID: "1", Artist: "A", Title: "T", DurationMs: 200000}
	cases := []struct {
		pos  time.Duration
		want vibeai.Outcome
	}{
		{150 * time.Second, vibeai.Outcome{ID: "1", Artist: "A", Title: "T", Kind: "played", PosSec: 150, DurSec: 200}},
		{100 * time.Second, vibeai.Outcome{ID: "1", Artist: "A", Title: "T", Kind: "played", PosSec: 100, DurSec: 200}},
		{99 * time.Second, vibeai.Outcome{ID: "1", Artist: "A", Title: "T", Kind: "skip_mid", PosSec: 99, DurSec: 200}},
		{12 * time.Second, vibeai.Outcome{ID: "1", Artist: "A", Title: "T", Kind: "skip_early", PosSec: 12, DurSec: 200}},
	}
	for _, c := range cases {
		if got := vibeAIOutcome(long, c.pos); got != c.want {
			t.Errorf("vibeAIOutcome(pos %s) = %+v, want %+v", c.pos, got, c.want)
		}
	}
	unknown := vibeai.Track{ID: "2", Artist: "B", Title: "U"}
	if got := vibeAIOutcome(unknown, 125*time.Second); got.Kind != "played" {
		t.Errorf("unknown duration, pos 125s: kind = %q, want played", got.Kind)
	}
	if got := vibeAIOutcome(unknown, 60*time.Second); got.Kind != "skip_mid" {
		t.Errorf("unknown duration, pos 60s: kind = %q, want skip_mid", got.Kind)
	}
}

func TestVibeAI_FeedPlayFromIndex(t *testing.T) {
	m := openVibeWithPortion(t)
	m.playerState.Track = &m.queueTracks[len(m.queueTracks)-1]
	m.playerState.QueuePos = len(m.queueTracks)
	next := []vibeai.Track{{ID: "4", Artist: "D", Title: "Four"}, {ID: "5", Artist: "E", Title: "Five"}}
	m.handleVibeAIMsg(vibeAIDoneMsg{gen: startVibeTurn(m), tracks: next, elapsed: time.Second})
	if len(m.vibeAI.feed.tracks) != 5 {
		t.Fatalf("feed = %d tracks, want 5", len(m.vibeAI.feed.tracks))
	}
	m.handleVibeAIMsg(VibeAIActionMsg{Action: VibeAIPlay, Index: 3})
	if len(m.queueIDs) != 2 || m.queueIDs[0] != "4" || m.queueIDs[1] != "5" {
		t.Fatalf("queue = %v, want [4 5]", m.queueIDs)
	}
}

func TestVibeAI_PlayIndexOutOfBounds(t *testing.T) {
	m := openVibeWithPortion(t)
	n := len(m.queueIDs)
	if n == 0 {
		t.Fatal("fixture broken: queue must hold the portion")
	}
	for _, idx := range []int{-1, n + 99} {
		if cmd := m.handleVibeAIMsg(VibeAIActionMsg{Action: VibeAIPlay, Index: idx}); cmd != nil {
			t.Errorf("play at index %d must be a no-op, got cmd", idx)
		}
	}
	if len(m.queueIDs) != n {
		t.Errorf("queue = %v, the queue must not have changed", m.queueIDs)
	}
}

func TestVibeAINoteLeavePending(t *testing.T) {
	m := openVibeWithPortion(t)
	m.vibeAI.stream = false
	m.handleVibeAIMsg(VibeAIActionMsg{Action: VibeAIPlay, Index: 0})
	t1 := &provider.Track{ID: "1", Title: "One"}
	t2 := &provider.Track{ID: "2", Title: "Two"}
	m.Update(playerStateMsg{Track: t1, Position: 15 * time.Second})
	m.Update(playerStateMsg{Track: t2, Position: 0})
	if len(m.vibeAI.pending) != 1 {
		t.Fatalf("pending = %+v, want one outcome", m.vibeAI.pending)
	}
	o := m.vibeAI.pending[0]
	if o.ID != "1" || o.Kind != "skip_early" || o.PosSec != 15 || o.DurSec != 61 {
		t.Errorf("pending[0] = %+v, want skip_early ID 1 at 15s", o)
	}
	m.Update(playerStateMsg{Track: t1, Position: 500 * time.Millisecond})
	m.Update(playerStateMsg{Track: t2, Position: 0})
	if len(m.vibeAI.pending) != 1 {
		t.Errorf("pos < 1s must be ignored, pending = %+v", m.vibeAI.pending)
	}
	m.Update(playerStateMsg{Track: &provider.Track{ID: "x"}, Position: 30 * time.Second})
	m.Update(playerStateMsg{Track: &provider.Track{ID: "3", Title: "Three"}, Position: 0})
	if len(m.vibeAI.pending) != 1 {
		t.Errorf("non-vibe track must be ignored, pending = %+v", m.vibeAI.pending)
	}
}

func TestVibeAINoteLeaveViaStateMsg(t *testing.T) {
	m := openVibeWithPortion(t)
	m.vibeAI.stream = false
	m.handleVibeAIMsg(VibeAIActionMsg{Action: VibeAIPlay, Index: 0})
	m.Update(playerStateMsg{Track: m.playerState.Track, Position: 30 * time.Second})
	m.Update(playerStateMsg{Track: &provider.Track{ID: "2", Title: "Two"}, Position: 0})
	found := false
	for _, o := range m.vibeAI.pending {
		if o.ID == "1" && o.Kind == "skip_mid" {
			found = true
		}
	}
	if !found {
		t.Fatalf("pending = %+v, want skip_mid for ID 1", m.vibeAI.pending)
	}
}

func TestVibeAIOutcomesAcrossNilTrack(t *testing.T) {
	m := openVibeWithPortion(t)
	m.vibeAI.stream = false
	m.Update(playerStateMsg{Track: &provider.Track{ID: "1"}, Position: 30 * time.Second})
	m.Update(playerStateMsg{Position: 0})
	m.Update(playerStateMsg{Track: &provider.Track{ID: "2"}, Position: 0})
	want := []vibeai.Outcome{{ID: "1", Artist: "A", Title: "One", Kind: "skip_mid", PosSec: 30, DurSec: 61}}
	if !reflect.DeepEqual(m.vibeAI.pending, want) {
		t.Errorf("pending = %+v, want %+v (one outcome with the position before the switch)", m.vibeAI.pending, want)
	}
}

func TestVibeAIOutcomesSameTrackAtZero(t *testing.T) {
	m := openVibeWithPortion(t)
	m.vibeAI.stream = false
	m.Update(playerStateMsg{Track: &provider.Track{ID: "1"}, Position: 30 * time.Second})
	m.Update(playerStateMsg{Track: &provider.Track{ID: "1"}, Position: 0})
	m.Update(playerStateMsg{Track: &provider.Track{ID: "2"}, Position: 0})
	want := []vibeai.Outcome{{ID: "1", Artist: "A", Title: "One", Kind: "skip_mid", PosSec: 30, DurSec: 61}}
	if !reflect.DeepEqual(m.vibeAI.pending, want) {
		t.Errorf("pending = %+v, want %+v (Position 0 must not overwrite heardPos)", m.vibeAI.pending, want)
	}
}

func TestVibeAIOutcomesRepeatStatesNoDouble(t *testing.T) {
	m := openVibeWithPortion(t)
	m.vibeAI.stream = false
	m.Update(playerStateMsg{Track: &provider.Track{ID: "1"}, Position: 15 * time.Second})
	m.Update(playerStateMsg{Track: &provider.Track{ID: "2"}, Position: 0})
	m.Update(playerStateMsg{Track: &provider.Track{ID: "2"}, Position: 3 * time.Second})
	m.Update(playerStateMsg{Track: &provider.Track{ID: "2"}, Position: 5 * time.Second})
	want := []vibeai.Outcome{{ID: "1", Artist: "A", Title: "One", Kind: "skip_early", PosSec: 15, DurSec: 61}}
	if !reflect.DeepEqual(m.vibeAI.pending, want) {
		t.Errorf("pending = %+v, want exactly %+v", m.vibeAI.pending, want)
	}
}

func TestVibeAIOutcomesPlayedNoSkipInView(t *testing.T) {
	m := openVibeWithPortion(t)
	m.vibeAI.stream = false
	m.Update(playerStateMsg{Track: &provider.Track{ID: "1"}, Position: 60 * time.Second})
	m.Update(playerStateMsg{Track: &provider.Track{ID: "2"}, Position: 0})
	if len(m.vibeAI.pending) == 0 {
		t.Fatal("pending is empty, want the recorded outcome")
	}
	if m.vibeAI.pending[0].Kind != "played" {
		t.Errorf("pending[0].Kind = %q, want played", m.vibeAI.pending[0].Kind)
	}
}

func TestVibeAIOutcomesSubSecondIgnored(t *testing.T) {
	m := openVibeWithPortion(t)
	m.Update(playerStateMsg{Track: &provider.Track{ID: "1"}, Position: 500 * time.Millisecond})
	m.Update(playerStateMsg{Track: &provider.Track{ID: "2"}, Position: 0})
	if len(m.vibeAI.pending) != 0 {
		t.Errorf("pending = %+v, want empty: a position < 1s gives no outcome", m.vibeAI.pending)
	}
}

func TestVibeAIOutcomesNonVibeTrackIgnored(t *testing.T) {
	m := openVibeWithPortion(t)
	m.Update(playerStateMsg{Track: &provider.Track{ID: "x"}, Position: 30 * time.Second})
	m.Update(playerStateMsg{Track: &provider.Track{ID: "2"}, Position: 0})
	if len(m.vibeAI.pending) != 0 {
		t.Errorf("pending = %+v, want empty: a track outside the vibe selection gives no outcome", m.vibeAI.pending)
	}
}

// readVibeSignals returns the non-empty lines of the signals file under the
// test's own HOME.
func readVibeSignals(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(vibeSignalsPath()) //nolint:gosec // G304: the test's own signals file
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for line := range strings.SplitSeq(string(data), "\n") {
		if strings.TrimSpace(line) != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

func TestManualPlaysWriteNeutralLine(t *testing.T) {
	isolatedHome(t)
	m := New(&config.Config{}, &mockProvider{}, nil, Options{})
	m.Update(playerStateMsg{Track: &provider.Track{ID: "a1", Artist: "Art", Title: "One", Duration: 200 * time.Second}, Position: 190 * time.Second})
	m.Update(playerStateMsg{Track: &provider.Track{ID: "a2", Duration: 200 * time.Second}, Position: 5 * time.Second})
	m.Update(playerStateMsg{Track: &provider.Track{ID: "a3", Duration: 200 * time.Second}, Position: 5 * time.Second})
	m.Update(playerStateMsg{Track: &provider.Track{ID: "a4"}, Position: 0})
	lines := readVibeSignals(t)
	if len(lines) != 1 {
		t.Fatalf("signals = %d lines, want exactly 1 (%q)", len(lines), lines)
	}
	var rec map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &rec); err != nil {
		t.Fatalf("decode %q: %v", lines[0], err)
	}
	want := map[string]any{
		"kind": "played", "source": "manual", "id": "a1",
		"artist": "Art", "title": "One", "pos": float64(190), "dur": float64(200),
	}
	for k, v := range want {
		if rec[k] != v {
			t.Errorf("%q = %v, want %v", k, rec[k], v)
		}
	}
	if s, _ := rec["session"].(string); s != "" {
		t.Errorf("session = %q, want empty", s)
	}
}

func TestManualPlaysWithAgentPortion(t *testing.T) {
	isolatedHome(t)
	m := openVibeWithPortion(t)
	m.vibeAI.stream = false
	m.handleVibeAIMsg(VibeAIActionMsg{Action: VibeAIPlay, Index: 0})
	m.Update(playerStateMsg{Track: &provider.Track{ID: "1"}, Position: 40 * time.Second})
	m.Update(playerStateMsg{Track: &provider.Track{ID: "m1", Artist: "M", Title: "Manual", Duration: 100 * time.Second}, Position: 60 * time.Second})
	m.Update(playerStateMsg{Track: &provider.Track{ID: "2"}, Position: 0})
	want := []vibeai.Outcome{{ID: "1", Artist: "A", Title: "One", Kind: "played", PosSec: 40, DurSec: 61}}
	if !reflect.DeepEqual(m.vibeAI.pending, want) {
		t.Fatalf("pending = %+v, want %+v: a served track keeps its agent outcome", m.vibeAI.pending, want)
	}
	lines := readVibeSignals(t)
	if len(lines) != 1 {
		t.Fatalf("signals = %d lines, want exactly 1 (%q)", len(lines), lines)
	}
	var rec map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &rec); err != nil {
		t.Fatalf("decode %q: %v", lines[0], err)
	}
	if rec["id"] != "m1" || rec["source"] != "manual" || rec["kind"] != "played" {
		t.Errorf("manual line = %v", rec)
	}
}

func TestManualSkipWritesNothing(t *testing.T) {
	isolatedHome(t)
	m := New(&config.Config{}, &mockProvider{}, nil, Options{})
	m.Update(playerStateMsg{Track: &provider.Track{ID: "m1", Artist: "M", Title: "Manual", Duration: 200 * time.Second}, Position: 20 * time.Second})
	m.Update(playerStateMsg{Track: &provider.Track{ID: "m2"}, Position: 0})
	if lines := readVibeSignals(t); len(lines) != 0 {
		t.Fatalf("signals = %q, want none: a manual skip writes nothing", lines)
	}
}

func TestVibeAIOutcomesPlayActionNoDouble(t *testing.T) {
	m := openVibeWithPortion(t)
	m.vibeAI.stream = false
	m.Update(playerStateMsg{Track: &provider.Track{ID: "1"}, Position: 20 * time.Second})
	m.handleVibeAIMsg(VibeAIActionMsg{Action: VibeAIPlay, Index: 1})
	m.Update(playerStateMsg{Track: &provider.Track{ID: "1"}, Position: 20 * time.Second})
	m.Update(playerStateMsg{Track: &provider.Track{ID: "2"}, Position: 0})
	n := 0
	for _, o := range m.vibeAI.pending {
		if o.ID == "1" {
			n++
		}
		if o.ID == "1" && (o.Kind != "skip_early" || o.PosSec != 20) {
			t.Errorf("pending %+v, want skip_early at 20s", o)
		}
	}
	if n != 1 {
		t.Errorf("outcomes for track 1 = %d, want 1 (play must not give a double outcome), pending = %+v", n, m.vibeAI.pending)
	}
}

func TestVibeAIOutcomesTwoTransitions(t *testing.T) {
	m := openVibeWithPortion(t)
	m.vibeAI.stream = false
	m.Update(playerStateMsg{Track: &provider.Track{ID: "1"}, Position: 30 * time.Second})
	m.Update(playerStateMsg{Track: &provider.Track{ID: "2"}, Position: 130 * time.Second})
	m.Update(playerStateMsg{Track: &provider.Track{ID: "3"}, Position: 0})
	want := []vibeai.Outcome{
		{ID: "1", Artist: "A", Title: "One", Kind: "skip_mid", PosSec: 30, DurSec: 61},
		{ID: "2", Artist: "B", Title: "Two", Kind: "played", PosSec: 130},
	}
	if !reflect.DeepEqual(m.vibeAI.pending, want) {
		t.Errorf("pending = %+v, want %+v", m.vibeAI.pending, want)
	}
}

func TestVibeAITurnCmdTakesPending(t *testing.T) {
	m := openVibeWithPortion(t)
	m.vibeAI.pending = []vibeai.Outcome{{ID: "1", Kind: "skip_early", PosSec: 15}}
	if m.vibeAITurnCmd("", false, true) == nil {
		t.Fatal("turn cmd expected")
	}
	if len(m.vibeAI.pending) != 0 {
		t.Errorf("pending = %+v, want moved out", m.vibeAI.pending)
	}
}

func TestVibeAI_LaterQuestionAndAnswer(t *testing.T) {
	m := newModel(nil)
	m.vibeAITurnCmd("что-нибудь", true, false)
	gen := m.vibeAI.gen
	m.handleVibeAIMsg(vibeAIDoneMsg{
		gen:    gen,
		tracks: vibeTracks(),
		later:  &vibeai.Question{Question: "убрать хоррор?", Options: []string{"да", "нет"}},
	})
	if m.vibeAI.later == nil {
		t.Fatal("the later question did not get into the state")
	}
	m.handleVibeAIMsg(VibeAILaterMsg{Raw: "1"})
	ans := m.vibeAI.laterAnswers
	if len(ans) != 1 || ans[0].q.Question != "убрать хоррор?" || ans[0].raw != "1" || m.vibeAI.later != nil {
		t.Fatalf("laterAnswers = %+v, later = %v", ans, m.vibeAI.later)
	}
	next := startVibeTurn(m)
	if len(m.vibeAI.laterAnswers) != 0 {
		t.Errorf("laterAnswers must go into the turn and be cleared, got %+v", m.vibeAI.laterAnswers)
	}
	if next != gen+1 || m.vibeAI.gen != next {
		t.Fatalf("turn gen: got %d (model %d), want %d", next, m.vibeAI.gen, gen+1)
	}
}

func TestVibeAI_AbortedTurnTrimsPicks(t *testing.T) {
	make := func(t *testing.T) *Model {
		t.Helper()
		m := newModel(nil)
		m.vibeAITurnCmd("что-нибудь", true, false)
		acceptPick(m, m.vibeAI.gen, "1", "A", "One")
		acceptPick(m, m.vibeAI.gen, "2", "B", "Two")
		if len(m.vibeAI.feed.tracks) != 2 {
			t.Fatalf("fixture broken: feed = %d tracks, want 2", len(m.vibeAI.feed.tracks))
		}
		return m
	}
	m := make(t)
	m.cancelVibeAI()
	if len(m.vibeAI.feed.tracks) != 0 {
		t.Errorf("cancel: feed = %d tracks, want 0", len(m.vibeAI.feed.tracks))
	}
	if m.vibeAI.autoplay {
		t.Error("cancel must turn off autostart")
	}
	failed := make(t)
	failed.handleVibeAIMsg(vibeAIDoneMsg{gen: failed.vibeAI.gen, err: errors.New("boom")})
	if len(failed.vibeAI.feed.tracks) != 0 {
		t.Errorf("error: feed = %d tracks, want 0", len(failed.vibeAI.feed.tracks))
	}
	if failed.vibeAI.autoplay {
		t.Error("a turn error must turn off autostart")
	}
}

// TestVibeAI_FeedOneSourceAcrossScenarios pins the one feed after every event
// that used to update two hand-synced mirrors — cancel, error, restart,
// portion-done and hand-off — and that the rating index the screen sends
// names the same track the bridge reads back from the feed.
func TestVibeAI_FeedOneSourceAcrossScenarios(t *testing.T) {
	if m := newModel(nil); m.vibeAIP.m.feed != m.vibeAI.feed {
		t.Fatal("the screen must share the bridge's feed, not keep a copy")
	}

	picksOpen := func(t *testing.T) *Model {
		t.Helper()
		m := newModel(nil)
		m.vibeAITurnCmd("что-нибудь", true, false)
		acceptPick(m, m.vibeAI.gen, "1", "A", "One")
		acceptPick(m, m.vibeAI.gen, "2", "B", "Two")
		if len(m.vibeAI.feed.tracks) != 2 || m.vibeAI.feed.open != 0 {
			t.Fatalf("fixture broken: feed = %d tracks, open = %d, want 2 picks over an empty portion", len(m.vibeAI.feed.tracks), m.vibeAI.feed.open)
		}
		return m
	}
	feedIDs := func(m *Model) []string {
		ids := make([]string, len(m.vibeAI.feed.tracks))
		for i, tr := range m.vibeAI.feed.tracks {
			ids[i] = tr.ID
		}
		return ids
	}
	wantEmpty := func(t *testing.T, m *Model, site string) {
		t.Helper()
		if len(m.vibeAI.feed.tracks) != 0 || m.vibeAI.feed.open != 0 {
			t.Fatalf("%s: feed = %v open = %d, want empty", site, feedIDs(m), m.vibeAI.feed.open)
		}
	}
	ratePlaying := func(t *testing.T, m *Model, id string, wantIdx int) {
		t.Helper()
		m.playerState.Track = &provider.Track{ID: id}
		got := press(m, "+")()
		rate, ok := got.(VibeAIRateMsg)
		if !ok || rate.Index != wantIdx || rate.Rating != 1 {
			t.Fatalf("rate %s: got %#v, want index %d", id, got, wantIdx)
		}
		if named := m.vibeAI.feed.tracks[rate.Index].ID; named != id {
			t.Fatalf("rate %s: index %d names track %q in the bridge's feed", id, rate.Index, named)
		}
		m.handleVibeAIMsg(rate)
		if len(m.vibeAI.pending) != 1 || m.vibeAI.pending[0].ID != id {
			t.Fatalf("rate %s: pending = %+v, want the outcome on the playing track", id, m.vibeAI.pending)
		}
	}

	t.Run("cancel", func(t *testing.T) {
		m := picksOpen(t)
		m.cancelVibeAI()
		wantEmpty(t, m, "cancel")
	})

	t.Run("error", func(t *testing.T) {
		m := picksOpen(t)
		m.handleVibeAIMsg(vibeAIDoneMsg{gen: m.vibeAI.gen, err: errors.New("boom")})
		wantEmpty(t, m, "error")
	})

	t.Run("restart", func(t *testing.T) {
		m := picksOpen(t)
		m.vibeAIP.m.act(stage.Restart{})
		for _, msg := range stageMsgs(t, m.vibeAIP.m.flush()) {
			m.handleVibeAIMsg(msg)
		}
		wantEmpty(t, m, "restart")
	})

	t.Run("portion done", func(t *testing.T) {
		m := picksOpen(t)
		m.handleVibeAIMsg(vibeAIDoneMsg{gen: m.vibeAI.gen, tracks: vibeTracks(), elapsed: time.Second})
		if ids := feedIDs(m); !vibeAIEqual([]string{"1", "2", "3"}, ids) {
			t.Fatalf("portion done: feed = %v, want the final tracks to replace the picks", ids)
		}
		if m.vibeAI.feed.open != 3 {
			t.Fatalf("portion done: open = %d, want 3", m.vibeAI.feed.open)
		}
		stageIntoPlayer(m)
		ratePlaying(t, m, "2", 1)
	})

	t.Run("handoff", func(t *testing.T) {
		m := openVibeWithPortion(t)
		stageIntoPlayer(m)
		m.handleVibeAIMsg(vibeAIDoneMsg{gen: startVibeTurn(m), tracks: []vibeai.Track{
			{ID: "4", Artist: "D", Title: "Four"},
			{ID: "5", Artist: "E", Title: "Five"},
		}, elapsed: time.Second})
		if ids := feedIDs(m); !vibeAIEqual([]string{"1", "2", "3"}, ids) || m.vibeAI.feed.open != 3 {
			t.Fatalf("staged: feed = %v open = %d, want only the landed 3", ids, m.vibeAI.feed.open)
		}
		m.Update(playerStateMsg{Track: &provider.Track{ID: "3"}})
		if ids := feedIDs(m); !vibeAIEqual([]string{"1", "2", "3", "4", "5"}, ids) || m.vibeAI.feed.open != 5 {
			t.Fatalf("handoff: feed = %v open = %d, want 5 landed", ids, m.vibeAI.feed.open)
		}
		ratePlaying(t, m, "4", 3)
	})
}

func TestVibeAI_StreamRefillAhead(t *testing.T) {
	m := openVibeWithPortion(t)
	m.handleVibeAIMsg(VibeAIActionMsg{Action: VibeAIPlay, Index: 0})
	s := player.State{Track: &provider.Track{ID: "1"}}
	if m.vibeAIStreamTick(s) != nil {
		t.Error("ahead 2 > 1 after track 1: the turn must not start")
	}
	if m.vibeAIStreamTick(player.State{Track: &provider.Track{ID: "2"}}) == nil {
		t.Fatal("ahead 1 ≤ 1 after track 2: the turn must start")
	}
	m.vibeAI.busy = false
	if m.vibeAIStreamTick(player.State{Track: &provider.Track{ID: "2"}}) != nil {
		t.Error("the same track must not trigger a second top-up")
	}
	if m.vibeAIStreamTick(player.State{Track: &provider.Track{ID: "x"}}) != nil {
		t.Error("a non-vibe track must not trigger a top-up")
	}
	m.handleVibeAIMsg(vibeAIDoneMsg{gen: m.vibeAI.gen, tracks: vibeTracks(), refill: true})
	if len(m.queueIDs) != 3 {
		t.Errorf("queue = %v, want 3: refill waits staged until the last track", m.queueIDs)
	}
	if m.vibeAI.staged == nil {
		t.Fatal("staged = nil, want the refill portion staged")
	}
	m.Update(playerStateMsg{Track: &provider.Track{ID: "3"}})
	if len(m.queueIDs) != 6 {
		t.Errorf("queue = %v, want 6 after the playing track ran out", m.queueIDs)
	}
}

func TestVibeAI_StreamAheadThreshold(t *testing.T) {
	m := newModel(nil)
	m.vibeAI.gen = 1
	tracks := make([]vibeai.Track, 10)
	for i := range tracks {
		tracks[i] = vibeai.Track{ID: fmt.Sprintf("%d", i+1), Artist: "A", Title: fmt.Sprintf("T%d", i+1)}
	}
	m.handleVibeAIMsg(vibeAIDoneMsg{gen: 1, tracks: tracks, elapsed: time.Second})
	m.queueTracks = vibeAIProviderTracks(tracks)
	m.queueIDs = make([]string, len(m.queueTracks))
	for i, tr := range m.queueTracks {
		m.queueIDs[i] = PlaybackID(tr)
	}
	if m.vibeAIStreamTick(player.State{Track: &m.queueTracks[7]}) != nil {
		t.Error("ahead 2 > 1: must not top up")
	}
	if m.vibeAIStreamTick(player.State{Track: &m.queueTracks[8]}) == nil {
		t.Error("ahead 1 ≤ 1: must top up")
	}
}

func TestVibeAIConfigContextLimit(t *testing.T) {
	if got := vibeAIConfig(&config.Config{VibeContextLimit: 8000}).ContextLimit; got != 8000 {
		t.Errorf("ContextLimit = %d, want 8000", got)
	}
}

func TestVibeAIPortionSize(t *testing.T) {
	if got := vibeAIConfig(&config.Config{}).PortionSize; got != vibeAIPortion {
		t.Fatalf("PortionSize = %d, want 5", got)
	}
	if got := stageOptions(&config.Config{}, false).Slots; got != vibeAIPortion {
		t.Fatalf("Slots = %d, want 5", got)
	}
}

func TestVibeAI_StagedUntilLastTrack(t *testing.T) {
	m := openVibeWithPortion(t)
	if !vibeAIEqual([]string{"1", "2", "3"}, m.queueIDs) || m.playerState.Track == nil || m.playerState.Track.ID != "1" {
		t.Fatalf("fixture broken: queue %v playing %+v", m.queueIDs, m.playerState.Track)
	}
	gen := startVibeTurn(m)
	m.handleVibeAIMsg(vibeAIDoneMsg{gen: gen, tracks: []vibeai.Track{
		{ID: "4", Artist: "D", Title: "Four"},
		{ID: "5", Artist: "E", Title: "Five"},
	}, elapsed: time.Second})
	if !vibeAIEqual([]string{"1", "2", "3"}, m.queueIDs) {
		t.Fatalf("queue = %v, want [1 2 3]: the portion must wait", m.queueIDs)
	}
	if len(m.vibeAI.feed.tracks) != 3 {
		t.Fatalf("feed = %d tracks, want 3", len(m.vibeAI.feed.tracks))
	}
	if m.vibeAI.staged == nil {
		t.Fatal("staged = nil, want the waiting portion")
	}
	if m.vibeAI.portion != 1 {
		t.Fatalf("portion = %d, want 1", m.vibeAI.portion)
	}
	m.Update(playerStateMsg{Track: &provider.Track{ID: "2"}})
	if !vibeAIEqual([]string{"1", "2", "3"}, m.queueIDs) || m.vibeAI.staged == nil {
		t.Fatalf("queue %v staged %v, want the portion waiting behind track 2", m.queueIDs, m.vibeAI.staged)
	}
	m.Update(playerStateMsg{Track: &provider.Track{ID: "3"}})
	if want := []string{"1", "2", "3", "4", "5"}; !vibeAIEqual(want, m.queueIDs) {
		t.Fatalf("queue = %v, want %v", m.queueIDs, want)
	}
	if len(m.vibeAI.feed.tracks) != 5 {
		t.Fatalf("feed = %d tracks, want 5 at handoff", len(m.vibeAI.feed.tracks))
	}
	if m.vibeAI.staged != nil {
		t.Error("staged must clear at handoff")
	}
	if m.vibeAI.portion != 2 {
		t.Errorf("portion = %d, want 2", m.vibeAI.portion)
	}
	if _, ok := m.vibeAI.served["4"]; !ok {
		t.Error("track 4 must be served after the handoff")
	}
}

func TestVibeAI_HandoffAtDoneOnLastTrack(t *testing.T) {
	m := openVibeWithPortion(t)
	m.playerState.Track = &m.queueTracks[2]
	m.playerState.QueuePos = 3
	gen := startVibeTurn(m)
	m.handleVibeAIMsg(vibeAIDoneMsg{gen: gen, tracks: []vibeai.Track{
		{ID: "4", Artist: "D", Title: "Four"},
		{ID: "5", Artist: "E", Title: "Five"},
	}, elapsed: time.Second})
	if want := []string{"1", "2", "3", "4", "5"}; !vibeAIEqual(want, m.queueIDs) {
		t.Fatalf("queue = %v, want %v: playing the last track hands off at done", m.queueIDs, want)
	}
	if m.vibeAI.staged != nil {
		t.Error("staged must be nil after a handoff at done")
	}
}

func TestVibeAI_HandoffWhenNothingPlaying(t *testing.T) {
	m := openVibeWithPortion(t)
	m.playerState.Track = nil
	gen := startVibeTurn(m)
	m.handleVibeAIMsg(vibeAIDoneMsg{gen: gen, tracks: []vibeai.Track{
		{ID: "4", Artist: "D", Title: "Four"},
		{ID: "5", Artist: "E", Title: "Five"},
	}, elapsed: time.Second})
	if want := []string{"1", "2", "3", "4", "5"}; !vibeAIEqual(want, m.queueIDs) {
		t.Fatalf("queue = %v, want %v: nothing playing hands off at done", m.queueIDs, want)
	}
}

func TestVibeAI_ContinuationPicksWait(t *testing.T) {
	m := openVibeWithPortion(t)
	gen := startVibeTurn(m)
	m.handleVibeAIMsg(vibeAIPickMsg{gen: gen, pick: vibeai.Pick{
		Track:    vibeai.Track{ID: "4", Artist: "D", Title: "Four"},
		Name:     "D — Four",
		Accepted: true,
	}})
	if len(m.vibeAI.feed.tracks) != 3 {
		t.Fatalf("feed = %d tracks, want 3: the pick must wait for the handoff", len(m.vibeAI.feed.tracks))
	}
	if _, ok := m.vibeAI.served["4"]; ok {
		t.Error("the continuation pick must not be served before the handoff")
	}
	if !vibeAIEqual([]string{"1", "2", "3"}, m.queueIDs) {
		t.Fatalf("queue = %v, want [1 2 3]", m.queueIDs)
	}
}

func TestVibeAI_StreamWaitsForStaged(t *testing.T) {
	m := openVibeWithPortion(t)
	gen := startVibeTurn(m)
	m.handleVibeAIMsg(vibeAIDoneMsg{gen: gen, tracks: []vibeai.Track{
		{ID: "4", Artist: "D", Title: "Four"},
		{ID: "5", Artist: "E", Title: "Five"},
	}, elapsed: time.Second})
	if m.vibeAI.staged == nil {
		t.Fatal("fixture broken: the portion must be staged")
	}
	m.vibeAI.busy = false
	if tick := m.vibeAIStreamTick(player.State{Track: &m.queueTracks[1]}); tick != nil {
		t.Error("a top-up must not start while a portion waits to hand off")
	}
}

func TestVibeAI_ReplyDropsStaged(t *testing.T) {
	m := openVibeWithPortion(t)
	gen := startVibeTurn(m)
	m.handleVibeAIMsg(vibeAIDoneMsg{gen: gen, tracks: []vibeai.Track{
		{ID: "4", Artist: "D", Title: "Four"},
		{ID: "5", Artist: "E", Title: "Five"},
	}, elapsed: time.Second})
	if m.vibeAI.staged == nil {
		t.Fatal("fixture broken: the portion must be staged")
	}
	if cmd := m.handleVibeAIMsg(VibeAISubmitMsg{Text: "потише"}); cmd == nil {
		t.Fatal("the reply must start a turn")
	}
	if m.vibeAI.staged != nil {
		t.Fatal("staged = non-nil, want the portion dropped by the reply")
	}
	if !m.vibeAI.busy {
		t.Error("busy = false, want the new turn running")
	}
	if !vibeAIEqual([]string{"1", "2", "3"}, m.queueIDs) {
		t.Fatalf("queue = %v, want [1 2 3]: the dropped portion must not queue", m.queueIDs)
	}
	gen = m.vibeAI.gen
	m.handleVibeAIMsg(vibeAIDoneMsg{gen: gen, tracks: []vibeai.Track{
		{ID: "6", Artist: "F", Title: "Six"},
		{ID: "7", Artist: "G", Title: "Seven"},
	}, elapsed: time.Second})
	if m.vibeAI.staged == nil {
		t.Fatal("staged = nil, want the new portion staged while track 1 plays")
	}
	if len(m.vibeAI.staged.tracks) != 2 || m.vibeAI.staged.tracks[0].ID != "6" || m.vibeAI.staged.tracks[1].ID != "7" {
		t.Fatalf("staged tracks = %+v, want 6 7", m.vibeAI.staged.tracks)
	}
	if !vibeAIEqual([]string{"1", "2", "3"}, m.queueIDs) {
		t.Fatalf("queue = %v, want [1 2 3]", m.queueIDs)
	}
	m.Update(playerStateMsg{Track: &provider.Track{ID: "3"}})
	if want := []string{"1", "2", "3", "6", "7"}; !vibeAIEqual(want, m.queueIDs) {
		t.Fatalf("queue = %v, want %v: 4 and 5 must never queue", m.queueIDs, want)
	}
}

func TestVibeAI_ReplyWithoutStaged(t *testing.T) {
	m := openVibeWithPortion(t)
	if cmd := m.handleVibeAIMsg(VibeAISubmitMsg{Text: "потише"}); cmd == nil {
		t.Fatal("the reply must start a turn")
	}
	if m.vibeAI.staged != nil || m.vibeAI.dropStaged {
		t.Fatalf("staged = %v dropStaged = %v, want none without a staged portion", m.vibeAI.staged, m.vibeAI.dropStaged)
	}
	if !m.vibeAI.busy {
		t.Error("busy = false, want the new turn running")
	}
	for _, line := range m.debugLog {
		if strings.Contains(line, "staged portion dropped") {
			t.Errorf("a reply without a staged portion must not log the drop: %q", line)
		}
	}
}

func TestVibeAI_DoneClearsUndelivered(t *testing.T) {
	m := openVibeWithPortion(t)
	gen := startVibeTurn(m)
	m.vibeAI.undelivered = true
	m.handleVibeAIMsg(vibeAIDoneMsg{gen: gen, tracks: []vibeai.Track{{ID: "4", Artist: "D", Title: "Four"}}, elapsed: time.Second})
	if m.vibeAI.undelivered {
		t.Error("undelivered = true, want the landed portion counted as delivered")
	}
}

func TestVibeAI_StaleDoneKeepsUndelivered(t *testing.T) {
	m := openVibeWithPortion(t)
	gen := startVibeTurn(m)
	m.vibeAI.undelivered = true
	m.handleVibeAIMsg(VibeAISubmitMsg{Text: "потише"})
	m.handleVibeAIMsg(vibeAIDoneMsg{gen: gen, tracks: []vibeai.Track{{ID: "4", Artist: "D", Title: "Four"}}, elapsed: time.Second})
	if !m.vibeAI.undelivered {
		t.Error("undelivered = false, want the next turn to drop the portion the reply cancelled")
	}
}

func TestVibeAI_FreshDropsStaged(t *testing.T) {
	m := openVibeWithPortion(t)
	gen := startVibeTurn(m)
	m.handleVibeAIMsg(vibeAIDoneMsg{gen: gen, tracks: []vibeai.Track{
		{ID: "4", Artist: "D", Title: "Four"},
		{ID: "5", Artist: "E", Title: "Five"},
	}, elapsed: time.Second})
	if m.vibeAI.staged == nil {
		t.Fatal("fixture broken: the portion must be staged")
	}
	m.vibeAITurnCmd("новое", true, false)
	if m.vibeAI.staged != nil || m.vibeAI.dropStaged {
		t.Fatalf("staged = %v dropStaged = %v, want both cleared by the fresh turn", m.vibeAI.staged, m.vibeAI.dropStaged)
	}
}

func TestVibeAI_CancelDropsStaged(t *testing.T) {
	m := openVibeWithPortion(t)
	gen := startVibeTurn(m)
	m.handleVibeAIMsg(vibeAIDoneMsg{gen: gen, tracks: []vibeai.Track{
		{ID: "4", Artist: "D", Title: "Four"},
		{ID: "5", Artist: "E", Title: "Five"},
	}, elapsed: time.Second})
	if m.vibeAI.staged == nil {
		t.Fatal("fixture broken: the portion must be staged")
	}
	m.handleVibeAIMsg(VibeAICancelMsg{})
	if m.vibeAI.staged != nil {
		t.Fatal("staged must be dropped by the cancel")
	}
	m.Update(playerStateMsg{Track: &provider.Track{ID: "3"}})
	if want := []string{"1", "2", "3"}; !vibeAIEqual(want, m.queueIDs) {
		t.Fatalf("queue = %v, want %v: the cancelled portion must never queue", m.queueIDs, want)
	}
}

func TestVibeAI_ViewQuestionTracks(t *testing.T) {
	q := vibeai.Question{
		Question: "куда?",
		Options:  []string{"воздух", "соул"},
		Tracks: []vibeai.Track{
			{ID: "t1", Artist: "Frank Ocean", Title: "Self Control", ArtworkURL: "https://x/{w}x{h}.jpg"},
			{ID: "t2", Artist: "Dijon", Title: "Annie"},
		},
		Default: "2",
	}
	sq := stageQuestion(q)
	if len(sq.Tracks) != 2 {
		t.Fatalf("tracks = %d, want 2", len(sq.Tracks))
	}
	if sq.Def != 1 {
		t.Fatalf("card def = %d, want 1", sq.Def)
	}
	if sq.Tracks[0].ID != "t1" || sq.Tracks[0].Artist != "Frank Ocean" {
		t.Fatalf("tracks[0] = %+v", sq.Tracks[0])
	}
	if sq.Tracks[1].ID != "t2" || sq.Tracks[1].Artist != "Dijon" {
		t.Fatalf("tracks[1] = %+v", sq.Tracks[1])
	}
	q.Default = "9"
	if got := questionDefault(q); got != 0 {
		t.Errorf("def for 9 = %d, want 0", got)
	}
}

func TestVibeAIPlaylistName(t *testing.T) {
	if got := vibeAIPlaylistName("  джаз "); got != "AUX · джаз" {
		t.Errorf("got %q", got)
	}
	long := vibeAIPlaylistName("абвгдеёжзийклмнопрстуфхцчшщъыьэюя абвгдеёжз")
	if n := len([]rune(long)); n != len([]rune("AUX · "))+40 {
		t.Errorf("long name has %d runes: %q", n, long)
	}
}

func vibeAIEqual(want, got []string) bool {
	if len(want) != len(got) {
		return false
	}
	for i := range want {
		if want[i] != got[i] {
			return false
		}
	}
	return true
}

func TestVibeAICloseWaitsForCancelledTurn(t *testing.T) {
	r := newVibeAIRun()
	r.mu.Lock()
	released := false
	go func() {
		time.Sleep(100 * time.Millisecond)
		released = true
		r.mu.Unlock()
	}()
	r.close()
	if !released {
		t.Fatal("close returned without waiting for the cancelled turn: the session log is lost")
	}
}

func ratedIndex(t *testing.T, m *Model, k string) int {
	t.Helper()
	cmd := press(m, k)
	if cmd == nil {
		t.Fatalf("%q produced no cmd", k)
	}
	got := cmd()
	msg, ok := got.(VibeAIRateMsg)
	if !ok {
		t.Fatalf("%q: msg = %#v, want VibeAIRateMsg", k, got)
	}
	return msg.Index
}

func TestVibeAI_FollowPlayingOnChange(t *testing.T) {
	m := openVibeWithPortion(t)
	m.handleVibeAIMsg(VibeAIActionMsg{Action: VibeAIPlay, Index: 0})
	stageIntoPlayer(m)
	m.Update(playerStateMsg{Track: &provider.Track{ID: "1", Title: "One"}, Position: 20 * time.Second})
	if idx := ratedIndex(t, m, "+"); idx != 0 {
		t.Fatalf("index = %d, want 0: the rating must target the playing track", idx)
	}
	m.Update(playerStateMsg{Track: &provider.Track{ID: "2", Title: "Two"}, Position: 0})
	if idx := ratedIndex(t, m, "+"); idx != 1 {
		t.Fatalf("index = %d, want 1 after the playing track changed", idx)
	}
	m.Update(playerStateMsg{Track: &provider.Track{ID: "2", Title: "Two"}, Position: 5 * time.Second})
	if idx := ratedIndex(t, m, "+"); idx != 1 {
		t.Fatalf("index = %d, want 1: a repeated state tick must not move it", idx)
	}
}

func TestVibeAI_RateMsgPending(t *testing.T) {
	m := openVibeWithPortion(t)
	cmd := m.handleVibeAIMsg(VibeAIRateMsg{Index: 1, Rating: 1})
	if cmd != nil {
		t.Errorf("rating a non-playing track must not return a cmd")
	}
	want := vibeai.Outcome{ID: m.vibeAI.feed.tracks[1].ID, Artist: "B", Title: "Two", Kind: "more"}
	if len(m.vibeAI.pending) != 1 || m.vibeAI.pending[0] != want {
		t.Fatalf("pending = %+v, want %+v", m.vibeAI.pending, want)
	}
}

func TestVibeAI_LessSkipsPlayingTrack(t *testing.T) {
	m := openVibeWithPortion(t)
	m.player = newMockPlayer()
	m.vibeAI.stream = false
	if cmd := m.handleVibeAIMsg(VibeAIActionMsg{Action: VibeAIPlay, Index: 0}); cmd != nil {
		m.Update(cmd())
	}
	m.Update(playerStateMsg{Track: m.playerState.Track, Position: 10 * time.Second})
	if cmd := m.handleVibeAIMsg(VibeAIRateMsg{Index: 0, Rating: -1}); cmd == nil {
		t.Fatal("less on the playing track must skip to the next one")
	}
	if o := m.vibeAI.pending[0]; o.ID != "1" || o.Kind != "less" {
		t.Fatalf("pending[0] = %+v, want less for ID 1", o)
	}
	m.Update(playerStateMsg{Track: &provider.Track{ID: "2", Title: "Two"}, Position: 0})
	if len(m.vibeAI.pending) != 1 {
		t.Fatalf("pending = %+v, want only less: the skip by [ must not add skip_early", m.vibeAI.pending)
	}
	if cmd := m.handleVibeAIMsg(VibeAIRateMsg{Index: 0, Rating: 0}); cmd != nil {
		t.Error("clearing the rating must not skip")
	}
	if o := m.vibeAI.pending[1]; o.ID != "1" || o.Kind != "rate_clear" {
		t.Fatalf("pending[1] = %+v, want rate_clear for ID 1", o)
	}
	if cmd := m.handleVibeAIMsg(VibeAIRateMsg{Index: 2, Rating: -1}); cmd != nil {
		t.Error("less on another track must not skip")
	}
}

func TestVibeAI_RateIndexOutOfBounds(t *testing.T) {
	m := openVibeWithPortion(t)
	before := len(m.vibeAI.pending)
	if cmd := m.handleVibeAIMsg(VibeAIRateMsg{Index: 99, Rating: 1}); cmd != nil {
		t.Errorf("out-of-range rating must be a no-op, got cmd")
	}
	if len(m.vibeAI.pending) != before {
		t.Errorf("pending = %+v, want unchanged", m.vibeAI.pending)
	}
}

func TestVibeAIPlayBeforeReady(t *testing.T) {
	m := newModel(nil)
	a := []vibeai.Track{{ID: "a1"}, {ID: "a2"}}
	b := []vibeai.Track{{ID: "b1"}, {ID: "b2"}}
	if cmd := m.vibeAIPlay(a); cmd != nil {
		t.Fatalf("vibeAIPlay without a player returned a cmd")
	}
	if cmd := m.vibeAIAppend(b); cmd != nil {
		t.Fatalf("vibeAIAppend without a player returned a cmd")
	}
	want := []string{"a1", "a2", "b1", "b2"}
	if !reflect.DeepEqual(m.vibeAI.pendingIDs, want) {
		t.Fatalf("pendingIDs = %v, want %v", m.vibeAI.pendingIDs, want)
	}
}

func TestVibeAIFlushOnReady(t *testing.T) {
	a := []vibeai.Track{{ID: "a1"}, {ID: "a2"}}
	b := []vibeai.Track{{ID: "b1"}, {ID: "b2"}}
	want := []string{"a1", "a2", "b1", "b2"}

	m := newModel(nil)
	m.vibeAIPlay(a)
	m.vibeAIAppend(b)
	mp := newMockPlayer()
	m.Update(EngineReadyMsg{Player: mp, Provider: &mockProvider{}})
	if len(m.vibeAI.pendingIDs) != 0 {
		t.Fatalf("pendingIDs = %v after EngineReadyMsg, want empty", m.vibeAI.pendingIDs)
	}

	m = newModel(nil)
	m.vibeAIPlay(a)
	m.vibeAIAppend(b)
	mp = newMockPlayer()
	m.player = mp
	cmd := m.vibeAIFlushPending()
	if cmd == nil {
		t.Fatal("vibeAIFlushPending returned nil with pending ids and a player")
	}
	_, _ = m.Update(cmd())
	if !reflect.DeepEqual(mp.setQueueIDs, want) {
		t.Fatalf("setQueueIDs = %v, want %v", mp.setQueueIDs, want)
	}
}

func TestVibeAIPlayReplacesPending(t *testing.T) {
	m := newModel(nil)
	m.vibeAIPlay([]vibeai.Track{{ID: "a1"}, {ID: "a2"}})
	c := []vibeai.Track{{ID: "c1"}, {ID: "c2"}}
	m.vibeAIPlay(c)
	want := []string{"c1", "c2"}
	if !reflect.DeepEqual(m.vibeAI.pendingIDs, want) {
		t.Fatalf("pendingIDs = %v, want %v", m.vibeAI.pendingIDs, want)
	}
}

func TestVibeAIPlayWithPlayer(t *testing.T) {
	mp := newMockPlayer()
	m := newModel(mp)
	a := []vibeai.Track{{ID: "a1"}, {ID: "a2"}}
	cmd := m.vibeAIPlay(a)
	if cmd == nil {
		t.Fatal("vibeAIPlay with a player returned nil")
	}
	_, _ = m.Update(cmd())
	want := []string{"a1", "a2"}
	if !reflect.DeepEqual(mp.setQueueIDs, want) {
		t.Fatalf("setQueueIDs = %v, want %v", mp.setQueueIDs, want)
	}
	if len(m.vibeAI.pendingIDs) != 0 {
		t.Fatalf("pendingIDs = %v, want empty", m.vibeAI.pendingIDs)
	}
}

func TestVibeAIDoneRidesEventChannel(t *testing.T) {
	isolatedHome(t)
	m := newModel(nil)
	cmd := m.vibeAITurnCmd("x", true, false)
	gen := m.vibeAI.gen
	m.vibeAI.events <- vibeAIPickMsg{gen: gen}
	if msg := cmd(); msg != nil {
		t.Fatalf("turn result %T came apart from the picks", msg)
	}
	if _, ok := (<-m.vibeAI.events).(vibeAIPickMsg); !ok {
		t.Fatal("the pick must come first")
	}
	if d, ok := (<-m.vibeAI.events).(vibeAIDoneMsg); !ok || d.gen != gen || d.err == nil {
		t.Fatalf("want the failed turn's done after the pick, got %#v", d)
	}
	if m.handleVibeAIMsg(vibeAIDoneMsg{gen: gen, tracks: vibeTracks()}) == nil {
		t.Fatal("done must keep reading the event channel")
	}
}

func TestVibeAIQuitNotesLeave(t *testing.T) {
	m := openVibeWithPortion(t)
	m.handleVibeAIMsg(VibeAIActionMsg{Action: VibeAIPlay, Index: 0})
	m.Update(playerStateMsg{Track: &provider.Track{ID: "1", Title: "One"}, Position: 50 * time.Second})
	m.handleKey(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl})
	if len(m.vibeAI.pending) != 1 || m.vibeAI.pending[0].ID != "1" || m.vibeAI.pending[0].Kind != "played" {
		t.Fatalf("pending = %+v, want the track playing at quit marked played", m.vibeAI.pending)
	}
}

func TestVibeAI_NextGatheringOnStreamTick(t *testing.T) {
	m := openVibeWithPortion(t)
	stageIntoPlayer(m)
	m.handleVibeAIMsg(VibeAIActionMsg{Action: VibeAIPlay, Index: 0})
	if m.vibeAIStreamTick(player.State{Track: &provider.Track{ID: "2"}}) == nil {
		t.Fatal("fixture broken: the top-up turn must start")
	}
	if frame := auxFrame(m, 110, 32); !strings.Contains(frame, "picking the next 5") {
		t.Fatalf("frame without the gathering line:\n%s", frame)
	}
}

func TestVibeAI_NextPortionFlow(t *testing.T) {
	m := openVibeWithPortion(t)
	stageIntoPlayer(m)
	m.handleVibeAIMsg(VibeAISubmitMsg{Text: "потише"})
	if frame := auxFrame(m, 110, 32); !strings.Contains(frame, `taking in "потише"`) {
		t.Fatalf("frame without the reply line:\n%s", frame)
	}
	gen := m.vibeAI.gen
	acceptPick(m, gen, "4", "D", "Four")
	if frame := auxFrame(m, 110, 32); !strings.Contains(frame, "1 of 5") {
		t.Fatalf("frame without the continuation pick:\n%s", frame)
	}
	m.handleVibeAIMsg(vibeAIDoneMsg{gen: gen, tracks: []vibeai.Track{
		{ID: "4", Artist: "D", Title: "Four"},
		{ID: "5", Artist: "E", Title: "Five"},
	}, elapsed: time.Second})
	if frame := auxFrame(m, 110, 32); !strings.Contains(frame, "✓ next 2 ready") {
		t.Fatalf("frame without the ready line:\n%s", frame)
	}
	m.Update(playerStateMsg{Track: &provider.Track{ID: "3"}})
	if frame := auxFrame(m, 110, 32); strings.Contains(frame, "next 2") {
		t.Fatalf("the next line must go once the portion is handed off:\n%s", frame)
	}
}

func TestVibeAI_NextFailed(t *testing.T) {
	m := openVibeWithPortion(t)
	stageIntoPlayer(m)
	m.handleVibeAIMsg(VibeAISubmitMsg{Text: "потише"})
	m.handleVibeAIMsg(vibeAIDoneMsg{gen: m.vibeAI.gen, err: errors.New("boom")})
	if frame := auxFrame(m, 110, 32); !strings.Contains(frame, "✗ couldn't pick the next ones") {
		t.Fatalf("frame without the failed line:\n%s", frame)
	}
}

func TestVibeAI_NextClearedOnCancel(t *testing.T) {
	m := openVibeWithPortion(t)
	stageIntoPlayer(m)
	m.handleVibeAIMsg(VibeAISubmitMsg{Text: "потише"})
	m.handleVibeAIMsg(VibeAICancelMsg{})
	if frame := auxFrame(m, 110, 32); strings.Contains(frame, "taking in") {
		t.Fatalf("the next line must go on cancel:\n%s", frame)
	}
}

// vibeAICmdMsgs runs a command tree without blocking on the bridge event
// reader: a wait on the event channel is abandoned after a short timeout.
func vibeAICmdMsgs(cmd tea.Cmd) []tea.Msg {
	if cmd == nil {
		return nil
	}
	msg := cmd()
	if batch, ok := msg.(tea.BatchMsg); ok {
		var out []tea.Msg
		for _, c := range batch {
			done := make(chan tea.Msg, 1)
			go func(c tea.Cmd) { done <- c() }(c)
			select {
			case m := <-done:
				if m != nil {
					out = append(out, m)
				}
			case <-time.After(50 * time.Millisecond):
			}
		}
		return out
	}
	return []tea.Msg{msg}
}

func TestVibeAIPlaylistEventStopsAutoplay(t *testing.T) {
	mp := newMockPlayer()
	m := newModel(mp)
	m.vibeAITurnCmd("плейлист", true, false)
	gen := m.vibeAI.gen
	pickCmd := m.handleVibeAIMsg(vibeAIPickMsg{gen: gen, pick: vibeai.Pick{
		Track:    vibeai.Track{ID: "1", Artist: "A", Title: "One"},
		Name:     "A — One",
		Accepted: true,
	}})
	for _, msg := range vibeAICmdMsgs(pickCmd) {
		_, _ = m.Update(msg)
	}
	if len(m.queueIDs) != 1 || m.queueIDs[0] != "1" {
		t.Fatalf("queue = %v, want auto-start of the first pick", m.queueIDs)
	}
	cmd := m.handleVibeAIMsg(vibeAIPlaylistMsg{gen: gen, plan: vibeai.PlaylistPlan{Size: 30, Name: "Haze"}})
	if cmd == nil {
		t.Fatal("the playlist event must keep reading events")
	}
	vibeAICmdMsgs(cmd)
	if !mp.pauseCalled {
		t.Error("the card track that already started must be paused")
	}
	if m.vibeAI.autoplay {
		t.Error("autoplay must be off in playlist mode")
	}
	if m.vibeAI.playlist == nil || m.vibeAI.playlist.Name != "Haze" {
		t.Fatalf("playlist = %+v, want Haze", m.vibeAI.playlist)
	}
	acceptPick(m, gen, "2", "B", "Two")
	if len(m.queueIDs) != 1 || m.queueIDs[0] != "1" {
		t.Errorf("a pick after the playlist event must not autoplay, queue = %v", m.queueIDs)
	}
}

func TestVibeAIPlaylistEventStaleIgnored(t *testing.T) {
	m := newModel(nil)
	m.vibeAITurnCmd("плейлист", true, false)
	gen := m.vibeAI.gen
	cmd := m.handleVibeAIMsg(vibeAIPlaylistMsg{gen: gen - 1, plan: vibeai.PlaylistPlan{Size: 30, Name: "Haze"}})
	if cmd == nil {
		t.Error("a stale playlist event must keep reading events, so waitVibeAI is expected")
	}
	if m.vibeAI.playlist != nil {
		t.Errorf("playlist = %+v, want nil for a stale event", m.vibeAI.playlist)
	}
}

func playlistPlan() vibeai.PlaylistPlan {
	return vibeai.PlaylistPlan{Size: 10, Name: "Haze", Description: "d"}
}

// playlistPortion lands a fresh playlist turn with the event and the done message.
func playlistPortion(t *testing.T) (*Model, tea.Cmd) {
	t.Helper()
	m := newModel(nil)
	m.vibeAITurnCmd("плейлист", true, false)
	gen := m.vibeAI.gen
	plan := playlistPlan()
	m.handleVibeAIMsg(vibeAIPlaylistMsg{gen: gen, plan: plan})
	return m, m.handleVibeAIMsg(vibeAIDoneMsg{gen: gen, tracks: vibeTracks(), elapsed: time.Second, playlist: &plan})
}

func TestVibeAIPlaylistPortionSavesNotPlays(t *testing.T) {
	m, cmd := playlistPortion(t)
	if len(m.queueIDs) != 0 {
		t.Fatalf("queue = %v, want nothing playing in playlist mode", m.queueIDs)
	}
	if cmd == nil {
		t.Fatal("a landed playlist portion must return the save command")
	}
	var saved *vibeAISavedMsg
	for _, msg := range vibeAICmdMsgs(cmd) {
		if s, ok := msg.(vibeAISavedMsg); ok {
			saved = &s
		}
	}
	if saved == nil || saved.err == nil || saved.err.Error() != "no vibe session" {
		t.Fatalf("saved = %+v, want the no-session error", saved)
	}
	if m.vibeAI.savedPortion != m.vibeAI.portion {
		t.Fatalf("savedPortion = %d, want portion %d", m.vibeAI.savedPortion, m.vibeAI.portion)
	}
}

func TestVibeAIPlaylistSavedShowsOnStage(t *testing.T) {
	m := newModel(nil)
	stage.SetLang("en")
	t.Cleanup(func() { stage.SetLang("ru") })
	vibeAITypeText(m, "плейлист")
	gen := m.vibeAI.gen
	plan := playlistPlan()
	m.handleVibeAIMsg(vibeAIPlaylistMsg{gen: gen, plan: plan})
	acceptPick(m, gen, "1", "A", "One")
	acceptPick(m, gen, "2", "B", "Two")
	acceptPick(m, gen, "3", "C", "Three")
	m.handleVibeAIMsg(vibeAIDoneMsg{gen: gen, tracks: vibeTracks(), elapsed: time.Second, playlist: &plan})
	m.handleVibeAIMsg(vibeAISavedMsg{gen: m.vibeAI.gen, id: "p.1", name: "Haze", n: 3, created: true})
	st := m.vibeAIP.m.st
	for i := 0; i < 6000 && st.Phase() != stage.PhDone; i++ {
		st.Step(1.0 / 30)
	}
	if st.Phase() != stage.PhDone {
		t.Fatalf("phase = %v, want PhDone", st.Phase())
	}
	for range 30 {
		st.Step(1.0 / 30)
	}
	if frame := ansi.Strip(st.View()); !strings.Contains(frame, "saved ♫ Haze · 3 of 10 tracks") {
		t.Errorf("the done screen is missing the save result:\n%s", frame)
	}
}

func TestVibeAIPlaylistSaveErrorAllowsRetry(t *testing.T) {
	m, _ := playlistPortion(t)
	m.handleVibeAIMsg(vibeAISavedMsg{gen: m.vibeAI.gen, err: errors.New("boom")})
	if m.vibeAI.savedPortion != 0 {
		t.Fatalf("savedPortion = %d, want 0 after a failed save", m.vibeAI.savedPortion)
	}
	if m.handleVibeAIMsg(VibeAIActionMsg{Action: VibeAISave}) == nil {
		t.Error("a failed save must be retryable")
	}
}

func TestVibeAIListenPlaysSide(t *testing.T) {
	m, _ := playlistPortion(t)
	m.handleVibeAIMsg(VibeAIActionMsg{Action: VibeAIListen})
	if want := []string{"1", "2", "3"}; !vibeAIEqual(want, m.queueIDs) {
		t.Fatalf("queue = %v, want %v", m.queueIDs, want)
	}
}

func TestVibeAIStreamSaveErrorAllowsRetry(t *testing.T) {
	m := openVibeWithPortion(t)
	p := &sqFakeProvider{createErr: errors.New("status 403")}
	m.provider = p
	cmd := m.handleVibeAIMsg(VibeAIActionMsg{Action: VibeAISave})
	if cmd == nil {
		t.Fatal("first save should run")
	}
	musicFeed(t, m, cmd)
	p.createErr = nil
	cmd = m.handleVibeAIMsg(VibeAIActionMsg{Action: VibeAISave})
	if cmd == nil {
		t.Fatal("a failed stream save must be retryable")
	}
	musicFeed(t, m, cmd)
	if len(p.creates) != 2 {
		t.Fatalf("creates = %+v, want the retry to create again", p.creates)
	}
}

func TestVibeAIPlaylistDoesNotTopUp(t *testing.T) {
	m := newModel(nil)
	m.vibeAITurnCmd("плейлист", true, false)
	plan := playlistPlan()
	m.handleVibeAIMsg(vibeAIDoneMsg{gen: m.vibeAI.gen, tracks: vibeTracks(), elapsed: time.Second, playlist: &plan})
	m.vibeAI.busy = false
	m.handleVibeAIMsg(VibeAIActionMsg{Action: VibeAIListen})
	if m.vibeAIStreamTick(player.State{Track: &provider.Track{ID: "2"}}) != nil {
		t.Error("a saved playlist must not top itself up from the stream")
	}
	if !m.vibeAI.stream {
		t.Error("the listener's stream setting must survive a playlist run")
	}
	m.vibeAITurnCmd("обычный запрос", true, false)
	if m.vibeAI.playlist != nil {
		t.Error("a new request must leave playlist mode")
	}
}

func TestVibeAIPlaylistShortSaveSaysSo(t *testing.T) {
	m := newModel(nil)
	stage.SetLang("en")
	t.Cleanup(func() { stage.SetLang("ru") })
	vibeAITypeText(m, "плейлист")
	gen := m.vibeAI.gen
	plan := playlistPlan()
	m.handleVibeAIMsg(vibeAIPlaylistMsg{gen: gen, plan: plan})
	acceptPick(m, gen, "1", "A", "One")
	acceptPick(m, gen, "2", "B", "Two")
	acceptPick(m, gen, "3", "C", "Three")
	m.handleVibeAIMsg(vibeAIDoneMsg{gen: gen, tracks: vibeTracks(), elapsed: time.Second, playlist: &plan})
	m.handleVibeAIMsg(vibeAISavedMsg{gen: m.vibeAI.gen, id: "p.1", name: "Haze", n: 3, created: true})
	st := m.vibeAIP.m.st
	for i := 0; i < 6000 && st.Phase() != stage.PhDone; i++ {
		st.Step(1.0 / 30)
	}
	if st.Phase() != stage.PhDone {
		t.Fatalf("phase = %v, want PhDone", st.Phase())
	}
	for range 30 {
		st.Step(1.0 / 30)
	}
	if frame := ansi.Strip(st.View()); !strings.Contains(frame, "saved ♫ Haze · 3 of 10 tracks") {
		t.Errorf("the done screen is missing the shortfall:\n%s", frame)
	}
}

func TestVibeAIStaleSaveIgnored(t *testing.T) {
	m := openVibeWithPortion(t)
	old := m.vibeAI.gen
	m.vibeAITurnCmd("новый", true, false)
	m.handleVibeAIMsg(vibeAISavedMsg{gen: old, id: "p.old", name: "Old", n: 3, created: true})
	if m.vibeAI.playlistID != "" {
		t.Errorf("playlistID = %q, want a stale save reply ignored", m.vibeAI.playlistID)
	}
}

func TestVibeAIPlaylistEventRoutedThroughUpdate(t *testing.T) {
	m := newModel(nil)
	m.vibeAITurnCmd("плейлист", true, false)
	_, cmd := m.Update(vibeAIPlaylistMsg{gen: m.vibeAI.gen, plan: vibeai.PlaylistPlan{Size: 12, Name: "Run"}})
	if m.vibeAI.playlist == nil || m.vibeAI.playlist.Size != 12 {
		t.Fatalf("playlist = %+v, want the event handled by Update", m.vibeAI.playlist)
	}
	if cmd == nil {
		t.Fatal("Update must keep reading agent events after a playlist event")
	}
}
