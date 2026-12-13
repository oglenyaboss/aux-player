# AUX AutoMix Engine — Verified Prototype Spec & Implementation Blueprint

Status: **Audio design & transition rules owner-approved** (`v2`–`v14b` listening iterations + two skeptic DSP audits; handoff epic `#37`–`#42` audited by `sk-epic`). Ready for Phase 2: windowed CPU optimization and Linux `browserless` integration into `aux-player`.

Base commit for all repo citations below: `f8521e3be3e39f066c06472f2886292ed268bb7c`.

Related research:
- [ai-dj-transitions.md](ai-dj-transitions.md) — commercial AutoMix/DJ architectures & open-source models
- [dj-transition-engine.md](dj-transition-engine.md) — pro DJ transition taxonomy, cueing rules, `all-in-one-infer` on Linux arm64 CPU
- [automix_reference.py](automix_reference.py) — standalone, audited Python reference engine (5+1 recipes, zero hardcoded timestamps)

---

## 1. Core Philosophy & Owner-Validated Taste Laws

Derived from 14 listening iterations on Leonid's real Apple Music hip-hop/trap/R&B/electronic library (`Metro Boomin`, `21 Savage`, `Don Toliver`, `Travis Scott`, `Yeat`, `The Weeknd`, `Tame Impala`, `Fred again..`):

1. **Decisive DJ gestures over timid fades.** Plain crossfades, quiet ambient overlaps (`tail_under_intro`), subtle 150 Hz bass loans, tiny percussion clicks, and static reverb pads consistently failed listening tests. Every transition must either commit to a clear, unmistakable musical gesture OR do an honest `clean_segue` ("better do nothing than force a bad wow-effect").
2. **Respect the song's real ending (never chop 20–50s off a track).** Cue-out lives strictly inside the **final ~18 seconds** before natural EOF (trimming only genuine dead/dying fade-out, never dropping a final chorus/verse).
3. **Never steal track B's intro in vain (ironclad intro boundary rule):**
   - **Resets & vocal bridges (`vinyl_brake_platter`, `echo_out_djm`, `acapella_smooth_bed`, `clean_segue`):** **ALWAYS enter track B at `0.0s`** (trimming only digital silence). Cutting a 14–27s intro only to stop A and start B feels broken.
   - **Tension/beat-locked drop gestures (`airgap_drop`, `hpf_svf_wash`):** May skip at most **`max_b_skip <= 8.0s`** (a short lead-in up to the first live beat/drop, e.g. `4.25s` on *Let It Happen* or `5.7s` on *Topia Twins*) — **never** jump 20–30s deep into track B (`27.3s` on *Let It Happen* and `27.0s` on *DELRESTO* failed).
4. **Wall-clock timing, quantized to musical beats.** Perceived suspense lives in real seconds, not raw beat counts:
   - `airgap_drop` sweet spot: **1.0–1.45 s** (2 B-beats at `< 115 BPM`, 3 B-beats at `>= 115 BPM`).
   - `vinyl_brake_platter` sweet spot: **1.85–2.45 s** (3 A-beats at `< 95 BPM`, 4–5 A-beats at `115–135 BPM`) + `110 ms` crisp breath.
   - `hpf_svf_wash` sweet spot: **2.4–3.9 s** (1 bar at `<= 108 BPM`, 2 bars at `> 108 BPM`).
5. **Anti-repeat cooldown.** Penalize recently used gestures proportionally to recency (`24.0 / dist` for `dist <= 4`) so a set never repeats the same gesture back-to-back when another eligible recipe exists.
6. **Transition-aware queue ordering (`vibeai`).** Beat-locked `airgap_drop` / `hpf_svf_wash` require compatible BPMs (`1:1`, `2:1`, `1:2` within `<= 7.5%`). Feeding BPM + energy into `internal/vibeai/` lets the picker cluster compatible-BPM tracks for continuous-groove runs and use resets into `0.0s` when intentionally shifting vibe.

---

## 2. The Approved 5 + 1 Recipe Arsenal

