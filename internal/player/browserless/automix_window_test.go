//go:build linux || darwin || windows

package browserless

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestAutomixWindowExactCoordinates(t *testing.T) {
	for _, rate := range []int{44100, 48000} {
		t.Run(fmt.Sprint(rate), func(t *testing.T) {
			group := 430
			if rate == 48000 {
				group = 500
			}
			f := newAutomixWindowFixture(t, rate, []int{group, group, group, group})

			from := f.totalSamples - int64(automixWindowSeconds*rate)
			tail, err := f.server.ExtractAutomixWindow(context.Background(), f.streamID, f.duration,
				from, f.totalSamples, rate, automixDefaultPrerollAUs)
			if err != nil {
				t.Fatalf("tail extraction: %v", err)
			}
			if tail.Frames() != automixWindowSeconds*rate || tail.StartSample() != from ||
				tail.TotalSamples() != f.totalSamples || tail.Rate() != rate {
				t.Fatalf("tail window = %d frames from %d of %d at %d", tail.Frames(),
					tail.StartSample(), tail.TotalSamples(), tail.Rate())
			}
			if want := f.pcmRange(t, from, f.totalSamples); !bytes.Equal(tail.PCM(), want) {
				t.Fatal("tail PCM does not match the full decoded fixture at the exact playable coordinates")
			}
			if tail.FirstAU() != int64(group) {
				t.Errorf("tail first AU = %d, want the manifest boundary %d", tail.FirstAU(), group)
			}
			for i, want := range []int32{0, 1, 1, 1} {
				if got := f.hits[i].Load(); got != want {
					t.Errorf("upstream segment %d fetched %d times, want %d", i, got, want)
				}
			}
			if got, want := tail.AUs(), []int{group, group, group}; !equalInts(got, want) {
				t.Errorf("tail AUs = %v, want %v", got, want)
			}

			var hitsBeforeHead [4]int32
			for i := range hitsBeforeHead {
				hitsBeforeHead[i] = f.hits[i].Load()
			}
			head, err := f.server.ExtractAutomixWindow(context.Background(), f.streamID, f.duration,
				0, int64(automixWindowSeconds*rate), rate, 0)
			if err != nil {
				t.Fatalf("head extraction: %v", err)
			}
			if want := f.pcmRange(t, 0, int64(automixWindowSeconds*rate)); !bytes.Equal(head.PCM(), want) {
				t.Fatal("head PCM does not match the full decoded fixture after the 2112-frame AAC trim")
			}
			if head.FirstAU() != 0 || head.StartSample() != 0 {
				t.Errorf("head first AU/sample = %d/%d, want 0/0", head.FirstAU(), head.StartSample())
			}
			for i, want := range []int32{1, 1, 1, 0} {
				if got := f.hits[i].Load() - hitsBeforeHead[i]; got != want {
					t.Errorf("head fetched segment %d %d more times, want %d", i, got, want)
				}
			}

			owned := head.WAV()
			if len(owned) != 44+len(head.PCM()) || string(owned[:4]) != "RIFF" ||
				string(owned[8:12]) != "WAVE" || string(owned[36:40]) != "data" ||
				int64(binary.LittleEndian.Uint32(owned[24:28])) != int64(rate) {
				t.Fatal("window WAV header does not describe the PCM")
			}
			owned[44] ^= 0xff
			if !bytes.Equal(head.WAV()[44:], head.PCM()) {
				t.Fatal("WAV accessor exposed owned decoded audio")
			}
		})
	}
}

func TestAutomixHeadIncludesSegmentPast28sBoundary(t *testing.T) {
	for _, tc := range []struct {
		rate   int
		groups []int
	}{{44100, []int{1206, 20}}, {48000, []int{1313, 20}}} {
		t.Run(fmt.Sprint(tc.rate), func(t *testing.T) {
			f := newAutomixWindowFixture(t, tc.rate, tc.groups)
			head, err := f.server.ExtractAutomixWindow(context.Background(), f.streamID, f.duration,
				0, int64(automixWindowSeconds*tc.rate), tc.rate, 0)
			if err != nil {
				t.Fatalf("head extraction: %v", err)
			}
			if want := f.pcmRange(t, 0, int64(automixWindowSeconds*tc.rate)); !bytes.Equal(head.PCM(), want) {
				t.Fatal("head PCM is not exact for a window ending just past a segment boundary")
			}
			if got := f.hits[1].Load(); got != 1 {
				t.Errorf("segment 1 fetched %d times, want the segment holding the last playable AU", got)
			}
		})
	}
}

