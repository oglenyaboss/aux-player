//go:build linux && cgo

package gst

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	prefixFrames  = 50 * 1024
	primingFrames = 2112
	tailTrim      = 4160
	resumeFrame   = 3072
)

func tone(rate, frames int, frequency float64) []byte {
	pcm := make([]byte, frames*4)
	for i := range frames {
		s := int(math.Sin(2*math.Pi*frequency*float64(i)/float64(rate)) * .18 * 32767)
		bits := uint16(s & 0xffff)
		binary.LittleEndian.PutUint16(pcm[4*i:], bits)
		binary.LittleEndian.PutUint16(pcm[4*i+2:], bits)
	}
	return pcm
}

func ffmpeg(t *testing.T, data []byte, cmd *exec.Cmd) []byte {
	t.Helper()
	cmd.Stdin = bytes.NewReader(data)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("ffmpeg: %v: %s", err, stderr.Bytes())
	}
	return out
}

type aacFixture struct {
	wire, reference []byte
	offsets         []int
}

func encodedTone(t *testing.T, rate, aus int, freq float64) aacFixture {
	t.Helper()
	encode := exec.CommandContext(t.Context(), "ffmpeg", "-nostdin", "-loglevel", "error", "-f", "s16le", "-ar", strconv.Itoa(rate), "-ac", "2", "-i", "pipe:0", "-c:a", "aac", "-profile:a", "aac_low", "-aac_pns", "0", "-b:a", "128k", "-f", "adts", "pipe:1") //nolint:gosec
	wire := ffmpeg(t, tone(rate, aus*1024, freq), encode)
	var offsets []int
	for i := 0; i < len(wire); {
		if len(wire)-i < 7 || wire[i] != 255 || wire[i+1]&0xf6 != 0xf0 {
			t.Fatal("bad fixture ADTS header")
		}
		offsets = append(offsets, i)
		n := int(wire[i+3]&3)<<11 | int(wire[i+4])<<3 | int(wire[i+5])>>5
		if n < 7 || i+n > len(wire) {
			t.Fatal("bad fixture AU length")
		}
		i += n
	}
	ref := ffmpeg(t, wire, exec.CommandContext(t.Context(), "ffmpeg", "-nostdin", "-loglevel", "error", "-f", "aac", "-i", "pipe:0", "-f", "s16le", "pipe:1"))
	if len(ref) != len(offsets)*1024*4 || len(offsets) != aus+1 {
		t.Fatal("bad full-decode reference")
	}
	return aacFixture{wire, ref, offsets}
}

func fixtureWAV(rate int, pcm []byte) []byte {
	var w bytes.Buffer
	w.WriteString("RIFF")
	u32 := func(v int) {
		if v < 0 || int64(v) > math.MaxUint32 {
			panic("invalid fixture WAV size")
		}
		w.Write(binary.LittleEndian.AppendUint32(nil, uint32(v)))
	}
	u32(36 + len(pcm))
	w.WriteString("WAVEfmt ")
	u32(16)
	w.Write([]byte{1, 0, 2, 0})
	u32(rate)
	u32(rate * 4)
	w.Write([]byte{4, 0, 16, 0})
	w.WriteString("data")
	u32(len(pcm))
	w.Write(pcm)
	return w.Bytes()
}

type sinkRun struct {
	*Player
	events, pcm string
	eos         chan struct{}
	errs        chan error
	starts      chan string
}

func newRun(t *testing.T) *sinkRun {
	t.Helper()
	t.Setenv("AUX_NULL_AUDIO", "1")
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Destroy)
	dir := t.TempDir()
	r := &sinkRun{p, filepath.Join(dir, "events"), filepath.Join(dir, "pcm"), make(chan struct{}, 8), make(chan error, 8), make(chan string, 8)}
	if !p.RecordTestHandoffs(r.events, r.pcm) {
		t.Fatal("clocked fakesink recorder unavailable")
	}
	p.OnError(func(e error) { r.errs <- e })
	p.OnEOS(func() { r.eos <- struct{}{} })
	p.OnStreamStart(func(u string) { r.starts <- u })
	return r
}

