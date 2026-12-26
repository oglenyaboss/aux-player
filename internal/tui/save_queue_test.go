package tui

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/oglenyaboss/aux-player/internal/library"
	"github.com/oglenyaboss/aux-player/internal/player"
	"github.com/oglenyaboss/aux-player/internal/provider"
	"github.com/oglenyaboss/aux-player/internal/stage"
	"github.com/oglenyaboss/aux-player/internal/vibeai"
)

type sqCreate struct {
	name string
	ids  []string
}

type sqAdd struct {
	playlistID string
	trackID    string
}

type sqFakeProvider struct {
	mockProvider
	creates     []sqCreate
	adds        []sqAdd
	addAttempts []sqAdd
	createErr   error
	addErrFor   map[string]error
	emptyID     bool
	seq         int
}

func (p *sqFakeProvider) CreatePlaylist(_ context.Context, name string, ids []string) (provider.Playlist, error) {
	p.creates = append(p.creates, sqCreate{name: name, ids: append([]string(nil), ids...)})
	if p.createErr != nil {
		return provider.Playlist{}, p.createErr
	}
	if p.emptyID {
		return provider.Playlist{Name: name}, nil
	}
	p.seq++
	return provider.Playlist{ID: fmt.Sprintf("p.%d", p.seq), Name: name}, nil
}

func (p *sqFakeProvider) AddToPlaylist(_ context.Context, playlistID, trackID string) error {
	p.addAttempts = append(p.addAttempts, sqAdd{playlistID: playlistID, trackID: trackID})
	if err := p.addErrFor[trackID]; err != nil {
		return err
	}
	p.adds = append(p.adds, sqAdd{playlistID: playlistID, trackID: trackID})
	return nil
}

func sqTr(id, title string) provider.Track {
	return provider.Track{ID: id, CatalogID: id, Title: title, Artist: "Artist " + id}
}

func sqUploaded(id, title string) provider.Track {
	return provider.Track{ID: id, Title: title, Artist: "Artist " + id}
}

func sqModel(t *testing.T, prov *sqFakeProvider, tracks ...provider.Track) (*Model, *queueEditorFake) {
	t.Helper()
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv("LocalAppData", t.TempDir())
	stage.SetLang("en")
	t.Cleanup(func() { stage.SetLang("en") })
	fake := newQueueEditorFake(tracks)
	m := newModel(fake)
	m.provider = prov
	m.stateCh = nil
	m.vibeAI.stream = false
	cards := make([]stage.Track, len(tracks))
	for i, tr := range tracks {
		cards[i] = musicStageTrack(tr)
	}
	m.vibeAIP.m.st.JumpPlay(cards, 0, 0)
	m.queueTracks = append([]provider.Track(nil), tracks...)
	m.queueIDs = liveIDs(tracks)
	if len(tracks) > 0 {
		first := tracks[0]
		m.playerState = player.State{Track: &first, Playing: true, QueuePos: 1}
	}
	return m, fake
}

func sqSave(t *testing.T, m *Model) {
	t.Helper()
	musicFeed(t, m, press(m, "w"))
}

func sqStartSave(t *testing.T, m *Model) tea.Cmd {
	t.Helper()
	cmd := press(m, "w")
	if cmd == nil {
		t.Fatal("w produced no save command")
	}
	return cmd
}

func sqFrame(m *Model) string {
	for range 10 {
		m.vibeAIP.m.st.Step(0.033)
	}
	return ansi.Strip(m.vibeAIP.m.Frame(160, 45))
}

func sqAppend(t *testing.T, m *Model, tracks ...provider.Track) {
	t.Helper()
	musicFeed(t, m, m.appendQueue(tracks))
}

func sqPlayRow(t *testing.T, m *Model, idx int) {
	t.Helper()
	tr := m.queueTracks[idx]
	_, _ = m.Update(playerStateMsg(player.State{Track: &tr, QueuePos: idx + 1, Playing: true}))
}

func sqIDs(ids []string) string { return strings.Join(ids, ",") }

func TestSaveQueueCreatesPlaylistWithWholeQueue(t *testing.T) {
	p := &sqFakeProvider{}
	m, _ := sqModel(t, p, sqTr("A", "Alpha"), sqTr("B", "Bravo"), sqTr("x1", "X One"), sqTr("x2", "X Two"))
	m.vibeAIP.m.query = "jazz"
	sqSave(t, m)
	if len(p.creates) != 1 {
		t.Fatalf("creates = %+v, want one playlist", p.creates)
	}
	if got := sqIDs(p.creates[0].ids); got != "A,B,x1,x2" {
		t.Fatalf("created ids = %q, want A,B,x1,x2", got)
	}
	if p.creates[0].name != "AUX · jazz" {
		t.Fatalf("created name = %q, want AUX · jazz", p.creates[0].name)
	}
}