func TestAutomixTailRejectsAmbiguousMapping(t *testing.T) {
	t.Run("missing whole AU", func(t *testing.T) {
		f := newAutomixWindowFixture(t, 44100, []int{430, 430, 430, 430})
		frames, err := parseAutomixADTS(f.adts[2], f.rate)
		if err != nil {
			t.Fatal(err)
		}
		f.adts[2] = bytes.Clone(f.adts[2][:frames[len(frames)-1].start])
		from := f.totalSamples - int64(automixWindowSeconds*f.rate)
		_, err = f.server.ExtractAutomixWindow(context.Background(), f.streamID, f.duration,
			from, f.totalSamples, f.rate, automixDefaultPrerollAUs)
		if err == nil {
			t.Fatal("accepted a tail with a whole AU missing from a fetched segment")
		}
		if resp, err := http.Get(f.url); err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("ordinary route failed after rejected extraction: resp=%v err=%v", resp, err)
		} else {
			_ = resp.Body.Close()
		}
	})

	t.Run("catalog shifted by one AU", func(t *testing.T) {
		f := newAutomixWindowFixture(t, 44100, []int{430, 430, 430, 430})
		shifted := f.duration + time.Duration(float64(time.Second)*automixFramesPerAU/float64(f.rate))
		from := f.totalSamples - int64(automixWindowSeconds*f.rate)
		if _, err := f.server.ExtractAutomixWindow(context.Background(), f.streamID, shifted,
			from, f.totalSamples, f.rate, automixDefaultPrerollAUs); err == nil {
			t.Fatal("accepted a catalog duration one AU longer than the manifest")
		}
	})

	t.Run("unsupported ADTS profile", func(t *testing.T) {
		f := newAutomixWindowFixture(t, 44100, []int{30, 31})
		for i, data := range f.adts {
			frames, err := parseAutomixADTS(data, f.rate)
			if err != nil {
				t.Fatal(err)
			}
			mutated := bytes.Clone(data)
			for _, frame := range frames {
				mutated[frame.start+2] &= 0x3f
			}
			f.adts[i] = mutated
		}
		if _, err := f.server.ExtractAutomixWindow(context.Background(), f.streamID, f.duration,
			0, f.totalSamples, f.rate, 0); err == nil {
			t.Fatal("accepted a non-AAC-LC fixture")
		}
		if _, err := f.server.AutomixRate(context.Background(), f.streamID); err == nil {
			t.Fatal("AutomixRate accepted a non-AAC-LC fixture")
		}
		resp, err := http.Get(f.url) //nolint:gosec // loopback fixture
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		body, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != http.StatusOK || len(body) == 0 {
			t.Fatalf("ordinary route did not survive rejected extraction: status=%d bytes=%d err=%v",
				resp.StatusCode, len(body), err)
		}
	})

	t.Run("fractional manifest AU", func(t *testing.T) {
		f := newAutomixWindowFixture(t, 48000, []int{500, 500, 500, 500})
		f.server.streams[f.streamID].segments[0].duration = 500.5 * automixFramesPerAU / 48000
		from := f.totalSamples - int64(automixWindowSeconds*f.rate)
		if _, err := f.server.ExtractAutomixWindow(context.Background(), f.streamID, f.duration,
			from, f.totalSamples, f.rate, automixDefaultPrerollAUs); err == nil {
			t.Fatal("accepted a segment duration without an exact AU boundary")
		}
	})
}

