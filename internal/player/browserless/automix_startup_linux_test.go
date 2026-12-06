//go:build linux && cgo

package browserless

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/oglenyaboss/aux-player/internal/player/gst"
)

func TestAutomixQuietIntroClockedPlayback(t *testing.T) {
	const child = "AUX_TEST_AUTOMIX_HTTP"
	mode := os.Getenv(child)
	if mode == "" {
		for _, source := range []string{"default", "embedded"} {
			t.Run(source, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
				defer cancel()
				cmd := exec.CommandContext(ctx, "/proc/self/exe", "-test.run=^TestAutomixQuietIntroClockedPlayback$", "-test.v")
				cmd.Env = append(os.Environ(), child+"="+source, "AUX_NULL_AUDIO=1")
				if source == "embedded" {
					cmd.Env = append(cmd.Env, "GST_PLUGIN_FEATURE_RANK=souphttpsrc:0,curlhttpsrc:0,neonhttpsrc:0")
				}
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("clocked playback: %v\n%s", err, out)
				}
				t.Log(strings.TrimSpace(string(out)))
			})
		}
		return
	}
	const rate, quietAUs, totalAUs = 44100, 100, 152
	a := newAutomixWindowFixture(t, rate, []int{90, totalAUs - 90})
	pcm := automixFixturePCM((totalAUs-1)*1024, rate, 330)
	clear(pcm[:quietAUs*1024*4])
	wire := automixFixtureEncode(t, pcm, rate)
	frames, err := parseAutomixADTS(wire, rate)
	if err != nil || len(frames) != totalAUs {
		t.Fatalf("quiet fixture: %d AUs, %v", len(frames), err)
	}
	a.adts[0], a.adts[1] = wire[:frames[90].start], wire[frames[90].start:]
	p, err := gst.New()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Destroy()
	eos := make(chan struct{}, 1)
	fail := make(chan error, 1)
	p.OnError(func(err error) { fail <- err })
	p.OnEOS(func() { eos <- struct{}{} })
	g := fixtureGate(t, a, Remainder{}, p.AutoMixReadAhead, func(AutomixCommit) bool { return false })
	defer g.Disarm()
	type playback struct {
		embedded bool
		body     []byte
	}
	delivered := make(chan playback, 1)
	a.server.server.Handler.(*http.ServeMux).HandleFunc("GET /stream/{id}/{file}", func(w http.ResponseWriter, r *http.Request) {
		var body bytes.Buffer
		a.server.handleStream(&startupWriter{ResponseWriter: w, body: &body}, r)
		delivered <- playback{r.UserAgent() == "aux/2.0", body.Bytes()}
	})
	if !p.PlayAutoMixA(g.URI(), 41) {
		t.Fatal("could not open marked A")
	}
	want := time.Second * (totalAUs*1024 - automixEncoderTrim) / rate
	timeout := time.After(want + 2*time.Second)
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	var audible time.Duration
	reference := automixFixtureDecode(t, wire, rate)[automixEncoderTrim*4:]
	for {
		select {
		case err := <-fail:
			t.Fatal(err)
		case <-timeout:
			t.Fatalf("no EOS after quiet intro: sink position %s, startup prefix %d bytes", p.Position(), frames[88].start)
		case <-ticker.C:
			pos := p.Position()
			i := int(pos*time.Duration(rate)/time.Second) * 4
			if audible == 0 && i+4 <= len(reference) {
				v := int(binary.LittleEndian.Uint16(reference[i:]))
				if min(v, 1<<16-v) > 2048 {
					audible = pos
				}
			}
			continue
		case <-eos:
		}
		break
	}
	if audible == 0 {
		t.Fatal("sink clock never reached the audible tone before EOS")
	}
	got := awaitCommit(t, delivered)
	if !bytes.Equal(got.body, wire) || (mode == "embedded" && !got.embedded) {
		t.Fatalf("source embedded=%t, received %d bytes, want full %d", got.embedded, len(got.body), len(wire))
	}
	if pos := p.Position(); pos < want-time.Second/rate || pos > want+time.Second/rate {
		t.Fatalf("clocked A ended at %s, want %s", pos, want)
	}
	t.Logf("%s HTTP (embedded=%t): %d startup bytes, clock in tone at %s, %d AUs, sink EOS %s", mode, got.embedded, frames[88].start, audible, len(frames), p.Position())
}

