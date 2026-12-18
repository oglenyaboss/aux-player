//go:build linux || darwin || windows

package browserless

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"os/exec"
	"sync"
	"time"
)

const (
	automixFramesPerAU       = 1024
	automixEncoderTrim       = 2112
	automixWindowSeconds     = 28
	automixDefaultPrerollAUs = 4
	automixMaxPrerollAUs     = 8
	automixADTSLimit         = 40 << 20
	automixPCMLimit          = 14 << 20
	automixMaxDecodedAUs     = automixPCMLimit / (automixFramesPerAU * 4)
	automixRemainderTTL      = 5 * time.Minute
	automixMaxRemainders     = 8
)

var automixRates = [...]int{96000, 88200, 64000, 48000, 44100, 32000, 24000, 22050, 16000, 12000, 11025, 8000, 7350}

// Window owns one exact playable-coordinate PCM range. Its fields are
// unexported and byte accessors return copies, so a caller cannot mutate audio
// after the window has been handed to another owner.
type Window struct {
	sourceURI    string
	source       *automixSource
	headADTS     [][]byte
	digests      segmentDigests
	pcm          []byte
	startSample  int64
	totalSamples int64
	rate         int
	firstAU      int64
	segments     []int
	aus          []int
}

func (w Window) PCM() []byte         { return bytes.Clone(w.pcm) }
func (w Window) WAV() []byte         { return automixWAV(w.PCM(), w.rate) }
func (w Window) StartSample() int64  { return w.startSample }
func (w Window) TotalSamples() int64 { return w.totalSamples }
func (w Window) Rate() int           { return w.rate }
func (w Window) Frames() int         { return len(w.pcm) / 4 }
func (w Window) FirstAU() int64      { return w.firstAU }
func (w Window) Segments() []int     { return append([]int(nil), w.segments...) }
func (w Window) AUs() []int          { return append([]int(nil), w.aus...) }

// Remainder identifies one prepared B resume. TrimFrames is the explicit
// sample trim for the sink: it covers decoder preroll and the partial AU
// before the requested playable coordinate.
type Remainder struct {
	uri          string
	nonce        string
	streamID     string
	segment      int
	skipAU       int
	trimFrames   int
	prerollAUs   int
	resumeSample int64
	totalSamples int64
	rate         int
}

func (r Remainder) URI() string         { return r.uri }
func (r Remainder) StreamID() string    { return r.streamID }
func (r Remainder) Segment() int        { return r.segment }
func (r Remainder) SkipAU() int         { return r.skipAU }
func (r Remainder) TrimFrames() int     { return r.trimFrames }
func (r Remainder) PrerollAUs() int     { return r.prerollAUs }
func (r Remainder) ResumeSample() int64 { return r.resumeSample }
func (r Remainder) TotalSamples() int64 { return r.totalSamples }
func (r Remainder) Rate() int           { return r.rate }

type remainderGrant struct {
	Remainder
	media     *remainderMedia
	createdAt time.Time
	expiresAt time.Time
	expiry    *time.Timer
}

type remainderMedia struct {
	track    *trackStream
	headADTS [][]byte
	manifest automixManifest
	mu       sync.Mutex
	served   segmentDigests
}

func (g remainderGrant) verifyTail(segment int, data []byte) error {
	m := g.media
	if _, err := m.manifest.segmentFrames(segment, data, g.rate); err != nil {
		return err
	}
	sum := sha256.Sum256(data)
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.served.matches(segment, sum) {
		return errors.New("automix: remainder segment changed")
	}
	m.served[segment] = sum
	return nil
}

type segmentDigests map[int][sha256.Size]byte

func (d segmentDigests) matches(segment int, sum [sha256.Size]byte) bool {
	expected, ok := d[segment]
	return !ok || expected == sum
}

type adtsFrame struct {
	start int
	end   int
}

func (m automixManifest) segmentFrames(segment int, data []byte, rate int) ([]adtsFrame, error) {
	return scanAutomixADTS(data, rate, m.bounds[segment+1]-m.bounds[segment])
}

