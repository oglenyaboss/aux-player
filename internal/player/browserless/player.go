//go:build linux || darwin || windows

package browserless

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/oglenyaboss/aux-player/internal/audioquality"
	"github.com/oglenyaboss/aux-player/internal/automix"
	"github.com/oglenyaboss/aux-player/internal/config"
	"github.com/oglenyaboss/aux-player/internal/player"
	"github.com/oglenyaboss/aux-player/internal/player/browserless/cdm"
	"github.com/oglenyaboss/aux-player/internal/player/browserless/license"
	"github.com/oglenyaboss/aux-player/internal/provider"
	"github.com/oglenyaboss/aux-player/internal/provider/apple"
)

type audioSink interface {
	PlayURI(uri string)
	SetNextURI(uri string)
	Play()
	Pause()
	Stop()
	Seek(d time.Duration)
	SetVolume(v float64)
	SetEqualizer(gains []float64)
	Position() time.Duration
	OnEOS(fn func())
	OnError(fn func(error))
	OnStreamStart(fn func(uri string))
	Destroy()
}

type preparedNext struct {
	bitrate   int
	idx       int
	track     provider.Track
	streamURL string
	duration  time.Duration
}

// catalogSource is the slice of the Apple provider the player needs to turn a
// library ID into a catalog ID and to enrich bare tracks.
type catalogSource interface {
	ResolveCatalogSongID(ctx context.Context, libraryID string) (string, error)
	GetCatalogTracks(ctx context.Context, ids []string) ([]provider.Track, error)
	GetPlaylistTracks(ctx context.Context, playlistID string) ([]provider.Track, error)
}

// Player implements player.Player without a web browser, using an in-process
// Widevine CDM and audio streaming pipeline.
type Player struct {
	cfg       *config.Config
	provider  catalogSource
	cdmEngine *cdm.CDM
	licClient *license.Client
	streamer  *StreamServer
	sink      audioSink

	// OnSessionExpired is invoked at most once per expiry cycle when Apple's
	// MZPlay endpoint rejects the user token with 401/403. Call
	// ResetSessionExpired after re-authentication succeeds.
	OnSessionExpired func()

	transport          sync.Mutex
	jobs               sync.WaitGroup
	closed             bool
	mix                mixState
	prepare            func(context.Context, string, bool) (string, time.Duration, error)
	mu                 sync.RWMutex
	state              player.State
	bcast              player.Broadcast
	queue              []provider.Track
	idx                int
	playCtx            context.CancelFunc
	prefetchCtx        context.CancelFunc
	prefetchGen        uint64
	prefetchIndex      int
	prefetchID         string
	nextPrep           *preparedNext
	stagedPreps        map[string]*preparedNext // URIs handed to sink since current track started
	curStream          string                   // stream ID of the track sink is playing
	curStreamURL       string                   // base loopback stream URL for current track
	seekOffset         time.Duration            // start offset of the current segment after Seek
	streamErr          string                   // specific cause from onFail for curStream
	ended              bool                     // queue played through to the end
	sessionExpiredOnce sync.Once
	doneCh             chan struct{}
	closeOnce          sync.Once
}

var _ player.TrackQueuer = (*Player)(nil)

// ResetSessionExpired re-arms OnSessionExpired after a successful re-login.
func (p *Player) ResetSessionExpired() {
	p.mu.Lock()
	p.sessionExpiredOnce = sync.Once{}
	p.mu.Unlock()
}

// newSegCacheFromConfig builds the on-disk encrypted-segment cache from the
// audio_cache_mb setting; nil means no cache.
func newSegCacheFromConfig(cfg *config.Config) *segCache {
	mb := cfg.AudioCacheMB
	if mb < 0 {
		return nil
	}
	if mb == 0 {
		mb = 2048
	}
	dir, err := os.UserCacheDir()
	if err != nil {
		return nil
	}
	return newSegCache(filepath.Join(dir, "aux", "audio"), int64(mb)*1024*1024)
}

// New creates a ready browserless Player.
func New(cfg *config.Config, prov *apple.AppleProvider, progress ...func(string)) (*Player, error) {
	cdmPath, err := EnsureCDM(progress...)
	if err != nil {
		return nil, fmt.Errorf("browserless cdm: %w", err)
	}

	cdmEngine, err := cdm.New(cdmPath)
	if err != nil {
		return nil, fmt.Errorf("browserless init cdm: %w", err)
	}

	licClient := license.NewClient(cfg)
	streamer, err := NewStreamServer(cdmEngine, licClient)
	if err != nil {
		_ = cdmEngine.Close()
		return nil, fmt.Errorf("browserless stream server: %w", err)
	}

	if segs := newSegCacheFromConfig(cfg); segs != nil {
		streamer.SetSegmentCache(segs)
		// ponytail: pruned once per launch; a long session can overshoot the cap by its own downloads
		go func() { _ = segs.prune() }()
	}

	sink, err := newAudioSink()
	if err != nil {
		_ = streamer.Close()
		_ = cdmEngine.Close()
		return nil, fmt.Errorf("browserless audio sink: %w", err)
	}

	p := &Player{
		cfg:       cfg,
		cdmEngine: cdmEngine,
		licClient: licClient,
		streamer:  streamer,
		sink:      sink,
		doneCh:    make(chan struct{}),
		state: player.State{
			Volume:  1.0,
			Bitrate: 256,
		},
	}
	if prov != nil {
		p.provider = prov
	}

	p.startPlayback(mixEngine{preflight: automix.PreflightContext, render: automix.PlanAndRender})
	return p, nil
}

