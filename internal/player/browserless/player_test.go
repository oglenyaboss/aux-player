//go:build linux || darwin || windows

package browserless

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/oglenyaboss/aux-player/internal/config"
	"github.com/oglenyaboss/aux-player/internal/player"
	"github.com/oglenyaboss/aux-player/internal/player/browserless/license"
	"github.com/oglenyaboss/aux-player/internal/provider"
	"github.com/oglenyaboss/aux-player/internal/provider/apple"
)

func TestPlayerQueueIndexAdjustments(t *testing.T) {
	tracks := []provider.Track{
		{ID: "0"},
		{ID: "1"},
		{ID: "2"},
		{ID: "3"},
	}

	p := &Player{
		queue: tracks,
		idx:   2, // playing track "2"
	}

	// Move playing item (index 2) to 0
	_ = p.MoveInQueue(2, 0)
	if p.idx != 0 {
		t.Errorf("expected idx 0 after moving playing item to 0, got %d", p.idx)
	}
	if p.queue[p.idx].ID != "2" {
		t.Errorf("expected playing track to remain ID '2', got ID %s", p.queue[p.idx].ID)
	}

	// Queue is now: [2, 0, 1, 3], idx is 0 ("2")
	// Move item from 3 ("3") to 0. It shifts playing item rightwards!
	_ = p.MoveInQueue(3, 0)
	// Queue is now: [3, 2, 0, 1], idx should have incremented to 1
	if p.idx != 1 {
		t.Errorf("expected idx 1 after inserting before playing item, got %d", p.idx)
	}
	if p.queue[p.idx].ID != "2" {
		t.Errorf("expected playing track to remain ID '2', got ID %s", p.queue[p.idx].ID)
	}

	// Move item from 0 ("3") to 3 (after playing item). It shifts playing item leftwards!
	_ = p.MoveInQueue(0, 3)
	// Queue is now: [2, 0, 3, 1] or similar, idx should have decremented to 0
	if p.idx != 0 {
		t.Errorf("expected idx 0 after moving item past playing item, got %d", p.idx)
	}
	if p.queue[p.idx].ID != "2" {
		t.Errorf("expected playing track to remain ID '2', got ID %s", p.queue[p.idx].ID)
	}

	// Remove item before playing index
	p.idx = 2 // say playing item at index 2
	_ = p.RemoveFromQueue(0)
	// Item before index removed, playing item shifts left: idx becomes 1
	if p.idx != 1 {
		t.Errorf("expected idx 1 after removing prior item, got %d", p.idx)
	}

	// Remove current playing item
	_ = p.RemoveFromQueue(1)
	if p.state.Track != nil {
		t.Errorf("expected Track to be cleared after removing playing item, got %+v", p.state.Track)
	}
}

func TestStreamServerSecurity(t *testing.T) {
	dummyHex := "0123456789abcdef0123456789abcdef"
	s := &StreamServer{
		authToken: dummyHex,
		streams:   make(map[string]*trackStream),
	}

	// Non-loopback RemoteAddr should be forbidden
	req := httptest.NewRequest(http.MethodGet, "/stream/fake/"+dummyHex+".aac", nil)
	req.RemoteAddr = "192.168.1.100:12345"
	rr := httptest.NewRecorder()
	s.handleStream(rr, req)
	if rr.Code != http.StatusForbidden {
		t.Errorf("expected 403 Forbidden for non-loopback remote addr, got %d", rr.Code)
	}

	// Foreign Host header should be forbidden
	req = httptest.NewRequest(http.MethodGet, "/stream/fake/"+dummyHex+".aac", nil)
	req.RemoteAddr = "127.0.0.1:12345"
	req.Host = "evil-rebinding-domain.com"
	rr = httptest.NewRecorder()
	s.handleStream(rr, req)
	if rr.Code != http.StatusForbidden {
		t.Errorf("expected 403 Forbidden for invalid host header, got %d", rr.Code)
	}

	// Valid host + loopback, but invalid auth token
	req = httptest.NewRequest(http.MethodGet, "/stream/fake/wrong-hex.aac", nil)
	req.RemoteAddr = "127.0.0.1:12345"
	req.Host = "127.0.0.1:8080"
	rr = httptest.NewRecorder()
	s.handleStream(rr, req)
	if rr.Code != http.StatusUnauthorized {
		t.Errorf("expected 401 Unauthorized for wrong token, got %d", rr.Code)
	}

	// Valid host, loopback, and auth token, but stream does not exist
	req = httptest.NewRequest(http.MethodGet, "/stream/fake/"+dummyHex+".aac", nil)
	req.RemoteAddr = "127.0.0.1:12345"
	req.Host = "127.0.0.1:8080"
	rr = httptest.NewRecorder()
	s.handleStream(rr, req)
	if rr.Code != http.StatusNotFound {
		t.Errorf("expected 404 Not Found for non-existent stream, got %d", rr.Code)
	}
}

type noopSink struct{}

func (noopSink) PlayURI(string)             {}
func (noopSink) SetNextURI(string)          {}
func (noopSink) Play()                      {}
func (noopSink) Pause()                     {}
func (noopSink) Stop()                      {}
func (noopSink) Seek(time.Duration)         {}
func (noopSink) SetVolume(float64)          {}
func (noopSink) SetEqualizer([]float64)     {}
func (noopSink) Position() time.Duration    { return 0 }
func (noopSink) OnEOS(func())               {}
func (noopSink) OnError(func(error))        {}
func (noopSink) OnStreamStart(func(string)) {}
func (noopSink) Destroy()                   {}