func scanAutomixADTS(data []byte, wantRate int, expected int64) ([]adtsFrame, error) {
	if wantRate != 44100 && wantRate != 48000 {
		return nil, errors.New("automix: unsupported rate")
	}
	if len(data) > automixADTSLimit {
		return nil, errAutomixSegmentBound
	}
	var frames []adtsFrame
	for off := 0; off < len(data); {
		if expected > 0 && int64(len(frames)) >= expected {
			return nil, errors.New("automix: excess AUs in segment")
		}
		if len(data)-off < 7 || data[off] != 0xff || data[off+1]&0xfe != 0xf0 {
			return nil, errors.New("automix: ADTS sync lost")
		}
		profile := int((data[off+2]>>6)&0x03) + 1
		freqIdx := int((data[off+2] >> 2) & 0x0f)
		chanCfg := int(data[off+2]&0x01)<<2 | int(data[off+3]>>6)
		headerLen := 9
		if data[off+1]&0x01 != 0 {
			headerLen = 7
		}
		frameLen := int(data[off+3]&0x03)<<11 | int(data[off+4])<<3 | int(data[off+5]>>5)
		if data[off+6]&3 != 0 || profile != 2 || chanCfg != 2 || freqIdx >= len(automixRates) ||
			automixRates[freqIdx] != wantRate {
			return nil, errors.New("automix: unsupported ADTS format")
		}
		if frameLen <= headerLen || frameLen > len(data)-off {
			return nil, errors.New("automix: truncated ADTS frame")
		}
		frames = append(frames, adtsFrame{start: off, end: off + frameLen})
		off += frameLen
	}
	if len(frames) == 0 || (expected > 0 && int64(len(frames)) != expected) {
		return nil, errors.New("automix: missing ADTS frames")
	}
	return frames, nil
}

