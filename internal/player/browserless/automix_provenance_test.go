//go:build linux || darwin || windows

package browserless

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/oglenyaboss/aux-player/internal/player/browserless/mp4"
)

const fdkImplicitHEInitAndSixAUs = `H4sIAAAAAAAC/2NgYFBIK6ksyCzOz2VgYGIA0UBsBsRGuQUmhkCxXbn5+WUMDAw5uWUZKQzIgDGiA0KDEZI4AypA4zsw4AVM
QA17SooSs4HsmJJssJ3MeEwHizGSbC9jRG5KZiKQoZCbgt1foUfAPN2MlJwimFRxfmkestJgID/FIzEvJScVpIaROTczLw3I
ECjORTFUJQUiLpNSlJqG5Dye0qIcBSj7eHFJUg6Qri4uKU5BUpMNjIhEDC8xMQiAqDUuYJ5xanFKMYjB3NDQoARUxgKkRRxE
wXpy+0GYFSjCJCTABqQYgWHMIJJUUlTCgKQA7OySkmIkZwP5xclIfBEgvwotlIFqkvOR+Bq5ZakVoHAtKQLTMGejx05SaUoJ
yFtRuaklMO8pIoc1MH6KEgsKcpA16WbmFIMcrbqyJB9kqWxKIlgz2HCfxLI0M2M9QzM9QwOD/x8DGpQOlSgqujKIBDC6fYh9
xmjDgZwECgp4/ziJbBlRYA84VB6VKHqeabD////xh9Kypad83hmz7P/yPMv/37z7+x+rhvz/sf/4dekZXSezE9x2sXiuaxTK
bnDp/FE/c4I7g+LxLy06gYov9CUmvL5r0fdCrLBiudD5gjtTvYSYBJWOtHBscGJRcGI78aB0LW9uqteCm9fcpvtcz9nquybE
S99+x5u8u+cvPVmfsTHY9oHKxd9z2r7PzS++atlzOXXzxfU3Zm11Wyt16I9JeG9N+Ufl6qc2gs9KBCetel027VfvrVtsP519
XYRfm1+/8Nk873b1m12nfXqaHljxNS94KTrp2oHeEo7JsUwq1xk685kuCKxASWr3FBS98YEDsMRS4f//twOT0yWvQGY566nH
t885t+PKoiDTyzxydmo8yV+/Tmi8E7/smf7B2OOqk7uTrvw9f68s/33putZG92cWwu/f8/n3N/bvX8D/RzZggtwxziP8netm
JHz8aJAsv73jRZyn9kmVwNBQYBp01X8BcZig9y9w4hVgyG8WWDrIwANYYpHwPz9JYOe/U7pMHA5NKf/j5/b/3XHhkLcrw2Ku
Y+lvvpyUiM7/uVj6+/tjTAoBnXcmC3Cu1Ziqz7eBsYCZwU5xj7jLxtPSe86cQIoP5tqMVt2hCvSRguWzw9Zvp5iduhgOpdbn
n/v//dGVRYFLFpiaLHPIn1W2kHuXt6Vnk5NT5QoPDz+WZSxrFXxEPdhZLgZoKzAwb2Ooca6Qa2hRTYUXSiwsDGy/FnJFDUkQ
B8tDkNTy61QuKLUk/66bYf/5cQTHlgVcFSGsh3ZGTFOd9MS8cfPmq3VLCxKZFVlZpzBmaKiVlq/gbJBg/Mj7IIpJdOpUpLQi
/bpFM3PIggoAYrsaWWEJAAA=`

