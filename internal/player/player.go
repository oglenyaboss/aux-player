package player

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"time"

	"github.com/oglenyaboss/aux-player/internal/provider"
)

// Repeat mode constants matching MusicKit.PlayerRepeatMode values.
const (
	RepeatModeOff = 0 // no repeat
	RepeatModeOne = 1 // repeat current track
	RepeatModeAll = 2 // repeat entire queue
)

var ErrAudioBitrateSavedPreferenceOnly = errors.New("audio bitrate saved as preference; backend cannot change bitrate at runtime")

var ErrQueueChanged = errors.New("queue changed: unexpected track at position")

var ErrQueueCommitted = errors.New("queue track already committed")

const ExplicitRestrictedError = "CONTENT_RESTRICTED: explicit restriction (failureType 3082)"

// EQBand describes a single parametric equalizer band.
// Gain is in dB (-12.0 to +12.0). Frequency is in Hz. Q is the quality factor.
type EQBand struct {
	Frequency float64 `json:"frequency"`
	Q         float64 `json:"q"`
	Gain      float64 `json:"gain"`
}

// DefaultEQBands returns the 10 standard ISO bands with flat (0 dB) gain.
func DefaultEQBands() []EQBand {
	freqs := []float64{32, 64, 125, 250, 500, 1000, 2000, 4000, 8000, 16000}
	bands := make([]EQBand, len(freqs))
	for i, f := range freqs {
		bands[i] = EQBand{Frequency: f, Q: 1.46, Gain: 0}
	}
	return bands
}

type State struct {
	Track       *provider.Track
	Generation  uint64 // playback occurrence; increments on track start/promotion, not metadata updates
	Playing     bool
	AutoMixing  bool
	Loading     bool // true when MusicKit playbackState is loading/buffering
	Position    time.Duration
	Volume      float64  // 0.0–1.0
	Bitrate     int      // streaming bitrate in kbps; 0 = unknown
	RepeatMode  int      // RepeatModeOff / RepeatModeOne / RepeatModeAll
	ShuffleMode bool     // true = shuffle on
	Error       string   // non-empty when JS reports a playback error
	SeekLineID  uint64   // host seek sequence of the last settled precise line jump; 0 = none
	SeekLineOK  bool     // true when SeekLineID presented its first sample, false when it failed
	Logs        []string // debug-only log entries since the last delivered state (not shown in status bar)
	SkippedID   string   // catalog/library ID of a track JS silently skipped (unavailable/restricted)
	QueuePos    int      // 1-based queue position of Track; 0 = unknown

	AdvanceOnSkip func() error `json:"-"`
}

type Player interface {
	Play() error
	Pause() error
	Stop() error
	Next() error
	Previous() error
	Seek(position time.Duration) error
	SetVolume(v float64) error
	SetAudioBitrate(kbps int) error
	// SetQueue replaces the playback queue with the given catalog track IDs and
	// starts playback from the first entry.
	SetQueue(ids []string) error
	// SetPlaylist queues a library playlist by its ID (e.g. "p.XXXXX") and starts
	// playback from startIdx. This avoids per-song catalog ID resolution.
	SetPlaylist(playlistID string, startIdx int) error
	// AppendQueue adds the given track IDs to the end of the current queue
	// without interrupting playback. If nothing is playing it starts playback.
	AppendQueue(ids []string) error
	// SetRepeat sets the repeat mode: 0=off, 1=one, 2=all.
	SetRepeat(mode int) error
	// SetShuffle enables or disables shuffle playback.
	SetShuffle(on bool) error
	// SetEqualizer applies the given 10-band parametric EQ. Pass nil to bypass.
	SetEqualizer(bands []EQBand) error
	// RemoveFromQueue removes the track at idx from the queue without
	// interrupting playback of any other track.
	RemoveFromQueue(idx int) error
	// MoveInQueue moves the track at from to position to.
	MoveInQueue(from, to int) error
	// ClearQueue empties the queue and stops playback.
	ClearQueue() error
	GetState() (*State, error)
	Subscribe() <-chan State
	Close() error
}

// LineSeeker is implemented by players that can land on an exact authored
// line start for the current playback occurrence without changing the queue.
type LineSeeker interface {
	SeekLine(generation uint64, target time.Duration) error
}

// LineSeekerWithID is the correlated form of LineSeeker: the caller hands
// its own monotonic seek sequence and the player reports that jump's
// outcome back on State.SeekLineID/SeekLineOK once it presents (or fails),
// instead of the caller treating dispatch acceptance as confirmation.
type LineSeekerWithID interface {
	SeekLineWithID(generation uint64, target time.Duration, id uint64) error
}

// NextQueuer is implemented by players that need a dedicated "play next"
// call. MusicKit's live queue cannot be reordered, so AppendQueue followed by
// MoveInQueue would only reorder the view there (#161). Players that own their
// queue do not need it.
type NextQueuer interface {
	// PlayNext inserts the given track IDs straight after the current track.
	PlayNext(ids []string) error
}

// QueueEditor is implemented by players that own their queue and can edit
// it live, checked by position and ID (either ID or CatalogID matches).
// Edits return ErrQueueChanged when position and ID disagree. RemoveAt
// returns ErrQueueCommitted for the playing track or one already being
// mixed in; PlayAt on such a row restarts it instead. A refused edit
// changes nothing. InsertNext lands straight after the playing track,
// or after a committed successor pending in the sink, in one operation.
type QueueEditor interface {
	InsertNext(tracks []provider.Track) error
	RemoveAt(idx int, id string) error
	PlayAt(idx int, id string) error
}

// TrackQueuer is implemented by players that take full tracks, not just IDs. A
// library track keeps its library ID as ID and its catalog ID as CatalogID, so
// the player never has to resolve one into the other before playback.
type TrackQueuer interface {
	SetQueueTracks(tracks []provider.Track) error
	AppendQueueTracks(tracks []provider.Track) error
}

// AutoMixController is the optional capability of a player whose backend can
// run the AutoMix worker. AutoMixSupported reports backend capability together
// with worker preflight. SetAutoMixEnabled is synchronous and race-safe: turning
// AutoMix off disarms an uncommitted transition before it returns.
type AutoMixController interface {
	AutoMixSupported() bool
	SetAutoMixEnabled(on bool)
}

// LogID returns id unchanged when it is an Apple Music identifier and an opaque
// hash otherwise, so a debug line never carries a local path, a URL or free text.
func LogID(id string) string {
	if isAppleID(id) {
		return id
	}
	sum := sha256.Sum256([]byte(id))
	return "h:" + hex.EncodeToString(sum[:8])
}

func isAppleID(id string) bool {
	if id == "" {
		return false
	}
	if id[0] >= '0' && id[0] <= '9' {
		for i := range len(id) {
			if id[i] < '0' || id[i] > '9' {
				return false
			}
		}
		return true
	}
	if len(id) < 3 || id[1] != '.' {
		return false
	}
	switch id[0] {
	case 'i', 'l', 'p', 's':
	default:
		return false
	}
	for i := 2; i < len(id); i++ {
		c := id[i]
		if c < '0' || (c > '9' && c < 'A') || (c > 'Z' && c < 'a') || c > 'z' {
			return false
		}
	}
	return true
}
