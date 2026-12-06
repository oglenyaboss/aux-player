//go:build linux || darwin || windows

package browserless

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"sync/atomic"
	"testing"
	"time"
)

type automixWindowFixture struct {
	server       *StreamServer
	upstream     *httptest.Server
	hits         []atomic.Int32
	adts         [][]byte
	fullADTS     []byte
	fullFrames   []adtsFrame
	segments     []segmentRef
	rate         int
	streamID     string
	url          string
	decoded      []byte
	duration     time.Duration
	totalSamples int64
}

var automixFixtureSeq atomic.Int64

func parseAutomixADTS(data []byte, rate int) ([]adtsFrame, error) {
	return scanAutomixADTS(data, rate, 0)
}

func automixFixturePCM(frames, rate int, freq float64) []byte {
	out := make([]byte, frames*4)
	for i := range frames {
		v := int16(math.Sin(2*math.Pi*freq*float64(i)/float64(rate)) * 0.18 * 32767)
		binary.LittleEndian.PutUint16(out[i*4:], uint16(v))   //nolint:gosec // PCM bit pattern
		binary.LittleEndian.PutUint16(out[i*4+2:], uint16(v)) //nolint:gosec // PCM bit pattern
	}
	return out
}

func automixFixtureEncode(t *testing.T, pcm []byte, rate int) []byte {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg is required for the ADTS fixture")
	}
	cmd := exec.Command("ffmpeg", //nolint:gosec // fixed arguments and explicit fixture encoder
		"-hide_banner", "-loglevel", "error",
		"-f", "s16le", "-ar", fmt.Sprint(rate), "-ac", "2", "-i", "pipe:0",
		"-c:a", "aac", "-profile:a", "aac_low", "-aac_pns", "0", "-b:a", "128k", "-f", "adts", "pipe:1")
	cmd.Stdin = bytes.NewReader(pcm)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("encode fixture ADTS: %v", err)
	}
	return out
}

func automixFixtureDecode(t *testing.T, adts []byte, rate int) []byte {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg is required to decode the fixture")
	}
	cmd := exec.CommandContext(context.Background(), "ffmpeg", //nolint:gosec // fixed arguments and explicit fixture decoder
		"-hide_banner", "-loglevel", "error",
		"-f", "aac", "-i", "pipe:0", "-acodec", "pcm_s16le",
		"-ar", fmt.Sprint(rate), "-ac", "2", "-f", "s16le", "pipe:1")
	cmd.Stdin = bytes.NewReader(adts)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("decode fixture ADTS: %v", err)
	}
	return out
}

func fixtureAACInit(t *testing.T, rate int) []byte {
	t.Helper()
	hz := "44100"
	if rate == 48000 {
		hz = "48000"
	}
	cmd := exec.CommandContext(t.Context(), "ffmpeg", "-hide_banner", "-loglevel", "error", "-f", "s16le", "-ar", hz,
		"-ac", "2", "-i", "pipe:0", "-c:a", "aac", "-movflags", "empty_moov+frag_keyframe", "-f", "mp4", "pipe:1")
	cmd.Stdin = bytes.NewReader(make([]byte, 4096))
	init, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	return init
}

func newAutomixWindowFixture(t *testing.T, rate int, groups []int) *automixWindowFixture {
	t.Helper()
	return newAutomixFixtureOn(t, nil, rate, groups)
}

func newAutomixFixtureOn(t *testing.T, server *StreamServer, rate int, groups []int) *automixWindowFixture {
	t.Helper()
	return newAutomixToneFixture(t, server, rate, groups, 330)
}

