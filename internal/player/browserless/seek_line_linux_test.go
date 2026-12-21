//go:build linux && cgo

package browserless

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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

func seekLineMarkerPCM(rate, frames, base, spacing int) []byte {
	pcm := make([]byte, frames*4)
	var phase float64
	for i := range frames {
		freq := base + (i/rate)*spacing
		phase += 2 * math.Pi * float64(freq) / float64(rate)
		v := int16(math.Sin(phase) * 0.18 * 32767)
		binary.LittleEndian.PutUint16(pcm[i*4:], uint16(v))   //nolint:gosec // PCM bit pattern
		binary.LittleEndian.PutUint16(pcm[i*4+2:], uint16(v)) //nolint:gosec // PCM bit pattern
	}
	return pcm
}

func newSeekLineSource(t *testing.T, server *StreamServer, rate int, groups []int, base, spacing int, id string) *automixWindowFixture {
	t.Helper()
	var totalAUs int
	for _, n := range groups {
		totalAUs += n
	}
	adts := automixFixtureEncode(t, seekLineMarkerPCM(rate, (totalAUs-1)*automixFramesPerAU, base, spacing), rate)
	frames, err := parseAutomixADTS(adts, rate)
	if err != nil {
		t.Fatalf("parse marker ADTS: %v", err)
	}
	if len(frames) != totalAUs {
		t.Fatalf("marker ADTS has %d AUs, want %d", len(frames), totalAUs)
	}
	f := &automixWindowFixture{
		adts:       make([][]byte, len(groups)),
		hits:       make([]atomic.Int32, len(groups)),
		fullADTS:   adts,
		fullFrames: frames,
		rate:       rate,
	}
	pos := 0
	for i, n := range groups {
		f.adts[i] = bytes.Clone(adts[frames[pos].start:frames[pos+n-1].end])
		f.segments = append(f.segments, segmentRef{uri: fmt.Sprintf("seg%d.aac", i), duration: float64(n*automixFramesPerAU) / float64(rate)})
		pos += n
	}
	f.upstream = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for i := range f.adts {
			if r.URL.Path == fmt.Sprintf("/seg%d.aac", i) {
				f.hits[i].Add(1)
				_, _ = w.Write(f.adts[i])
				return
			}
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(f.upstream.Close)

	var totalSeconds float64
	for _, seg := range f.segments {
		totalSeconds += seg.duration
	}
	f.duration = time.Duration(totalSeconds * float64(time.Second))
	f.streamID = fmt.Sprintf("seekline-%s-%d", id, automixFixtureSeq.Add(1))
	st := &trackStream{
		trackID:   f.streamID,
		baseURI:   f.upstream.URL + "/",
		segments:  append([]segmentRef(nil), f.segments...),
		totalDur:  f.duration,
		createdAt: time.Now(),
	}
	st.setAudioConfig(fixtureAACInit(t, rate), true)
	server.mu.Lock()
	server.streams[f.streamID] = st
	server.mu.Unlock()
	f.server = server
	f.url = fmt.Sprintf("http://127.0.0.1:%d/stream/%s/%s.aac", server.port, f.streamID, server.authToken)
	f.decoded = automixFixtureDecode(t, adts, rate)
	f.totalSamples = int64(totalAUs*automixFramesPerAU - automixEncoderTrim)
	return f
}

type seekLineFixture struct {
	*mixFixture
	events, pcmPath string
	wrap            *seekLineGateSink
}

type seekLineGateSink struct {
	*observedSink
	refusePlain atomic.Bool
	refuseMix   atomic.Bool
}

func (s *seekLineGateSink) PlaySeekLine(uri string, paused bool) bool {
	if s.refusePlain.Load() {
		return false
	}
	return s.observedSink.PlaySeekLine(uri, paused)
}

func (s *seekLineGateSink) PlaySeekLineAutoMixA(uri string, generation uint64, paused bool) bool {
	if s.refuseMix.Load() {
		return false
	}
	return s.observedSink.PlaySeekLineAutoMixA(uri, generation, paused)
}

func newSeekLineFixture(t *testing.T, enabled bool, groupsA, groupsB []int, cutAU int) *seekLineFixture {
	t.Helper()
	const rate = 44100
	if os.Getenv("AUX_NULL_AUDIO") != "1" {
		t.Setenv("AUX_NULL_AUDIO", "1")
	}
	server, err := NewStreamServer(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close() })
	server.decrypt = func(segData []byte, _ *trackStream) ([]byte, error) { return segData, nil }

	a := newSeekLineSource(t, server, rate, groupsA, 180, 37, "A")
	b := newSeekLineSource(t, server, rate, groupsB, 160, 41, "B")
	sink, err := newAudioSink()
	if err != nil {
		t.Fatal(err)
	}
	observed := &observedSink{linuxSink: sink.(linuxSink), starts: make(chan string, 32), positions: make(chan time.Duration, 128), marks: make(chan mixBoundary, 12)}
	dir := t.TempDir()
	events, pcmPath := filepath.Join(dir, "events"), filepath.Join(dir, "pcm")
	if !observed.RecordTestHandoffs(events, pcmPath) {
		t.Fatal("clocked PCM recorder unavailable")
	}
	p := &Player{cfg: &config.Config{AutoMix: enabled, AutoMixCacheDir: t.TempDir()}, streamer: server, sink: observed, doneCh: make(chan struct{}), state: player.State{Volume: 1, Bitrate: 256}}
	f := &seekLineFixture{mixFixture: &mixFixture{
		p: p, sink: observed, a: a, b: b, gets: make(chan playerGET, 50), requests: make(chan automix.Req, 12),
		sources: map[string]*automixWindowFixture{"A": a, "B": b},
	}, events: events, pcmPath: pcmPath}
	f.tracks = []provider.Track{
		{ID: "A", CatalogID: "A", Title: "A", Duration: a.duration + time.Second},
		{ID: "B", CatalogID: "B", Title: "B", Duration: b.duration + time.Second},
	}
	bridgePath := filepath.Join(t.TempDir(), "bridge.wav")
	bridge := automixFixturePCM(rate/3, rate, 550)
	if err := os.WriteFile(bridgePath, automixWAV(bridge, rate), 0o600); err != nil {
		t.Fatal(err)
	}
	f.render = func(_ context.Context, req automix.Req) (automix.TransitionResult, error) {
		return automix.TransitionResult{
			SampleRate: rate, AStartSample: int64(cutAU)*automixFramesPerAU - automixEncoderTrim + playerResidual,
			AEndSample: req.A.TotalSamples, BResumeSample: playerResume, Recipe: "echo_out_djm",
			BridgePath: bridgePath, BridgeFrames: len(bridge) / 4,
		}, nil
	}
	p.prepare = func(_ context.Context, id string, _ bool) (string, time.Duration, error) {
		s, ok := f.sources[id]
		if !ok {
			return "", 0, errors.New("unknown seekline source")
		}
		return s.url, s.duration, nil
	}
	p.startPlayback(mixEngine{
		preflight: func(ctx context.Context) automix.Availability {
			f.probes.Add(1)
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

func (f *seekLineFixture) wrapSink() *seekLineGateSink {
	f.wrap = &seekLineGateSink{observedSink: f.sink}
	f.p.sink = f.wrap
	return f.wrap
}

func (f *seekLineFixture) play(t *testing.T, enabled bool) player.State {
	t.Helper()
	if enabled {
		if !f.p.AutoMixSupported() {
			t.Fatal("clocked Gst AutoMix sink unavailable")
		}
		f.p.SetAutoMixEnabled(true)
	}
	if err := f.p.SetQueueTracks(f.tracks); err != nil {
		t.Fatal(err)
	}
	return f.waitTrack(t, "A")
}

func (f *seekLineFixture) waitPosition(t *testing.T, min time.Duration) player.State {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		s, _ := f.p.GetState()
		if s.Playing && s.Position >= min {
			return *s
		}
		time.Sleep(40 * time.Millisecond)
	}
	s, _ := f.p.GetState()
	t.Fatalf("position %v (playing=%t track=%v), want >= %v", s.Position, s.Playing, s.Track, min)
	return *s
}

// waitSeekPresented waits for a playing line jump's first presented
// samples to become the confirmed position near the target.
func (f *seekLineFixture) waitSeekPresented(t *testing.T, target time.Duration) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		s, _ := f.p.GetState()
		if s.Playing && s.Position >= target && s.Position <= target+2500*time.Millisecond {
			return
		}
		time.Sleep(40 * time.Millisecond)
	}
	s, _ := f.p.GetState()
	t.Fatalf("seek to %v never presented: position %v playing=%t", target, s.Position, s.Playing)
}

func (f *seekLineFixture) waitMixReady(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		f.p.mu.RLock()
		ready := f.p.mix.readiness == mixReady
		f.p.mu.RUnlock()
		if ready {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("mix readiness never became ready")
}

// pcmFrames counts presented frames from the recorder event rows alone:
// while the sink is playing its PCM bytes can land before the matching
// event row, which recordings surfaces as a fatal unaccounted-bytes
// error, and the byte size depends on the sink sample format.
func (f *seekLineFixture) pcmFrames() int {
	rows, err := os.ReadFile(f.events)
	if err != nil {
		return 0
	}
	total := 0
	for row := range strings.SplitSeq(strings.TrimSpace(string(rows)), "\n") {
		if !strings.HasPrefix(row, "pcm ") {
			continue
		}
		var id, bpf, size int
		var format string
		var pts, dur, start, base, at int64
		var rate int
		if _, err := fmt.Sscanf(row, "pcm %d %s %d %d %d %d %d %d %d %d", &id, &format, &rate, &bpf, &size, &pts, &dur, &start, &base, &at); err != nil || bpf <= 0 {
			break
		}
		total += size / bpf
	}
	return total
}

func (f *seekLineFixture) recordings(t *testing.T) [][]int16 {
	t.Helper()
	rowsData, err := os.ReadFile(f.events)
	if err != nil {
		t.Fatal(err)
	}
	pcm, err := os.ReadFile(f.pcmPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(rowsData)) == "" {
		if len(pcm) != 0 {
			t.Fatalf("%d unaccounted PCM bytes with no events", len(pcm))
		}
		return nil
	}
	var streams [][]int16
	for row := range strings.SplitSeq(strings.TrimSpace(string(rowsData)), "\n") {
		if !strings.HasPrefix(row, "pcm ") {
			continue
		}
		var id, bpf, size int
		var format string
		var pts, dur, start, base, at int64
		var rate int
		if _, err := fmt.Sscanf(row, "pcm %d %s %d %d %d %d %d %d %d %d", &id, &format, &rate, &bpf, &size, &pts, &dur, &start, &base, &at); err != nil {
			t.Fatalf("bad recorder row %q: %v", row, err)
		}
		if id < 1 || size <= 0 || size > len(pcm) {
			t.Fatalf("invalid handoff %s", row)
		}
		for len(streams) < id {
			streams = append(streams, nil)
		}
		chunk := pcm[:size]
		pcm = pcm[size:]
		switch {
		case format == "S16LE" && bpf == 4:
			for i := 0; i+3 < len(chunk); i += 4 {
				streams[id-1] = append(streams[id-1], int16(binary.LittleEndian.Uint16(chunk[i:]))) //nolint:gosec // signed PCM bits
			}
		case format == "F32LE" && bpf == 8:
			for i := 0; i+7 < len(chunk); i += 8 {
				v := float64(math.Float32frombits(binary.LittleEndian.Uint32(chunk[i:]))) * 32768
				streams[id-1] = append(streams[id-1], int16(v))
			}
		default:
			t.Fatalf("unexpected sink format %s bpf %d", format, bpf)
		}
	}
	if len(pcm) != 0 {
		t.Fatalf("%d unaccounted PCM bytes", len(pcm))
	}
	return streams
}

func seekLineMatchPresented(t *testing.T, presented, reference []int16, rate int, target time.Duration) {
	t.Helper()
	const skip = 1024
	const window = 4096
	if len(presented) < skip+window {
		t.Fatalf("presented %d frames, want at least %d", len(presented), skip+window)
	}
	got, bestErr := seekLineFindMatch(presented, reference, rate, target)
	t.Logf("presented match at %v (meanAbs %.2f), target %v", got, bestErr, target)
	if bestErr > 80 {
		t.Fatalf("presented audio does not match continuous reference (meanAbs %.2f at %v)", bestErr, got)
	}
	if got < target-300*time.Millisecond || got > target+300*time.Millisecond {
		t.Fatalf("presented at %v, want %v ±300ms", got, target)
	}
}

// seekLineFindMatch locates the presented audio nearest the continuous
// reference at target. It never fails the test, so callers can probe
// candidate recorder streams in order.
func seekLineFindMatch(presented, reference []int16, rate int, target time.Duration) (time.Duration, float64) {
	const skip = 1024
	const window = 4096
	if len(presented) < skip+window {
		return 0, math.MaxFloat64
	}
	starts := []int{skip}
	if second := skip + rate; second+window <= len(presented) {
		starts = append(starts, second)
	}
	span := 0
	for _, s := range starts {
		span = max(span, s+window)
	}
	ref := reference
	if len(ref) < span {
		return 0, math.MaxFloat64
	}
	meanAbs := func(refStart, step int) float64 {
		var sum float64
		n := 0
		for _, ps := range starts {
			for i := 0; i < window; i += step {
				j := refStart + (ps - skip) + i
				if j < 0 || j >= len(ref) {
					return math.MaxFloat64
				}
				sum += math.Abs(float64(presented[ps+i]) - float64(ref[j]))
				n++
			}
		}
		return sum / float64(n)
	}
	expected := int(int64(target)*int64(rate)/int64(time.Second)) + automixEncoderTrim + skip
	best, bestErr := expected, meanAbs(expected, 1)
	lo := max(0, expected-rate*350/1000)
	hi := min(len(ref)-span, expected+rate*350/1000)
	for start := lo; start <= hi; start++ {
		if err := meanAbs(start, 4); err < bestErr {
			if full := meanAbs(start, 1); full < bestErr {
				best, bestErr = start, full
			}
		}
	}
	got := time.Duration(int64(best)-skip-automixEncoderTrim) * time.Second / time.Duration(rate)
	return got, bestErr
}

// seekLineMatchInOrder verifies each target against the first recorder
// stream that presents it, in order. A stream may also carry B after a
// gapless transition, and the initial playback shares the first stream.
func seekLineMatchInOrder(t *testing.T, streams [][]int16, ref []int16, rate int, targets []time.Duration) {
	t.Helper()
	if len(streams) < len(targets) {
		t.Fatalf("recorded %d streams, want at least %d", len(streams), len(targets))
	}
	idx := 0
	for _, target := range targets {
		found := false
		for ; idx < len(streams); idx++ {
			got, bestErr := seekLineFindMatch(streams[idx], ref, rate, target)
			if bestErr <= 80 && got >= target-300*time.Millisecond && got <= target+300*time.Millisecond {
				found = true
				idx++
				break
			}
		}
		if !found {
			t.Fatalf("no recorded stream presents %v", target)
		}
	}
}

func seekLineRef(decoded []byte) []int16 {
	frames := len(decoded) / 4
	out := make([]int16, frames)
	for i := range frames {
		out[i] = int16(binary.LittleEndian.Uint16(decoded[i*4:])) //nolint:gosec // signed PCM bits
	}
	return out
}

func (f *seekLineFixture) assertQueue(t *testing.T, id string, idx int) {
	t.Helper()
	q := f.p.Queue()
	if len(q) != 2 || q[0].ID != "A" || q[1].ID != "B" {
		t.Fatalf("queue changed: %+v", q)
	}
	if got := f.p.QueueIndex(); got != idx {
		t.Fatalf("queue index %d, want %d", got, idx)
	}
	s, _ := f.p.GetState()
	if s.Track == nil || s.Track.ID != id {
		t.Fatalf("track %v, want %s", s.Track, id)
	}
}

func TestSeekLineOrdinaryJumps(t *testing.T) {
	f := newSeekLineFixture(t, false, []int{258, 258, 258, 258}, []int{100, 100}, 900)
	initial := f.play(t, false)
	gen := initial.Generation
	if gen == 0 {
		t.Fatal("generation not stamped on track start")
	}
	ref := seekLineRef(f.a.decoded)
	// The 21s target sits in the last segment: with B already staged the
	// gapless transition can promote B while A's tail still presents, so it
	// runs last and is verified from the recorded audio after B starts.
	targets := []time.Duration{4 * time.Second, 14 * time.Second, 17950 * time.Millisecond, 21 * time.Second}
	for _, target := range targets[:len(targets)-1] {
		if err := f.p.SeekLine(gen, target); err != nil {
			t.Fatalf("SeekLine(%v): %v", target, err)
		}
		if s, _ := f.p.GetState(); s.Generation != gen {
			t.Fatalf("generation changed on SeekLine: %d, want %d", s.Generation, gen)
		}
		f.waitSeekPresented(t, target)
		f.waitPosition(t, target+1300*time.Millisecond)
	}
	last := targets[len(targets)-1]
	if err := f.p.SeekLine(gen, last); err != nil {
		t.Fatalf("SeekLine(%v): %v", last, err)
	}
	f.waitTrack(t, "B")
	_ = f.p.Pause()
	time.Sleep(200 * time.Millisecond)
	f.assertQueue(t, "B", 1)
	streams := f.recordings(t)
	seekLineMatchInOrder(t, streams, ref, f.a.rate, targets)
}

func TestSeekLinePausedSilenceAndResume(t *testing.T) {
	f := newSeekLineFixture(t, false, []int{258, 258, 258, 258}, []int{100, 100}, 900)
	initial := f.play(t, false)
	gen := initial.Generation
	if err := f.p.SeekLine(gen, 4*time.Second); err != nil {
		t.Fatal(err)
	}
	f.waitPosition(t, 4800*time.Millisecond)
	_ = f.p.Pause()
	time.Sleep(300 * time.Millisecond)
	before := f.recordings(t)
	var beforeFrames int
	for _, s := range before {
		beforeFrames += len(s)
	}
	pausedState, _ := f.p.GetState()
	pausedPos := pausedState.Position
	if err := f.p.SeekLine(gen, 14*time.Second); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if s, _ := f.p.GetState(); s.Playing || s.Position != pausedPos || s.Generation != gen {
		t.Fatalf("paused seek state %+v, want still paused at confirmed %v gen %d (no provisional target)", s, pausedPos, gen)
	}
	pcmInfo, err := os.Stat(f.pcmPath)
	if err != nil {
		t.Fatal(err)
	}
	packed := pcmInfo.Size()
	for range 10 {
		time.Sleep(time.Second)
		info, err := os.Stat(f.pcmPath)
		if err != nil {
			t.Fatal(err)
		}
		if info.Size() != packed {
			t.Fatalf("paused jump delivered samples: pcm %d -> %d bytes", packed, info.Size())
		}
	}
	mid := f.recordings(t)
	var midFrames int
	for _, s := range mid {
		midFrames += len(s)
	}
	if midFrames != beforeFrames {
		t.Fatalf("paused jump presented frames %d -> %d", beforeFrames, midFrames)
	}
	if s, _ := f.p.GetState(); s.Playing || s.Position != pausedPos {
		t.Fatalf("paused state drifted: %+v, want confirmed %v", s, pausedPos)
	}
	_ = f.p.Play()
	f.waitPosition(t, 14*time.Second+1300*time.Millisecond)
	_ = f.p.Pause()
	streams := f.recordings(t)
	seekLineMatchPresented(t, streams[len(streams)-1], seekLineRef(f.a.decoded), f.a.rate, 14*time.Second)
	f.assertQueue(t, "A", 0)
}

func TestSeekLineRejectedOpenRetryAndMissingStream(t *testing.T) {
	f := newSeekLineFixture(t, false, []int{258, 258, 258, 258}, []int{100, 100}, 900)
	wrap := f.wrapSink()
	initial := f.play(t, false)
	gen := initial.Generation
	if err := f.p.SeekLine(gen, 4*time.Second); err != nil {
		t.Fatal(err)
	}
	f.waitPosition(t, 4800*time.Millisecond)
	_ = f.p.Pause()
	time.Sleep(200 * time.Millisecond)
	before, _ := f.p.GetState()

	wrap.refusePlain.Store(true)
	if err := f.p.SeekLine(gen, 14*time.Second); !errors.Is(err, ErrSeekLineRejected) {
		t.Fatalf("rejected open err = %v, want ErrSeekLineRejected", err)
	}
	if s, _ := f.p.GetState(); s.Position != before.Position || s.Playing || s.Generation != gen || s.Track == nil || s.Track.ID != "A" {
		t.Fatalf("rejected open fabricated state: before pos %v, now %+v", before.Position, s)
	}
	wrap.refusePlain.Store(false)
	if err := f.p.SeekLine(gen, 14*time.Second); err != nil {
		t.Fatalf("retry after rejected open: %v", err)
	}
	if s, _ := f.p.GetState(); s.Position != before.Position {
		t.Fatalf("retry position %v, want confirmed %v until presentation", s.Position, before.Position)
	}
	_ = f.p.Play()
	f.waitPosition(t, 14*time.Second+1300*time.Millisecond)
	_ = f.p.Pause()
	streams := f.recordings(t)
	seekLineMatchPresented(t, streams[len(streams)-1], seekLineRef(f.a.decoded), f.a.rate, 14*time.Second)

	if err := f.p.SeekLine(gen+99, 10*time.Second); !errors.Is(err, ErrSeekLineStaleGeneration) {
		t.Fatalf("stale generation err = %v", err)
	}
	if err := f.p.SeekLine(0, 10*time.Second); !errors.Is(err, ErrSeekLineStaleGeneration) {
		t.Fatalf("zero generation err = %v", err)
	}

	f.p.mu.Lock()
	savedID, savedURL := f.p.curStream, f.p.curStreamURL
	f.p.curStream, f.p.curStreamURL = "", ""
	f.p.mu.Unlock()
	posBefore, _ := f.p.GetState()
	if err := f.p.SeekLine(gen, 17950*time.Millisecond); !errors.Is(err, ErrSeekLineNoStream) {
		t.Fatalf("missing stream err = %v", err)
	}
	if s, _ := f.p.GetState(); s.Position != posBefore.Position || s.Generation != gen {
		t.Fatalf("missing stream fabricated state: %+v", s)
	}
	f.p.mu.Lock()
	f.p.curStream, f.p.curStreamURL = savedID, savedURL
	f.p.mu.Unlock()
	if err := f.p.SeekLine(gen, 17950*time.Millisecond); err != nil {
		t.Fatalf("retry after missing stream: %v", err)
	}
	_ = f.p.Play()
	f.waitPosition(t, 17950*time.Millisecond+1300*time.Millisecond)
	_ = f.p.Pause()
	streams = f.recordings(t)
	seekLineMatchPresented(t, streams[len(streams)-1], seekLineRef(f.a.decoded), f.a.rate, 17950*time.Millisecond)
	f.assertQueue(t, "A", 0)
}

func TestSeekLineAutoMixRearm(t *testing.T) {
	const cutAU = 900
	f := newSeekLineFixture(t, true, []int{258, 258, 258, 258}, []int{100, 100}, cutAU)
	initial := f.play(t, true)
	f.waitMixReady(t)
	gen := initial.Generation
	f.p.recordReplayHint(replayPairKey("A", "B"), cutAU*automixFramesPerAU-automixEncoderTrim)
	if err := f.p.SeekLine(gen, 14*time.Second); err != nil {
		t.Fatal(err)
	}
	f.p.mu.RLock()
	active := f.p.mix.active
	f.p.mu.RUnlock()
	if active == nil {
		t.Fatal("eligible AutoMix rearm did not arm a gate")
	}
	f.waitPosition(t, 14*time.Second+1300*time.Millisecond)
	_ = f.p.Pause()
	streams := f.recordings(t)
	seekLineMatchPresented(t, streams[len(streams)-1], seekLineRef(f.a.decoded), f.a.rate, 14*time.Second)
	f.assertQueue(t, "A", 0)
	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		f.p.mu.RLock()
		whole := f.p.mix.active != nil && f.p.mix.active.whole != nil
		f.p.mu.RUnlock()
		if whole {
			return
		}
		time.Sleep(40 * time.Millisecond)
	}
	t.Fatal("rearmed gate never staged B whole candidate")
}

func TestSeekLineRefusedRearmFallsBackOrdinary(t *testing.T) {
	const cutAU = 900
	f := newSeekLineFixture(t, true, []int{258, 258, 258, 258}, []int{100, 100}, cutAU)
	wrap := f.wrapSink()
	wrap.refuseMix.Store(true)
	initial := f.play(t, true)
	f.waitMixReady(t)
	gen := initial.Generation
	f.p.recordReplayHint(replayPairKey("A", "B"), cutAU*automixFramesPerAU-automixEncoderTrim)
	if err := f.p.SeekLine(gen, 14*time.Second); err != nil {
		t.Fatal(err)
	}
	f.p.mu.RLock()
	active := f.p.mix.active
	f.p.mu.RUnlock()
	if active != nil {
		t.Fatal("refused rearm left a mix gate active")
	}
	f.waitPosition(t, 14*time.Second+1300*time.Millisecond)
	_ = f.p.Pause()
	streams := f.recordings(t)
	seekLineMatchPresented(t, streams[len(streams)-1], seekLineRef(f.a.decoded), f.a.rate, 14*time.Second)
	f.assertQueue(t, "A", 0)
}

func TestSeekLineBridgeRearm(t *testing.T) {
	f := newSeekLineFixture(t, true, []int{50, 55, 59}, []int{33, 47}, playerCutAU)
	initial := f.play(t, true)
	f.waitMixReady(t)
	gen := initial.Generation
	mark := awaitCommit(t, f.sink.marks)
	if mark.phase != mixBridge {
		t.Fatalf("mark phase %v, want bridge", mark.phase)
	}
	if err := f.p.SeekLineWithID(gen, 1500*time.Millisecond, 4242); err != nil {
		t.Fatalf("bridge SeekLine: %v", err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		s, _ := f.p.GetState()
		if s.SeekLineID == 4242 && s.SeekLineOK {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("bridge jump never confirmed: %+v", s)
		}
		time.Sleep(40 * time.Millisecond)
	}
	f.waitPosition(t, 2800*time.Millisecond)
	_ = f.p.Pause()
	streams := f.recordings(t)
	seekLineMatchPresented(t, streams[len(streams)-1], seekLineRef(f.a.decoded), f.a.rate, 1500*time.Millisecond)
	f.assertQueue(t, "A", 0)
}

func TestSeekLineRoundedManifestJumps(t *testing.T) {
	f := newSeekLineFixture(t, false, []int{258, 258, 258, 258}, []int{100, 100}, 900)
	f.p.streamer.mu.RLock()
	st := f.p.streamer.streams[f.a.streamID]
	f.p.streamer.mu.RUnlock()
	if st == nil {
		t.Fatal("fixture stream missing")
	}
	for i := range st.segments {
		st.segments[i].duration = 6.0
	}
	st.totalDur = 24 * time.Second

	initial := f.play(t, false)
	gen := initial.Generation
	ref := seekLineRef(f.a.decoded)
	// As in TestSeekLineOrdinaryJumps, the last-segment target runs last:
	// the staged B transition can promote B while A's tail still presents.
	targets := []time.Duration{14 * time.Second, 17950 * time.Millisecond, 21 * time.Second}
	for _, target := range targets[:len(targets)-1] {
		if err := f.p.SeekLine(gen, target); err != nil {
			t.Fatalf("SeekLine(%v) on rounded manifest: %v", target, err)
		}
		f.waitSeekPresented(t, target)
		f.waitPosition(t, target+1300*time.Millisecond)
	}
	last := targets[len(targets)-1]
	if err := f.p.SeekLine(gen, last); err != nil {
		t.Fatalf("SeekLine(%v) on rounded manifest: %v", last, err)
	}
	f.waitTrack(t, "B")
	_ = f.p.Pause()
	time.Sleep(200 * time.Millisecond)
	f.assertQueue(t, "B", 1)
	streams := f.recordings(t)
	seekLineMatchInOrder(t, streams, ref, f.a.rate, targets)
}

func TestSeekLineAsyncOpenFailureRestoresAndRetries(t *testing.T) {
	f := newSeekLineFixture(t, false, []int{258, 258, 258, 258}, []int{100, 100}, 900)
	f.p.streamer.mu.RLock()
	st := f.p.streamer.streams[f.a.streamID]
	f.p.streamer.mu.RUnlock()
	if st == nil {
		t.Fatal("fixture stream missing")
	}
	var armed atomic.Bool
	gateEntered := make(chan struct{}, 4)
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseGate := func() { releaseOnce.Do(func() { close(release) }) }
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if armed.Load() && r.URL.Path == "/seg2.aac" {
			select {
			case gateEntered <- struct{}{}:
			default:
			}
			select {
			case <-release:
			case <-time.After(10 * time.Second):
			}
			http.NotFound(w, r)
			return
		}
		for i := range f.a.adts {
			if r.URL.Path == fmt.Sprintf("/seg%d.aac", i) {
				_, _ = w.Write(f.a.adts[i])
				return
			}
		}
		http.NotFound(w, r)
	}))
	defer upstream.Close()
	st.baseURI = upstream.URL + "/"
	initial := f.play(t, false)
	gen := initial.Generation
	if err := f.p.SeekLine(gen, 4*time.Second); err != nil {
		t.Fatal(err)
	}
	f.waitPosition(t, 4800*time.Millisecond)
	_ = f.p.Pause()
	time.Sleep(200 * time.Millisecond)
	before, _ := f.p.GetState()

	if err := f.p.SeekLine(gen, 14*time.Second); err != nil {
		t.Fatalf("paused SeekLine dispatch: %v", err)
	}
	armed.Store(true)
	if f.p.streamer.segs != nil {
		f.p.streamer.segs.drop(segKey(st.kid, st.segments[2]))
	}
	_ = f.p.Play()
	select {
	case <-gateEntered:
	case <-time.After(10 * time.Second):
		releaseGate()
		t.Fatal("read of the failed segment never arrived after Play")
	}
	releaseGate()

	deadline := time.Now().Add(15 * time.Second)
	for {
		s, _ := f.p.GetState()
		if !s.Playing && s.Position == before.Position && s.Error != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("async open failure did not restore confirmed state: %+v, want position %v", s, before.Position)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if s, _ := f.p.GetState(); s.Generation != gen || s.Track == nil || s.Track.ID != "A" {
		t.Fatalf("restored state lost track/generation: %+v", s)
	}
	armed.Store(false)

	if err := f.p.Play(); err != nil {
		t.Fatalf("Play recovery after restored failure: %v", err)
	}
	f.waitPosition(t, before.Position+1300*time.Millisecond)
	_ = f.p.Pause()
	time.Sleep(200 * time.Millisecond)

	if err := f.p.SeekLine(gen, 14*time.Second); err != nil {
		t.Fatalf("retry after async failure: %v", err)
	}
	_ = f.p.Play()
	f.waitPosition(t, 14*time.Second+1300*time.Millisecond)
	_ = f.p.Pause()
	streams := f.recordings(t)
	seekLineMatchPresented(t, streams[len(streams)-1], seekLineRef(f.a.decoded), f.a.rate, 14*time.Second)
	f.assertQueue(t, "A", 0)
}

