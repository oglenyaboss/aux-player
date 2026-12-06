//go:build linux && cgo

package browserless

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"
)

type armDebugSink struct {
	noopSink
	played []string
}

func (s *armDebugSink) AutoMixSupported() bool { return true }
func (s *armDebugSink) PlayAutoMixA(string, uint64) bool {
	return false
}
func (s *armDebugSink) StopAutoMix(uint64) bool { return true }
func (s *armDebugSink) AutoMixReadAhead(uint64) (time.Duration, bool) {
	return automixReadAhead, true
}
func (s *armDebugSink) setNextMixInput(uint64, *AutomixGate) bool { return true }
func (s *armDebugSink) registerMixTail(uint64, *AutomixGate, Remainder) bool {
	return true
}
func (s *armDebugSink) WithdrawAutoMixInput(uint64, uint64, string) bool { return true }
func (s *armDebugSink) stageMix(AutomixCommit) bool                      { return true }
func (s *armDebugSink) onMixBoundary(func(mixBoundary))                  {}
func (s *armDebugSink) PlayURI(uri string)                               { s.played = append(s.played, uri) }

func armDebugPlayer(t *testing.T) (*automixWindowFixture, *syncDebugBuffer, *Player, *armDebugSink) {
	t.Helper()
	f := newAutomixWindowFixture(t, 44100, []int{50, 55, 59})
	buf := &syncDebugBuffer{}
	d := newAutomixDebug(buf)
	t.Cleanup(d.close)
	f.server.debug = d
	sink := &armDebugSink{}
	p := &Player{
		streamer: f.server,
		sink:     sink,
		debug:    d,
		mix:      mixState{sink: sink, enabled: true, readiness: mixUnchecked},
	}
	return f, buf, p, sink
}

func armFailureLine(t *testing.T, buf *syncDebugBuffer, class string) string {
	t.Helper()
	line := waitDebug(t, buf, "event=fallback reason=arm_failed role=root class="+class)
	failure := waitDebug(t, buf, "event=fallback reason=arm_failed role=root")
	if got := debugField(t, failure, "class"); got != class {
		t.Fatalf("arm failure class = %s, want %s: %s", got, class, failure)
	}
	if got := debugField(t, line, "gen"); got == "" || got == "0" {
		t.Fatalf("arm failure has no generation: %s", line)
	}
	ordinary := waitDebug(t, buf, "event=fallback reason=not_armed")
	if strings.Index(buf.String(), ordinary) < strings.Index(buf.String(), failure) {
		t.Fatal("ordinary fallback preceded the arm failure")
	}
	assertStableDebugLines(t, buf)
	return line
}

func syntheticManifestDurationDrift(f *automixWindowFixture) time.Duration {
	const perSegmentAU = 25.0009
	const segmentCount = 501
	perSegment := time.Duration(math.Round(perSegmentAU * float64(automixFramesPerAU) * float64(time.Second) / float64(f.rate)))
	segments := make([]segmentRef, segmentCount)
	for i := range segments {
		segments[i] = segmentRef{duration: perSegment.Seconds()}
	}
	f.server.mu.Lock()
	f.server.streams[f.streamID].segments = segments
	f.server.mu.Unlock()
	return time.Duration(segmentCount) * perSegment
}

