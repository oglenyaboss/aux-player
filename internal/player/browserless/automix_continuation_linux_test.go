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
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/oglenyaboss/aux-player/internal/automix"
	"github.com/oglenyaboss/aux-player/internal/player"
	"github.com/oglenyaboss/aux-player/internal/provider"
)

func TestAutoMixPlayerContinuation(t *testing.T) {
	for _, rate := range []int{44100, 48000} {
		t.Run(fmt.Sprint(rate), func(t *testing.T) { runPlayerContinuation(t, rate, false) })
	}
}

func TestAutoMixPlayerMissThenMix(t *testing.T) { runPlayerContinuation(t, 48000, true) }

func runPlayerContinuation(t *testing.T, rate int, miss bool) {
	t.Helper()
	f := newMixFixture(t, rate)
	ids := []string{"A", "B", "C", "D", "E"}
	if miss {
		ids = ids[:3]
	}
	f.tracks = nil
	for i, id := range ids {
		if i != 0 {
			f.sources[id] = newAutomixToneFixture(t, f.a.server, rate, []int{50, 55, 59}, float64(330+i*110))
		}
		f.tracks = append(f.tracks, provider.Track{ID: id, CatalogID: id, Title: id, Duration: f.sources[id].duration + time.Second})
	}
	recipes := []string{"echo_out_djm", "vinyl_brake_platter", "hpf_svf_wash", "airgap_drop"}
	baseRender := f.render
	f.render = func(ctx context.Context, req automix.Req) (automix.TransitionResult, error) {
		i := slices.Index(ids, req.A.CatalogID)
		r, err := baseRender(ctx, req)
		r.Recipe = recipes[i]
		r.BResumeSample += int64(i * 1237)
		r.AStartSample += int64(i * 1024)
		if miss && i == 0 {
			<-ctx.Done()
			return automix.TransitionResult{}, ctx.Err()
		}
		return r, err
	}
	f.play(t, true)
	f.waitTrack(t, "A")
	var history []string
	var clock, origin int64
	var prevID uint64
	for i, id := range ids {
		a := f.sources[id]
		if f.p.QueueIndex() != i {
			t.Fatalf("track %s index %d, want %d", id, f.p.QueueIndex(), i)
		}
		if i+1 < len(ids) {
			r := awaitCommit(t, f.requests)
			if r.A.CatalogID != id || r.B.CatalogID != ids[i+1] || !slices.Equal(r.History, history) {
				t.Fatalf("request %s→%s history %v; want %s→%s history %v", r.A.CatalogID, r.B.CatalogID, r.History, id, ids[i+1], history)
			}
		}
		get := awaitCommit(t, f.gets)
		key, _, _ := strings.Cut(get.marker, "-")
		inputID, err := strconv.ParseUint(key, 10, 64)
		if err != nil || inputID <= prevID || get.id != a.streamID {
			t.Fatalf("track %s: wrong foreground input (generation %d, previous %d, role %s)", id, inputID, prevID, get.role)
		}
		prevID = inputID
		first := max(0, (origin+2112)/1024-4)
		cut := playerCutAU + i
		end := len(a.fullADTS)
		mixed := i+1 < len(ids) && (!miss || i != 0)
		if mixed {
			end = a.fullFrames[cut].start
		}
		if !bytes.Equal(get.data, a.fullADTS[a.fullFrames[first].start:end]) {
			t.Fatalf("%s: wrong AAC interval, %d bytes (first AU %d, cut=%t)", id, len(get.data), first, mixed)
		}
		if i == len(ids)-1 {
			break
		}
		if mixed {
			prefix := int64(cut*1024 - 2112)
			wav := automixWAV(append(bytes.Clone(a.pcmRange(t, prefix, prefix+playerResidual)), f.bridge...), rate)
			if !bytes.Equal(f.waitGET(t, "bridge", ""), wav) {
				t.Fatalf("%s: wrong bridge PCM", id)
			}
			clock += prefix - origin
			bridge := awaitCommit(t, f.sink.marks)
			if want := (mixBoundary{inputID, mixBridge, prefix, samplesDuration(clock, rate)}); bridge != want {
				t.Fatalf("%s bridge %+v, want %+v", id, bridge, want)
			}
			history = append([]string{recipes[i]}, history...)
			s, _ := f.p.GetState()
			if s.Track.ID != id || s.Position < samplesDuration(prefix, rate) || s.Position > samplesDuration(prefix+playerResidual+int64(len(f.bridge)/4), rate) {
				t.Fatalf("%s bridge: wrong logical source %s at %v", id, s.Track.ID, s.Position)
			}
			t.Logf("%s→%s: generation %d, bridge source %d at %v, history %v", id, ids[i+1], inputID, bridge.source, bridge.running, history)
			if f.p.QueueIndex() != i || !slices.Equal(f.history(), history) {
				t.Fatalf("%s bridge: index %d, played %v", id, f.p.QueueIndex(), f.history())
			}
			clock += int64(playerResidual + len(f.bridge)/4)
			origin = int64(playerResume + i*1237)
			b := awaitCommit(t, f.sink.marks)
			if want := (mixBoundary{inputID, mixB, origin, samplesDuration(clock, rate)}); b != want {
				t.Fatalf("%s child %+v, want %+v", id, b, want)
			}
		} else {
			clock += a.totalSamples
			if got := awaitCommit(t, f.sink.starts); got != f.sources[ids[i+1]].streamID || len(f.sink.marks) != 0 || len(f.history()) != 0 {
				t.Fatalf("miss: wrong ordinary start, phases, or history %v", f.history())
			}
		}
		s := f.waitTrack(t, ids[i+1])
		if s.Position != samplesDuration(origin, rate) || s.Track.Duration != samplesDuration(f.sources[ids[i+1]].totalSamples, rate) {
			t.Fatalf("%s at boundary: position %v, duration %v", s.Track.ID, s.Position, s.Track.Duration)
		}
	}
	deadline := time.After(5 * time.Second)
	var end player.State
	for end.Track == nil || end.Track.ID != ids[len(ids)-1] || end.Playing {
		select {
		case end = <-f.states:
			if end.Error != "" {
				t.Fatal(end.Error)
			}
		case <-deadline:
			t.Fatal("last input did not reach natural EOS")
		}
	}
	if len(f.gets)+len(f.sink.marks)+len(f.requests)+len(f.sink.starts) != 0 || int(f.aacOpens.Load()) != len(ids) || f.sink.exactOpens.Load() != 1 || f.sink.opens.Load() != 0 || !slices.Equal(f.history(), history) {
		t.Fatalf("extra input, callback or open: %d AAC GETs, transport opens %d/%d, history %v", f.aacOpens.Load(), f.sink.exactOpens.Load(), f.sink.opens.Load(), f.history())
	}
	t.Logf("one transport, %d marked AAC inputs, played %v", len(ids), history)
}