func TestSaveQueueManualQueueUsesFirstTrackTitle(t *testing.T) {
	p := &sqFakeProvider{}
	m, _ := sqModel(t, p, sqTr("x1", "X One"), sqTr("x2", "X Two"))
	sqSave(t, m)
	if len(p.creates) != 1 || sqIDs(p.creates[0].ids) != "x1,x2" {
		t.Fatalf("creates = %+v, want one with x1,x2", p.creates)
	}
	if p.creates[0].name != "AUX · X One" {
		t.Fatalf("created name = %q, want AUX · X One", p.creates[0].name)
	}
}

func TestSaveQueueAlreadySavedNotice(t *testing.T) {
	p := &sqFakeProvider{}
	m, _ := sqModel(t, p, sqTr("A", "Alpha"), sqTr("B", "Bravo"))
	m.vibeAIP.m.query = "jazz"
	sqSave(t, m)
	sqSave(t, m)
	if len(p.creates) != 1 {
		t.Fatalf("creates = %+v, want exactly one", p.creates)
	}
	if len(p.adds) != 0 {
		t.Fatalf("adds = %+v, want none", p.adds)
	}
	frame := sqFrame(m)
	if !strings.Contains(frame, "already in") || !strings.Contains(frame, "AUX · jazz") {
		t.Errorf("already-saved notice missing:\n%s", frame)
	}
}

func TestSaveQueueAppendTailOnly(t *testing.T) {
	p := &sqFakeProvider{}
	m, _ := sqModel(t, p, sqTr("A", "Alpha"), sqTr("B", "Bravo"))
	sqSave(t, m)
	sqAppend(t, m, sqTr("C", "Charlie"))
	if len(p.adds) != 0 {
		t.Fatalf("a manual append auto-saved: adds = %+v", p.adds)
	}
	sqSave(t, m)
	if len(p.creates) != 1 {
		t.Fatalf("creates = %+v, want one", p.creates)
	}
	if len(p.adds) != 1 || p.adds[0] != (sqAdd{playlistID: "p.1", trackID: "C"}) {
		t.Fatalf("adds = %+v, want C only to p.1", p.adds)
	}
}

func TestSaveQueueEditMiddleCreatesNewPlaylist(t *testing.T) {
	p := &sqFakeProvider{}
	m, _ := sqModel(t, p, sqTr("A", "Alpha"), sqTr("B", "Bravo"), sqTr("C", "Charlie"))
	sqSave(t, m)
	livePress(t, m, "down")
	livePress(t, m, "d")
	sqSave(t, m)
	if len(p.creates) != 2 {
		t.Fatalf("creates = %+v, want a second playlist after the edit", p.creates)
	}
	if got := sqIDs(p.creates[1].ids); got != "A,C" {
		t.Fatalf("second create ids = %q, want A,C", got)
	}
	if len(p.adds) != 0 {
		t.Fatalf("adds = %+v, want none after an edit", p.adds)
	}
}

func TestSaveQueueCreateErrorRetries(t *testing.T) {
	p := &sqFakeProvider{createErr: errors.New("status 403")}
	m, _ := sqModel(t, p, sqTr("A", "Alpha"), sqTr("B", "Bravo"))
	sqSave(t, m)
	if frame := sqFrame(m); !strings.Contains(frame, "status 403") {
		t.Errorf("error notice lacks the reason:\n%s", frame)
	}
	p.createErr = nil
	sqSave(t, m)
	if len(p.creates) != 2 {
		t.Fatalf("creates = %+v, want the retry to create again", p.creates)
	}
	if got := sqIDs(p.creates[1].ids); got != "A,B" {
		t.Fatalf("retry ids = %q, want A,B", got)
	}
}