| # | Recipe | When Eligible | Key DSP & Timing Contract |
|---|---|---|---|
| 1 | `airgap_drop` | BPM compatible (`<= 7.5%`, 1:1 / 2:1 / 1:2), B has `<= 8s` intro before `t_drop` with `>= nb/2` lead-in bars, NOT heavy-bass→airy drop | Beat-locked `4`/`8` bar overlap (`rubberband -q -3` with `-6 dB` pre-attenuation / `+6 dB` restore). `mid` (full B drop) lands **directly on `t_drop`**. B drums tease under A vocals+other; dry rhythm cuts `1.0–1.45s` before `mid` with continuous running echo (`2` beats pre-send) → full B slams on `mid`. |
| 2 | `vinyl_brake_platter` | Any BPM/key; A has active rhythm (`> -24 dBFS`) | **True `1.0× → 0` platter deceleration** (NO endpoint renormalization that accelerates start to `2.24×`!): `speed = max(0.015, (1 - t^1.15)^1.45)`, `pos = cumsum(speed) - speed[0]`, progressive LPF `12 kHz → 480 Hz`, `1.85–2.45s` quantized to A-beats + `110 ms` breath → **B from `0.0s`**. |
| 3 | `acapella_smooth_bed` | A ends with active vocal phrase (`> -21 dBFS`) with detected vocal release; B opens at `0.0s` with instrumental `other` (`> -28 dBFS`) and low initial vocals (`< -24 dBFS`) | Causal SVF HPF pulls A's bed out over `1.5` beats exposing `2.4–3.4s` of dry vocal + subtle running echo. Over the last `2` real local beats of B (`1.0–1.6s`), B's HPF-160Hz `other` blooms underneath A's vocal release (`<= 6 dB` step at handoff!), then full B drums/bass/vocals bloom over the next `2` B-beats. **B from `0.0s`**. |
| 4 | `echo_out_djm` | Any BPM/key; A has active rhythm or vocal (`> -22 dBFS`) | **Continuous DJM-style send starting 2 local beats BEFORE dry cut** (ramp `0→1` on beat 1, hold beat 2) into a running stereo tempo delay (`½`-beat tap, `feedback=0.56`, `cross=0.24`, **250–5000 Hz damping INSIDE the feedback loop**). Dry A + send close over `12 ms` on exact bar; uninterrupted echo bounces `1.0–1.6s` (2–3 A-beats); **B's measured audible attack** (`first_audible_offset`) lands on the beat from **`0.0s`**; echo ramps smoothly down over `1.4` B-beats. |
| 5 | `hpf_svf_wash` | A has strong bass (`> -14.5 dBFS`); B has real low-end drop (`> -14.0 dBFS`) at `t_drop <= 8.0s`; preferred over `airgap_drop` on heavy-bass A → airier B | **Causal 2-pole State-Variable HPF** warmed on previous beat (zero splice click!), log sweep `35 Hz → 180 Hz → 1150 Hz` with resonance `Q = 0.80 → 1.05` over `1` bar (`<= 108 BPM`) or `2` bars (`> 108 BPM`, `2.4–3.9s`). Continuous `½`-beat echo wash during second half of sweep; dry closes on penultimate beat; wash fills final beat; B's measured attack slams on beat 1. |
| 6 | `clean_segue` | Honest fallback when no gesture passes its quality gates (or analysis/render fails or misses deadline) | `30 ms` cosine fade at A natural end + `120 ms` breath + `6 ms` de-click fade into **B from `0.0s`**. |

### Explicitly Retired Recipes (Do Not Re-Introduce)
- `backspin` (owner rejected even after click/aliasing fixes)
- `stutter_gate_drop` (robotic on hip-hop vocals)
- `bass_swap_tease` / `bass_loan_tease` (off-key on key clashes; inaudible sub-rumble on normal speakers)
- `percussion_turnaround`, `freeze_sustain`, `tail_under_intro` (too timid / lifeless)

