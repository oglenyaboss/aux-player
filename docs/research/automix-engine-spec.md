# AUX AutoMix Engine — Verified Prototype Spec & Implementation Blueprint

Status: **Audio design & transition rules owner-approved** (`v2`–`v14b` listening iterations + two skeptic DSP audits). Ready for Phase 2: windowed CPU optimization and integration into `aux-player`.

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

## 3. Phase 2: Windowed CPU Optimization Target

In offline prototypes, full-track `allin1_infer` + `htdemucs` took ~2 min/track on CPU because Demucs separated the entire 3.5–7.5 minute song.

For live `aux-player` playback, we NEVER need stems for the middle of the song:
- **Windowed extraction:** Slice ONLY the **last 28 seconds of A** (`[dur_A - 28s, dur_A]`) and **first 28 seconds of B** (`[0, 28s]`).
- **Windowed Demucs (`htdemucs`):** Separating 28s + 28s = 56s of audio on 2–3 CPU threads (`nice -n 19`) takes **~10–14 seconds total** — well inside the 2–4 minutes while track A is playing!
- **Lightweight beat/downbeat/intro detection on the 28s windows:** Run beat tracking (`beat_this` / `allin1_infer` or lightweight onset/beat tracker) on the 28s windows (takes ~1–2s), plus disk cache in `~/.cache/aux/automix/<track_id>/` so replayed tracks are instant (`< 0.5s` render!).
- **Hard deadline & graceful fallback:** If the background render isn't ready `20s` before A's end (e.g., user skips rapidly or short track), fall back silently to normal gapless `SetNextURI`.

---

## 4. Verified `aux-player` Integration Seams (`f8521e3`)

- **Player & prefetch seam:** `internal/player/browserless/player.go:42-49` (`preparedNext`), `:170-187` (`OnEOS` → `Next()`), `:269-288` (`nextCandidateLocked`), `:464-529` (`scheduleNextPrefetch` → `p.sink.SetNextURI`), `:644` (prefetch triggered right after play starts), `:708-776` (`Next()`).
- **Decrypted loopback stream:** `internal/player/browserless/streamer.go:129-131` (`PrepareTrack`), `:326` (`http://127.0.0.1:%d/stream/%s/%s.aac`), `:360` (`handleStream`), `:501-585` (in-memory CDM segment decryption).
- **Audio sinks:** Linux uses GStreamer `playbin3` with `about-to-finish` (`internal/player/gst/player.go:616,780-783,1027-1029`); macOS uses Core Audio and Windows uses Media Foundation (`internal/player/browserless/sink_e2e_test.go:24`, `sink_windows.cpp:7`). Implementing the splice in the loopback stream or via a pre-rendered bridge URI keeps Linux/macOS/Windows unified.
- **TUI queue & `vibeai` bridge:** `internal/tui/model.go:49` (`queueTracks`), `internal/tui/vibeai.go:750-848` (`vibeAIHandoff`, `vibeAIStreamTick`, `vibeAIStreamAhead = 1`), `:912-1047` (`vibeAIPlay`, `vibeAIAppend`, `vibeAIProviderTracks`).
- **Picker agent:** `internal/vibeai/engine.go:36-40` (`Track` struct — no BPM/key/energy yet, tracked in `#5`), `internal/vibeai/prompt.go:27` (playlist arc ordering), `internal/vibeai/agent.go:917` (`submitCandidates`).
- **Config & Settings UI:** `internal/config/config.go:13-57,76,108-210` (`*bool` toggle pattern like `DiscordRPC` / `VibeEggs`), `internal/tui/settings.go:99`, `internal/tui/stage.go:349-362`.
- **Note on CDM discovery:** `internal/player/browserless/cdm_finder.go:15-24` picks the newest `libwidevinecdm.so` by mtime; `AUX_CDM_PATH` overrides it.
