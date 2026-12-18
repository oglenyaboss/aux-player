//go:build linux || darwin || windows

package browserless

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"maps"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	automixReadAhead    = 2 * time.Second
	automixMinReadBytes = 16 << 10
	automixChunkAUs     = 16
	automixMaxGates     = 4
	// automixCarryStageRetries bounds no-progress stage polls (20ms each
	// in reserve) for a carried plan whose clock never advances.
	automixCarryStageRetries = 50
)

type AutomixCommit struct {
	Generation      uint64
	ChildGeneration uint64
	AURI            string
	CutAU           int64
	AEndSample      int64
	BridgeURI       string
	BridgeFrames    int
	Remainder       Remainder
	Recipe          string
}

type automixFinish string

const (
	finishStage         automixFinish = "stage"
	finishStageRefused  automixFinish = "sink_refused"
	finishOrdinary      automixFinish = "ordinary"
	finishReadDeadline  automixFinish = "read_deadline"
	finishClockInactive automixFinish = "clock_inactive"
	finishSourceChanged automixFinish = "source_changed"
	finishLatePlan      automixFinish = "late_plan"
	finishDisarm        automixFinish = "disarmed"
	finishRetire        automixFinish = "retired"
	finishClose         automixFinish = "closed"
)

type automixGateState uint8

const (
	automixOpen automixGateState = iota
	automixOrdinary
	automixStaged
)

type AutomixGate struct {
	server        *StreamServer
	key           string
	uri           string
	generation    uint64
	from          remainderGrant
	track         *trackStream
	source        *automixSource
	manifest      automixManifest
	rate          int
	origin        int64
	startSeg      int
	startSkip     int
	baseSample    int64
	seekRequested int64
	carryWait     chan struct{}
	carryStage    bool
	clock         func(uint64) (time.Duration, bool)
	paused        func() bool
	stage         func(AutomixCommit) bool
	ready         chan struct{}
	done          chan struct{}

	mu           sync.Mutex
	owner        bool
	retired      bool
	readers      int
	frontier     int64
	stageRetries int
	state        automixGateState
	reason       automixFinish
	plan         AutomixCommit
	target       remainderGrant
	observed     segmentDigests
	measured     segmentDigests
	runway       automixByteRunway
	wav          []byte
}

type automixByteRunway struct {
	sizes []int
	next  int
	bytes int
}

func (r *automixByteRunway) wrote(frames []adtsFrame) {
	for _, f := range frames {
		n := f.end - f.start
		r.bytes += n - r.sizes[r.next]
		r.sizes[r.next] = n
		r.next = (r.next + 1) % len(r.sizes)
	}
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
	clock func(uint64) (time.Duration, bool), stage func(AutomixCommit) bool, paused ...func() bool) (*AutomixGate, error) {
	if len(paused) > 1 {
		return nil, errAutomixBadPause
	}
	if generation == 0 || clock == nil || stage == nil {
		return nil, errAutomixMissingArmInput
	}
	var input remainderGrant
	var st *trackStream
	if from != (Remainder{}) {
		var ok bool
		if input, ok = s.validatedRemainder(from); !ok || from.streamID != streamID {
			return nil, errAutomixInvalidRemainder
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
			return nil, errAutomixInvalidRemainder
		}
		firstAU = manifest.bounds[from.segment] + int64(from.skipAU)
		origin += from.resumeSample
		if firstAU*automixFramesPerAU+int64(from.trimFrames) != origin {
			return nil, errAutomixAmbiguousOrigin
		}
		uri = from.uri + "&"
	}
	key := fmt.Sprintf("%d-%s", generation, rand.Text())
	g := &AutomixGate{
		server: s, key: key, uri: uri + "automix_a=" + key, generation: generation, from: input, track: st,
		source: st.nativeLC, manifest: manifest, rate: rate, frontier: firstAU, origin: origin, clock: clock, stage: stage,
		ready: make(chan struct{}), done: make(chan struct{}),
		runway: automixByteRunway{sizes: make([]int, automixReadAhead*time.Duration(rate)/time.Second/automixFramesPerAU)},
	}
	if len(paused) == 1 {
		g.paused = paused[0]
	}
	s.gates.mu.Lock()
	defer s.gates.mu.Unlock()
	if s.gates.closed || len(s.gates.byKey) >= automixMaxGates {
		return nil, errAutomixReaderUnavailable
	}
	for _, other := range s.gates.byKey {
		if other.generation == generation {
			return nil, errAutomixDuplicateGeneration
		}
	}
	if s.gates.byKey == nil {
		s.gates.byKey = make(map[string]*AutomixGate)
	}
	s.gates.byKey[key] = g
	return g, nil
}

