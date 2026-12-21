//go:build linux

package browserless

import (
	"fmt"
	"strings"
	"time"

	"github.com/oglenyaboss/aux-player/internal/player"
)

type seekLineSink interface {
	PlaySeekLine(uri string, paused bool) bool
	PlaySeekLineAutoMixA(uri string, generation uint64, paused bool) bool
}

var _ player.LineSeeker = (*Player)(nil)

type seekLinePlan struct {
	rate         int
	manifest     automixManifest
	targetSample int64
	startAU      int64
	segment      int
	skipAU       int
	drop         int64
}

func seekLinePlanForServer(server *StreamServer, st *trackStream, target time.Duration, trackDur time.Duration) (seekLinePlan, error) {
	if target < 0 {
		target = 0
	}
	if trackDur > 0 && target > trackDur {
		target = trackDur
	}
	rate, err := st.nativeAutomixRate()
	if err != nil {
		return seekLinePlan{}, err
	}
	manifest, err := seekLineManifestFor(st.segments, st.totalDur, rate)
	if err != nil {
		return seekLinePlan{}, err
	}
	targetSample := int64(target) * int64(rate) / int64(time.Second)
	if targetSample >= manifest.totalSamples {
		targetSample = manifest.totalSamples - 1
	}
	if targetSample < 0 {
		targetSample = 0
	}
	physical := targetSample + automixEncoderTrim
	targetAU := physical / automixFramesPerAU
	startAU := max(int64(0), targetAU-automixDefaultPrerollAUs)
	segment, segBound, err := func() (int, int64, error) {
		if server != nil {
			return server.measuredSeekLineSegment(st, startAU, rate, manifest)
		}
		seg, serr := automixSegmentForAU(manifest, startAU)
		if serr != nil {
			return 0, 0, serr
		}
		return seg, manifest.bounds[seg], nil
	}()
	if err != nil {
		return seekLinePlan{}, err
	}
	return seekLinePlan{
		rate:         rate,
		manifest:     manifest,
		targetSample: targetSample,
		startAU:      startAU,
		segment:      segment,
		skipAU:       int(startAU - segBound), //nolint:gosec // bounded by one segment
		drop:         physical - startAU*automixFramesPerAU,
	}, nil
}

// SeekLine lands on the authored target sample of the current playback
// occurrence. It decodes from a safe earlier AU, drops preroll in the sink
// (honoring encoder priming exactly once via the drop), and rebases the
// reported position to the target as the first presented sample.
func (p *Player) SeekLine(generation uint64, target time.Duration) error {
	return p.SeekLineWithID(generation, target, 0)
}

// SeekLineWithID is SeekLine carrying the host's seek sequence: the settled
// outcome is published on State.SeekLineID/SeekLineOK under that id, so the
// host correlates follow/retry with this jump's presentation, not dispatch.
func (p *Player) SeekLineWithID(generation uint64, target time.Duration, id uint64) error {
	p.transport.Lock()
	defer p.transport.Unlock()
	return p.seekLineLockedWithID(generation, target, id)
}

func (p *Player) seekLineLocked(generation uint64, target time.Duration) error {
	return p.seekLineLockedWithID(generation, target, 0)
}