func (r *sinkRun) waitEOS(t *testing.T) {
	t.Helper()
	select {
	case <-r.eos:
	case e := <-r.errs:
		t.Fatal(e)
	case <-time.After(8 * time.Second):
		t.Fatal("clocked sink: no EOS")
	}
}

type handoff struct {
	format                    string
	rate, bpf, size           int
	pts, dur, start, base, at int64
}
type recording struct {
	start   int64
	buffers []handoff
	pcm     []byte
}

func (r *sinkRun) recordings(t *testing.T) []recording {
	t.Helper()
	rows, err := os.ReadFile(r.events)
	if err != nil {
		t.Fatal(err)
	}
	pcm, err := os.ReadFile(r.pcm)
	if err != nil {
		t.Fatal(err)
	}
	var streams []recording
	for row := range strings.SplitSeq(strings.TrimSpace(string(rows)), "\n") {
		if strings.HasPrefix(row, "post ") || strings.HasPrefix(row, "parser ") {
			continue
		}
		var kind string
		var id int
		var h handoff
		if _, err = fmt.Sscan(row, &kind, &id); err != nil || id < 1 {
			t.Fatalf("bad recorder row: %s", row)
		}
		for len(streams) < id {
			streams = append(streams, recording{})
		}
		s := &streams[id-1]
		if kind == "start" {
			_, err = fmt.Sscan(row, &kind, &id, &s.start)
		} else {
			_, err = fmt.Sscan(row, &kind, &id, &h.format, &h.rate, &h.bpf, &h.size, &h.pts, &h.dur, &h.start, &h.base, &h.at)
			if err == nil && h.size <= len(pcm) {
				s.buffers = append(s.buffers, h)
				s.pcm = append(s.pcm, pcm[:h.size]...)
				pcm = pcm[h.size:]
			} else {
				t.Fatalf("bad handoff: %s", row)
			}
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(pcm) != 0 {
		t.Fatal("unaccounted PCM")
	}
	return streams
}

func s16(b []byte) int16 {
	var s int16
	if _, err := binary.Decode(b, binary.LittleEndian, &s); err != nil {
		panic(err)
	}
	return s
}

func verifyExact(t *testing.T, rate int, streams []recording, refs ...[]byte) int64 {
	t.Helper()
	if len(streams) < len(refs) {
		t.Fatalf("got %d streams, want at least %d", len(streams), len(refs))
	}
	var total int64
	var previousRMS float64
	for i, ref := range refs {
		s := streams[i]
		if len(s.buffers) == 0 {
			t.Fatalf("phase %d: no handoffs", i)
		}
		if s.buffers[0].format != "F32LE" || s.buffers[0].bpf != 8 {
			t.Fatalf("phase %d format %s bpf %d, want F32LE/8", i, s.buffers[0].format, s.buffers[0].bpf)
		}
		frames := len(s.pcm) / s.buffers[0].bpf
		t.Logf("phase %d: %d frames, base %d", i, frames, s.buffers[0].base)
		if frames != len(ref)/4 {
			t.Fatalf("phase %d: %d frames, want %d", i, frames, len(ref)/4)
		}
		base := total * 1e9 / int64(rate)
		for _, h := range s.buffers {
			start := total * 1e9 / int64(rate)
			total += int64(h.size / h.bpf)
			end := total * 1e9 / int64(rate)
			if h.format != s.buffers[0].format || h.bpf != s.buffers[0].bpf || h.size%h.bpf != 0 || h.rate != rate || h.start != 0 || h.base != base || h.pts+h.base != start || h.pts+h.base+h.dur != end {
				t.Fatalf("bad clock endpoints: %+v, want [%d,%d) base=%d", h, start, end, base)
			}
		}
		h := s.buffers[0]
		var head, tail float64
		for j := range frames * 2 {
			var sample, tolerance float64
			switch h.format {
			case "S16LE":
				sample = float64(s16(s.pcm[2*j:]))
			case "F32LE":
				sample = float64(math.Float32frombits(binary.LittleEndian.Uint32(s.pcm[4*j:]))) * 32768
			default:
				t.Fatalf("unexpected PCM: %s", h.format)
			}
			if i != 1 {
				tolerance = 1.01
			}
			want := s16(ref[2*j:])
			if !(math.Abs(sample-float64(want)) <= tolerance && math.Abs(sample) < .95*32768) {
				t.Fatalf("phase %d sample %d = %.3f, want %d", i, j, sample, want)
			}
			if j < 2048 {
				head += sample * sample
			}
			if j >= frames*2-2048 {
				tail += sample * sample
			}
		}
		if i > 0 && math.Abs(10*math.Log10(head/previousRMS)) >= .5 {
			t.Fatalf("gain step %.3f dB", 10*math.Log10(head/previousRMS))
		}
		previousRMS = tail
	}
	return total * 1e9 / int64(rate)
}

type gatedAAC struct {
	release func()
	handler http.HandlerFunc
}

func gateAAC(data []byte, cut int) gatedAAC {
	release := make(chan struct{})
	open := sync.OnceFunc(func() { close(release) })
	return gatedAAC{open, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/aac")
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		_, _ = w.Write(data[:cut])
		w.(http.Flusher).Flush()
		select {
		case <-release:
			_, _ = w.Write(data[cut:])
		case <-r.Context().Done():
		}
	}}
}

func serve(t *testing.T, mux *http.ServeMux) string {
	t.Helper()
	s := httptest.NewServer(mux)
	t.Cleanup(s.Close)
	return s.URL
}
func body(mime string, data []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", mime)
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		_, _ = w.Write(data)
	}
}

