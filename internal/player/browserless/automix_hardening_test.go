//go:build linux || darwin || windows

package browserless

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestAutomixReadyEndOfSegment(t *testing.T) {
	a := newAutomixWindowFixture(t, 44100, []int{90, 31})
	b := newAutomixFixtureOn(t, a.server, a.rate, []int{61})
	r := fixtureRemainder(t, b, 3072)
	excluded := make(chan struct{})
	blocked, release := commitBarrier(t)
	defer release()
	a.server.decrypt = func(p []byte, st *trackStream) ([]byte, error) {
		if st.trackID == a.streamID && bytes.Equal(p, a.adts[1]) {
			close(excluded)
			<-blocked
			return nil, errors.New("excluded segment unavailable")
		}
		return p, nil
	}
	staged := make(chan AutomixCommit, 1)
	g := fixtureGate(t, a, Remainder{}, runningClock, func(c AutomixCommit) bool { staged <- c; return true })
	if !g.Publish(90, make([]byte, 4096), r, "edge") {
		t.Fatal("could not publish segment-end cut")
	}
	resp := fixtureGET(t, t.Context(), g.URI())
	select {
	case <-excluded:
		t.Fatal("waited for excluded audio instead of committing at the verified segment boundary")
	case <-staged:
	case <-time.After(commitTestTimeout):
		t.Fatal("did not stage at the boundary")
	}
	assertCommitBody(t, resp, a.adts[0])
	if a.hits[1].Load() != 0 {
		t.Fatal("fetched a wholly excluded segment")
	}
}

func TestAutomixQuietBootstrapDeclinesReadyPlan(t *testing.T) {
	a := newAutomixWindowFixture(t, 44100, []int{90, 62})
	b := newAutomixFixtureOn(t, a.server, a.rate, []int{61})
	wire := automixFixtureEncode(t, make([]byte, 151*1024*4), a.rate)
	frames, err := parseAutomixADTS(wire, a.rate)
	if err != nil || len(frames) != 152 {
		t.Fatal("invalid silent fixture")
	}
	a.adts[0], a.adts[1] = wire[:frames[90].start], wire[frames[90].start:]
	var stages atomic.Int32
	g := fixtureGate(t, a, Remainder{}, pausedClock, func(AutomixCommit) bool { stages.Add(1); return true })
	if !g.Publish(140, make([]byte, 4), fixtureRemainder(t, b, 3072), "ready") {
		t.Fatal("could not publish ahead of stalled clock")
	}
	assertCommitBody(t, fixtureGET(t, t.Context(), g.URI()), wire)
	if _, committed := g.Committed(); committed || stages.Load() != 0 {
		t.Fatal("staged a cut while the source was starved")
	}
}

func TestAutomixPausedSegmentFrontier(t *testing.T) {
	const cut = (44100*2 + automixEncoderTrim) / automixFramesPerAU
	a := newAutomixWindowFixture(t, 44100, []int{cut, 31})
	b := newAutomixFixtureOn(t, a.server, a.rate, []int{61})
	r := fixtureRemainder(t, b, 3072)
	var received atomic.Bool
	var polls atomic.Int32
	atBudget := make(chan struct{})
	clock := func(uint64) (time.Duration, bool) {
		if received.Load() && polls.Add(1) == 5 {
			close(atBudget)
		}
		return 0, true
	}
	var stages atomic.Int32
	g := fixtureGate(t, a, Remainder{}, clock, func(AutomixCommit) bool { stages.Add(1); return true })
	resp := fixtureGET(t, t.Context(), g.URI())
	prefix := make([]byte, len(a.adts[0]))
	if _, err := io.ReadFull(resp.Body, prefix); err != nil || !bytes.Equal(prefix, a.adts[0]) {
		t.Fatalf("paused prefix: %v", err)
	}
	received.Store(true)
	awaitCommit(t, atBudget)
	if !g.Publish(cut, make([]byte, 4), r, "paused edge") {
		t.Fatal("healthy pause lost its last safe AU")
	}
	assertCommitBody(t, resp, nil)
	if a.hits[1].Load() != 0 || stages.Load() != 1 {
		t.Fatal("paused boundary was not staged before next fetch")
	}
}

