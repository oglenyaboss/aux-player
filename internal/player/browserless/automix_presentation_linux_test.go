//go:build linux && cgo

package browserless

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/oglenyaboss/aux-player/internal/automix"
	"github.com/oglenyaboss/aux-player/internal/player"
	"github.com/oglenyaboss/aux-player/internal/provider"
)

func missTransition(context.Context, automix.Req) (automix.TransitionResult, error) {
	return automix.TransitionResult{}, errors.New("fixture render miss")
}

func holdChildGET(t *testing.T, f *mixFixture) (<-chan string, func()) {
	t.Helper()
	entered := make(chan string, 1)
	hold, release := commitBarrier(t)
	var once sync.Once
	f.beforeGET = func(r *http.Request) {
		if r.PathValue("id") == f.b.streamID && r.URL.Query().Has("automix_a") {
			once.Do(func() {
				entered <- "http://" + r.Host + r.URL.RequestURI()
				select {
				case <-hold:
				case <-r.Context().Done():
				}
			})
		}
	}
	return entered, release
}

func waitPrefetched(t *testing.T, f *mixFixture, id string) {
	t.Helper()
	waitState(t, f.states, func(s player.State) bool {
		return slices.Contains(s.Logs, trackEvent("prefetch", provider.Track{ID: id}, id, "", ""))
	})
}

type presentationRunner func(string, func(*testing.T))

func TestAutoMixPlayerPresentation(t *testing.T) {
	t.Setenv("AUX_NULL_AUDIO", "1")
	slots := make(chan struct{}, 5)
	run := func(name string, test func(*testing.T)) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			slots <- struct{}{}
			t.Cleanup(func() { <-slots })
			test(t)
		})
	}
	run("WithdrawnStartAfterNext", withdrawnStartAfterNext)
	takenOccurrenceCases(run)
	run("TakenOccurrenceReplaced", takenOccurrenceReplaced)
	markedEOSCases(run)
	run("FullEOSPrefetch", fullEOSPrefetch)
	pinnedSeekCases(run)
	run("ShortBridgeSource", shortBridgeSource)
	capturedBCases(run)
}

func withdrawnStartAfterNext(t *testing.T) {
	f := newNullMixFixture(t, 48000)
	b := newAutomixFixtureOn(t, f.a.server, 48000, []int{90, 90, 90, 90})
	f.sources["B"], f.b, f.tracks[1].Duration = b, b, b.duration
	render, _ := blockMixRender(t, f)
	entered := make(chan struct{})
	hold, release := commitBarrier(t)
	f.sink.beforeStart = func(uri string) {
		if uri == b.url {
			close(entered)
			<-hold
		}
	}
	f.play(t, true)
	awaitCommit(t, render)
	f.p.SetAutoMixEnabled(false)
	awaitCommit(t, entered)
	if err := f.p.Next(); err != nil {
		t.Fatal(err)
	}
	if id := awaitCommit(t, f.sink.starts); id != b.streamID {
		t.Fatalf("manual Next opened %s, want full B", id)
	}
	waitPrefetched(t, f, "C")
	if !bytes.Equal(f.waitGET(t, "prefix", f.a.streamID), f.a.fullADTS) {
		t.Fatal("withdrawal cut A")
	}
	for range 2 {
		g := awaitCommit(t, f.gets)
		if g.id != b.streamID || g.role != "whole" || g.marker != "" || !bytes.Equal(g.data, b.fullADTS) {
			t.Fatal("withdrawal and manual Next must both open full B")
		}
	}
	release()
	if id := awaitCommit(t, f.sink.starts); id != b.streamID {
		t.Fatalf("delayed start was for %s, want withdrawn B", id)
	}
	s, _ := f.p.GetState()
	if s.Track.ID != "B" || !s.Playing || f.p.QueueIndex() != 1 || s.Track.Duration != b.duration {
		t.Fatalf("withdrawn B callback relabeled manual B: track=%s index=%d playing=%t duration=%v", s.Track.ID, f.p.QueueIndex(), s.Playing, s.Track.Duration)
	}
}