type rewriteTransport struct {
	target string
	rt     http.RoundTripper
}

func (t rewriteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	u, _ := url.Parse(t.target)
	clone.URL.Scheme = u.Scheme
	clone.URL.Host = u.Host
	return t.rt.RoundTrip(clone)
}

func TestPlayTrack_TriggersOnSessionExpiredOn401(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	cfg := &config.Config{AppleDeveloperToken: "dev", AppleUserToken: "expired"}
	lic := license.NewClientWithHTTPClient(cfg, &http.Client{Transport: rewriteTransport{target: srv.URL, rt: http.DefaultTransport}})

	streamer, err := NewStreamServer(nil, lic)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = streamer.Close() }()

	var expiredCalls atomic.Int32
	done := make(chan struct{}, 1)
	p := &Player{
		cfg:       cfg,
		licClient: lic,
		streamer:  streamer,
		sink:      noopSink{},
		OnSessionExpired: func() {
			expiredCalls.Add(1)
			select {
			case done <- struct{}{}:
			default:
			}
		},
	}

	p.playTrack(provider.Track{ID: "123", Title: "Song"})
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for OnSessionExpired")
	}
	if got := expiredCalls.Load(); got != 1 {
		t.Errorf("OnSessionExpired called %d times, want 1", got)
	}
}