func TestAutomixCommittedURIRefusesReopen(t *testing.T) {
	a := newAutomixWindowFixture(t, 44100, []int{30, 31})
	b := newAutomixFixtureOn(t, a.server, a.rate, []int{61})
	var stages atomic.Int32
	g := fixtureGate(t, a, Remainder{}, runningClock, func(AutomixCommit) bool { stages.Add(1); return true })
	if !g.Publish(20, make([]byte, 4), fixtureRemainder(t, b, 3072), "retry") {
		t.Fatal("could not publish cut")
	}
	assertCommitBody(t, fixtureGET(t, t.Context(), g.URI()), a.fullADTS[:a.fullFrames[20].start])
	for _, retired := range []bool{false, true} {
		if retired {
			g.Release()
		}
		for _, byteRange := range []string{"", "bytes=0-"} {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, g.URI(), nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Range", byteRange)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode < 400 {
				t.Errorf("unsupported marked retry (retired=%t range=%q): status %d", retired, byteRange, resp.StatusCode)
			}
		}
	}
	assertCommitBody(t, fixtureGET(t, t.Context(), a.url), a.fullADTS)
	assertCommitBody(t, fixtureGET(t, t.Context(), g.URI()+"&start_seg=1"), a.adts[1])
	if stages.Load() != 1 {
		t.Fatal("reopen staged another chain")
	}
}

func TestAutomixCommittedRemainderPinsValidatedHeadAndTrack(t *testing.T) {
	a := newAutomixWindowFixture(t, 44100, []int{30, 31})
	b := newAutomixFixtureOn(t, a.server, a.rate, []int{30, 31, 25})
	var changedTail atomic.Bool
	b.server.decrypt = func(p []byte, st *trackStream) ([]byte, error) {
		if changedTail.Load() && st.trackID == b.streamID && bytes.Equal(p, b.adts[2]) {
			p = bytes.Clone(p)
			p[len(p)-1] ^= 1
		}
		return p, nil
	}
	head, err := b.server.ExtractAutomixWindow(t.Context(), b.streamID, b.duration, 0, 50000, b.rate, 0)
	if err != nil {
		t.Fatal(err)
	}
	r, err := b.server.PrepareAutomixRemainder(t.Context(), b.streamID, b.duration, 44100, head, 4)
	if err != nil || r.Segment() != 1 || r.SkipAU() != 11 {
		t.Fatalf("prepared B: segment %d skip %d err %v", r.Segment(), r.SkipAU(), err)
	}
	g := fixtureGate(t, a, Remainder{}, runningClock, func(AutomixCommit) bool { return true })
	if !g.Publish(20, make([]byte, 4), r, "pinned") {
		t.Fatal("could not publish cut")
	}
	b.server.RevokeAutomixRemainder(r)
	assertCommitBody(t, fixtureGET(t, t.Context(), g.URI()), a.fullADTS[:a.fullFrames[20].start])
	c, ok := g.Committed()
	if !ok {
		t.Fatal("cut not committed")
	}
	want := b.fullADTS[b.fullFrames[41].start:]
	assertCommitBody(t, fixtureGET(t, t.Context(), c.Remainder.URI()), want)
	b.adts[1] = b.adts[1][b.fullFrames[31].start-b.fullFrames[30].start:]
	assertCommitBody(t, fixtureGET(t, t.Context(), c.Remainder.URI()), want)
	b.server.mu.Lock()
	delete(b.server.streams, b.streamID)
	b.server.mu.Unlock()
	assertCommitBody(t, fixtureGET(t, t.Context(), c.Remainder.URI()), want)
	if fixtureGET(t, t.Context(), b.url).StatusCode != http.StatusNotFound || b.hits[1].Load() != 1 || b.hits[2].Load() != 3 {
		t.Fatal("grant must pin only validated startup data and open the remaining track independently of the pruned map")
	}
	changedTail.Store(true)
	body, err := io.ReadAll(fixtureGET(t, t.Context(), c.Remainder.URI()).Body)
	if !errors.Is(err, io.ErrUnexpectedEOF) || !bytes.Equal(body, b.fullADTS[b.fullFrames[41].start:b.fullFrames[61].start]) {
		t.Fatalf("changed unmeasured B suffix: %d bytes, err %v; must abort the representation", len(body), err)
	}
	g.Release()
	if fixtureGET(t, t.Context(), c.Remainder.URI()).StatusCode == http.StatusOK {
		t.Fatal("released grant still authorizes a pruned track")
	}
}