### Mandatory DSP Invariants (From Skeptic Audits)
- **Headroom & Peak QA:** Stereo-linked linear headroom limit `ceiling = 0.84` (`-1.5 dBFS`) before lossy encoding so decoded MP3/AAC inter-sample peaks stay `< 0.95`. Never apply `tanh` waveshaping to dry audio.
- **Exact Dry Reconstruction:** Add `dry - (drums + bass + other + vocals)` residual back into `other` so sum of stems equals bit-accurate dry audio (prevents phase cancellation at splice points).
- **Local Beat Clock:** Compute `local_beat_sec` from median of last 4 adjacent JSON beat intervals — never clamp BPM to `>= 70` (breaks 67 BPM tracks like *Kryptonite*).
- **Audible Attack Compensation:** Measure `first_audible_offset` (`-26 dBFS` in 5ms windows) on B so B's real attack lands on the beat rather than empty encoder pre-roll.

---

## 3. Phase 2: Windowed CPU Optimization, Privacy & Playback Contract

In offline prototypes, full-track `allin1_infer` + `htdemucs` took ~2 min/track on CPU because Demucs separated the entire 3.5–7.5 minute song.

For live `aux-player` playback, we NEVER need stems for the middle of the song:
- **Windowed extraction:** Slice ONLY the **last 28 seconds of A** (`[dur_A - 28s, dur_A]`) and **first 28 seconds of B** (`[0, 28s]`), using a bounded manifest-driven segment extraction API independent of foreground playback.
- **Measured arm64 CPU baseline & SLO (`sk-epic`):** On native Linux arm64 (M1 Max, `nice -n 19`, 2 PyTorch threads, local `htdemucs` `955717e8`), separating two 28s stereo 44.1 kHz windows took **38.09s** (`0.85s` init + `18.61s + 18.61s`) before beat tracking and bridge render. Wave 0 (`#38`) starts with a timed feasibility benchmark (comparing 16s vs 24s vs 28s windows and faster CPU paths) targeting a **`<= 45s` cold-cache SLO** (well inside a normal 2–4 min track) and **`< 0.5s` warm metadata lookup plus recipe planning**. The warm measurement is explicitly **not** a re-render or a renewed analysis of audio:
  it reads versioned JSON features and runs the same selector as a fresh plan.
- **Privacy & cache retention:** `internal/player/browserless/segcache.go:17` guarantees ciphertext-only disk caching for Apple audio. AutoMix therefore persists **only compact, versioned non-audio metadata** (BPM, beats/downbeats, energy, intro/outro markers JSON) under `~/.cache/aux/automix/` (or configured cache dir). Demucs stems and rendered bridges live strictly in private transient temp directories and are deleted on completion, cancel, and startup cleanup.
- **Hard commit deadline & graceful fallback:** The playback commit deadline is independent of the benchmark SLO. `StreamServer` (`handleStream`) must enforce an **explicit commit point** before the HTTP sink reader passes `a_bridge_start` (with bounded read-ahead or an early prepared bounded URI, and an immutable plan/generation once committed). If no bridge is committed before that point (or worker fails/is unavailable), play unmodified track A + normal gapless `SetNextURI` for B with zero wait and zero audio glitch.
- **Wire format, priming & unity joins:** Specify wire codec/profile and compensate the `2112`-frame AAC priming trim (`internal/player/gst/player.go:560–565`) at both joins. Bridge ends must match unprocessed A/B boundary gains (or carry explicit gain ramps) so resuming unscaled B never steps in loudness. `#38` tests private stereo PCM s16le WAV only (decoded-back WAV peak, no AAC claims); wire codec and priming remain `#41`/`#42`.

### Phase 2 shipped shape (`#38`)

