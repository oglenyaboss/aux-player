//go:build linux && cgo

package browserless

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/oglenyaboss/aux-player/internal/automix"
	"github.com/oglenyaboss/aux-player/internal/provider"
)

func TestAutoMixPlayerContinuation(t *testing.T) {
	f := newMixFixture(t, 48000)
	f.tracks = nil
	for _, id := range []string{"A", "B", "C", "D", "E"} {
		if id != "A" {
			f.sources[id] = newAutomixFixtureOn(t, f.a.server, 48000, []int{50, 55, 59})
		}
		f.tracks = append(f.tracks, provider.Track{ID: id, CatalogID: id, Title: id, Duration: f.sources[id].duration})
	}
	f.play(t, true)
	for i, track := range f.tracks {
		f.waitTrack(t, track.ID)
		if f.p.QueueIndex() != i {
			t.Fatalf("track %s has index %d, want %d", track.ID, f.p.QueueIndex(), i)
		}
	}
	var pairs []string
	for len(f.requests) > 0 {
		r := <-f.requests
		pairs = append(pairs, r.A.CatalogID+"->"+r.B.CatalogID)
	}
	t.Logf("five automatic track starts; rendered pairs %v; played recipes %v; source opens (exact/ordinary) %d/%d", pairs, f.history(), f.sink.exactOpens.Load(), f.sink.opens.Load())
	if len(pairs) == 0 || pairs[0] != "A->B" || len(f.history()) != len(pairs) {
		t.Fatal("automatic starts and played history disagree")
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
	if r := awaitCommit(t, f.requests); !slices.Equal(r.History, want) {
		t.Fatalf("new request history %v", r.History)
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