func TestAutomixDebugArmRootCauses(t *testing.T) {
	t.Run("no verified AAC-LC", func(t *testing.T) {
		f, buf, p, sink := armDebugPlayer(t)
		f.server.mu.Lock()
		f.server.streams[f.streamID].nativeLC = nil
		f.server.mu.Unlock()
		p.openPrepared(preparedNext{streamURL: f.url, duration: f.duration})
		armFailureLine(t, buf, "no_verified_aac_lc")
		if len(sink.played) != 1 || sink.played[0] != f.url {
			t.Fatalf("arm failure changed ordinary playback: %v", sink.played)
		}
	})

	t.Run("empty segment list", func(t *testing.T) {
		f, buf, p, sink := armDebugPlayer(t)
		f.server.mu.Lock()
		f.server.streams[f.streamID].segments = nil
		f.server.mu.Unlock()
		p.openPrepared(preparedNext{streamURL: f.url, duration: f.duration})
		armFailureLine(t, buf, "invalid_manifest")
		if len(sink.played) != 1 || sink.played[0] != f.url {
			t.Fatalf("arm failure changed ordinary playback: %v", sink.played)
		}
	})

	t.Run("duration disagrees with manifest", func(t *testing.T) {
		f, buf, p, sink := armDebugPlayer(t)
		p.openPrepared(preparedNext{streamURL: f.url, duration: f.duration + time.Second})
		armFailureLine(t, buf, "manifest_duration_mismatch")
		if len(sink.played) != 1 || sink.played[0] != f.url {
			t.Fatalf("arm failure changed ordinary playback: %v", sink.played)
		}
	})

	t.Run("accumulated segment rounding", func(t *testing.T) {
		f, buf, p, sink := armDebugPlayer(t)
		duration := syntheticManifestDurationDrift(f)
		p.openPrepared(preparedNext{streamURL: f.url, duration: duration})
		armFailureLine(t, buf, "manifest_duration_mismatch")
		if len(sink.played) != 1 || sink.played[0] != f.url {
			t.Fatalf("arm failure changed ordinary playback: %v", sink.played)
		}
	})

	t.Run("ambiguous segment boundary", func(t *testing.T) {
		f, buf, p, sink := armDebugPlayer(t)
		f.server.mu.Lock()
		st := f.server.streams[f.streamID]
		st.segments = append([]segmentRef(nil), st.segments...)
		st.segments[1].duration += 0.01
		f.server.mu.Unlock()
		p.openPrepared(preparedNext{streamURL: f.url, duration: f.duration})
		armFailureLine(t, buf, "ambiguous_segment_boundary")
		if len(sink.played) != 1 || sink.played[0] != f.url {
			t.Fatalf("arm failure changed ordinary playback: %v", sink.played)
		}
	})

	t.Run("private stream marker stays out of diagnostics", func(t *testing.T) {
		const marker = "PRIVATE_WORKER_STREAM_MARKER"
		f, buf, p, sink := armDebugPlayer(t)
		uri := fmt.Sprintf("http://127.0.0.1:%d/stream/%s/%s.aac", f.server.port, marker, f.server.authToken)
		p.openPrepared(preparedNext{streamURL: uri, duration: f.duration})
		line := armFailureLine(t, buf, "unknown_stream")
		if strings.Contains(line, marker) || strings.Contains(buf.String(), marker) {
			t.Fatalf("private stream marker leaked into diagnostics: %s", buf.String())
		}
		if len(sink.played) != 1 || sink.played[0] != uri {
			t.Fatalf("arm failure changed ordinary playback: %v", sink.played)
		}
	})
}

func TestAutoMixArmDebugClassMapping(t *testing.T) {
	const secret = "SENTINEL_SECRET https://example.invalid/private /tmp/private-worker"
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"bad pause", errAutomixBadPause, "invalid_request"},
		{"missing sink", errAutomixMissingArmInput, "invalid_request"},
		{"unknown stream", errAutomixUnknownStream, "unknown_stream"},
		{"no verified AAC-LC", errAutomixNoVerifiedAACLC, "no_verified_aac_lc"},
		{"unsupported rate", errAutomixUnsupportedRate, "invalid_manifest"},
		{"no manifest", errAutomixNoManifest, "invalid_manifest"},
		{"short track", errAutomixShortTrack, "invalid_manifest"},
		{"ambiguous segment", errAutomixAmbiguousSegment, "ambiguous_segment_boundary"},
		{"manifest duration", errAutomixManifestDuration, "manifest_duration_mismatch"},
		{"invalid remainder", errAutomixInvalidRemainder, "invalid_remainder"},
		{"ambiguous origin", errAutomixAmbiguousOrigin, "ambiguous_source_origin"},
		{"reader unavailable", errAutomixReaderUnavailable, "reader_unavailable"},
		{"duplicate generation", errAutomixDuplicateGeneration, "duplicate_generation"},
		{"wrapped cause", fmt.Errorf("automix: prepare: %w", errAutomixManifestDuration), "manifest_duration_mismatch"},
		{"unknown error", errors.New(secret), "other"},
		{"wrapped unknown error", fmt.Errorf("automix: prepare: %w", errors.New(secret)), "other"},
		{"nil error", nil, "other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			class := automixArmClass(tc.err)
			if class != tc.want {
				t.Fatalf("class = %q, want %q", class, tc.want)
			}
			if strings.Contains(class, "SENTINEL_SECRET") || strings.Contains(class, "example.invalid") || strings.Contains(class, "/tmp/") {
				t.Fatalf("class leaked private data: %q", class)
			}
		})
	}
}