func TestSeekLinePausedKeepsNextPrefetch(t *testing.T) {
	f := newSeekLineFixture(t, false, []int{258, 258, 258, 258}, []int{100, 100}, 900)
	initial := f.play(t, false)
	gen := initial.Generation
	nextReady := func() bool {
		f.p.mu.RLock()
		defer f.p.mu.RUnlock()
		return f.p.nextPrep != nil && !f.p.nextPrep.removed && f.p.nextPrep.streamURL != ""
	}
	deadline := time.Now().Add(10 * time.Second)
	for !nextReady() {
		if time.Now().After(deadline) {
			t.Fatal("next track never prefetched")
		}
		time.Sleep(50 * time.Millisecond)
	}
	_ = f.p.Pause()
	if err := f.p.SeekLine(gen, 4*time.Second); err != nil {
		t.Fatal(err)
	}
	time.Sleep(900 * time.Millisecond)
	if !nextReady() {
		t.Fatal("paused line jump discarded the prefetched successor")
	}
	_ = f.p.Play()
	f.waitPosition(t, 5300*time.Millisecond)
	f.p.mu.RLock()
	prep := f.p.nextPrep
	staged := prep != nil && prep.streamURL != "" && f.p.stagedPreps[prep.streamURL] != nil
	f.p.mu.RUnlock()
	if !staged {
		t.Fatalf("successor not re-staged after resume: prep=%+v", prep)
	}
	_ = f.p.Pause()
	f.assertQueue(t, "A", 0)
}

