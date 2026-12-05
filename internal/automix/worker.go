package automix

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

//go:embed automix_worker.py
var workerFS embed.FS

const (
	workerScriptName = "automix_worker.py"
	maxWorkerOutput  = 1 << 20
)

func extractWorker(dir string) (string, error) {
	src, err := workerFS.ReadFile(workerScriptName)
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, workerScriptName)
	if err := os.WriteFile(path, src, 0o600); err != nil { //nolint:gosec // embedded script path
		return "", err
	}
	return path, nil
}

// Preflight checks the explicit offline worker provisioning without downloading anything.
func Preflight() Availability {
	if !workerSupported {
		return Availability{Reason: "automix worker requires Linux"}
	}
	py, err := interpreter()
	if err != nil {
		return Availability{Reason: err.Error()}
	}
	tmp, err := os.MkdirTemp("", "aux-automix-preflight-")
	if err != nil {
		return Availability{Reason: "cannot create preflight workspace: " + err.Error()}
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	script, err := extractWorker(tmp)
	if err != nil {
		return Availability{Reason: "cannot extract worker: " + err.Error()}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	probe, err := runSimple(ctx, py, []string{script, "--probe"}, tmp)
	if err != nil || !strings.Contains(probe, `"ok":true`) {
		detail := probe
		if err != nil {
			detail = err.Error()
		}
		return Availability{Reason: "worker interpreter failed probe: " + firstLine(detail, probe)}
	}
	missing, err := checkImports(ctx, py, tmp)
	if err != nil {
		return Availability{Reason: "cannot check required imports: " + err.Error()}
	}
	if len(missing) > 0 {
		return Availability{Reason: "required Python imports missing: " + strings.Join(missing, ", ")}
	}
	for _, tool := range []string{"ffmpeg", "rubberband"} {
		if _, err := exec.LookPath(tool); err != nil {
			return Availability{Reason: "required tool not found: " + tool}
		}
	}
	for _, item := range []struct{ env, name string }{
		{"AUX_AUTOMIX_BEAT_CKPT", "beat_this checkpoint"},
		{"AUX_AUTOMIX_DEMUCS_CKPT", "htdemucs checkpoint"},
	} {
		path := os.Getenv(item.env)
		if path == "" {
			return Availability{Reason: "missing local " + item.name + ": set " + item.env}
		}
		info, err := os.Stat(path) //nolint:gosec // explicit offline checkpoint path
		if err != nil || info.Size() == 0 || !info.Mode().IsRegular() {
			return Availability{Reason: item.name + " is not a readable local file: " + item.env}
		}
	}
	return Availability{Available: true, Reason: "offline worker ready"}
}

func checkImports(ctx context.Context, py, dir string) ([]string, error) {
	const snippet = `import json
mods = ["numpy", "scipy", "soundfile", "torch", "demucs", "beat_this"]
missing = []
for m in mods:
    try:
        __import__(m)
    except Exception:
        missing.append(m)
print(json.dumps({"missing": missing}))`
	src := filepath.Join(dir, "imports.py")
	if err := os.WriteFile(src, []byte(snippet), 0o600); err != nil { //nolint:gosec // private probe path
		return nil, err
	}
	out, err := runSimple(ctx, py, []string{src}, dir)
	if err != nil {
		return nil, err
	}
	var res struct {
		Missing []string `json:"missing"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &res); err != nil {
		return nil, err
	}
	return res.Missing, nil
}

func interpreter() (string, error) {
	if v := os.Getenv("AUX_AUTOMIX_PYTHON"); v != "" {
		abs, err := filepath.Abs(v)
		if err != nil {
			return "", err
		}
		info, err := os.Stat(abs) //nolint:gosec // explicit interpreter path
		if err != nil || info.IsDir() {
			return "", errors.New("AUX_AUTOMIX_PYTHON is not a file: " + v)
		}
		return abs, nil
	}
	py, err := exec.LookPath("python3")
	if err != nil {
		return "", errors.New("python3 not found: set AUX_AUTOMIX_PYTHON")
	}
	return py, nil
}

func workerEnv() []string {
	env := os.Environ()
	env = append(env,
		"PYTHONDONTWRITEBYTECODE=1",
		"HF_HUB_OFFLINE=1",
		"TRANSFORMERS_OFFLINE=1",
		fmt.Sprintf("OMP_NUM_THREADS=%d", workerThreads()),
		fmt.Sprintf("MKL_NUM_THREADS=%d", workerThreads()),
		"OPENBLAS_NUM_THREADS=1",
	)
	return env
}

func runWorker(ctx context.Context, script, work string, req workerRequest, out *workerResponse) error {
	py, err := interpreter()
	if err != nil {
		return err
	}
	input, err := json.Marshal(req)
	if err != nil {
		return err
	}
	if len(input) > maxWorkerOutput {
		return errors.New("automix: worker request too large")
	}
	cmd := exec.Command(py, script) //nolint:gosec // interpreter and script are explicit worker inputs
	cmd.Dir = work
	cmd.Env = workerEnv()
	cmd.Stdin = bytes.NewReader(input)
	setProcessGroup(cmd)
	var stdout, stderr boundedBuffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			return fmt.Errorf("automix: worker exit: %w (%s)", err, firstLine(stderr.String(), ""))
		}
	case <-ctx.Done():
		_ = killProcessGroup(cmd.Process.Pid)
		<-done
		return ctx.Err()
	}
	if stdout.Len() > maxWorkerOutput {
		return errors.New("automix: worker response too large")
	}
	if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), out); err != nil {
		return fmt.Errorf("automix: worker response invalid: %w: %s", err, firstLine(stdout.String(), ""))
	}
	return nil
}

func runSimple(ctx context.Context, py string, args []string, dir string) (string, error) {
	cmd := exec.Command(py, args...) //nolint:gosec // explicit preflight interpreter
	cmd.Dir = dir
	cmd.Env = workerEnv()
	setProcessGroup(cmd)
	var stdout, stderr boundedBuffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return "", err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			return stdout.String(), fmt.Errorf("probe: %w: %s", err, firstLine(stderr.String(), ""))
		}
	case <-ctx.Done():
		_ = killProcessGroup(cmd.Process.Pid)
		<-done
		return "", ctx.Err()
	}
	return stdout.String(), nil
}

type boundedBuffer struct{ buf bytes.Buffer }

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if b.buf.Len()+len(p) > maxWorkerOutput {
		room := max(0, maxWorkerOutput-b.buf.Len())
		_, _ = b.buf.Write(p[:room])
		return len(p), nil
	}
	return b.buf.Write(p)
}

func (b *boundedBuffer) Len() int      { return b.buf.Len() }
func (b *boundedBuffer) Bytes() []byte { return b.buf.Bytes() }
func (b *boundedBuffer) String() string {
	return b.buf.String()
}

func firstLine(errText, out string) string {
	for _, s := range []string{out, errText} {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if i := strings.IndexByte(s, '\n'); i >= 0 {
			s = s[:i]
		}
		if len(s) > 200 {
			s = s[:200]
		}
		return s
	}
	return "unknown worker failure"
}

func parseWAV(data []byte) (rate, frames int, err error) {
	if len(data) < 44 || string(data[:4]) != "RIFF" || string(data[8:12]) != "WAVE" {
		return 0, 0, errors.New("not a RIFF/WAVE file")
	}
	pos := 12
	var fmtFound, dataFound bool
	for pos+8 <= len(data) {
		kind := string(data[pos : pos+4])
		size := int(uint32(data[pos+4]) | uint32(data[pos+5])<<8 | uint32(data[pos+6])<<16 | uint32(data[pos+7])<<24)
		body := pos + 8
		if size < 0 || body > len(data) || size > len(data)-body {
			return 0, 0, errors.New("WAV chunk out of bounds")
		}
		switch kind {
		case "fmt ":
			if size < 16 {
				return 0, 0, errors.New("short WAV fmt chunk")
			}
			audioFormat := uint16(data[body]) | uint16(data[body+1])<<8
			channels := uint16(data[body+2]) | uint16(data[body+3])<<8
			rate = int(uint32(data[body+4]) | uint32(data[body+5])<<8 | uint32(data[body+6])<<16 | uint32(data[body+7])<<24)
			bits := uint16(data[body+14]) | uint16(data[body+15])<<8
			if audioFormat != 1 || channels != 2 || bits != 16 {
				return 0, 0, errors.New("WAV must be stereo PCM s16le")
			}
			fmtFound = true
		case "data":
			if size%4 != 0 {
				return 0, 0, errors.New("WAV data chunk is not frame aligned")
			}
			frames = size / 4
			dataFound = true
		}
		next := body + size
		if size%2 == 1 {
			next++
		}
		if next <= pos {
			return 0, 0, errors.New("invalid WAV chunk size")
		}
		pos = next
	}
	if !fmtFound || !dataFound {
		return 0, 0, errors.New("WAV missing fmt or data chunk")
	}
	return rate, frames, nil
}

var _ io.Writer = (*boundedBuffer)(nil)