- `internal/automix/` validates bounded PCM inputs, writes read-only versioned metadata under the caller's cache dir, owns the private workspace and subprocess lifecycle, and exposes `Preflight`, `ReadCachedMeta`, `PlanCached` and `PlanAndRender`. `automix_worker.py` is Go-owned, embedded with `go:embed`, and contains one selector plus all six renderers; model loading and separation happen once per pair, before synthesis. `Preflight` is explicit (#41 owns the one-time readiness check); it is never run implicitly inside a render. A direct render does only bounded local checks and fails before starting a worker when provisioning is invalid. `PlanCached` is a no-model selector over cached metadata. Offline provisioning uses `AUX_AUTOMIX_PYTHON`, `AUX_AUTOMIX_BEAT_CKPT`, `AUX_AUTOMIX_DEMUCS_CKPT` and `AUX_AUTOMIX_THREADS` (2 or 3); relative checkpoint paths are resolved before the worker cwd change and loaded from verified regular local bytes with no URL fallback. No path is baked into the repo and no download is attempted. See `internal/automix/README.md` for the reproducible 28 s-pair benchmark.
- Producer windows are at most 28 s per side, at 44100 or 48000 Hz with matching rates. Model inference uses 44.1 kHz only when the checkpoint requires it, then maps beats/stems back before rendering. Cache files are keyed by `(catalog_id, rendition, tail|head)`, contain only compact non-audio JSON, and are replaced by same-directory atomic rename with `0600` permissions.
- The worker measures tail rhythm and vocals at the proposed musical exit before choosing a recipe. A `clean_segue` still renders at natural EOF. Window-local cueing clamps the A exit to `[dur - 18s, dur]` on every path before scoring: sparse grids fall back to the bounded natural EOF rather than the reference's unrestricted `argmin`. Reset/vocal recipes enter B at `0`; drop recipes cap `t_drop <= 8s`, use the real intro/drop downbeat, and use three B beats at `>= 115 BPM` (two below). Beat count and wall-clock eligibility are separate gates: three beats at 115 BPM (1.565 s) and two bars at 120 BPM (4.0 s) are outside §1's approved ranges, so that recipe is rejected in favour of another eligible one; 125 BPM three beats (1.44 s) and 128 BPM two bars (3.75 s) qualify. HPF uses actual bar durations and one bar at `<= 108 BPM`, two above, and requires a `<= 7.5%` 1:1/2:1/1:2 ratio. No BPM is clamped upward. Recent played recipes receive the proportional `24.0 / dist` penalty.
- The public `Plan` is informational (recipe, gain, tempo, beats, gap and candidates); it carries no provisional sample positions. `TransitionResult`'s measured source intervals are the only splice contract. Cached metadata is strictly typed and allowlisted, bounded before allocation, matched to both request identities before either entry is published, and `ReadCachedMeta` ranks usable BPM ahead of head/rendition preference. `TrackMeta.Energy` is dBFS.
- Boundary and headroom law: a stereo-linked `0.84` ceiling is applied to the bridge, GainB is capped at `+4 dB`, and the last part of the bridge ramps back to unmodified B before `BResumeSample`. If a transient exceeds the ceiling at a splice, the worker can include up to one extra second of contiguous A before the effect or B after it. This moves the PCM boundary, not the musical cue. The new edge needs 20 ms of safe stereo audio plus 10 ms after the B handoff. If no safe edge exists, the worker refuses the transition. The exact dry residual is folded back into `other` before filtering; the SVF is warmed on preceding audio; the DJM echo damping is inside the feedback loop with a continuous two-beat pre-cut send.

---

## 4. Verified `aux-player` Integration Seams (`f8521e3`)