func TestAutomixRemainderBoundedReaders(t *testing.T) {
	b := newAutomixWindowFixture(t, 44100, []int{30, 31})
	r := fixtureRemainder(t, b, 3072)
	entered := make(chan struct{}, automixMaxRemainders)
	wait, release := commitBarrier(t)
	defer release()
	b.server.server.Handler.(*http.ServeMux).HandleFunc("GET /stream/{id}/{file}", func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get("X-Block") == "1" {
			w = &commitWriteBarrier{ResponseWriter: w, before: func(start, _ int) {
				if start == 0 {
					entered <- struct{}{}
					<-wait
				}
			}}
		}
		b.server.handleStream(w, req)
	})
	results := make(chan error, automixMaxRemainders)
	for range automixMaxRemainders {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, r.URI(), nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Block", "1")
		go func() {
			resp, err := http.DefaultClient.Do(req)
			if err == nil {
				defer func() { _ = resp.Body.Close() }()
				var body []byte
				body, err = io.ReadAll(resp.Body)
				if err == nil && !bytes.Equal(body, b.fullADTS[b.fullFrames[1].start:]) {
					err = errors.New("admitted B changed on revoke")
				}
			}
			results <- err
		}()
	}
	for range automixMaxRemainders {
		awaitCommit(t, entered)
	}
	b.server.RevokeAutomixRemainder(r)
	replacement := fixtureRemainder(t, b, 3072)
	if got := fixtureGET(t, t.Context(), replacement.URI()).StatusCode; got != http.StatusServiceUnavailable {
		t.Fatalf("new grant bypassed in-flight bound: %d", got)
	}
	release()
	for range automixMaxRemainders {
		if err := awaitCommit(t, results); err != nil {
			t.Fatal(err)
		}
	}
	assertCommitBody(t, fixtureGET(t, t.Context(), replacement.URI()), b.fullADTS[b.fullFrames[1].start:])
	if got := fixtureGET(t, t.Context(), r.URI()).StatusCode; got != http.StatusBadRequest {
		t.Fatalf("retired grant reopened: %d", got)
	}
}

func TestAutomixRemainderRejectsForeignWindow(t *testing.T) {
	a := newAutomixWindowFixture(t, 44100, []int{30, 31})
	head, err := a.server.ExtractAutomixWindow(t.Context(), a.streamID, a.duration, 0, a.totalSamples, a.rate, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range []*automixWindowFixture{newAutomixFixtureOn(t, a.server, a.rate, []int{30, 31}), newAutomixWindowFixture(t, a.rate, []int{30, 31})} {
		if a.server != b.server {
			b.server.streams[a.streamID] = b.server.streams[b.streamID]
			b.streamID = a.streamID
		}
		b.adts[0] = b.adts[0][b.fullFrames[1].start:]
		if _, err := b.server.PrepareAutomixRemainder(t.Context(), b.streamID, b.duration, 44100, head, 4); err == nil {
			t.Errorf("qualified an unmeasured B with A's head (same server=%t)", a.server == b.server)
		}
		if b.hits[0].Load() != 0 || b.hits[1].Load() != 0 {
			t.Fatal("preparing an invalid coordinate fetched audio")
		}
		assertCommitBody(t, fixtureGET(t, t.Context(), b.url), b.fullADTS[b.fullFrames[1].start:])
	}
	replacement := newAutomixFixtureOn(t, a.server, a.rate, []int{30, 31})
	a.server.mu.Lock()
	a.server.streams[a.streamID] = a.server.streams[replacement.streamID]
	a.server.mu.Unlock()
	if _, err := a.server.PrepareAutomixRemainder(t.Context(), a.streamID, a.duration, 44100, head, 4); err == nil {
		t.Fatal("a replaced source with the old URI reused the original head")
	}
}

func TestAutomixNeedsNativeAACLC(t *testing.T) {
	a := newAutomixWindowFixture(t, 44100, []int{30, 31})
	st := a.server.streams[a.streamID]
	init := fixtureAACInit(t, a.rate)
	mutate := func(old, replacement []byte) []byte {
		t.Helper()
		if !bytes.Contains(init, old) {
			t.Fatalf("missing MP4 fixture field %x", old)
		}
		return bytes.Replace(init, old, replacement, 1)
	}
	asc := []byte{0x12, 0x10, 0x56, 0xe5, 0}
	for _, tc := range []struct {
		name     string
		data     []byte
		complete bool
	}{
		{"missing", nil, true},
		{"incomplete download", init, false},
		{"no native descriptor", mutate([]byte("esds"), []byte("free")), true},
		{"incidental descriptor", mutate([]byte("stsd"), []byte("free")), true},
		{"explicit HE-AAC", mutate(asc, []byte{0x2a, 0x10, 0x56, 0xe5, 0}), true},
		{"sync extension SBR", mutate(asc, []byte{0x12, 0x10, 0x56, 0xe5, 0x80}), true},
		{"960 sample frames", mutate(asc, []byte{0x12, 0x14, 0x56, 0xe5, 0}), true},
		{"invalid descriptor length", mutate(append([]byte{5}, asc...), append([]byte{99}, asc...)), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st.setAudioConfig(tc.data, tc.complete)
			if st.audioCfg.ObjectType != 2 || st.audioCfg.FreqIndex != 4 || st.audioCfg.ChanConfig != 2 {
				t.Fatal("legacy ADTS config changed")
			}
			if g, err := a.server.ArmAutomix(a.streamID, 41, a.duration, Remainder{}, runningClock, func(AutomixCommit) bool { return true }); err == nil {
				g.Release()
				t.Error("an inferred or unsupported format armed the gate")
			}
			if _, err := a.server.AutomixRate(t.Context(), a.streamID); err == nil {
				t.Error("rate probe trusted generated ADTS headers")
			}
			if _, err := a.server.ExtractAutomixWindow(t.Context(), a.streamID, a.duration, 0, 512, a.rate, 0); err == nil {
				t.Error("B extraction accepted unverified metadata")
			}
			assertCommitBody(t, fixtureGET(t, t.Context(), a.url), a.fullADTS)
		})
	}
}