type plainSeekSink struct{ audioSink }

func TestSeekLineUnsupportedSink(t *testing.T) {
	f := newSeekLineFixture(t, false, []int{258, 258, 258, 258}, []int{100, 100}, 900)
	initial := f.play(t, false)
	gen := initial.Generation
	if err := f.p.SeekLine(gen, 4*time.Second); err != nil {
		t.Fatal(err)
	}
	f.waitPosition(t, 4800*time.Millisecond)
	_ = f.p.Pause()
	time.Sleep(200 * time.Millisecond)
	before, _ := f.p.GetState()

	f.p.mu.Lock()
	f.p.sink = plainSeekSink{f.p.sink}
	f.p.mix.sink = nil
	f.p.mu.Unlock()

	if err := f.p.SeekLine(gen, 14*time.Second); !errors.Is(err, ErrSeekLineUnsupported) {
		t.Fatalf("unsupported sink err = %v, want ErrSeekLineUnsupported", err)
	}
	if s, _ := f.p.GetState(); s.Position != before.Position || s.Playing || s.Generation != gen || s.Track == nil || s.Track.ID != "A" {
		t.Fatalf("unsupported sink fabricated state: before %v, now %+v", before.Position, s)
	}
}

// F1/F3: superseding paused jumps never overwrite the confirmed position;
// an async failure restores it (not the first unplayed target) and the
// stored error clears once a retry actually presents. The failure is armed
// through the serving handler installed before playback, never by mutating
// the live stream.
func TestSeekLineSupersedingPausedJumpsRestoreConfirmed(t *testing.T) {
	f := newSeekLineFixture(t, false, []int{258, 258, 258, 258}, []int{100, 100}, 900)
	f.p.streamer.mu.RLock()
	st := f.p.streamer.streams[f.a.streamID]
	f.p.streamer.mu.RUnlock()
	if st == nil {
		t.Fatal("fixture stream missing")
	}
	var armed atomic.Bool
	gateEntered := make(chan struct{}, 4)
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseGate := func() { releaseOnce.Do(func() { close(release) }) }
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if armed.Load() && r.URL.Path == "/seg2.aac" {
			select {
			case gateEntered <- struct{}{}:
			default:
			}
			select {
			case <-release:
			case <-time.After(10 * time.Second):
			}
			http.NotFound(w, r)
			return
		}
		for i := range f.a.adts {
			if r.URL.Path == fmt.Sprintf("/seg%d.aac", i) {
				_, _ = w.Write(f.a.adts[i])
				return
			}
		}
		http.NotFound(w, r)
	}))
	defer upstream.Close()
	st.baseURI = upstream.URL + "/"
	initial := f.play(t, false)
	gen := initial.Generation
	if err := f.p.SeekLine(gen, 4*time.Second); err != nil {
		t.Fatal(err)
	}
	f.waitPosition(t, 4800*time.Millisecond)
	_ = f.p.Pause()
	time.Sleep(200 * time.Millisecond)
	before, _ := f.p.GetState()

	if err := f.p.SeekLineWithID(gen, 10*time.Second, 9101); err != nil {
		t.Fatal(err)
	}
	if err := f.p.SeekLineWithID(gen, 14*time.Second, 9102); err != nil {
		t.Fatal(err)
	}
	if s, _ := f.p.GetState(); s.Position != before.Position || s.SeekLineID != 0 {
		t.Fatalf("superseding paused jumps published provisional state: %+v, want confirmed %v with no outcome", s, before.Position)
	}

	armed.Store(true)
	if f.p.streamer.segs != nil {
		f.p.streamer.segs.drop(segKey(st.kid, st.segments[2]))
	}
	_ = f.p.Play()
	select {
	case <-gateEntered:
	case <-time.After(10 * time.Second):
		releaseGate()
		t.Fatal("read of the failed segment never arrived after Play")
	}
	releaseGate()

	deadline := time.Now().Add(15 * time.Second)
	for {
		s, _ := f.p.GetState()
		if !s.Playing && s.Position == before.Position && s.SeekLineID == 9102 && !s.SeekLineOK && s.Error != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("async failure did not restore confirmed state with outcome: %+v, want position %v id 9102 failed", s, before.Position)
		}
		time.Sleep(50 * time.Millisecond)
	}
	armed.Store(false)

	if err := f.p.SeekLineWithID(gen, 14*time.Second, 9103); err != nil {
		t.Fatalf("retry after async failure: %v", err)
	}
	if s, _ := f.p.GetState(); s.SeekLineID != 0 || s.Error != "" {
		t.Fatalf("new attempt kept the stale outcome/error: %+v", s)
	}
	_ = f.p.Play()
	f.waitPosition(t, 14*time.Second+1300*time.Millisecond)
	time.Sleep(600 * time.Millisecond)
	if s, _ := f.p.GetState(); s.Error != "" || s.SeekLineID != 9103 || !s.SeekLineOK {
		t.Fatalf("successful retry left a stale error: %+v", s)
	}
	f.p.mu.RLock()
	streamErr := f.p.streamErr
	f.p.mu.RUnlock()
	if streamErr != "" {
		t.Fatalf("streamErr survived the successful retry: %q", streamErr)
	}
	_ = f.p.Pause()
	streams := f.recordings(t)
	seekLineMatchPresented(t, streams[len(streams)-1], seekLineRef(f.a.decoded), f.a.rate, 14*time.Second)
	f.assertQueue(t, "A", 0)
}