func (p *Player) startPlayback(engine mixEngine) {
	_ = automix.CleanupStale("")
	p.initMix(engine)
	p.sink.OnStreamStart(p.handleStreamStart)

	p.sink.OnEOS(func() {
		p.transport.Lock()
		defer p.transport.Unlock()
		p.mu.Lock()
		if p.closed || !p.state.Playing {
			p.mu.Unlock()
			return
		}
		if p.committedMixLocked() {
			p.detachMixLocked().release()
			p.cancelPrefetchLocked()
			p.stagedPreps = nil
			p.state.Playing = false
			p.curStreamURL = ""
			s := p.state
			s.Error = "transition ended before B playback"
			p.mu.Unlock()
			p.bcast.SendLog(s, "[sink] "+s.Error)
			return
		}
		var dur time.Duration
		if p.state.Track != nil {
			dur = p.state.Track.Duration
		}
		p.mu.Unlock()
		local := p.sink.Position()
		p.mu.RLock()
		pos := p.sourcePositionLocked(local)
		p.mu.RUnlock()
		if dur > 5*time.Second && pos < dur-5*time.Second {
			// Ignore premature EOS
			return
		}
		_ = p.next()
	})
	p.streamer.onFail = func(streamID string, err error) {
		p.mu.Lock()
		if p.closed || (streamID != p.curStream && !p.committedRemainderLocked(streamID)) {
			p.mu.Unlock()
			return
		}
		p.disarmFailedMixLocked()
		p.streamErr = p.safeStreamLog(err.Error())
		p.curStreamURL = ""
		p.state.Playing = false
		p.state.Loading = false
		s := p.state
		s.Error = p.streamErr
		p.mu.Unlock()
		p.bcast.SendLog(s, "[stream] "+s.Error)
	}
	p.streamer.onLog = func(msg string) {
		p.mu.RLock()
		s := p.state
		p.mu.RUnlock()
		p.bcast.SendLog(s, p.safeStreamLog(msg))
	}

	p.sink.OnError(func(e error) {
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			return
		}
		p.disarmFailedMixLocked()
		p.curStreamURL = ""
		p.state.Playing = false
		p.state.Loading = false
		s := p.state
		if p.streamErr != "" {
			s.Error = p.streamErr
		} else {
			s.Error = p.safeStreamLog(e.Error())
		}
		p.mu.Unlock()
		p.bcast.SendLog(s, "[sink] "+s.Error)
	})

	p.jobs.Go(p.pollPosition)
}

var loopbackPath = regexp.MustCompile(`(?:http://(?:127\.0\.0\.1|localhost):[0-9]+)?/stream/[^\s"\x27]+`)

func (p *Player) safeStreamLog(line string) string {
	line = loopbackPath.ReplaceAllString(line, "[loopback stream]")
	if token := p.streamer.authToken; token != "" {
		return strings.ReplaceAll(line, token, "[redacted]")
	}
	return line
}

func (p *Player) disarmFailedMixLocked() {
	m := p.detachMixLocked()
	if m == nil {
		return
	}
	p.cancelPrefetchLocked()
	p.stagedPreps = nil
	p.jobs.Go(func() {
		p.transport.Lock()
		defer p.transport.Unlock()
		defer m.release()
		for _, input := range []*mixInput{m.mixInput, m.whole, m.tail} {
			if input != nil && p.mix.sink.StopAutoMix(input.gate.generation) {
				return
			}
		}
	})
}

func (p *Player) committedRemainderLocked(id string) bool {
	if m := p.mix.active; m != nil {
		if m.whole != nil && streamIDFromURL(m.whole.prep.streamURL) == id {
			return true
		}
		c, ok := m.gate.Committed()
		return ok && c.Remainder.StreamID() == id
	}
	return false
}

func (p *Player) sourcePositionLocked(local time.Duration) time.Duration {
	m := p.mix.active
	if m == nil {
		return p.seekOffset + local
	}
	g := m.gate
	c, committed := g.Committed()
	end := g.manifest.totalSamples
	var pos time.Duration
	if m.boundary.phase == mixBridge {
		end = min(end, m.boundary.source+int64(c.BridgeFrames))
		pos = samplesDuration(m.boundary.source, g.rate) + local
		if played, _ := p.mix.sink.AutoMixReadAhead(c.ChildGeneration); played > 0 {
			pos = samplesDuration(end, g.rate)
		}
	} else {
		if committed {
			end = c.CutAU*automixFramesPerAU - automixEncoderTrim
		}
		elapsed, live := p.mix.sink.AutoMixReadAhead(g.generation)
		if live {
			pos = p.seekOffset + elapsed
		} else {
			pos = samplesDuration(end, g.rate)
		}
	}
	return min(max(p.state.Position, pos), samplesDuration(end, g.rate))
}

func (p *Player) pollPosition() {
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-p.doneCh:
			return
		case <-ticker.C:
			p.transport.Lock()
			p.mu.RLock()
			playing := !p.closed && p.state.Playing
			loading := p.state.Loading
			p.mu.RUnlock()

			if playing && !loading {
				pos := p.sink.Position()
				p.mu.Lock()
				p.state.Position = p.sourcePositionLocked(pos)
				s := p.state
				p.mu.Unlock()
				p.bcast.Send(s)
			}
			p.transport.Unlock()
		}
	}
}

