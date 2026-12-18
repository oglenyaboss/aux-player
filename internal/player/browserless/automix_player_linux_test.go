//go:build linux && cgo

package browserless

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/oglenyaboss/aux-player/internal/automix"
	"github.com/oglenyaboss/aux-player/internal/config"
	"github.com/oglenyaboss/aux-player/internal/player"
	"github.com/oglenyaboss/aux-player/internal/provider"
)

const (
	playerCutAU    = 135
	playerResidual = 67
	playerResume   = 3072
)

type playerGET struct {
	id, role string
	marker   string
	data     []byte
}

type captureResponse struct {
	http.ResponseWriter
	body bytes.Buffer
}

func (w *captureResponse) Flush() { w.ResponseWriter.(http.Flusher).Flush() }
func (w *captureResponse) Write(b []byte) (int, error) {
	n, err := w.ResponseWriter.Write(b)
	w.body.Write(b[:n])
	return n, err
}

type observedSink struct {
	linuxSink
	starts            chan string
	positions         chan time.Duration
	opens, exactOpens atomic.Int32
	marks             chan mixBoundary
	stage             func(AutomixCommit) bool
	beforeBoundary    func(mixBoundary)
	beforeStart       func(string)
	afterEOS          func()
}

func (s *observedSink) OnEOS(fn func()) {
	s.linuxSink.OnEOS(func() {
		fn()
		if s.afterEOS != nil {
			s.afterEOS()
		}
	})
}

func (s *observedSink) OnStreamStart(fn func(string)) {
	s.linuxSink.OnStreamStart(func(uri string) {
		if s.beforeStart != nil {
			s.beforeStart(uri)
		}
		fn(uri)
		s.starts <- streamIDFromURL(uri)
	})
}

func (s *observedSink) PlayURI(uri string) {
	s.opens.Add(1)
	s.linuxSink.PlayURI(uri)
	s.starts <- streamIDFromURL(uri)
}
func (s *observedSink) PlayAutoMixA(uri string, gen uint64) bool {
	s.exactOpens.Add(1)
	return s.linuxSink.PlayAutoMixA(uri, gen)
}

func (s *observedSink) Position() time.Duration {
	pos := s.linuxSink.Position()
	select {
	case s.positions <- pos:
	default:
	}
	return pos
}

func (s *observedSink) stageMix(c AutomixCommit) bool {
	if s.stage != nil {
		return s.stage(c)
	}
	return s.linuxSink.stageMix(c)
}
func (s *observedSink) onMixBoundary(fn func(mixBoundary)) {
	s.linuxSink.onMixBoundary(func(e mixBoundary) {
		if s.beforeBoundary != nil {
			s.beforeBoundary(e)
		}
		fn(e)
		s.marks <- e
	})
}

type mixFixture struct {
	sources          map[string]*automixWindowFixture
	sink             *observedSink
	p                *Player
	a, b, c          *automixWindowFixture
	tracks           []provider.Track
	gets             chan playerGET
	states           <-chan player.State
	requests         chan automix.Req
	probes, aacOpens atomic.Int32
	render           func(context.Context, automix.Req) (automix.TransitionResult, error)
	probe            func(context.Context) automix.Availability
	prepare          func(context.Context, string) error
	beforeGET        func(*http.Request)
	bridge           []byte
}

var nullAudioOnce sync.Once

func nullAudioEnv() {
	nullAudioOnce.Do(func() { _ = os.Setenv("AUX_NULL_AUDIO", "1") })
}

func newMixFixture(t *testing.T, rate int) *mixFixture {
	t.Helper()
	t.Setenv("AUX_NULL_AUDIO", "1")
	return newNullMixFixture(t, rate)
}

func newNullMixFixture(t *testing.T, rate int) *mixFixture {
	t.Helper()
	nullAudioEnv()
	f := newConfiguredMixFixture(t, rate, false, []int{50, 55, 59}, []int{33, 47})
	f.bridge = automixFixturePCM(rate/3, rate, 550)
	path := filepath.Join(t.TempDir(), "bridge.wav")
	if err := os.WriteFile(path, automixWAV(f.bridge, rate), 0600); err != nil {
		t.Fatal(err)
	}
	f.render = func(_ context.Context, req automix.Req) (automix.TransitionResult, error) {
		return automix.TransitionResult{SampleRate: rate, AStartSample: playerCutAU*1024 - 2112 + playerResidual, AEndSample: req.A.TotalSamples, BResumeSample: playerResume, Recipe: "echo_out_djm", BridgePath: path, BridgeFrames: len(f.bridge) / 4}, nil
	}
	return f
}