// F4: nominal six-second segments whose AU counts alternate 259/258 must
// still land on the authored targets (measured boundaries, not the
// rounded-to-258 estimate).
func TestSeekLineAlternatingAUJumps(t *testing.T) {
	f := newSeekLineFixture(t, false, []int{259, 258, 259, 258}, []int{100, 100}, 900)
	f.p.streamer.mu.RLock()
	st := f.p.streamer.streams[f.a.streamID]
	f.p.streamer.mu.RUnlock()
	if st == nil {
		t.Fatal("fixture stream missing")
	}
	for i := range st.segments {
		st.segments[i].duration = 6.0
	}
	st.totalDur = 24 * time.Second

	initial := f.play(t, false)
	gen := initial.Generation
	ref := seekLineRef(f.a.decoded)
	targets := []time.Duration{14 * time.Second, 17950 * time.Millisecond}
	for _, target := range targets {
		if err := f.p.SeekLine(gen, target); err != nil {
			t.Fatalf("SeekLine(%v) on alternating-AU manifest: %v", target, err)
		}
		f.waitSeekPresented(t, target)
		f.waitPosition(t, target+1300*time.Millisecond)
	}
	_ = f.p.Pause()
	streams := f.recordings(t)
	if len(streams) < len(targets) {
		t.Fatalf("recorded %d streams, want at least %d seeks", len(streams), len(targets))
	}
	for i, target := range targets {
		seekLineMatchPresented(t, streams[len(streams)-len(targets)+i], ref, f.a.rate, target)
	}
	f.assertQueue(t, "A", 0)
}