func takenOccurrenceCases(run presentationRunner) {
	for _, tc := range []struct {
		name           string
		queueSize      int
		edit, after    func(*Player)
		selected, next int
		lastDuplicate  bool
	}{
		{"remove-duplicate", 4, func(p *Player) { _ = p.RemoveFromQueue(1) }, nil, 0, 1, true},
		{"clear-append", 2, func(p *Player) { _ = p.ClearQueue(); _ = p.AppendQueue([]string{"C"}) }, nil, -1, 0, false},
		{"move-duplicate-before-selected", 4, func(p *Player) { _ = p.MoveInQueue(3, 1) }, nil, 2, 3, false},
		{"move-across-removed", 4, func(p *Player) { _ = p.RemoveFromQueue(1); _ = p.MoveInQueue(0, 2) }, nil, -1, 0, false},
		{"unchanged-move-at-gap", 4, func(p *Player) { _ = p.RemoveFromQueue(1); _ = p.MoveInQueue(0, 1) }, nil, 0, 1, true},
		{"remove-before-gap-after-promotion", 4, func(p *Player) { _ = p.RemoveFromQueue(1) }, func(p *Player) { _ = p.RemoveFromQueue(0) }, 0, 0, false},
	} {
		run("TakenOccurrence/"+tc.name, func(t *testing.T) {
			f := newNullMixFixture(t, 48000)
			other := f.tracks[1]
			other.Title = "second occurrence"
			f.tracks = append(f.tracks, other)[:tc.queueSize]
			f.render = missTransition
			entered, release := holdChildGET(t, f)
			f.play(t, true)
			awaitCommit(t, entered)
			tc.edit(f.p)
			release()
			s := f.waitTrack(t, "B")
			if s.Track.Title != f.tracks[1].Title || f.p.QueueIndex() != tc.selected {
				t.Fatalf("taken B: title=%q index=%d, want first B at cursor %d", s.Track.Title, f.p.QueueIndex(), tc.selected)
			}
			if tc.after != nil {
				tc.after(f.p)
				if s, _ := f.p.GetState(); !s.Playing || s.Track.ID != "B" {
					t.Fatal("removing the predecessor stopped the absent B")
				}
			}
			f.waitTrack(t, "C")
			if f.p.QueueIndex() != tc.next {
				t.Fatalf("C at index %d, want %d", f.p.QueueIndex(), tc.next)
			}
			if tc.lastDuplicate {
				s = f.waitTrack(t, "B")
				if s.Track.Title != other.Title || f.p.QueueIndex() != 2 {
					t.Fatalf("second B: title=%q index=%d", s.Track.Title, f.p.QueueIndex())
				}
			}
		})
	}
}

func takenOccurrenceReplaced(t *testing.T) {
	f := newNullMixFixture(t, 48000)
	f.render = missTransition
	entered := make(chan struct{})
	hold, release := commitBarrier(t)
	var once sync.Once
	f.sink.beforeStart = func(uri string) {
		if streamIDFromURL(uri) == f.b.streamID {
			once.Do(func() { close(entered); <-hold })
		}
	}
	f.play(t, true)
	awaitCommit(t, entered)
	if err := f.p.SetQueueTracks([]provider.Track{f.tracks[2], f.tracks[1]}); err != nil {
		t.Fatal(err)
	}
	f.waitTrack(t, "C")
	waitPrefetched(t, f, "B")
	release()
	if id := awaitCommit(t, f.sink.starts); id != f.b.streamID {
		t.Fatalf("wrong retired input: %s", id)
	}
	if s, _ := f.p.GetState(); s.Track.ID != "C" || f.p.QueueIndex() != 0 {
		t.Fatalf("old occurrence claimed the replacement: track=%s index=%d", s.Track.ID, f.p.QueueIndex())
	}
	f.waitTrack(t, "B")
}

