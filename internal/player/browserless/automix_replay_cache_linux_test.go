//go:build linux && cgo

package browserless

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/oglenyaboss/aux-player/internal/automix"
	"github.com/oglenyaboss/aux-player/internal/provider"
)

func replayTestEntry(seed byte, aID, bID string) (replayKeyInput, replayTiming, []byte) {
	bridge := bytes.Repeat([]byte{seed}, 32*4)
	tailSum := sha256.Sum256([]byte{seed, 't'})
	headSum := sha256.Sum256([]byte{seed, 'h'})
	in := replayKeyInput{
		AID: aID, BID: bID, ARend: "aac-lc-48000-256", BRend: "aac-lc-48000-256", Rate: 48000,
		TailStart: 1000, TailTotal: 100000, TailFrame: 30000, HeadTotal: 90000, HeadFrame: 48000,
		TailHash: hex.EncodeToString(tailSum[:]), HeadHash: hex.EncodeToString(headSum[:]),
	}
	timing := replayTiming{
		Recipe: "echo_out_djm", AStart: 50000, AEnd: 60000, BEntry: 0, BResume: 3072,
		BridgeFrames: len(bridge) / 4,
	}
	return in, timing, bridge
}

func replayTestPath(root string, in replayKeyInput) string {
	return filepath.Join(replayDir(root), replayFileName(replayPairKey(in.AID, in.BID), replayKey(in)))
}

