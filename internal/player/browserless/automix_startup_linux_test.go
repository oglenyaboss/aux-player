//go:build linux && cgo

package browserless

import (
	"bytes"
	"context"
	"encoding/binary"
	"net/http"
	"os"
	"os/exec"
	"strings"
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