func TestAutoMixPlayerDisableAtChildDispatch(t *testing.T) {
	for _, tail := range []bool{false, true} {
		t.Run(fmt.Sprintf("tail=%t", tail), func(t *testing.T) {
			f := newMixFixture(t, 48000)
			entered := make(chan struct{})
			hold, release := commitBarrier(t)
			f.beforeGET = func(r *http.Request) {
				if r.PathValue("id") == f.b.streamID && r.URL.Query().Has("automix_a") {
					close(entered)
					select {
					case <-hold:
					case <-r.Context().Done():
					}
				}
			}
			if !tail {
				f.render = func(context.Context, automix.Req) (automix.TransitionResult, error) {
					return automix.TransitionResult{}, errors.New("fixture miss")
				}
			}
			f.play(t, true)
			awaitCommit(t, entered)
			f.p.SetAutoMixEnabled(false)
			_ = f.p.RemoveFromQueue(1)
			f.p.streamer.mu.Lock()
			delete(f.p.streamer.streams, f.b.streamID)
			f.p.streamer.mu.Unlock()
			release()
			wantA, wantB := f.a.fullADTS, f.b.fullADTS
			var origin int64
			if tail {
				wantA = wantA[:f.a.fullFrames[playerCutAU].start]
				wantB = wantB[f.b.fullFrames[1].start:]
				origin = playerResume
			}
			if !bytes.Equal(f.waitGET(t, "prefix", f.a.streamID), wantA) {
				t.Fatal("disable recalled dispatched A decision")
			}
			if tail {
				f.waitGET(t, "bridge", "")
			}
			b := awaitCommit(t, f.gets)
			if b.marker == "" || b.id != f.b.streamID || !bytes.Equal(b.data, wantB) {
				t.Fatal("taken child lost its marked whole/suffix access before GET")
			}
			s := f.waitTrack(t, "B")
			if s.Position != samplesDuration(origin, 48000) || f.p.QueueIndex() != 0 {
				t.Fatalf("taken, removed B: pos %v, index %d", s.Position, f.p.QueueIndex())
			}
			f.waitTrack(t, "C")
			var played []string
			if tail {
				played = []string{"echo_out_djm"}
			}
			if len(f.requests) != 1 || !slices.Equal(f.history(), played) {
				t.Fatalf("unexpected render/history after disable: %v", f.history())
			}
		})
	}
}

