# AI DJ and Automatic Seamless Track Transitions

Checked 2026-12-05. Research covers three questions: (1) how commercial streaming services and DJ apps implement AI DJ / automatic transitions, (2) what open-source models and pipelines can be tried today on Google Colab, and (3) what it takes to train or fine-tune a transition model yourself on Colab.

## Executive Summary

| Approach | How it works | Ready to try on Colab today? | Can a solo dev train/fine-tune on Colab? | Audio fidelity & latency |
| --- | --- | --- | --- | --- |
| **Commercial streaming (Spotify / Apple)** | Structural analysis (beats, bars, phrases, key, vocals) + live DSP (time-stretch, beat-match, EQ/volume curves). Not neural audio generation. | Closed / proprietary. | N/A | Native lossless/AAC, real-time inside first-party player. |
| **Modular MIR + Stems + DSP (Hybrid)** | `beat_this` + `allin1` + `CUE-DETR` + `Demucs`/`audio-separator` + `pycrossfade` / Rubber Band (or `automix-engine`, `DJustify`). | **Yes** (T4/L4/A100, MIT/LGPL/GPL mix). | **Yes (Paradigm A)** — train a tiny controller (~≤10 M params) for fader/EQ/cue curves in hours on Colab Pro. | Original lossless audio preserved; offline pre-render or fast local DSP. |
| **Generative audio inpainting / bridging** | Paste Track A's outro + Track B's intro into one buffer, mask the seam, and regenerate the bridge (`Stable Audio 3`, `ACE-Step 1.5`, `VampNet`). | **Yes** — `Stable Audio 3` (`small` on T4, `medium` on L4/A100), `ACE-Step 1.5`, `VampNet`. | **LoRA / adapter only (Paradigm B)** — 16–24 GB VRAM (L4/A100); from-scratch is ~21,600+ A100-h (impossible on Colab). | High but codec/seam artifacts possible; strictly offline pre-render. |

**Key takeaway:** Commercial "AI DJ" transition engines (Apple Music AutoMix, Spotify Automix/Mix, Algoriddim djay Pro) are **structural + DSP**, not generative waveform models. If you want something that sounds clean and predictable first, start with the **modular MIR + Stems + DSP** stack (or train a lightweight Paradigm-A controller on top of it). If you want creative, genre-bridging musical transitions that invent new connecting bars, test **Stable Audio 3** or **ACE-Step 1.5** inpainting on a Colab L4/A100 first — before investing in training data, because **lack of a licensed transition-audio dataset** is the real bottleneck for training, not GPU compute.

---

## 1. How Commercial Platforms and Pro DJ Apps Work