func newAutomixToneFixture(t *testing.T, server *StreamServer, rate int, groups []int, frequency float64) *automixWindowFixture {
	t.Helper()
	if rate != 44100 && rate != 48000 {
		t.Fatalf("unsupported fixture rate %d", rate)
	}
	var totalAUs int
	for _, n := range groups {
		if n <= 0 {
			t.Fatalf("invalid fixture group %d", n)
		}
		totalAUs += n
	}
	// The encoder contributes its own priming AU, so this input produces
	// exactly totalAUs ADTS frames at both fixture rates.
	pcm := automixFixturePCM((totalAUs-1)*automixFramesPerAU, rate, frequency)
	adts := automixFixtureEncode(t, pcm, rate)
	frames, err := parseAutomixADTS(adts, rate)
	if err != nil {
		t.Fatalf("parse fixture ADTS: %v", err)
	}
	if len(frames) != totalAUs {
		t.Fatalf("fixture ADTS has %d AUs, want %d", len(frames), totalAUs)
	}

	f := &automixWindowFixture{
		adts:       make([][]byte, len(groups)),
		hits:       make([]atomic.Int32, len(groups)),
		fullADTS:   adts,
		fullFrames: frames,
		rate:       rate,
	}
	pos := 0
	for i, n := range groups {
		start := frames[pos].start
		end := frames[pos+n-1].end
		f.adts[i] = bytes.Clone(adts[start:end])
		dur := float64(n*automixFramesPerAU) / float64(rate)
		f.segments = append(f.segments, segmentRef{uri: fmt.Sprintf("seg%d.aac", i), duration: dur})
		pos += n
	}
	f.upstream = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for i := range f.adts {
			if r.URL.Path == fmt.Sprintf("/seg%d.aac", i) {
				f.hits[i].Add(1)
				_, _ = w.Write(f.adts[i])
				return
			}
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(f.upstream.Close)

	if server == nil {
		server, err = NewStreamServer(nil, nil)
		if err != nil {
			t.Fatalf("NewStreamServer: %v", err)
		}
		t.Cleanup(func() { _ = server.Close() })
		server.decrypt = func(segData []byte, _ *trackStream) ([]byte, error) { return segData, nil }
	}

	var totalSeconds float64
	for _, seg := range f.segments {
		totalSeconds += seg.duration
	}
	f.duration = time.Duration(totalSeconds * float64(time.Second))
	f.streamID = fmt.Sprintf("window-%d-%d", rate, automixFixtureSeq.Add(1))
	st := &trackStream{
		trackID:   f.streamID,
		baseURI:   f.upstream.URL + "/",
		segments:  append([]segmentRef(nil), f.segments...),
		totalDur:  f.duration,
		createdAt: time.Now(),
	}
	st.setAudioConfig(fixtureAACInit(t, rate), true)
	server.mu.Lock()
	server.streams[f.streamID] = st
	server.mu.Unlock()
	f.server = server
	f.url = fmt.Sprintf("http://127.0.0.1:%d/stream/%s/%s.aac", server.port, f.streamID, server.authToken)
	f.decoded = automixFixtureDecode(t, adts, rate)
	if want := totalAUs * automixFramesPerAU * 4; len(f.decoded) != want {
		t.Fatalf("fixture decoded %d bytes, want %d", len(f.decoded), want)
	}
	f.totalSamples = int64(totalAUs*automixFramesPerAU - automixEncoderTrim)
	return f
}

func (f *automixWindowFixture) pcmRange(t *testing.T, from, to int64) []byte {
	t.Helper()
	begin := (from + automixEncoderTrim) * 4
	end := (to + automixEncoderTrim) * 4
	if begin < 0 || end > int64(len(f.decoded)) || end <= begin {
		t.Fatalf("decoded range [%d,%d) outside fixture of %d bytes", begin, end, len(f.decoded))
	}
	return f.decoded[begin:end]
}

func (f *automixWindowFixture) get(t *testing.T, uri string) []byte {
	t.Helper()
	resp, err := http.Get(uri) //nolint:gosec // loopback fixture URL
	if err != nil {
		t.Fatalf("GET fixture: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read fixture response: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET fixture status = %d, want 200", resp.StatusCode)
	}
	return body
}