func (f *seekLineFixture) waitNextPrepared(t *testing.T) *preparedNext {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		f.p.mu.RLock()
		prep := f.p.nextPrep
		f.p.mu.RUnlock()
		if prep != nil && !prep.removed && prep.streamURL != "" {
			return prep
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("next track never prefetched")
	return nil
}

// F6: a playing line jump near the end must re-stage the prepared successor
// immediately, so B starts gaplessly instead of a fresh open at EOS.
func TestSeekLinePlayingJumpStagesSuccessor(t *testing.T) {
	f := newSeekLineFixture(t, false, []int{258, 258, 258, 258}, []int{100, 100}, 900)
	initial := f.play(t, false)
	gen := initial.Generation
	prep := f.waitNextPrepared(t)

	if err := f.p.SeekLine(gen, 21500*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	f.p.mu.RLock()
	_, staged := f.p.stagedPreps[prep.streamURL]
	f.p.mu.RUnlock()
	if !staged {
		t.Fatal("prepared successor not re-staged immediately after the playing jump")
	}

	f.waitTrack(t, "B")
	f.assertQueue(t, "B", 1)
}

// F7: a paused AutoMix jump past the old transition cut leaves a
// replacement gate with no child; resuming must re-stage the prepared
// successor into it instead of skipping the prefetch forever.
func TestSeekLinePausedMixJumpRestagesOnPlay(t *testing.T) {
	const cutAU = 900
	f := newSeekLineFixture(t, true, []int{258, 258, 258, 258}, []int{100, 100}, cutAU)
	initial := f.play(t, true)
	f.waitMixReady(t)
	gen := initial.Generation
	f.p.recordReplayHint(replayPairKey("A", "B"), cutAU*automixFramesPerAU-automixEncoderTrim)
	f.waitNextPrepared(t)
	_ = f.p.Pause()
	time.Sleep(200 * time.Millisecond)

	if err := f.p.SeekLine(gen, 21*time.Second); err != nil {
		t.Fatal(err)
	}
	f.p.mu.RLock()
	active := f.p.mix.active
	next := f.p.nextPrep
	f.p.mu.RUnlock()
	if active == nil || active.whole != nil || active.tail != nil {
		t.Fatalf("paused jump gate = %+v, want a replacement gate with no child", active)
	}
	if next == nil || next.streamURL == "" {
		t.Fatal("prepared successor lost by the paused jump")
	}

	if err := f.p.Play(); err != nil {
		t.Fatal(err)
	}
	f.p.mu.RLock()
	active = f.p.mix.active
	staged := active != nil && active.whole != nil
	f.p.mu.RUnlock()
	if !staged {
		t.Fatal("resume did not re-stage the prepared successor into the replacement gate")
	}

	f.waitTrack(t, "B")
	if opens := f.sink.opens.Load(); opens != 0 {
		t.Fatalf("B started via %d ordinary PlayURI opens, want gapless staging", opens)
	}
	f.assertQueue(t, "B", 1)
}

func TestSeekLinePromotedB(t *testing.T) {
	f := newSeekLineFixture(t, true, []int{50, 55, 59}, []int{33, 47}, playerCutAU)
	f.p.SetAutoMixEnabled(true)
	if err := f.p.SetQueueTracks(f.tracks); err != nil {
		t.Fatal(err)
	}
	if !f.p.AutoMixSupported() {
		t.Fatal("clocked Gst AutoMix sink unavailable")
	}
	s := f.waitTrack(t, "B")
	gen := s.Generation
	if gen == 0 {
		t.Fatal("promoted B generation not stamped")
	}
	if err := f.p.SeekLine(gen, time.Second); err != nil {
		t.Fatalf("promoted B SeekLine: %v", err)
	}
	f.waitPosition(t, 1450*time.Millisecond)
	_ = f.p.Pause()
	streams := f.recordings(t)
	seekLineMatchPresented(t, streams[len(streams)-1], seekLineRef(f.b.decoded), f.b.rate, time.Second)
	f.assertQueue(t, "B", 1)
}

// F4: a late cue near the end of a long track must be planned against the
// measured AU total, not the EXTINF-rounded estimate (60 nominal 6 s
// segments of alternating 259/258 AUs, target 359.8 s). The estimate
// totals 60x258 AUs and would clip the target to 359.397 s.
func TestSeekLineLongTrackEndNotClippedByEstimate(t *testing.T) {
	const rate = 44100
	frame := []byte{0xff, 0xf0, 0x50, 0x80, 0x02, 0x00, 0x00, 0, 0, 0, 0, 0, 0, 0, 0, 0}
	var segData [][]byte
	for i := range 60 {
		n := 258
		if i%2 == 0 {
			n = 259
		}
		segData = append(segData, bytes.Repeat(frame, n))
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for i := range segData {
			if r.URL.Path == fmt.Sprintf("/seg%d.aac", i) {
				_, _ = w.Write(segData[i])
				return
			}
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(upstream.Close)

	server, err := NewStreamServer(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close() })
	server.decrypt = func(segData []byte, _ *trackStream) ([]byte, error) { return segData, nil }

	st := &trackStream{trackID: "long", baseURI: upstream.URL + "/", totalDur: 360 * time.Second, createdAt: time.Now()}
	for i := range segData {
		st.segments = append(st.segments, segmentRef{uri: fmt.Sprintf("seg%d.aac", i), duration: 6.0})
	}
	st.setAudioConfig(fixtureAACInit(t, rate), true)

	plan, err := seekLinePlanForServer(t.Context(), server, st, 359800*time.Millisecond, 360*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	want := int64(359800*time.Millisecond) * rate / int64(time.Second)
	if plan.targetSample != want {
		t.Fatalf("planned sample %d (%v), want %d (359.8s, measured end)", plan.targetSample, samplesDuration(plan.targetSample, rate), want)
	}
	if plan.segment != 59 {
		t.Fatalf("planned segment %d, want 59", plan.segment)
	}
}

// F1: segment 3 (index 2) serves the 14 s jump normally but the read-ahead
// for segment 4 (index 3) fails after the first samples at 14 s have been
// presented. The settled state must match the sink: once the failure is
// reported the sink must stop presenting the selected line, and a rollback
// to the pre-jump position must not leave the new audio playing.
func TestSeekLineReadAheadFailureAfterPresentation(t *testing.T) {
	f := newSeekLineFixture(t, false, []int{258, 258, 258, 258}, []int{100, 100}, 900)
	f.p.streamer.mu.RLock()
	st := f.p.streamer.streams[f.a.streamID]
	f.p.streamer.mu.RUnlock()
	if st == nil {
		t.Fatal("fixture stream missing")
	}
	var armed atomic.Bool
	gateEntered := make(chan struct{}, 4)
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseGate := func() { releaseOnce.Do(func() { close(release) }) }
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if armed.Load() && r.URL.Path == "/seg3.aac" {
			select {
			case gateEntered <- struct{}{}:
			default:
			}
			select {
			case <-release:
			case <-time.After(10 * time.Second):
			}
			http.NotFound(w, r)
			return
		}
		for i := range f.a.adts {
			if r.URL.Path == fmt.Sprintf("/seg%d.aac", i) {
				_, _ = w.Write(f.a.adts[i])
				return
			}
		}
		http.NotFound(w, r)
	}))
	defer upstream.Close()
	st.baseURI = upstream.URL + "/"
	initial := f.play(t, false)
	gen := initial.Generation
	time.Sleep(400 * time.Millisecond)
	_ = f.p.Pause()
	time.Sleep(200 * time.Millisecond)
	before, _ := f.p.GetState()

	armed.Store(true)
	if f.p.streamer.segs != nil {
		f.p.streamer.segs.drop(segKey(st.kid, st.segments[3]))
	}

	if err := f.p.SeekLineWithID(gen, 14*time.Second, 12); err != nil {
		t.Fatal(err)
	}
	framesOf := f.pcmFrames
	beforeFrames := framesOf()
	if err := f.p.Play(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-gateEntered:
	case <-time.After(10 * time.Second):
		t.Fatal("read-ahead for segment 4 never arrived")
	}
	deadline := time.Now().Add(8 * time.Second)
	for framesOf() < beforeFrames+6000 {
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	// The failure handler keys on the sink clock: only release once it
	// reports presented samples, so the jump counts as presented.
	posDeadline := time.Now().Add(8 * time.Second)
	for f.sink.Position() <= 0 {
		if time.Now().After(posDeadline) {
			t.Fatal("jump target never reached the sink clock")
		}
		time.Sleep(25 * time.Millisecond)
	}
	releaseGate()

	// The failure settles either before the position poll confirms the
	// jump (state error via GetState) or after it (ordinary stream
	// failure, error only on the broadcast copy). Accept either signal,
	// then verify the stopped state through GetState.
	settled := false
	settleDeadline := time.Now().Add(10 * time.Second)
	for !settled && time.Now().Before(settleDeadline) {
		select {
		case v := <-f.states:
			if v.Error != "" {
				settled = true
			}
		case <-time.After(100 * time.Millisecond):
			if s, _ := f.p.GetState(); s.SeekLineID == 12 && !s.Playing && s.Error != "" {
				settled = true
			}
		}
	}
	if !settled {
		s, _ := f.p.GetState()
		t.Fatalf("read-ahead failure never settled: %+v", s)
	}
	time.Sleep(200 * time.Millisecond)
	settledFrames := framesOf()
	time.Sleep(1500 * time.Millisecond)
	if got := framesOf(); got != settledFrames {
		t.Fatalf("sink kept presenting after the failure settled: %d -> %d frames (state says stopped)", settledFrames, got)
	}
	s, _ := f.p.GetState()
	if s.SeekLineOK {
		if s.Position < 14*time.Second || s.Position > 16*time.Second {
			t.Fatalf("confirmed jump position %v, want near 14s", s.Position)
		}
	} else if s.Position != before.Position {
		t.Fatalf("rolled-back jump position %v, want confirmed %v", s.Position, before.Position)
	}
	streams := f.recordings(t)
	seekLineMatchInOrder(t, streams, seekLineRef(f.a.decoded), f.a.rate, []time.Duration{14 * time.Second})
	f.assertQueue(t, "A", 0)
}

// F5: measuring ambiguous segments for a line jump does network I/O; it
// must not hold the transport or state locks, so Pause/GetState/Close stay
// responsive while a measurement fetch is in flight.
func TestSeekLineMeasurementOutsideLocks(t *testing.T) {
	var groups []int
	for i := range 12 {
		if i%2 == 0 {
			groups = append(groups, 259)
		} else {
			groups = append(groups, 258)
		}
	}
	f := newSeekLineFixture(t, false, groups, []int{100, 100}, 900)
	f.p.streamer.mu.RLock()
	st := f.p.streamer.streams[f.a.streamID]
	f.p.streamer.mu.RUnlock()
	if st == nil {
		t.Fatal("fixture stream missing")
	}
	for i := range st.segments {
		st.segments[i].duration = 6.0
	}
	st.totalDur = 72 * time.Second

	entered := make(chan struct{}, 8)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/seg9.aac" {
			select {
			case entered <- struct{}{}:
			default:
			}
			time.Sleep(1400 * time.Millisecond)
		}
		for i := range f.a.adts {
			if r.URL.Path == fmt.Sprintf("/seg%d.aac", i) {
				_, _ = w.Write(f.a.adts[i])
				return
			}
		}
		http.NotFound(w, r)
	}))
	defer upstream.Close()
	st.baseURI = upstream.URL + "/"
	clearAUCache := func() {
		st.segAUMu.Lock()
		st.segAU = make([]int64, len(st.segments))
		st.segAUMu.Unlock()
	}
	clearAUCache()

	initial := f.play(t, false)
	gen := initial.Generation

	done := make(chan error, 1)
	go func() { done <- f.p.SeekLine(gen, 62*time.Second) }()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("measurement never fetched the delayed segment")
	}
	start := time.Now()
	_ = f.p.Pause()
	if d := time.Since(start); d > 700*time.Millisecond {
		t.Fatalf("Pause blocked %v behind jump measurement", d)
	}
	start = time.Now()
	s, _ := f.p.GetState()
	if d := time.Since(start); d > 700*time.Millisecond {
		t.Fatalf("GetState blocked %v behind jump measurement", d)
	}
	if s == nil {
		t.Fatal("GetState returned nil")
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("paused SeekLine after unblocked Pause: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("SeekLine never returned after measurement")
	}
	s, _ = f.p.GetState()
	if s.Playing || s.Position >= 10*time.Second {
		t.Fatalf("paused jump state %+v, want still paused at the pre-jump position", s)
	}

	// Shutdown must also cancel an in-flight measurement instead of
	// queueing behind it.
	clearAUCache()
	done2 := make(chan error, 1)
	go func() { done2 <- f.p.SeekLine(gen, 62*time.Second) }()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("second measurement never fetched the delayed segment")
	}
	start = time.Now()
	_ = f.p.Close()
	if d := time.Since(start); d > 700*time.Millisecond {
		t.Fatalf("Close blocked %v behind jump measurement", d)
	}
	select {
	case err := <-done2:
		if err == nil {
			t.Fatal("measurement cancelled by Close reported success")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled measurement never returned")
	}
}