func TestAutomixClockedHealthyBootstrapCommits(t *testing.T) {
	t.Setenv("AUX_NULL_AUDIO", "1")
	a := newAutomixWindowFixture(t, 44100, []int{90, 62})
	b := newAutomixFixtureOn(t, a.server, a.rate, []int{30, 31})
	r := fixtureRemainder(t, b, 3072)
	p, err := gst.New()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Destroy()
	eos := make(chan struct{}, 1)
	fail := make(chan error, 1)
	marks := make(chan gst.AutoMixBoundary, 2)
	p.OnError(func(err error) { fail <- err })
	p.OnEOS(func() { eos <- struct{}{} })
	p.OnAutoMixBoundary(func(e gst.AutoMixBoundary) { marks <- e })
	g := fixtureGate(t, a, Remainder{}, p.AutoMixReadAhead, func(c AutomixCommit) bool {
		b := c.Remainder
		return p.StageAutoMix(c.Generation, c.BridgeURI, gst.AutoMixTail{URI: b.URI(), Rate: b.Rate(), TrimFrames: int64(b.TrimFrames()), SourceFrame: b.ResumeSample()})
	})
	defer g.Disarm()
	const cut = 130
	if !g.Publish(cut, b.pcmRange(t, 0, 4096), r, "bootstrap") || !p.PlayAutoMixA(g.URI(), 41) {
		t.Fatal("could not open ready pair")
	}
	select {
	case err := <-fail:
		t.Fatal(err)
	case <-time.After(7 * time.Second):
		t.Fatal("healthy startup did not reach EOS")
	case <-eos:
	}
	if len(marks) != 2 {
		t.Fatalf("healthy startup delivered %d boundaries", len(marks))
	}
	w, tail := <-marks, <-marks
	if w.Generation != 41 || w.Role != gst.AutoMixBridge || w.SourceFrame != cut*1024-automixEncoderTrim || tail.Generation != 41 || tail.Role != gst.AutoMixB || tail.SourceFrame != 3072 {
		t.Fatalf("boundaries: %+v then %+v", w, tail)
	}
}