func TestAutoMixPlayerManualNextAfterWholeTaken(t *testing.T) {
	if isolatedTransport(t) {
		return
	}
	f := newMixFixture(t, 48000)
	f.render = func(context.Context, automix.Req) (automix.TransitionResult, error) {
		return automix.TransitionResult{}, errors.New("fixture miss")
	}
	entered := make(chan struct{})
	hold, release := commitBarrier(t)
	f.sink.beforeStart = func(uri string) {
		if strings.Contains(uri, "automix_a=") && streamIDFromURL(uri) == f.b.streamID {
			close(entered)
			<-hold
		}
	}
	f.play(t, true)
	awaitCommit(t, entered)
	if s, _ := f.p.GetState(); s.Track.ID != "A" || f.p.QueueIndex() != 0 {
		t.Fatal("prefetch relabeled A before its notification")
	}
	f.p.SetAutoMixEnabled(false)
	if err := f.p.Next(); err != nil {
		t.Fatal(err)
	}
	release()
	f.waitGET(t, "prefix", f.a.streamID)
	for _, marked := range []bool{true, false} {
		b := awaitCommit(t, f.gets)
		if b.id != f.b.streamID || (b.marker != "") != marked || !bytes.Equal(b.data, f.b.fullADTS) {
			t.Fatal("manual Next did not replace taken B with the untouched full source")
		}
	}
	for range 2 {
		if awaitCommit(t, f.sink.starts) != f.b.streamID {
			t.Fatal("unexpected source start after manual Next")
		}
	}
	s, _ := f.p.GetState()
	if s.Track.ID != "B" || s.Track.Duration != f.tracks[1].Duration || f.p.QueueIndex() != 1 || len(f.history()) != 0 || len(f.sink.marks) != 0 {
		t.Fatal("stale registered start changed the manual transport")
	}
}

func TestAutoMixPlayerAppendWhileRemovedChildPlays(t *testing.T) {
	f := newMixFixture(t, 48000)
	f.play(t, true)
	f.waitGET(t, "prefix", f.a.streamID)
	_ = f.p.ClearQueue()
	f.waitTrack(t, "B")
	_ = f.p.AppendQueueTracks(f.tracks[2:])
	if s, _ := f.p.GetState(); s.Track.ID != "B" || !s.Playing || f.p.QueueIndex() != -1 {
		t.Fatal("append replaced the already playing child of a cleared queue")
	}
	f.waitTrack(t, "C")
	if f.p.QueueIndex() != 0 || f.sink.exactOpens.Load() != 1 || !slices.Equal(f.history(), []string{"echo_out_djm"}) {
		t.Fatal("appended track did not follow the selected B")
	}
}

