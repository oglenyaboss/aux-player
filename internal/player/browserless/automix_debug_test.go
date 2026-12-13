//go:build linux && cgo

package browserless

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/oglenyaboss/aux-player/internal/automix"
)

type syncDebugBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncDebugBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncDebugBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type blockingDebugWriter struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
	mu      sync.Mutex
	buf     bytes.Buffer
}

func (w *blockingDebugWriter) Write(p []byte) (int, error) {
	w.once.Do(func() { close(w.entered) })
	<-w.release
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func (w *blockingDebugWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

func attachAutomixDebug(f *mixFixture, w io.Writer) *automixDebug {
	d := newAutomixDebug(w)
	f.p.debug = d
	f.p.streamer.debug = d
	return d
}

func waitDebug(t *testing.T, buf *syncDebugBuffer, want string) string {
	t.Helper()
	deadline := time.Now().Add(commitTestTimeout)
	for time.Now().Before(deadline) {
		for line := range strings.SplitSeq(strings.TrimSpace(buf.String()), "\n") {
			if strings.Contains(line, want) {
				return line
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("no debug line containing %q:\n%s", want, buf.String())
	return ""
}

func debugField(t *testing.T, line, name string) string {
	t.Helper()
	for field := range strings.FieldsSeq(line) {
		if value, ok := strings.CutPrefix(field, name+"="); ok {
			return value
		}
	}
	t.Fatalf("debug line %q has no %s", line, name)
	return ""
}

func assertStableDebugLines(t *testing.T, buf *syncDebugBuffer) []string {
	t.Helper()
	raw := strings.TrimSpace(buf.String())
	if raw == "" {
		t.Fatal("no debug lines")
	}
	var lines []string
	for line := range strings.SplitSeq(raw, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 4 {
			t.Fatalf("short debug line: %q", line)
		}
		if _, err := time.Parse("2006-01-02 15:04:05.000", fields[0]+" "+fields[1]); err != nil {
			t.Fatalf("debug line without timestamp: %q", line)
		}
		if fields[2] != "[automix]" || !strings.HasPrefix(fields[3], "gen=") {
			t.Fatalf("unstable debug prefix: %q", line)
		}
		for _, forbidden := range []string{"catalog=", "track=", "id=", "uri=", "url=", "path=", "token=", "err=", "stderr=", "http://", "/tmp/", "SECRET"} {
			if strings.Contains(line, forbidden) {
				t.Fatalf("unsafe debug line %q contains %q", line, forbidden)
			}
		}
		lines = append(lines, line)
	}
	return lines
}

func TestAutomixDebugDisabled(t *testing.T) {
	if d := newAutomixDebug(nil); d != nil {
		t.Fatal("disabled debug allocated a queue")
	}
	var d *automixDebug
	d.emitf(1, "event", "stage=%s", "render")
	d.emitFinish(1, finishStage, "clean_segue")
	d.close()
}

func TestAutomixDebugQueueIsNonBlocking(t *testing.T) {
	w := &blockingDebugWriter{entered: make(chan struct{}), release: make(chan struct{})}
	release := sync.OnceFunc(func() { close(w.release) })
	t.Cleanup(release)
	d := newAutomixDebug(w)
	d.emitf(1, "fill", "n=%d", -1)
	awaitCommit(t, w.entered)

	for i := range automixDebugQueue + 16 {
		start := time.Now()
		d.emitf(uint64(i+1), "fill", "n=%d", i)
		if time.Since(start) > time.Second {
			t.Fatal("a saturated debug queue blocked its producer")
		}
	}
	if got := d.dropped.Load(); got == 0 {
		t.Fatal("saturated queue did not count dropped events")
	}
	release()
	deadline := time.Now().Add(commitTestTimeout)
	for len(d.events) > 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	d.close()
	out := w.String()
	if !strings.Contains(out, "event=fill n=0") || !strings.Contains(out, "event=close") {
		t.Fatalf("writer did not flush queued events: %s", out)
	}
	if lines := len(strings.Split(strings.TrimSpace(out), "\n")); lines > automixDebugQueue+2 {
		t.Fatalf("unbounded queue: %d lines", lines)
	}
}

func TestAutomixDebugPipelinePresentation(t *testing.T) {
	f := newNullMixFixture(t, 44100)
	buf := &syncDebugBuffer{}
	attachAutomixDebug(f, buf)
	f.play(t, true)
	awaitCommit(t, f.requests)
	f.waitGET(t, "prefix", f.a.streamID)
	f.waitGET(t, "bridge", "")
	f.waitGET(t, "remainder", f.b.streamID)
	for range 2 {
		awaitCommit(t, f.sink.marks)
	}
	f.waitTrack(t, "B")
	watched := waitDebug(t, buf, "event=watch ")
	waitDebug(t, buf, "event=present phase=b")

	events := map[string]string{}
	for _, event := range []string{"probe", "render_start", "render_done", "publish", "commit", "present", "watch"} {
		events[event] = waitDebug(t, buf, "event="+event+" ")
	}
	for _, pair := range [][2]string{
		{"render_start", "gen="},
		{"render_done", "recipe=echo_out_djm"},
		{"publish", "result=accepted"},
		{"commit", "reason=stage"},
		{"watch", "committed=true"},
	} {
		if events[pair[0]] == "" || !strings.Contains(events[pair[0]], pair[1]) {
			t.Fatalf("%s: %s", pair[0], events[pair[0]])
		}
	}
	waitDebug(t, buf, "event=dispatch phase=a")
	for _, phase := range []string{"bridge", "b"} {
		if !strings.Contains(buf.String(), "event=present phase="+phase) {
			t.Fatalf("missing %s presentation: %s", phase, buf.String())
		}
	}
	gen := debugField(t, events["commit"], "gen")
	for _, event := range []string{"render_start", "render_done", "publish", "watch"} {
		if got := debugField(t, events[event], "gen"); got != gen {
			t.Fatalf("%s gen=%s, want %s", event, got, gen)
		}
	}
	if !strings.Contains(watched, "reason=stage") {
		t.Fatalf("watch lost its stage outcome: %s", watched)
	}
	assertStableDebugLines(t, buf)
}

func TestAutomixDebugFallbackCorrelation(t *testing.T) {
	t.Run("render error", func(t *testing.T) {
		f := newNullMixFixture(t, 44100)
		buf := &syncDebugBuffer{}
		attachAutomixDebug(f, buf)
		sentinel := "SENTINEL_SECRET artist-title /tmp/private.flac i.123456"
		f.render = func(context.Context, automix.Req) (automix.TransitionResult, error) {
			return automix.TransitionResult{}, errors.New(sentinel)
		}
		f.play(t, true)
		awaitCommit(t, f.requests)
		failure := waitDebug(t, buf, "event=render_fail ")
		cancel := waitDebug(t, buf, "event=cancel ")
		watched := waitDebug(t, buf, "event=watch ")
		f.waitGET(t, "prefix", f.a.streamID)
		f.waitTrack(t, "B")
		if !strings.Contains(failure, "stage=render class=error") {
			t.Fatalf("unsafe or missing failure class: %s", failure)
		}
		if !strings.Contains(cancel, "reason=disarmed") || !strings.Contains(watched, "committed=false reason=disarmed") {
			t.Fatalf("render failure did not correlate with cancellation: %s / %s", cancel, watched)
		}
		if gen := debugField(t, failure, "gen"); gen != debugField(t, watched, "gen") {
			t.Fatal("failure and cancellation generations differ")
		}
		assertStableDebugLines(t, buf)
	})

	t.Run("probe error", func(t *testing.T) {
		f := newMixFixture(t, 44100)
		buf := &syncDebugBuffer{}
		attachAutomixDebug(f, buf)
		f.probe = func(context.Context) automix.Availability {
			return automix.Availability{Reason: "worker interpreter failed probe: SENTINEL_SECRET /tmp/private-worker"}
		}
		f.p.SetAutoMixEnabled(true)
		probe := waitDebug(t, buf, "event=probe ")
		if !strings.Contains(probe, "ready=unavailable class=interpreter") {
			t.Fatalf("missing categorized probe: %s", probe)
		}
		assertStableDebugLines(t, buf)
	})

	t.Run("stage refused", func(t *testing.T) {
		f := newNullMixFixture(t, 44100)
		buf := &syncDebugBuffer{}
		attachAutomixDebug(f, buf)
		called := make(chan struct{})
		f.sink.stage = func(AutomixCommit) bool {
			close(called)
			return false
		}
		f.play(t, true)
		awaitCommit(t, called)
		published := waitDebug(t, buf, "event=publish ")
		fallback := waitDebug(t, buf, "event=fallback reason=sink_refused")
		watched := waitDebug(t, buf, "event=watch ")
		f.waitGET(t, "prefix", f.a.streamID)
		f.waitGET(t, "whole", f.b.streamID)
		f.waitTrack(t, "B")
		if !strings.Contains(published, "result=accepted") || !strings.Contains(watched, "committed=false reason=sink_refused") {
			t.Fatalf("publication and refusal did not correlate: %s / %s / %s", published, fallback, watched)
		}
		for _, line := range []string{published, fallback, watched} {
			if gen := debugField(t, line, "gen"); gen != debugField(t, fallback, "gen") {
				t.Fatalf("fallback generations differ: %s", line)
			}
		}
		assertStableDebugLines(t, buf)
	})
}

func TestAutomixRenderFailure(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{name: "classified peak_b", err: fmt.Errorf("automix: render failed: SENTINEL_SECRET boundary exceeds ceiling: %w", automix.ErrPeakB), want: "stage=render class=peak_b"},
		{name: "unknown secret", err: errors.New("SENTINEL_SECRET artist-title /tmp/private.flac i.123456"), want: "stage=render class=error"},
		{name: "canceled precedence", err: fmt.Errorf("SENTINEL_SECRET: %w: %w", context.Canceled, automix.ErrPeakB), want: "stage=render class=canceled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newNullMixFixture(t, 44100)
			buf := &syncDebugBuffer{}
			attachAutomixDebug(f, buf)
			f.render = func(context.Context, automix.Req) (automix.TransitionResult, error) {
				return automix.TransitionResult{}, tc.err
			}
			f.play(t, true)
			awaitCommit(t, f.requests)
			failure := waitDebug(t, buf, "event=render_fail ")
			waitDebug(t, buf, "event=watch ")
			f.waitGET(t, "prefix", f.a.streamID)
			f.waitTrack(t, "B")
			if !strings.Contains(failure, tc.want) {
				t.Fatalf("want %q in %s", tc.want, failure)
			}
			assertStableDebugLines(t, buf)
		})
	}
}

func TestRenderFailureClassPrecedence(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	peakErr := fmt.Errorf("SENTINEL_SECRET: %w", automix.ErrPeakB)
	for _, tc := range []struct {
		name string
		ctx  context.Context
		err  error
		want string
	}{
		{name: "ctx canceled over peak", ctx: ctx, err: peakErr, want: "canceled"},
		{name: "deadline over peak", ctx: context.Background(), err: fmt.Errorf("%w: %w", context.DeadlineExceeded, automix.ErrPeakA), want: "timeout"},
		{name: "peak limited", ctx: context.Background(), err: fmt.Errorf("%w", automix.ErrPeakLimited), want: "peak_limited"},
		{name: "infeasible", ctx: context.Background(), err: fmt.Errorf("%w", automix.ErrInfeasible), want: "infeasible"},
		{name: "worker error", ctx: context.Background(), err: fmt.Errorf("%w", automix.ErrWorkerError), want: "worker_error"},
		{name: "plain secret", ctx: context.Background(), err: errors.New("SENTINEL_SECRET peak_b"), want: "error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := renderFailureClass(tc.ctx, tc.err); got != tc.want {
				t.Fatalf("class=%q want %q", got, tc.want)
			}
		})
	}
}

func TestAutomixDebugGateReadDeadline(t *testing.T) {
	a := newAutomixWindowFixture(t, 44100, []int{48, 65})
	buf := &syncDebugBuffer{}
	d := newAutomixDebug(buf)
	a.server.debug = d
	g := fixtureGate(t, a, Remainder{}, runningClock, func(AutomixCommit) bool { return true })
	if _, _, ok := g.tryReserve(context.Background(), 0, 0, true, false); !ok {
		t.Fatal("read deadline did not fall back")
	}
	d.close()
	out := buf.String()
	if !strings.Contains(out, "event=fallback reason=read_deadline") {
		t.Fatalf("read deadline was not categorized: %s", out)
	}
	assertStableDebugLines(t, buf)
}
