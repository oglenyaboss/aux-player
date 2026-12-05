# AutoMix engine

Linux-only, offline worker for `#38`. The Go package owns validation, cache I/O,
subprocess lifecycle and result cleanup; `automix_worker.py` is embedded with
`go:embed` and contains the single selector and all six DSP recipes.

## Offline provisioning

No network access is used. Provide an interpreter and explicit local checkpoints:

```sh
export AUX_AUTOMIX_PYTHON=/path/to/venv/bin/python
export AUX_AUTOMIX_BEAT_CKPT=/path/to/beat_this-small0.ckpt
export AUX_AUTOMIX_DEMUCS_CKPT=/path/to/955717e8-8726e21a.th
export AUX_AUTOMIX_THREADS=3   # 2 or 3
```

`ffmpeg` and `rubberband` must be on `PATH`. `automix.Preflight()` is an explicit,
caller-owned readiness check; a direct render only does bounded local checks and
fails before starting a worker if provisioning is missing or invalid. Relative
checkpoint paths are resolved against the caller's cwd before the worker changes
directory, and the worker loads the checkpoint bytes from that verified regular
local file; a missing or corrupt checkpoint never triggers the loader's URL path.
The worker sets `HF_HUB_OFFLINE=1` and `TRANSFORMERS_OFFLINE=1`; it never downloads
weights. `PlanCached` needs neither checkpoints nor model imports.

Only compact, strictly allowlisted versioned JSON metadata is written to the
caller-supplied cache directory (`Energy` is dBFS, `BPM` is zero when unusable).
The public `Plan` carries recipe and informational metrics only; the authoritative
source intervals are the fields on `TransitionResult`. Go validates the actual
private bridge WAV's format, frames and PCM peak before publishing metadata or
handing ownership to the caller. WAV inputs and the bridge live in a private
`0700` workspace with a validated owner; the owned process group is torn down on
every terminal path and the workspace is removed on success, error and cancellation.

## Benchmark

Set `AUX_AUTOMIX_BENCH_OUT` to an output path, then run:

```sh
go test ./internal/automix/ -run TestBenchmarkOffline28sPair -v -count=1
```

The test generates deterministic 28 s stereo s16le 44.1 kHz fixtures in Go,
renders one pair through `PlanAndRender`, times the shared selector from cache
separately and writes stage timings plus SLO verdicts as JSON. It reports
measurements and never asserts a wall-time race. Rerun it after DSP changes;
stage timings and host load matter more than a single wall-clock number.