func newConfiguredMixFixture(t *testing.T, rate int, enabled bool, groupsA, groupsB []int) *mixFixture {
	t.Helper()
	nullAudioEnv()
	a := newAutomixWindowFixture(t, rate, groupsA)
	b := newAutomixToneFixture(t, a.server, rate, groupsB, 770)
	c := newAutomixToneFixture(t, a.server, rate, []int{45}, 900)
	sink, err := newAudioSink()
	if err != nil {
		t.Fatal(err)
	}
	observed := &observedSink{linuxSink: sink.(linuxSink), starts: make(chan string, 32), positions: make(chan time.Duration, 128), marks: make(chan mixBoundary, 12)}
	f := &mixFixture{sink: observed, a: a, b: b, c: c, gets: make(chan playerGET, 50), requests: make(chan automix.Req, 12)}
	byID := map[string]*automixWindowFixture{"A": a, "B": b, "C": c}
	f.sources = byID
	p := &Player{cfg: &config.Config{AutoMix: enabled, AutoMixCacheDir: t.TempDir()}, streamer: a.server, sink: observed, doneCh: make(chan struct{}), state: player.State{Volume: 1, Bitrate: 256}}
	f.p = p
	for _, id := range []string{"A", "B", "C"} {
		f.tracks = append(f.tracks, provider.Track{ID: id, CatalogID: id, Title: id, Duration: byID[id].duration + time.Second})
	}
	p.prepare = func(ctx context.Context, id string, _ bool) (string, time.Duration, error) {
		if f.prepare != nil {
			if err := f.prepare(ctx, id); err != nil {
				return "", 0, err
			}
		}
		s, ok := byID[id]
		if !ok {
			return "", 0, errors.New("unknown fixture source")
		}
		return s.url, s.duration, nil
	}
	p.startPlayback(mixEngine{
		preflight: func(ctx context.Context) automix.Availability {
			f.probes.Add(1)
			if f.probe != nil {
				return f.probe(ctx)
			}
			return automix.Availability{Available: true}
		},
		render: func(ctx context.Context, r automix.Req) (automix.TransitionResult, error) {
			f.requests <- r
			return f.render(ctx, r)
		},
	})
	f.states = p.Subscribe()
	t.Cleanup(func() { _ = p.Close() })
	return f
}

func (f *mixFixture) captureGET(w http.ResponseWriter, r *http.Request) {
	if strings.HasSuffix(r.PathValue("file"), ".aac") {
		f.aacOpens.Add(1)
	}
	if f.beforeGET != nil {
		f.beforeGET(r)
	}
	marker := r.URL.Query().Get("automix_a")
	role := "whole"
	switch {
	case strings.HasSuffix(r.PathValue("file"), ".wav"):
		role = "bridge"
	case r.URL.Query().Has("automix_r"):
		role = "remainder"
	case marker != "" && r.PathValue("id") == f.a.streamID:
		role = "prefix"
	case r.URL.Query().Has("start_seg"):
		role = "seek:" + r.URL.Query().Get("start_seg")
	}
	rec := &captureResponse{ResponseWriter: w}
	f.a.server.handleStream(rec, r)
	f.gets <- playerGET{r.PathValue("id"), role, marker, rec.body.Bytes()}
}

func (f *mixFixture) play(t *testing.T, on bool) {
	t.Helper()
	if on {
		if !f.p.AutoMixSupported() {
			t.Fatal("clocked Gst AutoMix sink unavailable before first opt-in")
		}
		f.p.SetAutoMixEnabled(true)
	}
	f.playQueue(t)
}

func (f *mixFixture) playQueue(t *testing.T) {
	t.Helper()
	mux := f.a.server.server.Handler.(*http.ServeMux)
	mux.HandleFunc("GET /stream/{id}/{file}", f.captureGET)
	if err := f.p.SetQueueTracks(f.tracks); err != nil {
		t.Fatal(err)
	}
}

func (f *mixFixture) waitGET(t *testing.T, role, id string) []byte {
	t.Helper()
	g := awaitCommit(t, f.gets)
	if g.role != role || id != "" && g.id != id {
		t.Fatalf("GET %s %s, want %s %s", g.role, g.id, role, id)
	}
	return g.data
}

func (f *mixFixture) waitTrack(t *testing.T, id string) player.State {
	t.Helper()
	deadline := time.After(7 * time.Second)
	for {
		select {
		case s := <-f.states:
			if s.Error != "" {
				t.Fatal(s.Error)
			}
			if s.Playing && !s.Loading && s.Track != nil && s.Track.ID == id {
				return s
			}
		case <-deadline:
			t.Fatalf("no playing %s", id)
		}
	}
}

func (f *mixFixture) history() []string {
	f.p.mu.RLock()
	defer f.p.mu.RUnlock()
	return slices.Clone(f.p.mix.history)
}

