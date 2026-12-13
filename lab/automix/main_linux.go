//go:build linux

package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/oglenyaboss/aux-player/internal/config"
	"github.com/oglenyaboss/aux-player/internal/player/browserless"
	"github.com/oglenyaboss/aux-player/internal/player/browserless/cdm"
	"github.com/oglenyaboss/aux-player/internal/player/browserless/license"
	"github.com/oglenyaboss/aux-player/internal/stage"
)

const windowSeconds = 28

var (
	errUsage      = errors.New("automix lab: invalid track ids")
	errPrereq     = errors.New("automix lab: missing local prerequisite")
	errNoSession  = errors.New("automix lab: no signed-in session")
	errBadSession = errors.New("automix lab: invalid signed-in session")
	errStage      = errors.New("automix lab: stage failed")
	errChild      = errors.New("automix lab: listening child failed")
)

type sampleRange struct{ from, to int64 }

func parseIDs(args []string) (string, string, error) {
	if len(args) != 2 {
		return "", "", errUsage
	}
	ids := make([]string, 2)
	for i, a := range args {
		if a == "" {
			return "", "", errUsage
		}
		for _, r := range a {
			if r < '0' || r > '9' {
				return "", "", errUsage
			}
		}
		n, err := strconv.ParseInt(a, 10, 64)
		if err != nil || n <= 0 {
			return "", "", errUsage
		}
		ids[i] = strconv.FormatInt(n, 10)
	}
	if ids[0] == ids[1] {
		return "", "", errUsage
	}
	return ids[0], ids[1], nil
}

func automixRanges(totalA, totalB int64, rateA, rateB int) (sampleRange, sampleRange, error) {
	if rateA != rateB || (rateA != 44100 && rateA != 48000) || totalA <= 0 || totalB <= 0 {
		return sampleRange{}, sampleRange{}, errStage
	}
	limit := int64(windowSeconds * rateA)
	return sampleRange{from: max(0, totalA-limit), to: totalA},
		sampleRange{from: 0, to: min(limit, totalB)}, nil
}

func childPrereqs() (string, string, string, error) {
	script := filepath.Join("lab", "automix", "listen.py")
	missing := func(name string) (string, string, string, error) {
		return "", "", name, fmt.Errorf("%w: %s", errPrereq, name)
	}
	if info, err := os.Stat(script); err != nil || !info.Mode().IsRegular() {
		return missing(script)
	}
	for _, env := range []string{"AUX_AUTOMIX_BEAT_CKPT", "AUX_AUTOMIX_DEMUCS_CKPT"} {
		v := os.Getenv(env)
		if v == "" {
			return missing(env)
		}
		if info, err := os.Stat(v); err != nil || !info.Mode().IsRegular() || info.Size() == 0 { //nolint:gosec // explicit checkpoint path from the environment
			return missing(env)
		}
	}
	for _, tool := range []string{"mpv", "ffmpeg", "rubberband"} {
		if _, err := exec.LookPath(tool); err != nil {
			return missing(tool)
		}
	}
	python := os.Getenv("AUX_AUTOMIX_PYTHON")
	pythonName := "python3"
	if python != "" {
		pythonName = "AUX_AUTOMIX_PYTHON"
	} else {
		python = "python3"
	}
	resolved, err := exec.LookPath(python)
	if err != nil {
		return missing(pythonName)
	}
	return resolved, script, "", nil
}

func signedInConfig() (*config.Config, bool, error) {
	path, err := config.ConfigPath("")
	if err != nil {
		return nil, false, errNoSession
	}
	if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
		return nil, false, errNoSession
	}
	cfg, err := config.Load("")
	if err != nil {
		return nil, false, errBadSession
	}
	if strings.TrimSpace(cfg.AppleDeveloperToken) == "" || strings.TrimSpace(cfg.AppleUserToken) == "" {
		return nil, false, errBadSession
	}
	kbps, err := cfg.AudioBitrateKbps()
	if err != nil {
		return nil, false, errBadSession
	}
	return cfg, kbps >= 256, nil
}

func streamID(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", errStage
	}
	parts := strings.Split(u.Path, "/")
	if len(parts) != 4 || parts[1] != "stream" || parts[2] == "" || parts[3] == "" {
		return "", errStage
	}
	return parts[2], nil
}

type fetchedTrack struct {
	id       string
	duration time.Duration
	rate     int
	total    int64
}

func probeTrack(ctx context.Context, srv *browserless.StreamServer, id string, prefer256k bool) (fetchedTrack, error) {
	streamURL, duration, err := srv.PrepareTrack(ctx, id, prefer256k)
	if err != nil {
		return fetchedTrack{}, errStage
	}
	sid, err := streamID(streamURL)
	if err != nil {
		return fetchedTrack{}, err
	}
	rate, err := srv.AutomixRate(ctx, sid)
	if err != nil {
		return fetchedTrack{}, errStage
	}
	probe, err := srv.ExtractAutomixWindow(ctx, sid, duration, 0, 1, rate, 4)
	if err != nil {
		return fetchedTrack{}, errStage
	}
	return fetchedTrack{id: sid, duration: duration, rate: rate, total: probe.TotalSamples()}, nil
}

