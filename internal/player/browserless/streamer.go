//go:build linux || darwin || windows

package browserless

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/oglenyaboss/aux-player/internal/player/browserless/cdm"
	"github.com/oglenyaboss/aux-player/internal/player/browserless/license"
	"github.com/oglenyaboss/aux-player/internal/player/browserless/mp4"
)

type segmentRef struct {
	uri      string
	offset   int64
	length   int64
	duration float64
}

type trackStream struct {
	trackID   string
	kid       []byte
	keyURI    string
	keyServer string
	audioCfg  mp4.AudioConfig
	nativeLC  *automixSource
	baseURI   string
	segments  []segmentRef
	totalDur  time.Duration
	createdAt time.Time

	seg0Once sync.Once
	seg0Lock chan struct{}
	seg0AAC  []byte

	segAUMu sync.Mutex
	segAU   []int64 // measured AU count per segment, 0 = unmeasured
}

func (st *trackStream) segmentAUCount(i int) (int64, bool) {
	st.segAUMu.Lock()
	defer st.segAUMu.Unlock()
	if i < 0 || i >= len(st.segAU) {
		return 0, false
	}
	return st.segAU[i], st.segAU[i] > 0
}

func (st *trackStream) storeSegmentAU(i int, n int64) {
	if n <= 0 {
		return
	}
	st.segAUMu.Lock()
	defer st.segAUMu.Unlock()
	if st.segAU == nil {
		st.segAU = make([]int64, len(st.segments))
	}
	if i >= 0 && i < len(st.segAU) {
		st.segAU[i] = n
	}
}

func (st *trackStream) setAudioConfig(init []byte, complete bool) {
	st.audioCfg, _ = mp4.ParseAudioConfig(init)
	st.nativeLC = nil
	if complete && mp4.MatchesNativeAACLC(init, st.audioCfg) {
		st.nativeLC = &automixSource{rate: automixRates[st.audioCfg.FreqIndex]}
	}
}

type seekSource struct {
	id    string
	track *trackStream
}

// StreamServer manages local HTTP streaming for decrypted Apple Music tracks.
type StreamServer struct {
	cdmEngine *cdm.CDM
	licClient *license.Client
	listener  net.Listener
	server    *http.Server
	port      int
	authToken string

	mu               sync.RWMutex
	streams          map[string]*trackStream
	seekSource       atomic.Pointer[seekSource]
	remainders       map[string]remainderGrant
	remainderMu      sync.Mutex
	remainderReaders int
	closed           bool
	gates            automixGates
	serverCert       []byte
	segs             *segCache
	debug            *automixDebug

	decrypt func(segData []byte, st *trackStream) ([]byte, error)

	// onFail and onLog are set once, before the first stream is prepared.
	// The local client cannot be told why a stream stopped once the 200 has
	// gone out, so this is the only place a failure can be reported.
	onFail func(streamID string, err error)
	onLog  func(msg string)
}

// logWriter adapts onLog for http.Server.ErrorLog.
type logWriter struct{ s *StreamServer }

func (lw logWriter) Write(b []byte) (int, error) {
	if lw.s.onLog != nil {
		lw.s.onLog(strings.TrimSpace(string(b)))
	}
	return len(b), nil
}

// NewStreamServer creates and starts a local loopback HTTP server.
func NewStreamServer(cdmEngine *cdm.CDM, licClient *license.Client) (*StreamServer, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("failed to bind loopback stream listener: %w", err)
	}

	tokenBytes := make([]byte, 16)
	if _, err := rand.Read(tokenBytes); err != nil {
		_ = ln.Close()
		return nil, fmt.Errorf("failed to generate stream auth token: %w", err)
	}
	authToken := hex.EncodeToString(tokenBytes)

	port := ln.Addr().(*net.TCPAddr).Port
	s := &StreamServer{
		cdmEngine:  cdmEngine,
		licClient:  licClient,
		listener:   ln,
		port:       port,
		authToken:  authToken,
		streams:    make(map[string]*trackStream),
		remainders: make(map[string]remainderGrant),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/stream/", s.handleStream)

	s.server = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		// Route net/http's own errors to the debug log: stderr would corrupt the TUI.
		ErrorLog: log.New(logWriter{s}, "browserless stream: ", 0),
	}

	go func() {
		_ = s.server.Serve(ln)
	}()

	return s, nil
}

// SetSegmentCache attaches an on-disk cache of encrypted segments; a nil
// cache disables it.
func (s *StreamServer) SetSegmentCache(c *segCache) {
	s.segs = c
}