func TestAutoMixPlayerGatePressure(t *testing.T) {
	for _, occupied := range []int{2, 3} {
		t.Run(fmt.Sprint(occupied), func(t *testing.T) {
			f := newMixFixture(t, 48000)
			f.tracks = f.tracks[:2]
			for i := range occupied {
				g, err := f.a.server.ArmAutomix(f.c.streamID, uint64(41+i), f.c.duration, Remainder{}, pausedClock, func(AutomixCommit) bool { return false })
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(g.Release)
			}
			f.play(t, true)
			if !bytes.Equal(f.waitGET(t, "prefix", f.a.streamID), f.a.fullADTS) {
				t.Fatal("shortened A without capacity for its child")
			}
			b := awaitCommit(t, f.gets)
			if b.id != f.b.streamID || (b.marker != "") != (occupied == 2) || !bytes.Equal(b.data, f.b.fullADTS) {
				t.Fatal("gate exhaustion lost the ordinary successor")
			}
			f.waitTrack(t, "B")
			if len(f.history())+len(f.sink.marks) != 0 || len(f.requests) != 3-occupied {
				t.Fatal("exhausted admission mixed or rendered an unregistered pair")
			}
		})
	}
}

func TestAutoMixPlayerPlayedHistory(t *testing.T) {
	f := newMixFixture(t, 44100)
	previous := []string{"older-1", "older-2", "older-3", "older-4", "older-5"}
	f.p.mu.Lock()
	f.p.mix.history = slices.Clone(previous)
	f.p.mu.Unlock()
	f.play(t, true)
	if r := awaitCommit(t, f.requests); !slices.Equal(r.History, previous) {
		t.Fatal("first request lost history")
	}
	bridge := awaitCommit(t, f.sink.marks)
	f.p.handleMixBoundary(bridge)
	if s, _ := f.p.GetState(); s.Track.ID != "A" || f.p.QueueIndex() != 0 {
		t.Fatal("bridge changed logical source")
	}
	b := awaitCommit(t, f.sink.marks)
	f.p.handleMixBoundary(b)
	want := append([]string{"echo_out_djm"}, previous[:4]...)
	if !slices.Equal(f.history(), want) || f.p.QueueIndex() != 1 {
		t.Fatal("duplicate boundary or incorrect five-entry history")
	}
	_ = f.p.PlayQueueIndex(0)
	bridge2 := awaitCommit(t, f.sink.marks)
	f.p.handleMixBoundary(bridge2)
	b2 := awaitCommit(t, f.sink.marks)
	f.p.handleMixBoundary(b2)
	wantReplay := append([]string{"echo_out_djm"}, want[:4]...)
	if !slices.Equal(f.history(), wantReplay) || len(f.requests) != 0 {
		t.Fatalf("same pair did not replay from cache: history %v requests=%d", f.history(), len(f.requests))
	}
}

func TestAutoMixPlayerLateNotificationClock(t *testing.T) {
	f := newMixFixture(t, 44100)
	enter := make(chan struct{})
	hold, release := commitBarrier(t)
	f.sink.beforeBoundary = func(e mixBoundary) {
		if e.phase == mixB {
			close(enter)
			<-hold
		}
	}
	f.play(t, true)
	awaitCommit(t, enter)
	time.Sleep(430 * time.Millisecond)
	if s, _ := f.p.GetState(); s.Track.ID != "A" || len(f.history()) != 1 {
		t.Fatal("unannounced B advanced cursor")
	}
	release()
	f.waitTrack(t, "B")
	time.Sleep(270 * time.Millisecond)
	s, _ := f.p.GetState()
	elapsed := s.Position - samplesDuration(playerResume, 44100)
	if elapsed < 430*time.Millisecond || elapsed > 900*time.Millisecond {
		t.Fatalf("B elapsed since sink origin = %v; bus delivery was held 430ms", elapsed)
	}
}