func (p *Player) cancelPrefetchLocked() {
	p.prefetchGen++
	if p.prefetchCtx != nil {
		p.prefetchCtx()
		p.prefetchCtx = nil
	}
	p.nextPrep = nil
}

func (p *Player) clearNextURI() {
	if p.sink != nil {
		p.sink.SetNextURI("")
	}
}

func (p *Player) nextCandidateLocked() (int, provider.Track, bool) {
	if len(p.queue) == 0 || !p.state.Playing {
		return 0, provider.Track{}, false
	}
	switch {
	case p.state.RepeatMode == player.RepeatModeOne:
		if p.idx >= 0 && p.idx < len(p.queue) {
			return p.idx, p.queue[p.idx], true
		}
	case p.state.ShuffleMode && len(p.queue) > 1:
		nextIdx := rand.Intn(len(p.queue)) //nolint:gosec // G404: weak random is sufficient for music shuffle
		return nextIdx, p.queue[nextIdx], true
	case p.idx+1 < len(p.queue):
		return p.idx + 1, p.queue[p.idx+1], true
	case p.state.RepeatMode == player.RepeatModeAll:
		return 0, p.queue[0], true
	}
	return 0, provider.Track{}, false
}

func (p *Player) rememberStagedLocked(prep *preparedNext) {
	if p.stagedPreps == nil {
		p.stagedPreps = make(map[string]*preparedNext)
	}
	p.stagedPreps[prep.streamURL] = prep
}

func (p *Player) handleStreamStart(uri string) {
	p.transport.Lock()
	defer p.transport.Unlock()
	p.mu.Lock()
	m := p.mix.active
	if p.closed || p.committedMixLocked() || m != nil && p.curStreamURL == "" {
		p.mu.Unlock()
		return
	}
	if m != nil && m.whole != nil && uri == m.whole.gate.URI() {
		p.promoteMixLocked(m.whole)
	} else {
		prep := p.stagedPreps[uri]
		if prep == nil && (uri == "" || !p.mix.enabled && m == nil && !strings.Contains(uri, "automix_a=")) {
			prep = p.nextPrep
		}
		if prep == nil {
			p.mu.Unlock()
			return
		}
		p.cancelPrefetchLocked()
		p.stagedPreps = nil
		playing := p.state.Playing
		p.detachMixLocked().release()
		p.advancePreparedLocked(prep)
		if m != nil {
			p.state.Playing = playing
		}
	}
	s := p.state
	p.mu.Unlock()
	p.bcast.Send(s)
	p.prefetch()
}

func (p *Player) advancePreparedLocked(prep *preparedNext) {
	idx := prep.idx
	if idx < 0 || idx >= len(p.queue) || p.queue[idx].ID != prep.track.ID {
		found := -1
		for i, qt := range p.queue {
			if qt.ID == prep.track.ID {
				found = i
				break
			}
		}
		if found >= 0 {
			idx = found
		} else {
			// The track playbin already committed to was removed from the queue
			// after about-to-finish. Keep p.idx at prep.idx-1 so the following
			// prefetch/advance targets the item now sitting at prep.idx.
			idx = max(-1, min(prep.idx-1, len(p.queue)-1))
		}
	}
	p.idx = idx
	tCopy := prep.track
	if prep.duration > 0 && tCopy.Duration == 0 {
		tCopy.Duration = prep.duration
	}
	p.state.Track = &tCopy
	p.state.Loading = false
	p.state.Playing = true
	p.state.Position = 0
	p.state.Error = ""
	p.streamErr = ""
	p.seekOffset = 0
	p.ended = false
	p.curStream = streamIDFromURL(prep.streamURL)
	p.curStreamURL = prep.streamURL
}

// errNoCatalogMatch marks a library ID Apple has no catalog copy for.
var errNoCatalogMatch = errors.New("library ID has no catalog match")

// catalogIDFor returns the catalog ID playback should use: the known catalog
// ID when the track carries one, the ID itself for catalog tracks, and the
// resolved catalog ID for a bare library track. It only calls out to Apple for
// a library ID that arrived without its catalog ID.
func (p *Player) catalogIDFor(ctx context.Context, t provider.Track) (string, error) {
	catalogID := t.CatalogID
	if catalogID == "" {
		catalogID = t.ID
	}
	if !strings.HasPrefix(catalogID, "i.") {
		return catalogID, nil
	}
	if p.provider == nil {
		return "", errNoCatalogMatch
	}
	resolved, err := p.provider.ResolveCatalogSongID(ctx, catalogID)
	if err != nil {
		return "", err
	}
	if resolved == "" {
		return "", errNoCatalogMatch
	}
	return resolved, nil
}

// failureClass names a playback failure safely: a stage class such as timeout
// or unauthorized, never the raw error, which may carry a URL or a token.
func failureClass(ctx context.Context, err error) string {
	if ctx != nil && ctx.Err() != nil {
		return "canceled"
	}
	var apiErr *apple.APIError
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, license.ErrUnauthorized):
		return "unauthorized"
	case errors.Is(err, license.ErrTrackUnavailable):
		return "unavailable"
	case errors.Is(err, errNoCatalogMatch), errors.Is(err, apple.ErrNoCatalogMatch):
		return "unresolved"
	case errors.As(err, &apiErr):
		return fmt.Sprintf("status %d", apiErr.Status)
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return "timeout"
	}
	return "error"
}