func TestPlayTrack_SkipsUnavailableTrackAndAdvances(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"songList":[]}`))
	}))
	defer srv.Close()

	cfg := &config.Config{AppleDeveloperToken: "dev", AppleUserToken: "user"}
	lic := license.NewClientWithHTTPClient(cfg, &http.Client{Transport: rewriteTransport{target: srv.URL, rt: http.DefaultTransport}})

	streamer, err := NewStreamServer(nil, lic)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = streamer.Close() }()

	p := &Player{
		cfg:       cfg,
		licClient: lic,
		streamer:  streamer,
		sink:      noopSink{},
		queue: []provider.Track{
			{ID: "unavail-1", Title: "Blocked"},
			{ID: "unavail-2", Title: "Next"},
		},
		idx: 0,
	}
	sub := p.Subscribe()
	p.playTrack(p.queue[0])

	deadline := time.After(2 * time.Second)
	sawSkipped := false
	for !sawSkipped {
		select {
		case st := <-sub:
			if st.SkippedID == "unavail-1" {
				sawSkipped = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for SkippedID=unavail-1 broadcast")
		}
	}
}

func unavailableTestPlayer(t *testing.T, body string, tracks []provider.Track) (*Player, <-chan player.State) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)

	cfg := &config.Config{AppleDeveloperToken: "dev", AppleUserToken: "user"}
	lic := license.NewClientWithHTTPClient(cfg, &http.Client{Transport: rewriteTransport{target: srv.URL, rt: http.DefaultTransport}})

	streamer, err := NewStreamServer(nil, lic)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = streamer.Close() })

	p := &Player{cfg: cfg, licClient: lic, streamer: streamer, sink: noopSink{}, queue: tracks}
	t.Cleanup(p.bcast.Close)
	return p, p.Subscribe()
}

func TestPlayTrack_Explicit3082SkipsWithDiagnosticAndAdvances(t *testing.T) {
	p, sub := unavailableTestPlayer(t, `{"failureType":"3082","customerMessage":"PRIVATE"}`, []provider.Track{
		{ID: "explicit-1", Title: "Blocked"},
		{ID: "explicit-2", Title: "Next"},
	})
	p.playTrack(p.queue[0])

	var skip player.State
	advanced := false
	deadline := time.After(2 * time.Second)
	for skip.SkippedID == "" || !advanced {
		select {
		case st := <-sub:
			if st.SkippedID == "explicit-1" && skip.SkippedID == "" {
				skip = st
			}
			if st.Track != nil && st.Track.ID == "explicit-2" {
				advanced = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for explicit skip and queue advance")
		}
	}
	if skip.Error != player.ExplicitRestrictedError {
		t.Errorf("skip Error = %q, want %q", skip.Error, player.ExplicitRestrictedError)
	}
	logs := strings.Join(skip.Logs, " ")
	for _, text := range []string{skip.Error, logs} {
		if !strings.Contains(text, "3082") || !strings.Contains(text, "explicit") {
			t.Errorf("skip diagnostic %q must mention 3082 and explicit", text)
		}
		if strings.Contains(text, "PRIVATE") {
			t.Errorf("skip diagnostic %q must not leak customerMessage", text)
		}
	}
}

func TestPlayTrack_GenericUnavailableHasNoExplicitDiagnostic(t *testing.T) {
	p, sub := unavailableTestPlayer(t, `{"failureType":"9999","customerMessage":"PRIVATE"}`, []provider.Track{
		{ID: "generic-1", Title: "Blocked"},
	})
	p.playTrack(p.queue[0])

	deadline := time.After(2 * time.Second)
	for {
		select {
		case st := <-sub:
			if st.SkippedID != "generic-1" {
				continue
			}
			if st.Error == player.ExplicitRestrictedError {
				t.Errorf("generic skip Error must not be the explicit restricted error")
			}
			logs := strings.Join(st.Logs, " ")
			for _, text := range []string{st.Error, logs} {
				if strings.Contains(text, "3082") || strings.Contains(text, "explicit") || strings.Contains(text, "PRIVATE") {
					t.Errorf("generic skip diagnostic %q must not mention explicit restriction or customerMessage", text)
				}
			}
			return
		case <-deadline:
			t.Fatal("timed out waiting for generic SkippedID broadcast")
		}
	}
}

func TestPlayTrack_Explicit3082ExhaustedQueueEndsForAppend(t *testing.T) {
	p, sub := unavailableTestPlayer(t, `{"failureType":"3082"}`, nil)
	if err := p.SetQueue([]string{"1"}); err != nil {
		t.Fatal(err)
	}
	deadline := time.After(2 * time.Second)
	skipped := false
	for !skipped {
		select {
		case st := <-sub:
			skipped = st.SkippedID == "1"
		case <-deadline:
			t.Fatal("timed out waiting for explicit skip broadcast")
		}
	}
	if err := p.AppendQueue([]string{"2"}); err != nil {
		t.Fatal(err)
	}
	st, _ := p.GetState()
	if st.Track == nil || st.Track.ID != "2" {
		t.Errorf("after append to exhausted queue: Track = %+v, want track 2 started", st.Track)
	}
}

type spySink struct {
	noopSink
	plays         atomic.Int32
	pauses        atomic.Int32
	mu            sync.Mutex
	nextURI       string
	takenURI      string
	onStreamStart func(string)
}

func (s *spySink) WithdrawNextURI(uri string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if uri == s.takenURI {
		return false
	}
	if s.nextURI == uri {
		s.nextURI = ""
	}
	return true
}

func queueEditIDs(tracks []provider.Track) []string {
	ids := make([]string, len(tracks))
	for i, tr := range tracks {
		ids[i] = tr.ID
	}
	return ids
}

func (s *spySink) Play()  { s.plays.Add(1) }
func (s *spySink) Pause() { s.pauses.Add(1) }

func (s *spySink) SetNextURI(uri string) {
	s.mu.Lock()
	s.nextURI = uri
	s.mu.Unlock()
}

func (s *spySink) OnStreamStart(fn func(string)) {
	s.mu.Lock()
	s.onStreamStart = fn
	s.mu.Unlock()
}
func TestPlayWhileLoadingDoesNotCallSinkPlay(t *testing.T) {
	sink := &spySink{}
	p := &Player{sink: sink}
	p.state.Loading = true

	if err := p.Play(); err != nil {
		t.Fatalf("Play: %v", err)
	}
	if got := sink.plays.Load(); got != 0 {
		t.Errorf("sink.Play() called %d times while Loading=true, want 0 (avoid GStreamer empty-URI error)", got)
	}
}

func TestSinkErrorDoesNotPersistInPlayerState(t *testing.T) {
	p := &Player{sink: noopSink{}}
	p.mu.Lock()
	p.streamErr = "stream 123: segment 1/10: decrypt: status 2"
	p.mu.Unlock()

	sub := p.Subscribe()
	// Simulate sink reporting a generic error after stream failure.
	p.mu.Lock()
	s := p.state
	s.Error = p.streamErr
	p.mu.Unlock()
	p.bcast.Send(s)

	got := <-sub
	if got.Error != "stream 123: segment 1/10: decrypt: status 2" {
		t.Errorf("broadcast Error = %q, want streamErr", got.Error)
	}
	st, _ := p.GetState()
	if st.Error != "" {
		t.Errorf("stored p.state.Error = %q, want empty so pollPosition does not re-broadcast it", st.Error)
	}
}

func TestGaplessStreamStartTransitionsToPreparedNextTrack(t *testing.T) {
	sink := &spySink{}
	breatheURL := "http://127.0.0.1:1234/stream/2-999/tok.aac"
	prep := &preparedNext{
		idx:       1,
		track:     provider.Track{ID: "2", Title: "Breathe"},
		streamURL: breatheURL,
		duration:  169 * time.Second,
	}
	p := &Player{
		sink: sink,
		queue: []provider.Track{
			{ID: "1", Title: "Speak to Me"},
			{ID: "2", Title: "Breathe"},
		},
		idx:         0,
		nextPrep:    prep,
		stagedPreps: map[string]*preparedNext{breatheURL: prep},
	}
	p.state.Track = &p.queue[0]
	p.state.Playing = true
	sink.OnStreamStart(p.handleStreamStart)

	sub := p.Subscribe()
	sink.onStreamStart(breatheURL)

	st := <-sub
	if st.Track == nil || st.Track.Title != "Breathe" || st.Track.Duration != 169*time.Second {
		t.Fatalf("after stream-start: Track = %+v, want Breathe (169s)", st.Track)
	}
	if p.QueueIndex() != 1 {
		t.Errorf("QueueIndex = %d, want 1", p.QueueIndex())
	}
}

func TestGaplessStreamStartUsesCommittedURIAfterLateQueueRemoval(t *testing.T) {
	sink := &spySink{}
	breatheURL := "http://127.0.0.1:1234/stream/2-999/tok.aac"
	onTheRunURL := "http://127.0.0.1:1234/stream/3-999/tok.aac"

	breathePrep := &preparedNext{
		idx:       1,
		track:     provider.Track{ID: "2", Title: "Breathe"},
		streamURL: breatheURL,
		duration:  169 * time.Second,
	}
	onTheRunPrep := &preparedNext{
		idx:       1,
		track:     provider.Track{ID: "3", Title: "On the Run"},
		streamURL: onTheRunURL,
		duration:  225 * time.Second,
	}

	p := &Player{
		sink: sink,
		queue: []provider.Track{
			{ID: "1", Title: "Speak to Me"},
			{ID: "2", Title: "Breathe"},
			{ID: "3", Title: "On the Run"},
		},
		idx:         0,
		nextPrep:    breathePrep,
		stagedPreps: map[string]*preparedNext{breatheURL: breathePrep},
	}
	p.state.Track = &p.queue[0]
	p.state.Playing = true
	sink.OnStreamStart(p.handleStreamStart)

	// Remove "Breathe" after playbin already committed to breatheURL on about-to-finish,
	// and simulate re-prefetching "On the Run" before the audible join completes.
	if err := p.RemoveFromQueue(1); err != nil {
		t.Fatalf("RemoveFromQueue(1): %v", err)
	}
	p.mu.Lock()
	p.nextPrep = onTheRunPrep
	p.stagedPreps[onTheRunURL] = onTheRunPrep
	p.mu.Unlock()

	sub := p.Subscribe()
	sink.onStreamStart(breatheURL)

	st := <-sub
	if st.Track == nil || st.Track.Title != "Breathe" {
		t.Fatalf("after stream-start for committed Breathe URI: Track = %+v, want Breathe", st.Track)
	}
	// Because Breathe was removed from the queue, idx must stay at 0 so the
	// subsequent join advances to On the Run (now at index 1) rather than skipping it.
	if gotIdx := p.QueueIndex(); gotIdx != 0 {
		t.Errorf("QueueIndex = %d, want 0 so On the Run (idx 1) plays next", gotIdx)
	}
	p.mu.RLock()
	nextIdx, nextTrack, ok := p.nextCandidateLocked()
	p.mu.RUnlock()
	if !ok || nextIdx != 1 || nextTrack.ID != "3" {
		t.Errorf("nextCandidate after committed removed track = (%d, %q, %v), want (1, \"3\", true)", nextIdx, nextTrack.ID, ok)
	}
}

func takenSuccessorPlayer(taken bool) (*Player, *spySink, string, provider.Track) {
	sink := &spySink{}
	a := provider.Track{ID: "A", Title: "A"}
	b := provider.Track{ID: "B", Title: "B"}
	url := "http://127.0.0.1:1234/stream/b-999/tok.aac"
	prep := &preparedNext{idx: 1, track: b, streamURL: url}
	p := &Player{
		sink:        sink,
		queue:       []provider.Track{a, b},
		idx:         0,
		nextPrep:    prep,
		stagedPreps: map[string]*preparedNext{url: prep},
	}
	cur := a
	p.state.Track = &cur
	p.state.Playing = true
	p.state.QueuePos = 1
	sink.OnStreamStart(p.handleStreamStart)
	p.mu.Lock()
	p.stagePreparedLocked(prep)
	p.mu.Unlock()
	if taken {
		sink.takenURI = url
	}
	return p, sink, url, b
}

func queueEditAdvanceTaken(t *testing.T, p *Player, sink *spySink, url string) {
	t.Helper()
	sink.onStreamStart(url)
	st, _ := p.GetState()
	if st.Track == nil || st.Track.ID != "B" {
		t.Fatalf("playing = %+v, want the claimed successor B", st.Track)
	}
	if st.QueuePos != 2 {
		t.Fatalf("B QueuePos = %d, want 2", st.QueuePos)
	}
}

// F1: a successor the sink has already taken cannot be jumped over or
// removed; the insertion lands after it and it still plays.
func TestQueueEditTakenSuccessorInsertPlacesAfterIt(t *testing.T) {
	p, sink, url, _ := takenSuccessorPlayer(true)
	c := provider.Track{ID: "C", Title: "C"}
	if err := p.InsertNext([]provider.Track{c}); err != nil {
		t.Fatal(err)
	}
	if got := queueEditIDs(p.Queue()); !slices.Equal(got, []string{"A", "B", "C"}) {
		t.Fatalf("queue = %v, want [A B C]", got)
	}
	queueEditAdvanceTaken(t, p, sink, url)
	p.mu.RLock()
	idx, next, ok := p.nextCandidateLocked()
	p.mu.RUnlock()
	if !ok || idx != 2 || next.ID != "C" {
		t.Fatalf("next after claimed B = (%d, %q, %v), want (2, C, true)", idx, next.ID, ok)
	}
}

func TestQueueEditTakenSuccessorRemoveRefused(t *testing.T) {
	p, sink, url, _ := takenSuccessorPlayer(true)
	if err := p.RemoveAt(1, "B"); !errors.Is(err, player.ErrQueueCommitted) {
		t.Fatalf("RemoveAt(taken B) err = %v, want ErrQueueCommitted", err)
	}
	if got := queueEditIDs(p.Queue()); !slices.Equal(got, []string{"A", "B"}) {
		t.Fatalf("queue = %v, want [A B] unchanged", got)
	}
	queueEditAdvanceTaken(t, p, sink, url)
}

func TestQueueEditUntakenSuccessorEditsProceed(t *testing.T) {
	p, sink, _, _ := takenSuccessorPlayer(false)
	c := provider.Track{ID: "C", Title: "C"}
	if err := p.InsertNext([]provider.Track{c}); err != nil {
		t.Fatal(err)
	}
	if got := queueEditIDs(p.Queue()); !slices.Equal(got, []string{"A", "C", "B"}) {
		t.Fatalf("queue = %v, want [A C B]", got)
	}
	sink.mu.Lock()
	nextURI := sink.nextURI
	sink.mu.Unlock()
	if nextURI != "" {
		t.Fatalf("sink nextURI = %q, want withdrawn before insertion", nextURI)
	}

	p2, sink2, _, _ := takenSuccessorPlayer(false)
	if err := p2.RemoveAt(1, "B"); err != nil {
		t.Fatal(err)
	}
	if got := queueEditIDs(p2.Queue()); !slices.Equal(got, []string{"A"}) {
		t.Fatalf("queue = %v, want [A]", got)
	}
	sink2.mu.Lock()
	nextURI2 := sink2.nextURI
	sink2.mu.Unlock()
	if nextURI2 != "" {
		t.Fatalf("sink nextURI = %q, want withdrawn before removal", nextURI2)
	}
}

func TestQueueEditWithdrawnSuccessorLaterEditsProceed(t *testing.T) {
	p, _, _, _ := takenSuccessorPlayer(false)
	c := provider.Track{ID: "C", Title: "C"}
	d := provider.Track{ID: "D", Title: "D"}
	if err := p.InsertNext([]provider.Track{c}); err != nil {
		t.Fatal(err)
	}
	if got := queueEditIDs(p.Queue()); !slices.Equal(got, []string{"A", "C", "B"}) {
		t.Fatalf("queue = %v, want [A C B]", got)
	}
	if err := p.RemoveAt(2, "B"); err != nil {
		t.Fatalf("RemoveAt(withdrawn B) err = %v, want nil", err)
	}
	if got := queueEditIDs(p.Queue()); !slices.Equal(got, []string{"A", "C"}) {
		t.Fatalf("queue = %v, want [A C]", got)
	}
	if err := p.InsertNext([]provider.Track{d}); err != nil {
		t.Fatal(err)
	}
	if got := queueEditIDs(p.Queue()); !slices.Equal(got, []string{"A", "D", "C"}) {
		t.Fatalf("queue = %v, want [A D C]", got)
	}
}

func TestEndOfQueue_PlayRestartsFromBeginning(t *testing.T) {
	sink := &spySink{}
	p := &Player{
		sink: sink,
		queue: []provider.Track{
			{ID: "track-1", Title: "Song 1"},
			{ID: "track-2", Title: "Song 2"},
		},
		idx:          1,
		curStreamURL: "http://127.0.0.1:1234/stream/track-2/tok.aac",
	}
	p.state.Track = &p.queue[1]
	p.state.Playing = true
	p.state.Position = 180 * time.Second

	sub := p.Subscribe()

	// Reaching the end of the queue with RepeatModeOff stops playback and resets Position to 0.
	if err := p.Next(); err != nil {
		t.Fatalf("Next at end of queue: %v", err)
	}
	st := <-sub
	if st.Playing {
		t.Errorf("after Next at end of queue: Playing = true, want false")
	}
	if st.Position != 0 {
		t.Errorf("after Next at end of queue: Position = %v, want 0", st.Position)
	}
	if !p.ended || p.curStreamURL != "" {
		t.Errorf("after Next at end of queue: ended=%v curStreamURL=%q, want true and empty", p.ended, p.curStreamURL)
	}

	// Pressing Play after the queue ended restarts from index 0 via playTrack
	// instead of calling sink.Play() on an exhausted pipeline.
	if err := p.Play(); err != nil {
		t.Fatalf("Play after end of queue: %v", err)
	}
	st = <-sub
	if !st.Loading || st.Track == nil || st.Track.ID != "track-1" {
		t.Errorf("after Play at end of queue: Loading=%v Track=%+v, want Loading=true Track=track-1", st.Loading, st.Track)
	}
	if p.QueueIndex() != 0 {
		t.Errorf("QueueIndex after Play at end of queue = %d, want 0", p.QueueIndex())
	}
	if got := sink.plays.Load(); got != 0 {
		t.Errorf("sink.Play() called %d times on exhausted stream, want 0", got)
	}
	if p.playCtx != nil {
		p.playCtx()
	}
}

func TestEndOfQueue_AppendQueueStartsFirstAppendedTrack(t *testing.T) {
	sink := &spySink{}
	p := &Player{
		sink: sink,
		queue: []provider.Track{
			{ID: "seed-1", Title: "Seed"},
		},
		idx:   0,
		ended: true,
	}
	p.state.Track = &p.queue[0]
	p.state.Playing = false

	sub := p.Subscribe()
	if err := p.AppendQueue([]string{"radio-1", "radio-2"}); err != nil {
		t.Fatalf("AppendQueue: %v", err)
	}
	st := <-sub
	if !st.Loading || st.Track == nil || st.Track.ID != "radio-1" {
		t.Errorf("after AppendQueue on ended queue: Loading=%v Track=%+v, want Loading=true Track=radio-1", st.Loading, st.Track)
	}
	if got := p.QueueIndex(); got != 1 {
		t.Errorf("QueueIndex = %d, want 1 (first appended track)", got)
	}
	if p.playCtx != nil {
		p.playCtx()
	}
}

// fakeCatalog stands in for the Apple provider so a test can prove whether a
// library ID went back to the catalog lookup or not.
type fakeCatalog struct {
	mu         sync.Mutex
	calls      []string
	resolveID  string
	resolveErr error
}

func (f *fakeCatalog) ResolveCatalogSongID(_ context.Context, libraryID string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, libraryID)
	return f.resolveID, f.resolveErr
}

func (f *fakeCatalog) GetCatalogTracks(_ context.Context, _ []string) ([]provider.Track, error) {
	return nil, nil
}

func (f *fakeCatalog) GetPlaylistTracks(_ context.Context, _ string) ([]provider.Track, error) {
	return nil, nil
}

func (f *fakeCatalog) resolveCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func waitState(t *testing.T, sub <-chan player.State, pred func(player.State) bool) player.State {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for {
		select {
		case st := <-sub:
			if pred(st) {
				return st
			}
		case <-deadline:
			t.Fatal("timed out waiting for the player state")
		}
	}
}

// R1: a known catalog ID is used as is; only a bare library ID goes back to the
// catalog lookup.
func TestCatalogIDForUsesKnownCatalogWithoutResolve(t *testing.T) {
	fake := &fakeCatalog{resolveID: "1607993324"}
	p := &Player{provider: fake}

	id, err := p.catalogIDFor(t.Context(), provider.Track{ID: "i.example", CatalogID: "1607993324"})
	if err != nil || id != "1607993324" {
		t.Fatalf("catalogIDFor(known) = %q, %v; want 1607993324, nil", id, err)
	}
	if got := fake.resolveCalls(); got != 0 {
		t.Fatalf("resolve calls = %d, want 0 for a known catalog ID", got)
	}

	id, err = p.catalogIDFor(t.Context(), provider.Track{ID: "i.example"})
	if err != nil || id != "1607993324" {
		t.Fatalf("catalogIDFor(bare library) = %q, %v; want the resolved 1607993324", id, err)
	}
	if got := fake.resolveCalls(); got != 1 {
		t.Fatalf("resolve calls = %d, want 1 for a bare library ID", got)
	}

	id, err = p.catalogIDFor(t.Context(), provider.Track{ID: "555"})
	if err != nil || id != "555" {
		t.Fatalf("catalogIDFor(catalog) = %q, %v; want 555, nil", id, err)
	}
	if got := fake.resolveCalls(); got != 1 {
		t.Fatalf("resolve calls = %d, want 1 after a catalog-only track", got)
	}
}

// R1: Browserless keeps both IDs of a library track and never resolves the
// catalog ID it was handed.
func TestSetQueueTracksKeepsLibraryAndCatalogIDs(t *testing.T) {
	fake := &fakeCatalog{}
	p := &Player{sink: noopSink{}, provider: fake}
	lib := provider.Track{ID: "i.example", CatalogID: "1607993324", Title: "Library Song", Artist: "Artist"}
	if err := p.SetQueueTracks([]provider.Track{lib}); err != nil {
		t.Fatal(err)
	}
	p.mu.RLock()
	got := p.queue[0]
	p.mu.RUnlock()
	if got.ID != "i.example" || got.CatalogID != "1607993324" {
		t.Fatalf("queued track = ID %q, CatalogID %q; want both IDs", got.ID, got.CatalogID)
	}
	time.Sleep(20 * time.Millisecond)
	if n := fake.resolveCalls(); n != 0 {
		t.Fatalf("resolve calls = %d, want 0: the known catalog ID must be used directly", n)
	}
	st, _ := p.GetState()
	if st.Track == nil || st.Track.CatalogID != "1607993324" {
		t.Fatalf("state track = %+v, want the catalog ID kept", st.Track)
	}
}

// R1: a library ID with no catalog match is reported as unresolved and never
// fed to catalog playback.
func TestPlayTrackSkipsUnresolvedLibraryID(t *testing.T) {
	fake := &fakeCatalog{resolveErr: apple.ErrNoCatalogMatch}
	p := &Player{sink: noopSink{}, provider: fake, queue: []provider.Track{{ID: "i.nomatch", Title: "Lost"}}, idx: 0}
	sub := p.Subscribe()
	p.playTrack(p.queue[0])

	st := waitState(t, sub, func(st player.State) bool { return st.SkippedID == "i.nomatch" })
	if !strings.Contains(st.Error, "CONTENT_RESTRICTED") {
		t.Fatalf("state error = %q, want CONTENT_RESTRICTED", st.Error)
	}
	if got := fake.resolveCalls(); got != 1 {
		t.Fatalf("resolve calls = %d, want 1", got)
	}
	line := strings.Join(st.Logs, "\n")
	if !strings.Contains(line, "[play] id=i.nomatch catalog=- stage=resolve class=unresolved") {
		t.Fatalf("debug log = %q, want the unresolved stage and class", line)
	}
	if strings.Contains(line, "http") {
		t.Fatalf("the debug log leaked a URL: %q", line)
	}
}

// R1: a known catalog ID rejected by Apple is reported differently from an
// unresolved library ID, and the sanitized line names the IDs actually used.
func TestPlayTrackLogsRejectedKnownCatalogID(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"songList":[]}`))
	}))
	defer srv.Close()

	cfg := &config.Config{AppleDeveloperToken: "dev", AppleUserToken: "user"}
	lic := license.NewClientWithHTTPClient(cfg, &http.Client{Transport: rewriteTransport{target: srv.URL, rt: http.DefaultTransport}})
	streamer, err := NewStreamServer(nil, lic)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = streamer.Close() }()

	fake := &fakeCatalog{}
	p := &Player{
		sink:     noopSink{},
		provider: fake,
		streamer: streamer,
		queue:    []provider.Track{{ID: "i.example", CatalogID: "1607993324", Title: "Blocked"}},
		idx:      0,
	}
	sub := p.Subscribe()
	p.playTrack(p.queue[0])

	st := waitState(t, sub, func(st player.State) bool { return st.SkippedID != "" })
	if st.SkippedID != "i.example" {
		t.Fatalf("skipped ID = %q, want the library ID", st.SkippedID)
	}
	if got := fake.resolveCalls(); got != 0 {
		t.Fatalf("resolve calls = %d, want 0: the catalog ID was known", got)
	}
	line := strings.Join(st.Logs, "\n")
	if !strings.Contains(line, "[play] id=i.example catalog=1607993324 stage=prepare class=unavailable") {
		t.Fatalf("debug log = %q, want the rejected known catalog ID", line)
	}
	if strings.Contains(line, "http") {
		t.Fatalf("the debug log leaked a URL: %q", line)
	}
}

