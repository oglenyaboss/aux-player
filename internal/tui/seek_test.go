package tui

import (
	"errors"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/oglenyaboss/aux-player/internal/player"
	"github.com/oglenyaboss/aux-player/internal/provider"
	"github.com/oglenyaboss/aux-player/internal/vibeai"
)

type seekRecorder struct {
	*mockPlayer
	mu    sync.Mutex
	seeks []time.Duration
}

func (r *seekRecorder) Seek(pos time.Duration) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seeks = append(r.seeks, pos)
	return r.err
}

func seekModel(t *testing.T, plyr player.Player, trackID string, pos, dur time.Duration) *Model {
	t.Helper()
	m := auxModel(t, plyr, nil, Options{})
	stageIntoPlayer(m)
	m.playerState.Track = &provider.Track{ID: trackID, Title: "One", Duration: dur}
	m.playerState.Position = pos
	return m
}

func pressSeek(t *testing.T, m *Model, k string) {
	t.Helper()
	cmd := auxPress(m, k)
	if cmd == nil {
		t.Fatalf("%s: the scene declines it, the host must seek", k)
	}
	runAll(cmd)
}

func TestRapidSeekAccumulatesOutOfOrder(t *testing.T) {
	rec := &seekRecorder{mockPlayer: newMockPlayer()}
	m := seekModel(t, rec, "1", 159*time.Second, 10*time.Minute)
	c1 := auxPress(m, "right")
	c2 := auxPress(m, "right")
	c3 := auxPress(m, "right")
	if c1 == nil || c2 == nil || c3 == nil {
		t.Fatal("right: the host must seek")
	}
	var wg sync.WaitGroup
	for _, cmd := range []tea.Cmd{c3, c1, c2} {
		wg.Add(1)
		go func(cmd tea.Cmd) {
			defer wg.Done()
			runAll(cmd)
		}(cmd)
	}
	wg.Wait()
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.seeks) != 1 || rec.seeks[0] != 189*time.Second {
		t.Fatalf("seeks = %v, want only [189s]", rec.seeks)
	}
}

func TestRapidSeekRightLeftReturnsToStart(t *testing.T) {
	mp := newMockPlayer()
	m := seekModel(t, mp, "1", time.Minute, 3*time.Minute)
	pressSeek(t, m, "right")
	if mp.seekPos != 70*time.Second {
		t.Fatalf("right: pos=%v, want 70s", mp.seekPos)
	}
	pressSeek(t, m, "left")
	if mp.seekPos != time.Minute {
		t.Fatalf("right left: pos=%v, want 60s", mp.seekPos)
	}
}

func TestRapidSeekFreshTrackClamps(t *testing.T) {
	mp := newMockPlayer()
	m := seekModel(t, mp, "1", time.Minute, 3*time.Minute)
	pressSeek(t, m, "right")
	m.playerState.Track = &provider.Track{ID: "2", Title: "Two", Duration: 3 * time.Minute}
	m.playerState.Position = 5 * time.Second
	pressSeek(t, m, "left")
	if mp.seekPos != 0 {
		t.Fatalf("fresh track left: pos=%v, want 0s", mp.seekPos)
	}
}

func TestRapidSeekClampsAtDuration(t *testing.T) {
	mp := newMockPlayer()
	m := seekModel(t, mp, "1", 175*time.Second, 180*time.Second)
	pressSeek(t, m, "right")
	if mp.seekPos != 180*time.Second {
		t.Fatalf("right near end: pos=%v, want 180s", mp.seekPos)
	}
	pressSeek(t, m, "right")
	if mp.seekPos != 180*time.Second {
		t.Fatalf("second right in burst: pos=%v, want 180s", mp.seekPos)
	}
}

func TestRapidSeekTrackChangeStateResets(t *testing.T) {
	mp := newMockPlayer()
	m := seekModel(t, mp, "1", time.Minute, 3*time.Minute)
	pressSeek(t, m, "right")
	m.Update(playerStateMsg{
		Track:    &provider.Track{ID: "2", Title: "Two", Duration: 3 * time.Minute},
		Position: 5 * time.Second,
	})
	pressSeek(t, m, "left")
	if mp.seekPos != 0 {
		t.Fatalf("after track change left: pos=%v, want 0s", mp.seekPos)
	}
}