// After a jump presents samples and its read-ahead then fails, the
// confirmed jump is settled at the target but the stream is dead. Play
// must reopen at the confirmed position and advance, not replay the
// aborted response until it stalls. The transport lock is held across
// the failure so the position poll cannot confirm the jump first: the
// settled-attempt path is the only way the failure can settle.
func TestSeekLineResumeAfterConfirmedFailure(t *testing.T) {
	f := newSeekLineFixture(t, false, []int{258, 258, 258, 258}, []int{100, 100}, 900)
	f.p.streamer.mu.RLock()
	st := f.p.streamer.streams[f.a.streamID]
	f.p.streamer.mu.RUnlock()
	if st == nil {
		t.Fatal("fixture stream missing")
	}
	var armed atomic.Bool
	var failOnce atomic.Int32
	gateEntered := make(chan struct{}, 4)
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseGate := func() { releaseOnce.Do(func() { close(release) }) }
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if armed.Load() && r.URL.Path == "/seg3.aac" && failOnce.Add(1) == 1 {
			select {
			case gateEntered <- struct{}{}:
			default:
			}
			select {
			case <-release:
			case <-time.After(10 * time.Second):
			}
			http.NotFound(w, r)
			return
		}
		for i := range f.a.adts {
			if r.URL.Path == fmt.Sprintf("/seg%d.aac", i) {
				_, _ = w.Write(f.a.adts[i])
				return
			}
		}
		http.NotFound(w, r)
	}))
	defer upstream.Close()
	st.baseURI = upstream.URL + "/"
	initial := f.play(t, false)
	gen := initial.Generation
	time.Sleep(400 * time.Millisecond)
	_ = f.p.Pause()
	time.Sleep(200 * time.Millisecond)

	armed.Store(true)
	if f.p.streamer.segs != nil {
		f.p.streamer.segs.drop(segKey(st.kid, st.segments[3]))
	}
	if err := f.p.SeekLineWithID(gen, 14*time.Second, 12); err != nil {
		t.Fatal(err)
	}
	framesOf := f.pcmFrames
	beforeFrames := framesOf()
	// Hold the transport across the presentation so the position poll
	// cannot confirm the jump first; the sink is started directly and
	// the resume under test still goes through Play below.
	f.p.transport.Lock()
	transportHeld := true
	unlockTransport := func() {
		if transportHeld {
			f.p.transport.Unlock()
			transportHeld = false
		}
	}
	defer unlockTransport()
	f.p.sink.Play()
	select {
	case <-gateEntered:
	case <-time.After(10 * time.Second):
		t.Fatal("read-ahead for segment 4 never arrived")
	}
	framesDeadline := time.Now().Add(8 * time.Second)
	for framesOf() < beforeFrames+6000 {
		if time.Now().After(framesDeadline) {
			t.Fatal("jump target never presented samples")
		}
		time.Sleep(25 * time.Millisecond)
	}
	posDeadline := time.Now().Add(8 * time.Second)
	for f.sink.Position() <= 0 {
		if time.Now().After(posDeadline) {
			t.Fatal("jump target never reached the sink clock")
		}
		time.Sleep(25 * time.Millisecond)
	}

	releaseGate()
	var settled *player.State
	settleDeadline := time.Now().Add(10 * time.Second)
	for settled == nil {
		s, _ := f.p.GetState()
		if s.SeekLineID == 12 && s.SeekLineOK && !s.Playing && s.Error != "" {
			settled = s
			break
		}
		if time.Now().After(settleDeadline) {
			unlockTransport()
			t.Fatalf("confirmed jump failure never settled: %+v", s)
		}
		time.Sleep(40 * time.Millisecond)
	}
	unlockTransport()
	if settled.Position < 14*time.Second || settled.Position > 16*time.Second {
		t.Fatalf("confirmed position %v, want near 14s", settled.Position)
	}
	settledFrames := framesOf()
	if err := f.p.Play(); err != nil {
		t.Fatalf("resume after confirmed failure: %v", err)
	}
	resumeDeadline := time.Now().Add(8 * time.Second)
	for {
		s, _ := f.p.GetState()
		if s.Playing && s.Track != nil && s.Track.ID == "A" && s.Position >= settled.Position+time.Second {
			break
		}
		if time.Now().After(resumeDeadline) {
			t.Fatalf("resume stalled after the confirmed failure: %+v (settled %v, sink %v)", s, settled.Position, f.sink.Position())
		}
		time.Sleep(100 * time.Millisecond)
	}
	if framesOf() <= settledFrames {
		t.Fatal("resume presented no new samples")
	}
	_ = f.p.Pause()
	f.assertQueue(t, "A", 0)
}

