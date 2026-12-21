//go:build linux && cgo

package gst

import (
	"encoding/binary"
	"fmt"
	"math"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"testing"
	"time"
)

func seekLineMarkerPCM(rate, frames int) []byte {
	pcm := make([]byte, frames*4)
	var phase float64
	for i := range frames {
		freq := 180 + (i/rate)*37
		phase += 2 * math.Pi * float64(freq) / float64(rate)
		v := int16(math.Sin(phase) * 0.18 * 32767)
		binary.LittleEndian.PutUint16(pcm[i*4:], uint16(v))   //nolint:gosec // PCM bit pattern
		binary.LittleEndian.PutUint16(pcm[i*4+2:], uint16(v)) //nolint:gosec // PCM bit pattern
	}
	return pcm
}

func seekLineEncoded(t *testing.T, rate, aus int) aacFixture {
	t.Helper()
	encode := exec.CommandContext(t.Context(), "ffmpeg", "-nostdin", "-loglevel", "error", "-f", "s16le", "-ar", strconv.Itoa(rate), "-ac", "2", "-i", "pipe:0", "-c:a", "aac", "-profile:a", "aac_low", "-aac_pns", "0", "-b:a", "128k", "-f", "adts", "pipe:1") //nolint:gosec
	wire := ffmpeg(t, seekLineMarkerPCM(rate, aus*1024), encode)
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
	if len(ref) != len(offsets)*1024*4 {
		t.Fatalf("bad full-decode reference %d bytes for %d AUs", len(ref), len(offsets))
	}
	return aacFixture{wire, ref, offsets}
}

func seekLinePresentedSamples(t *testing.T, rec []recording) []int16 {
	t.Helper()
	var out []int16
	for _, stream := range rec {
		off := 0
		for _, b := range stream.buffers {
			if off+b.size > len(stream.pcm) {
				t.Fatalf("recording PCM truncated")
			}
			chunk := stream.pcm[off : off+b.size]
			off += b.size
			switch {
			case b.format == "S16LE" && b.bpf == 4:
				for i := 0; i+3 < len(chunk); i += 4 {
					out = append(out, int16(binary.LittleEndian.Uint16(chunk[i:]))) //nolint:gosec // signed PCM bits
				}
			case b.format == "F32LE" && b.bpf == 8:
				for i := 0; i+7 < len(chunk); i += 8 {
					v := float64(math.Float32frombits(binary.LittleEndian.Uint32(chunk[i:]))) * 32768
					out = append(out, int16(v))
				}
			default:
				t.Fatalf("unexpected sink format %s bpf %d", b.format, b.bpf)
			}
		}
	}
	return out
}

func seekLineRefSamples(reference []byte) []int16 {
	frames := len(reference) / 4
	out := make([]int16, frames)
	for i := range frames {
		out[i] = int16(binary.LittleEndian.Uint16(reference[i*4:])) //nolint:gosec // signed PCM bits
	}
	return out
}

func seekLineMatchTime(t *testing.T, presented, reference []int16, rate int, target time.Duration) {
	t.Helper()
	const skip = 1024
	const window = 4096
	if len(presented) < skip+window {
		t.Fatalf("presented %d frames, want at least %d", len(presented), skip+window)
	}
	starts := []int{skip}
	if second := skip + rate; second+window <= len(presented) {
		starts = append(starts, second)
	}
	span := 0
	for _, s := range starts {
		span = max(span, s+window)
	}
	if len(reference) < span {
		t.Fatalf("reference too short")
	}
	meanAbs := func(refStart, step int) float64 {
		var sum float64
		n := 0
		for _, ps := range starts {
			for i := 0; i < window; i += step {
				j := refStart + (ps - skip) + i
				if j < 0 || j >= len(reference) {
					return math.MaxFloat64
				}
				sum += math.Abs(float64(presented[ps+i]) - float64(reference[j]))
				n++
			}
		}
		return sum / float64(n)
	}
	best, bestErr := 0, math.MaxFloat64
	for start := 0; start+span < len(reference); start += 4 {
		if err := meanAbs(start, 16); err < bestErr {
			best, bestErr = start, err
		}
	}
	for start := max(0, best-16); start <= min(best+16, len(reference)-span); start++ {
		if err := meanAbs(start, 1); err < bestErr {
			best, bestErr = start, err
		}
	}
	presentedPlayable := int64(best) - skip - primingFrames
	got := time.Duration(presentedPlayable) * time.Second / time.Duration(rate)
	t.Logf("presented match at %v (meanAbs %.2f), target %v", got, bestErr, target)
	if bestErr > 80 {
		t.Fatalf("presented audio does not match continuous reference (meanAbs %.2f at %v)", bestErr, got)
	}
	if got < target-300*time.Millisecond || got > target+300*time.Millisecond {
		t.Fatalf("presented at %v, want %v ±300ms", got, target)
	}
}

