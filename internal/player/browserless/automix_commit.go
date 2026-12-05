//go:build linux || darwin || windows

package browserless

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"
)

const (
	automixReadAhead    = 2 * time.Second
	automixStartupBytes = 16 << 10
	automixChunkAUs     = 16
	automixMaxGates     = 4
)

type AutomixCommit struct {
	Generation      uint64
	ChildGeneration uint64
	AURI            string
	CutAU           int64
	BridgeURI       string
	BridgeFrames    int
	Remainder       Remainder
	Recipe          string
}

type automixGateState uint8

const (
	automixOpen automixGateState = iota
	automixOrdinary
	automixStaged
)

type AutomixGate struct {
	server     *StreamServer
	key        string
	uri        string
	generation uint64
	from       remainderGrant
	track      *trackStream
	manifest   automixManifest
	rate       int
	origin     int64
	clock      func(uint64) (time.Duration, bool)
	stage      func(AutomixCommit) bool
	ready      chan struct{}
	done       chan struct{}

	mu           sync.Mutex
	owner        bool
	retired      bool
	readers      int
	frontier     int64
	state        automixGateState
	plan         AutomixCommit
	target       remainderGrant
	startupBytes int
	wav          []byte
}

type automixGates struct {
	mu     sync.Mutex
	byKey  map[string]*AutomixGate
	closed bool
}

func (s *StreamServer) automixURI(id, ext string) string {
	return fmt.Sprintf("http://127.0.0.1:%d/stream/%s/%s.%s", s.port, id, s.authToken, ext)
}

func (s *StreamServer) ArmAutomix(streamID string, generation uint64, duration time.Duration, from Remainder,
	clock func(uint64) (time.Duration, bool), stage func(AutomixCommit) bool) (*AutomixGate, error) {
	if generation == 0 || clock == nil || stage == nil {
		return nil, errors.New("automix: missing generation or sink")
	}
	var input remainderGrant
	var st *trackStream
	if from != (Remainder{}) {
		var ok bool
		if input, ok = s.validatedRemainder(from); !ok || from.streamID != streamID {
			return nil, errors.New("automix: invalid source remainder")
		}
		st = input.media.track
	} else {
		var err error
		st, err = s.automixStream(streamID)
		if err != nil {
			return nil, err
		}
	}
	rate, err := st.nativeAutomixRate()
	if err != nil {
		return nil, err
	}
	manifest, err := automixManifestFor(st.segments, duration, rate)
	if err != nil {
		return nil, err
	}
	var firstAU int64
	origin := int64(automixEncoderTrim)
	uri := s.automixURI(streamID, "aac") + "?"
	if from != (Remainder{}) {
		if from.rate != rate || from.totalSamples != manifest.totalSamples {
			return nil, errors.New("automix: invalid source remainder")
		}
		firstAU = manifest.bounds[from.segment] + int64(from.skipAU)
		origin += from.resumeSample
		if firstAU*automixFramesPerAU+int64(from.trimFrames) != origin {
			return nil, errors.New("automix: ambiguous source origin")
		}
		uri = from.uri + "&"
	}
	key := fmt.Sprintf("%d-%s", generation, rand.Text())
	g := &AutomixGate{
		server: s, key: key, uri: uri + "automix_a=" + key, generation: generation, from: input, track: st,
		manifest: manifest, rate: rate, frontier: firstAU, origin: origin, clock: clock, stage: stage,
		ready: make(chan struct{}), done: make(chan struct{}),
	}
	s.gates.mu.Lock()
	defer s.gates.mu.Unlock()
	if s.gates.closed || len(s.gates.byKey) >= automixMaxGates {
		return nil, errors.New("automix: reader unavailable")
	}
	for _, other := range s.gates.byKey {
		if other.generation == generation {
			return nil, errors.New("automix: generation already armed")
		}
	}
	if s.gates.byKey == nil {
		s.gates.byKey = make(map[string]*AutomixGate)
	}
	s.gates.byKey[key] = g
	return g, nil
}

func (g *AutomixGate) URI() string           { return g.uri }
func (g *AutomixGate) Done() <-chan struct{} { return g.done }

func (g *AutomixGate) Committed() (AutomixCommit, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.retired || g.state != automixStaged {
		return AutomixCommit{}, false
	}
	return g.plan, true
}