// PrepareTrack resolves Apple Music playback metadata, acquires the Widevine license,
// parses the HLS manifest, and returns a local HTTP streaming URL and total duration.
func (s *StreamServer) PrepareTrack(ctx context.Context, trackID string, prefer256k bool) (string, time.Duration, error) {
	// 1. Fetch playback info via MZPlay
	info, err := s.licClient.FetchPlaybackInfo(ctx, trackID, prefer256k)
	if err != nil {
		return "", 0, fmt.Errorf("fetch playback info: %w", err)
	}

	// 2. Fetch server cert if not cached
	s.mu.Lock()
	if s.serverCert == nil {
		cert, err := s.licClient.FetchServerCertificate(ctx, info.WidevineCertURL)
		if err != nil {
			s.mu.Unlock()
			return "", 0, fmt.Errorf("fetch server cert: %w", err)
		}
		if err := s.cdmEngine.SetServerCertificate(cert); err != nil {
			s.mu.Unlock()
			return "", 0, fmt.Errorf("set server cert: %w", err)
		}
		s.serverCert = cert
	}
	s.mu.Unlock()

	// 3. Download HLS playlist
	hlsReq, err := http.NewRequestWithContext(ctx, http.MethodGet, info.HLSPlaylistURL, nil)
	if err != nil {
		return "", 0, err
	}
	hlsResp, err := http.DefaultClient.Do(hlsReq)
	if err != nil {
		return "", 0, fmt.Errorf("fetch playlist: %w", err)
	}
	defer func() { _ = hlsResp.Body.Close() }()

	if hlsResp.StatusCode != http.StatusOK {
		return "", 0, fmt.Errorf("fetch playlist status %d: %s", hlsResp.StatusCode, hlsResp.Status)
	}

	playlistBytes, err := io.ReadAll(hlsResp.Body)
	if err != nil {
		return "", 0, fmt.Errorf("read playlist: %w", err)
	}

	// 4. Parse HLS playlist
	lines := strings.Split(string(playlistBytes), "\n")
	var keyURI string
	var initURI, firstMap string
	uncertainInit := false
	var initOffset, initLength int64
	var nextByteRangeEnd int64
	var segments []segmentRef
	var currDuration float64
	for i := 0; i < len(lines); i++ {
		line := strings.TrimSpace(lines[i])
		switch {
		case strings.HasPrefix(line, "#EXT-X-KEY:"):
			if _, rest, ok := strings.Cut(line, "URI=\""); ok {
				if uri, _, ok := strings.Cut(rest, "\""); ok {
					keyURI = uri
				}
			}
		case strings.HasPrefix(line, "#EXT-X-MAP:"):
			if firstMap == "" {
				firstMap = line
				uncertainInit = len(segments) != 0
			} else if line != firstMap {
				uncertainInit = true
			}
			if _, rest, ok := strings.Cut(line, "URI=\""); ok {
				if uri, _, ok := strings.Cut(rest, "\""); ok {
					initURI = uri
				}
			}
			if _, rest, ok := strings.Cut(line, "BYTERANGE=\""); ok {
				if rangeStr, _, ok := strings.Cut(rest, "\""); ok {
					if lStr, oStr, hasAt := strings.Cut(rangeStr, "@"); hasAt {
						var lerr, oerr error
						initLength, lerr = strconv.ParseInt(strings.TrimSpace(lStr), 10, 64)
						initOffset, oerr = strconv.ParseInt(strings.TrimSpace(oStr), 10, 64)
						uncertainInit = uncertainInit || lerr != nil || oerr != nil
					} else {
						initLength, _ = strconv.ParseInt(strings.TrimSpace(rangeStr), 10, 64)
						initOffset = 0
					}
					uncertainInit = uncertainInit || initLength <= 0 || initOffset < 0
					nextByteRangeEnd = initOffset + initLength
				} else {
					uncertainInit = true
				}
			} else if strings.Contains(line, "BYTERANGE=") {
				uncertainInit = true
			}
		case strings.HasPrefix(line, "#EXTINF:"):
			val := strings.TrimPrefix(line, "#EXTINF:")
			if idx := strings.IndexByte(val, ','); idx != -1 {
				val = val[:idx]
			}
			dur, _ := strconv.ParseFloat(strings.TrimSpace(val), 64)
			currDuration = dur
		case strings.HasPrefix(line, "#EXT-X-BYTERANGE:"):
			rangeSpec := strings.TrimSpace(strings.TrimPrefix(line, "#EXT-X-BYTERANGE:"))
			var l, o int64
			if lStr, oStr, hasAt := strings.Cut(rangeSpec, "@"); hasAt {
				l, _ = strconv.ParseInt(strings.TrimSpace(lStr), 10, 64)
				o, _ = strconv.ParseInt(strings.TrimSpace(oStr), 10, 64)
			} else {
				l, _ = strconv.ParseInt(rangeSpec, 10, 64)
				o = nextByteRangeEnd
			}
			nextByteRangeEnd = o + l
			for i+1 < len(lines) && strings.HasPrefix(strings.TrimSpace(lines[i+1]), "#") {
				i++
			}
			if i+1 < len(lines) && strings.TrimSpace(lines[i+1]) != "" {
				i++
				segURI := strings.TrimSpace(lines[i])
				segments = append(segments, segmentRef{
					uri:      segURI,
					offset:   o,
					length:   l,
					duration: currDuration,
				})
			}
		case !strings.HasPrefix(line, "#") && line != "":
			segments = append(segments, segmentRef{
				uri:      line,
				duration: currDuration,
			})
		}
	}

	if keyURI == "" {
		return "", 0, fmt.Errorf("no key URI found in playlist")
	}
	b64KID := strings.TrimPrefix(keyURI, "data:;base64,")
	kidBytes, err := base64.StdEncoding.DecodeString(b64KID)
	if err != nil || len(kidBytes) != 16 {
		return "", 0, fmt.Errorf("invalid KID (%s): %w", keyURI, err)
	}

	// 5. Generate CDM challenge & acquire license
	if err := s.acquireKey(ctx, info.HLSKeyServerURL, keyURI, kidBytes, trackID); err != nil {
		return "", 0, err
	}

	// 6. Base URI & Init segment
	baseURI := info.HLSPlaylistURL
	if lastSlash := strings.LastIndex(baseURI, "/"); lastSlash != -1 {
		baseURI = baseURI[:lastSlash+1]
	}

	var initBytes []byte
	var completeInit bool
	if initURI != "" {
		initBytes, completeInit = readTrackInit(ctx, baseURI+initURI, initOffset, initLength)
	}

	// Calculate total duration
	var totalSeconds float64
	for _, seg := range segments {
		totalSeconds += seg.duration
	}
	totalDur := time.Duration(totalSeconds * float64(time.Second))

	streamID := fmt.Sprintf("%s-%d", trackID, time.Now().UnixNano())
	st := &trackStream{
		trackID:   trackID,
		kid:       kidBytes,
		keyURI:    keyURI,
		keyServer: info.HLSKeyServerURL,
		baseURI:   baseURI,
		segments:  segments,
		totalDur:  totalDur,
		createdAt: time.Now(),
	}

	st.setAudioConfig(initBytes, completeInit && !uncertainInit)

	s.mu.Lock()
	// Prune inactive/stale streams older than 2 hours
	now := time.Now()
	for id, stream := range s.streams {
		if now.Sub(stream.createdAt) > 2*time.Hour {
			delete(s.streams, id)
		}
	}
	s.streams[streamID] = st
	s.mu.Unlock()

	// Warm decrypted segment 0 asynchronously so both initial playback and
	// seek-to-start (0:00) can write the first ~10s of ADTS frames immediately
	// without waiting for an upstream CDN round-trip.
	if len(segments) > 0 && s.cdmEngine != nil {
		go func() {
			warmCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			_, _, _ = s.getOrFetchSegment0(warmCtx, &http.Client{Timeout: 10 * time.Second}, st)
		}()
	}

	streamURL := fmt.Sprintf("http://127.0.0.1:%d/stream/%s/%s.aac", s.port, streamID, s.authToken)
	return streamURL, totalDur, nil
}