// seekLineLockedWithID is SeekLineWithID with the transport lock already
// held. The confirmed position and source stay published while the jump is
// pending: only the first presented sample promotes the target (in the
// position poll), and an asynchronous open failure before it restores the
// confirmed record instead of claiming the jump.
func (p *Player) seekLineLockedWithID(generation uint64, target time.Duration, hostID uint64) error {
	sink, hasSink := p.seekLineSink()
	restore := func(prevSeek time.Duration, prevPos time.Duration, prevURL string, prevPin *trackStream, prevAutoMixing bool, outcomeID uint64) player.State {
		p.mu.Lock()
		p.seekOffset = prevSeek
		p.state.Position = prevPos
		p.state.AutoMixing = prevAutoMixing
		if outcomeID != 0 {
			p.state.SeekLineID = outcomeID
			p.state.SeekLineOK = false
		}
		p.setStreamLocked(prevURL, prevPin)
		p.clearSeekLineLocked()
		s := p.state
		p.mu.Unlock()
		return s
	}

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return ErrSeekLineNoStream
	}
	if generation == 0 || generation != p.state.Generation {
		p.mu.Unlock()
		return ErrSeekLineStaleGeneration
	}
	if p.state.Track == nil || p.state.Loading || p.curStream == "" || p.curStreamURL == "" || p.streamer == nil {
		p.mu.Unlock()
		return ErrSeekLineNoStream
	}
	if !hasSink {
		p.mu.Unlock()
		return ErrSeekLineUnsupported
	}
	if p.seekLinePending != nil && p.seekLinePending.generation != generation {
		p.clearSeekLineLocked()
	}
	streamID := p.curStream
	streamURL := p.curStreamURL
	wasPlaying := p.state.Playing
	track := *p.state.Track
	prevSeek := p.seekOffset
	prevPos := p.state.Position
	prevAutoMixing := p.state.AutoMixing
	var prevPin *trackStream
	if pin := p.streamer.seekSource.Load(); pin != nil && pin.id == streamID {
		prevPin = pin.track
	}
	st := p.streamer.fullSource(streamID, true)
	if st == nil {
		p.mu.Unlock()
		return ErrSeekLineNoStream
	}
	if prevPin == nil {
		prevPin = st
	}
	plan, err := seekLinePlanForServer(p.streamer, st, target, track.Duration)
	if err != nil {
		p.mu.Unlock()
		return fmt.Errorf("%w: %v", ErrSeekLineUnsupported, err)
	}
	baseURL, _, _ := strings.Cut(streamURL, "?")
	targetDur := samplesDuration(plan.targetSample, plan.rate)
	beginAttempt := func() *seekLineAttempt {
		p.seekLineSeq++
		att := &seekLineAttempt{
			id: p.seekLineSeq, hostID: hostID, generation: generation, streamID: streamID,
			prevURL: streamURL, prevPin: prevPin, prevSeek: prevSeek,
			prevPos: prevPos, prevAutoMixing: prevAutoMixing, target: targetDur,
		}
		p.seekLinePending = att
		p.seekLineFailed = nil
		p.state.SeekLineID = 0
		p.state.SeekLineOK = false
		p.state.Error = ""
		p.streamErr = ""
		return att
	}
	restageSuccessor := func() {
		p.mu.Lock()
		staged := p.restageNextLocked()
		needPrefetch := !staged && p.prefetchCtx == nil && (p.nextPrep == nil || p.nextPrep.removed)
		p.mu.Unlock()
		if needPrefetch {
			p.prefetch()
		}
	}
	muHeld := true

	if p.canArmMixLocked() {
		prep := &preparedNext{track: track, streamURL: baseURL, duration: st.totalDur, bitrate: p.state.Bitrate, idx: p.idx}
		if input := p.armMixLocked(prep, Remainder{}); input != nil {
			input.gate.mu.Lock()
			input.gate.frontier = plan.startAU
			input.gate.origin = plan.startAU*automixFramesPerAU + automixEncoderTrim
			input.gate.startSeg = plan.segment
			input.gate.startSkip = plan.skipAU
			input.gate.baseSample = plan.startAU * automixFramesPerAU
			input.gate.seekRequested = plan.targetSample
			input.gate.uri += fmt.Sprintf("&seek_trim=%d", plan.drop)
			gateURI := input.gate.uri
			gateGen := input.gate.generation
			input.gate.mu.Unlock()

			var old *mixPlayback
			if active := p.mix.active; active != nil {
				nextID, nextIdx := "", -1
				if p.nextPrep != nil && !p.nextPrep.removed {
					nextID, nextIdx = stableID(p.nextPrep), p.nextPrep.idx
				} else if idx, nt, ok := p.candidateLocked(false); ok {
					nextID, nextIdx = stableTrackID(nt), idx
				}
				if nextID != "" {
					p.captureCarriedLocked(active, input, nextID, nextIdx, plan.targetSample)
				}
				old = p.detachMixLocked()
			}
			p.mix.active = &mixPlayback{mixInput: input}
			p.prepareCarryLocked(p.mix.active, input)
			p.setStreamLocked(baseURL, input.gate.track)
			p.stagedPreps = nil
			p.ended = false
			p.state.AutoMixing = false
			att := beginAttempt()
			s := p.state
			p.mu.Unlock()
			muHeld = false

			if sink.PlaySeekLineAutoMixA(gateURI, gateGen, !wasPlaying) {
				p.mu.Lock()
				failed := p.seekLineFailed == att
				p.mu.Unlock()
				if failed {
					if old != nil {
						old.release()
					}
					p.sink.Pause()
					return ErrSeekLineRejected
				}
				if old != nil {
					old.release()
				}
				if input.carriedChild != nil {
					p.mu.Lock()
					if active := p.mix.active; active != nil && active.mixInput == input {
						p.registerCarriedLocked(active, input)
					}
					p.mu.Unlock()
				}
				p.bcast.Send(s)
				if wasPlaying {
					restageSuccessor()
				}
				return nil
			}

			p.mu.Lock()
			if active := p.mix.active; active != nil && active.mixInput == input {
				p.detachMixLocked().release()
			}
			p.mu.Unlock()
			if old != nil {
				old.release()
			}
			_ = restore(prevSeek, prevPos, streamURL, prevPin, prevAutoMixing, 0)
		}
	}

	if muHeld {
		p.mu.Unlock()
	}
	p.mu.Lock()
	old := p.detachMixLocked()
	p.stagedPreps = nil
	p.ended = false
	p.state.AutoMixing = false
	p.setStreamLocked(baseURL, st)
	att := beginAttempt()
	s := p.state
	p.mu.Unlock()

	uri := fmt.Sprintf("%s?start_seg=%d&seek_skip=%d&seek_trim=%d", baseURL, plan.segment, plan.skipAU, plan.drop)
	dispatched := sink.PlaySeekLine(uri, !wasPlaying)
	if old != nil {
		old.release()
	}
	if !dispatched {
		restored := restore(prevSeek, prevPos, streamURL, prevPin, prevAutoMixing, att.hostID)
		p.bcast.Send(restored)
		return ErrSeekLineRejected
	}
	p.mu.Lock()
	failed := p.seekLineFailed == att
	p.mu.Unlock()
	if failed {
		p.sink.Pause()
		return ErrSeekLineRejected
	}
	p.bcast.Send(s)
	if wasPlaying {
		// The open cleared the sink's next URI; re-stage an already prepared
		// successor now rather than after a timer that can lose the
		// read-ahead race at the end of this track.
		restageSuccessor()
	}
	return nil
}

func (p *Player) seekLineSink() (seekLineSink, bool) {
	if s, ok := p.sink.(seekLineSink); ok {
		return s, true
	}
	if p.mix.sink != nil {
		if s, ok := p.mix.sink.(seekLineSink); ok {
			return s, true
		}
	}
	return nil, false
}
