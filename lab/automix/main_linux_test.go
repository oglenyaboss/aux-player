//go:build linux

package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/oglenyaboss/aux-player/internal/config"
)

func TestParseIDs(t *testing.T) {
	a, b, err := parseIDs([]string{"1501843466", "1446761394"})
	if err != nil || a != "1501843466" || b != "1446761394" {
		t.Fatalf("accepted pair: %q %q %v", a, b, err)
	}
	for _, args := range [][]string{
		nil,
		{"1501843466"},
		{"1501843466", "1446761394", "3"},
		{"0", "1446761394"},
		{"1501843466", "0"},
		{"00", "1446761394"},
		{"1501843466", "1501843466"},
		{"https://music.apple.com/us/song/x/1501843466", "1446761394"},
		{"+1501843466", "1446761394"},
		{"-1501843466", "1446761394"},
		{"", "1446761394"},
		{"abc", "1446761394"},
		{"1501843466 ", "1446761394"},
	} {
		if _, _, err := parseIDs(args); err == nil {
			t.Fatalf("args %q accepted", args)
		}
	}
}

func TestAutomixRanges(t *testing.T) {
	a, b, err := automixRanges(4410000, 100000, 44100, 44100)
	if err != nil {
		t.Fatal(err)
	}
	if a.from != 3175200 || a.to != 4410000 || b.from != 0 || b.to != 100000 {
		t.Fatalf("ranges: A [%d,%d) B [%d,%d)", a.from, a.to, b.from, b.to)
	}
	a, b, err = automixRanges(1000, 2000, 48000, 48000)
	if err != nil || a.from != 0 || a.to != 1000 || b.from != 0 || b.to != 2000 {
		t.Fatalf("short ranges: A [%d,%d) B [%d,%d) %v", a.from, a.to, b.from, b.to, err)
	}
	a, b, err = automixRanges(28*44100, 28*44100, 44100, 44100)
	if err != nil || a.from != 0 || a.to != 28*44100 || b.from != 0 || b.to != 28*44100 {
		t.Fatalf("exact-limit ranges: A [%d,%d) B [%d,%d) %v", a.from, a.to, b.from, b.to, err)
	}
	for _, tc := range []struct {
		ta, tb int64
		ra, rb int
	}{
		{4410000, 100000, 48000, 44100},
		{1000, 1000, 22050, 22050},
		{0, 1000, 44100, 44100},
		{1000, 0, 44100, 44100},
		{-1, 1000, 44100, 44100},
		{1000, -5, 44100, 44100},
		{1000, 1000, 0, 0},
	} {
		if _, _, err := automixRanges(tc.ta, tc.tb, tc.ra, tc.rb); err == nil {
			t.Fatalf("totals %d/%d rates %d/%d accepted", tc.ta, tc.tb, tc.ra, tc.rb)
		}
	}
}

func writeExecutable(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o700); err != nil { //nolint:gosec // executable test fixture
		t.Fatal(err)
	}
}