func (g *AutomixGate) seekBase() int64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.baseSample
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

func (g *AutomixGate) Published() (AutomixCommit, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.wav == nil || g.state == automixOrdinary {
		return AutomixCommit{}, false
	}
	return g.plan, true
}

func (g *AutomixGate) publishedCarry() (AutomixCommit, []byte, segmentDigests, remainderGrant, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.wav == nil || g.state == automixOrdinary || len(g.wav) <= 44 ||
		!bytes.Equal(g.wav[:44], automixWAVHeader(len(g.wav)-44, g.rate)) {
		return AutomixCommit{}, nil, nil, remainderGrant{}, false
	}
	var digests segmentDigests
	if g.measured != nil {
		digests = make(segmentDigests, len(g.measured))
		maps.Copy(digests, g.measured)
	}
	return g.plan, bytes.Clone(g.wav[44:]), digests, g.target, true
}

func (g *AutomixGate) sourceGrant() remainderGrant {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.from
}

func (g *AutomixGate) outcome() (automixFinish, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.reason, g.state == automixStaged
}

func (g *AutomixGate) Publish(cutAU int64, pcm []byte, b Remainder, recipe string, measured ...Window) bool {
	end := min(g.manifest.totalSamples, cutAU*automixFramesPerAU-automixEncoderTrim+int64(len(pcm)/4))
	return g.publish(cutAU, end, pcm, b, nil, recipe, measured...)
}

func (g *AutomixGate) publish(cutAU, aEndSample int64, pcm []byte, b Remainder, child *AutomixGate, recipe string, measured ...Window) bool {
	if len(measured) > 1 {
		return false
	}
	var digests segmentDigests
	if len(measured) == 1 {
		w := measured[0]
		sample := cutAU*automixFramesPerAU - automixEncoderTrim
		sourceURI, _, _ := strings.Cut(g.uri, "?")
		if w.source != g.source || w.sourceURI != sourceURI || w.rate != g.rate ||
			w.totalSamples != g.manifest.totalSamples || len(w.digests) == 0 ||
			sample < w.startSample || sample-w.startSample >= int64(w.Frames()) {
			return false
		}
		digests = w.digests
	}
	return g.publishPlan(cutAU, aEndSample, pcm, b, child, recipe, digests, len(measured) == 1)
}

func (g *AutomixGate) publishCarried(cutAU, aEndSample int64, pcm []byte, b Remainder, child *AutomixGate, recipe string, digests segmentDigests) bool {
	g.mu.Lock()
	if g.carryWait == nil {
		g.carryWait = make(chan struct{})
	}
	g.carryStage = true
	g.mu.Unlock()
	if !g.publishPlan(cutAU, aEndSample, pcm, b, child, recipe, digests, len(digests) > 0) {
		g.mu.Lock()
		g.carryWait = nil
		g.carryStage = false
		g.mu.Unlock()
		return false
	}
	return true
}

func (g *AutomixGate) releaseCarryWait() {
	g.mu.Lock()
	if g.carryWait != nil {
		close(g.carryWait)
		g.carryWait = nil
	}
	g.mu.Unlock()
}