func TestAutomixEstablishedLowByteRun(t *testing.T) {
	const rate, first, until, total = 44100, 110, 340, 400
	a := newAutomixWindowFixture(t, rate, []int{90, 90, 90, 90, 40})
	pcm := automixFixturePCM((total-1)*1024, rate, 330)
	clear(pcm[first*1024*4 : until*1024*4])
	wire := automixFixtureEncode(t, pcm, rate)
	frames, err := parseAutomixADTS(wire, rate)
	if err != nil || len(frames) != total {
		t.Fatalf("tone/silence/tone: %d AUs, %v", len(frames), err)
	}
	for i := range a.adts {
		a.adts[i] = wire[frames[i*90].start:frames[min(total, (i+1)*90)-1].end]
	}
	t.Run("4096-byte reads", func(t *testing.T) {
		t.Setenv("AUX_NULL_AUDIO", "1")
		p, err := gst.New()
		if err != nil {
			t.Fatal(err)
		}
		eos := make(chan struct{}, 1)
		fail := make(chan error, 1)
		p.OnEOS(func() { eos <- struct{}{} })
		p.OnError(func(e error) { fail <- e })
		var lastClock atomic.Int64
		clock := func(gen uint64) (time.Duration, bool) {
			pos, live := p.AutoMixReadAhead(gen)
			lastClock.Store(int64(pos))
			return pos, live
		}
		g := fixtureGate(t, a, Remainder{}, clock, func(AutomixCommit) bool { return false })
		delivered := make(chan []byte, 1)
		relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, g.URI(), nil)
			if err != nil {
				t.Error(err)
				return
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Error(err)
				return
			}
			defer func() { _ = resp.Body.Close() }()
			w.Header().Set("Content-Type", "audio/aac")
			w.WriteHeader(resp.StatusCode)
			f := w.(http.Flusher)
			f.Flush()
			block := make([]byte, 4096)
			var body bytes.Buffer
			for {
				n, err := io.ReadFull(resp.Body, block)
				if n != 0 {
					if _, werr := w.Write(block[:n]); werr != nil {
						return
					}
					f.Flush()
					body.Write(block[:n])
				}
				if err != nil {
					delivered <- body.Bytes()
					return
				}
			}
		}))
		defer relay.Close()
		defer p.Destroy()
		defer g.Disarm()
		if !p.PlayAutoMixA(relay.URL+"/blocks.aac", 41) {
			t.Fatal("could not open block-reading relay")
		}
		want := time.Second * (total*1024 - automixEncoderTrim) / rate
		select {
		case err := <-fail:
			t.Fatal(err)
		case <-time.After(want + 3*time.Second):
			t.Fatalf("4096-byte reader stuck at %s", p.Position())
		case <-eos:
		}
		if pos := time.Duration(lastClock.Load()); pos < 500*time.Millisecond {
			t.Fatalf("reader already disarmed at bootstrap: clock %s", pos)
		}
		if pos := p.Position(); pos < want-time.Second/rate || pos > want+time.Second/rate || !bytes.Equal(awaitCommit(t, delivered), wire) {
			t.Fatalf("block reader did not deliver the full original A through EOS at %s: %s", want, pos)
		}
	})
	t.Run("paused in the quiet passage", func(t *testing.T) {
		b := newAutomixFixtureOn(t, a.server, rate, []int{61})
		r := fixtureRemainder(t, b, 3072)
		var paused, received atomic.Bool
		var pos atomic.Int64
		var polls atomic.Int32
		held := make(chan struct{})
		clock := func(uint64) (time.Duration, bool) {
			if received.Load() && polls.Add(1) == 4 {
				close(held)
			}
			return time.Duration(pos.Load()), true
		}
		g, err := a.server.ArmAutomix(a.streamID, 42, a.duration, Remainder{}, clock, func(AutomixCommit) bool { return true }, paused.Load)
		if err != nil {
			t.Fatal(err)
		}
		defer g.Release()
		resp := fixtureGET(t, t.Context(), g.URI())
		read := func(lo, hi int) {
			t.Helper()
			want := wire[frames[lo].start:frames[hi].start]
			got := make([]byte, len(want))
			if _, err := io.ReadFull(resp.Body, got); err != nil || !bytes.Equal(got, want) {
				t.Fatalf("paused AUs [%d,%d): %v", lo, hi, err)
			}
		}
		const initialEnd = (2*rate + automixEncoderTrim) / 1024
		read(0, initialEnd)
		paused.Store(true)
		const pauseAt = 2500 * time.Millisecond
		pos.Store(int64(pauseAt))
		cut := (int((pauseAt+automixReadAhead)*rate/time.Second) + automixEncoderTrim) / 1024
		read(initialEnd, cut)
		received.Store(true)
		awaitCommit(t, held)
		if !g.Publish(int64(cut), make([]byte, 4), r, "paused") {
			t.Fatal("pause advanced the last safe frontier through the quiet passage")
		}
		assertCommitBody(t, resp, nil)
		if _, ok := g.Committed(); !ok {
			t.Fatal("lost the paused edge")
		}
	})
}

type startupWriter struct {
	http.ResponseWriter
	body *bytes.Buffer
}

func (w *startupWriter) Flush() { w.ResponseWriter.(http.Flusher).Flush() }
func (w *startupWriter) Write(b []byte) (int, error) {
	n, err := w.ResponseWriter.Write(b)
	_, _ = w.body.Write(b[:n])
	return n, err
}