func (g *AutomixGate) Publish(cutAU int64, pcm []byte, b Remainder, recipe string) bool {
	return g.publish(cutAU, pcm, b, nil, recipe)
}

func (g *AutomixGate) publish(cutAU int64, pcm []byte, b Remainder, child *AutomixGate, recipe string) bool {
	select {
	case <-g.done:
		return false
	case <-g.ready:
		return false
	default:
	}
	grant, valid := g.server.validatedRemainder(b)
	if cutAU <= 0 || cutAU >= g.manifest.totalAU || cutAU*automixFramesPerAU <= g.origin ||
		len(pcm) == 0 || len(pcm)%4 != 0 || len(pcm) > automixPCMLimit || recipe == "" || len(recipe) > 64 ||
		b.rate != g.rate || !valid {
		return false
	}
	var childID uint64
	if child == nil {
		b.nonce = g.key
		b.uri = g.server.automixURI(b.streamID, "aac") + "?automix_r=" + b.nonce
		grant.Remainder = b
	} else {
		child.mu.Lock()
		matches := child != g && child.server == g.server && child.state == automixOpen && !child.retired && child.from.Remainder == b && child.from.media == grant.media
		child.mu.Unlock()
		if !matches {
			return false
		}
		childID, b.uri = child.generation, child.uri
		grant = remainderGrant{}
	}
	wav := automixWAV(pcm, g.rate)
	plan := AutomixCommit{
		Generation: g.generation, ChildGeneration: childID, AURI: g.uri, CutAU: cutAU, BridgeURI: g.server.automixURI(g.key, "wav"),
		BridgeFrames: len(pcm) / 4, Remainder: b, Recipe: recipe,
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.state != automixOpen || g.wav != nil {
		return false
	}
	if cutAU < g.frontier {
		g.finishLocked(false)
		return false
	}
	g.plan, g.wav, g.target = plan, wav, grant
	close(g.ready)
	return true
}

func (g *AutomixGate) finishLocked(staged bool) {
	if g.state != automixOpen {
		return
	}
	if staged {
		g.state = automixStaged
	} else {
		g.state, g.plan, g.wav, g.target = automixOrdinary, AutomixCommit{}, nil, remainderGrant{}
	}
	close(g.done)
}

func (g *AutomixGate) Disarm() {
	g.mu.Lock()
	g.finishLocked(false)
	g.mu.Unlock()
}

func (g *AutomixGate) retire() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.finishLocked(false)
	g.retired = true
	g.wav, g.from, g.target = nil, remainderGrant{}, remainderGrant{}
	return g.readers == 0 && !g.owner
}

func (g *AutomixGate) Release() {
	if g.retire() {
		g.server.gates.remove(g.key)
	}
}

func (gs *automixGates) remove(key string) {
	gs.mu.Lock()
	delete(gs.byKey, key)
	gs.mu.Unlock()
}

func (gs *automixGates) close() {
	gs.mu.Lock()
	defer gs.mu.Unlock()
	gs.closed = true
	for _, g := range gs.byKey {
		g.retire()
	}
	gs.byKey = nil
}

func (gs *automixGates) get(key string) *AutomixGate {
	gs.mu.Lock()
	defer gs.mu.Unlock()
	return gs.byKey[key]
}