func waitSeekLinePCM(t *testing.T, path string, min int64) {
	t.Helper()
	deadline := time.Now().Add(9 * time.Second)
	for time.Now().Before(deadline) {
		if info, err := os.Stat(path); err == nil && info.Size() >= min {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d PCM bytes at %s", min, path)
}

func TestSeekLineSinkTrimAndPaused(t *testing.T) {
	const rate = 44100
	const target = 5 * time.Second
	targetSample := int64(target) * rate / int64(time.Second)
	physical := targetSample + primingFrames
	startAU := physical/1024 - 4
	drop := physical - startAU*1024

	for _, tc := range []struct {
		name   string
		mix    bool
		paused bool
	}{
		{"automix playing", true, false},
		{"automix paused", true, true},
		{"ordinary playing", false, false},
		{"ordinary paused", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fix := seekLineEncoded(t, rate, 300)
			r := newRun(t)
			mux := http.NewServeMux()
			data := fix.wire[fix.offsets[startAU]:fix.offsets[startAU+80]]
			mux.HandleFunc("/stream/track.aac", body("audio/aac", data))
			base := serve(t, mux) + "/stream/track.aac"
			var ok bool
			if tc.mix {
				uri := fmt.Sprintf("%s?seek_trim=%d", base, drop)
				ok = r.PlaySeekLineAutoMixA(uri, 41, tc.paused)
			} else {
				uri := fmt.Sprintf("%s?start_seg=0&seek_skip=0&seek_trim=%d", base, drop)
				ok = r.PlaySeekLine(uri, tc.paused)
			}
			if !ok {
				t.Fatalf("precise sink open refused")
			}
			if tc.paused {
				time.Sleep(1200 * time.Millisecond)
				for _, path := range []string{r.events, r.pcm} {
					info, err := os.Stat(path)
					if err != nil || info.Size() != 0 {
						t.Fatalf("paused open delivered %v (%v) before resume", path, err)
					}
				}
				r.Play()
			}
			waitSeekLinePCM(t, r.pcm, 256<<10)
			time.Sleep(500 * time.Millisecond)
			r.Pause()
			rec := r.recordings(t)
			presented := seekLinePresentedSamples(t, rec)
			seekLineMatchTime(t, presented, seekLineRefSamples(fix.reference), rate, target)
		})
	}
}

func TestSeekLinePausedNextKeepsSuccessor(t *testing.T) {
	const rate = 44100
	fix := seekLineEncoded(t, rate, 120)
	const cutAU = 110
	gate := gateAAC(fix.wire, fix.offsets[cutAU])
	defer gate.release()
	mux := http.NewServeMux()
	mux.HandleFunc("/a.aac", gate.handler)
	mux.HandleFunc("/b.aac", body("audio/aac", fix.wire))
	base := serve(t, mux)
	aURL, bURL := base+"/a.aac", base+"/b.aac"

	r := newRun(t)
	r.PlayURI(aURL)
	r.SetNextURI(bURL)
	time.Sleep(200 * time.Millisecond)
	r.Pause()
	gate.release()
	time.Sleep(600 * time.Millisecond)
	r.Play()

	select {
	case got := <-r.starts:
		if got != bURL {
			t.Fatalf("stream start = %q, want queued successor %q", got, bURL)
		}
	case e := <-r.errs:
		t.Fatal(e)
	case <-r.eos:
		t.Fatal("EOS before successor started")
	case <-time.After(10 * time.Second):
		t.Fatal("paused about-to-finish lost the queued successor")
	}
	waitSeekLinePCM(t, r.pcm, 512<<10)
	r.Pause()
	if rec := r.recordings(t); len(rec) < 2 {
		t.Fatalf("recorded %d streams, want successor presented", len(rec))
	}
}

// F2: re-opening a primary seek stream while a successor is staged must
// not pair the queued successor URI with the new primary's stream
// start. The successor callback fires only at its own stream start, at
// the end of the re-opened primary.
func TestSeekLinePrimaryReopenDoesNotFireSuccessorStart(t *testing.T) {
	const rate = 44100
	const target = 5 * time.Second
	targetSample := int64(target) * rate / int64(time.Second)
	physical := targetSample + primingFrames
	startAU := physical/1024 - 4
	drop := physical - startAU*1024

	fix := seekLineEncoded(t, rate, 300)
	mux := http.NewServeMux()
	data := fix.wire[fix.offsets[startAU]:fix.offsets[startAU+80]]
	mux.HandleFunc("/a.aac", body("audio/aac", data))
	mux.HandleFunc("/b.aac", body("audio/aac", fix.wire))
	base := serve(t, mux)
	aURL, bURL := base+"/a.aac", base+"/b.aac"

	r := newRun(t)
	r.PlayURI(aURL)
	r.SetNextURI(bURL)
	time.Sleep(200 * time.Millisecond)

	seekURI := fmt.Sprintf("%s?start_seg=0&seek_skip=0&seek_trim=%d", aURL, drop)
	start := time.Now()
	if !r.PlaySeekLine(seekURI, false) {
		t.Fatal("precise sink open refused")
	}
	r.SetNextURI(bURL)

	select {
	case got := <-r.starts:
		t.Fatalf("successor %q fired on primary start after %v", got, time.Since(start))
	case e := <-r.errs:
		t.Fatal(e)
	case <-r.eos:
		t.Fatal("EOS before successor started")
	case <-time.After(700 * time.Millisecond):
	}

	select {
	case got := <-r.starts:
		if got != bURL {
			t.Fatalf("stream start = %q, want queued successor %q", got, bURL)
		}
		if elapsed := time.Since(start); elapsed < time.Second {
			t.Fatalf("successor started after %v, want at end of re-opened primary", elapsed)
		}
	case e := <-r.errs:
		t.Fatal(e)
	case <-r.eos:
		t.Fatal("EOS before successor started")
	case <-time.After(10 * time.Second):
		t.Fatal("queued successor never started")
	}
	waitSeekLinePCM(t, r.pcm, 512<<10)
	r.Pause()
	rec := r.recordings(t)
	if len(rec) < 3 {
		t.Fatalf("recorded %d streams, want initial, re-opened primary and successor", len(rec))
	}
	seekLineMatchTime(t, seekLinePresentedSamples(t, rec[len(rec)-2:len(rec)-1]), seekLineRefSamples(fix.reference), rate, target)
}