func TestAutomixRemainderFromHeadAUCounts(t *testing.T) {
	for _, rate := range []int{44100, 48000} {
		t.Run(fmt.Sprint(rate), func(t *testing.T) {
			f := newAutomixWindowFixture(t, rate, []int{30, 31})
			head, err := f.server.ExtractAutomixWindow(context.Background(), f.streamID, f.duration,
				0, f.totalSamples, rate, 0)
			if err != nil {
				t.Fatal(err)
			}
			if len(head.AUs()) != 2 || head.AUs()[0] != 30 || head.AUs()[1] != 31 {
				t.Fatalf("head AU counts = %v, want [30 31]", head.AUs())
			}

			for _, resume := range []int64{int64(rate), int64(rate / 20)} {
				r, err := f.server.PrepareAutomixRemainder(context.Background(), f.streamID, f.duration,
					resume, head, automixDefaultPrerollAUs)
				if err != nil {
					t.Fatalf("remainder for B sample %d: %v", resume, err)
				}
				physical := resume + automixEncoderTrim
				startAU := max(int64(0), physical/automixFramesPerAU-automixDefaultPrerollAUs)
				wantSeg, wantSkip := 0, int(startAU)
				if startAU >= 30 {
					wantSeg, wantSkip = 1, int(startAU-30)
				}
				if r.Segment() != wantSeg || r.SkipAU() != wantSkip ||
					r.TrimFrames() != int(physical-startAU*automixFramesPerAU) {
					t.Errorf("resume %d: remainder = segment %d skip %d trim %d, want %d/%d/%d",
						resume, r.Segment(), r.SkipAU(), r.TrimFrames(), wantSeg, wantSkip,
						physical-startAU*automixFramesPerAU)
				}
				if r.ResumeSample() != resume || r.TotalSamples() != head.TotalSamples() || r.Rate() != rate {
					t.Errorf("remainder bounds = %d/%d/%d, want %d/%d/%d", r.ResumeSample(),
						r.TotalSamples(), r.Rate(), resume, head.TotalSamples(), rate)
				}
				if int64(r.TrimFrames())+startAU*automixFramesPerAU != physical {
					t.Errorf("physical mapping for resume %d ends at %d, want %d", resume,
						int64(r.TrimFrames())+startAU*automixFramesPerAU, physical)
				}
			}
		})
	}
}

func TestAutomixRemainderHTTPSkipPhysicalMapping(t *testing.T) {
	for _, rate := range []int{44100, 48000} {
		t.Run(fmt.Sprint(rate), func(t *testing.T) {
			f := newAutomixWindowFixture(t, rate, []int{30, 31})
			head, err := f.server.ExtractAutomixWindow(context.Background(), f.streamID, f.duration,
				0, f.totalSamples, rate, 0)
			if err != nil {
				t.Fatal(err)
			}
			var resume int64 = 3072
			r, err := f.server.PrepareAutomixRemainder(context.Background(), f.streamID, f.duration,
				resume, head, automixDefaultPrerollAUs)
			if err != nil {
				t.Fatalf("prepare remainder: %v", err)
			}
			startAU := (resume+automixEncoderTrim)/automixFramesPerAU - automixDefaultPrerollAUs
			if startAU != 1 || r.SkipAU() != 1 || r.TrimFrames() != 4160 {
				t.Fatalf("remainder = AU %d skip %d trim %d, want 1/1/4160", startAU, r.SkipAU(), r.TrimFrames())
			}
			body := f.get(t, r.URI())
			wantBody := f.fullADTS[f.fullFrames[startAU].start:]
			if !bytes.Equal(body, wantBody) {
				t.Fatal("HTTP remainder is not the exact ADTS suffix from the prepared AU")
			}
			if frames, err := parseAutomixADTS(body, rate); err != nil || int64(len(frames)) != int64(61)-startAU {
				t.Fatalf("served %d AUs, want %d (err %v)", len(frames), 61-startAU, err)
			}
			servedPCM := automixFixtureDecode(t, body, rate)
			wantPCM := f.decoded[int(startAU*automixFramesPerAU)*4:]
			if len(servedPCM) != len(wantPCM) {
				t.Fatalf("decoded remainder = %d bytes, want %d", len(servedPCM), len(wantPCM))
			}
			trim := r.TrimFrames() * 4
			if !bytes.Equal(servedPCM[trim:trim+4096], wantPCM[trim:trim+4096]) {
				t.Fatal("decoded remainder at the explicit trim does not match physical B source samples")
			}
			first := startAU*automixFramesPerAU + int64(r.TrimFrames())
			if first != resume+automixEncoderTrim {
				t.Fatalf("first physical B sample = %d, want %d", first, resume+automixEncoderTrim)
			}

			if plain := f.get(t, f.url); !bytes.Equal(plain, f.fullADTS) {
				t.Fatal("ordinary route changed after preparing a remainder")
			}
			forged := f.url + "?automix_au=1&automix_trim=4160"
			if got := f.get(t, forged); !bytes.Equal(got, f.fullADTS) {
				t.Fatal("forged query skipped AUs on the ordinary route")
			}
			resp, err := http.Get(f.url + "?automix_r=not-a-prepared-coordinate") //nolint:gosec // loopback fixture
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusBadRequest {
				t.Errorf("unknown nonce status = %d, want 400", resp.StatusCode)
			}
		})
	}
}

