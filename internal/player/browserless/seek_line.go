//go:build linux || darwin || windows

package browserless

import (
	"errors"
	"time"
)

var (
	ErrSeekLineStaleGeneration = errors.New("seek line: stale generation")
	ErrSeekLineNoStream        = errors.New("seek line: no current stream")
	ErrSeekLineUnsupported     = errors.New("seek line: unsupported backend")
	ErrSeekLineRejected        = errors.New("seek line: open rejected")
)

// seekLineAttempt records the last confirmed position and retry source of a
// precise line jump until the sink presents its first sample. A stream or
// sink failure inside that window restores the record instead of publishing
// the requested target. hostID is the caller's monotonic seek sequence:
// the settled outcome is published on State.SeekLineID/SeekLineOK under it.
type seekLineAttempt struct {
	id             uint64
	hostID         uint64
	generation     uint64
	streamID       string
	prevURL        string
	prevPin        *trackStream
	prevSeek       time.Duration
	prevPos        time.Duration
	prevAutoMixing bool
	target         time.Duration
}

// pendingSeekLineLocked returns the unconfirmed jump attempt for streamID
// (any stream when empty). Callers hold mu.
func (p *Player) pendingSeekLineLocked(streamID string) *seekLineAttempt {
	att := p.seekLinePending
	if att == nil {
		return nil
	}
	if att.generation != p.state.Generation {
		p.seekLinePending = nil
		return nil
	}
	if streamID != "" && att.streamID != streamID {
		return nil
	}
	return att
}

// seekLineFailureHandledLocked reports whether a failure for streamID was
// already restored by the sibling failure callback (streamer onFail and sink
// OnError both fire for one failed open), so it must not clear the restored
// source again. Callers hold mu.
func (p *Player) seekLineFailureHandledLocked(streamID string) bool {
	att := p.seekLineFailed
	return att != nil && p.seekLinePending == nil &&
		att.generation == p.state.Generation && att.streamID == streamID &&
		p.curStream == att.streamID && p.curStreamURL == att.prevURL
}

// restoreSeekLineLocked reverts to the attempt's confirmed position and
// source. The sink still holds the failed jump stream, so playback stops
// until a retry reopens it. Callers hold mu.
func (p *Player) restoreSeekLineLocked(att *seekLineAttempt) {
	p.seekOffset = att.prevSeek
	p.state.Position = att.prevPos
	p.state.Playing = false
	p.state.AutoMixing = att.prevAutoMixing
	p.setStreamLocked(att.prevURL, att.prevPin)
	p.seekLinePending = nil
	p.seekLineFailed = att
}

func (p *Player) clearSeekLineLocked() {
	p.seekLinePending = nil
	p.seekLineFailed = nil
}