// trackEvent is one safe play/prefetch diagnostic: the operation, the IDs
// actually used and, on failure, the stage and class.
func trackEvent(op string, t provider.Track, catalog, stage, class string) string {
	id := "-"
	if t.ID != "" {
		id = player.LogID(t.ID)
	}
	if catalog == "" {
		catalog = "-"
	} else {
		catalog = player.LogID(catalog)
	}
	line := fmt.Sprintf("[%s] id=%s catalog=%s", op, id, catalog)
	if stage != "" {
		line += " stage=" + stage + " class=" + class
	}
	return line
}

// logPlay sends one safe play/prefetch line on the state channel.
func (p *Player) logPlay(line string) {
	p.mu.RLock()
	s := p.state
	p.mu.RUnlock()
	p.bcast.SendLog(s, line)
}

// failPlayback reports a track that could not be prepared without claiming the
// song is restricted: the state carries the stage and class, not the raw error.
func (p *Player) failPlayback(ctx context.Context, t provider.Track, catalogID, stage string, err error) {
	if ctx.Err() != nil {
		return
	}
	class := failureClass(ctx, err)
	p.mu.Lock()
	p.state.Loading = false
	p.state.Playing = false
	s := p.state
	s.Error = "playback failed: " + stage + " " + class
	p.mu.Unlock()
	p.bcast.SendLog(s, trackEvent("play", t, catalogID, stage, class))
}

// skipUnavailable reports a track the storefront cannot play: the skipped ID
// travels on the state, the reason stays a safe stage and class. The owner of
// the skip is the host, which calls Next once for every restricted state.
func (p *Player) skipUnavailable(t provider.Track, catalogID, stage, class string) {
	skippedID := t.ID
	if skippedID == "" {
		skippedID = catalogID
	}
	p.mu.Lock()
	p.state.Loading = false
	s := p.state
	if stage == "resolve" {
		s.Error = "CONTENT_RESTRICTED: library track has no catalog match"
	} else {
		s.Error = "CONTENT_RESTRICTED: track unavailable"
	}
	s.SkippedID = skippedID
	p.mu.Unlock()
	p.bcast.SendLog(s, trackEvent("play", t, catalogID, stage, class))
}

func (p *Player) prepareTrack(ctx context.Context, id string, prefer256k bool) (string, time.Duration, error) {
	if p.prepare != nil {
		return p.prepare(ctx, id, prefer256k)
	}
	return p.streamer.PrepareTrack(ctx, id, prefer256k)
}

func (p *Player) scheduleNextPrefetch() {
	p.transport.Lock()
	defer p.transport.Unlock()
	p.prefetch()
}

func (p *Player) prefetch() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.cancelPrefetchLocked()
	if p.nextSlotFreeLocked() {
		p.clearNextURI()
	}
	nextIdx, nextTrack, ok := p.nextCandidateLocked()
	if !ok || p.streamer == nil {
		p.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	p.prefetchCtx = cancel
	p.prefetchIndex, p.prefetchID = nextIdx, nextTrack.ID
	gen := p.prefetchGen
	p.jobs.Add(1)
	bitrate := p.state.Bitrate
	prefer256k := bitrate >= 256
	p.mu.Unlock()
	go func() {
		defer p.jobs.Done()
		catalogID, err := p.catalogIDFor(ctx, nextTrack)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			p.logPlay(trackEvent("prefetch", nextTrack, "", "resolve", failureClass(ctx, err)))
			return
		}
		nextTrack.CatalogID = catalogID
		if nextTrack.Title == "" && p.provider != nil && catalogID != "" && !strings.HasPrefix(catalogID, "i.") {
			if fetched, err := p.provider.GetCatalogTracks(ctx, []string{catalogID}); err == nil && len(fetched) > 0 {
				meta := fetched[0]
				meta.ID = nextTrack.ID
				meta.CatalogID = catalogID
				nextTrack = meta
			}
		}
		streamURL, duration, err := p.prepareTrack(ctx, catalogID, prefer256k)
		if err != nil || ctx.Err() != nil {
			if err != nil && ctx.Err() == nil {
				p.logPlay(trackEvent("prefetch", nextTrack, catalogID, "prepare", failureClass(ctx, err)))
			}
			return
		}
		p.transport.Lock()
		defer p.transport.Unlock()
		p.mu.Lock()
		if p.closed || p.prefetchGen != gen || ctx.Err() != nil {
			p.mu.Unlock()
			return
		}
		prep := &preparedNext{
			bitrate:   bitrate,
			idx:       nextIdx,
			track:     nextTrack,
			streamURL: streamURL,
			duration:  duration,
		}
		p.nextPrep = prep
		p.stagePreparedLocked(prep)
		p.mu.Unlock()
		p.logPlay(trackEvent("prefetch", nextTrack, catalogID, "", ""))
	}()
}

func (p *Player) playTrack(t provider.Track) {
	p.transport.Lock()
	defer p.transport.Unlock()
	p.startTrack(t)
}

func (p *Player) startTrack(t provider.Track) { p.prepareSource(t, true) }

