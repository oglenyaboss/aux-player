package tui

import (
	"errors"
	"fmt"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/oglenyaboss/aux-player/internal/stage"
	"github.com/oglenyaboss/aux-player/internal/tui/art"
)

var errCoverTest = errors.New("cover failed")

const coverCapForTest = 305

// coverMessages runs the fetches coverCmds started and returns their answers.
func coverMessages(t *testing.T, cmd tea.Cmd) []stageCoverMsg {
	t.Helper()
	if cmd == nil {
		t.Fatal("coverCmds started nothing")
	}
	msg := cmd()
	if batch, ok := msg.(tea.BatchMsg); ok {
		out := make([]stageCoverMsg, 0, len(batch))
		for _, c := range batch {
			out = append(out, c().(stageCoverMsg))
		}
		return out
	}
	return []stageCoverMsg{msg.(stageCoverMsg)}
}

// R2: a failed cover is logged with a safe source and failure, never the URL or
// token, and is retried at most once before a later demand can recover it.
func TestCoverFailureLogsSafelyAndBoundedRetry(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	m := newModel(nil)
	m.supportsArtColor = func() bool { return true }
	v := m.vibeAIP.m
	url := srv.URL + "/cover.jpg?token=SECRET"
	v.noteArt("i.art", url)
	v.wantArt("i.art", url)

	msgs := coverMessages(t, v.coverCmds(srv.Client()))
	if len(msgs) != 1 {
		t.Fatalf("cover answers = %d, want 1", len(msgs))
	}
	first := msgs[0]
	if first.err == nil || first.source != art.SourceNetwork || first.failure != "status 404" {
		t.Fatalf("failure = err %v, source %s, class %q; want a network status 404", first.err, first.source, first.failure)
	}
	m.handleVibeAIMsg(first)
	line := strings.Join(m.debugLog, "\n")
	if !strings.Contains(line, "[art] i.art source=network error=status 404") {
		t.Fatalf("debug log lacks the safe failure line:\n%s", line)
	}
	if strings.Contains(line, "SECRET") || strings.Contains(line, "http") || strings.Contains(line, "/cover.jpg") {
		t.Fatalf("the debug log leaked the URL:\n%s", line)
	}
	if len(v.want) != 1 {
		t.Fatalf("queued retries = %d, want exactly 1", len(v.want))
	}

	// The one retry fails too; no further attempt is queued by itself.
	retry := coverMessages(t, v.coverCmds(srv.Client()))[0]
	m.handleVibeAIMsg(retry)
	if len(v.want) != 0 {
		t.Fatalf("queued retries after the second failure = %d, want 0", len(v.want))
	}
	if v.pendingArt["i.art"] {
		t.Fatal("a failed key stays marked as requested; a later demand could not recover it")
	}

	// A later explicit demand is allowed to try again.
	v.wantArt("i.art", url)
	if len(v.want) != 1 {
		t.Fatalf("explicit demand queued %d covers, want 1", len(v.want))
	}
}

// R2: a successful fetch is logged with its source and the key, not the URL.
func TestCoverSuccessLogsSource(t *testing.T) {
	m := newModel(nil)
	m.handleVibeAIMsg(stageCoverMsg{key: "i.ok", source: art.SourceDisk})
	if line := strings.Join(m.debugLog, "\n"); !strings.Contains(line, "[art] i.ok source=disk result=ok") {
		t.Fatalf("debug log lacks the disk hit line:\n%s", line)
	}
}

