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

`ffmpeg` and `rubberband` must be on `PATH`. `automix.Preflight()` reports a
specific reason when any of these is missing. The worker sets
`HF_HUB_OFFLINE=1` and `TRANSFORMERS_OFFLINE=1`; it never downloads weights.
Only compact versioned JSON metadata is written to the caller-supplied cache
directory. WAV inputs and the bridge live in a private `0700` workspace that is
removed on success, error and cancellation.

## Benchmark

Set `AUX_AUTOMIX_BENCH_OUT` to an output path, then run:

```sh
go test ./internal/automix/ -run TestBenchmarkOffline28sPair -v -count=1
```

The test generates deterministic 28 s stereo s16le 44.1 kHz fixtures in Go,
renders one pair through `PlanAndRender`, times the shared selector from cache
separately and writes stage timings plus SLO verdicts as JSON. It reports
measurements and never asserts a wall-time race.