func (r *sinkRun) parsers(t *testing.T, uri string) []string {
	t.Helper()
	data, err := os.ReadFile(r.events)
	if err != nil {
		t.Fatal(err)
	}
	prefix := fmt.Sprintf("parser %d ", recordingURI(uri))
	var names []string
	for line := range strings.SplitSeq(string(data), "\n") {
		if name, ok := strings.CutPrefix(line, prefix); ok {
			names = append(names, name)
		}
	}
	return names
}

func (r *sinkRun) posts(t *testing.T, gen uint64, role AutoMixRole) []int64 {
	t.Helper()
	data, err := os.ReadFile(r.events)
	if err != nil {
		t.Fatal(err)
	}
	prefix := fmt.Sprintf("post %d %d ", gen, role)
	var posts []int64
	for line := range strings.SplitSeq(string(data), "\n") {
		if at, ok := strings.CutPrefix(line, prefix); ok {
			n, err := strconv.ParseInt(at, 10, 64)
			if err != nil {
				t.Fatal(err)
			}
			posts = append(posts, n)
		}
	}
	return posts
}

func TestAutoMixExact(t *testing.T) {
	for _, rate := range []int{44100, 48000} {
		t.Run(strconv.Itoa(rate), func(t *testing.T) {
			a, b := encodedTone(t, rate, 60, 330), encodedTone(t, rate, 60, 770)
			wav := append(bytes.Clone(a.reference[prefixFrames*4:(prefixFrames+67)*4]), tone(rate, rate/4, 550)...)
			mux := http.NewServeMux()
			url := serve(t, mux)
			r := newRun(t)
			cold, ordinaryParsers := ordinaryPair(t, r, rate)
			gate := gateAAC(a.wire[:a.offsets[50]], a.offsets[40])
			defer gate.release()
			mux.HandleFunc("/a", gate.handler)
			fetchedB := make(chan struct{}, 1)
			var bGET atomic.Int64
			mux.HandleFunc("/b", func(w http.ResponseWriter, req *http.Request) {
				bGET.Store(time.Now().UnixMicro())
				select {
				case fetchedB <- struct{}{}:
				default:
				}
				body("audio/aac", b.wire[b.offsets[1]:])(w, req)
			})
			mux.HandleFunc("/w", body("audio/wav", fixtureWAV(rate, wav)))
			cRate := 44100 + 48000 - rate
			c := encodedTone(t, cRate, 30, 900)
			mux.HandleFunc("/c", body("audio/aac", c.wire))
			const gen = 17
			type mark struct {
				AutoMixBoundary
				at int64
			}
			marks := make(chan mark, 4)
			r.OnAutoMixBoundary(func(b AutoMixBoundary) { marks <- mark{b, time.Now().UnixMicro()} })
			if !r.AutoMixSupported() || !r.PlayAutoMixA(url+"/a", gen) {
				t.Fatal("real exact path unavailable")
			}
			waitClock(t, r, gen)
			r.SetNextURI(url + "/unstaged")
			tail := AutoMixTail{url + "/b", rate, tailTrim, resumeFrame}
			if !r.StageAutoMix(gen, url+"/w", tail) {
				t.Fatal("negotiated A refused the chain")
			}
			if r.StageAutoMix(gen, url+"/w", tail) {
				t.Fatal("staged twice")
			}
			r.SetNextURI("")
			r.SetNextURI(url + "/c")
			if rate == 44100 {
				lastA := r.holdRecordedStream(3, prefixFrames-primingFrames)
				gate.release()
				deadline := time.Now().Add(2 * time.Second)
				for !lastA.blocked() && time.Now().Before(deadline) {
					time.Sleep(5 * time.Millisecond)
				}
				if !lastA.blocked() {
					lastA.release()
					t.Fatal("last A buffer never entered the filter output gate")
				}
				select {
				case <-fetchedB:
					r.Pause()
				case <-time.After(time.Until(deadline)):
					lastA.release()
					t.Fatal("B was not fetched with A still in the filter")
				}
				lastA.release()
			}
			gate.release()
			if rate == 44100 {
				time.Sleep(100 * time.Millisecond)
				paused, live := r.AutoMixReadAhead(gen)
				select {
				case m := <-marks:
					t.Fatalf("boundary during pause: %+v", m)
				case <-time.After(1200 * time.Millisecond):
				}
				if pos, ok := r.AutoMixReadAhead(gen); !live || !ok || pos != paused {
					t.Fatalf("read-ahead clock advanced while paused: %v -> %v", paused, pos)
				}
				r.Play()
			}
			r.waitEOS(t)
			s := r.recordings(t)
			if len(s) != 6 {
				t.Fatalf("sink observed %d streams", len(s))
			}
			s = s[2:]
			t.Logf("B GET minus WAV filter STREAM_START: %d us", bGET.Load()-s[1].start)
			if rate == 44100 && (bGET.Load() == 0 || bGET.Load() >= s[1].start) {
				t.Fatal("B was not staged before the WAV filter STREAM_START")
			}
			end := verifyExact(t, rate, s, a.reference[primingFrames*4:prefixFrames*4], wav, b.reference[(1024+tailTrim)*4:])
			h := s[3].buffers[0]
			t.Logf("B end %d ns -> ordinary C (%d Hz) base %d ns", end, cRate, h.base)
			if h.rate != cRate || h.base != end || h.start != primingFrames*1e9/int64(cRate) || h.pts != h.start {
				t.Fatalf("ordinary C did not join at %d: %+v", end, h)
			}
			if len(marks) != 2 {
				t.Fatalf("got %d boundaries, want 2", len(marks))
			}
			for i, src := range []int64{prefixFrames - primingFrames, resumeFrame} {
				m := <-marks
				first := s[i+1].buffers[0]
				posts := r.posts(t, gen, m.Role)
				if len(posts) != 1 || posts[0] < first.at || posts[0] > m.at {
					t.Fatalf("phase %d native posts %v vs handoff %d and callback %d", i, posts, first.at, m.at)
				}
				t.Logf("role %d: sink post %d us after first handoff; source frame %d; running %d ns", m.Role, posts[0]-first.at, m.SourceFrame, m.RunningTime.Nanoseconds())
				if m.Generation != gen || m.Role != []AutoMixRole{AutoMixBridge, AutoMixB}[i] || m.SourceFrame != src || m.RunningTime != time.Duration(first.base) || m.at < first.at {
					t.Fatalf("boundary %+v vs first handoff %+v", m, first)
				}
			}
			if len(r.starts) != 1 || <-r.starts != url+"/c" {
				t.Fatal("expected only ordinary C callback")
			}
			for _, uri := range []string{url + "/a", url + "/b"} {
				if names := r.parsers(t, uri); !slices.Equal(names, []string{"auxaacparse"}) {
					t.Fatalf("marked input parsers: %v", names)
				}
			}
			if names := r.parsers(t, url+"/c"); !slices.Equal(names, ordinaryParsers) {
				t.Fatalf("ordinary C parsers %v, cold %v", names, ordinaryParsers)
			}
			restart, restartParsers := ordinaryPair(t, r, rate)
			if !slices.Equal(restartParsers, ordinaryParsers) {
				t.Fatalf("ordinary restart parsers %v, cold %v", restartParsers, ordinaryParsers)
			}
			if _, active := r.AutoMixReadAhead(gen); active {
				t.Error("ordinary restart retained exact generation")
			}
			for i, phase := range cold {
				if !bytes.Equal(phase.pcm, restart[i].pcm) || !slices.EqualFunc(phase.buffers, restart[i].buffers, func(a, b handoff) bool { a.at = 0; b.at = 0; return a == b }) {
					t.Fatalf("ordinary restart differs from cold: phase %d", i)
				}
			}
		})
	}
}