func TestAutoMixPlayerPausedLateAppend(t *testing.T) {
	f := newMixFixture(t, 44100)
	next := f.tracks[1:]
	f.tracks = f.tracks[:1]
	f.play(t, true)
	f.waitTrack(t, "A")
	_ = f.p.Pause()
	_ = f.p.AppendQueueTracks(next)
	_ = f.p.Play()
	f.waitTrack(t, "B")
	if len(f.requests) != 1 || len(f.history()) != 1 {
		t.Fatal("append to paused single-track A missed its pair")
	}
}

func TestAutoMixPlayerUnsupportedSource(t *testing.T) {
	f := newMixFixture(t, 44100)
	f.a.server.streams[f.a.streamID].audioCfg.ObjectType = 5
	f.play(t, true)
	if !bytes.Equal(f.waitGET(t, "whole", f.a.streamID), f.a.fullADTS) || !bytes.Equal(f.waitGET(t, "whole", f.b.streamID), f.b.fullADTS) || len(f.requests) != 0 {
		t.Fatal("unsupported A entered exact lane")
	}
	f.waitTrack(t, "B")
}

func TestAutoMixPlayerUnsupportedBackend(t *testing.T) {
	if isolatedTransport(t) {
		return
	}
	t.Setenv("GST_PLUGIN_FEATURE_RANK", "wavparse:0")
	f := newMixFixture(t, 44100)
	if f.p.AutoMixSupported() {
		t.Fatal("unusable WAV parser reported as capable")
	}
	f.p.SetAutoMixEnabled(true)
	f.play(t, false)
	if !bytes.Equal(f.waitGET(t, "whole", f.a.streamID), f.a.fullADTS) || !bytes.Equal(f.waitGET(t, "whole", f.b.streamID), f.b.fullADTS) {
		t.Fatal("unsupported sink changed ordinary playback")
	}
	f.waitTrack(t, "B")
	if f.probes.Load() != 0 || len(f.requests) != 0 {
		t.Fatal("worker on unsupported sink")
	}
}

func TestAutoMixPlayerStageRefused(t *testing.T) {
	f := newMixFixture(t, 48000)
	refused := make(chan bool, 1)
	f.sink.stage = func(c AutomixCommit) bool {
		c.Generation++
		ok := f.sink.linuxSink.stageMix(c)
		refused <- !ok
		return ok
	}
	f.play(t, true)
	if !awaitCommit(t, refused) || !bytes.Equal(f.waitGET(t, "prefix", f.a.streamID), f.a.fullADTS) || !bytes.Equal(f.waitGET(t, "whole", f.b.streamID), f.b.fullADTS) {
		t.Fatal("refusal destroyed normal A/B")
	}
	f.waitTrack(t, "B")
	if len(f.history()) != 0 || len(f.sink.marks) != 0 {
		t.Fatal("refused stage published a phase")
	}
}

func TestAutoMixPlayerCleanupStaleAtStartup(t *testing.T) {
	root := t.TempDir()
	t.Setenv("TMPDIR", root)
	stale := filepath.Join(root, "aux-automix-stale")
	if err := os.Mkdir(stale, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stale, "owner.json"), []byte(`{"pid":2147483647,"start":1}`), 0600); err != nil {
		t.Fatal(err)
	}
	f := newMixFixture(t, 48000)
	if _, err := os.Stat(stale); !errors.Is(err, os.ErrNotExist) || f.probes.Load() != 0 {
		t.Fatal("cold-off startup failed to clean stale workspace without launching worker")
	}
}

func TestAutoMixPlayerInvalidResult(t *testing.T) {
	f := newMixFixture(t, 48000)
	render := f.render
	f.render = func(ctx context.Context, r automix.Req) (automix.TransitionResult, error) {
		result, err := render(ctx, r)
		result.AEndSample++
		return result, err
	}
	f.play(t, true)
	if !bytes.Equal(f.waitGET(t, "prefix", f.a.streamID), f.a.fullADTS) || !bytes.Equal(f.waitGET(t, "whole", f.b.streamID), f.b.fullADTS) {
		t.Fatal("invalid engine interval published")
	}
	f.waitTrack(t, "B")
	if len(f.history()) != 0 || len(f.requests) != 1 {
		t.Fatal("invalid result polluted history")
	}
}