func TestRapidSeekLoadingResets(t *testing.T) {
	mp := newMockPlayer()
	m := seekModel(t, mp, "1", time.Minute, 3*time.Minute)
	pressSeek(t, m, "right")
	m.Update(playerStateMsg{
		Track:    &provider.Track{ID: "1", Title: "One", Duration: 3 * time.Minute},
		Position: time.Minute,
		Loading:  true,
	})
	pressSeek(t, m, "right")
	if mp.seekPos != 70*time.Second {
		t.Fatalf("after loading right: pos=%v, want 70s rebased to actual", mp.seekPos)
	}
}

func TestRapidSeekExpiredBurstRebases(t *testing.T) {
	mp := newMockPlayer()
	m := seekModel(t, mp, "1", time.Minute, 3*time.Minute)
	pressSeek(t, m, "right")
	if mp.seekPos != 70*time.Second {
		t.Fatalf("right: pos=%v, want 70s", mp.seekPos)
	}
	m.seek.mu.Lock()
	m.seek.until = time.Now().Add(-time.Second)
	m.seek.mu.Unlock()
	m.playerState.Position = 65 * time.Second
	pressSeek(t, m, "right")
	if mp.seekPos != 75*time.Second {
		t.Fatalf("right after burst expired: pos=%v, want 75s from actual 65s", mp.seekPos)
	}
}

func TestRapidSeekStaleStateBetweenPresses(t *testing.T) {
	mp := newMockPlayer()
	m := seekModel(t, mp, "1", 159*time.Second, 10*time.Minute)
	pressSeek(t, m, "right")
	if mp.seekPos != 169*time.Second {
		t.Fatalf("right: pos=%v, want 169s", mp.seekPos)
	}
	m.Update(playerStateMsg{
		Track:    &provider.Track{ID: "1", Title: "One", Duration: 10 * time.Minute},
		Position: 159 * time.Second,
	})
	pressSeek(t, m, "right")
	if mp.seekPos != 179*time.Second {
		t.Fatalf("right after stale state: pos=%v, want 179s", mp.seekPos)
	}
}

func TestRapidSeekReplay(t *testing.T) {
	mp := newMockPlayer()
	m := seekModel(t, mp, "1", time.Minute, 3*time.Minute)
	pressSeek(t, m, "right")
	tr := *m.playerState.Track
	_, _ = m.Update(m.musicPlayTracks([]provider.Track{tr}, nil)())
	if !m.playerState.Loading {
		t.Fatal("not loading")
	}
	mp.stateCh <- player.State{Track: &tr, Loading: true}
	mp.stateCh <- player.State{Track: &tr, Playing: true}
	m.Update(waitForState(mp.stateCh)())
	if m.playerState.Position != 0 || m.playerState.Loading {
		t.Fatal("not restarted")
	}
	pressSeek(t, m, "right")
	if mp.seekPos != 10*time.Second {
		t.Errorf("replayed 1 from zero, right: got %v, want 10s", mp.seekPos)
	}
}

func TestRapidSeekDislike(t *testing.T) {
	mp := newMockPlayer()
	m := seekModel(t, mp, "1", time.Minute, 3*time.Minute)
	m.vibeAI.feed.tracks = []vibeai.Track{{ID: "1"}, {ID: "2"}}
	m.vibeAI.heardID = "1"
	old := auxPress(m, "right")
	_, next := m.Update(VibeAIRateMsg{Index: 0, Rating: -1})
	runAll(next)
	if !mp.nextCalled || !m.playerState.Loading {
		t.Fatal("not skipped")
	}
	runAll(old)
	if mp.seekCalled {
		t.Errorf("delayed seek after dislike/Next: got %v, want no seek", mp.seekPos)
	}
}

func TestRapidSeekLoadingToReady(t *testing.T) {
	mp := newMockPlayer()
	m := seekModel(t, mp, "1", 0, 3*time.Minute)
	tr := m.playerState.Track
	m.Update(playerStateMsg{Track: tr, Loading: true})
	pressSeek(t, m, "right")
	m.Update(playerStateMsg{Track: tr, Playing: true})
	pressSeek(t, m, "right")
	if mp.seekPos != 10*time.Second {
		t.Errorf("right while loading, then ready at zero, right: got %v, want 10s", mp.seekPos)
	}
}

func TestRapidSeekFailureResets(t *testing.T) {
	mp := newMockPlayer()
	mp.err = errors.New("seek failed")
	m := seekModel(t, mp, "1", time.Minute, 3*time.Minute)
	pressSeek(t, m, "right")
	mp.err = nil
	pressSeek(t, m, "right")
	if mp.seekPos != 70*time.Second {
		t.Fatalf("right after failed seek: pos=%v, want 70s rebased to actual", mp.seekPos)
	}
}