func automixWAVHeader(size, rate int) []byte {
	h := make([]byte, 44)
	copy(h, "RIFF")
	binary.LittleEndian.PutUint32(h[4:], uint32(36+size)) //nolint:gosec // bounded PCM window
	copy(h[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(h[16:], 16)
	binary.LittleEndian.PutUint16(h[20:], 1)
	binary.LittleEndian.PutUint16(h[22:], 2)
	binary.LittleEndian.PutUint32(h[24:], uint32(rate))   //nolint:gosec // validated rate
	binary.LittleEndian.PutUint32(h[28:], uint32(rate*4)) //nolint:gosec // validated rate
	binary.LittleEndian.PutUint16(h[32:], 4)
	binary.LittleEndian.PutUint16(h[34:], 16)
	copy(h[36:], "data")
	binary.LittleEndian.PutUint32(h[40:], uint32(size)) //nolint:gosec // bounded PCM window
	return h
}

func automixWAV(pcm []byte, rate int) []byte {
	return append(automixWAVHeader(len(pcm), rate), pcm...)
}

type boundedWriter struct {
	buf bytes.Buffer
	max int
}

func (b *boundedWriter) Write(p []byte) (int, error) {
	if b.buf.Len()+len(p) > b.max {
		return 0, errors.New("automix: decode output exceeds bound")
	}
	return b.buf.Write(p)
}

func decodeAutomixADTS(ctx context.Context, segments [][]byte, rate int, aus int64) ([]byte, error) {
	if aus <= 0 || aus > automixMaxDecodedAUs {
		return nil, errAutomixSegmentBound
	}
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		return nil, errors.New("automix: decoder unavailable")
	}
	cmd := exec.CommandContext(ctx, "ffmpeg", //nolint:gosec // fixed arguments and explicit decoder
		"-hide_banner", "-loglevel", "error", "-xerror", "-reinit_filter", "0",
		"-f", "aac", "-i", "pipe:0", "-acodec", "pcm_s16le", "-bitexact", "-f", "wav", "pipe:1")
	inputs := make([]io.Reader, len(segments))
	for i, data := range segments {
		inputs[i] = bytes.NewReader(data)
	}
	cmd.Stdin = io.MultiReader(inputs...)
	header := automixWAV(nil, rate)
	binary.LittleEndian.PutUint32(header[4:], math.MaxUint32)
	binary.LittleEndian.PutUint32(header[40:], math.MaxUint32)
	out := &boundedWriter{max: len(header) + int(aus)*automixFramesPerAU*4}
	cmd.Stdout = out
	stderr := &boundedWriter{max: 4096}
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("automix: ADTS decode failed: %w", err)
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	pcm, ok := bytes.CutPrefix(out.buf.Bytes(), header)
	if !ok {
		return nil, errors.New("automix: native decoded format mismatch")
	}
	if int64(len(pcm)) != aus*automixFramesPerAU*4 {
		return nil, errors.New("automix: decoded frame count mismatch")
	}
	return pcm, nil
}

type automixManifest struct {
	bounds         []int64
	totalAU        int64
	totalSamples   int64
	verifyTerminal bool
}

func automixManifestFor(segments []segmentRef, duration time.Duration, rate int) (automixManifest, error) {
	if rate != 44100 && rate != 48000 {
		return automixManifest{}, errAutomixUnsupportedRate
	}
	if len(segments) == 0 || duration <= 0 {
		return automixManifest{}, errAutomixNoManifest
	}
	manifest := automixManifest{bounds: make([]int64, len(segments)+1)}
	var padding, seconds float64
	for i, seg := range segments {
		exact := seg.duration * float64(rate) / automixFramesPerAU
		rounded := math.Round(exact)
		aus := rounded
		precise := math.Abs(exact-rounded) <= 0.001
		if i == len(segments)-1 {
			if !precise {
				aus = math.Ceil(exact)
				padding = aus - exact
				precise = true
				manifest.verifyTerminal = true
			} else if exact > rounded {
				manifest.verifyTerminal = true
			}
		}
		if !(aus >= 1 && aus <= automixMaxDecodedAUs && precise) {
			return automixManifest{}, errAutomixAmbiguousSegment
		}
		manifest.bounds[i+1] = manifest.bounds[i] + int64(aus) //nolint:gosec // rounded, bounded AU count
		seconds += seg.duration
	}
	durationAU := duration.Seconds()*float64(rate)/automixFramesPerAU + padding
	const toleranceAU = 0.4
	if math.Abs(durationAU-float64(manifest.bounds[len(segments)])) > toleranceAU ||
		math.Abs(duration.Seconds()-seconds) > toleranceAU*automixFramesPerAU/float64(rate) ||
		math.Round(durationAU) != float64(manifest.bounds[len(segments)]) {
		return automixManifest{}, errAutomixManifestDuration
	}
	manifest.totalAU = manifest.bounds[len(segments)]
	manifest.totalSamples = manifest.totalAU*automixFramesPerAU - automixEncoderTrim
	if manifest.totalSamples <= 0 {
		return automixManifest{}, errAutomixShortTrack
	}
	return manifest, nil
}

type automixSpan struct {
	first   int
	last    int
	firstAU int64
}

func automixSegmentForAU(manifest automixManifest, au int64) (int, error) {
	for i := 0; i < len(manifest.bounds)-1; i++ {
		if au >= manifest.bounds[i] && au < manifest.bounds[i+1] {
			return i, nil
		}
	}
	return 0, errors.New("automix: AU outside manifest")
}

func automixSelectSpan(manifest automixManifest, from, to int64, preroll int) (automixSpan, error) {
	if from < 0 || to <= from || to > manifest.totalSamples || preroll < 0 || preroll > automixMaxPrerollAUs {
		return automixSpan{}, errors.New("automix: invalid window request")
	}
	firstNeededAU := (from + automixEncoderTrim) / automixFramesPerAU
	lastNeededAU := (to + automixEncoderTrim - 1) / automixFramesPerAU
	startAU := max(int64(0), firstNeededAU-int64(max(preroll, automixDefaultPrerollAUs)))
	first, err := automixSegmentForAU(manifest, startAU)
	if err != nil {
		return automixSpan{}, err
	}
	last, err := automixSegmentForAU(manifest, lastNeededAU)
	if err != nil {
		return automixSpan{}, err
	}
	if first > last {
		return automixSpan{}, errors.New("automix: inconsistent segment map")
	}
	return automixSpan{first: first, last: last, firstAU: manifest.bounds[first]}, nil
}

func (s *StreamServer) automixStream(streamID string) (*trackStream, error) {
	s.mu.RLock()
	st := s.streams[streamID]
	s.mu.RUnlock()
	if st == nil {
		return nil, errAutomixUnknownStream
	}
	return st, nil
}

type automixSource struct {
	rate int
}

func (st *trackStream) nativeAutomixRate() (int, error) {
	cfg := st.audioCfg
	if st.nativeLC == nil || cfg.ObjectType != 2 || cfg.ChanConfig != 2 ||
		cfg.FreqIndex != 3 && cfg.FreqIndex != 4 || automixRates[cfg.FreqIndex] != st.nativeLC.rate {
		return 0, errAutomixNoVerifiedAACLC
	}
	return st.nativeLC.rate, nil
}

func (s *StreamServer) automixFetch(ctx context.Context, st *trackStream, span automixSpan, rate int, manifest automixManifest) ([][]byte, []int, error) {
	client := &http.Client{Timeout: 15 * time.Second}
	if manifest.bounds[span.last+1]-span.firstAU > automixMaxDecodedAUs {
		return nil, nil, errAutomixSegmentBound
	}
	var segments [][]byte
	var aus []int
	remaining := automixADTSLimit
	for idx := span.first; idx <= span.last; idx++ {
		if remaining <= 0 {
			return nil, nil, errAutomixSegmentBound
		}
		data, _, err := s.readSegment(ctx, client, st, idx, remaining)
		if err != nil {
			return nil, nil, err
		}
		frames, err := manifest.segmentFrames(idx, data, rate)
		if err != nil {
			return nil, nil, fmt.Errorf("automix: segment %d: %w", idx, err)
		}
		segments = append(segments, data)
		aus = append(aus, len(frames))
		remaining -= len(data)
	}
	return segments, aus, nil
}

func automixSegmentRange(span automixSpan) []int {
	out := make([]int, 0, span.last-span.first+1)
	for i := span.first; i <= span.last; i++ {
		out = append(out, i)
	}
	return out
}

func (s *StreamServer) AutomixRate(ctx context.Context, streamID string) (int, error) {
	st, err := s.automixStream(streamID)
	if err != nil {
		return 0, err
	}
	rate, err := st.nativeAutomixRate()
	if err != nil {
		return 0, err
	}
	manifest, err := automixManifestFor(st.segments, st.totalDur, rate)
	if err != nil {
		return 0, err
	}
	segments, _, err := s.automixFetch(ctx, st, automixSpan{}, rate, manifest)
	if err != nil {
		return 0, err
	}
	if _, err := decodeAutomixADTS(ctx, segments, rate, manifest.bounds[1]); err != nil {
		return 0, err
	}
	return rate, ctx.Err()
}

// ExtractAutomixWindow fetches and decodes only the manifest segments that
// intersect [from, to) in playable samples, plus preroll AUs before the cut.
func (s *StreamServer) ExtractAutomixWindow(ctx context.Context, streamID string, duration time.Duration,
	from, to int64, rate, prerollAUs int) (Window, error) {
	if err := ctx.Err(); err != nil {
		return Window{}, err
	}
	st, err := s.automixStream(streamID)
	if err != nil {
		return Window{}, err
	}
	if native, err := st.nativeAutomixRate(); err != nil || native != rate {
		return Window{}, errors.New("automix: unverified window format")
	}
	manifest, err := automixManifestFor(st.segments, duration, rate)
	if err != nil {
		return Window{}, err
	}
	span, err := automixSelectSpan(manifest, from, to, prerollAUs)
	if err != nil {
		return Window{}, err
	}
	segments, aus, err := s.automixFetch(ctx, st, span, rate, manifest)
	if err != nil {
		return Window{}, err
	}
	fetchedAU := manifest.bounds[span.last+1] - span.firstAU
	pcm, err := decodeAutomixADTS(ctx, segments, rate, fetchedAU)
	if err != nil {
		return Window{}, err
	}
	begin := (from + automixEncoderTrim - span.firstAU*automixFramesPerAU) * 4
	end := (to + automixEncoderTrim - span.firstAU*automixFramesPerAU) * 4
	if begin < 0 || end > int64(len(pcm)) || end <= begin {
		return Window{}, errors.New("automix: window outside decoded preroll")
	}
	digests := make(segmentDigests, len(segments))
	for i, data := range segments {
		digests[span.first+i] = sha256.Sum256(data)
	}
	if from != 0 {
		segments = nil
	}
	return Window{
		sourceURI: s.automixURI(streamID, "aac"), source: st.nativeLC,
		headADTS:     segments,
		digests:      digests,
		pcm:          bytes.Clone(pcm[begin:end]),
		startSample:  from,
		totalSamples: manifest.totalSamples,
		rate:         rate,
		firstAU:      span.firstAU,
		segments:     automixSegmentRange(span),
		aus:          aus,
	}, nil
}

// PrepareAutomixRemainder maps a playable B resume to exact head AU counts and
// registers a bounded, single-purpose query for the HTTP AU skip. It verifies
// a partial terminal AU if the head window did not already cover it.
func (s *StreamServer) PrepareAutomixRemainder(ctx context.Context, streamID string, duration time.Duration,
	resumeSample int64, head Window, prerollAUs int) (Remainder, error) {
	if err := ctx.Err(); err != nil {
		return Remainder{}, err
	}
	rate := head.Rate()
	st, err := s.automixStream(streamID)
	if err != nil {
		return Remainder{}, err
	}
	if native, err := st.nativeAutomixRate(); err != nil || native != rate || head.source != st.nativeLC || head.sourceURI != s.automixURI(streamID, "aac") {
		return Remainder{}, errors.New("automix: foreign or unverified B window")
	}
	segments := st.segments
	manifest, err := automixManifestFor(segments, duration, rate)
	if err != nil {
		return Remainder{}, err
	}
	aus := head.AUs()
	headSegments := head.Segments()
	if head.StartSample() != 0 || head.FirstAU() != 0 || head.TotalSamples() != manifest.totalSamples ||
		len(aus) == 0 || len(aus) != len(headSegments) || len(aus) != len(head.headADTS) {
		return Remainder{}, errors.New("automix: head window does not match the B manifest")
	}
	for i, n := range aus {
		want := headSegments[i]
		if n <= 0 || want < 0 || want >= len(segments) || want != i ||
			int64(n) != manifest.bounds[want+1]-manifest.bounds[want] {
			return Remainder{}, errors.New("automix: invalid head AU map")
		}
	}
	if resumeSample < 0 || resumeSample >= head.TotalSamples() || prerollAUs < 0 || prerollAUs > automixMaxPrerollAUs {
		return Remainder{}, errors.New("automix: invalid B resume")
	}
	prerollAUs = max(prerollAUs, automixDefaultPrerollAUs)
	physical := resumeSample + automixEncoderTrim
	targetAU := physical / automixFramesPerAU
	var headAU int64
	for _, n := range aus {
		headAU += int64(n)
	}
	if targetAU >= headAU {
		return Remainder{}, errors.New("automix: B resume outside extracted head")
	}
	startAU := max(int64(0), targetAU-int64(prerollAUs))
	segment, skipAU, err := automixHeadSegment(headSegments, aus, startAU)
	if err != nil {
		return Remainder{}, err
	}
	trim := int(physical - startAU*automixFramesPerAU) //nolint:gosec // bounded by preroll and one AU
	if trim <= 0 || trim > (prerollAUs+1)*automixFramesPerAU {
		return Remainder{}, errors.New("automix: invalid B trim")
	}
	served := make(segmentDigests)
	if manifest.verifyTerminal {
		last := len(segments) - 1
		if len(headSegments) == len(segments) {
			sum, ok := head.digests[last]
			if !ok {
				return Remainder{}, errAutomixAmbiguousSegment
			}
			served[last] = sum
		} else {
			span := automixSpan{first: last, last: last, firstAU: manifest.bounds[last]}
			terminal, _, err := s.automixFetch(ctx, st, span, rate, manifest)
			if err != nil {
				return Remainder{}, err
			}
			if len(terminal) != 1 {
				return Remainder{}, errAutomixAmbiguousSegment
			}
			served[last] = sha256.Sum256(terminal[0])
		}
	}
	nonceBytes := make([]byte, 16)
	if _, err := rand.Read(nonceBytes); err != nil {
		return Remainder{}, err
	}
	nonce := hex.EncodeToString(nonceBytes)
	r := Remainder{
		uri:   s.automixURI(streamID, "aac") + "?automix_r=" + nonce,
		nonce: nonce, streamID: streamID, segment: segment, skipAU: skipAU,
		trimFrames: trim, prerollAUs: prerollAUs, resumeSample: resumeSample,
		totalSamples: manifest.totalSamples, rate: rate,
	}
	now := time.Now()
	grant := remainderGrant{
		Remainder: r, createdAt: now, expiresAt: now.Add(automixRemainderTTL),
		media: &remainderMedia{
			track: st, headADTS: append([][]byte(nil), head.headADTS[segment:]...),
			manifest: manifest, served: served,
		},
	}
	if err := ctx.Err(); err != nil {
		return Remainder{}, err
	}
	if !s.registerRemainderGrant(grant) {
		return Remainder{}, errors.New("automix: stream server closed")
	}
	return r, nil
}

func (s *StreamServer) registerRemainderGrant(grant remainderGrant) bool {
	s.remainderMu.Lock()
	defer s.remainderMu.Unlock()
	if s.closed {
		return false
	}
	if s.remainders == nil {
		s.remainders = make(map[string]remainderGrant, automixMaxRemainders)
	}
	now := time.Now()
	for key, old := range s.remainders {
		if now.After(old.expiresAt) {
			s.dropRemainderLocked(key)
		}
	}
	if len(s.remainders) >= automixMaxRemainders {
		var oldestKey string
		var oldest time.Time
		for key, old := range s.remainders {
			if oldestKey == "" || old.createdAt.Before(oldest) {
				oldestKey, oldest = key, old.createdAt
			}
		}
		s.dropRemainderLocked(oldestKey)
	}
	grant.expiry = time.AfterFunc(automixRemainderTTL, func() { s.RevokeAutomixRemainder(grant.Remainder) })
	s.remainders[grant.nonce] = grant
	return true
}

func (s *StreamServer) freshRemainderGrant(from remainderGrant) (Remainder, bool) {
	if from.media == nil || from.streamID == "" {
		return Remainder{}, false
	}
	from.media.mu.Lock()
	served := make(segmentDigests, len(from.media.served))
	maps.Copy(served, from.media.served)
	media := &remainderMedia{
		track: from.media.track, headADTS: append([][]byte(nil), from.media.headADTS...),
		manifest: from.media.manifest, served: served,
	}
	from.media.mu.Unlock()
	nonceBytes := make([]byte, 16)
	if _, err := rand.Read(nonceBytes); err != nil {
		return Remainder{}, false
	}
	r := from.Remainder
	r.nonce = hex.EncodeToString(nonceBytes)
	r.uri = s.automixURI(r.streamID, "aac") + "?automix_r=" + r.nonce
	now := time.Now()
	grant := remainderGrant{
		Remainder: r, createdAt: now, expiresAt: now.Add(automixRemainderTTL), media: media,
	}
	if !s.registerRemainderGrant(grant) {
		return Remainder{}, false
	}
	return r, true
}

func automixHeadSegment(segments, aus []int, au int64) (int, int, error) {
	var first int64
	for i, n := range aus {
		if au >= first && au < first+int64(n) {
			return segments[i], int(au - first), nil
		}
		first += int64(n)
	}
	return 0, 0, errors.New("automix: AU outside extracted head segments")
}

func (s *StreamServer) automixRemainderFor(nonce, streamID string) (remainderGrant, bool) {
	if nonce == "" {
		return remainderGrant{}, false
	}
	s.remainderMu.Lock()
	defer s.remainderMu.Unlock()
	grant, ok := s.remainders[nonce]
	if !ok || grant.streamID != streamID {
		return remainderGrant{}, false
	}
	if !time.Now().Before(grant.expiresAt) {
		s.dropRemainderLocked(nonce)
		return remainderGrant{}, false
	}
	grant.expiry = nil
	return grant, true
}

// RevokeAutomixRemainder invalidates a prepared B coordinate before it is used.
func (s *StreamServer) RevokeAutomixRemainder(r Remainder) {
	s.remainderMu.Lock()
	s.dropRemainderLocked(r.nonce)
	s.remainderMu.Unlock()
}

func (s *StreamServer) dropRemainderLocked(nonce string) {
	if g, ok := s.remainders[nonce]; ok {
		g.expiry.Stop()
		delete(s.remainders, nonce)
	}
}