func waitClock(t *testing.T, r *sinkRun, gen uint64) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if pos, ok := r.AutoMixReadAhead(gen); ok && pos > 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("no clock for armed A")
}

func (a aacFixture) servePaced(w http.ResponseWriter, req *http.Request) {
	const batchAUs = 4
	w.Header().Set("Content-Type", "audio/aac")
	w.Header().Set("Content-Length", strconv.Itoa(len(a.wire)))
	for first := 0; first < len(a.offsets); first += batchAUs {
		if first > 0 {
			select {
			case <-req.Context().Done():
				return
			case <-time.After(4 * time.Millisecond):
			}
		}
		end := len(a.wire)
		if next := first + batchAUs; next < len(a.offsets) {
			end = a.offsets[next]
		}
		if _, err := w.Write(a.wire[a.offsets[first]:end]); err != nil {
			return
		}
		w.(http.Flusher).Flush()
	}
}

func ordinaryPair(t *testing.T, r *sinkRun, rate int) ([]recording, []string) {
	t.Helper()
	a, b := encodedTone(t, rate, 90, 330), encodedTone(t, rate, 90, 770)
	mux := http.NewServeMux()
	url := serve(t, mux)
	unit := a.wire[a.offsets[30]:a.offsets[31]]
	gate := gateAAC(bytes.Repeat(unit, len(a.offsets)), len(unit)*60)
	defer gate.release()
	mux.HandleFunc("/a", gate.handler)
	mux.HandleFunc("/b", b.servePaced)
	r.PlayURI(url + "/a")
	r.SetNextURI(url + "/b")
	time.Sleep(150 * time.Millisecond)
	gate.release()
	r.waitEOS(t)
	select {
	case u := <-r.starts:
		if u != url+"/b" {
			t.Fatal("wrong ordinary stream")
		}
	default:
		t.Fatal("missing ordinary B callback")
	}
	if len(r.starts) != 0 {
		t.Fatal("extra ordinary callback")
	}
	s := r.recordings(t)
	if len(s) < 2 {
		t.Fatal("missing ordinary B")
	}
	s = s[len(s)-2:]
	for i, v := range s {
		if len(v.buffers) == 0 {
			t.Fatal("missing ordinary handoff")
		}
		h := v.buffers[0]
		t.Logf("ordinary %d: frames=%d pts/start=%d/%d base=%d PCM sha256=%x", i, len(v.pcm)/h.bpf, h.pts, h.start, h.base, sha256.Sum256(v.pcm))
		metadata := sha256.New()
		for _, buf := range v.buffers {
			buf.at = 0
			_, _ = fmt.Fprintln(metadata, buf)
		}
		t.Logf("ordinary %d handoffs sha256=%x", i, metadata.Sum(nil))
		if h.start != primingFrames*1e9/int64(rate) || h.pts != h.start {
			t.Fatalf("ordinary trim changed: %+v", h)
		}
	}
	last := s[0].buffers[len(s[0].buffers)-1]
	next := s[1].buffers[0]
	if s[0].buffers[0].base != 0 || next.base != 91*1024*1e9/int64(rate)-primingFrames*1e9/int64(rate) {
		t.Fatalf("ordinary segment bases changed: %d / %d", s[0].buffers[0].base, next.base)
	}
	if gap := next.base - (last.base + last.pts + last.dur - last.start); gap < -1 || gap > 1 {
		t.Fatalf("ordinary gap = %d ns", gap)
	}
	verifyOrdinaryB(t, b, rate, s[1])
	return s, r.parsers(t, url+"/b")
}