func markedEOSCases(run presentationRunner) {
	for _, tc := range []struct {
		name   string
		aus    int
		marked bool
	}{{"45-of-520", 45, true}, {"520-of-520", 520, true}, {"ordinary-45-of-520", 45, false}} {
		run("MarkedEOS/"+tc.name, func(t *testing.T) {
			f := newNullMixFixture(t, 48000)
			a := newAutomixFixtureOn(t, f.a.server, 48000, []int{520})
			f.sources["A"], f.a, f.tracks[0].Duration = a, a, a.duration
			end := a.fullFrames[tc.aus-1].end
			a.adts[0] = a.adts[0][:end]
			f.tracks = f.tracks[:1]
			eos := make(chan struct{}, 1)
			f.sink.afterEOS = func() { eos <- struct{}{} }
			f.play(t, tc.marked)
			select {
			case <-eos:
			case <-time.After(a.duration + 4*time.Second):
				t.Fatal("no native EOS")
			}
			g := awaitCommit(t, f.gets)
			if g.id != a.streamID || (g.marker != "") != tc.marked || !bytes.Equal(g.data, a.fullADTS[:end]) {
				t.Fatal("did not play the expected AUs")
			}
			f.p.mu.RLock()
			ended := f.p.ended
			f.p.mu.RUnlock()
			s, _ := f.p.GetState()
			if tc.aus == 520 {
				if !ended || s.Playing || s.Track.ID != "A" || s.Position != 0 {
					t.Fatalf("complete A did not end normally: playing=%t ended=%t position=%v", s.Playing, ended, s.Position)
				}
				return
			}
			if ended || !s.Playing || s.Track.ID != "A" || len(f.history()) != 0 {
				t.Fatalf("truncated A counted as complete: playing=%t ended=%t", s.Playing, ended)
			}
			want := samplesDuration(int64(tc.aus*1024-2112), 48000)
			measured := f.sink.Position()
			if measured < want-samplesDuration(1024, 48000)-time.Nanosecond || measured > want+time.Millisecond {
				t.Fatalf("native EOS position %v for %d AUs", measured, tc.aus)
			}
			last := waitState(t, f.states, func(s player.State) bool { return s.Position >= measured-time.Millisecond })
			if last.Position > measured+50*time.Millisecond {
				t.Fatalf("position %v beyond delivered %v", last.Position, measured)
			}
			t.Logf("%d/520 AUs: native position %v, Player %v, ended=%t", tc.aus, measured, last.Position, ended)
		})
	}
}

func fullEOSPrefetch(t *testing.T) {
	f := newNullMixFixture(t, 48000)
	a := newAutomixFixtureOn(t, f.a.server, 48000, []int{270})
	f.sources["A"], f.a, f.tracks[0].Duration = a, a, a.duration
	var preparing atomic.Bool
	f.prepare = func(ctx context.Context, id string) error {
		if id == "B" && !preparing.Swap(true) {
			<-ctx.Done()
			return ctx.Err()
		}
		return nil
	}
	f.play(t, true)
	if !bytes.Equal(f.waitGET(t, "prefix", a.streamID), a.fullADTS) {
		t.Fatal("shortened A without a prepared B")
	}
	f.waitTrack(t, "B")
	f.waitTrack(t, "C")
	if f.sink.opens.Load() != 1 || f.p.QueueIndex() != 2 || !bytes.Equal(f.waitGET(t, "whole", f.b.streamID), f.b.fullADTS) || !bytes.Equal(f.waitGET(t, "whole", f.c.streamID), f.c.fullADTS) {
		t.Fatal("full EOS did not advance to ordinary B and prefetch C")
	}
}

func pinnedSeekCases(run presentationRunner) {
	for _, tail := range []bool{false, true} {
		run(fmt.Sprintf("PinnedSeek/tail=%t", tail), func(t *testing.T) {
			f := newNullMixFixture(t, 48000)
			f.tracks = f.tracks[:2]
			if !tail {
				f.render = missTransition
			}
			entered, release := holdChildGET(t, f)
			f.play(t, true)
			marked := awaitCommit(t, entered)
			sv := f.a.server
			sv.mu.Lock()
			delete(sv.streams, f.b.streamID)
			sv.mu.Unlock()
			release()
			f.waitTrack(t, "B")
			f.waitGET(t, "prefix", f.a.streamID)
			if tail {
				f.waitGET(t, "bridge", "")
				f.waitGET(t, "remainder", f.b.streamID)
			} else {
				f.waitGET(t, "whole", f.b.streamID)
			}
			_ = f.p.Pause()
			if err := f.p.Seek(time.Second); err != nil {
				t.Fatal(err)
			}
			offset := samplesDuration(33*1024, 48000)
			if s, _ := f.p.GetState(); s.Track.ID != "B" || s.Position != offset || s.Playing || f.p.QueueIndex() != 1 {
				t.Fatalf("paused full-B seek: track=%s index=%d pos=%v, want %v", s.Track.ID, f.p.QueueIndex(), s.Position, offset)
			}
			_ = f.p.Play()
			if !bytes.Equal(f.waitGET(t, "seek:1", f.b.streamID), f.b.adts[1]) || f.sink.opens.Load() != 1 {
				t.Fatal("seek did not open the ordinary full-source segment")
			}
			resumed := waitState(t, f.states, func(s player.State) bool {
				return s.Error != "" || s.Playing && s.Track.ID == "B" && s.Position > offset+100*time.Millisecond
			})
			if resumed.Error != "" {
				t.Fatalf("ordinary B did not resume: %s", resumed.Error)
			}
			if code := fixtureGET(t, t.Context(), marked).StatusCode; code != http.StatusConflict {
				t.Fatalf("seek kept the prior marked grant: %d", code)
			}
			if tail {
				f.p.SetAutoMixEnabled(false)
				_ = f.p.ClearQueue()
			} else {
				_ = f.p.Stop()
			}
			if code := fixtureGET(t, t.Context(), f.b.url+"?start_seg=1").StatusCode; code != http.StatusNotFound {
				t.Fatalf("stopped transport still holds pruned B: %d", code)
			}
		})
	}
}