func (p *Player) prepareSource(t provider.Track, allowMix bool) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	oldMix := p.detachMixLocked()
	defer oldMix.release()
	if p.playCtx != nil {
		p.playCtx()
	}
	p.cancelPrefetchLocked()
	p.stagedPreps = nil
	ctx, cancel := context.WithCancel(context.Background())
	p.playCtx = cancel

	initial := t
	p.state.Track = &initial
	p.state.Loading = true
	p.state.Playing = false
	p.state.Position = 0
	p.state.Error = ""
	p.streamErr = ""
	p.seekOffset = 0
	p.ended = false
	p.curStreamURL = ""
	s := p.state
	bitrate := p.state.Bitrate
	prefer256k := bitrate >= 256
	p.jobs.Add(1)
	p.mu.Unlock()
	p.clearNextURI()
	if oldMix != nil {
		p.sink.Stop()
	}
	p.bcast.Send(s)

	go func() {
		defer p.jobs.Done()
		catalogID, err := p.catalogIDFor(ctx, t)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			if errors.Is(err, errNoCatalogMatch) || errors.Is(err, apple.ErrNoCatalogMatch) {
				p.skipUnavailable(t, "", "resolve", "unresolved")
				return
			}
			p.failPlayback(ctx, t, "", "resolve", err)
			return
		}
		if catalogID != t.CatalogID {
			t.CatalogID = catalogID
			p.mu.Lock()
			if ctx.Err() != nil {
				p.mu.Unlock()
				return
			}
			tCopy := t
			p.state.Track = &tCopy
			p.mu.Unlock()
		}

		// Backfill full metadata (Title, Artist, Album, ArtworkURL, Duration)
		// for library-ID or placeholder tracks so MPRIS, Lyrics, Discord RPC,
		// Last.fm, and the TUI Now Playing panel have complete track info.
		if t.Title == "" && p.provider != nil && catalogID != "" && !strings.HasPrefix(catalogID, "i.") {
			if fetched, err := p.provider.GetCatalogTracks(ctx, []string{catalogID}); err == nil && len(fetched) > 0 {
				meta := fetched[0]
				meta.ID = t.ID
				meta.CatalogID = catalogID
				t = meta
				p.mu.Lock()
				if ctx.Err() != nil {
					p.mu.Unlock()
					return
				}
				p.state.Track = &t
				p.mu.Unlock()
			}
		}

		if p.streamer == nil {
			return
		}
		streamURL, duration, err := p.prepareTrack(ctx, catalogID, prefer256k)
		if err != nil {
			select {
			case <-ctx.Done():
				return
			default:
			}
			if errors.Is(err, license.ErrUnauthorized) {
				p.mu.Lock()
				p.state.Loading = false
				p.state.Playing = false
				s := p.state
				cb := p.OnSessionExpired
				p.mu.Unlock()
				p.bcast.SendLog(s, trackEvent("play", t, catalogID, "prepare", "unauthorized"))
				if cb != nil {
					p.sessionExpiredOnce.Do(func() { go cb() })
				}
				return
			}
			if errors.Is(err, license.ErrTrackUnavailable) {
				p.skipUnavailable(t, catalogID, "prepare", "unavailable")
				return
			}
			p.failPlayback(ctx, t, catalogID, "prepare", err)
			return
		}

		select {
		case <-ctx.Done():
			return
		default:
		}

		p.transport.Lock()
		defer p.transport.Unlock()
		p.mu.Lock()
		if p.closed || ctx.Err() != nil {
			p.mu.Unlock()
			return
		}
		p.curStream = streamIDFromURL(streamURL)
		p.curStreamURL = streamURL
		p.streamErr = ""
		p.seekOffset = 0
		p.ended = false
		p.state.Loading = false
		p.state.Playing = true
		if duration > 0 && p.state.Track != nil && p.state.Track.Duration == 0 {
			tCopy := *p.state.Track
			tCopy.Duration = duration
			p.state.Track = &tCopy
		}
		s = p.state
		p.mu.Unlock()
		if allowMix {
			p.openPrepared(preparedNext{track: t, streamURL: streamURL, duration: duration, bitrate: bitrate})
		} else {
			p.sink.PlayURI(streamURL)
		}
		p.bcast.SendLog(s, trackEvent("play", t, catalogID, "", ""))
		p.prefetch()
	}()
}

// ── player.Player Implementation ───────────────────────────────────────────

func (p *Player) Play() error {
	p.transport.Lock()
	defer p.transport.Unlock()
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	if p.state.Loading {
		p.mu.Unlock()
		return nil
	}
	if (p.curStreamURL == "" || p.ended) && len(p.queue) > 0 {
		if p.ended || p.idx < 0 || p.idx >= len(p.queue) {
			p.idx = 0
		}
		p.ended = false
		t := p.queue[p.idx]
		p.mu.Unlock()
		p.startTrack(t)
		return nil
	}
	p.state.Playing = true
	prefetch := p.mix.active != nil && p.prefetchCtx == nil
	s := p.state
	p.mu.Unlock()
	p.sink.Play()
	p.bcast.Send(s)
	if prefetch {
		p.prefetch()
	}
	return nil
}

func (p *Player) Pause() error {
	p.transport.Lock()
	defer p.transport.Unlock()
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	if p.state.Loading {
		if p.playCtx != nil {
			p.playCtx()
		}
		p.state.Loading = false
	}
	p.state.Playing = false
	s := p.state
	p.mu.Unlock()
	p.sink.Pause()
	p.bcast.Send(s)
	return nil
}