func TestSaveQueuePartialAddFailureRetriesTail(t *testing.T) {
	p := &sqFakeProvider{addErrFor: map[string]error{"D": errors.New("status 403")}}
	m, _ := sqModel(t, p, sqTr("A", "Alpha"), sqTr("B", "Bravo"))
	sqSave(t, m)
	sqAppend(t, m, sqTr("C", "Charlie"), sqTr("D", "Delta"))
	sqSave(t, m)
	if frame := sqFrame(m); !strings.Contains(frame, "status 403") {
		t.Errorf("partial failure notice lacks the reason:\n%s", frame)
	}
	if len(p.adds) != 1 || p.adds[0].trackID != "C" {
		t.Fatalf("adds = %+v, want C confirmed before the failure", p.adds)
	}
	p.addErrFor = nil
	sqSave(t, m)
	if len(p.creates) != 1 {
		t.Fatalf("creates = %+v, want no new playlist on retry", p.creates)
	}
	if len(p.addAttempts) != 3 || p.addAttempts[2] != (sqAdd{playlistID: "p.1", trackID: "D"}) {
		t.Fatalf("attempts = %+v, want the retry to add D only", p.addAttempts)
	}
}

func TestSaveQueueSkipsUploadedTracks(t *testing.T) {
	p := &sqFakeProvider{}
	m, _ := sqModel(t, p, sqTr("A", "Alpha"), sqUploaded("i.u1", "Upload"), sqTr("B", "Bravo"))
	sqSave(t, m)
	if len(p.creates) != 1 || sqIDs(p.creates[0].ids) != "A,B" {
		t.Fatalf("creates = %+v, want A,B with the upload skipped", p.creates)
	}
	sqSave(t, m)
	if len(p.creates) != 1 || len(p.adds) != 0 {
		t.Fatalf("second w made calls: creates=%+v adds=%+v", p.creates, p.adds)
	}
}

func TestSaveQueueUnsavableReports(t *testing.T) {
	p := &sqFakeProvider{}
	m, _ := sqModel(t, p, sqUploaded("i.u1", "Upload One"), sqUploaded("i.u2", "Upload Two"))
	sqSave(t, m)
	if len(p.creates) != 0 || len(p.adds) != 0 {
		t.Fatalf("provider calls for an unsavable queue: creates=%+v adds=%+v", p.creates, p.adds)
	}
	if frame := sqFrame(m); !strings.Contains(frame, "cannot be saved") {
		t.Errorf("unsavable notice missing:\n%s", frame)
	}
}

func TestSaveQueueEmptyQueueReports(t *testing.T) {
	p := &sqFakeProvider{}
	m, _ := sqModel(t, p, sqTr("A", "Alpha"))
	m.queueTracks, m.queueIDs = nil, nil
	sqSave(t, m)
	if len(p.creates) != 0 {
		t.Fatalf("creates = %+v, want none for an empty queue", p.creates)
	}
	if frame := sqFrame(m); !strings.Contains(frame, "cannot be saved") {
		t.Errorf("empty queue notice missing:\n%s", frame)
	}
}

func TestSaveQueueDuplicateIDsPreserved(t *testing.T) {
	p := &sqFakeProvider{}
	m, _ := sqModel(t, p, sqTr("A", "Alpha"), sqTr("B", "Bravo"), sqTr("A", "Alpha"))
	sqSave(t, m)
	if len(p.creates) != 1 || sqIDs(p.creates[0].ids) != "A,B,A" {
		t.Fatalf("creates = %+v, want A,B,A in order", p.creates)
	}
	sqSave(t, m)
	if len(p.creates) != 1 || len(p.adds) != 0 {
		t.Fatalf("second w made calls: creates=%+v adds=%+v", p.creates, p.adds)
	}
}

func TestSaveQueueEmptyPlaylistIDCannotExtend(t *testing.T) {
	p := &sqFakeProvider{emptyID: true}
	m, _ := sqModel(t, p, sqTr("A", "Alpha"), sqTr("B", "Bravo"))
	m.vibeAIP.m.query = "jazz"
	sqSave(t, m)
	sqSave(t, m)
	if len(p.creates) != 1 {
		t.Fatalf("creates = %+v, want no blind duplicate without an ID", p.creates)
	}
	if frame := sqFrame(m); !strings.Contains(frame, "already in") {
		t.Errorf("already-saved notice missing for the ID-less playlist:\n%s", frame)
	}
	sqAppend(t, m, sqTr("C", "Charlie"))
	sqSave(t, m)
	if len(p.creates) != 1 || len(p.addAttempts) != 0 {
		t.Fatalf("tail made calls without an ID: creates=%+v attempts=%+v", p.creates, p.addAttempts)
	}
	if frame := sqFrame(m); !strings.Contains(frame, "cannot") {
		t.Errorf("cannot-extend notice missing:\n%s", frame)
	}
}