func privateWorkspace() (string, error) {
	var st unix.Statfs_t
	if err := unix.Statfs("/dev/shm", &st); err != nil || st.Type != unix.TMPFS_MAGIC {
		return "", errStage
	}
	dir, err := os.MkdirTemp("/dev/shm", "aux-automix-*")
	if err != nil {
		return "", errStage
	}
	return dir, nil
}

func runChild(ctx context.Context, python, script string, aWAV, bWAV []byte, totalA, totalB int64) (err error) {
	dir, err := privateWorkspace()
	if err != nil {
		return err
	}
	defer func() {
		if rmErr := os.RemoveAll(dir); rmErr != nil && err == nil {
			err = errStage
		}
	}()
	for name, data := range map[string][]byte{"a.wav": aWAV, "b.wav": bWAV} {
		if writeErr := os.WriteFile(filepath.Join(dir, name), data, 0o600); writeErr != nil {
			return errStage
		}
	}
	cmd := exec.CommandContext(ctx, python, "-B", script, dir, //nolint:gosec // interpreter resolved and checked by the caller
		strconv.FormatInt(totalA, 10), strconv.FormatInt(totalB, 10))
	cmd.Env = append(os.Environ(), "TMPDIR="+dir)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			return err
		}
		return nil
	}
	cmd.WaitDelay = 5 * time.Second
	if runErr := cmd.Run(); runErr != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errChild
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return nil
}

func fail(ru, en string) int {
	fmt.Fprintln(os.Stderr, stage.Tr(ru, en))
	return 1
}

func run(ctx context.Context, args []string) int {
	idA, idB, err := parseIDs(args)
	if err != nil {
		fmt.Fprintln(os.Stderr, stage.Tr(
			"использование: go run ./lab/automix ID_A ID_B",
			"usage: go run ./lab/automix ID_A ID_B"))
		return 2
	}
	python, script, missing, err := childPrereqs()
	if err != nil {
		return fail(fmt.Sprintf("automix: не хватает %s — установите инструмент или задайте переменную окружения", missing),
			fmt.Sprintf("automix lab: missing %s — install the tool or set the environment variable", missing))
	}
	cfg, prefer256k, err := signedInConfig()
	if errors.Is(err, errNoSession) {
		return fail("automix: войди в Apple Music через AUX", "automix lab: sign in to Apple Music through AUX first")
	}
	if err != nil {
		return fail("automix: войди в Apple Music через AUX заново — сохранённый вход недействителен",
			"automix lab: sign in to Apple Music through AUX again — the saved session is invalid")
	}
	cdmPath := browserless.FindCDM()
	if cdmPath == "" {
		return fail("automix: модуль расшифровки не найден на этом устройстве",
			"automix lab: decryption module not found on this device")
	}
	engine, err := cdm.New(cdmPath)
	if err != nil {
		return fail("automix: не удалось открыть модуль расшифровки",
			"automix lab: could not open the decryption module")
	}
	defer func() { _ = engine.Close() }()
	srv, err := browserless.NewStreamServer(engine, license.NewClient(cfg))
	if err != nil {
		return fail("automix: не удалось запустить локальный сервер", "automix lab: could not start local stream server")
	}
	defer func() { _ = srv.Close() }()

	trackA, err := probeTrack(ctx, srv, idA, prefer256k)
	if err != nil {
		return fail("automix: не удалось подготовить первый трек", "automix lab: could not prepare the first track")
	}
	trackB, err := probeTrack(ctx, srv, idB, prefer256k)
	if err != nil {
		return fail("automix: не удалось подготовить второй трек", "automix lab: could not prepare the second track")
	}
	rangeA, rangeB, err := automixRanges(trackA.total, trackB.total, trackA.rate, trackB.rate)
	if err != nil {
		return fail("automix: у треков несовместимые или неподдерживаемые частоты",
			"automix lab: tracks have incompatible or unsupported sample rates")
	}
	windowA, err := srv.ExtractAutomixWindow(ctx, trackA.id, trackA.duration, rangeA.from, rangeA.to, trackA.rate, 4)
	if err != nil {
		return fail("automix: не удалось извлечь окно первого трека", "automix lab: could not extract the first track window")
	}
	windowB, err := srv.ExtractAutomixWindow(ctx, trackB.id, trackB.duration, rangeB.from, rangeB.to, trackB.rate, 4)
	if err != nil {
		return fail("automix: не удалось извлечь окно второго трека", "automix lab: could not extract the second track window")
	}
	if err := runChild(ctx, python, script, windowA.WAV(), windowB.WAV(), trackA.total, trackB.total); err != nil {
		return fail("automix: прослушивание не удалось", "automix lab: listening failed")
	}
	return 0
}

func signalContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
}

func main() {
	stage.SetLang(stage.DefaultLang())
	ctx, stop := signalContext()
	code := run(ctx, os.Args[1:])
	stop()
	os.Exit(code)
}
