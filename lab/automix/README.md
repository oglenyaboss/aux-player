# AutoMix listening lab

## Listen to a real queue boundary (Linux)

From the repository root, use a signed-in AUX installation with its existing
CDM, `mpv`, `ffmpeg`, `rubberband` and the [worker environment](../../internal/automix/README.md).
Pass two different Apple Music **song IDs** (the `i` parameter of an album
link), not album IDs or preview URLs. For example, Baby Pluto → Gimme the Loot:

```sh
go run ./lab/automix 1501843466 1446761394
```

The command prepares the same playable windows as the Linux player: the last
28 seconds of A and the first 28 seconds of B, or less for short tracks.
It requires matching native rates of 44.1 or 48 kHz. After analysis, it plays
these windows through `mpv` in order with one shared gain and no preview fallback:

1. **Original** — all of A's tail followed immediately by B from sample zero.
2. **Player** — the current worker with empty recipe history, including its
   actual bridge and B continuation. A refused bridge is labeled and plays
   gapless. This tests the DSP, not the live queue's scheduling deadline.
3. **Grid** — experimental. Use nearby regular 4/4 bars and vocal energy as
   phrase clues. For a pickup, line up B's downbeat with A's exit. If B
   starts on a downbeat, the overlap can instead begin on A's downbeat and
   last one B bar. During the overlap, crossfade drums and accompaniment
   while switching vocals and bass. Always start B at sample zero, without
   stretching. If the grid is unreliable or
   the tempos are incompatible, the command reports that instead of forcing a blend.

The printed SVG path shows drum, vocal and bass levels, beats, downbeats and
cues in **source seconds**. B entry is the first source sample used; resume
is where playback continues after the bridge. The grid anchor marks the
end of the overlap, not a skip. Only the chart is retained.
Audio stays in memory or a private `/dev/shm` workspace removed on return,
error or interruption. Use Ctrl-C to stop.

## Offline comparison with local files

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

## Blind comparison with DJ transitions

Use the same environment and two local files as above. Pick a pair with
steady drums and similar tempos. Try an instrumental outro first.

```sh
out=$(mktemp -d)/blind
"${AUX_AUTOMIX_PYTHON:-python3}" -B lab/automix/compare.py --decks A.wav B.wav "$out" &&
  mpv --no-video --gapless-audio=no "$out"/*.wav
```

Rank the numbered excerpts before reading `"$out/key.json"`. Listen for a
missing kick, a cut word, or two bass lines fighting. The key gives the
recipe and bridge length in frames at 44.1 kHz. The order changes on each
run. All excerpts use the same gain, reduced only if the loudest sample
would exceed 0.95. Each has up to four seconds of context on either side.
Only the excerpts and key remain in the private output directory.

This mode compares the current player (`player:gapless` if the worker
refuses the bridge) with each eligible transition instead of the reference:

- `drum_swap` brings in B's drums for one bar under A, then hands off
  the backing over the last beat.
- `slam_cut` cuts on a downbeat with a 9 ms fade on each side when B
  starts immediately, or a 9 ms crossfade before the hit when possible.
- `bass_swap` blends the backing over two bars and trades bass in 60 ms
  at the middle downbeat.

Unlike Grid, these experiments may cue B up to six seconds in and end A
up to twelve seconds early. They require two regular 4/4 bars on both
sides. Blends allow at most 45 ms of drift on any beat. There is no time
stretch. Stem levels help avoid cutting a vocal or mixing into a quiet
bar, but cannot identify complete lyrics or compatible keys. If nothing
qualifies, the tool exits nonzero without creating the output directory.
No player setting or live transition changes.

Run the lab tests with the worker interpreter and `ffmpeg` on `PATH`:

```sh
"${AUX_AUTOMIX_PYTHON:-python3}" -B -m unittest discover -s lab/automix
```

## Manual DJ routines

Use the same worker interpreter, checkpoints and local files as for the
offline comparison. Start with two level-matched excerpts at 120 BPM:

```sh
out=$(mktemp -d)/take
"${AUX_AUTOMIX_PYTHON:-python3}" -B lab/automix/perform.py A.wav B.wav "$out" mashup 16 2 120 &&
  mpv --no-video "$out/mix.wav"
```

The last four arguments are the [routine](../../docs/research/automix-performance.md#arrangements-to-try),
A exit in seconds, B cue in seconds and edit tempo (60–200 BPM). Measure
from the start of **each decoded window**: the last up to 28 seconds of A
and the first up to 28 seconds of B. Leave eight beats before the exit
and eight after the cue. For `mashup`, also leave eight beats of A after
the exit. The example changes the backing at 16 s and hands the vocal
to B at 20 s, when B is six seconds into its window.

The worker separates the stems. You choose the pair, downbeats and
tempo. BPM sets edit lengths, not playback speed. There is no automatic
beat matching, key check or fallback. A missing vocal can mean silence.
The new private directory contains one 44.1 kHz stereo PCM16 WAV from
the start of A's window through the end of B's, with a single gain
reduction if its peak would exceed 0.95. Nothing changes in the player.

## How the default comparison works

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