func TestSaveQueueSecondPressWhileSaving(t *testing.T) {
	p := &sqFakeProvider{}
	m, _ := sqModel(t, p, sqTr("A", "Alpha"), sqTr("B", "Bravo"))
	cmd := sqStartSave(t, m)
	sqSave(t, m)
	if frame := sqFrame(m); !strings.Contains(frame, "saving") {
		t.Errorf("second press while saving lacks the in-flight notice:\n%s", frame)
	}
	musicFeed(t, m, cmd)
	if len(p.creates) != 1 {
		t.Fatalf("creates = %+v, want the saves serialized into one", p.creates)
	}
}

func TestSaveQueueReplacementDuringSave(t *testing.T) {
	p := &sqFakeProvider{}
	m, _ := sqModel(t, p, sqTr("A", "Alpha"), sqTr("B", "Bravo"))
	cmd := sqStartSave(t, m)
	musicFeed(t, m, m.setQueue([]provider.Track{sqTr("X", "Xray"), sqTr("Y", "Yankee")}))
	musicFeed(t, m, cmd)
	sqSave(t, m)
	if len(p.creates) != 2 {
		t.Fatalf("creates = %+v, want a fresh playlist for the replaced queue", p.creates)
	}
	if got := sqIDs(p.creates[1].ids); got != "X,Y" {
		t.Fatalf("second create ids = %q, want X,Y", got)
	}
	if len(p.adds) != 0 {
		t.Fatalf("adds = %+v, want none into the old playlist", p.adds)
	}
}

func TestSaveQueueStaleCompletionAfterNewSave(t *testing.T) {
	p := &sqFakeProvider{}
	m, _ := sqModel(t, p, sqTr("A", "Alpha"), sqTr("B", "Bravo"))
	cmd := sqStartSave(t, m)
	var staleMsg tea.Msg
	for _, msg := range stageMsgs(t, cmd) {
		if _, ok := msg.(saveQueueDoneMsg); ok {
			staleMsg = msg
		}
	}
	if staleMsg == nil {
		t.Fatal("the started save produced no completion")
	}
	musicFeed(t, m, m.setQueue([]provider.Track{sqTr("A", "Alpha"), sqTr("B", "Bravo")}))
	_, _ = m.Update(staleMsg)
	sqSave(t, m)
	_, _ = m.Update(staleMsg)
	before := len(p.creates)
	sqSave(t, m)
	if len(p.creates) != before || len(p.adds) != 0 {
		t.Fatalf("stale completion clobbered the new save: creates=%+v adds=%+v", p.creates, p.adds)
	}
}

func TestSaveQueueSteerKeepsPrefix(t *testing.T) {
	p := &sqFakeProvider{}
	m, _ := sqModel(t, p, sqTr("A", "Alpha"), sqTr("B", "Bravo"))
	sqSave(t, m)
	m.vibeAITurnCmd("more like this", false, false)
	sqAppend(t, m, sqTr("C", "Charlie"))
	sqSave(t, m)
	if len(p.creates) != 1 {
		t.Fatalf("creates = %+v, want the steer to keep the saved playlist", p.creates)
	}
	if len(p.adds) != 1 || p.adds[0] != (sqAdd{playlistID: "p.1", trackID: "C"}) {
		t.Fatalf("adds = %+v, want C only", p.adds)
	}
}

func TestSaveQueueFailedSetKeepsPrefix(t *testing.T) {
	p := &sqFakeProvider{}
	m, fake := sqModel(t, p, sqTr("A", "Alpha"), sqTr("B", "Bravo"))
	sqSave(t, m)
	fake.setErr = errors.New("refused")
	musicFeed(t, m, m.setQueue([]provider.Track{sqTr("A", "Alpha"), sqTr("B", "Bravo"), sqTr("C", "Charlie")}))
	fake.setErr = nil
	sqAppend(t, m, sqTr("C", "Charlie"))
	sqSave(t, m)
	if len(p.creates) != 1 {
		t.Fatalf("creates = %+v, want the failed set to keep the prefix", p.creates)
	}
	if len(p.adds) != 1 || p.adds[0].trackID != "C" {
		t.Fatalf("adds = %+v, want C only", p.adds)
	}
}

func TestSaveQueueManualPlayNamesFromFirstTrack(t *testing.T) {
	p := &sqFakeProvider{}
	m, _ := sqModel(t, p, sqTr("A", "Alpha"))
	m.vibeAIP.m.query = "old request"
	musicFeed(t, m, m.musicPlayTracks([]provider.Track{sqTr("x1", "Manual One"), sqTr("x2", "Manual Two")}, nil))
	if got := m.vibeAIP.m.Query(); got != "" {
		t.Fatalf("query = %q, want the manual play to clear the old request", got)
	}
	sqSave(t, m)
	if len(p.creates) != 1 {
		t.Fatalf("creates = %+v, want one playlist", p.creates)
	}
	if p.creates[0].name != "AUX · Manual One" {
		t.Fatalf("created name = %q, want AUX · Manual One", p.creates[0].name)
	}
	if got := sqIDs(p.creates[0].ids); got != "x1,x2" {
		t.Fatalf("created ids = %q, want x1,x2", got)
	}
}