func verifyOrdinaryB(t *testing.T, b aacFixture, rate int, s recording) {
	t.Helper()
	h := s.buffers[0]
	pcm, bpf := b.reference, 4
	switch h.format {
	case "S16LE":
	case "F32LE":
		pcm = ffmpeg(t, b.wire, exec.CommandContext(t.Context(), "ffmpeg", "-nostdin", "-loglevel", "error", "-f", "aac", "-i", "pipe:0", "-f", "f32le", "pipe:1"))
		bpf = 8
	default:
		t.Fatalf("unexpected ordinary B format: %s", h.format)
	}
	if h.bpf != bpf || len(pcm) != len(b.offsets)*1024*bpf {
		t.Fatal("ordinary B does not match the full stereo decode format")
	}
	first := int(h.start * int64(rate) / 1e9)
	want := pcm[first*bpf:]
	if !bytes.Equal(s.pcm, want) {
		t.Fatalf("ordinary B from frame %d: %d bytes sha256=%x, want %d bytes sha256=%x", first, len(s.pcm), sha256.Sum256(s.pcm), len(want), sha256.Sum256(want))
	}
}

func TestAutoMixOrdinaryBaseline(t *testing.T) {
	for _, rate := range []int{44100, 48000} {
		t.Run(strconv.Itoa(rate), func(t *testing.T) { ordinaryPair(t, newRun(t), rate) })
	}
}