func TestAutomixDebugArmErrorPaths(t *testing.T) {
	stage := func(AutomixCommit) bool { return true }
	armClass := func(t *testing.T, err error, want string) {
		t.Helper()
		if err == nil {
			t.Fatalf("arm succeeded, want %s", want)
		}
		if got := automixArmClass(err); got != want {
			t.Fatalf("arm class = %s, want %s (%v)", got, want, err)
		}
	}

	t.Run("invalid request", func(t *testing.T) {
		f := newAutomixWindowFixture(t, 44100, []int{50, 55})
		paused := func() bool { return false }
		_, err := f.server.ArmAutomix(f.streamID, 42, f.duration, Remainder{}, runningClock, stage, paused, paused)
		armClass(t, err, "invalid_request")
		_, err = f.server.ArmAutomix(f.streamID, 0, f.duration, Remainder{}, runningClock, stage)
		armClass(t, err, "invalid_request")
	})
	t.Run("unknown stream", func(t *testing.T) {
		f := newAutomixWindowFixture(t, 44100, []int{50, 55})
		_, err := f.server.ArmAutomix("not-a-stream", 42, f.duration, Remainder{}, runningClock, stage)
		armClass(t, err, "unknown_stream")
	})
	t.Run("no verified AAC-LC", func(t *testing.T) {
		f := newAutomixWindowFixture(t, 44100, []int{50, 55})
		f.server.mu.Lock()
		f.server.streams[f.streamID].nativeLC = nil
		f.server.mu.Unlock()
		_, err := f.server.ArmAutomix(f.streamID, 42, f.duration, Remainder{}, runningClock, stage)
		armClass(t, err, "no_verified_aac_lc")
	})
	t.Run("absent manifest", func(t *testing.T) {
		f := newAutomixWindowFixture(t, 44100, []int{50, 55})
		_, err := f.server.ArmAutomix(f.streamID, 42, 0, Remainder{}, runningClock, stage)
		armClass(t, err, "invalid_manifest")
	})
	t.Run("shorter than trim", func(t *testing.T) {
		f := newAutomixWindowFixture(t, 44100, []int{2})
		_, err := f.server.ArmAutomix(f.streamID, 42, f.duration, Remainder{}, runningClock, stage)
		armClass(t, err, "invalid_manifest")
	})
	t.Run("ambiguous segment boundary", func(t *testing.T) {
		f := newAutomixWindowFixture(t, 44100, []int{50, 55})
		f.server.mu.Lock()
		st := f.server.streams[f.streamID]
		st.segments = append([]segmentRef(nil), st.segments...)
		st.segments[1].duration += 0.01
		f.server.mu.Unlock()
		_, err := f.server.ArmAutomix(f.streamID, 42, f.duration, Remainder{}, runningClock, stage)
		armClass(t, err, "ambiguous_segment_boundary")
	})
	t.Run("manifest duration mismatch", func(t *testing.T) {
		f := newAutomixWindowFixture(t, 44100, []int{50, 55})
		_, err := f.server.ArmAutomix(f.streamID, 42, f.duration+time.Second, Remainder{}, runningClock, stage)
		armClass(t, err, "manifest_duration_mismatch")
	})
	t.Run("invalid remainder", func(t *testing.T) {
		f := newAutomixWindowFixture(t, 44100, []int{50, 55})
		from := Remainder{streamID: f.streamID, nonce: "bad", uri: f.server.automixURI(f.streamID, "aac") + "?automix_r=bad"}
		_, err := f.server.ArmAutomix(f.streamID, 42, f.duration, from, runningClock, stage)
		armClass(t, err, "invalid_remainder")
	})
	t.Run("ambiguous source origin", func(t *testing.T) {
		f := newAutomixWindowFixture(t, 44100, []int{50, 55})
		b := newAutomixFixtureOn(t, f.server, f.rate, []int{33, 47})
		from := fixtureRemainder(t, b, 3072)
		from.trimFrames++
		f.server.remainderMu.Lock()
		grant := f.server.remainders[from.nonce]
		grant.trimFrames = from.trimFrames
		f.server.remainders[from.nonce] = grant
		f.server.remainderMu.Unlock()
		_, err := f.server.ArmAutomix(b.streamID, 42, b.duration, from, runningClock, stage)
		armClass(t, err, "ambiguous_source_origin")
	})
	t.Run("reader unavailable", func(t *testing.T) {
		f := newAutomixWindowFixture(t, 44100, []int{50, 55})
		f.server.gates.mu.Lock()
		f.server.gates.closed = true
		f.server.gates.mu.Unlock()
		_, err := f.server.ArmAutomix(f.streamID, 42, f.duration, Remainder{}, runningClock, stage)
		armClass(t, err, "reader_unavailable")
	})
	t.Run("duplicate generation", func(t *testing.T) {
		f := newAutomixWindowFixture(t, 44100, []int{50, 55})
		g, err := f.server.ArmAutomix(f.streamID, 42, f.duration, Remainder{}, runningClock, stage)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(g.Release)
		_, err = f.server.ArmAutomix(f.streamID, 42, f.duration, Remainder{}, runningClock, stage)
		armClass(t, err, "duplicate_generation")
	})
}