func TestSaveQueueNewStreamTakeoverCreatesNew(t *testing.T) {
	m, _ := nsQueueModel(t, "A", "B")
	p := &sqFakeProvider{}
	m.provider = p
	sqSave(t, m)
	if len(p.creates) != 1 || sqIDs(p.creates[0].ids) != "101,102" {
		t.Fatalf("creates = %+v, want the first save 101,102", p.creates)
	}
	nsSendNewStream(m, "new")
	nsFeed(t, m, nsGatherHandle(m, vibeAIDoneMsg{tracks: nsTracks("101", "102")}))
	sqSave(t, m)
	if len(p.creates) != 2 {
		t.Fatalf("creates = %+v, want a new playlist after the takeover", p.creates)
	}
	if p.creates[1].name != "AUX · new" {
		t.Fatalf("second create name = %q, want AUX · new", p.creates[1].name)
	}
	if len(p.adds) != 0 {
		t.Fatalf("adds = %+v, want nothing appended to the old stream's playlist", p.adds)
	}
}

func sqRefill(t *testing.T, m *Model, ids ...string) {
	t.Helper()
	tracks := make([]vibeai.Track, len(ids))
	for i, id := range ids {
		tracks[i] = vibeai.Track{ID: id, Artist: "Artist " + id, Title: "Title " + id}
	}
	m.vibeAI.staged = &vibeAIStaged{tracks: tracks, refill: true}
	musicFeed(t, m, m.vibeAIHandoff(m.playerState))
}

func TestSaveQueueAutomaticRefillAppends(t *testing.T) {
	p := &sqFakeProvider{}
	m, _ := sqModel(t, p, sqTr("A", "Alpha"), sqTr("B", "Bravo"))
	sqSave(t, m)
	sqPlayRow(t, m, 1)
	sqRefill(t, m, "C")
	if got := liveTitles(m.queueTracks); got != "Alpha,Bravo,Title C" {
		t.Fatalf("queue = %q, want the refill landed", got)
	}
	if len(p.creates) != 1 {
		t.Fatalf("creates = %+v, want the refill to join the saved playlist", p.creates)
	}
	if len(p.adds) != 1 || p.adds[0] != (sqAdd{playlistID: "p.1", trackID: "C"}) {
		t.Fatalf("adds = %+v, want the refill track only", p.adds)
	}
}

func TestSaveQueueAutomaticRefillMismatchDoesNotCreate(t *testing.T) {
	p := &sqFakeProvider{}
	m, _ := sqModel(t, p, sqTr("A", "Alpha"), sqTr("B", "Bravo"), sqTr("C", "Charlie"))
	sqSave(t, m)
	livePress(t, m, "down")
	livePress(t, m, "d")
	sqPlayRow(t, m, 1)
	sqRefill(t, m, "D")
	if len(p.creates) != 1 || len(p.addAttempts) != 0 {
		t.Fatalf("refill on a mismatch made calls: creates=%+v attempts=%+v", p.creates, p.addAttempts)
	}
	sqSave(t, m)
	if len(p.creates) != 2 {
		t.Fatalf("creates = %+v, want a manual w to create the edited queue", p.creates)
	}
	if got := sqIDs(p.creates[1].ids); got != "A,C,D" {
		t.Fatalf("second create ids = %q, want A,C,D", got)
	}
}

func TestSaveQueueRefillDuringSaveJoinsAfter(t *testing.T) {
	p := &sqFakeProvider{}
	m, _ := sqModel(t, p, sqTr("A", "Alpha"), sqTr("B", "Bravo"))
	cmd := sqStartSave(t, m)
	sqPlayRow(t, m, 1)
	sqRefill(t, m, "C")
	if len(p.addAttempts) != 0 {
		t.Fatalf("attempts = %+v, want the refill serialized behind the running save", p.addAttempts)
	}
	musicFeed(t, m, cmd)
	if len(p.creates) != 1 {
		t.Fatalf("creates = %+v, want one playlist", p.creates)
	}
	if len(p.adds) != 1 || p.adds[0] != (sqAdd{playlistID: "p.1", trackID: "C"}) {
		t.Fatalf("adds = %+v, want the deferred refill to join", p.adds)
	}
}