func fakeChildSetup(t *testing.T, tail string) (marker, pidFile, python, script string) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "space dir;fake")
	if err := os.MkdirAll(root, 0o750); err != nil {
		t.Fatal(err)
	}
	marker = filepath.Join(root, "marker file")
	pidFile = filepath.Join(root, "pid file")
	script = filepath.Join(root, "listen.py")
	if err := os.WriteFile(script, []byte("# fake listen\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	python = filepath.Join(root, "fake python")
	body := "#!/bin/sh\n" +
		"[ \"$1\" = \"-B\" ] || exit 7\n" +
		"[ \"$2\" = \"$AUX_FAKE_SCRIPT\" ] || exit 7\n" +
		"test -f \"$2\" || exit 7\n" +
		"[ \"$4\" = \"4410000\" ] && [ \"$5\" = \"100000\" ] || exit 8\n" +
		"[ \"$TMPDIR\" = \"$3\" ] || exit 6\n" +
		"[ \"$(stat -c %a \"$3\")\" = 700 ] || exit 9\n" +
		"test -f \"$3/a.wav\" && test -f \"$3/b.wav\" || exit 9\n" +
		"[ \"$(stat -c %a \"$3/a.wav\")\" = 600 ] || exit 9\n" +
		"[ \"$(stat -c %a \"$3/b.wav\")\" = 600 ] || exit 9\n" +
		"printf %s \"$3\" > \"$AUX_FAKE_MARKER\"\n" + tail
	writeExecutable(t, python, body)
	t.Setenv("AUX_FAKE_SCRIPT", script)
	t.Setenv("AUX_FAKE_MARKER", marker)
	t.Setenv("AUX_FAKE_PID", pidFile)
	return marker, pidFile, python, script
}

func recordedDir(t *testing.T, marker string) string {
	t.Helper()
	raw, err := os.ReadFile(marker) //nolint:gosec // test-owned marker path
	if err != nil {
		t.Fatal(err)
	}
	dir := strings.TrimSpace(string(raw))
	if dir == "" {
		t.Fatal("child recorded no directory")
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) { //nolint:gosec // directory recorded by the fake child
		t.Fatalf("workspace %s still exists (stat err %v)", dir, err)
	}
	return dir
}

func TestRunChildSuccessRemovesWorkspace(t *testing.T) {
	marker, _, python, script := fakeChildSetup(t, "exit 0\n")
	err := runChild(t.Context(), python, script, []byte("wav-a"), []byte("wav-b"), 4410000, 100000)
	if err != nil {
		t.Fatal(err)
	}
	recordedDir(t, marker)
}

func TestRunChildNonzeroRemovesWorkspace(t *testing.T) {
	marker, _, python, script := fakeChildSetup(t, "exit 3\n")
	err := runChild(t.Context(), python, script, []byte("wav-a"), []byte("wav-b"), 4410000, 100000)
	if err == nil {
		t.Fatal("nonzero child accepted")
	}
	recordedDir(t, marker)
}

func TestRunChildCancelRemovesWorkspaceAndGroup(t *testing.T) {
	marker, pidFile, python, script := fakeChildSetup(t, "sleep 30 &\necho $! > \"$AUX_FAKE_PID\"\nwait\n")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- runChild(ctx, python, script, []byte("wav-a"), []byte("wav-b"), 4410000, 100000)
	}()
	pid := waitForGrandchildPID(t, pidFile)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancel error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("canceled child did not return")
	}
	recordedDir(t, marker)
	waitProcessGone(t, pid)
}