func queueHandoffFile(t *testing.T, name string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, fixtureWAV(44100, make([]byte, 2*44100*4)), 0o600); err != nil {
		t.Fatal(err)
	}
	return "file://" + path
}

func TestQueueHandoffWithdrawMixedOrdinary(t *testing.T) {
	for _, exact := range []bool{false, true} {
		t.Run(map[bool]string{false: "nonexact", true: "exact"}[exact], func(t *testing.T) {
			t.Setenv("AUX_NULL_AUDIO", "1")
			p, err := New()
			if err != nil {
				t.Fatal(err)
			}
			defer p.Destroy()
			a := queueHandoffFile(t, "a.wav")
			b := queueHandoffFile(t, "b.wav")
			started, errs := make(chan string, 4), make(chan error, 1)
			eos := make(chan struct{}, 1)
			p.OnStreamStart(func(u string) { started <- u })
			p.OnError(func(e error) { errs <- e })
			p.OnEOS(func() { eos <- struct{}{} })
			p.mu.Lock()
			p.openLockedPaused(a, 1, true)
			p.mu.Unlock()
			if !exact {
				p.Stop()
				p.mu.Lock()
				p.openLockedPaused(a, 0, true)
				p.mu.Unlock()
			}
			p.SetNextURI(b)
			if !p.WithdrawNextURI(b) {
				t.Fatal("WithdrawNextURI(staged ordinary B) = false, want true")
			}
			p.Play()
			select {
			case u := <-started:
				t.Fatalf("withdrawn B started: %q", u)
			case <-eos:
			case e := <-errs:
				t.Fatalf("error before EOS: %v", e)
			case <-time.After(8 * time.Second):
				t.Fatal("no EOS after withdrawn B")
			}
		})
	}
}

func TestQueueHandoffTakenMixedOrdinary(t *testing.T) {
	t.Setenv("AUX_NULL_AUDIO", "1")
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Destroy()
	a := queueHandoffFile(t, "a.wav")
	b := queueHandoffFile(t, "b.wav")
	entered, release := make(chan string, 1), make(chan struct{})
	errs := make(chan error, 1)
	p.OnStreamStart(func(u string) {
		entered <- u
		<-release
	})
	p.OnError(func(e error) { errs <- e })
	p.mu.Lock()
	p.openLockedPaused(a, 1, true)
	p.mu.Unlock()
	p.SetNextURI(b)
	p.Play()
	select {
	case u := <-entered:
		if u != b {
			t.Fatalf("stream-start = %q, want %q", u, b)
		}
	case e := <-errs:
		t.Fatal(e)
	case <-time.After(8 * time.Second):
		t.Fatal("no B stream-start")
	}
	if p.WithdrawNextURI(b) {
		t.Fatal("WithdrawNextURI(taken ordinary B) = true, want false")
	}
	close(release)
}
