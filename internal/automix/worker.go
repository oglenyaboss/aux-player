package automix

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"
)

//go:embed automix_worker.py
var workerFS embed.FS

const (
	workerScriptName  = "automix_worker.py"
	maxWorkerOutput   = 1 << 20
	maxWorkerRequest  = 1 << 20
	maxPathString     = 4096
	maxIdentityString = 128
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
func Preflight() Availability { return PreflightContext(context.Background()) }

func PreflightContext(parent context.Context) Availability {
	if err := parent.Err(); err != nil {
		return Availability{Reason: err.Error()}
	}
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
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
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
		if _, err := resolveCheckpoint(item.env); err != nil {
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
		if len(v) > maxPathString {
			return "", errors.New("AUX_AUTOMIX_PYTHON path too long")
		}
		abs, err := filepath.Abs(v)
		if err != nil {
			return "", err
		}
		info, err := os.Stat(abs) //nolint:gosec // explicit interpreter path
		if err != nil || !info.Mode().IsRegular() {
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

func resolveCheckpoint(env string) (string, error) {
	v := os.Getenv(env)
	if v == "" {
		return "", fmt.Errorf("missing local checkpoint: %s", env)
	}
	if len(v) > maxPathString {
		return "", fmt.Errorf("checkpoint path too long: %s", env)
	}
	abs, err := filepath.Abs(v)
	if err != nil {
		return "", err
	}
	info, err := os.Lstat(abs) //nolint:gosec // explicit offline checkpoint path
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Size() == 0 {
		return "", fmt.Errorf("checkpoint is not a readable local file: %s", env)
	}
	return abs, nil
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

func validateWorkerRequest(req workerRequest) error {
	if req.Mode != "plan" && req.Mode != "bridge" && req.Mode != "full" {
		return errors.New("automix: invalid worker mode")
	}
	for _, s := range []string{req.A.CatalogID, req.A.Rendition, req.B.CatalogID, req.B.Rendition} {
		if len(s) > maxIdentityString {
			return errors.New("automix: worker identity too long")
		}
	}
	if len(req.History) > maxHistoryEntries {
		return errors.New("automix: history too long")
	}
	for _, r := range req.History {
		if len(r) > maxRecipeString {
			return errors.New("automix: history entry too long")
		}
	}
	for _, s := range []string{req.Workdir, req.APath, req.BPath, req.BridgePath, req.BeatCheckpoint, req.DemucsCheckpoint} {
		if len(s) > maxPathString {
			return errors.New("automix: worker path too long")
		}
	}
	if req.Threads < 2 || req.Threads > 3 {
		return errors.New("automix: invalid worker threads")
	}
	if req.Features != nil {
		if len(req.Features.A) == 0 || len(req.Features.B) == 0 ||
			len(req.Features.A) > maxMetaBytes || len(req.Features.B) > maxMetaBytes {
			return errors.New("automix: worker features out of range")
		}
	}
	return nil
}

func runWorker(ctx context.Context, script, work string, req workerRequest, out *workerResponse) error {
	py, err := interpreter()
	if err != nil {
		return err
	}
	if err := validateWorkerRequest(req); err != nil {
		return err
	}
	input, err := json.Marshal(req) // sizes are bounded before allocation
	if err != nil {
		return err
	}
	if len(input) > maxWorkerRequest {
		return errors.New("automix: worker request too large")
	}
	stdout, stderr, err := runOwned(ctx, py, []string{script}, work, input)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return fmt.Errorf("automix: worker: %w", err)
		}
		return fmt.Errorf("automix: worker exit: %s", firstLine(err.Error(), stderr.String()))
	}
	if stdout.Overflow() {
		return errors.New("automix: worker response too large")
	}
	if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), out); err != nil {
		return fmt.Errorf("automix: worker response invalid: %w: %s", err, firstLine("", stdout.String()))
	}
	return nil
}

func runSimple(ctx context.Context, py string, args []string, dir string) (string, error) {
	stdout, stderr, err := runOwned(ctx, py, args, dir, nil)
	if stdout == nil {
		return "", err
	}
	if err != nil {
		return stdout.String(), fmt.Errorf("probe: %w: %s", err, firstLine("", stderr.String()))
	}
	return stdout.String(), nil
}

type boundedBuffer struct {
	buf      bytes.Buffer
	overflow atomic.Bool
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if b.buf.Len()+len(p) > maxWorkerOutput {
		b.overflow.Store(true)
		room := max(0, maxWorkerOutput-b.buf.Len())
		_, _ = b.buf.Write(p[:room])
		return len(p), nil
	}
	return b.buf.Write(p)
}

func (b *boundedBuffer) Overflow() bool { return b.overflow.Load() }
func (b *boundedBuffer) Len() int       { return b.buf.Len() }
func (b *boundedBuffer) Bytes() []byte  { return b.buf.Bytes() }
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
	riffSize := uint32(data[4]) | uint32(data[5])<<8 | uint32(data[6])<<16 | uint32(data[7])<<24
	if uint64(riffSize)+8 != uint64(len(data)) {
		return 0, 0, errors.New("WAV RIFF size mismatch")
	}
	pos := 12
	var fmtFound, dataFound bool
	for pos < len(data) {
		if pos+8 > len(data) {
			return 0, 0, errors.New("WAV chunk header out of bounds")
		}
		kind := string(data[pos : pos+4])
		if kind != "fmt " && kind != "data" {
			return 0, 0, errors.New("unsupported WAV chunk: " + kind)
		}
		if (kind == "fmt " && fmtFound) || (kind == "data" && dataFound) {
			return 0, 0, errors.New("duplicate WAV chunk: " + kind)
		}
		size := uint32(data[pos+4]) | uint32(data[pos+5])<<8 | uint32(data[pos+6])<<16 | uint32(data[pos+7])<<24
		body := pos + 8
		if uint64(size) > uint64(len(data)-body) { //nolint:gosec // chunk bounds are checked against bounded input
			return 0, 0, errors.New("WAV chunk out of bounds")
		}
		if (size&1) == 1 && body+int(size) == len(data) {
			return 0, 0, errors.New("WAV chunk padding out of bounds")
		}
		switch kind {
		case "fmt ":
			if size != 16 {
				return 0, 0, errors.New("unsupported WAV fmt chunk")
			}
			audioFormat := uint16(data[body]) | uint16(data[body+1])<<8
			channels := uint16(data[body+2]) | uint16(data[body+3])<<8
			rate = int(uint32(data[body+4]) | uint32(data[body+5])<<8 | uint32(data[body+6])<<16 | uint32(data[body+7])<<24)
			byteRate := uint32(data[body+8]) | uint32(data[body+9])<<8 | uint32(data[body+10])<<16 | uint32(data[body+11])<<24
			blockAlign := uint16(data[body+12]) | uint16(data[body+13])<<8
			bits := uint16(data[body+14]) | uint16(data[body+15])<<8
			if audioFormat != 1 || channels != 2 || bits != 16 || blockAlign != 4 || byteRate != uint32(rate*4) { //nolint:gosec // WAV header values are bounded
				return 0, 0, errors.New("WAV must be stereo PCM s16le")
			}
			fmtFound = true
		case "data":
			if !fmtFound || size%4 != 0 {
				return 0, 0, errors.New("WAV data chunk is not frame aligned")
			}
			frames = int(size / 4)
			dataFound = true
		}
		pos = body + int(size) + int(size&1)
	}
	if !fmtFound || !dataFound {
		return 0, 0, errors.New("WAV missing fmt or data chunk")
	}
	return rate, frames, nil
}