### Spotify
- **Spotify AI DJ is a sequencing + voice commentary layer, not a mixing engine.** Spotify's official explainers name three components: personalization, generative-AI scripts from a Writers' Room, and a Sonantic voice model (Xavier "X" Jernigan). No beatmatching, tempo, key, or DSP mixing is documented for AI DJ ([Spotify Newsroom, 2023-02-22](https://newsroom.spotify.com/2023-02-22/spotify-debuts-a-new-ai-dj-right-in-your-pocket/), [2023-03-08](https://newsroom.spotify.com/2023-03-08/spotify-new-personalized-ai-dj-how-it-works/)).
- **Spotify Automix** is the actual beat-matched transition feature: "Allows beat-matched seamless transitions between songs on select Spotify playlists. Works even on Shuffle" ([Spotify Support](https://support.spotify.com/us/article/tracks-transitions/)). Per-track start/end points are decided by Spotify and cannot be configured by the user; it is unavailable over Spotify Connect ([Spotify Community KB #937](https://community.spotify.com/forum/en/kb/articles/937-automix-overview)).
- **Spotify Mix** (beta Aug 2025, desktop added May 2026) is a playlist transition editor: users choose "Auto" or edit per-transition curves (presets Fade/Rise, volume, EQ, effects) using waveform and beat data; Spotify displays BPM and Camelot key to help users reorder tracks ([Spotify Newsroom, 2025-08-19](https://newsroom.spotify.com/2025-08-19/mix-your-favorite-playlists-seamlessly-by-adding-your-own-transitions/), [2025-09-22](https://newsroom.spotify.com/2025-09-22/mixed-playlists-debut-martin-garrix-pinkpantheress-sofi-tukker/)). Spotify has published no engineering blog detailing Automix/Mix DSP, and does not document whether Mix time-stretches tracks.

### Apple Music
- **Apple Music AutoMix** (announced June 2025, shipped with iOS 26 / macOS 26 in Sep 2025): Apple's official wording states it uses *"AI to analyze audio features, it crafts unique transitions between songs with time stretching and beat matching"* ([Apple Newsroom, 2025-06-10](https://www.apple.com/newsroom/2025/06/apple-services-deliver-powerful-features-and-intelligent-updates-to-users-this-fall/), verbatim quote in [9to5Mac](https://9to5mac.com/2025/06/16/automix-apple-music-ios-26/) and [MBW](https://www.musicbusinessworldwide.com/spotify-launches-custom-playlist-transitions-to-compete-with-apples-automix/)).
- It is **not** an Apple Intelligence feature (runs on iPhone 11+ / all iOS 26 devices, implying on-device DSP/ML or precomputed metadata rather than Foundation Models). It works on playlists and stations, excludes albums by design, often trims intros/outros, and falls back to a plain pause when tracks don't match well ([Cridland ear tests, 2025](https://james.cridland.net/blog/2025/apple-music-auto-mix-examples/), [TapSmart, Oct 2025](https://www.tapsmart.com/tips-and-tricks/apple-music-automix/)).
- **Closest public Apple engineering artifact:** WWDC26 Session 253, **Music Understanding** ([WWDC26/253](https://developer.apple.com/videos/play/wwdc2026/253/), [Apple Docs](https://developer.apple.com/documentation/MusicUnderstanding)) — an on-device framework analyzing key, beat/bar timestamps, 3-level structure (sections → segments → phrases), pace, per-instrument activity, and LUFS, explicitly framed as able to *"drive a dj app"*. Apple has not officially stated whether AutoMix uses it. Separately, static inspection of `MusicKit.framework` revealed private `CloudAudioAnalysis` symbols with `beatsInMilliseconds`, `barsInMilliseconds`, `bpm`, `key`, `vocalActivity`, and `phrases` ([mViz investigation, Sep 2026](https://github.com/iRonJ/mViz/blob/main/Docs/PrivateAudioInvestigation.md)).

### Pro DJ & B2B Automix Engines
- **Algoriddim djay Pro:** Explicitly section-driven ("uses the song sections … start of its first verse") combined with **Fluid Beatgrid** (dynamic per-beat tempo curves), **Crossfader Fusion** (automated filter/effect curves), and real-time **Neural Mix** stems powered by AudioShake ([djay Automix manual](https://help.algoriddim.com/user-manual/djay-pro-mac/mixing/automix), [djay Pro 5 release](https://www.algoriddim.com/press_releases/447-algoriddim-unveils-djay-pro-5-with-next-generation-neural-mix-crossfader-fusion-and-fluid-beatgrid-)).
- **VirtualDJ:** Rule-based single-deck Automix (Smart mode: ~4–8 s intro/outro overlap, ±10% pitch cap, optional beatmatch on fade) with per-pair editable mix points ([VirtualDJ Automix manual](https://virtualdj.com/manuals/virtualdj/interface/browser/sideview/automix.html)).
- **Serato DJ:** No automix by design — sync display only ([Serato Support](https://support.serato.com/hc/en-us/articles/202304934-Can-Serato-DJ-auto-mix-my-songs)).
- **rekordbox:** Analyses BPM/Grid, Key, Phrase, and Vocal ([rekordbox 7.1.0 manual](https://cdn.rekordbox.com/files/20250313121537/rekordbox7.1.0_manual_EN.pdf)); Automix logic itself is undocumented.
- **Pacemaker → Tuned Global AutomixIQ:** B2B automix SDK for streamers; analyses beats, loudness, and vocals and **renders transitions live without saving derivative audio files** to stay clear of derivative-work licensing restrictions ([Pacemaker history](https://pacemaker.net/history), [AutomixIQ](https://www.tunedglobal.com/streaming-services/pacemaker-autmixiq-music-ai-dj)).

### The Streaming-vs-PCM Constraint
First-party apps own both decoder and mixer in one process. Official third-party streaming SDKs block raw PCM access: Spotify Web Playback SDK runs inside an EME iframe with no audio buffers ([Spotify Web Playback SDK](https://developer.spotify.com/documentation/web-playback-sdk)), Spotify also restricted its Audio Features / Audio Analysis Web API endpoints for new apps in Nov 2024 ([Spotify Developer Blog](https://developer.spotify.com/blog/2024-11-27-changes-to-the-web-api)), and Apple's MusicKit exposes no `AVPlayerItem` for `MTAudioProcessingTap` ([mViz investigation](https://github.com/iRonJ/mViz/blob/main/Docs/PrivateAudioInvestigation.md)). Pro DJ apps get catalogue streams through explicit licensing partnerships (e.g. Apple's "DJ with Apple Music", Mar 2025, [MacRumors](https://www.macrumors.com/2025/03/25/dj-with-apple-music/)).

---

## 2. Open-Source Models & Pipelines Ready to Try on Colab

### Dedicated DJ-Transition Systems
There is still **no dedicated end-to-end open model with public weights** that takes two tracks and outputs a finished DJ transition automatically. The landscape:

| Project | Year | Approach | Code | Weights | License | Key caveat |
| --- | --- | --- | --- | --- | --- | --- |
| [**DJtransGAN**](https://github.com/ChenPaulYu/DJtransGAN) ([paper](https://arxiv.org/abs/2110.06525)) | 2022 | Differentiable 4-band EQ + fader GAN | Yes | **Yes** (`--download 1`) | MIT | Requires hand-supplied `--prev_cue` / `--next_cue`; dataset not redistributable. |
| [**CUE-DETR**](https://github.com/ETH-DISCO/cue-detr) ([paper](https://arxiv.org/abs/2407.06823)) | 2024 | Automatic DJ cue-point detector | Yes | **Yes** (HF `disco-eth/cue-detr`) | MIT | MP3 input only; predicts cue points, does not mix audio. |
| [**Diff-MST**](https://github.com/sai-soum/Diff-MST) ([paper](https://arxiv.org/abs/2407.08889)) | 2024 | Differentiable mixing console transformer | Yes | **No** | CC-BY-NC-SA 4.0 | Multitrack style transfer, not Track A → B DJ transitions. |
| [**FxNorm-Automix**](https://github.com/marco-martinez-sony/fxnorm-automix) | 2022 | Differentiable mixing | **No** | **No** | Demos only | Repo contains only `.mp3` demo files. |
| [**DJustify**](https://github.com/ddman1101/DJustify) ([paper](https://arxiv.org/abs/2610.33434)) | Sep 2026 | 10-stage MIR (incl. CUE-DETR) + LLM planner + acoustic regression checker + DSP | Yes | SVD weights in-repo | MIT (SVD: CC BY) | Needs an OpenAI-compatible LLM endpoint (authors ran 35B Q4 on 48 GB GPU; use hosted API from Colab). |
| [**automix-engine**](https://github.com/VertexSelection/automix-engine) | Aug 2026 | CUE-DETR + beat grid + Demucs 4-stem + Rubber Band `--fine` + vocal-gap rules | Yes | Uses upstream weights | LGPL-2.1 | Small/early repo (11★); unverified perceptual quality. |
| [**MixWeaver**](https://ismir2026program.ismir.net/poster_428.html) | 2026 | Stem-aware discrete optimization | **No** | **No** | N/A | Paper only; no public code linked. |

*(Note: "DJNet", "TransitionNet" for music, and `ChenPaulYu/AutoMix` do not exist as public repos.)*

### Generative Audio Models for Track-to-Track Bridging (Inpainting)
You can concatenate Track A's tail and Track B's head into one buffer, mask the seam (e.g. 8–16 s), and let an audio inpainting model generate the bridge:

- **[Stable Audio 3](https://github.com/Stability-AI/stable-audio-3)** ([inference docs](https://github.com/Stability-AI/stable-audio-3/blob/main/docs/workflows/inference.md), [HF `medium`](https://huggingface.co/stabilityai/stable-audio-3-medium), [paper](https://arxiv.org/abs/2605.17991)) — **best open bridging candidate today.** Code MIT; weights Stability AI Community License (free non-commercial). Stereo 44.1 kHz, native multi-region `inpaint_mask_start_seconds` / `inpaint_mask_end_seconds`, stackable LoRA.
  - `medium` (1.4B): up to **380 s** context, **~6.52 GB** peak VRAM, **requires FlashAttention-2 (sm_80+)** → use **L4 (sm_89) or A100 (sm_80)**, not T4 (sm_75).
  - `small-music` (433M): up to **120 s**, 1.7–2.4 GB VRAM, runs on T4 or CPU.
- **[ACE-Step 1.5](https://github.com/ace-step/ACE-Step-1.5)** ([paper](https://arxiv.org/abs/2602.00744v2)) — **MIT license** (v1 is Apache 2.0 in `ace-step/ACE-Step`), **48 kHz stereo**, 10 s–10 min, exposes masked **Repainting** and Audio2Audio. Base/turbo tiers fit T4/L4; XL needs ≥12 GB with offload (≥20 GB recommended).
- **[VampNet](https://github.com/hugofloresgarcia/vampnet)** ([paper](https://arxiv.org/abs/2307.04686), [Zenodo weights](https://zenodo.org/records/8136545)) — masked acoustic token infilling ("prompt the edges, regenerate the middle") with beat-driven prompting. Code MIT, weights CC-BY-NC-SA 4.0.
- **[LoopGen](https://github.com/gladia-research-group/loopgen)** (ISMIR 2025, MIT) — inference-time circular padding trick for seamless seam joins without retraining.
- **Skip for bridging:** **MusicGen** (hard 30 s / 1503-token cap where input audio consumes the budget, [HF docs](https://huggingface.co/docs/transformers/model_doc/musicgen)), **Stable Audio Open Small** (11 s max), **DiffRhythm / YuE** (full-song text/lyrics generators without dual-anchor masked inpainting).

### Modular MIR + Stems + DSP Building Blocks (Permissive Stack)
- **Beats / downbeats:** [`CPJKU/beat_this`](https://github.com/CPJKU/beat_this) (MIT, ships `beat_this_example.ipynb` for Google Colab, ~78 MB checkpoint).
- **Structure / phrases:** [`mir-aidj/all-in-one`](https://github.com/mir-aidj/all-in-one) (MIT — BPM, beats, downbeats, intro/verse/chorus/bridge segments).
- **Cue points:** [`ETH-DISCO/cue-detr`](https://github.com/ETH-DISCO/cue-detr) (MIT, HF weights).
- **Key / tonal features:** [Essentia](https://essentia.upf.edu/licensing_information.html) (AGPL-3.0-only).
- **Stem separation:** [`adefossez/demucs`](https://github.com/adefossez/demucs) (`htdemucs`, includes `tools/automix.py`) or [`nomadkaraoke/python-audio-separator`](https://github.com/nomadkaraoke/python-audio-separator) (BS-RoFormer / MDXC zoo).
- **Time-stretch & mixing:** [`oguzhan-yilmaz/pycrossfade`](https://github.com/oguzhan-yilmaz/pycrossfade) (MIT, actively maintained, v0.4.1 Dec 2026 — stereo, 3-band DJ EQ, bar/downbeat alignment), [`pyrubberband`](https://github.com/bmcfee/pyrubberband) (ISC wrapper around GPL Rubber Band CLI). Note [`spotify/pedalboard`](https://github.com/spotify/pedalboard) is GPL-3.0.

---

## 3. Training Your Own Model on Google Colab

### Paradigm A — Mixing Controller / Parameter Prediction (Feasible on Colab)
A small neural net (CNN/TCN/Transformer, ≤10 M params) predicts cue points, transition length, and differentiable EQ/fader/stem curves; DSP renders the audio from the original tracks.
- **Compute:** Reference **DJtransGAN** trains in **5,298 steps** (batch 4, 60 s 128-bin log-mel, 24 EQ/fader params, [arXiv:2110.06525](https://arxiv.org/html/2110.06525v2)). Multiple full runs easily fit inside a single Colab Pro month (hours per run on L4/A100).
- **Baseline to beat:** Rule-based stems + beat-grid alignment (**Mosaikbox**, [ISMIR 2024](https://repositum.tuwien.at/bitstream/20.500.12708/212628/1/Sowula-2024-Mosaikbox%20Improving%20Fully%20Automatic%20DJ%20Mixing%20Through%20Rule-ba...-vor.pdf)) already reaches **3.46 / 5 MOS** (vs 2.49 baseline) and shows that **beat-grid accuracy** is the #1 failure mode before curve aesthetics.
- **Label generation without manual annotation:** `mir-aidj/djmix-dataset` ships runnable convex-optimization code (`djmix/cvxopt/optimizers/eq3_fader_optimizer.py`) that reverse-engineers 3-band EQ + fader curves from aligned real DJ mixes ([NIME 2021](https://nime.org/proc/nime2021_87/)).

### Paradigm B — Generative Audio Bridging (Fine-Tune / LoRA Only)
- **From scratch is impossible on Colab:** Stable Audio Open's DiT alone took **338 h × 64 A100 ≈ 21,600 A100-hours** plus autoencoder training ([arXiv:2407.14358v2](https://arxiv.org/html/2407.14358v2)); VampNet used a 72 GB GPU budget over 1.5M steps ([arXiv:2307.04686](https://arxiv.org/html/2307.04686)).
- **Fine-tuning / LoRA envelope:** **16–24 GB VRAM** — documented for **ACE-Step 1.5 LoRA** (16 GB min, ~17 GB observed, [LoRA Tutorial](https://github.com/ace-step/ACE-Step-1.5/blob/main/docs/en/LoRA_Training_Tutorial.md)), **Stable Audio ControlNet / reduced-window DiT** (16–24 GB for adapter/reduced window, A100 40 GB for comfortable full 47 s fine-tune, [stable-audio-controlnet](https://github.com/emilianpostolache/stable-audio-controlnet)), and **VampNet LoRA** (consumer GPU, under a day on minutes-to-hours of audio).
- **Quality frontier:** Even 5-second music inpainting is active research (**SimDPS**, [ISMIR 2026](https://s-turland.github.io/SimDPSInpainting/), built on ACE-Step's latent autoencoder) and requires retrieval/similarity guidance to avoid drift and seam artifacts.

### Datasets — The Real Bottleneck
**No public, licence-clean corpus of real DJ-transition audio exists:**
- **[`mir-aidj/djmix-dataset`](https://github.com/mir-aidj/djmix-dataset)** ([ISMIR 2020](https://archives.ismir.net/ismir2020/paper/000352.pdf)): 1,557 mixes, 20,765 transitions — **YouTube IDs + metadata only** (downloads via `yt-dlp`; audio not redistributable). Useful published priors: transition lengths peak at multiples of 32 beats, 94.5% of tempo changes are <10%, only 2.5% of tracks are key-transposed.
- **[Raveform](https://mir-aidj.github.io/raveform/)** ([TISMIR 2026](https://transactions.ismir.net/articles/10.5334/tismir.288)): 4,902 mix links, 56,873 track links, beat grids + alignments + 1,423 expert-annotated tracks — **links & annotations only, no audio**.
- **[UnmixDB](https://zenodo.org/records/1422385)** (Zenodo, 4.2 GB): the only licence-clean audio mix dataset, but small and procedurally rendered with linear crossfade + SoX (teaches alignment, not human DJ style).
- **Workaround:** Generate synthetic transition pairs from CC-licensed catalogues like [MTG-Jamendo](https://mtg.github.io/mtg-jamendo-dataset/) (the recipe in `DJtransGAN-dg-pipeline`), or scrape personal study mixes from `djmix` / `Raveform` links for non-redistributed local experiments.

### Colab Compute Budget & Traps
- **Measured rates** ([Colab FAQ](https://research.google.com/colaboratory/faq.html), [Fastero, Dec 2026](https://fastero.com/blog/colab-compute-units)):
  - Colab Pro ($9.99 / 100 units): **~14–19 A100-40GB hours** or **~52–65 L4 hours** per month.
  - Colab Pro+ ($49.99 / 600 units): **~85–113 A100 hours** or **~310–390 L4 hours**.
- **Traps:** Sessions cap at 12 h (24 h on Pro+); A100 availability is not guaranteed; **T4 (Turing, sm_75)** lacks native `bf16` and **cannot run FlashAttention-2** (blocks Stable Audio 3 `medium` and slows DiT training). Always checkpoint to Google Drive / object storage.

---

## 4. Recommended Experiment Ladder (Colab)

1. **Tonight — DSP/Stems baseline (Free T4 or L4, ~30 min):** Run `beat_this` + `allin1` + `pycrossfade` (or `VertexSelection/automix-engine` with `CUE-DETR` + `Demucs`) on 5–10 local tracks. This sets your perceptual bar (~3.5/5 MOS quality with lossless audio).
2. **Next — Generative bridge test (L4 24 GB or A100 40 GB, ~1 hour):** Take two tracks with different vibes/tempos, paste Track A's last 15 s + silence/overlap + Track B's first 15 s, and test **Stable Audio 3 `medium`** multi-region inpainting (or **ACE-Step 1.5** Repainting). Compare by ear against step 1.
3. **If you want to train your own model (Colab Pro L4/A100):**
   - **Best ROI (Paradigm A):** Train a lightweight stem-aware mixing controller (predicting cue-out/cue-in + 4-stem fader & 3-band EQ curves) using `CUE-DETR` / `allin1` features + reverse-engineered curves from `djmix` (`eq3_fader_optimizer.py`) or synthetic MTG-Jamendo pairs.
   - **Experimental (Paradigm B):** Fine-tune an **ACE-Step 1.5 LoRA** (~17 GB VRAM) on curated transition clips to steer generative bridges toward your preferred genre/style.

## 5. Fit in AUX

AUX currently holds a single player instance and queue in `internal/tui/model.go` and supports both local playback (`internal/player/local` via GStreamer) and Apple Music (`internal/player/browserless` with GStreamer, or `internal/player/cdp` via web). Any real-time DJ mode inside AUX would need two overlapping audio pipelines (dual-deck GStreamer mix or pre-rendered transition segment stitched between tracks). Prototyping the transition engine offline in Python/Colab on local MP3/FLAC files first — before touching AUX's player layer — avoids coupling an experimental ML/DSP pipeline to playback and DRM constraints.