func (p *Player) Stop() error {
	p.transport.Lock()
	defer p.transport.Unlock()
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	defer p.detachMixLocked().release()
	if p.playCtx != nil {
		p.playCtx()
	}
	p.cancelPrefetchLocked()
	p.stagedPreps = nil
	p.curStreamURL = ""
	p.ended = false
	p.state.Playing = false
	p.state.Loading = false
	s := p.state
	p.mu.Unlock()
	p.clearNextURI()
	p.sink.Stop()
	p.bcast.Send(s)
	return nil
}

func (p *Player) Next() error {
	p.transport.Lock()
	defer p.transport.Unlock()
	return p.next()
}

func (p *Player) next() error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	if len(p.queue) == 0 {
		if p.mix.active != nil {
			defer p.detachMixLocked().release()
			p.state.Track = nil
			p.state.Playing = false
			p.state.Position = 0
			p.curStreamURL = ""
			s := p.state
			p.mu.Unlock()
			p.sink.Stop()
			p.bcast.Send(s)
			return nil
		}
		p.mu.Unlock()
		return nil
	}

	var nextIdx int
	switch {
	case p.state.RepeatMode == player.RepeatModeOne && p.idx >= 0:
		nextIdx = p.idx
	case p.state.ShuffleMode && len(p.queue) > 1:
		if p.nextPrep != nil && p.nextPrep.idx >= 0 && p.nextPrep.idx < len(p.queue) {
			nextIdx = p.nextPrep.idx
		} else {
			nextIdx = rand.Intn(len(p.queue)) //nolint:gosec // G404: weak random is sufficient for music shuffle
		}
	case p.state.RepeatMode == player.RepeatModeOff && p.idx >= len(p.queue)-1:
		defer p.detachMixLocked().release()
		p.cancelPrefetchLocked()
		p.stagedPreps = nil
		p.ended = true
		p.curStreamURL = ""
		p.seekOffset = 0
		p.state.Playing = false
		p.state.Position = 0
		s := p.state
		p.mu.Unlock()
		p.clearNextURI()
		if p.sink != nil {
			p.sink.Stop()
		}
		p.bcast.Send(s)
		return nil
	default:
		nextIdx = (p.idx + 1) % len(p.queue)
	}

	p.idx = nextIdx
	t := p.queue[p.idx]
	prep := p.nextPrep
	if prep != nil && prep.idx == nextIdx && prep.track.ID == t.ID && prep.streamURL != "" {
		defer p.detachMixLocked().release()
		p.cancelPrefetchLocked()
		p.stagedPreps = nil
		tCopy := prep.track
		if prep.duration > 0 && tCopy.Duration == 0 {
			tCopy.Duration = prep.duration
		}
		p.state.Track = &tCopy
		p.state.Loading = false
		p.state.Playing = true
		p.state.Position = 0
		p.state.Error = ""
		p.streamErr = ""
		p.seekOffset = 0
		p.ended = false
		p.curStream = streamIDFromURL(prep.streamURL)
		p.curStreamURL = prep.streamURL
		s := p.state
		p.mu.Unlock()
		p.clearNextURI()
		if p.sink != nil {
			p.sink.PlayURI(prep.streamURL)
		}
		p.bcast.Send(s)
		p.prefetch()
		return nil
	}
	p.mu.Unlock()
	p.prepareSource(t, false)
	return nil
}

func (p *Player) Previous() error {
	p.transport.Lock()
	defer p.transport.Unlock()
	p.mu.RLock()
	idle := len(p.queue) == 0 || p.closed
	p.mu.RUnlock()
	if idle {
		return nil
	}
	var sinkPos time.Duration
	if p.sink != nil {
		sinkPos = p.sink.Position()
	}
	p.mu.Lock()
	if p.sourcePositionLocked(sinkPos) > 3*time.Second {
		p.mu.Unlock()
		return p.seek(0)
	}

	if p.idx <= 0 {
		p.idx = len(p.queue) - 1
	} else {
		p.idx--
	}

	t := p.queue[p.idx]
	p.mu.Unlock()
	p.startTrack(t)
	return nil
}

func (p *Player) Seek(position time.Duration) error {
	p.transport.Lock()
	defer p.transport.Unlock()
	return p.seek(position)
}

func (p *Player) seek(position time.Duration) error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	streamID := p.curStream
	streamURL := p.curStreamURL
	wasPlaying := p.state.Playing
	if p.state.Track != nil && p.state.Track.Duration > 0 && position > p.state.Track.Duration {
		position = p.state.Track.Duration
	}
	if position < 0 {
		position = 0
	}
	if streamID == "" || streamURL == "" || p.streamer == nil {
		defer p.detachMixLocked().release()
		p.stagedPreps = nil
		p.mu.Unlock()
		if p.sink != nil {
			p.sink.Seek(position)
		}
		return nil
	}

	startSeg, segOffset, ok := p.streamer.SeekTarget(streamID, position)
	if !ok {
		p.mu.Unlock()
		return nil
	}

	defer p.detachMixLocked().release()
	p.stagedPreps = nil
	p.seekOffset = segOffset
	p.ended = false
	p.state.Position = segOffset
	s := p.state
	p.mu.Unlock()

	if p.sink != nil {
		seekURI := fmt.Sprintf("%s?start_seg=%d", streamURL, startSeg)
		p.sink.PlayURI(seekURI)
		if !wasPlaying {
			p.sink.Pause()
		}
	}
	p.bcast.Send(s)
	p.prefetch()
	return nil
}

