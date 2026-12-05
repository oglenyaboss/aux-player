//go:build linux || darwin || windows

package browserless

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os/exec"
	"strconv"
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
	automixRemainderTTL      = 5 * time.Minute
	automixMaxRemainders     = 8
)

var automixRates = [...]int{96000, 88200, 64000, 48000, 44100, 32000, 24000, 22050, 16000, 12000, 11025, 8000, 7350}

// Window owns one exact playable-coordinate PCM range. Its fields are
// unexported and byte accessors return copies, so a caller cannot mutate audio
// after the window has been handed to another owner.
type Window struct {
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
	streamID  string
	segment   int
	skipAU    int
	rate      int
	createdAt time.Time
	expiresAt time.Time
}

type adtsFrame struct {
	start int
	end   int
}

func parseAutomixADTS(data []byte, wantRate int) ([]adtsFrame, error) {
	if wantRate != 44100 && wantRate != 48000 {
		return nil, errors.New("automix: unsupported rate")
	}
	var frames []adtsFrame
	for off := 0; off < len(data); {
		if len(data)-off < 7 || data[off] != 0xff || data[off+1]&0xf6 != 0xf0 {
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
		if profile != 2 || chanCfg != 2 || freqIdx >= len(automixRates) ||
			automixRates[freqIdx] != wantRate {
			return nil, errors.New("automix: unsupported ADTS format")
		}
		if frameLen <= headerLen || frameLen > len(data)-off {
			return nil, errors.New("automix: truncated ADTS frame")
		}
		frames = append(frames, adtsFrame{start: off, end: off + frameLen})
		off += frameLen
	}
	if len(frames) == 0 {
		return nil, errors.New("automix: no ADTS frames")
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

func decodeAutomixADTS(ctx context.Context, adts []byte, rate int) ([]byte, error) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		return nil, errors.New("automix: decoder unavailable")
	}
	cmd := exec.CommandContext(ctx, "ffmpeg", //nolint:gosec // fixed arguments and explicit decoder
		"-hide_banner", "-loglevel", "error",
		"-f", "aac", "-i", "pipe:0", "-acodec", "pcm_s16le",
		"-ar", strconv.Itoa(rate), "-ac", "2", "-f", "s16le", "pipe:1")
	cmd.Stdin = bytes.NewReader(adts)
	out := &boundedWriter{max: automixPCMLimit}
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
	return out.buf.Bytes(), nil
}

type automixManifest struct {
	bounds       []int64
	totalAU      int64
	totalSamples int64
}

func automixManifestFor(segments []segmentRef, duration time.Duration, rate int) (automixManifest, error) {
	if rate != 44100 && rate != 48000 {
		return automixManifest{}, errors.New("automix: unsupported rate")
	}
	if len(segments) == 0 || duration <= 0 {
		return automixManifest{}, errors.New("automix: no manifest or track duration")
	}
	manifest := automixManifest{bounds: make([]int64, len(segments)+1)}
	var seconds float64
	for i, seg := range segments {
		exact := seg.duration * float64(rate) / automixFramesPerAU
		aus := math.Round(exact)
		if aus < 1 || math.Abs(exact-aus) > 0.001 {
			return automixManifest{}, errors.New("automix: ambiguous segment AU boundary")
		}
		manifest.bounds[i+1] = manifest.bounds[i] + int64(aus) //nolint:gosec // rounded, bounded AU count
		seconds += seg.duration
	}
	catalogAU := duration.Seconds() * float64(rate) / automixFramesPerAU
	tolerance := 0.4 * automixFramesPerAU / float64(rate)
	if math.Abs(catalogAU-float64(manifest.bounds[len(segments)])) > tolerance ||
		math.Abs(duration.Seconds()-seconds) > tolerance ||
		math.Round(catalogAU) != float64(manifest.bounds[len(segments)]) {
		return automixManifest{}, errors.New("automix: catalog duration disagrees with manifest AUs")
	}
	manifest.totalAU = manifest.bounds[len(segments)]
	manifest.totalSamples = manifest.totalAU*automixFramesPerAU - automixEncoderTrim
	if manifest.totalSamples <= 0 {
		return automixManifest{}, errors.New("automix: track shorter than encoder trim")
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
	startAU := max(int64(0), firstNeededAU-int64(preroll))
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
		return nil, errors.New("automix: unknown stream")
	}
	return st, nil
}

func (s *StreamServer) automixFetch(ctx context.Context, st *trackStream, span automixSpan, rate int) ([]byte, []int, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	s.mu.RLock()
	segments := append([]segmentRef(nil), st.segments...)
	s.mu.RUnlock()
	client := &http.Client{Timeout: 15 * time.Second}
	var adts []byte
	aus := make([]int, span.last-span.first+1)
	for pos, idx := range automixSegmentRange(span) {
		if idx < 0 || idx >= len(segments) {
			return nil, nil, errors.New("automix: segment out of range")
		}
		var data []byte
		var err error
		if idx == 0 {
			data, _, err = s.getOrFetchSegment0(ctx, client, st)
		} else {
			data, _, err = s.fetchAndDecryptSegment(ctx, client, st, segments[idx])
		}
		if err != nil {
			return nil, nil, err
		}
		frames, err := parseAutomixADTS(data, rate)
		if err != nil {
			return nil, nil, err
		}
		if len(adts)+len(data) > automixADTSLimit {
			return nil, nil, errors.New("automix: segment window too large")
		}
		aus[pos] = len(frames)
		adts = append(adts, data...)
	}
	return adts, aus, nil
}

func automixSegmentRange(span automixSpan) []int {
	out := make([]int, 0, span.last-span.first+1)
	for i := span.first; i <= span.last; i++ {
		out = append(out, i)
	}
	return out
}

// AutomixRate validates the first segment's AAC profile, channels and rate
// without decoding or retaining audio.
func (s *StreamServer) AutomixRate(ctx context.Context, streamID string) (int, error) {
	st, err := s.automixStream(streamID)
	if err != nil {
		return 0, err
	}
	data, _, err := s.getOrFetchSegment0(ctx, &http.Client{Timeout: 15 * time.Second}, st)
	if err != nil {
		return 0, err
	}
	for _, rate := range []int{44100, 48000} {
		if frames, err := parseAutomixADTS(data, rate); err == nil && len(frames) > 0 {
			return rate, nil
		}
	}
	return 0, errors.New("automix: unsupported ADTS format")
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
	s.mu.RLock()
	segments := append([]segmentRef(nil), st.segments...)
	s.mu.RUnlock()
	manifest, err := automixManifestFor(segments, duration, rate)
	if err != nil {
		return Window{}, err
	}
	span, err := automixSelectSpan(manifest, from, to, prerollAUs)
	if err != nil {
		return Window{}, err
	}
	adts, aus, err := s.automixFetch(ctx, st, span, rate)
	if err != nil {
		return Window{}, err
	}
	var fetchedAU int64
	for pos, idx := range automixSegmentRange(span) {
		if int64(aus[pos]) != manifest.bounds[idx+1]-manifest.bounds[idx] {
			return Window{}, fmt.Errorf("automix: segment %d AU count %d, want %d",
				idx, aus[pos], manifest.bounds[idx+1]-manifest.bounds[idx])
		}
		fetchedAU += int64(aus[pos])
	}
	pcm, err := decodeAutomixADTS(ctx, adts, rate)
	if err != nil {
		return Window{}, err
	}
	if int64(len(pcm)) != fetchedAU*automixFramesPerAU*4 {
		return Window{}, errors.New("automix: decoded frame count mismatch")
	}
	begin := (from + automixEncoderTrim - span.firstAU*automixFramesPerAU) * 4
	end := (to + automixEncoderTrim - span.firstAU*automixFramesPerAU) * 4
	if begin < 0 || end > int64(len(pcm)) || end <= begin {
		return Window{}, errors.New("automix: window outside decoded preroll")
	}
	return Window{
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
// registers a bounded, single-purpose query for the HTTP AU skip. It fetches
// nothing and does not opt the stream into analysis.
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
	s.mu.RLock()
	segments := append([]segmentRef(nil), st.segments...)
	s.mu.RUnlock()
	manifest, err := automixManifestFor(segments, duration, rate)
	if err != nil {
		return Remainder{}, err
	}
	aus := head.AUs()
	headSegments := head.Segments()
	if head.StartSample() != 0 || head.FirstAU() != 0 || head.TotalSamples() != manifest.totalSamples ||
		len(aus) == 0 || len(aus) != len(headSegments) {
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
	nonceBytes := make([]byte, 16)
	if _, err := rand.Read(nonceBytes); err != nil {
		return Remainder{}, err
	}
	nonce := hex.EncodeToString(nonceBytes)
	now := time.Now()
	grant := remainderGrant{
		streamID:  streamID,
		segment:   segment,
		skipAU:    skipAU,
		rate:      rate,
		createdAt: now,
		expiresAt: now.Add(automixRemainderTTL),
	}
	s.mu.Lock()
	if s.remainders == nil {
		s.remainders = make(map[string]remainderGrant, automixMaxRemainders)
	}
	for key, old := range s.remainders {
		if now.After(old.expiresAt) {
			delete(s.remainders, key)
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
		delete(s.remainders, oldestKey)
	}
	s.remainders[nonce] = grant
	s.mu.Unlock()
	return Remainder{
		uri: fmt.Sprintf("http://127.0.0.1:%d/stream/%s/%s.aac?automix_r=%s",
			s.port, streamID, s.authToken, nonce),
		nonce:        nonce,
		streamID:     streamID,
		segment:      segment,
		skipAU:       skipAU,
		trimFrames:   trim,
		prerollAUs:   prerollAUs,
		resumeSample: resumeSample,
		totalSamples: manifest.totalSamples,
		rate:         rate,
	}, nil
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
	s.mu.Lock()
	defer s.mu.Unlock()
	grant, ok := s.remainders[nonce]
	if !ok || grant.streamID != streamID || !time.Now().Before(grant.expiresAt) {
		delete(s.remainders, nonce)
		return remainderGrant{}, false
	}
	return grant, true
}

// RevokeAutomixRemainder invalidates a prepared B coordinate before it is used.
func (s *StreamServer) RevokeAutomixRemainder(r Remainder) {
	s.mu.Lock()
	delete(s.remainders, r.nonce)
	s.mu.Unlock()
}