func readTrackInit(ctx context.Context, uri string, offset, length int64) ([]byte, bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, uri, nil)
	if err != nil {
		return nil, false
	}
	if length > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", offset, offset+length-1))
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, false
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return nil, false
	}
	data, err := io.ReadAll(resp.Body)
	return data, err == nil && exactSegmentRange(resp, offset, length) && (length == 0 || int64(len(data)) == length)
}

func exactSegmentRange(resp *http.Response, offset, length int64) bool {
	if length == 0 {
		return offset == 0 && resp.StatusCode == http.StatusOK && len(resp.Header.Values("Content-Range")) == 0
	}
	last := offset + length - 1
	if length < 0 || offset < 0 || last < offset || resp.StatusCode != http.StatusPartialContent {
		return false
	}
	total, ok := strings.CutPrefix(resp.Header.Get("Content-Range"), fmt.Sprintf("bytes %d-%d/", offset, last))
	if !ok {
		return false
	}
	if total == "*" {
		return true
	}
	size, err := strconv.ParseInt(total, 10, 64)
	return err == nil && size > last
}

// streamIDFromURL returns the stream ID a PrepareTrack URL carries.
func streamIDFromURL(streamURL string) string {
	_, rest, _ := strings.Cut(streamURL, "/stream/")
	id, _, _ := strings.Cut(rest, "/")
	return id
}