// R1: a prefetch failure is one safe line naming the IDs and the stage/class.
func TestPrefetchLogsSafeFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"songList":[]}`))
	}))
	defer srv.Close()

	cfg := &config.Config{AppleDeveloperToken: "dev", AppleUserToken: "user"}
	lic := license.NewClientWithHTTPClient(cfg, &http.Client{Transport: rewriteTransport{target: srv.URL, rt: http.DefaultTransport}})
	streamer, err := NewStreamServer(nil, lic)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = streamer.Close() }()

	p := &Player{
		sink:     noopSink{},
		provider: &fakeCatalog{},
		streamer: streamer,
		queue:    []provider.Track{{ID: "a", Title: "Now"}, {ID: "1607", Title: "Next"}},
		idx:      0,
	}
	p.state.Playing = true
	sub := p.Subscribe()
	p.scheduleNextPrefetch()

	st := waitState(t, sub, func(st player.State) bool { return len(st.Logs) > 0 })
	line := strings.Join(st.Logs, "\n")
	if !strings.Contains(line, "[prefetch] id=1607 catalog=1607 stage=prepare class=unavailable") {
		t.Fatalf("debug log = %q, want a safe prefetch failure line", line)
	}
	if strings.Contains(line, "http") {
		t.Fatalf("the debug log leaked a URL: %q", line)
	}
}

// R1: a resolver timeout is not a content restriction: the player reports the
// sanitized cause and leaves the track in place instead of skipping it.
func TestPlayTrackReportsResolverTimeout(t *testing.T) {
	fake := &fakeCatalog{resolveErr: context.DeadlineExceeded}
	p := &Player{sink: noopSink{}, provider: fake, queue: []provider.Track{{ID: "i.slow", Title: "Slow"}}, idx: 0}
	sub := p.Subscribe()
	p.playTrack(p.queue[0])

	st := waitState(t, sub, func(st player.State) bool { return len(st.Logs) > 0 })
	if st.SkippedID != "" {
		t.Fatalf("SkippedID = %q, want none for a resolver timeout", st.SkippedID)
	}
	if strings.Contains(st.Error, "CONTENT_RESTRICTED") {
		t.Fatalf("state error = %q, want no restriction", st.Error)
	}
	if st.Error != "playback failed: resolve timeout" {
		t.Fatalf("state error = %q, want the sanitized resolver cause", st.Error)
	}
	line := strings.Join(st.Logs, "\n")
	if !strings.Contains(line, "[play] id=i.slow catalog=- stage=resolve class=timeout") {
		t.Fatalf("debug log = %q, want the resolver timeout class", line)
	}
}

// R1: an Apple API status is reported as a status, not as a missing catalog copy.
func TestPlayTrackReportsResolverAPIStatus(t *testing.T) {
	fake := &fakeCatalog{resolveErr: &apple.APIError{Status: http.StatusUnauthorized, Message: "apple music api 401 Unauthorized"}}
	p := &Player{sink: noopSink{}, provider: fake, queue: []provider.Track{{ID: "i.auth", Title: "Auth"}}, idx: 0}
	sub := p.Subscribe()
	p.playTrack(p.queue[0])

	st := waitState(t, sub, func(st player.State) bool { return len(st.Logs) > 0 })
	if st.SkippedID != "" || strings.Contains(st.Error, "CONTENT_RESTRICTED") {
		t.Fatalf("state = %q / skipped %q, want an auth failure, not a restriction", st.Error, st.SkippedID)
	}
	if st.Error != "playback failed: resolve status 401" {
		t.Fatalf("state error = %q, want the sanitized API status", st.Error)
	}
	line := strings.Join(st.Logs, "\n")
	if !strings.Contains(line, "[play] id=i.auth catalog=- stage=resolve class=status 401") {
		t.Fatalf("debug log = %q, want the API status class", line)
	}
}

// R1: a generic prepare failure is sanitized before it reaches the state that
// the host logs and shows.
func TestPrepareFailureIsSanitized(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("SECRET http://internal.example/token"))
	}))
	defer srv.Close()

	cfg := &config.Config{AppleDeveloperToken: "dev", AppleUserToken: "user"}
	lic := license.NewClientWithHTTPClient(cfg, &http.Client{Transport: rewriteTransport{target: srv.URL, rt: http.DefaultTransport}})
	streamer, err := NewStreamServer(nil, lic)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = streamer.Close() }()

	p := &Player{sink: noopSink{}, provider: &fakeCatalog{}, streamer: streamer, queue: []provider.Track{{ID: "1607", Title: "Song"}}, idx: 0}
	sub := p.Subscribe()
	p.playTrack(p.queue[0])

	st := waitState(t, sub, func(st player.State) bool { return len(st.Logs) > 0 })
	if st.Error != "playback failed: prepare error" {
		t.Fatalf("state error = %q, want a sanitized prepare failure", st.Error)
	}
	if strings.Contains(st.Error, "SECRET") || strings.Contains(st.Error, "http") {
		t.Fatalf("state error leaked the raw failure: %q", st.Error)
	}
	line := strings.Join(st.Logs, "\n")
	if !strings.Contains(line, "[play] id=1607 catalog=1607 stage=prepare class=error") {
		t.Fatalf("debug log = %q, want the sanitized prepare class", line)
	}
	if strings.Contains(line, "SECRET") || strings.Contains(line, "http") {
		t.Fatalf("the debug log leaked the raw failure: %q", line)
	}
}

type delayedNoMatch struct {
	at, release chan struct{}
	once        sync.Once
}

func (*delayedNoMatch) Error() string { return "no match" }

func (d *delayedNoMatch) Unwrap() error {
	d.once.Do(func() { close(d.at); <-d.release })
	return apple.ErrNoCatalogMatch
}

func TestLateResolveDoesNotSkipReplacement(t *testing.T) {
	e := &delayedNoMatch{at: make(chan struct{}), release: make(chan struct{})}
	p := &Player{sink: noopSink{}, provider: &fakeCatalog{resolveErr: e}, streamer: &StreamServer{}}
	p.prepare = func(_ context.Context, id string, _ bool) (string, time.Duration, error) {
		return "http://127.0.0.1:8080/stream/" + id + "/file.aac", time.Minute, nil
	}
	defer p.bcast.Close()
	sub := p.Subscribe()
	if err := p.SetQueueTracks([]provider.Track{{ID: "i.old", Title: "old"}}); err != nil {
		t.Fatal(err)
	}
	<-e.at
	if err := p.SetQueueTracks([]provider.Track{{ID: "1", Title: "chosen"}, {ID: "2", Title: "following"}}); err != nil {
		t.Fatal(err)
	}
	waitState(t, sub, func(s player.State) bool { return s.Playing && s.Track != nil && s.Track.ID == "1" })
	close(e.release)
	p.jobs.Wait()
	for {
		select {
		case s := <-sub:
			if s.SkippedID != "" {
				id := ""
				if s.Track != nil {
					id = s.Track.ID
				}
				t.Fatalf("late skip=%q attributed to track=%q playing=%t; index=%d, want no skip on the replacement", s.SkippedID, id, s.Playing, p.QueueIndex())
			}
		case <-time.After(300 * time.Millisecond):
			if got := p.QueueIndex(); got != 0 {
				t.Fatalf("index=%d, want 0: the replacement queue must not advance", got)
			}
			return
		}
	}
}

// R1: the player leaves the skip to the host, which owns Next for every engine.
func TestSkipUnavailableLeavesAdvanceToHost(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"songList":[]}`))
	}))
	defer srv.Close()

	cfg := &config.Config{AppleDeveloperToken: "dev", AppleUserToken: "user"}
	lic := license.NewClientWithHTTPClient(cfg, &http.Client{Transport: rewriteTransport{target: srv.URL, rt: http.DefaultTransport}})
	streamer, err := NewStreamServer(nil, lic)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = streamer.Close() }()

	p := &Player{
		sink:     noopSink{},
		provider: &fakeCatalog{},
		streamer: streamer,
		queue: []provider.Track{
			{ID: "i.one", CatalogID: "1", Title: "One"},
			{ID: "i.two", CatalogID: "2", Title: "Two"},
		},
		idx: 0,
	}
	sub := p.Subscribe()
	p.playTrack(p.queue[0])
	skip := waitState(t, sub, func(st player.State) bool { return st.SkippedID == "i.one" })

	time.Sleep(100 * time.Millisecond)
	if got := p.QueueIndex(); got != 0 {
		t.Fatalf("queue index = %d, want 0: the player must not advance the skip itself", got)
	}
	if skip.AdvanceOnSkip == nil {
		t.Fatal("missing host advance")
	}
	if err := p.SetQueueTracks([]provider.Track{{ID: "3"}, {ID: "4"}}); err != nil {
		t.Fatal(err)
	}
	if err := skip.AdvanceOnSkip(); err != nil {
		t.Fatal(err)
	}
	if got := p.QueueIndex(); got != 0 {
		t.Fatalf("buffered skip advanced replacement queue to %d", got)
	}
	current := waitState(t, sub, func(st player.State) bool { return st.SkippedID == "3" })
	if err := current.AdvanceOnSkip(); err != nil {
		t.Fatal(err)
	}
	waitState(t, sub, func(st player.State) bool { return st.SkippedID == "4" })
}

