# Automatic DJ Transition Engine: Cue Placement, Techniques, and Routing

Checked 2026-12-05. Follow-up to [ai-dj-transitions.md](ai-dj-transitions.md) focusing on how pro DJs and open-source Auto-DJ engines (`DJustify`, `automix-engine`, `dj-engine`) actually trim outros/intros, avoid dragging dead tails, and route pairs across diverse transition families on CPU.

## 1. Why Transitions Drag (and How Real Engines Fix Cue Placement)

The #1 reason automatic mixes sound sluggish on hip-hop, trap, R&B, and pop is **riding into the dead outro of Track A or a beatless intro of Track B**.

### Empirical Anchors (EDM Corpora)
- **72% EQ+fader vs 28% crossfader** across 3,930 real transitions, best modeled with 3 bands split at **180 Hz / 3000 Hz** ([Kim et al., NIME 2021](https://nime.pubpub.org/pub/g7avj1a7/release/1)).
- **86.1% of tempo shifts are <5%** (94.5% <10%); only **2.5%** of tracks are key-transposed ([Kim et al., ISMIR 2020](https://program.ismir2020.net/static/final_papers/352.pdf)).
- **Cue agreement is regional, not sample-exact:** 73.6% of pro cue pairs agree within 8 bars; EDM cues cluster on 8/16-bar multiples ([CUE-DETR, ISMIR 2024](https://www.research-collection.ethz.ch/server/api/core/bitstreams/05bb7150-3b2b-48c6-957f-cbf39e49ed14/content)).
- **Open-format caveat:** `CUE-DETR` §4.5 explicitly notes that non-club / hip-hop / mobile DJs place cues around **vocals and pickups** rather than pure 16-bar phrase multiples, and [Raveform (TISMIR 2026)](https://reference-global.com/download/article/10.5334/tismir.288.pdf) classifies beatless `ambient-outro` / `ambient-intro` as unmixable by beatmatching.

### How Open-Source Engines Trim Outros & Intros in Code
| Engine | Track A Exit (`cue_out`) | Track B Entry (`cue_in`) |
| --- | --- | --- |
| [**DJustify**](https://github.com/ddman1101/DJustify) (`transition_core.py`, `stage8_seg_env.py`) | **Forbids `intro / start / outro` sections outright.** Must be `≥ end of first chorus` and `≤ fade_start + 1s` (where RMS drops ≥5 dB below p90). For blends, snaps to **last vocal offset of a later chorus + downbeat**. | Defaults to `first verse` snapped to preceding downbeat; blends require **16 vocal-free beats** (`<15%` coverage) before entry; capped at ≤55% of B with ≥45 s left. |
| [**automix-engine**](https://github.com/VertexSelection/automix-engine) (`cue_analysis.py`, `stem_transition.py`) | Latest valid CUE-DETR candidate in `[0.55·dur, dur − 4s]`, extended to **last sustained vocal frame** (never mid-word). | Earliest candidate `≤ min(0.35·dur, 75s)`, then `refine_incoming_cue` snaps forward to the beat where **drums & bass actually arrive**. |
| [**dj-engine**](https://github.com/iknight18/dj-engine) (`detect_cues.py`) | Peak-RMS loudness floor (`max − 9 dB`) snapped down to downbeat; tracks >6 min forcibly exited in `[330s, 420s]` at strongest novelty peak. | Peak-RMS loudness floor (`max − 9 dB`) snapped up to downbeat + Foote novelty intro-end peak in `[+8s, +60s]`. |

**Anti-mid-word-cut rule:** Exit only where the vocal has a rest of ≥1 beat. If the target downbeat straddles a lyric, delay in **whole-bar steps** (never sub-beat) or switch to a **1-beat void / echo-throw** on the final word.

---

## 2. Transition Taxonomy (5 Families Beyond Mashups)

A real transition engine should be either **invisible** (transparent blend) or **marked** (committed gesture) — never a muddy half-overlap.

| Family | Techniques | Typical Length | When to Use |
| --- | --- | --- | --- |
| **1. Marked Cuts / Drops** | **Slam / Cut-on-the-1**, **1-beat Air-Gap Drop**, **Vinyl/Tape Brake** (0.5–2 beats pitch-down), **Backspin** (1–2 beats reverse), **Echo-Throw** (kill dry A, 2–8 beat tail) | 0–4 beats | Large BPM gap (>10%), clashing keys, **Energy Boost** (+1/+2 semitones — [Mixed In Key](https://mixedinkey.com/book/use-advanced-harmonic-mixing-techniques/) requires quick mix, never long blend!), or B starts immediately with a full drop/hook. |
| **2. Quick-Mix / EQ Blend** | **4–8 bar Quick-Mix** (open-format/hip-hop: mid-EQ swap first 3 bars → bass swap at midpoint), **16–32 bar EQ Blend** (house/electronic) | 4–8 bars (hip-hop), 8–16+ (club) | BPM gap ≤5–8% (or 2:1 half/double-time normalized to faster grid), Camelot distance ≤2, at least one side has an instrumental/drums-only window. |
| **3. Filter Wash** | **Opposing HPF/LPF Sweep** (sweep A LPF down or HPF up while opening B's HPF, bass swap at open) | 4–8 bars | BPM gap ≤8%, mild key clash (thinning removes clashing harmonics) or need upward/downward motion. |
| **4. Loop Harness / Roll** | **Intro-Loop Bed** (`loop_in`: loop 2 clean instrumental bars of B under A's last chorus), **Loop-Roll Build** (`1/2 → 1/4 → 1/8` bar stem roll + HPF → drop) | 2–4 bars | B has a short/sparse intro, or you want a controlled build into B's drop instead of an uncontrollable echo tail. |
| **5. Stem / Neural Mix** | **Drum-Tease → Bass Swap → Vocal Switch**, **Reverse Vocal Tease** (B hook over A beat) | 4–8 bars | Both tracks are dense/vocal-heavy and harmonically compatible; stems isolate drums/bass/vocals cleanly. |

**Routing Gate Order:**
1. **G1 Vocal collision:** If both sides are vocal-dense and stems aren't used → block all overlapping blends immediately.
2. **G2 Grid & Tempo:** `same` (≤4%), `stretchable` (≤8–10%), `half/double` (2:1, counted in the **faster** grid!), or `incompatible` (>10% → marked cut / brake / echo-out).
3. **G3 Harmony:** Camelot 0–2 → blend allowed; **+1/+2 semitones with Δenergy ≥ 0 (Energy Boost)** → exempt from clash penalty, route to *fast* cut/drop; clash (dist ≥ 3) → filter wash, drum-tease air-gap drop, or brake/echo.
4. **G4 Structure (`exit_section × entry_section`):** Never ride into `outro` or `ambient-outro`; skip `ambient-intro` straight to first rhythmic downbeat.

---

## 3. CPU-Friendly Structural Analysis on Linux ARM64

- **`allin1` (upstream)** requires NATTEN (no Linux ARM64 CPU wheels; CPU wheels stopped at 0.17.5) and `madmom` built from git.
- **[`openmirlab/all-in-one-infer`](https://github.com/openmirlab/all-in-one-infer)** is the clean 2025–2026 replacement: **pure-PyTorch neighborhood attention (no NATTEN)**, `madmom-infer`, CPU CI, identical **10 Harmonix labels** (`start, end, intro, outro, break, bridge, inst, solo, verse, chorus`) + beats/downbeats.
- **[`ETH-DISCO/cue-detr`](https://github.com/ETH-DISCO/cue-detr)** (MIT, 41.6M DETR-ResNet-50, 166 MB safetensors) runs on CPU (`device='cpu'`), predicts single-class `cue` candidates (useful as secondary anchors, not semantic labels).
- **`svdnet`** from `DJustify` (~1M-param CRNN, runs in milliseconds on CPU; note weights are CC BY-NC 4.0) or windowed `htdemucs` (~15 s on 2 CPU threads for a 16 s window) provides real vocal-activity boundaries.