func TestAutomixImplicitHERequiresNativeDecode(t *testing.T) {
	const initSize, adtsSize = 730, 1671
	b := newAutomixWindowFixture(t, 44100, []int{6})
	r, err := gzip.NewReader(base64.NewDecoder(base64.StdEncoding, strings.NewReader(fdkImplicitHEInitAndSixAUs)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	fixture, err := io.ReadAll(io.LimitReader(r, initSize+adtsSize+1))
	if err != nil || len(fixture) != initSize+adtsSize {
		t.Fatalf("implicit HE fixture: %d bytes, %v", len(fixture), err)
	}
	init, adts := fixture[:initSize], fixture[initSize:]
	st := b.server.streams[b.streamID]
	st.setAudioConfig(init, true)
	b.adts[0] = adts
	if !mp4.MatchesNativeAACLC(init, st.audioCfg) {
		t.Fatal("the genuine 1210 ASC should describe a stereo LC core")
	}
	if _, err := scanAutomixADTS(adts, b.rate, 6); err != nil {
		t.Fatalf("ADTS disagrees with LC core: %v", err)
	}
	cmd := exec.CommandContext(t.Context(), "ffmpeg", "-v", "error", "-f", "aac", "-i", "pipe:0", "-c:a", "pcm_s16le", "-f", "wav", "pipe:1")
	cmd.Stdin = bytes.NewReader(adts)
	wav, err := cmd.Output()
	if err != nil || len(wav) < 44 || binary.LittleEndian.Uint32(wav[24:]) != 88200 || binary.LittleEndian.Uint16(wav[22:]) != 2 {
		t.Fatalf("fixture does not natively decode as 88.2 kHz stereo: %v", err)
	}
	if rate, err := b.server.AutomixRate(t.Context(), b.streamID); err == nil {
		t.Errorf("qualified implicit HE at core rate %d", rate)
	}
	if h, err := b.server.ExtractAutomixWindow(t.Context(), b.streamID, b.duration, 0, b.totalSamples, b.rate, 0); err == nil {
		t.Errorf("decoded a false LC window of %d frames", h.Frames())
	}
	assertCommitBody(t, fixtureGET(t, t.Context(), b.url), adts)
	t.Run("native format is not a byte count", func(t *testing.T) {
		if _, err := decodeAutomixADTS(t.Context(), [][]byte{b.fullADTS}, 48000, 6); err == nil {
			t.Fatal("six stereo 44.1 kHz AUs qualified as 48 kHz")
		}
		encoder := exec.CommandContext(t.Context(), "ffmpeg", "-v", "error", "-f", "s16le", "-ar", "44100", "-ac", "1",
			"-i", "pipe:0", "-c:a", "aac", "-f", "adts", "pipe:1")
		encoder.Stdin = bytes.NewReader(make([]byte, 11*1024*2))
		mono, err := encoder.Output()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := decodeAutomixADTS(t.Context(), [][]byte{mono}, 44100, 6); err == nil {
			t.Fatal("twelve mono AUs qualified as six stereo AUs")
		}
	})
}

func TestAutomixWarmPartialCannotGrantB(t *testing.T) {
	b := newAutomixWindowFixture(t, 44100, []int{30})
	wire := automixFixtureEncode(t, automixFixturePCM(30*1024, b.rate, 550), b.rate)
	frames, err := parseAutomixADTS(wire, b.rate)
	if err != nil || len(frames) != 31 {
		t.Fatalf("whole entity: %d AUs, %v", len(frames), err)
	}
	partial := wire[frames[1].start:]
	var exact atomic.Bool
	var partialStatus atomic.Int32
	partialStatus.Store(http.StatusPartialContent)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") != "" {
			t.Error("unexpected range request")
		}
		if exact.Load() {
			_, _ = w.Write(b.fullADTS)
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", frames[1].start, len(wire)-1, len(wire)))
		w.WriteHeader(int(partialStatus.Load()))
		_, _ = w.Write(partial)
	}))
	defer up.Close()
	b.server.streams[b.streamID].baseURI = up.URL + "/"
	for _, cache := range []string{"cold", "warm"} {
		if cache == "warm" {
			assertCommitBody(t, fixtureGET(t, t.Context(), b.url), partial)
		}
		if _, err := b.server.ExtractAutomixWindow(t.Context(), b.streamID, b.duration, 0, b.totalSamples, b.rate, 0); !errors.Is(err, errAutomixSegmentBound) {
			t.Errorf("%s: unrequested partial B qualified or failed after download: %v", cache, err)
		}
	}
	partialStatus.Store(http.StatusOK)
	if _, err := b.server.AutomixRate(t.Context(), b.streamID); !errors.Is(err, errAutomixSegmentBound) {
		t.Errorf("accepted a partial Content-Range on a 200: %v", err)
	}
	exact.Store(true)
	r := fixtureRemainder(t, b, 3072)
	assertCommitBody(t, fixtureGET(t, t.Context(), r.URI()), b.fullADTS[b.fullFrames[1].start:])
	assertCommitBody(t, fixtureGET(t, t.Context(), b.url), partial)
}

func fixtureSize(n int) uint32 {
	if n < 0 || n > math.MaxInt32 {
		panic("invalid fixture size")
	}
	return uint32(n)
}

func fixtureBox(tag string, payload []byte) []byte {
	box := binary.BigEndian.AppendUint32(nil, fixtureSize(8+len(payload)))
	box = append(box, tag...)
	return append(box, payload...)
}

func fixtureAACFragment(t *testing.T, data []byte, rate int) []byte {
	t.Helper()
	frames, err := parseAutomixADTS(data, rate)
	if err != nil {
		t.Fatal(err)
	}
	senc := make([]byte, 8+len(frames)*8)
	binary.BigEndian.PutUint32(senc[4:], fixtureSize(len(frames)))
	trun := binary.BigEndian.AppendUint32(nil, 0x200)
	trun = binary.BigEndian.AppendUint32(trun, fixtureSize(len(frames)))
	var mdat []byte
	for _, f := range frames {
		au := data[f.start+7 : f.end]
		trun = binary.BigEndian.AppendUint32(trun, fixtureSize(len(au)))
		mdat = append(mdat, au...)
	}
	traf := fixtureBox("traf", append(fixtureBox("trun", trun), fixtureBox("senc", senc)...))
	return append(fixtureBox("moof", traf), fixtureBox("mdat", mdat)...)
}