func TestSaveQueuePressBeforeTakeoverSavesPressedQueue(t *testing.T) {
	p := &sqFakeProvider{}
	m, _ := sqModel(t, p, sqTr("A", "Alpha"))
	m.vibeAIP.m.query = "old"
	nsSendNewStream(m, "new")
	swap := nsGatherHandle(m, vibeAIDoneMsg{tracks: nsTracks("X", "Y")})
	cmd := sqStartSave(t, m)
	if len(p.creates) != 0 {
		t.Fatalf("creates = %+v, want no provider IO inside Update", p.creates)
	}
	nsFeed(t, m, swap)
	musicFeed(t, m, cmd)
	if len(p.creates) != 1 || p.creates[0].name != "AUX · old" || sqIDs(p.creates[0].ids) != "A" {
		t.Fatalf("creates = %+v, want only A under the old name", p.creates)
	}
	if frame := sqFrame(m); strings.Contains(frame, "created ♫") {
		t.Errorf("stale completion produced a created notice:\n%s", frame)
	}
	sqSave(t, m)
	if len(p.creates) != 2 || p.creates[1].name != "AUX · new" || sqIDs(p.creates[1].ids) != "X,Y" {
		t.Fatalf("creates = %+v, want a fresh X,Y playlist for the new stream", p.creates)
	}
	if len(p.adds) != 0 {
		t.Fatalf("adds = %+v, want nothing appended to the stale playlist", p.adds)
	}
}

func TestSaveQueuePlaylistListenedSavesQueue(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	stage.SetLang("en")
	t.Cleanup(func() { stage.SetLang("en") })
	p := &sqFakeProvider{}
	m := newModel(newQueueEditorFake(nil))
	m.provider = p
	m.stateCh = nil
	m.vibeAI.stream = false
	vibeAITypeText(m, "playlist")
	gen := m.vibeAI.gen
	plan := playlistPlan()
	m.handleVibeAIMsg(vibeAIPlaylistMsg{gen: gen, plan: plan})
	acceptPick(m, gen, "1", "A", "One")
	acceptPick(m, gen, "2", "B", "Two")
	acceptPick(m, gen, "3", "C", "Three")
	m.handleVibeAIMsg(vibeAIDoneMsg{gen: gen, tracks: vibeTracks(), elapsed: time.Second, playlist: &plan})
	m.handleVibeAIMsg(vibeAISavedMsg{gen: gen, id: "p.1", name: "Haze", n: 3, created: true})
	st := m.vibeAIP.m.st
	for i := 0; i < 6000 && st.Phase() != stage.PhDone; i++ {
		st.Step(1.0 / 30)
	}
	if st.Phase() != stage.PhDone {
		t.Fatalf("phase = %v, want PhDone", st.Phase())
	}
	musicStep(m, 1)
	livePress(t, m, "enter")
	if st.Phase() != stage.PhPlay {
		t.Fatalf("phase = %v, want PhPlay after listening", st.Phase())
	}
	if got := sqIDs(m.queueIDs); got != "1,2,3" {
		t.Fatalf("queue = %q, want 1,2,3", got)
	}
	sqAppend(t, m, sqTr("4", "Four"))
	sqSave(t, m)
	if len(p.creates) != 1 || sqIDs(p.creates[0].ids) != "1,2,3,4" {
		t.Fatalf("creates = %+v, want the listened queue 1,2,3,4", p.creates)
	}
	musicFeed(t, m, m.musicPlayTracks([]provider.Track{sqTr("M", "Manual")}, nil))
	sqSave(t, m)
	if len(p.creates) != 2 || sqIDs(p.creates[1].ids) != "M" || p.creates[1].name != "AUX · Manual" {
		t.Fatalf("creates = %+v, want a fresh [M] under the manual title", p.creates)
	}
	if len(p.adds) != 0 {
		t.Fatalf("adds = %+v, want none for the listened playlist", p.adds)
	}
}