- **First shipped platform scope:** `cmd/root_linux.go:11` dispatches Linux to `browserless`; `cmd/root_chrome.go:14` dispatches macOS and Windows to Chrome/CDP, and `cmd/root.go:121` constructs a separate local-file player. Epic `#37` ships **Linux `browserless`** first and gates Settings, UI indicator, and `vibeai` hints on backend capability (leaving local/CDP/demo untouched).
- **Player & prefetch seam:** `internal/player/browserless/player.go:42-49` (`preparedNext`), `:170-187` (`OnEOS` — note `:183` ignores EOS >5s early), `:248` (`pollPosition`), `:269-288` (`nextCandidateLocked`), `:289-341` (`handleStreamStart`), `:464-529` (`scheduleNextPrefetch` → `p.sink.SetNextURI`), `:644` (prefetch triggered right after play starts), `:708-776` (`Next()` consuming `nextPrep`), `:825-839` (`Seek`), `:1157-1169` (`Close`).
- **Decrypted loopback stream:** `internal/player/browserless/streamer.go:129-131` (`PrepareTrack`), `:233-244,285-289` (manifest segment ranges/durations), `:326` (`http://127.0.0.1:%d/stream/%s/%s.aac`), `:353` (`start_seg`/`t` segment-granularity seek), `:360,447-483` (`handleStream` eager segment write loop), `:501-585` (in-memory CDM segment decryption), `mp4/decryptor.go:357-360` (per-AU ADTS emission).
- **Audio sinks:** Linux uses GStreamer `playbin3` with `about-to-finish` and `start_seg=` URI classification for `2112`-frame AAC priming trim (`internal/player/gst/player.go:217-218,560-565,616,780-783,1027-1029`). Native Darwin/Windows sinks also consume `SetNextURI` and trim `2112` priming frames (`sink_darwin.cpp:601,669-687`, `sink_windows.cpp:42-45,309-332`), though macOS/Windows currently ship via Chrome/CDP (`cmd/root_chrome.go:14`).
- **TUI queue & `vibeai` bridge:** `internal/tui/model.go:49` (`queueTracks`), `internal/tui/vibeai.go:302-323` (engine lifecycle), `:520,731-742` (`autoplayID` early start), `:750-848` (`vibeAIHandoff`, `vibeAIStreamTick`, `vibeAIStreamAhead = 1`), `:912-1047` (`vibeAIPlay`, `vibeAIAppend`, `vibeAIProviderTracks`).
- **Picker agent:** `internal/vibeai/engine.go:36-40` (`Track` struct — no BPM/key/energy yet, tracked in `#5`), `internal/vibeai/search.go:46` (pre-selection candidate formatting), `internal/vibeai/prompt.go:27` (playlist arc ordering), `internal/vibeai/agent.go:917,1006` (`submitCandidates` / accepted names).
- **Config & Settings UI:** `internal/config/config.go:13-57,76,108-210` (`*bool` toggle pattern like `DiscordRPC` / `VibeEggs`), `internal/stage/settings.go:181-200,302-330`, `internal/tui/stage.go:349-362` (`s.host.discord(on)` live toggle pattern), `internal/tui/stage_settings_test.go:428-452`.
- **Note on CDM discovery:** `internal/player/browserless/cdm_finder.go:15-24` picks the newest `libwidevinecdm.so` by mtime; `AUX_CDM_PATH` overrides it.

## 5. Live listening gate (`#42`)

1. On Linux, run the browserless build with an already authorized Apple Music account and the local worker/checkpoints described in [`internal/automix/README.md`](../../internal/automix/README.md). Use the normal audio output, not `AUX_NULL_AUDIO`. Confirm Settings shows AutoMix as ready and that it starts off on a fresh config.
2. With AutoMix on, let a three-track queue advance naturally. Listen for chopped vocals, a click or level step at either join, a swallowed intro, or a pause while a bridge renders. Compare a tempo-matched pair and an intentional tempo reset against the `v14b` recipe behavior above.
3. With the mode on, try Next and Seek during ordinary playback and during a bridge. Turn AutoMix off in Settings and confirm the next uncommitted pair plays ordinary gapless. A transition that already selected its input may finish; disabling must not cut or replay it.
4. Run `aux --debug --no-update` for diagnostics. Filter the debug log for `[automix]` and match playback events by `gen`: `render_done` gives the recipe and elapsed, window and worker timings; `publish` is only a proposed bridge, `commit` means the sink accepted it, and `present` marks the actual join. `fallback` and `render_fail` use stable reason codes; `fallback reason=arm_failed class=...` names the specific preparation cause, while `fallback reason=not_armed` records only the ordinary playback path. Older logs without `class` cannot distinguish preparation failures. At `stage=render`, `peak_a`, `peak_b` and `peak_limited` distinguish unsafe input edges from a post-limit peak; `infeasible` means no usable bridge and `worker_error` a different worker failure. `picker` reports cached hint hits, misses and lookup time; it does not time the separate cached recipe planner.
5. Record architecture, revisions, track pairs, audible failures (if any), and the background-render and cached-plan timings on `#37`. The limits are `<= 45s` and `< 0.5s` respectively; a cache hit is not a render. Do not include tokens, media URLs, or audio files. A null-sink run or an offline synthetic benchmark is not owner listening sign-off.