// R1/R2: debug IDs keep Apple identifiers readable and hash anything that may
// carry a path, a URL or free text.
func TestLogIDIsSafe(t *testing.T) {
	for _, id := range []string{"1607993324", "i.example", "l.abc123", "p.XY"} {
		if got := player.LogID(id); got != id {
			t.Errorf("LogID(%q) = %q, want it unchanged", id, got)
		}
	}
	for _, id := range []string{"/home/u/My Music/a.flac", "https://cdn.example/x.jpg?sig=SECRET", "line\nbreak", "local:/tmp/a b.mp3"} {
		got := player.LogID(id)
		if !strings.HasPrefix(got, "h:") {
			t.Errorf("LogID(%q) = %q, want an opaque hash", id, got)
		}
		for _, leak := range []string{"/", "SECRET", "\n", " ", "local:"} {
			if strings.Contains(got, leak) {
				t.Errorf("LogID(%q) = %q leaks %q", id, got, leak)
			}
		}
	}
	line := trackEvent("play", provider.Track{ID: "/home/u/a.flac"}, "https://cdn/x?sig=SECRET", "prepare", "error")
	if strings.Contains(line, "/home") || strings.Contains(line, "SECRET") || strings.Contains(line, "https") {
		t.Fatalf("trackEvent = %q, want both IDs hashed", line)
	}
}