func fakeRepo(t *testing.T) (string, string) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "fake repo;test")
	bin := filepath.Join(root, "stub bin")
	writeExecutable(t, filepath.Join(root, "lab", "automix", "listen.py"), "# fake listen\n")
	for _, tool := range []string{"mpv", "ffmpeg", "rubberband", "python3"} {
		writeExecutable(t, filepath.Join(bin, tool), "#!/bin/sh\nexit 0\n")
	}
	beat := filepath.Join(root, "beat.ckpt")
	demucs := filepath.Join(root, "demucs.ckpt")
	for _, ckpt := range []string{beat, demucs} {
		if err := os.WriteFile(ckpt, []byte("ckpt"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(root)
	t.Setenv("PATH", bin)
	t.Setenv("AUX_AUTOMIX_PYTHON", "")
	t.Setenv("AUX_AUTOMIX_BEAT_CKPT", beat)
	t.Setenv("AUX_AUTOMIX_DEMUCS_CKPT", demucs)
	return root, bin
}

func TestChildPrereqs(t *testing.T) {
	t.Run("all present", func(t *testing.T) {
		_, bin := fakeRepo(t)
		python, script, missing, err := childPrereqs()
		if err != nil || missing != "" {
			t.Fatalf("prereqs: python=%q script=%q missing=%q err=%v", python, script, missing, err)
		}
		if python != filepath.Join(bin, "python3") || script != filepath.Join("lab", "automix", "listen.py") {
			t.Fatalf("resolved: python=%q script=%q", python, script)
		}
	})
	t.Run("missing beat checkpoint env", func(t *testing.T) {
		fakeRepo(t)
		t.Setenv("AUX_AUTOMIX_BEAT_CKPT", "")
		if _, _, missing, err := childPrereqs(); err == nil || missing != "AUX_AUTOMIX_BEAT_CKPT" {
			t.Fatalf("missing=%q err=%v", missing, err)
		}
	})
	t.Run("missing demucs checkpoint file", func(t *testing.T) {
		root, _ := fakeRepo(t)
		bogus := filepath.Join(root, "no-such.ckpt")
		t.Setenv("AUX_AUTOMIX_DEMUCS_CKPT", bogus)
		_, _, missing, err := childPrereqs()
		if err == nil || missing != "AUX_AUTOMIX_DEMUCS_CKPT" || strings.Contains(err.Error(), bogus) {
			t.Fatalf("missing=%q err=%v", missing, err)
		}
	})
	t.Run("missing rubberband", func(t *testing.T) {
		_, bin := fakeRepo(t)
		if err := os.Remove(filepath.Join(bin, "rubberband")); err != nil {
			t.Fatal(err)
		}
		if _, _, missing, err := childPrereqs(); err == nil || missing != "rubberband" {
			t.Fatalf("missing=%q err=%v", missing, err)
		}
	})
	t.Run("missing listen script", func(t *testing.T) {
		root, _ := fakeRepo(t)
		if err := os.Remove(filepath.Join(root, "lab", "automix", "listen.py")); err != nil {
			t.Fatal(err)
		}
		if _, _, missing, err := childPrereqs(); err == nil || missing != filepath.Join("lab", "automix", "listen.py") {
			t.Fatalf("missing=%q err=%v", missing, err)
		}
	})
	t.Run("unresolvable python env", func(t *testing.T) {
		fakeRepo(t)
		bogus := "/no-such-dir-aux-test/python3"
		t.Setenv("AUX_AUTOMIX_PYTHON", bogus)
		_, _, missing, err := childPrereqs()
		if err == nil || missing != "AUX_AUTOMIX_PYTHON" || strings.Contains(err.Error(), bogus) {
			t.Fatalf("missing=%q err=%v", missing, err)
		}
	})
}

func TestHelperProcess(t *testing.T) {
	if os.Getenv("AUX_AUTOMIX_HUP_HELPER") != "1" {
		return
	}
	ctx, stop := signalContext()
	err := runChild(ctx, os.Getenv("AUX_FAKE_PYTHON"), os.Getenv("AUX_FAKE_SCRIPT"),
		[]byte("wav-a"), []byte("wav-b"), 4410000, 100000)
	stop()
	if errors.Is(err, context.Canceled) {
		os.Exit(0)
	}
	os.Exit(3)
}

func waitForGrandchildPID(t *testing.T, pidFile string) int {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if raw, err := os.ReadFile(pidFile); err == nil { //nolint:gosec // test-owned pid file
			if n, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil && n > 0 {
				return n
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("fake child never started its grandchild")
	return 0
}

func waitProcessGone(t *testing.T, pid int) {
	t.Helper()
	proc := "/proc/" + strconv.Itoa(pid) + "/stat"
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		raw, err := os.ReadFile(proc) //nolint:gosec // kernel process file
		if err != nil {
			return
		}
		if fields := strings.Fields(string(raw)); len(fields) > 2 && (fields[2] == "Z" || fields[2] == "X") {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("process %d survived", pid)
}

func TestSIGHUPCancelsHelperAndRemovesWorkspace(t *testing.T) {
	marker, pidFile, python, _ := fakeChildSetup(t, "sleep 30 &\necho $! > \"$AUX_FAKE_PID\"\nwait\n")
	t.Setenv("AUX_AUTOMIX_HUP_HELPER", "1")
	t.Setenv("AUX_FAKE_PYTHON", python)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestHelperProcess$") //nolint:gosec // re-executes this test binary as the isolated helper
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := waitForGrandchildPID(t, pidFile)
	helperPID := cmd.Process.Pid
	if helperPID <= 0 || helperPID == os.Getpid() {
		t.Fatalf("refusing to signal pid %d", helperPID)
	}
	if err := cmd.Process.Signal(syscall.SIGHUP); err != nil {
		_ = cmd.Wait()
		t.Fatalf("signaling helper: %v (stderr: %s)", err, stderr.String())
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("helper did not exit orderly on SIGHUP: %v (stderr: %s)", err, stderr.String())
	}
	recordedDir(t, marker)
	waitProcessGone(t, pid)
}

func TestSignedInConfigWithFakeHome(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home dir")
	t.Setenv("HOME", home)
	path, err := config.ConfigPath("")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := signedInConfig(); !errors.Is(err, errNoSession) {
		t.Fatalf("missing config: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("config was auto-created (stat err %v)", err)
	}
	writeConfig := func(body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil { //nolint:gosec // fake-home fixture
			t.Fatal(err)
		}
	}
	writeConfig(`{"apple_developer_token":"dev","apple_user_token":"user","audio_quality":"bogus"}`)
	if _, _, err := signedInConfig(); !errors.Is(err, errBadSession) {
		t.Fatalf("bogus bitrate: %v", err)
	}
	writeConfig(`{"apple_developer_token":"dev","apple_user_token":"user","audio_quality":"high"}`)
	if _, prefer, err := signedInConfig(); err != nil || !prefer {
		t.Fatalf("high bitrate: prefer=%v err=%v", prefer, err)
	}
	writeConfig(`{"apple_developer_token":"dev","apple_user_token":"user","audio_quality":"standard"}`)
	if _, prefer, err := signedInConfig(); err != nil || prefer {
		t.Fatalf("standard bitrate: prefer=%v err=%v", prefer, err)
	}
	writeConfig(`{"apple_developer_token":"dev","audio_quality":"high"}`)
	if _, _, err := signedInConfig(); !errors.Is(err, errBadSession) {
		t.Fatalf("missing user token: %v", err)
	}
}