func TestSaveQueueDeferredRefillBoundaryRemoved(t *testing.T) {
	p := &sqFakeProvider{}
	m, _ := sqModel(t, p, sqTr("A", "Alpha"))
	cmd := sqStartSave(t, m)
	sqRefill(t, m, "B")
	livePress(t, m, "down")
	livePress(t, m, "d")
	sqAppend(t, m, sqTr("M", "Manual"))
	musicFeed(t, m, cmd)
	if len(p.creates) != 1 || sqIDs(p.creates[0].ids) != "A" {
		t.Fatalf("creates = %+v, want A only", p.creates)
	}
	if len(p.addAttempts) != 0 {
		t.Fatalf("attempts = %+v, want no auto add after the refill row was removed", p.addAttempts)
	}
	sqSave(t, m)
	if len(p.adds) != 1 || p.adds[0] != (sqAdd{playlistID: "p.1", trackID: "M"}) {
		t.Fatalf("adds = %+v, want the manual tail M on the next w", p.adds)
	}
}

func TestSaveQueueDeferredRefillOnlyBoundary(t *testing.T) {
	p := &sqFakeProvider{}
	m, _ := sqModel(t, p, sqTr("A", "Alpha"))
	cmd := sqStartSave(t, m)
	sqRefill(t, m, "B")
	sqAppend(t, m, sqTr("M", "Manual"))
	musicFeed(t, m, cmd)
	if len(p.adds) != 1 || p.adds[0] != (sqAdd{playlistID: "p.1", trackID: "B"}) {
		t.Fatalf("adds = %+v, want only the refill boundary B", p.adds)
	}
	sqSave(t, m)
	if len(p.adds) != 2 || p.adds[1] != (sqAdd{playlistID: "p.1", trackID: "M"}) {
		t.Fatalf("adds = %+v, want M left for the next w", p.adds)
	}
}

func TestSaveQueueManualNameClearedDespiteNewerGather(t *testing.T) {
	p := &sqFakeProvider{}
	m, _ := sqModel(t, p, sqTr("A", "Alpha"))
	m.vibeAIP.m.query = "old"
	manual := m.musicPlayTracks([]provider.Track{sqTr("M", "Manual")}, nil)
	nsSendNewStream(m, "fresh")
	musicFeed(t, m, manual)
	if m.vibeAI.gather == nil {
		t.Fatal("the confirmed manual play cancelled the newer gather")
	}
	nsFeed(t, m, nsGatherHandle(m, vibeAIDoneMsg{err: errors.New("timeout")}))
	sqSave(t, m)
	if len(p.creates) != 1 || sqIDs(p.creates[0].ids) != "M" || p.creates[0].name != "AUX · Manual" {
		t.Fatalf("creates = %+v, want [M] named from its first track", p.creates)
	}
}

type sqStoreProvider struct {
	*sqFakeProvider
}

func (p *sqStoreProvider) GetPlaylistTracks(_ context.Context, id string) ([]provider.Track, error) {
	var out []provider.Track
	for i, c := range p.creates {
		if fmt.Sprintf("p.%d", i+1) == id {
			for _, tid := range c.ids {
				out = append(out, sqTr(tid, tid))
			}
		}
	}
	for _, a := range p.adds {
		if a.playlistID == id {
			out = append(out, sqTr(a.trackID, a.trackID))
		}
	}
	return out, nil
}

func (p *sqStoreProvider) GetLibraryPlaylists(_ context.Context) ([]provider.Playlist, error) {
	out := []provider.Playlist{{ID: "p.other", Name: "Existing"}}
	for range p.creates {
		out = append(out, provider.Playlist{ID: "p.real", Name: "Saved"})
	}
	return out, nil
}

func sqPlaylistIDs(t *testing.T, m *Model, id string) string {
	t.Helper()
	r, err := m.musicLibrary().Load(context.Background(), library.Playlist, id)
	if err != nil {
		t.Fatal(err)
	}
	return sqIDs(liveIDs(r.Songs))
}

func sqListIDs(t *testing.T, m *Model) string {
	t.Helper()
	r, err := m.musicLibrary().Load(context.Background(), library.Playlists, "")
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]string, len(r.Playlists))
	for i, pl := range r.Playlists {
		ids[i] = pl.ID
	}
	return sqIDs(ids)
}

func TestSaveQueuePartialAddRefreshesCache(t *testing.T) {
	p := &sqFakeProvider{addErrFor: map[string]error{"D": errors.New("status 403")}}
	m, _ := sqModel(t, p, sqTr("A", "Alpha"))
	m.provider = &sqStoreProvider{p}
	sqSave(t, m)
	if got := sqPlaylistIDs(t, m, "p.1"); got != "A" {
		t.Fatalf("cached playlist = %q, want A", got)
	}
	sqAppend(t, m, sqTr("C", "Charlie"), sqTr("D", "Delta"))
	sqSave(t, m)
	if got := sqPlaylistIDs(t, m, "p.1"); got != "A,C" {
		t.Fatalf("cached playlist = %q, want A,C after the confirmed partial add", got)
	}
}