func shortBridgeSource(t *testing.T) {
	f := newNullMixFixture(t, 48000)
	b := newAutomixFixtureOn(t, f.a.server, 48000, []int{50, 55, 59})
	f.sources["B"], f.b, f.tracks[1].Duration = b, b, b.duration
	const extent = 1000
	const endSample = playerCutAU*1024 - 2112 + playerResidual + extent
	commits := make(chan AutomixCommit, 2)
	f.sink.stage = func(c AutomixCommit) bool {
		ok := f.sink.linuxSink.stageMix(c)
		if ok {
			commits <- c
		}
		return ok
	}
	base := f.render
	f.render = func(ctx context.Context, req automix.Req) (automix.TransitionResult, error) {
		r, err := base(ctx, req)
		if req.A.CatalogID == "B" {
			r.AEndSample = r.AStartSample + extent
			r.Recipe = "vinyl_brake_platter"
		}
		return r, err
	}
	hold, release := commitBarrier(t)
	f.sink.beforeBoundary = func(m mixBoundary) {
		if m.generation != 1 && m.phase == mixB {
			<-hold
		}
	}
	f.play(t, true)
	f.waitTrack(t, "B")
	for {
		m := awaitCommit(t, f.sink.marks)
		if m.phase == mixBridge && m.generation != 1 {
			break
		}
	}
	awaitCommit(t, commits)
	second := awaitCommit(t, commits)
	if second.AEndSample != endSample || second.BridgeFrames != playerResidual+len(f.bridge)/4 {
		t.Fatalf("B→C commit: source endpoint %d, output frames %d", second.AEndSample, second.BridgeFrames)
	}
	end := samplesDuration(endSample, 48000)
	s := waitState(t, f.states, func(s player.State) bool { return s.Track.ID == "B" && s.Position >= end })
	if s.Position != end {
		t.Fatalf("B→C bridge reported %v; B source ends at %v", s.Position, end)
	}
	release()
	f.waitTrack(t, "C")
}

func capturedBCases(run presentationRunner) {
	for _, rebound := range []bool{false, true} {
		run(fmt.Sprintf("CapturedB/rebound=%t", rebound), func(t *testing.T) {
			f := newNullMixFixture(t, 48000)
			f.tracks = f.tracks[:2]
			alt := newAutomixToneFixture(t, f.a.server, 48000, []int{33, 47}, 1200)
			if bytes.Equal(alt.fullADTS, f.b.fullADTS) {
				t.Fatal("replacement must differ from registered B")
			}
			hold, release := commitBarrier(t)
			f.probe = func(context.Context) automix.Availability { <-hold; return automix.Availability{Available: true} }
			f.play(t, true)
			waitPrefetched(t, f, "B")
			if rebound {
				sv := f.a.server
				sv.mu.Lock()
				sv.streams[f.b.streamID] = sv.streams[alt.streamID]
				sv.mu.Unlock()
			}
			release()
			a := f.waitGET(t, "prefix", f.a.streamID)
			if rebound {
				if !bytes.Equal(a, f.a.fullADTS) {
					t.Fatal("cut A for a rebound B")
				}
				g := awaitCommit(t, f.gets)
				if g.role != "whole" || g.id != f.b.streamID || g.marker == "" || !bytes.Equal(g.data, f.b.fullADTS) {
					t.Fatal("did not play the captured original whole B")
				}
			} else {
				if !bytes.Equal(a, f.a.fullADTS[:f.a.fullFrames[playerCutAU].start]) {
					t.Fatal("unchanged B failed to mix")
				}
				f.waitGET(t, "bridge", "")
				if !bytes.Equal(f.waitGET(t, "remainder", f.b.streamID), f.b.fullADTS[f.b.fullFrames[1].start:]) {
					t.Fatal("mixed control used a different recording")
				}
			}
			f.waitTrack(t, "B")
			want := 1
			if rebound {
				want = 0
			}
			if len(f.history()) != want || len(f.requests) != want {
				t.Fatalf("rebound=%t: render requests=%d history=%v", rebound, len(f.requests), f.history())
			}
		})
	}
}
