# AutoMix A/B listening comparison

Offline tool for two explicit local audio files: the reference DSP
(`docs/research/automix_reference.py`) and the player worker
(`internal/automix/automix_worker.py`) run on the same decoded samples,
so the pair can be listened to side by side.

## Invocation

Provision the same local Python packages and checkpoints as the engine,
`ffmpeg` and `rubberband` on `PATH`, and name the checkpoints for the
tool itself in `AUX_AUTOMIX_BEAT_CKPT` and `AUX_AUTOMIX_DEMUCS_CKPT`
(optional `AUX_AUTOMIX_THREADS=2|3`). The script does not read
`AUX_AUTOMIX_PYTHON`; that variable only selects the interpreter in the
shell. Nothing is downloaded. Then:

```sh
"${AUX_AUTOMIX_PYTHON:-python3}" -B lab/automix/compare.py A.wav B.wav /tmp/ab-out
```

The output directory must not already exist. On success it contains
`reference.wav` and `player.wav`: stereo 44.1 kHz excerpts of up to 4 s
of dry audio before the transition, the transition, and up to 4 s after
(clamped at the window edges). For each variant written, the tool
prints the recipe, the transition duration (bridge frames only), the
excerpt duration, and the excerpt peak.

## How it works

Each input must be an existing local file; it is passed to `ffmpeg` as
an absolute path with `-nostdin` and `-protocol_whitelist file`, and
decoded sequentially to raw 44.1 kHz stereo s16le on stdout: only the
trailing up-to-28 s of the first file (the last 1234800 frames, kept
in a bounded in-memory buffer whatever the container duration says)
and the first up-to-28 s head of the second (`-t 28`, likewise capped)
are retained and written as WAV into a private temporary directory.
The worker runs in full mode on those files; a thin wrapper captures
its `analyze_heavy` features and stems,
and the same samples are adapted to
`reference.choose_and_render_transition`.

After the reference transition, B continues at the gain the reference
returned for B inside the bridge (`gb`); continuing B at unity would
add an artificial jump, because the reference scales B to match A while
the player worker's bridge hands back to unscaled B. The reference
excerpt gets its `stereo_limit`; nothing is normalized or otherwise
processed. No stems, decoded sources or bridge files are persisted —
the temporary directory is removed on every exit path.

## Limitations

- This compares the two DSPs on shared 28 s windows only. It is not a
  full-track reference analysis: the reference still picks its own exit
  and entry/drop points, but only within these windows — its window
  ends are treated as track ends, and no material outside the windows
  is seen. Beat grid, stems and estimated intro come from the worker's
  windowed analysis, not from the reference's full-track analysis.
- If the worker refuses a transition (for example an unsafe boundary),
  that is reported, `reference.wav` is still written when possible, and
  the tool exits non-zero.
- Inputs must be existing local files; network URLs are rejected before
  any subprocess runs. There is no network use and no configuration
  beyond the checkpoint environment variables above.