func TestSaveQueueEmptyIDCreateRefreshesListCache(t *testing.T) {
	p := &sqFakeProvider{emptyID: true}
	m, _ := sqModel(t, p, sqTr("A", "Alpha"))
	m.provider = &sqStoreProvider{p}
	if got := sqListIDs(t, m); got != "p.other" {
		t.Fatalf("cached list = %q, want p.other", got)
	}
	sqSave(t, m)
	if got := sqListIDs(t, m); got != "p.other,p.real" {
		t.Fatalf("cached list = %q, want p.other,p.real after the ID-less create", got)
	}
}

func TestSaveQueueStaleCompletionRefreshesCache(t *testing.T) {
	p := &sqFakeProvider{}
	m, _ := sqModel(t, p, sqTr("A", "Alpha"), sqTr("B", "Bravo"))
	m.provider = &sqStoreProvider{p}
	if got := sqListIDs(t, m); got != "p.other" {
		t.Fatalf("cached list = %q, want p.other", got)
	}
	cmd := sqStartSave(t, m)
	var staleMsg tea.Msg
	for _, msg := range stageMsgs(t, cmd) {
		if _, ok := msg.(saveQueueDoneMsg); ok {
			staleMsg = msg
		}
	}
	if staleMsg == nil {
		t.Fatal("the started save produced no completion")
	}
	musicFeed(t, m, m.setQueue([]provider.Track{sqTr("X", "Xray"), sqTr("Y", "Yankee")}))
	_, refresh := m.Update(staleMsg)
	musicFeed(t, m, refresh)
	if got := sqListIDs(t, m); got != "p.other,p.real" {
		t.Fatalf("cached list = %q, want p.other,p.real after the stale confirmed create", got)
	}
	if frame := sqFrame(m); strings.Contains(frame, "created ♫") {
		t.Errorf("stale completion produced a created notice:\n%s", frame)
	}
	sqSave(t, m)
	if len(p.creates) != 2 || sqIDs(p.creates[1].ids) != "X,Y" || len(p.adds) != 0 {
		t.Fatalf("creates = %+v adds = %+v, want a fresh X,Y save with no stale link", p.creates, p.adds)
	}
}

func TestSaveQueueStartupReplayKeepsIdentity(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	m := newModel(nil)
	m.provider = nil
	m.stateCh = nil
	vibeAITypeText(m, "first")
	gen := m.vibeAI.gen
	acceptPick(m, gen, "1", "A", "One")
	acceptPick(m, gen, "2", "B", "Two")
	acceptPick(m, gen, "3", "C", "Three")
	m.handleVibeAIMsg(vibeAIDoneMsg{gen: gen, tracks: vibeTracks(), elapsed: time.Second})
	musicStep(m, 90)
	if m.vibeAIP.m.st.Phase() != stage.PhPlay {
		t.Fatalf("phase = %v, want PhPlay", m.vibeAIP.m.st.Phase())
	}
	p := &sqFakeProvider{}
	m.vibeAI.stream = false
	m.player = newQueueEditorFake(nil)
	m.provider = p
	flush := m.vibeAIFlushPending()
	cmd := sqStartSave(t, m)
	if len(p.creates) != 0 {
		t.Fatalf("creates = %+v, want no provider IO inside Update", p.creates)
	}
	musicFeed(t, m, flush)
	musicFeed(t, m, cmd)
	if len(p.creates) != 1 || sqIDs(p.creates[0].ids) != "1,2,3" {
		t.Fatalf("creates = %+v, want one playlist 1,2,3", p.creates)
	}
	sqSave(t, m)
	if len(p.creates) != 1 || len(p.adds) != 0 {
		t.Fatalf("creates = %+v adds = %+v, want the replay to keep the saved identity", p.creates, p.adds)
	}
}

func TestSaveQueueWithoutSavedRefillDoesNotCreate(t *testing.T) {
	p := &sqFakeProvider{}
	m, _ := sqModel(t, p, sqTr("A", "Alpha"))
	sqPlayRow(t, m, 0)
	sqRefill(t, m, "B")
	if len(p.creates) != 0 || len(p.addAttempts) != 0 {
		t.Fatalf("refill without a save made calls: creates=%+v attempts=%+v", p.creates, p.addAttempts)
	}
	sqSave(t, m)
	if len(p.creates) != 1 || sqIDs(p.creates[0].ids) != "A,B" {
		t.Fatalf("creates = %+v, want the whole queue A,B", p.creates)
	}
}