func (gs *automixGates) claim(r *http.Request, key string) (*AutomixGate, remainderGrant, bool) {
	g := gs.get(key)
	if g == nil || r.Method != http.MethodGet || r.Header.Get("Range") != "" || "http://"+r.Host+r.URL.RequestURI() != g.uri {
		return nil, remainderGrant{}, false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.retired || g.owner || g.state == automixStaged {
		return nil, remainderGrant{}, false
	}
	g.owner = true
	return g, g.from, true
}

func (g *AutomixGate) endRequest() {
	g.mu.Lock()
	g.owner = false
	g.finishLocked(false)
	remove := g.retired && g.readers == 0
	g.mu.Unlock()
	if remove {
		g.server.gates.remove(g.key)
	}
}

func (s *StreamServer) httpAutomixRemainder(nonce, streamID string) (remainderGrant, bool) {
	g := s.gates.get(nonce)
	if g == nil {
		return s.automixRemainderFor(nonce, streamID)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.state != automixStaged || g.wav == nil || g.target.streamID != streamID {
		return remainderGrant{}, false
	}
	return g.target, true
}

func (s *StreamServer) validatedRemainder(r Remainder) (remainderGrant, bool) {
	if r.nonce == "" || r.uri != s.automixURI(r.streamID, "aac")+"?automix_r="+r.nonce {
		return remainderGrant{}, false
	}
	grant, ok := s.httpAutomixRemainder(r.nonce, r.streamID)
	return grant, ok && grant.Remainder == r
}

func (s *StreamServer) serveAutomixBridge(w http.ResponseWriter, r *http.Request, key string) {
	var wav []byte
	if g := s.gates.get(key); g != nil {
		g.mu.Lock()
		if g.state == automixStaged && g.wav != nil {
			wav = g.wav
			g.readers++
			defer g.endBridge()
		}
		g.mu.Unlock()
	}
	if wav == nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "audio/wav")
	w.Header().Set("Cache-Control", "no-store")
	http.ServeContent(w, r, "bridge.wav", time.Time{}, bytes.NewReader(wav))
}

func (g *AutomixGate) endBridge() {
	g.mu.Lock()
	g.readers--
	retired := g.retired && g.readers == 0 && !g.owner
	g.mu.Unlock()
	if retired {
		g.server.gates.remove(g.key)
	}
}

func (g *AutomixGate) segmentFrames(segment int, data []byte) []adtsFrame {
	select {
	case <-g.done:
		return nil
	default:
	}
	frames, err := g.manifest.segmentFrames(segment, data, g.rate)
	if err == nil {
		return frames
	}
	g.Disarm()
	return nil
}

func (g *AutomixGate) elapsedAt(au int64) time.Duration {
	frames := max(int64(0), au*automixFramesPerAU-g.origin)
	rate := int64(g.rate)
	return time.Duration(frames/rate)*time.Second + time.Duration(frames%rate)*time.Second/time.Duration(rate)
}

func (g *AutomixGate) tryReserve(ctx context.Context, segmentEnd int64, pos time.Duration, active bool) (int64, <-chan struct{}, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if ctx.Err() != nil {
		return 0, nil, false
	}
	if !active || pos < 0 {
		g.finishLocked(false)
	}
	if g.state == automixOpen && g.wav != nil && g.frontier == g.plan.CutAU {
		g.finishLocked(g.stage(g.plan))
	}
	if g.state != automixOpen {
		return segmentEnd, nil, g.state == automixOrdinary
	}

	end := min(segmentEnd, g.frontier+automixChunkAUs)
	var published <-chan struct{}
	if g.wav == nil {
		published = g.ready
	} else {
		end = min(end, g.plan.CutAU)
	}
	for end > g.frontier && g.elapsedAt(end)-automixReadAhead > pos {
		end--
	}
	if end > g.frontier {
		g.frontier = end
		return end, nil, true
	}
	if g.startupBytes < automixStartupBytes {
		g.finishLocked(false)
		return segmentEnd, nil, true
	}
	return 0, published, true
}

func (g *AutomixGate) reserve(ctx context.Context, segmentEnd int64) (int64, bool) {
	for ctx.Err() == nil {
		select {
		case <-g.done:
			return segmentEnd, true
		default:
		}
		pos, active := g.clock(g.generation)
		end, published, ok := g.tryReserve(ctx, segmentEnd, pos, active)
		if end != 0 || !ok {
			return end, ok
		}
		select {
		case <-ctx.Done():
			return 0, false
		case <-g.done:
		case <-published:
		case <-time.After(20 * time.Millisecond):
		}
	}
	return 0, false
}

func (g *AutomixGate) writeSegment(ctx context.Context, segment, skip int, end int64, frames []adtsFrame, data []byte, write func(int, []byte) bool) bool {
	first := g.manifest.bounds[segment]
	for i := skip; ; {
		next := int(end - first)
		chunk := data[frames[i].start:frames[next-1].end]
		if !write(segment, chunk) {
			return false
		}
		g.startupBytes = min(automixStartupBytes, g.startupBytes+len(chunk))
		i = next
		if i == len(frames) {
			return true
		}
		var ok bool
		if end, ok = g.reserve(ctx, first+int64(len(frames))); !ok {
			return false
		}
	}
}