func TestAutomixRemainderBoundsAndCancellation(t *testing.T) {
	f := newAutomixWindowFixture(t, 44100, []int{430, 430, 430, 430})
	head, err := f.server.ExtractAutomixWindow(context.Background(), f.streamID, f.duration,
		0, int64(automixWindowSeconds*f.rate), f.rate, 0)
	if err != nil {
		t.Fatal(err)
	}
	var hitsBefore [4]int32
	for i := range hitsBefore {
		hitsBefore[i] = f.hits[i].Load()
	}
	if _, err := f.server.PrepareAutomixRemainder(context.Background(), f.streamID, f.duration,
		f.totalSamples-1000, head, automixDefaultPrerollAUs); err == nil {
		t.Fatal("accepted a resume outside the extracted head AUs")
	}
	if _, err := f.server.PrepareAutomixRemainder(context.Background(), f.streamID, f.duration,
		0, head, automixMaxPrerollAUs+1); err == nil {
		t.Fatal("accepted an unbounded preroll")
	}
	badHead := head
	if _, err := f.server.PrepareAutomixRemainder(context.Background(), f.streamID,
		f.duration+time.Second, 0, badHead, 0); err == nil {
		t.Fatal("accepted a head whose total does not match the catalog")
	}

	for i, before := range hitsBefore {
		if got := f.hits[i].Load(); got != before {
			t.Errorf("preparing remainders fetched segment %d %d more times", i, got-before)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := f.server.ExtractAutomixWindow(ctx, f.streamID, f.duration,
		0, int64(automixWindowSeconds*f.rate), f.rate, 0); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled extraction error = %v, want context.Canceled", err)
	}
}

func TestAutomixRemainderGrantsAreBounded(t *testing.T) {
	f := newAutomixWindowFixture(t, 44100, []int{30, 31})
	head, err := f.server.ExtractAutomixWindow(context.Background(), f.streamID, f.duration,
		0, f.totalSamples, f.rate, 0)
	if err != nil {
		t.Fatal(err)
	}
	var first, oldest Remainder
	for i := range automixMaxRemainders + 1 {
		oldest, err = f.server.PrepareAutomixRemainder(context.Background(), f.streamID, f.duration,
			int64(100+i), head, 0)
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			first = oldest
		}
	}
	resp, err := http.Get(first.URI()) //nolint:gosec // loopback fixture
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("evicted remainder status = %d, want 400", resp.StatusCode)
	}
	f.server.RevokeAutomixRemainder(first)
}

func automixPartialTerminalFixture(t *testing.T) *automixWindowFixture {
	t.Helper()
	f := newAutomixWindowFixture(t, 44100, []int{30, 57})
	const terminalEXTINF = 1.305030
	f.segments[1].duration = terminalEXTINF
	st := f.server.streams[f.streamID]
	st.segments[1].duration = terminalEXTINF
	var seconds float64
	for _, seg := range st.segments {
		seconds += seg.duration
	}
	f.duration = time.Duration(seconds * float64(time.Second))
	st.totalDur = f.duration
	return f
}

func automixPartialTerminalHead(t *testing.T, f *automixWindowFixture) Window {
	t.Helper()
	const headEnd = 18 * automixFramesPerAU
	head, err := f.server.ExtractAutomixWindow(context.Background(), f.streamID, f.duration,
		0, headEnd, f.rate, 0)
	if err != nil {
		t.Fatalf("head extraction before terminal segment: %v", err)
	}
	if got := head.Segments(); len(got) != 1 || got[0] != 0 {
		t.Fatalf("head segments = %v, want [0]", got)
	}
	return head
}

