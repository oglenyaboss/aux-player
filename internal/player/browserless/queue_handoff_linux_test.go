//go:build linux && cgo

package browserless

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/oglenyaboss/aux-player/internal/player"
	"github.com/oglenyaboss/aux-player/internal/provider"
)

func queueHandoffWAV(t *testing.T, name string, seconds int) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, automixWAV(make([]byte, seconds*44100*4), 44100), 0o600); err != nil {
		t.Fatal(err)
	}
	return "file://" + path
}

func TestQueueHandoffGstCallbackRetainsClaim(t *testing.T) {
	sink, err := newAudioSink()
	if err != nil {
		t.Fatal(err)
	}
	defer sink.Destroy()
	p, _, _, b := takenSuccessorPlayer(false)
	url := queueHandoffWAV(t, "b.wav", 3)
	p.sink = sink
	p.streamer = &StreamServer{}
	p.stagedPreps = nil
	prep := &preparedNext{idx: 1, track: b, streamURL: url}
	p.nextPrep = prep
	entered, release, done := make(chan string, 1), make(chan struct{}), make(chan struct{})
	errs := make(chan error, 1)
	sink.OnError(func(e error) { errs <- e })
	sink.OnStreamStart(func(u string) {
		entered <- u
		<-release
		p.handleStreamStart(u)
		close(done)
	})
	sink.PlayURI(queueHandoffWAV(t, "a.wav", 3))
	p.mu.Lock()
	p.stagePreparedLocked(prep)
	p.mu.Unlock()
	select {
	case u := <-entered:
		if u != url {
			t.Fatalf("stream-start = %q, want %q", u, url)
		}
	case e := <-errs:
		t.Fatal(e)
	case <-time.After(8 * time.Second):
		t.Fatal("no stream-start callback")
	}
	if err := p.RemoveAt(1, "B"); !errors.Is(err, player.ErrQueueCommitted) {
		t.Fatalf("RemoveAt during held callback = %v, want ErrQueueCommitted", err)
	}
	if got := queueEditIDs(p.Queue()); !slices.Equal(got, []string{"A", "B"}) {
		t.Fatalf("queue = %v, want [A B]", got)
	}
	close(release)
	<-done
	s, _ := p.GetState()
	if s.Track == nil || s.Track.ID != "B" || s.QueuePos != 2 {
		t.Fatalf("published = %+v pos = %d, want B at 2", s.Track, s.QueuePos)
	}
	withdrawer, ok := sink.(nextURIWithdrawer)
	if !ok {
		t.Fatal("real sink does not implement WithdrawNextURI")
	}
	deadline := time.Now().Add(3 * time.Second)
	for !withdrawer.WithdrawNextURI(url) {
		if time.Now().After(deadline) {
			t.Fatal("claim was not cleared after promotion")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestQueueHandoffStalePrepTakenURL(t *testing.T) {
	for _, remove := range []bool{false, true} {
		for range 10 {
			p, s, _, _ := takenSuccessorPlayer(false)
			p.streamer = &StreamServer{}
			url := "http://127.0.0.1:1234/stream/b-NEW/tok.aac"
			p.prepare = func(_ context.Context, id string, _ bool) (string, time.Duration, error) {
				if id == "B" {
					return url, time.Minute, nil
				}
				return "http://127.0.0.1:1234/stream/" + id + "-other/tok.aac", time.Minute, nil
			}
			if err := p.AppendQueueTracks([]provider.Track{{ID: "D"}}); err != nil {
				t.Fatal(err)
			}
			p.jobs.Wait()
			s.mu.Lock()
			nextURI := s.nextURI
			s.mu.Unlock()
			if nextURI != url {
				t.Fatalf("staged URI = %q, want preparatory %q", nextURI, url)
			}
			s.mu.Lock()
			s.takenURI = url
			s.nextURI = ""
			s.mu.Unlock()
			if remove {
				if err := p.RemoveAt(1, "B"); !errors.Is(err, player.ErrQueueCommitted) {
					t.Fatalf("RemoveAt(taken stale B) = %v, want ErrQueueCommitted", err)
				}
				if got := queueEditIDs(p.Queue()); !slices.Equal(got, []string{"A", "B", "D"}) {
					t.Fatalf("queue = %v, want [A B D]", got)
				}
			} else {
				if err := p.InsertNext([]provider.Track{{ID: "C"}}); err != nil {
					t.Fatal(err)
				}
				if got := queueEditIDs(p.Queue()); !slices.Equal(got, []string{"A", "B", "C", "D"}) {
					t.Fatalf("queue = %v, want [A B C D]", got)
				}
				s.onStreamStart(url)
				st, _ := p.GetState()
				if st.Track == nil || st.Track.ID != "B" || st.QueuePos != 2 {
					t.Fatalf("published = %+v pos = %d, want B at 2", st.Track, st.QueuePos)
				}
				p.mu.RLock()
				idx, next, ok := p.nextCandidateLocked()
				p.mu.RUnlock()
				if !ok || idx != 2 || next.ID != "C" {
					t.Fatalf("next after B = (%d, %q, %v), want (2, C, true)", idx, next.ID, ok)
				}
			}
		}
	}
}

type queueHandoffWholeSink struct{ armDebugSink }

func (*queueHandoffWholeSink) WithdrawAutoMixInput(uint64, uint64, string) bool { return false }

func TestQueueHandoffWrapWholeGateInsert(t *testing.T) {
	p, _, _ := queueEditGatePlayer(2, true)
	p.mix.active.whole, p.mix.active.tail = p.mix.active.tail, nil
	p.mix.sink = &queueHandoffWholeSink{}
	if err := p.InsertNext([]provider.Track{{ID: "C"}}); err != nil {
		t.Fatal(err)
	}
	if got := queueEditIDs(p.Queue()); !slices.Equal(got, []string{"B", "C", "A"}) {
		t.Fatalf("queue = %v, want [B C A]", got)
	}
	if p.QueueIndex() != 2 {
		t.Fatalf("current idx = %d, want 2 (A)", p.QueueIndex())
	}
	if p.mix.active.whole == nil {
		t.Fatal("taken whole successor was withdrawn")
	}
	p.promoteMixLocked(p.mix.active.whole)
	st, _ := p.GetState()
	if st.Track == nil || st.Track.ID != "B" || st.QueuePos != 1 {
		t.Fatalf("published = %+v pos = %d, want B at 1", st.Track, st.QueuePos)
	}
	p.mu.RLock()
	idx, next, ok := p.nextCandidateLocked()
	p.mu.RUnlock()
	if !ok || idx != 1 || next.ID != "C" {
		t.Fatalf("next after B = (%d, %q, %v), want (1, C, true)", idx, next.ID, ok)
	}
}

func TestQueueHandoffWrapOrdinaryTakenInsert(t *testing.T) {
	p, s, url, _ := takenSuccessorPlayer(true)
	p.queue[0], p.queue[1] = p.queue[1], p.queue[0]
	p.idx = 1
	p.nextPrep.idx = 0
	p.state.QueuePos = 2
	p.state.RepeatMode = player.RepeatModeAll
	if err := p.InsertNext([]provider.Track{{ID: "C"}}); err != nil {
		t.Fatal(err)
	}
	if got := queueEditIDs(p.Queue()); !slices.Equal(got, []string{"B", "C", "A"}) {
		t.Fatalf("queue = %v, want [B C A]", got)
	}
	if p.QueueIndex() != 2 {
		t.Fatalf("current idx = %d, want 2 (A)", p.QueueIndex())
	}
	s.onStreamStart(url)
	st, _ := p.GetState()
	if st.Track == nil || st.Track.ID != "B" || st.QueuePos != 1 {
		t.Fatalf("published = %+v pos = %d, want B at 1", st.Track, st.QueuePos)
	}
	p.mu.RLock()
	idx, next, ok := p.nextCandidateLocked()
	p.mu.RUnlock()
	if !ok || idx != 1 || next.ID != "C" {
		t.Fatalf("next after B = (%d, %q, %v), want (1, C, true)", idx, next.ID, ok)
	}
}

func TestQueueHandoffWrapGateRaceInsert(t *testing.T) {
	for range 30 {
		p, g, prep := queueEditGatePlayer(15000, true)
		err := queueEditRaceEdit(t, p, g, func() error { return p.InsertNext([]provider.Track{{ID: "C"}}) })
		if err != nil {
			t.Fatal(err)
		}
		_, committed := g.Committed()
		q := p.Queue()
		if committed {
			if q[1].ID != "C" || prep.idx != 0 || prep.removed {
				t.Fatalf("committed wrap B jumped over: queue[1] = %q prep.idx = %d removed = %v, want C,0,false", q[1].ID, prep.idx, prep.removed)
			}
		} else if q[len(q)-1].ID != "C" || !prep.removed {
			t.Fatalf("disarmed wrap B: last = %q prep.removed = %v, want C,true", q[len(q)-1].ID, prep.removed)
		}
	}
}

type queueHandoffPlainSink struct{ audioSink }

func TestQueueHandoffNoWithdrawalSinkPreservesStart(t *testing.T) {
	p, s, url, _ := takenSuccessorPlayer(true)
	p.sink = queueHandoffPlainSink{s}
	if err := p.RemoveAt(1, "B"); !errors.Is(err, player.ErrQueueCommitted) {
		t.Fatalf("RemoveAt on sink without withdrawal = %v, want ErrQueueCommitted", err)
	}
	if got := queueEditIDs(p.Queue()); !slices.Equal(got, []string{"A", "B"}) {
		t.Fatalf("queue = %v, want [A B]", got)
	}
	s.onStreamStart(url)
	st, _ := p.GetState()
	if st.Track == nil || st.Track.ID != "B" || st.QueuePos != 2 {
		t.Fatalf("published = %+v pos = %d, want B at 2", st.Track, st.QueuePos)
	}

	p2, s2, url2, _ := takenSuccessorPlayer(true)
	p2.sink = queueHandoffPlainSink{s2}
	if err := p2.InsertNext([]provider.Track{{ID: "C"}}); err != nil {
		t.Fatal(err)
	}
	if got := queueEditIDs(p2.Queue()); !slices.Equal(got, []string{"A", "B", "C"}) {
		t.Fatalf("queue = %v, want [A B C]", got)
	}
	s2.onStreamStart(url2)
	st2, _ := p2.GetState()
	if st2.Track == nil || st2.Track.ID != "B" || st2.QueuePos != 2 {
		t.Fatalf("published = %+v pos = %d, want B at 2", st2.Track, st2.QueuePos)
	}
}