func TestAutomixInitDownloadProvenance(t *testing.T) {
	a := newAutomixWindowFixture(t, 48000, []int{30, 31})
	init := fixtureAACInit(t, 48000)
	end := 100 + len(init) - 1
	for _, tc := range []struct {
		name         string
		status       int
		rangeHeader  string
		short, valid bool
	}{
		{"exact", 206, fmt.Sprintf("bytes 100-%d/%d", end, end+1), false, true},
		{"ignored", 200, "", false, false},
		{"misplaced", 206, fmt.Sprintf("bytes 0-%d/%d", len(init)-1, end+1), false, false},
		{"interrupted", 206, fmt.Sprintf("bytes 100-%d/*", end), true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Range") != fmt.Sprintf("bytes=100-%d", end) {
					t.Error("lost init range")
				}
				w.Header().Set("Content-Range", tc.rangeHeader)
				if tc.short {
					w.Header().Set("Content-Length", fmt.Sprint(len(init)+1))
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write(init)
			}))
			defer up.Close()
			data, complete := readTrackInit(t.Context(), up.URL, 100, int64(len(init)))
			st := a.server.streams[a.streamID]
			st.setAudioConfig(data, complete)
			if st.audioCfg.FreqIndex != 3 {
				t.Fatal("ordinary init parser lost its bytes")
			}
			got, err := a.server.AutomixRate(t.Context(), a.streamID)
			if (err == nil) != tc.valid || (tc.valid && got != 48000) {
				t.Fatalf("rate %d, err=%v, complete=%t", got, err, complete)
			}
			assertCommitBody(t, fixtureGET(t, t.Context(), a.url), a.fullADTS)
		})
	}
}

func TestAutomixRateEmptyManifest(t *testing.T) {
	a := newAutomixWindowFixture(t, 44100, []int{30})
	a.server.streams[a.streamID].segments = nil
	defer func() {
		if p := recover(); p != nil {
			t.Errorf("rate probe panicked: %v", p)
		}
	}()
	if _, err := a.server.AutomixRate(t.Context(), a.streamID); err == nil {
		t.Fatal("empty manifest passed the rate probe")
	}
	assertCommitBody(t, fixtureGET(t, t.Context(), a.url), nil)
}