func (g *AutomixGate) publishPlan(cutAU, aEndSample int64, pcm []byte, b Remainder, child *AutomixGate, recipe string, digests segmentDigests, hasMeasured bool) bool {
	select {
	case <-g.done:
		return false
	case <-g.ready:
		return false
	default:
	}
	grant, valid := g.server.validatedRemainder(b)
	if cutAU <= 0 || cutAU >= g.manifest.totalAU || cutAU*automixFramesPerAU <= g.origin ||
		aEndSample <= cutAU*automixFramesPerAU-automixEncoderTrim || aEndSample > g.manifest.totalSamples ||
		len(pcm) == 0 || len(pcm)%4 != 0 || len(pcm) > automixPCMLimit || recipe == "" || len(recipe) > 64 ||
		b.rate != g.rate || !valid ||
		(g.manifest.verifyTerminal && !hasMeasured) {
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
	if hasMeasured && g.manifest.verifyTerminal {
		last := len(g.manifest.bounds) - 2
		sum, ok := digests[last]
		if !ok {
			return false
		}
		if m := g.from.media; m != nil {
			m.mu.Lock()
			expected, pinned := m.served[last]
			m.mu.Unlock()
			if !pinned || expected != sum {
				return false
			}
		}
	}
	wav := automixWAV(pcm, g.rate)
	plan := AutomixCommit{
		Generation: g.generation, ChildGeneration: childID, AURI: g.uri, CutAU: cutAU, AEndSample: aEndSample, BridgeURI: g.server.automixURI(g.key, "wav"),
		BridgeFrames: len(pcm) / 4, Remainder: b, Recipe: recipe,
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.state != automixOpen || g.wav != nil {
		return false
	}
	if g.seekRequested > 0 && g.seekRequested >= cutAU*automixFramesPerAU-automixEncoderTrim {
		return false
	}
	if cutAU < g.frontier {
		g.finishLocked(finishLatePlan)
		return false
	}
	for segment, sum := range g.observed {
		if !digests.matches(segment, sum) {
			g.finishLocked(finishSourceChanged)
			return false
		}
	}
	g.observed, g.measured = nil, digests
	g.plan, g.wav, g.target = plan, wav, grant
	close(g.ready)
	return true
}

func (g *AutomixGate) finishLocked(reason automixFinish) {
	if g.state != automixOpen {
		return
	}
	recipe := ""
	if reason == finishStage {
		g.state = automixStaged
		recipe = g.plan.Recipe
	} else {
		g.state, g.plan, g.wav, g.target = automixOrdinary, AutomixCommit{}, nil, remainderGrant{}
	}
	g.reason = reason
	g.observed = nil
	if reason != finishStage {
		g.measured = nil
	}
	if g.server != nil {
		g.server.debug.emitFinish(g.generation, reason, recipe)
	}
	close(g.done)
}

func (g *AutomixGate) Disarm() {
	g.mu.Lock()
	g.finishLocked(finishDisarm)
	g.mu.Unlock()
}

func (g *AutomixGate) retire() bool {
	return g.retireWithReason(finishRetire)
}

func (g *AutomixGate) retireWithReason(reason automixFinish) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.finishLocked(reason)
	g.retired = true
	g.wav, g.from, g.target, g.measured = nil, remainderGrant{}, remainderGrant{}, nil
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
		g.retireWithReason(finishClose)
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
	g.finishLocked(finishOrdinary)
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
	if err != nil {
		g.mu.Lock()
		g.finishLocked(finishSourceChanged)
		g.mu.Unlock()
		return nil
	}
	sum := sha256.Sum256(data)
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.state != automixOpen || !g.measured.matches(segment, sum) {
		g.finishLocked(finishSourceChanged)
		return nil
	}
	if g.wav == nil {
		if g.observed == nil {
			g.observed = make(segmentDigests)
		}
		delete(g.observed, segment-automixMaxDecodedAUs)
		g.observed[segment] = sum
	}
	return frames
}

func (g *AutomixGate) elapsedAt(au int64) time.Duration {
	frames := max(int64(0), au*automixFramesPerAU-g.origin)
	rate := int64(g.rate)
	return time.Duration(frames/rate)*time.Second + time.Duration(frames%rate)*time.Second/time.Duration(rate)
}

func (g *AutomixGate) tryReserve(ctx context.Context, segmentEnd int64, pos time.Duration, active, paused bool) (int64, <-chan struct{}, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if ctx.Err() != nil {
		return 0, nil, false
	}
	if !active || pos < 0 {
		g.finishLocked(finishClockInactive)
	}
	if g.state == automixOpen && g.wav != nil && g.frontier == g.plan.CutAU && g.carryWait != nil {
		return 0, g.carryWait, true
	}
	if g.state == automixOpen && g.wav != nil && g.frontier == g.plan.CutAU {
		if g.carryStage && pos <= 0 {
			if paused {
				return 0, nil, true
			}
			g.stageRetries++
			if g.stageRetries < automixCarryStageRetries {
				return 0, nil, true
			}
			g.finishLocked(finishOrdinary)
		} else {
			staged := g.stage(g.plan)
			reason := finishStageRefused
			if staged {
				reason = finishStage
			}
			g.finishLocked(reason)
		}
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
	if !paused && g.runway.bytes < automixMinReadBytes {
		g.finishLocked(finishReadDeadline)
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
		paused := g.paused != nil && g.paused()
		end, published, ok := g.tryReserve(ctx, segmentEnd, pos, active, paused)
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
		g.runway.wrote(frames[i:next])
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