// R2: a key drawn before its artwork URL arrives is remembered, logged once,
// and fetched when the URL lands.
func TestWantedCoverWithoutURLLogsOnceAndFetchesLate(t *testing.T) {
	m := newModel(nil)
	m.supportsArtColor = func() bool { return true }
	v := m.vibeAIP.m
	stageIntoPlayer(m)
	_ = v.Frame(120, 40)
	v.drainWanted()
	if len(v.needsArt) == 0 {
		t.Fatal("the drawn keys without artwork were not remembered")
	}
	var key string
	for k := range v.needsArt {
		key = k
		break
	}
	if !strings.Contains(strings.Join(m.debugLog, "\n"), "[art] "+key+" missing url") {
		t.Fatalf("the missing URL was not logged:\n%s", strings.Join(m.debugLog, "\n"))
	}
	v.drainWanted()
	if n := strings.Count(strings.Join(m.debugLog, "\n"), "[art] "+key+" missing url"); n != 1 {
		t.Fatalf("missing URL lines = %d, want 1", n)
	}
	v.noteArt(key, "https://x.example/{w}x{h}.jpg")
	if len(v.want) != 1 || v.want[0].key != key {
		t.Fatalf("late URL queued %+v, want one cover for %q", v.want, key)
	}
	if v.needsArt[key] {
		t.Fatalf("%q still waits for a URL after it arrived", key)
	}
}

// R2: an eager cover that the renderer later evicts is reloaded once when the
// key is drawn again, and a queued fetch is not duplicated.
func TestCoverReloadsAfterRendererEviction(t *testing.T) {
	m, _ := musicTestModel(t, newMusicProvider())
	m.supportsArtColor = func() bool { return true }
	v := m.vibeAIP.m
	openFavorites(t, m)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = png.Encode(w, image.NewRGBA(image.Rect(0, 0, 4, 4)))
	}))
	t.Cleanup(srv.Close)
	url := srv.URL + "/1.jpg"
	v.noteArt("i.1", url)
	musicStep(m, 0.5)
	_ = v.Frame(160, 45)
	v.drainWanted()
	if len(v.want) != 1 || v.want[0].key != "i.1" {
		t.Fatalf("eager queue = %+v, want one cover for i.1", v.want)
	}
	msg := coverMessages(t, v.coverCmds(srv.Client()))[0]
	if msg.err != nil {
		t.Fatalf("eager fetch: %v", msg.err)
	}
	m.handleVibeAIMsg(msg)
	if v.pendingArt["i.1"] {
		t.Fatal("the finished fetch still counts as queued")
	}

	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	for i := range coverCapForTest + 5 {
		v.st.SetCover(fmt.Sprintf("evict.%d", i), img)
	}
	musicStep(m, 0.5)
	_ = v.Frame(160, 45)
	v.drainWanted()
	if len(v.want) != 1 || v.want[0].key != "i.1" {
		t.Fatalf("after eviction queue = %+v, want the redrawn key reloaded once", v.want)
	}

	v.wantArt("i.1", url)
	if len(v.want) != 1 {
		t.Fatalf("a queued key was duplicated: %+v", v.want)
	}
}

// R2: artwork keys that are paths, URLs or carry a newline are hashed before
// they reach the log.
func TestCoverLogsHashUnsafeKeys(t *testing.T) {
	keys := []string{
		"/home/u/My Music/a.flac",
		"https://cdn.example/x.jpg?sig=SECRET",
		"line\nbreak",
	}
	for _, key := range keys {
		t.Run(key, func(t *testing.T) {
			m := newModel(nil)
			m.handleVibeAIMsg(stageCoverMsg{key: key, err: errCoverTest, source: art.SourceNetwork, failure: "status 404"})
			checkArtLog(t, m.debugLog[len(m.debugLog)-1], key)

			fresh := newModel(nil)
			v := fresh.vibeAIP.m
			st := stage.New(stage.Options{})
			st.SetSize(120, 40)
			st.JumpPlay([]stage.Track{{ID: key, Title: "T", Artist: "A"}}, 0, 0)
			v.st = st
			_ = v.Frame(120, 40)
			v.drainWanted()
			checkArtLog(t, fresh.debugLog[len(fresh.debugLog)-1], key)
		})
	}
}

func checkArtLog(t *testing.T, line, key string) {
	t.Helper()
	if !strings.Contains(line, "[art] h:") {
		t.Fatalf("log = %q, want a hashed key", line)
	}
	for _, leak := range []string{key, "SECRET", "/home", "My Music", "\n", "https://"} {
		if strings.Contains(line, leak) {
			t.Fatalf("log = %q leaks %q", line, leak)
		}
	}
}