func TestAutomixMeasuredAMustMatchMarkedBytes(t *testing.T) {
	for _, mode := range []string{"warm ranged zero", "already writing", "changed later segment", "same representation"} {
		t.Run(mode, func(t *testing.T) {
			const cut, residual = 130, 511
			const from = cut*1024 - automixEncoderTrim
			groups := []int{152}
			idx, first := 0, 0
			if mode == "changed later segment" {
				groups, idx, first = []int{90, 62}, 1, 90
			}
			a := newAutomixWindowFixture(t, 44100, groups)
			b := newAutomixFixtureOn(t, a.server, a.rate, []int{61})
			r := fixtureRemainder(t, b, 3072)
			alt := automixFixtureEncode(t, automixFixturePCM(151*1024, a.rate, 880), a.rate)
			frames, err := parseAutomixADTS(alt, a.rate)
			if err != nil || len(frames) != 152 {
				t.Fatalf("alternate source: %d AUs, %v", len(frames), err)
			}
			alt = alt[frames[first].start:]
			old, newer := fixtureAACFragment(t, a.adts[idx], a.rate), fixtureAACFragment(t, alt, a.rate)
			n := max(len(old), len(newer)) + 8
			pad := func(p []byte) []byte { return append(p, fixtureBox("free", make([]byte, n-8-len(p)))...) }
			old, newer = pad(old), pad(newer)
			var switched atomic.Bool
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.Header.Get("Range") != fmt.Sprintf("bytes=100-%d", 99+n) {
					t.Error("lost the segment byte range")
				}
				w.Header().Set("Content-Range", fmt.Sprintf("bytes 100-%d/%d", 99+n, 100+n))
				w.WriteHeader(http.StatusPartialContent)
				if switched.Load() {
					_, _ = w.Write(newer)
				} else {
					_, _ = w.Write(old)
				}
			}))
			defer up.Close()
			st := a.server.streams[a.streamID]
			seg := &st.segments[idx]
			seg.uri, seg.offset, seg.length = up.URL, 100, int64(n)
			a.server.decrypt = func(data []byte, st *trackStream) ([]byte, error) {
				if len(data) < 8 || string(data[4:8]) != "moof" {
					return data, nil
				}
				return mp4.DecryptSegment(data, nil, st.audioCfg, func(_, _, p []byte, _ []mp4.Subsample) ([]byte, error) { return p, nil })
			}
			assertCommitBody(t, fixtureGET(t, t.Context(), a.url), a.fullADTS)
			switched.Store(mode != "same representation")
			tail, err := a.server.ExtractAutomixWindow(t.Context(), a.streamID, a.duration, from, a.totalSamples, a.rate, 4)
			if err != nil {
				t.Fatal(err)
			}
			pcm := tail.PCM()[:residual*4]
			played := a.pcmRange(t, from, from+residual)
			matches := bytes.Equal(pcm, played)
			if (mode == "same representation" && !matches) || (idx != 0 && matches) {
				t.Fatal("unexpected measured residual")
			}
			if !matches {
				reference := automixFixtureDecode(t, alt, a.rate)
				off := (cut - first) * 1024 * 4
				if !bytes.Equal(pcm, reference[off:off+residual*4]) {
					t.Fatal("tail is not the measured 880 Hz residual")
				}
			}
			if idx != 0 {
				switched.Store(false)
			}
			var stages atomic.Int32
			g := fixtureGate(t, a, Remainder{}, runningClock, func(AutomixCommit) bool { stages.Add(1); return true })
			if mode == "same representation" {
				other := newAutomixFixtureOn(t, a.server, a.rate, groups)
				foreign, err := a.server.ExtractAutomixWindow(t.Context(), other.streamID, other.duration, from, other.totalSamples, a.rate, 4)
				if err != nil {
					t.Fatal(err)
				}
				if g.Publish(cut, pcm, r, "foreign A", foreign) {
					t.Fatal("a byte-identical window belonging to another A bound the gate")
				}
			}
			var resp *http.Response
			if mode == "already writing" {
				writing := make(chan struct{})
				block, release := commitBarrier(t)
				defer release()
				interceptCommitWrite(a, g.URI(), func(start, _ int) {
					if start == a.fullFrames[automixChunkAUs].start {
						close(writing)
						<-block
					}
				})
				resp = fixtureGET(t, t.Context(), g.URI())
				awaitCommit(t, writing)
				if g.Publish(cut, pcm, r, "residual", tail) != matches {
					t.Fatal("late publication did not respect the already-dispatched A")
				}
				release()
			} else {
				if !g.Publish(cut, pcm, r, "residual", tail) {
					t.Fatal("did not publish before marked GET")
				}
				resp = fixtureGET(t, t.Context(), g.URI())
			}
			if !matches {
				assertCommitBody(t, resp, a.fullADTS)
				if _, committed := g.Committed(); committed || stages.Load() != 0 {
					t.Fatal("staged a bridge containing the wrong A residual")
				}
				return
			}
			assertCommitBody(t, resp, a.fullADTS[:a.fullFrames[cut].start])
			c, committed := g.Committed()
			if !committed || stages.Load() != 1 {
				t.Fatal("declined matching measured and played A")
			}
			assertCommitBody(t, fixtureGET(t, t.Context(), c.BridgeURI), automixWAV(played, a.rate))
		})
	}
}