func TestAutoMixPlayerScheduler(t *testing.T) {
	for _, rate := range []int{44100, 48000} {
		t.Run(fmt.Sprint(rate), func(t *testing.T) {
			f := newMixFixture(t, rate)
			holdB, releaseB := commitBarrier(t)
			f.sink.beforeBoundary = func(m mixBoundary) {
				if m.phase == mixB {
					<-holdB
				}
			}
			f.play(t, true)
			r := awaitCommit(t, f.requests)
			if r.A.CatalogID != "A" || r.B.CatalogID != "B" || len(r.History) != 0 || r.A.TotalSamples != f.a.totalSamples || r.B.TotalSamples != f.b.totalSamples || r.CacheDir != f.p.cfg.AutoMixCacheDir {
				t.Fatal("wrong pair/window/cache passed to engine")
			}
			if !bytes.Equal(f.waitGET(t, "prefix", f.a.streamID), f.a.fullADTS[:f.a.fullFrames[playerCutAU].start]) {
				t.Fatal("wrong prefix served by player")
			}
			prefixFrames := int64(playerCutAU*1024 - 2112)
			residual := f.a.pcmRange(t, prefixFrames, prefixFrames+playerResidual)
			if !bytes.Equal(f.waitGET(t, "bridge", ""), automixWAV(append(bytes.Clone(residual), f.bridge...), rate)) {
				t.Fatal("bridge missing exact residual")
			}
			if !bytes.Equal(f.waitGET(t, "remainder", f.b.streamID), f.b.fullADTS[f.b.fullFrames[1].start:]) {
				t.Fatal("wrong B preroll")
			}
			if s, _ := f.p.GetState(); s.AutoMixing || s.Track.ID != "A" || len(f.history()) != 0 || f.p.QueueIndex() != 0 {
				t.Fatal("GET advanced player state before presentation")
			}
			for i, want := range []int64{prefixFrames, playerResume} {
				m := awaitCommit(t, f.sink.marks)
				frames := prefixFrames + int64(i*(playerResidual+len(f.bridge)/4))
				if m.phase != []mixPhase{mixBridge, mixB}[i] || m.source != want || m.running != samplesDuration(frames, rate) {
					t.Fatalf("real sink boundary: %+v, want source %d at frame %d", m, want, frames)
				}
				t.Logf("phase %d: running %v; Gst position %v", m.phase, m.running, f.sink.Position())
				if i == 0 {
					bridge := waitState(t, f.states, func(s player.State) bool { return s.AutoMixing })
					if bridge.Track == nil || bridge.Track.ID != "A" || !bridge.Playing {
						t.Fatalf("wrong presented bridge state: %+v", bridge)
					}
					releaseB()
				}
			}
			s := f.waitTrack(t, "B")
			if s.AutoMixing {
				t.Fatal("B started with the bridge still active")
			}
			if s.Position != time.Duration(playerResume)*time.Second/time.Duration(rate) || s.Track.Duration != time.Duration(f.b.totalSamples)*time.Second/time.Duration(rate) || f.p.QueueIndex() != 1 || !slices.Equal(f.history(), []string{"echo_out_djm"}) {
				t.Fatalf("wrong audible B state: pos %s duration %s index %d history %v", s.Position, s.Track.Duration, f.p.QueueIndex(), f.history())
			}
			time.Sleep(420 * time.Millisecond)
			elapsed, _ := f.p.GetState()
			if elapsed.Track.ID != "B" || elapsed.Position < s.Position+120*time.Millisecond || elapsed.Position > s.Position+600*time.Millisecond {
				t.Fatalf("source clock drift: at B %v -> %v (sink %v)", s.Position, elapsed.Position, f.sink.Position())
			}
			f.waitTrack(t, "C")
			if f.p.QueueIndex() != 2 {
				t.Fatal("ordinary C did not follow B")
			}
		})
	}
}

func TestAutoMixPlayerOrdinary(t *testing.T) {
	f := newMixFixture(t, 44100)
	f.play(t, false)
	if !bytes.Equal(f.waitGET(t, "whole", f.a.streamID), f.a.fullADTS) || !bytes.Equal(f.waitGET(t, "whole", f.b.streamID), f.b.fullADTS) {
		t.Fatal("off changed ordinary A/B")
	}
	f.waitTrack(t, "B")
	if !bytes.Equal(f.waitGET(t, "whole", f.c.streamID), f.c.fullADTS) {
		t.Fatal("off changed ordinary C")
	}
	f.waitTrack(t, "C")
	if f.probes.Load() != 0 || len(f.requests) != 0 || f.sink.exactOpens.Load() != 0 || len(f.sink.marks) != 0 {
		t.Fatal("off started worker")
	}
}