func (p *Player) SetVolume(v float64) error {
	p.transport.Lock()
	defer p.transport.Unlock()
	p.mu.RLock()
	closed := p.closed
	p.mu.RUnlock()
	if closed {
		return nil
	}
	p.sink.SetVolume(v)
	p.mu.Lock()
	p.state.Volume = v
	s := p.state
	p.mu.Unlock()
	p.bcast.Send(s)
	return nil
}

func (p *Player) SetAudioBitrate(kbps int) error {
	if err := audioquality.Validate(kbps); err != nil {
		return err
	}
	p.mu.Lock()
	p.state.Bitrate = kbps
	s := p.state
	p.mu.Unlock()
	p.bcast.Send(s)
	return nil
}

func (p *Player) resolveTracksForIDs(ctx context.Context, ids []string) []provider.Track {
	tracks := make([]provider.Track, len(ids))
	for i, id := range ids {
		tracks[i] = provider.Track{ID: id, CatalogID: id}
	}
	if p.provider == nil {
		return tracks
	}

	var catalogIDs []string
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if id != "" && !strings.HasPrefix(id, "i.") && !seen[id] {
			seen[id] = true
			catalogIDs = append(catalogIDs, id)
		}
	}
	if len(catalogIDs) == 0 {
		return tracks
	}

	byID := make(map[string]provider.Track, len(catalogIDs))
	const batchSize = 100
	for start := 0; start < len(catalogIDs); start += batchSize {
		end := min(start+batchSize, len(catalogIDs))
		fetched, err := p.provider.GetCatalogTracks(ctx, catalogIDs[start:end])
		if err != nil {
			continue
		}
		for _, t := range fetched {
			byID[t.ID] = t
		}
	}

	for i, id := range ids {
		if t, ok := byID[id]; ok {
			tracks[i] = t
		}
	}
	return tracks
}

func (p *Player) replaceQueue(tracks []provider.Track) {
	p.transport.Lock()
	defer p.transport.Unlock()
	p.mu.Lock()
	p.queue = tracks
	p.idx = 0
	t := p.queue[0]
	p.mu.Unlock()

	p.startTrack(t)
}

func (p *Player) appendTracks(tracks []provider.Track) {
	p.transport.Lock()
	defer p.transport.Unlock()
	p.mu.Lock()
	wasEmpty := len(p.queue) == 0 && p.mix.active == nil
	wasEnded := p.ended && !p.state.Playing && !p.state.Loading
	firstNewIdx := len(p.queue)
	p.queue = append(p.queue, tracks...)
	if wasEnded && len(tracks) > 0 {
		p.idx = firstNewIdx
		p.ended = false
	}
	refresh := p.refreshPairLocked()
	p.mu.Unlock()

	if (wasEmpty || wasEnded) && len(tracks) > 0 {
		p.startTrack(tracks[0])
	} else if refresh {
		p.prefetch()
	}
}

func (p *Player) SetQueue(ids []string) error {
	if len(ids) == 0 {
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	p.replaceQueue(p.resolveTracksForIDs(ctx, ids))
	return nil
}

// SetQueueTracks replaces the queue with full tracks, so a library track keeps
// its library ID and its catalog ID and playback needs no catalog lookup.
func (p *Player) SetQueueTracks(tracks []provider.Track) error {
	if len(tracks) == 0 {
		return nil
	}
	p.replaceQueue(append([]provider.Track(nil), tracks...))
	return nil
}

func (p *Player) SetPlaylist(playlistID string, startIdx int) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var tracks []provider.Track
	if p.provider != nil {
		fetched, err := p.provider.GetPlaylistTracks(ctx, playlistID)
		if err == nil && len(fetched) > 0 {
			tracks = fetched
		}
	}

	p.transport.Lock()
	defer p.transport.Unlock()
	p.mu.Lock()
	if len(tracks) > 0 {
		p.queue = tracks
	}
	if len(p.queue) == 0 {
		p.mu.Unlock()
		return nil
	}
	if startIdx >= 0 && startIdx < len(p.queue) {
		p.idx = startIdx
	} else {
		p.idx = 0
	}
	t := p.queue[p.idx]
	p.mu.Unlock()

	p.startTrack(t)
	return nil
}

func (p *Player) AppendQueue(ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	p.appendTracks(p.resolveTracksForIDs(ctx, ids))
	return nil
}

// AppendQueueTracks appends full tracks, keeping a library track's catalog ID
// for playback instead of asking Apple for it.
func (p *Player) AppendQueueTracks(tracks []provider.Track) error {
	if len(tracks) == 0 {
		return nil
	}
	p.appendTracks(append([]provider.Track(nil), tracks...))
	return nil
}

func (p *Player) SetRepeat(mode int) error {
	p.transport.Lock()
	defer p.transport.Unlock()
	p.mu.Lock()
	p.state.RepeatMode = mode
	refresh := p.refreshPairLocked()
	if mode == player.RepeatModeOne {
		p.disarmPairLocked(false)
	}
	s := p.state
	p.mu.Unlock()
	p.bcast.Send(s)
	if refresh {
		p.prefetch()
	}
	return nil
}

func (p *Player) SetShuffle(on bool) error {
	p.transport.Lock()
	defer p.transport.Unlock()
	p.mu.Lock()
	refresh := on != p.state.ShuffleMode || p.mix.active == nil
	if refresh {
		p.disarmPairLocked(false)
	}
	p.state.ShuffleMode = on
	s := p.state
	p.mu.Unlock()
	p.bcast.Send(s)
	if refresh {
		p.prefetch()
	}
	return nil
}