func TestAutomixPartialTerminalWindowMatchesPhysicalFrames(t *testing.T) {
	f := automixPartialTerminalFixture(t)
	if f.totalSamples != 86976 {
		t.Fatalf("fixture total samples = %d, want 86976", f.totalSamples)
	}
	tail, err := f.server.ExtractAutomixWindow(context.Background(), f.streamID, f.duration,
		0, f.totalSamples, f.rate, 0)
	if err != nil {
		t.Fatalf("full window with fractional terminal EXTINF: %v", err)
	}
	if tail.TotalSamples() != f.totalSamples {
		t.Errorf("window total samples = %d, want %d", tail.TotalSamples(), f.totalSamples)
	}
	if want := f.pcmRange(t, 0, f.totalSamples); !bytes.Equal(tail.PCM(), want) {
		t.Error("window PCM is not the full fixture decode minus the 2112-frame encoder trim")
	}
	if got, want := tail.AUs(), []int{30, 57}; !equalInts(got, want) {
		t.Errorf("window AUs = %v, want %v", got, want)
	}
}

func TestAutomixPartialTerminalRemainderRejectsShortFinalSegment(t *testing.T) {
	f := automixPartialTerminalFixture(t)
	head := automixPartialTerminalHead(t, f)
	frames, err := parseAutomixADTS(f.adts[1], f.rate)
	if err != nil {
		t.Fatal(err)
	}
	if len(frames) != 57 {
		t.Fatalf("terminal fixture has %d AUs, want 57", len(frames))
	}
	f.adts[1] = bytes.Clone(f.adts[1][:frames[len(frames)-1].start])
	r, err := f.server.PrepareAutomixRemainder(context.Background(), f.streamID, f.duration,
		0, head, automixDefaultPrerollAUs)
	if err == nil {
		t.Fatal("granted a remainder with a 56-AU terminal segment requiring 57 AUs")
	}
	if r.URI() != "" {
		t.Errorf("rejected remainder returned URI %q", r.URI())
	}
	resp, err := http.Get(f.url) //nolint:gosec // loopback fixture
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("ordinary route status after rejected remainder = %d, want 200", resp.StatusCode)
	}
}

func TestAutomixPartialTerminalRemainderVerifiesFinalFetch(t *testing.T) {
	f := automixPartialTerminalFixture(t)
	head := automixPartialTerminalHead(t, f)
	before := f.hits[1].Load()
	r, err := f.server.PrepareAutomixRemainder(context.Background(), f.streamID, f.duration,
		0, head, automixDefaultPrerollAUs)
	if err != nil {
		t.Fatalf("remainder with complete terminal segment: %v", err)
	}
	if r.URI() == "" {
		t.Fatal("accepted remainder has no URI")
	}
	if got := f.hits[1].Load(); got != before+1 {
		t.Errorf("terminal segment fetched %d times, want %d", got, before+1)
	}
	if got := f.get(t, f.url); !bytes.Equal(got, f.fullADTS) {
		t.Error("ordinary playback bytes changed after the bounded terminal check")
	}
}

func automixNearIntegralFixture(t *testing.T, groups []int, terminalEXTINF float64) *automixWindowFixture {
	t.Helper()
	f := newAutomixWindowFixture(t, 44100, groups)
	f.segments[len(f.segments)-1].duration = terminalEXTINF
	st := f.server.streams[f.streamID]
	st.segments[len(st.segments)-1].duration = terminalEXTINF
	var seconds float64
	for _, seg := range st.segments {
		seconds += seg.duration
	}
	f.duration = time.Duration(seconds * float64(time.Second))
	st.totalDur = f.duration
	return f
}