func TestAutomixRejectsMPEG2AndMultipleRawBlocks(t *testing.T) {
	for _, tc := range []struct {
		offset int
		mask   byte
	}{{1, 8}, {6, 1}} {
		a := newAutomixWindowFixture(t, 44100, []int{30, 31})
		for _, seg := range a.adts {
			frames, err := parseAutomixADTS(seg, a.rate)
			if err != nil {
				t.Fatal(err)
			}
			for _, f := range frames {
				seg[f.start+tc.offset] |= tc.mask
			}
		}
		if _, err := a.server.AutomixRate(t.Context(), a.streamID); err == nil {
			t.Errorf("rate accepted unsupported ADTS layout (byte %d)", tc.offset)
		}
		if _, err := a.server.ExtractAutomixWindow(t.Context(), a.streamID, a.duration, 0, a.totalSamples, a.rate, 0); err == nil {
			t.Errorf("extraction accepted unsupported ADTS layout (byte %d)", tc.offset)
		}
		assertCommitBody(t, fixtureGET(t, t.Context(), a.url), bytes.Join(a.adts, nil))
	}
}

func TestAutomixMinimumPrerollAtSegmentBoundary(t *testing.T) {
	a := newAutomixWindowFixture(t, 44100, []int{30, 31})
	const from = 30*1024 - automixEncoderTrim
	w, err := a.server.ExtractAutomixWindow(t.Context(), a.streamID, a.duration, from, from+1024, a.rate, 0)
	if err != nil || !bytes.Equal(w.PCM(), a.pcmRange(t, from, from+1024)) {
		t.Errorf("cold decoder returned inexact first AU: %v", err)
	}
	head, err := a.server.ExtractAutomixWindow(t.Context(), a.streamID, a.duration, 0, a.totalSamples, a.rate, 0)
	if err != nil {
		t.Fatal(err)
	}
	r, err := a.server.PrepareAutomixRemainder(t.Context(), a.streamID, a.duration, from+1, head, 0)
	if err != nil {
		t.Fatal(err)
	}
	pcm := automixFixtureDecode(t, a.get(t, r.URI()), a.rate)
	if !bytes.Equal(pcm[r.TrimFrames()*4:], a.pcmRange(t, from+1, a.totalSamples)) {
		t.Fatal("B at a partial cold start differs from full decode")
	}
}

func TestAutomixRoundedDurations(t *testing.T) {
	a := newAutomixWindowFixture(t, 44100, []int{30, 31})
	if w, err := a.server.ExtractAutomixWindow(t.Context(), a.streamID, a.duration.Round(time.Millisecond), 0, a.totalSamples, a.rate, 0); err != nil || !bytes.Equal(w.PCM(), a.pcmRange(t, 0, a.totalSamples)) {
		t.Errorf("millisecond-rounded catalog: %v", err)
	}
	shifted := a.duration + time.Duration(0.45*automixFramesPerAU*float64(time.Second)/float64(a.rate))
	if _, err := a.server.ExtractAutomixWindow(t.Context(), a.streamID, shifted, 0, 512, a.rate, 0); err == nil {
		t.Fatal("accepted a catalog beyond the 0.4-AU tolerance")
	}
	st := a.server.streams[a.streamID]
	seg := a.segments[1]
	seg.duration = math.Round(seg.duration*1e6) / 1e6
	st.segments = make([]segmentRef, 600)
	for i := range st.segments {
		st.segments[i] = seg
	}
	duration := time.Duration(float64(time.Second) * 600 * seg.duration)
	g, err := a.server.ArmAutomix(a.streamID, 42, duration, Remainder{}, runningClock, func(AutomixCommit) bool { return false })
	if err != nil {
		t.Fatalf("600 rounded EXTINF segments: %v", err)
	}
	defer g.Release()
	w, err := a.server.ExtractAutomixWindow(t.Context(), a.streamID, duration, 0, 512, a.rate, 0)
	if err != nil || w.TotalSamples() != 600*31*1024-automixEncoderTrim {
		t.Fatalf("rounded manifest: %d samples, %v", w.TotalSamples(), err)
	}
}