func (p *Player) SetEqualizer(bands []player.EQBand) error {
	p.transport.Lock()
	defer p.transport.Unlock()
	p.mu.RLock()
	closed := p.closed
	p.mu.RUnlock()
	if closed {
		return nil
	}
	if p.sink != nil {
		gains := make([]float64, len(bands))
		for i, b := range bands {
			gains[i] = b.Gain
		}
		p.sink.SetEqualizer(gains)
	}
	return nil
}

func (p *Player) RemoveFromQueue(idx int) error {
	p.transport.Lock()
	defer p.transport.Unlock()
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	stop := false
	mixing := p.mix.enabled || p.mix.active != nil
	if idx >= 0 && idx < len(p.queue) {
		p.queue = append(p.queue[:idx], p.queue[idx+1:]...)
		switch {
		case idx == p.idx && p.disarmPairLocked(false):
			p.idx--
		case idx == p.idx:
			defer p.detachMixLocked().release()
			stop = true
			p.state.Track = nil
			p.state.Playing = false
			if mixing {
				p.curStreamURL = ""
				p.state.Loading = false
				if p.playCtx != nil {
					p.playCtx()
				}
			}
			if p.idx >= len(p.queue) && len(p.queue) > 0 {
				p.idx = len(p.queue) - 1
			}
		case idx < p.idx:
			p.idx--
		}
		if p.idx >= len(p.queue) && len(p.queue) > 0 {
			p.idx = len(p.queue) - 1
		}
	}
	refresh := p.refreshPairLocked()
	s := p.state
	p.mu.Unlock()
	if stop && p.sink != nil {
		p.sink.Stop()
	}
	p.bcast.Send(s)
	if refresh {
		p.prefetch()
	}
	return nil
}

func (p *Player) MoveInQueue(from, to int) error {
	p.transport.Lock()
	defer p.transport.Unlock()
	p.mu.Lock()
	if from >= 0 && from < len(p.queue) && to >= 0 && to < len(p.queue) {
		t := p.queue[from]
		p.queue = append(p.queue[:from], p.queue[from+1:]...)
		if from < to {
			to--
		}
		p.queue = append(p.queue[:to], append([]provider.Track{t}, p.queue[to:]...)...)

		switch {
		case p.idx == from:
			p.idx = to
		case from < p.idx && to >= p.idx:
			p.idx--
		case from > p.idx && to <= p.idx:
			p.idx++
		}
	}
	refresh := p.refreshPairLocked()
	s := p.state
	p.mu.Unlock()
	p.bcast.Send(s)
	if refresh {
		p.prefetch()
	}
	return nil
}

func (p *Player) Queue() []provider.Track {
	p.mu.RLock()
	defer p.mu.RUnlock()
	res := make([]provider.Track, len(p.queue))
	copy(res, p.queue)
	return res
}

func (p *Player) QueueIndex() int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.idx
}

func (p *Player) PlayQueueIndex(idx int) error {
	p.transport.Lock()
	defer p.transport.Unlock()
	p.mu.Lock()
	if idx < 0 || idx >= len(p.queue) {
		p.mu.Unlock()
		return fmt.Errorf("queue index out of bounds: %d", idx)
	}
	p.idx = idx
	t := p.queue[p.idx]
	p.mu.Unlock()
	p.startTrack(t)
	return nil
}

func (p *Player) ClearQueue() error {
	p.transport.Lock()
	defer p.transport.Unlock()
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	mixing := p.mix.enabled || p.mix.active != nil
	committed := p.disarmPairLocked(false)
	if !committed {
		defer p.detachMixLocked().release()
	}
	p.cancelPrefetchLocked()
	p.stagedPreps = nil
	p.queue = nil
	p.idx = -1
	if !committed {
		p.idx = 0
		p.state.Track = nil
		p.state.Playing = false
		if mixing {
			p.state.Loading = false
			p.curStreamURL = ""
			if p.playCtx != nil {
				p.playCtx()
			}
		}
	}
	s := p.state
	p.mu.Unlock()
	p.clearNextURI()
	if !committed && p.sink != nil {
		p.sink.Stop()
	}
	p.bcast.Send(s)
	return nil
}

func (p *Player) GetState() (*player.State, error) {
	p.mu.RLock()
	s := p.state
	p.mu.RUnlock()
	return &s, nil
}

func (p *Player) Subscribe() <-chan player.State {
	return p.bcast.Subscribe()
}

func (p *Player) Close() error {
	p.closeOnce.Do(func() {
		p.mu.Lock()
		p.closed = true
		if p.playCtx != nil {
			p.playCtx()
		}
		if p.prefetchCtx != nil {
			p.prefetchCtx()
		}
		if p.mix.probeCancel != nil {
			p.mix.probeCancel()
		}
		oldMix := p.detachMixLocked()
		close(p.doneCh)
		p.mu.Unlock()
		p.jobs.Wait()
		p.transport.Lock()
		defer p.transport.Unlock()
		p.bcast.Close()
		if p.sink != nil {
			p.sink.Destroy()
		}
		oldMix.release()
		if p.streamer != nil {
			_ = p.streamer.Close()
		}
		if p.cdmEngine != nil {
			_ = p.cdmEngine.Close()
		}
	})
	return nil
}