func (s *StreamServer) fullSource(id string, seek bool) *trackStream {
	if pin := s.seekSource.Load(); seek && pin != nil && pin.id == id {
		return pin.track
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.streams[id]
}

// seekLineManifestFor maps segment EXTINF durations to AU bounds for
// precise line jumps. Unlike the AutoMix manifest it tolerates EXTINF
// values rounded to milliseconds (e.g. a nominal 6.000 s segment holding
// 258 AUs): each segment's AU count is its duration rounded to the nearest
// AU, which is exact for millisecond-rounded durations, and the streamer
// verifies the count against the actual ADTS frames before serving.
func seekLineManifestFor(segments []segmentRef, duration time.Duration, rate int) (automixManifest, error) {
	if rate != 44100 && rate != 48000 {
		return automixManifest{}, errAutomixUnsupportedRate
	}
	if len(segments) == 0 || duration <= 0 {
		return automixManifest{}, errAutomixNoManifest
	}
	manifest := automixManifest{bounds: make([]int64, len(segments)+1)}
	for i, seg := range segments {
		if seg.duration <= 0 {
			return automixManifest{}, errAutomixAmbiguousSegment
		}
		aus := int64(math.Round(seg.duration * float64(rate) / automixFramesPerAU)) //nolint:gosec // bounded below
		if aus < 1 || aus > automixMaxDecodedAUs {
			return automixManifest{}, errAutomixAmbiguousSegment
		}
		manifest.bounds[i+1] = manifest.bounds[i] + aus
	}
	durationAU := duration.Seconds() * float64(rate) / automixFramesPerAU
	if math.Abs(durationAU-float64(manifest.bounds[len(segments)])) > float64(len(segments))+0.5 {
		return automixManifest{}, errAutomixManifestDuration
	}
	manifest.totalAU = manifest.bounds[len(segments)]
	manifest.totalSamples = manifest.totalAU*automixFramesPerAU - automixEncoderTrim
	if manifest.totalSamples <= 0 {
		return automixManifest{}, errAutomixShortTrack
	}
	return manifest, nil
}

// measuredSeekLineBounds resolves AU boundaries for a line jump:
// segments whose EXTINF pins the AU count (within 0.06 AU of an integer)
// keep the rounded estimate, ambiguous ones are measured from the actual
// ADTS frames (cached on the trackStream once served or fetched here).
// It accumulates bounds from the first segment until startAU falls
// inside the segment just measured, or every segment is measured;
// pass math.MaxInt64 to measure the whole track. The returned bounds
// always start at 0 and are partial exactly when startAU was found.
// Fetching follows ctx (bounded to 15 s), so callers must not hold the
// player locks across it.
func (s *StreamServer) measuredSeekLineBounds(ctx context.Context, st *trackStream, startAU int64, rate int, est automixManifest) ([]int64, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	client := &http.Client{Timeout: 15 * time.Second}
	bounds := make([]int64, 1, len(st.segments)+1)
	bound := int64(0)
	for i := range st.segments {
		count, ok := st.segmentAUCount(i)
		if !ok {
			estCount := est.bounds[i+1] - est.bounds[i]
			exact := st.segments[i].duration * float64(rate) / automixFramesPerAU
			switch {
			case math.Abs(exact-float64(estCount)) <= 0.06:
				count = estCount
				st.storeSegmentAU(i, count)
			case s == nil:
				count = estCount
			default:
				data, _, err := s.readSegment(ctx, client, st, i, 0)
				if err != nil {
					return bounds, err
				}
				frames, err := scanAutomixADTS(data, rate, 0)
				if err != nil {
					return bounds, err
				}
				count = int64(len(frames))
				st.storeSegmentAU(i, count)
			}
		}
		bound += count
		bounds = append(bounds, bound)
		if startAU < bound {
			return bounds, nil
		}
	}
	return bounds, nil
}

// seekLineSegmentForAU finds the segment holding au within measured
// cumulative AU bounds.
func seekLineSegmentForAU(bounds []int64, au int64) (int, error) {
	for i := range bounds {
		if au < bounds[i] {
			return i - 1, nil
		}
	}
	return 0, errors.New("automix: AU outside manifest")
}

// SeekTarget resolves a target playback timestamp into the starting HLS segment
// index and that segment's exact starting time offset within the track.
func (s *StreamServer) SeekTarget(streamID string, target time.Duration) (int, time.Duration, bool) {
	st := s.fullSource(streamID, true)
	if st == nil || len(st.segments) == 0 {
		return 0, 0, false
	}
	if target <= 0 {
		return 0, 0, true
	}
	targetSec := target.Seconds()
	var acc float64
	for i, seg := range st.segments {
		if acc+seg.duration > targetSec || i == len(st.segments)-1 {
			return i, time.Duration(acc * float64(time.Second)), true
		}
		acc += seg.duration
	}
	return 0, 0, true
}

func (s *StreamServer) handleStream(w http.ResponseWriter, r *http.Request) {
	// Verify request is from loopback interface
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}

	// Verify Host header points to local loopback
	reqHost := r.Host
	if h, _, err := net.SplitHostPort(reqHost); err == nil {
		reqHost = h
	}
	if reqHost != "127.0.0.1" && reqHost != "localhost" {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}

	// Path format: /stream/{streamID}/{token}.aac
	path := strings.TrimPrefix(r.URL.Path, "/stream/")
	parts := strings.SplitN(path, "/", 2)
	if len(parts) != 2 {
		http.NotFound(w, r)
		return
	}
	streamID := parts[0]
	filePart := parts[1]
	if strings.HasSuffix(filePart, ".wav") {
		if filePart != s.authToken+".wav" {
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		s.serveAutomixBridge(w, r, streamID)
		return
	}
	token := strings.TrimSuffix(filePart, ".aac")
	if token != s.authToken {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	query := r.URL.Query()
	seek := query.Has("start_seg") || query.Has("t")
	var gate *AutomixGate
	var grant remainderGrant
	if key := query.Get("automix_a"); key != "" && !seek {
		var ok bool
		gate, grant, ok = s.gates.claim(r, key)
		if !ok {
			http.Error(w, "Conflict", http.StatusConflict)
			return
		}
		if gate != nil {
			defer gate.endRequest()
		}
	}

	if nonce := query.Get("automix_r"); nonce != "" && !seek && grant.media == nil {
		var ok bool
		if grant, ok = s.httpAutomixRemainder(nonce, streamID); !ok {
			http.Error(w, "Bad Request", http.StatusBadRequest)
			return
		}
	}
	var st *trackStream
	if grant.media == nil {
		if gate != nil {
			st = gate.track
		} else {
			st = s.fullSource(streamID, seek)
		}
		if st == nil {
			http.NotFound(w, r)
			return
		}
	} else {
		st = grant.media.track
		s.remainderMu.Lock()
		if s.closed || s.remainderReaders >= automixMaxRemainders {
			s.remainderMu.Unlock()
			http.Error(w, "Busy", http.StatusServiceUnavailable)
			return
		}
		s.remainderReaders++
		s.remainderMu.Unlock()
		defer func() {
			s.remainderMu.Lock()
			s.remainderReaders--
			s.remainderMu.Unlock()
		}()
	}

	startSeg, skipAU := 0, 0
	if grant.media != nil {
		startSeg, skipAU = grant.segment, grant.skipAU
	} else if qSeg := query.Get("start_seg"); qSeg != "" {
		if val, err := strconv.Atoi(qSeg); err == nil && val >= 0 && val < len(st.segments) {
			startSeg = val
		}
	} else if qTime := query.Get("t"); qTime != "" {
		if sec, err := strconv.ParseFloat(qTime, 64); err == nil && sec > 0 {
			var acc float64
			for i, seg := range st.segments {
				if acc+seg.duration > sec {
					startSeg = i
					break
				}
				acc += seg.duration
			}
		}
	}
	var fallbackManifest automixManifest
	var fallbackRate int
	var hasFallback bool
	if gate != nil && grant.media == nil {
		gate.mu.Lock()
		startSeg, skipAU = gate.startSeg, gate.startSkip
		fallbackManifest, fallbackRate, hasFallback = gate.manifest, gate.rate, true
		gate.mu.Unlock()
	} else if grant.media == nil && query.Has("seek_skip") {
		if val, err := strconv.Atoi(query.Get("seek_skip")); err == nil && val >= 0 {
			skipAU = val
		}
		if rate, rerr := st.nativeAutomixRate(); rerr == nil {
			if manifest, merr := seekLineManifestFor(st.segments, st.totalDur, rate); merr == nil {
				fallbackManifest, fallbackRate, hasFallback = manifest, rate, true
			}
		}
	}

	w.Header().Set("Content-Type", "audio/aac")
	w.Header().Set("Cache-Control", "no-cache")
	flusher, _ := w.(http.Flusher)
	if gate != nil && flusher != nil {
		flusher.Flush()
	}

	ctx := r.Context()
	client := &http.Client{Timeout: 15 * time.Second}

	// fail reports why the stream stopped early, then aborts the response so
	// the client sees a truncated body rather than a clean end of stream. A
	// cancelled request is the client going away on skip or stop, not a
	// failure, and is not reported.
	fail := func(seg int, stage string, err error) {
		if ctx.Err() != nil {
			return
		}
		if s.onFail != nil {
			s.onFail(streamID, fmt.Errorf("stream %s: segment %d/%d: %s: %w", st.trackID, seg+1, len(st.segments), stage, err))
		}
		panic(http.ErrAbortHandler)
	}
	write := func(i int, data []byte) bool {
		if _, err := w.Write(data); err != nil {
			if ctx.Err() == nil && s.onLog != nil {
				s.onLog(fmt.Sprintf("browserless stream: %s: segment %d/%d: write: %v", st.trackID, i+1, len(st.segments), err))
			}
			return false
		}
		if flusher != nil {
			flusher.Flush()
		}
		return true
	}

	for i := startSeg; i < len(st.segments); i++ {
		select {
		case <-ctx.Done():
			return
		default:
		}

		var reserved int64
		if gate != nil {
			var ok bool
			if reserved, ok = gate.reserve(ctx, gate.manifest.bounds[i+1]); !ok {
				return
			}
		}

		var aacData []byte
		if grant.media != nil && i-startSeg < len(grant.media.headADTS) {
			aacData = grant.media.headADTS[i-startSeg]
		} else {
			var stage string
			var err error
			limit := 0
			if grant.media != nil {
				limit = automixADTSLimit
			}
			aacData, stage, err = s.readSegment(ctx, client, st, i, limit)
			if err != nil {
				fail(i, stage, err)
				return
			}
			if grant.media != nil {
				if err := grant.verifyTail(i, aacData); err != nil {
					fail(i, "remainder", err)
					return
				}
			}
		}

		if grant.media == nil {
			if rate, rerr := st.nativeAutomixRate(); rerr == nil {
				if frames, ferr := scanAutomixADTS(aacData, rate, 0); ferr == nil {
					st.storeSegmentAU(i, int64(len(frames)))
				}
			}
		}

		if gate != nil {
			if frames := gate.segmentFrames(i, aacData); frames != nil {
				skip := 0
				if i == startSeg {
					skip = skipAU
				}
				if !gate.writeSegment(ctx, i, skip, reserved, frames, aacData, write) {
					return
				}
				continue
			}
			gate = nil
		}
		if i == startSeg && skipAU > 0 {
			skipManifest, skipRate := fallbackManifest, fallbackRate
			if grant.media != nil {
				skipManifest, skipRate = grant.media.manifest, grant.rate
			} else if !hasFallback {
				fail(i, "prepared AU skip", errors.New("AU skip without a manifest"))
				return
			}
			var frames []adtsFrame
			var err error
			if grant.media != nil {
				frames, err = skipManifest.segmentFrames(i, aacData, skipRate)
			} else {
				// The skip was computed against measured boundaries; the
				// segment's own EXTINF estimate may be off by an AU, so
				// locate the frames as served instead of demanding the
				// estimate.
				frames, err = scanAutomixADTS(aacData, skipRate, 0)
			}
			if err != nil || skipAU >= len(frames) {
				fail(i, "prepared AU skip", fmt.Errorf("AU %d outside segment", skipAU))
				return
			}
			aacData = aacData[frames[skipAU].start:]
		}

		if !write(i, aacData) {
			return
		}
	}
}

func (s *StreamServer) getOrFetchSegment0(ctx context.Context, client *http.Client, st *trackStream) ([]byte, string, error) {
	return s.readSegment(ctx, client, st, 0, 0)
}

func (s *StreamServer) readSegment(ctx context.Context, client *http.Client, st *trackStream, i int, limit int) ([]byte, string, error) {
	if i < 0 || i >= len(st.segments) {
		return nil, "fetch", errors.New("segment outside manifest")
	}
	seg := st.segments[i]
	if i != 0 {
		return s.fetchSegmentAudio(ctx, client, st, seg, limit)
	}
	st.seg0Once.Do(func() { st.seg0Lock = make(chan struct{}, 1) })
	select {
	case st.seg0Lock <- struct{}{}:
	case <-ctx.Done():
		return nil, "fetch", ctx.Err()
	}
	if limit > 0 {
		<-st.seg0Lock
		if err := ctx.Err(); err != nil {
			return nil, "fetch", err
		}
		return s.fetchSegmentAudio(ctx, client, st, seg, limit)
	}
	defer func() { <-st.seg0Lock }()
	if len(st.seg0AAC) > 0 {
		return st.seg0AAC, "", nil
	}
	aacData, stage, err := s.fetchAndDecryptSegment(ctx, client, st, seg)
	if err != nil {
		return nil, stage, err
	}
	st.seg0AAC = aacData
	return aacData, "", nil
}

func (s *StreamServer) fetchAndDecryptSegment(ctx context.Context, client *http.Client, st *trackStream, seg segmentRef) ([]byte, string, error) {
	return s.fetchSegmentAudio(ctx, client, st, seg, 0)
}

func (s *StreamServer) fetchSegmentAudio(ctx context.Context, client *http.Client, st *trackStream, seg segmentRef, limit int) ([]byte, string, error) {
	segURL := seg.uri
	if !strings.HasPrefix(segURL, "http://") && !strings.HasPrefix(segURL, "https://") {
		segURL = st.baseURI + seg.uri
	}

	// Only the encrypted bytes that fetchSegmentWithRetry returns are
	// cached; decryption always happens in memory.
	key := segKey(st.kid, seg)
	cache := s.segs
	if limit > 0 {
		cache = nil
	}
	segData, fromCache := cache.get(key, seg.length)
	if !fromCache {
		var stage string
		var err error
		segData, stage, err = downloadSegment(ctx, client, segURL, seg.offset, seg.length, limit)
		if err != nil {
			return nil, stage, err
		}
		cache.put(key, segData)
	}

	aacData, err := s.decryptSeg(segData, st, limit)
	if errors.Is(err, cdm.ErrNoKey) {
		// The license expires some time after it was acquired, so a track
		// paused long enough, or prefetched long before it plays, needs a new
		// one to go on.
		if err := s.acquireKey(ctx, st.keyServer, st.keyURI, st.kid, st.trackID); err != nil {
			return nil, "relicense", err
		}
		aacData, err = s.decryptSeg(segData, st, limit)
	}
	if err != nil && fromCache && !errors.Is(err, cdm.ErrNoKey) {
		// Cached bytes that fail to decrypt may be corrupt: drop them, fetch
		// fresh ciphertext once and try again.
		cache.drop(key)
		fresh, stage, ferr := fetchSegmentWithRetry(ctx, client, segURL, seg.offset, seg.length)
		if ferr != nil {
			return nil, stage, ferr
		}
		segData = fresh
		cache.put(key, segData)
		aacData, err = s.decryptSeg(segData, st, limit)
	}
	if err != nil {
		if !errors.Is(err, cdm.ErrNoKey) {
			cache.drop(key)
		}
		return nil, "decrypt", err
	}
	if limit > 0 {
		if len(aacData) > limit {
			return nil, "decrypt", errAutomixSegmentBound
		}
		if err := ctx.Err(); err != nil {
			return nil, "decrypt", err
		}
	}
	return aacData, "", nil
}

func (s *StreamServer) decryptSeg(segData []byte, st *trackStream, limit int) ([]byte, error) {
	if s.decrypt != nil {
		return s.decrypt(segData, st)
	}
	return mp4.DecryptSegmentBounded(segData, st.kid, st.audioCfg, limit, func(kid, iv, input []byte, subs []mp4.Subsample) ([]byte, error) {
		cdmSubs := make([]cdm.Subsample, len(subs))
		for si, sb := range subs {
			cdmSubs[si] = cdm.Subsample{
				ClearBytes:  sb.ClearBytes,
				CipherBytes: sb.CipherBytes,
			}
		}
		return s.cdmEngine.DecryptSubsamples(kid, iv, input, cdmSubs)
	})
}

// acquireKey loads a fresh Widevine license for kid into the CDM.
func (s *StreamServer) acquireKey(ctx context.Context, keyServer, keyURI string, kid []byte, trackID string) error {
	challenge, sessionID, err := s.cdmEngine.GenerateChallenge(kid)
	if err != nil {
		return fmt.Errorf("generate challenge: %w", err)
	}
	licBytes, err := s.licClient.AcquireLicense(ctx, keyServer, challenge, keyURI, trackID)
	if err != nil {
		return fmt.Errorf("acquire license: %w", err)
	}
	if err := s.cdmEngine.UpdateSession(sessionID, licBytes); err != nil {
		return fmt.Errorf("update session: %w", err)
	}
	return nil
}

// segmentRetryBackoffs defines the wait intervals between retry attempts for
// transient CDN network or 5xx/429 errors when fetching an HLS segment.
var segmentRetryBackoffs = []time.Duration{
	200 * time.Millisecond,
	500 * time.Millisecond,
}

// fetchSegmentWithRetry downloads one HLS byte-range or segment URL, retrying
// transient network/read errors and HTTP 429/5xx responses before giving up.
func fetchSegmentWithRetry(ctx context.Context, client *http.Client, segURL string, offset, length int64) ([]byte, string, error) {
	return downloadSegment(ctx, client, segURL, offset, length, 0)
}

var errAutomixSegmentBound = errors.New("automix: segment outside analysis bound")

func downloadSegment(ctx context.Context, client *http.Client, segURL string, offset, length int64, limit int) ([]byte, string, error) {
	if limit > 0 && (length < 0 || length > int64(limit) || offset < 0) {
		return nil, "fetch", errAutomixSegmentBound
	}
	var lastStage string
	var lastErr error

	for attempt := 0; attempt <= len(segmentRetryBackoffs); attempt++ {
		if attempt > 0 {
			timer := time.NewTimer(segmentRetryBackoffs[attempt-1])
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, lastStage, ctx.Err()
			case <-timer.C:
			}
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, segURL, nil)
		if err != nil {
			return nil, "build request", err
		}
		if length > 0 {
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", offset, offset+length-1))
		}

		resp, err := client.Do(req)
		if err != nil {
			lastStage = "fetch"
			lastErr = err
			if ctx.Err() != nil {
				return nil, lastStage, lastErr
			}
			continue
		}

		if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
			_ = resp.Body.Close()
			lastStage = "fetch"
			lastErr = fmt.Errorf("status %s", resp.Status)
			// Only retry 408 Request Timeout, 429 Too Many Requests, or 5xx server errors.
			if resp.StatusCode != http.StatusRequestTimeout &&
				resp.StatusCode != http.StatusTooManyRequests &&
				resp.StatusCode < http.StatusInternalServerError {
				return nil, lastStage, lastErr
			}
			continue
		}

		var reader io.Reader = resp.Body
		if limit > 0 {
			if !exactSegmentRange(resp, offset, length) {
				_ = resp.Body.Close()
				return nil, "fetch", errAutomixSegmentBound
			}
			if length > 0 {
				limit = int(length)
			}
			if resp.ContentLength > int64(limit) {
				_ = resp.Body.Close()
				return nil, "fetch", errAutomixSegmentBound
			}
			reader = io.LimitReader(reader, int64(limit)+1)
		}
		segData, err := io.ReadAll(reader)
		_ = resp.Body.Close()
		if limit > 0 && (len(segData) > limit || (length > 0 && int64(len(segData)) != length && err == nil)) {
			return nil, "read", errAutomixSegmentBound
		}
		if err != nil {
			lastStage = "read"
			lastErr = err
			if ctx.Err() != nil {
				return nil, lastStage, lastErr
			}
			continue
		}
		return segData, "", nil
	}

	return nil, lastStage, lastErr
}

// Close terminates the local HTTP stream server.
func (s *StreamServer) Close() error {
	s.gates.close()
	s.seekSource.Store(nil)
	s.remainderMu.Lock()
	s.closed = true
	for nonce := range s.remainders {
		s.dropRemainderLocked(nonce)
	}
	s.remainderMu.Unlock()
	if s.server != nil {
		return s.server.Close()
	}
	return nil
}