func TestAutomixAnalysisDownloadBound(t *testing.T) {
	for _, kind := range []string{"chunked", "content length", "ignored range"} {
		t.Run(kind, func(t *testing.T) {
			a := newAutomixWindowFixture(t, 44100, []int{30})
			st := a.server.streams[a.streamID]
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if kind == "content length" {
					w.Header().Set("Content-Length", fmt.Sprint(automixADTSLimit+1))
					w.(http.Flusher).Flush()
					<-r.Context().Done()
					return
				}
				w.(http.Flusher).Flush()
				if kind == "ignored range" {
					_, _ = w.Write(a.fullADTS)
					return
				}
				block := make([]byte, 64<<10)
				for n := 0; n <= automixADTSLimit; n += len(block) {
					if _, err := w.Write(block); err != nil {
						return
					}
				}
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			}))
			t.Cleanup(up.Close)
			st.baseURI = up.URL + "/"
			if kind == "ignored range" {
				st.segments[0].offset, st.segments[0].length = 100, int64(len(a.fullADTS)-1)
			}
			var decrypts atomic.Int32
			a.server.decrypt = func(data []byte, _ *trackStream) ([]byte, error) { decrypts.Add(1); return data, nil }
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			if _, err := a.server.ExtractAutomixWindow(ctx, a.streamID, a.duration, 0, 512, a.rate, 0); !errors.Is(err, errAutomixSegmentBound) || decrypts.Load() != 0 {
				t.Errorf("analysis read outside bound: decrypts=%d err=%v", decrypts.Load(), err)
			}
			if len(st.seg0AAC) != 0 {
				t.Errorf("analysis retained %d bytes in foreground cache", len(st.seg0AAC))
			}
			if kind == "ignored range" {
				assertCommitBody(t, fixtureGET(t, t.Context(), a.url), a.fullADTS)
			}
		})
	}
}

func TestAutomixAnalysisValidRangeAndDecryptBound(t *testing.T) {
	a := newAutomixWindowFixture(t, 48000, []int{30})
	st := a.server.streams[a.streamID]
	seg := &st.segments[0]
	seg.offset, seg.length = 100, int64(len(a.fullADTS))
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		want := fmt.Sprintf("100-%d", 99+len(a.fullADTS))
		if r.Header.Get("Range") != "bytes="+want {
			t.Error("wrong analysis Range")
		}
		w.Header().Set("Content-Range", "bytes "+want+"/*")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(a.fullADTS)
	}))
	defer up.Close()
	st.baseURI = up.URL + "/"
	rate, err := a.server.AutomixRate(t.Context(), a.streamID)
	if err != nil || rate != a.rate {
		t.Fatalf("valid bounded partial response: %d / %v", rate, err)
	}
	a.server.decrypt = func([]byte, *trackStream) ([]byte, error) { return make([]byte, automixADTSLimit+1), nil }
	if _, err := a.server.AutomixRate(t.Context(), a.streamID); !errors.Is(err, errAutomixSegmentBound) {
		t.Fatalf("oversized decrypt output reached the parser: %v", err)
	}
	if len(st.seg0AAC) != 0 {
		t.Fatal("retained analysis plaintext in foreground cache")
	}
}

func TestAutomixCancelWhileForegroundHasSegmentZero(t *testing.T) {
	a := newAutomixWindowFixture(t, 44100, []int{30, 31})
	blocked, release := commitBarrier(t)
	defer release()
	entered := make(chan struct{})
	hold := sync.OnceFunc(func() { close(entered); <-blocked })
	a.server.decrypt = func(data []byte, _ *trackStream) ([]byte, error) { hold(); return data, nil }
	ordinary := make(chan error, 1)
	go func() {
		resp, err := http.Get(a.url)
		if err == nil {
			defer func() { _ = resp.Body.Close() }()
			var p []byte
			p, err = io.ReadAll(resp.Body)
			if err == nil && !bytes.Equal(p, a.fullADTS) {
				err = fmt.Errorf("ordinary A changed: %d bytes", len(p))
			}
		}
		ordinary <- err
	}()
	awaitCommit(t, entered)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Millisecond)
	defer cancel()
	done := make(chan error, 2)
	go func() { _, err := a.server.AutomixRate(ctx, a.streamID); done <- err }()
	go func() {
		_, err := a.server.ExtractAutomixWindow(ctx, a.streamID, a.duration, 0, 512, a.rate, 0)
		done <- err
	}()
	for range 2 {
		select {
		case err := <-done:
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("analysis did not honor cancellation: %v", err)
			}
		case <-time.After(time.Second):
			t.Fatal("canceled analysis is blocked on the foreground segment")
		}
	}
	release()
	if err := awaitCommit(t, ordinary); err != nil {
		t.Fatal(err)
	}
}