func TestAutomixTerminalProofNearIntegralRejectsExtraAU(t *testing.T) {
	f := automixNearIntegralFixture(t, []int{1300, 57}, 1.300340)
	head, err := f.server.ExtractAutomixWindow(t.Context(), f.streamID, f.duration, 0, 28*44100, 44100, automixDefaultPrerollAUs)
	if err != nil {
		t.Fatalf("28-second head extraction: %v", err)
	}
	if got := head.Segments(); len(got) != 1 || got[0] != 0 {
		t.Fatalf("head segments = %v, want [0]", got)
	}
	r, err := f.server.PrepareAutomixRemainder(t.Context(), f.streamID, f.duration, 0, head, automixDefaultPrerollAUs)
	if err == nil {
		t.Fatal("granted a remainder with a 57-AU terminal advertised as 56 AUs plus one sample")
	}
	if !strings.Contains(err.Error(), "excess AUs in segment") {
		t.Errorf("error = %q, want exact AU-count failure", err)
	}
	if r.URI() != "" {
		t.Errorf("rejected remainder returned URI %q", r.URI())
	}
	if got := f.hits[1].Load(); got != 1 {
		t.Errorf("terminal segment fetched %d times, want 1 before rejection", got)
	}
	if got := f.get(t, f.url); !bytes.Equal(got, f.fullADTS) {
		t.Error("ordinary playback bytes changed after rejecting the ambiguous terminal")
	}
}

func TestAutomixTerminalProofSixDecimalEXTINFRejectsExtraAU(t *testing.T) {
	f := automixNearIntegralFixture(t, []int{1300, 222}, 5.131610)
	head, err := f.server.ExtractAutomixWindow(t.Context(), f.streamID, f.duration, 0, 28*44100, 44100, automixDefaultPrerollAUs)
	if err != nil {
		t.Fatalf("28-second head extraction: %v", err)
	}
	r, err := f.server.PrepareAutomixRemainder(t.Context(), f.streamID, f.duration, 0, head, automixDefaultPrerollAUs)
	if err == nil || !strings.Contains(err.Error(), "excess AUs in segment") || r.URI() != "" {
		t.Fatalf("terminal extended slightly past 221 advertised AUs: want exact AU-count rejection, got %v", err)
	}
}

func TestAutomixTerminalProofNearIntegralAcceptsRoundedAU(t *testing.T) {
	f := automixNearIntegralFixture(t, []int{1300, 56}, 1.300340)
	head, err := f.server.ExtractAutomixWindow(t.Context(), f.streamID, f.duration, 0, 28*44100, 44100, automixDefaultPrerollAUs)
	if err != nil {
		t.Fatalf("28-second head extraction: %v", err)
	}
	r, err := f.server.PrepareAutomixRemainder(t.Context(), f.streamID, f.duration, 0, head, automixDefaultPrerollAUs)
	if err != nil {
		t.Fatalf("remainder with a rounded 56-AU terminal: %v", err)
	}
	if r.URI() == "" {
		t.Fatal("accepted remainder has no URI")
	}
	if got := f.hits[1].Load(); got != 1 {
		t.Errorf("terminal segment fetched %d times, want 1", got)
	}
	if got := f.get(t, r.URI()); !bytes.Equal(got, f.fullADTS) {
		t.Error("HTTP remainder does not contain all 56 terminal AUs")
	}
}

func TestAutomixTerminalProofPinsBFetchedTerminal(t *testing.T) {
	t.Run("stable", func(t *testing.T) {
		f := automixPartialTerminalFixture(t)
		head := automixPartialTerminalHead(t, f)
		r, err := f.server.PrepareAutomixRemainder(t.Context(), f.streamID, f.duration, 0, head, automixDefaultPrerollAUs)
		if err != nil {
			t.Fatalf("prepare remainder: %v", err)
		}
		if got := f.get(t, r.URI()); !bytes.Equal(got, f.fullADTS) {
			t.Fatal("stable B terminal is not served byte-for-byte")
		}
	})
	t.Run("changed after grant", func(t *testing.T) {
		f := automixPartialTerminalFixture(t)
		head := automixPartialTerminalHead(t, f)
		r, err := f.server.PrepareAutomixRemainder(t.Context(), f.streamID, f.duration, 0, head, automixDefaultPrerollAUs)
		if err != nil {
			t.Fatalf("prepare remainder: %v", err)
		}
		alt := newAutomixToneFixture(t, f.server, f.rate, []int{30, 57}, 880)
		f.adts[1] = alt.adts[1]
		resp := fixtureGET(t, t.Context(), r.URI())
		body, err := io.ReadAll(resp.Body)
		if !errors.Is(err, io.ErrUnexpectedEOF) || !bytes.Equal(body, f.adts[0]) {
			t.Fatalf("changed B terminal: %d bytes, err %v; want truncation after the pinned head", len(body), err)
		}
	})
}

func equalInts(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