// A line jump still measuring its target must not land afterwards when
// Previous restarts the same occurrence: the ordinary seek keeps the
// playback generation, so the measurement must be invalidated and
// cancelled before the transport lock is released.
func TestSeekLinePreviousCancelsMeasurement(t *testing.T) {
	var groups []int
	for i := range 12 {
		if i%2 == 0 {
			groups = append(groups, 259)
		} else {
			groups = append(groups, 258)
		}
	}
	f := newSeekLineFixture(t, false, groups, []int{100, 100}, 900)
	f.p.streamer.mu.RLock()
	st := f.p.streamer.streams[f.a.streamID]
	f.p.streamer.mu.RUnlock()
	if st == nil {
		t.Fatal("fixture stream missing")
	}
	for i := range st.segments {
		st.segments[i].duration = 6.0
	}
	st.totalDur = 72 * time.Second

	entered := make(chan struct{}, 8)
	var seg4Held atomic.Bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/seg4.aac" && seg4Held.CompareAndSwap(false, true) {
			// Freeze the sink's sequential read-ahead before seg9 so
			// the only seg9 fetch is the measurement's.
			<-r.Context().Done()
			return
		}
		if r.URL.Path == "/seg9.aac" {
			select {
			case entered <- struct{}{}:
			default:
			}
			time.Sleep(1400 * time.Millisecond)
		}
		for i := range f.a.adts {
			if r.URL.Path == fmt.Sprintf("/seg%d.aac", i) {
				_, _ = w.Write(f.a.adts[i])
				return
			}
		}
		http.NotFound(w, r)
	}))
	defer upstream.Close()
	st.baseURI = upstream.URL + "/"
	st.segAUMu.Lock()
	st.segAU = make([]int64, len(st.segments))
	st.segAUMu.Unlock()

	initial := f.play(t, false)
	gen := initial.Generation
	f.waitPosition(t, 3300*time.Millisecond)
	seg4Deadline := time.Now().Add(5 * time.Second)
	for !seg4Held.Load() {
		if time.Now().After(seg4Deadline) {
			t.Fatal("segment 4 read-ahead never held")
		}
		time.Sleep(10 * time.Millisecond)
	}

	done := make(chan error, 1)
	go func() { done <- f.p.SeekLineWithID(gen, 62*time.Second, 12) }()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("measurement never fetched the delayed segment")
	}
	before, _ := f.p.GetState()
	if err := f.p.Previous(); err != nil {
		t.Fatal(err)
	}
	now, _ := f.p.GetState()
	if now.Position >= before.Position || now.Position > 3*time.Second {
		t.Fatalf("Previous did not restart the occurrence: before %v, after %v", before.Position, now.Position)
	}
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("measurement superseded by Previous reported success")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("superseded measurement never returned")
	}
	time.Sleep(700 * time.Millisecond)
	v, _ := f.p.GetState()
	if !v.Playing || v.Position > 10*time.Second || v.SeekLineID == 12 {
		t.Fatalf("superseded jump landed after Previous: %+v", v)
	}
	if v.Generation != gen || v.Track == nil || v.Track.ID != "A" {
		t.Fatalf("restart lost the occurrence: %+v", v)
	}
	_ = f.p.Pause()
	f.assertQueue(t, "A", 0)
}