func TestReplayCacheStoreLoadEvictionAndCorrupt(t *testing.T) {
	root := t.TempDir()
	in1, timing, b1 := replayTestEntry(1, "A", "B")
	if !storeReplayTransition(root, in1, timing, b1) {
		t.Fatal("store failed")
	}
	got, body, ok := loadReplayTransition(root, in1)
	if !ok || got.Recipe != timing.Recipe || got.AStart != timing.AStart || !bytes.Equal(body, b1) {
		t.Fatal("stored entry did not round trip")
	}
	hints := scanReplayHints(root)
	if hints[replayPairKey("A", "B")] != replayCutSample(timing.AStart) {
		t.Fatalf("hint index = %v", hints)
	}

	otherPair := in1
	otherPair.BID = "C"
	if _, _, ok := loadReplayTransition(root, otherPair); ok {
		t.Fatal("different pair loaded the A->B entry")
	}
	changed := in1
	changedSum := sha256.Sum256([]byte("changed"))
	changed.TailHash = hex.EncodeToString(changedSum[:])
	if replayKey(changed) == replayKey(in1) {
		t.Fatal("changed audio kept the same key")
	}
	if _, _, ok := loadReplayTransition(root, changed); ok {
		t.Fatal("changed audio loaded an entry")
	}

	path := replayTestPath(root, in1)
	writeCorrupt := func(mutate func([]byte) []byte) {
		t.Helper()
		raw, err := os.ReadFile(path) //nolint:gosec // fixture path inside t.TempDir()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, mutate(raw), 0o600); err != nil { //nolint:gosec // fixture path inside t.TempDir()
			t.Fatal(err)
		}
	}
	writeCorrupt(func(raw []byte) []byte { raw[len(raw)-1] ^= 0xff; return raw })
	if _, _, ok := loadReplayTransition(root, in1); ok {
		t.Fatal("corrupt bridge loaded")
	}
	if !storeReplayTransition(root, in1, timing, b1) {
		t.Fatal("restore store failed")
	}
	writeCorrupt(func(raw []byte) []byte {
		if !bytes.Contains(raw, []byte(`"ae":60000`)) {
			t.Fatal("timing field not found in fixture header")
		}
		return bytes.Replace(raw, []byte(`"ae":60000`), []byte(`"ae":60001`), 1)
	})
	if _, _, ok := loadReplayTransition(root, in1); ok {
		t.Fatal("corrupt timing metadata loaded")
	}
	if err := os.WriteFile(path, []byte("not a replay entry"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := loadReplayTransition(root, in1); ok {
		t.Fatal("corrupt header loaded")
	}
}

func TestReplayCacheEncryptedAtRest(t *testing.T) {
	in, timing, bridge := replayTestEntry(7, "A", "B")
	v := byte(11)
	for i := range bridge {
		bridge[i] = v
		v += 37
	}
	roots := []string{t.TempDir(), t.TempDir()}
	raws := make([][]byte, len(roots))
	for i, root := range roots {
		if !storeReplayTransition(root, in, timing, bridge) {
			t.Fatal("store failed")
		}
		raw, err := os.ReadFile(replayTestPath(root, in)) //nolint:gosec // fixture path inside t.TempDir()
		if err != nil {
			t.Fatal(err)
		}
		raws[i] = raw
		if bytes.Contains(raw, bridge) {
			t.Fatal("clear bridge stored at rest")
		}
		if bytes.Contains(raw, []byte(in.TailHash)) || bytes.Contains(raw, []byte(in.HeadHash)) {
			t.Fatal("window hash stored at rest")
		}
		if bytes.Contains(raw, []byte(`"cs"`)) {
			t.Fatal("redundant checksum stored at rest")
		}
		_, body, ok := loadReplayTransition(root, in)
		if !ok || !bytes.Equal(body, bridge) {
			t.Fatal("encrypted entry did not round trip")
		}
	}
	if bytes.Equal(raws[0], raws[1]) {
		t.Fatal("same PCM stored twice produced identical ciphertext")
	}
	path := replayTestPath(roots[0], in)
	raw := bytes.Replace(raws[0], []byte(`"ae":60000`), []byte(`"ae":60001`), 1)
	if bytes.Equal(raw, raws[0]) {
		t.Fatal("timing field not found in fixture header")
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil { //nolint:gosec // fixture path inside t.TempDir()
		t.Fatal(err)
	}
	if _, _, ok := loadReplayTransition(roots[0], in); ok {
		t.Fatal("modified timing header loaded")
	}
}

func TestReplayCacheEvictsOldestUntouched(t *testing.T) {
	root := t.TempDir()
	entries := make([]struct {
		in   replayKeyInput
		path string
	}, 3)
	for i := range entries {
		in, timing, bridge := replayTestEntry(byte(i+1), "A", "B")
		entries[i].in = in
		entries[i].path = replayTestPath(root, in)
		if !storeReplayTransition(root, in, timing, bridge) {
			t.Fatal("store failed")
		}
	}
	size, err := os.Stat(entries[0].path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	for i, e := range entries {
		at := now.Add(-time.Duration(3-i) * time.Hour)
		if err := os.Chtimes(e.path, at, at); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, ok := loadReplayTransition(root, entries[0].in); !ok {
		t.Fatal("touched entry did not load")
	}
	evictReplayCache(replayDir(root), 2*size.Size())
	if _, err := os.Stat(entries[1].path); !os.IsNotExist(err) {
		t.Fatalf("oldest untouched entry survived: %v", err)
	}
	if _, err := os.Stat(entries[0].path); err != nil {
		t.Fatalf("touched entry evicted: %v", err)
	}
	if _, _, ok := loadReplayTransition(root, entries[1].in); ok {
		t.Fatal("evicted entry loaded")
	}
}

func replayWrapRender(f *mixFixture) *atomic.Int32 {
	orig := f.render
	var n atomic.Int32
	f.render = func(ctx context.Context, req automix.Req) (automix.TransitionResult, error) {
		n.Add(1)
		return orig(ctx, req)
	}
	return &n
}

func replayShareCache(f *mixFixture, shared string) {
	f.p.mix.cacheDir = shared
	f.p.mix.replayHints = scanReplayHints(shared)
}

func TestReplayCacheAcrossPlayers(t *testing.T) {
	shared := t.TempDir()
	f1 := newMixFixture(t, 48000)
	replayShareCache(f1, shared)
	c1 := replayWrapRender(f1)
	f1.play(t, true)
	awaitCommit(t, f1.requests)
	f1.waitGET(t, "prefix", f1.a.streamID)
	bridge1 := f1.waitGET(t, "bridge", "")
	f1.waitGET(t, "remainder", f1.b.streamID)
	s1 := f1.waitTrack(t, "B")
	if c1.Load() != 1 || s1.Position != samplesDuration(playerResume, 48000) {
		t.Fatalf("first player: renders=%d pos=%v", c1.Load(), s1.Position)
	}
	_ = f1.p.Close()

	f2 := newMixFixture(t, 48000)
	replayShareCache(f2, shared)
	c2 := replayWrapRender(f2)
	f2.play(t, true)
	f2.waitGET(t, "prefix", f2.a.streamID)
	bridge2 := f2.waitGET(t, "bridge", "")
	f2.waitGET(t, "remainder", f2.b.streamID)
	s2 := f2.waitTrack(t, "B")
	if c2.Load() != 0 || len(f2.requests) != 0 {
		t.Fatalf("second player rerendered: renders=%d queued=%d", c2.Load(), len(f2.requests))
	}
	if !bytes.Equal(bridge1, bridge2) {
		t.Fatal("second player bridge differs")
	}
	if s2.Position != samplesDuration(playerResume, 48000) {
		t.Fatalf("second player resume: %v", s2.Position)
	}
	_ = f2.p.Close()

	f3 := newMixFixture(t, 48000)
	replayShareCache(f3, shared)
	c3 := replayWrapRender(f3)
	f3.tracks = []provider.Track{f3.tracks[0], f3.tracks[2]}
	seed := []string{"echo_out_djm", "older-1"}
	f3.p.mu.Lock()
	f3.p.mix.history = slices.Clone(seed)
	f3.p.mu.Unlock()
	f3.play(t, true)
	if r := awaitCommit(t, f3.requests); !slices.Equal(r.History, seed) {
		t.Fatalf("fresh pair request history %v", r.History)
	}
	f3.waitGET(t, "prefix", f3.a.streamID)
	f3.waitGET(t, "bridge", "")
	f3.waitGET(t, "remainder", f3.c.streamID)
	f3.waitTrack(t, "C")
	if c3.Load() != 1 {
		t.Fatalf("different pair did not render: %d", c3.Load())
	}
}

func replaySeekFixture(t *testing.T) (*mixFixture, *atomic.Int32) {
	t.Helper()
	f := newNullMixFixture(t, 48000)
	f.tracks = f.tracks[:2]
	path := filepath.Join(t.TempDir(), "bridge.wav")
	if err := os.WriteFile(path, automixWAV(f.bridge, 48000), 0o600); err != nil {
		t.Fatal(err)
	}
	f.render = func(_ context.Context, req automix.Req) (automix.TransitionResult, error) {
		return automix.TransitionResult{
			SampleRate: 48000, AStartSample: 100*1024 - 2112 + playerResidual, AEndSample: req.A.TotalSamples,
			BResumeSample: playerResume, Recipe: "echo_out_djm", BridgePath: path, BridgeFrames: len(f.bridge) / 4,
		}, nil
	}
	return f, replayWrapRender(f)
}

func waitReplayHint(t *testing.T, p *Player, cutSample int64) {
	t.Helper()
	pair := replayPairKey("A", "B")
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		p.mu.RLock()
		cut := p.mix.replayHints[pair]
		p.mu.RUnlock()
		if cut == cutSample {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("no replay hint published")
}

func TestReplayCacheSeekBeforeCut(t *testing.T) {
	f, renders := replaySeekFixture(t)
	f.play(t, true)
	awaitCommit(t, f.requests)
	waitReplayHint(t, f.p, 100*1024-2112)

	// Nonzero segment seek before the cut: rearmed gate starts at AU 48,
	// so the reported position is the absolute resume sample, not the
	// snapped segment start.
	if err := f.p.Seek(1200 * time.Millisecond); err != nil {
		t.Fatal(err)
	}
	_, segOff, ok := f.a.server.SeekTarget(f.a.streamID, 1200*time.Millisecond)
	if !ok {
		t.Fatal("seek target missing")
	}
	resume := samplesDuration(48*1024, 48000)
	if s, _ := f.p.GetState(); s.Track == nil || s.Track.ID != "A" || s.Position < resume || s.Position >= segOff {
		t.Fatalf("nonzero rearmed seek position %v, want [%v,%v)", s.Position, resume, segOff)
	}

	// Immediate repeat seek before the cut rearms again from AU 0.
	if err := f.p.Seek(0); err != nil {
		t.Fatal(err)
	}
	wantPrefix := f.a.fullADTS[:f.a.fullFrames[100].start]
	residual := f.a.pcmRange(t, 100*1024-2112, 100*1024-2112+playerResidual)
	wantBridge := automixWAV(append(bytes.Clone(residual), f.bridge...), 48000)
	sawPrefix := false
	var gotBridge []byte
	for gotBridge == nil {
		g := awaitCommit(t, f.gets)
		if g.role == "prefix" && bytes.Equal(g.data, wantPrefix) {
			sawPrefix = true
		}
		if g.role == "bridge" {
			gotBridge = g.data
		}
	}
	if !sawPrefix || !bytes.Equal(gotBridge, wantBridge) {
		t.Fatalf("seek replay: prefix=%t bridge_equal=%t", sawPrefix, bytes.Equal(gotBridge, wantBridge))
	}
	f.waitGET(t, "remainder", f.b.streamID)
	m1 := awaitCommit(t, f.sink.marks)
	m2 := awaitCommit(t, f.sink.marks)
	if m1.phase != mixBridge || m1.source != 100*1024-2112 || m2.phase != mixB || m2.source != playerResume {
		t.Fatalf("marks %+v %+v", m1, m2)
	}
	s := f.waitTrack(t, "B")
	if s.Position != samplesDuration(playerResume, 48000) || renders.Load() != 1 || len(f.requests) != 0 {
		t.Fatalf("after replay: pos=%v renders=%d queued=%d", s.Position, renders.Load(), len(f.requests))
	}
}

const replayLongCutAU = 260

func replayLongSeekFixture(t *testing.T) (*mixFixture, *atomic.Int32) {
	t.Helper()
	f := newConfiguredMixFixture(t, 48000, false, []int{100, 100, 100}, []int{33, 47})
	f.bridge = automixFixturePCM(48000/3, 48000, 550)
	path := filepath.Join(t.TempDir(), "bridge.wav")
	if err := os.WriteFile(path, automixWAV(f.bridge, 48000), 0o600); err != nil {
		t.Fatal(err)
	}
	f.render = func(_ context.Context, req automix.Req) (automix.TransitionResult, error) {
		return automix.TransitionResult{
			SampleRate: 48000, AStartSample: replayLongCutAU*1024 - 2112 + playerResidual, AEndSample: req.A.TotalSamples,
			BResumeSample: playerResume, Recipe: "echo_out_djm", BridgePath: path, BridgeFrames: len(f.bridge) / 4,
		}, nil
	}
	return f, replayWrapRender(f)
}

func TestReplayCacheSeekBeforeRenderCompletes(t *testing.T) {
	shared := t.TempDir()
	f1, _ := replayLongSeekFixture(t)
	replayShareCache(f1, shared)
	f1.play(t, true)
	awaitCommit(t, f1.requests)
	f1.waitGET(t, "prefix", f1.a.streamID)
	f1.waitGET(t, "bridge", "")
	f1.waitGET(t, "remainder", f1.b.streamID)
	f1.waitTrack(t, "B")
	_ = f1.p.Close()

	f2, renders := replayLongSeekFixture(t)
	replayShareCache(f2, shared)
	f2.play(t, true)
	f2.waitTrack(t, "A")
	// Fresh player, hint from the init scan only: seek nonzero before this
	// player's render completes.
	if err := f2.p.Seek(2200 * time.Millisecond); err != nil {
		t.Fatal(err)
	}
	wantPrefix := f2.a.fullADTS[f2.a.fullFrames[98].start:f2.a.fullFrames[replayLongCutAU].start]
	residual := f2.a.pcmRange(t, replayLongCutAU*1024-2112, replayLongCutAU*1024-2112+playerResidual)
	wantBridge := automixWAV(append(bytes.Clone(residual), f2.bridge...), 48000)
	sawPrefix := false
	var gotBridge []byte
	for gotBridge == nil {
		g := awaitCommit(t, f2.gets)
		if g.role == "prefix" && bytes.Equal(g.data, wantPrefix) {
			sawPrefix = true
		}
		if g.role == "bridge" {
			gotBridge = g.data
		}
	}
	if !sawPrefix || !bytes.Equal(gotBridge, wantBridge) {
		t.Fatalf("fresh seek replay: prefix=%t bridge_equal=%t", sawPrefix, bytes.Equal(gotBridge, wantBridge))
	}
	f2.waitGET(t, "remainder", f2.b.streamID)
	m1 := awaitCommit(t, f2.sink.marks)
	if m1.phase != mixBridge || m1.source != (replayLongCutAU-98)*1024-2112 {
		t.Fatalf("bridge mark %+v", m1)
	}
	cutDur := samplesDuration(replayLongCutAU*1024-2112, 48000)
	if s, _ := f2.p.GetState(); s.Position < cutDur || s.Position > cutDur+600*time.Millisecond {
		t.Fatalf("absolute clock at bridge: pos=%v want [%v,+600ms]", s.Position, cutDur)
	}
	m2 := awaitCommit(t, f2.sink.marks)
	if m2.phase != mixB || m2.source != playerResume {
		t.Fatalf("B mark %+v", m2)
	}
	s := f2.waitTrack(t, "B")
	if s.Position != samplesDuration(playerResume, 48000) || renders.Load() != 0 || len(f2.requests) != 0 {
		t.Fatalf("after fresh replay: pos=%v renders=%d queued=%d", s.Position, renders.Load(), len(f2.requests))
	}
}

func TestReplayCacheDisarmedSeekServesOrdinary(t *testing.T) {
	f := newMixFixture(t, 48000)
	p := f.p
	p.mu.Lock()
	p.state.Track = &f.tracks[0]
	p.nextPrep = &preparedNext{track: f.tracks[1]}
	p.mix.enabled = true
	p.mix.replayHints[replayPairKey("A", "B")] = 130*1024 - 2112
	input, _ := p.seekRearmLocked(f.a.streamID, f.a.url, 1, 1200*time.Millisecond)
	p.mu.Unlock()
	if input == nil {
		t.Fatal("seek rearm returned no gate")
	}
	defer input.release()
	input.gate.Disarm()
	req := httptest.NewRequest("GET", input.gate.uri, nil)
	req.RemoteAddr = "127.0.0.1:1234"
	rec := httptest.NewRecorder()
	f.a.server.handleStream(rec, req)
	if rec.Code != 200 {
		t.Fatalf("disarmed seek status = %d", rec.Code)
	}
	if want := f.a.fullADTS[f.a.fullFrames[48].start:]; !bytes.Equal(rec.Body.Bytes(), want) {
		t.Fatal("disarmed nonzero seek did not serve ordinary audio from the AU skip")
	}
}

func TestReplayCacheSeekPastActualCutUsesOrdinary(t *testing.T) {
	f := newConfiguredMixFixture(t, 48000, false, []int{100, 200}, []int{33, 47})
	f.bridge = automixFixturePCM(48000/3, 48000, 550)
	path := filepath.Join(t.TempDir(), "bridge.wav")
	if err := os.WriteFile(path, automixWAV(f.bridge, 48000), 0o600); err != nil {
		t.Fatal(err)
	}
	f.render = func(_ context.Context, req automix.Req) (automix.TransitionResult, error) {
		return automix.TransitionResult{
			SampleRate: 48000, AStartSample: 260*1024 - 2112 + playerResidual, AEndSample: req.A.TotalSamples,
			BResumeSample: playerResume, Recipe: "echo_out_djm", BridgePath: path, BridgeFrames: len(f.bridge) / 4,
		}, nil
	}
	f.play(t, true)
	awaitCommit(t, f.requests)
	waitReplayHint(t, f.p, 260*1024-2112)
	in, tm, body := replayTestEntry(3, "A", "B")
	in.ARend, in.BRend = "aac-lc-48000-128", "aac-lc-48000-128"
	in.TailTotal = 300*1024 - 2112
	in.TailFrame = int(in.TailTotal - in.TailStart)
	tm.AStart, tm.AEnd = 290*1024-2112, in.TailTotal
	if !storeReplayTransition(f.p.mix.cacheDir, in, tm, body) {
		t.Fatal("store later variant")
	}
	f.p.mu.Lock()
	f.p.mix.replayHints = scanReplayHints(f.p.mix.cacheDir)
	f.p.mu.Unlock()
	if err := f.p.Seek(5600 * time.Millisecond); err != nil {
		t.Fatal(err)
	}
	f.p.mu.RLock()
	m := f.p.mix.active
	f.p.mu.RUnlock()
	if m == nil {
		return // ordinary fallback without arming is also correct
	}
	select {
	case <-m.gate.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("rearmed gate never finished")
	}
	if _, won := m.gate.outcome(); won {
		t.Fatal("seek past the verified AU260 cut staged a bridge from the AU290 hint")
	}
	f.waitTrack(t, "B")
	if len(f.sink.marks) != 0 {
		t.Fatalf("past-cut seek bridged: marks=%d", len(f.sink.marks))
	}
}

func TestReplayCacheNearCutSeekCarriesPlan(t *testing.T) {
	f, renders := replayLongSeekFixture(t)
	f.play(t, true)
	awaitCommit(t, f.requests)
	waitReplayHint(t, f.p, replayLongCutAU*1024-2112)
	f.p.mu.RLock()
	old := f.p.mix.active.gate
	f.p.mu.RUnlock()
	plan, published := old.Committed()
	_ = plan
	if _, ok := old.Published(); !ok && !published {
		// The render may still be publishing; the hint is recorded only
		// after publication, so the plan must already be present.
		t.Fatal("no published plan to carry forward")
	}
	if err := f.p.Seek(4500 * time.Millisecond); err != nil {
		t.Fatal(err)
	}
	f.p.mu.RLock()
	m := f.p.mix.active
	f.p.mu.RUnlock()
	if m == nil {
		t.Fatal("near-cut seek lost the mix")
	}
	select {
	case <-m.gate.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("carried gate never staged")
	}
	if _, won := m.gate.outcome(); !won {
		t.Fatal("ready plan was lost on a seek within the read-ahead window")
	}
	wantPrefix := f.a.fullADTS[f.a.fullFrames[198].start:f.a.fullFrames[replayLongCutAU].start]
	residual := f.a.pcmRange(t, replayLongCutAU*1024-2112, replayLongCutAU*1024-2112+playerResidual)
	wantBridge := automixWAV(append(bytes.Clone(residual), f.bridge...), 48000)
	sawPrefix := false
	var gotBridge []byte
	for gotBridge == nil {
		g := awaitCommit(t, f.gets)
		if g.role == "prefix" && bytes.Equal(g.data, wantPrefix) {
			sawPrefix = true
		}
		if g.role == "bridge" {
			gotBridge = g.data
		}
	}
	if !sawPrefix || !bytes.Equal(gotBridge, wantBridge) {
		t.Fatalf("carried replay: prefix=%t bridge_equal=%t", sawPrefix, bytes.Equal(gotBridge, wantBridge))
	}
	f.waitGET(t, "remainder", f.b.streamID)
	m1 := awaitCommit(t, f.sink.marks)
	m2 := awaitCommit(t, f.sink.marks)
	if m1.phase != mixBridge || m1.source != (replayLongCutAU-198)*1024-2112 || m2.phase != mixB || m2.source != playerResume {
		t.Fatalf("marks %+v %+v", m1, m2)
	}
	s := f.waitTrack(t, "B")
	if s.Position != samplesDuration(playerResume, 48000) || renders.Load() != 1 {
		t.Fatalf("after carried replay: pos=%v renders=%d", s.Position, renders.Load())
	}
}

func TestReplayCachePausedSeekReplays(t *testing.T) {
	f, renders := replayLongSeekFixture(t)
	f.play(t, true)
	awaitCommit(t, f.requests)
	waitReplayHint(t, f.p, replayLongCutAU*1024-2112)
	if err := f.p.Pause(); err != nil {
		t.Fatal(err)
	}
	if err := f.p.Seek(time.Second); err != nil {
		t.Fatal(err)
	}
	if s, _ := f.p.GetState(); s.Playing {
		t.Fatal("paused seek started playback")
	}
	time.Sleep(300 * time.Millisecond)
	if len(f.sink.marks) != 0 {
		t.Fatal("paused seek presented a bridge without Play")
	}
	if err := f.p.Play(); err != nil {
		t.Fatal(err)
	}
	sawBridge := false
	for !sawBridge {
		if g := awaitCommit(t, f.gets); g.role == "bridge" {
			sawBridge = true
		}
	}
	f.waitGET(t, "remainder", f.b.streamID)
	m1 := awaitCommit(t, f.sink.marks)
	m2 := awaitCommit(t, f.sink.marks)
	if m1.phase != mixBridge || m2.phase != mixB || m2.source != playerResume {
		t.Fatalf("marks %+v %+v", m1, m2)
	}
	s := f.waitTrack(t, "B")
	if s.Position != samplesDuration(playerResume, 48000) || renders.Load() != 1 {
		t.Fatalf("after paused replay: pos=%v renders=%d", s.Position, renders.Load())
	}
}

func TestReplayCacheStaleTempReclaimedAndPrivateDir(t *testing.T) {
	root := t.TempDir()
	dir := replayDir(root)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	stale, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stale.Write(make([]byte, 1024)); err != nil {
		t.Fatal(err)
	}
	staleName := stale.Name()
	if err := stale.Close(); err != nil {
		t.Fatal(err)
	}
	fresh, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fresh.Write(make([]byte, 512)); err != nil {
		t.Fatal(err)
	}
	freshName := fresh.Name()
	if err := fresh.Close(); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(staleName, old, old); err != nil {
		t.Fatal(err)
	}
	in, timing, body := replayTestEntry(5, "A", "B")
	if !storeReplayTransition(root, in, timing, body) {
		t.Fatal("store failed")
	}
	if _, err := os.Stat(staleName); !os.IsNotExist(err) {
		t.Fatalf("stale owned temp survived: %v", err)
	}
	if _, err := os.Stat(freshName); err != nil {
		t.Fatalf("live temp was reclaimed: %v", err)
	}
	if _, _, ok := loadReplayTransition(root, in); !ok {
		t.Fatal("private entry did not load")
	}
	if err := os.Chmod(dir, 0o755); err != nil { //nolint:gosec // intentionally insecure fixture dir
		t.Fatal(err)
	}
	in2, timing2, body2 := replayTestEntry(6, "A", "B")
	if storeReplayTransition(root, in2, timing2, body2) {
		t.Fatal("store accepted a public transitions dir")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if _, _, ok := parseReplayName(e.Name()); ok && e.Name() == replayFileName(replayPairKey(in2.AID, in2.BID), replayKey(in2)) {
			t.Fatal("insecure dir gained a new entry")
		}
	}
	if _, _, ok := loadReplayTransition(root, in); ok {
		t.Fatal("load accepted a public transitions dir")
	}
	if hints := scanReplayHints(root); len(hints) != 0 {
		t.Fatalf("scan accepted a public transitions dir: %v", hints)
	}
}

func TestReplayCacheSeekAfterCut(t *testing.T) {
	f, renders := replaySeekFixture(t)
	f.play(t, true)
	awaitCommit(t, f.requests)
	waitReplayHint(t, f.p, 100*1024-2112)
	_, off, ok := f.a.server.SeekTarget(f.a.streamID, 3*time.Second)
	if !ok {
		t.Fatal("seek target missing")
	}
	if err := f.p.Seek(3 * time.Second); err != nil {
		t.Fatal(err)
	}
	if s, _ := f.p.GetState(); s.Track == nil || s.Track.ID != "A" || s.Position < off || s.Position > off+500*time.Millisecond {
		t.Fatalf("past-cut seek state: %+v off=%v", s.Track, off)
	}
	want := bytes.Join(f.a.adts[2:], nil)
	gotSeek := false
	for !gotSeek {
		g := awaitCommit(t, f.gets)
		if g.role == "seek:2" {
			if !bytes.Equal(g.data, want) {
				t.Fatal("past-cut seek served wrong audio")
			}
			gotSeek = true
		}
	}
	f.waitTrack(t, "B")
	if len(f.sink.marks) != 0 || renders.Load() != 1 {
		t.Fatalf("past-cut seek bridged: marks=%d renders=%d", len(f.sink.marks), renders.Load())
	}
}
