#!/usr/bin/env python3
"""
AUX AutoMix Reference Implementation (v14c — Final Owner-Approved Rules)
Standalone single-file reference for Phase 2 porting & windowed CPU optimization.

Locked rules:
  - 5 approved recipes (airgap_drop, vinyl_brake_platter, acapella_smooth_bed, echo_out_djm, hpf_svf_wash)
    + honest clean_segue fallback.
  - Cue-out strictly in final 18s before natural EOF (never chop 20-50s off a track).
  - Resets & vocal bridges (vinyl_brake_platter, echo_out_djm, acapella_smooth_bed, clean_segue)
    ALWAYS enter track B at 0.0s.
  - Tension drop gestures (airgap_drop, hpf_svf_wash) cap max B intro skip at <= 8.0s
    (never jump 20-30s deep into track B!).
  - Heavy-bass A -> airier B prefers hpf_svf_wash over airgap_drop.
  - Proportional recency anti-repeat cooldown (24.0 / dist for dist <= 4).
  - All sk-v8 and sk-v9 DSP fixes included (true 1.0x->0 platter, causal SVF HPF,
    continuous running DJM echo with inside-loop damping, first_audible_offset alignment,
    exact dry stem residual, stereo-linked -1.5 dBFS headroom ceiling).

Usage:
  python3 automix_reference.py <tracks_dir> <allin1_dir> <demix_dir> <out_dir> <track1.aac> <track2.aac> ...
"""
import json
import os
import subprocess
import sys
import tempfile
import time
import numpy as np
import soundfile as sf
from scipy.signal import butter, sosfiltfilt

SR = 44100
MAX_B_INTRO_SKIP_S = 8.0


def rms_db(x):
    if len(x) == 0:
        return -90.0
    return float(20.0 * np.log10(np.sqrt(np.mean(x ** 2)) + 1e-9))


def stereo_limit(audio, ceiling=0.84):
    peak = float(np.max(np.abs(audio)))
    if peak > ceiling:
        audio = audio * (ceiling / peak)
    return audio


def write_mp3_and_check(audio, out_mp3, work_dir):
    audio = stereo_limit(audio, ceiling=0.84)
    tmp_wav = os.path.join(work_dir, "tmp_out.wav")
    tmp_chk = os.path.join(work_dir, "tmp_chk.wav")
    sf.write(tmp_wav, audio, SR, subtype="PCM_24")
    subprocess.run(
        ["ffmpeg", "-y", "-v", "error", "-i", tmp_wav, "-c:a", "libmp3lame", "-b:a", "256k", out_mp3],
        check=True,
    )
    subprocess.run(
        ["ffmpeg", "-y", "-v", "error", "-i", out_mp3, "-ar", str(SR), "-ac", "2", tmp_chk],
        check=True,
    )
    dec, _ = sf.read(tmp_chk, dtype="float64")
    return float(np.max(np.abs(dec)))


def stretch_float(seg, ratio, work_dir):
    if abs(ratio - 1.0) < 0.002 or len(seg) < 100:
        return seg.copy()
    in_w = os.path.join(work_dir, "rb_in.wav")
    out_w = os.path.join(work_dir, "rb_out.wav")
    sf.write(in_w, seg * 0.5, SR, subtype="FLOAT")
    subprocess.run(
        ["rubberband", "-q", "-3", "-t", f"{1.0 / ratio:.6f}", in_w, out_w],
        check=True, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
    )
    y, _ = sf.read(out_w, dtype="float64")
    if y.ndim == 1:
        y = np.column_stack([y, y])
    return y * 2.0


def load_track(tracks_dir, allin1_dir, demix_dir, filename, work_dir):
    stem_name = os.path.splitext(filename)[0]
    in_path = os.path.join(tracks_dir, filename)
    wav_path = os.path.join(work_dir, f"{stem_name}.wav")
    subprocess.run(
        ["ffmpeg", "-y", "-v", "error", "-i", in_path, "-ar", str(SR), "-ac", "2", wav_path],
        check=True,
    )
    audio, _ = sf.read(wav_path, dtype="float64")
    if audio.ndim == 1:
        audio = np.column_stack([audio, audio])
    with open(os.path.join(allin1_dir, f"{stem_name}.json")) as f:
        meta = json.load(f)
    sdir = os.path.join(demix_dir, "htdemucs", stem_name)
    stems = {}
    for s in ("drums", "bass", "other", "vocals"):
        arr, _ = sf.read(os.path.join(sdir, f"{s}.wav"), dtype="float64")
        if arr.ndim == 1:
            arr = np.column_stack([arr, arr])
        if len(arr) < len(audio):
            arr = np.vstack([arr, np.zeros((len(audio) - len(arr), 2))])
        stems[s] = arr[:len(audio)]
    stems["other"] = stems["other"] + (audio - (stems["drums"] + stems["bass"] + stems["other"] + stems["vocals"]))
    return {
        "name": stem_name,
        "audio": audio,
        "dur": len(audio) / SR,
        "bpm": float(meta["bpm"]),
        "beats": np.array(meta["beats"], dtype=np.float64),
        "downbeats": np.array(meta["downbeats"], dtype=np.float64),
        "segments": meta["segments"],
        "stems": stems,
    }


def local_beat_sec(track, t_ref):
    beats = track["beats"]
    if len(beats) >= 2:
        idx = int(np.searchsorted(beats, t_ref))
        lo = max(0, idx - 5)
        hi = min(len(beats), idx + 1)
        if hi - lo >= 2:
            diffs = np.diff(beats[lo:hi])
            diffs = diffs[(diffs > 0.25) & (diffs < 1.5)]
            if len(diffs) > 0:
                return float(np.median(diffs))
    return 60.0 / max(track["bpm"], 40.0)


def first_audible_offset(audio, s_start, thresh_db=-26.0, max_search_s=0.25):
    win = int(0.005 * SR)
    limit = min(len(audio) - win, s_start + int(max_search_s * SR))
    for i in range(s_start, limit, win):
        if rms_db(audio[i:i + win]) >= thresh_db:
            return i - s_start
    return 0


def find_natural_eof(audio, thresh_db=-48.0):
    step = int(0.1 * SR)
    end_s = len(audio)
    for i in range(len(audio) - step, 0, -step):
        if rms_db(audio[i:i + step]) > thresh_db:
            end_s = min(len(audio), i + step + int(0.15 * SR))
            break
    return end_s


def auto_pick_exit(track):
    """Stay strictly inside the final 18s before natural EOF."""
    dur = track["dur"]
    dbs = track["downbeats"]
    nat_eof_t = find_natural_eof(track["audio"]) / SR

    mid = track["audio"][int(dur * 0.50 * SR):int(dur * 0.85 * SR)]
    step = int(2.0 * SR)
    vals = [rms_db(mid[i:i + step]) for i in range(0, max(1, len(mid) - step), step)]
    p85_full = float(np.percentile(vals, 85)) if vals else -12.0

    min_exit_t = max(dur * 0.70, nat_eof_t - 18.0)
    cand_indices = [i for i, t in enumerate(dbs) if min_exit_t <= t <= nat_eof_t - 0.4]
    for i in reversed(cand_indices):
        t_db = float(dbs[i])
        s0 = max(0, int((t_db - 2.0) * SR))
        s1 = int(t_db * SR)
        if rms_db(track["audio"][s0:s1]) >= p85_full - 11.0:
            is_near_eof = (nat_eof_t - t_db) <= 4.0
            return t_db, i, f"late bar ({t_db:.1f}s/{dur:.1f}s)", is_near_eof

    if len(dbs) > 0:
        idx = int(np.argmin(np.abs(dbs - (nat_eof_t - 1.0))))
        return float(dbs[idx]), idx, f"near EOF ({dbs[idx]:.1f}s/{dur:.1f}s)", True
    return nat_eof_t, None, f"EOF ({nat_eof_t:.1f}s)", True


def auto_analyze_entry(track):
    """
    Trust leading `intro` boundary, capped strictly at MAX_B_INTRO_SKIP_S (8.0s):
    never jump 20-30s deep into track B!
    """
    dbs = track["downbeats"]
    segs = track["segments"]
    rhythm = track["stems"]["drums"] + track["stems"]["bass"]
    oth = track["stems"]["other"]
    vox = track["stems"]["vocals"]

    t_intro_end = 0.0
    has_intro = False
    for s in segs:
        if s["label"] == "start":
            continue
        if s["label"] == "intro":
            t_intro_end = float(s["end"])
            has_intro = True
        else:
            break

    # Cap drop target strictly at <= MAX_B_INTRO_SKIP_S (8.0s)
    if has_intro and len(dbs) > 0:
        if t_intro_end <= MAX_B_INTRO_SKIP_S:
            drop_idx = int(np.argmin(np.abs(dbs - t_intro_end)))
            t_drop = float(dbs[drop_idx])
        else:
            # Find earliest strong rhythmic downbeat within [0, MAX_B_INTRO_SKIP_S]
            early = [i for i, t in enumerate(dbs) if t <= MAX_B_INTRO_SKIP_S]
            drop_idx = 0
            for i in early:
                s0 = int(dbs[i] * SR)
                if rms_db(rhythm[s0:min(len(rhythm), s0 + int(1.5 * SR))]) >= -22.0:
                    drop_idx = i
                    break
            t_drop = float(dbs[drop_idx]) if len(dbs) > drop_idx else 0.0
    else:
        drop_idx = 0
        t_drop = 0.0

    s_drop = int(round(t_drop * SR))
    return {
        "has_intro": has_intro,
        "t_drop": t_drop,
        "s_drop": s_drop,
        "drop_idx": drop_idx,
        "drop_rhythm_db": rms_db(rhythm[s_drop:min(len(rhythm), s_drop + int(2.5 * SR))]),
        "intro_oth_db": rms_db(oth[:min(len(oth), int(2.5 * SR))]),
        "intro_vox_db": rms_db(vox[:min(len(vox), int(2.5 * SR))]),
        "b_body_s": min(len(track["audio"]) - 10 * SR, max(s_drop, int(4.0 * SR))),
    }


def resolve_b_start(b_info, recipe):
    """Ironclad rule: resets & acapella ALWAYS enter at 0.0s; airgap/hpf enter at t_drop (<=8.0s)."""
    if recipe in ("airgap_drop", "hpf_svf_wash"):
        return b_info["s_drop"], f"drop@{b_info['t_drop']:.1f}s"
    return 0, "full_intro@0.0s"


def find_vocal_phrase_release(A, t_around, search_back=2.5, search_fwd=2.5):
    vox = A["stems"]["vocals"]
    s0 = max(0, int((t_around - search_back) * SR))
    s1 = min(len(vox), int((t_around + search_fwd) * SR))
    step = int(0.10 * SR)
    frames = [rms_db(vox[i:i + step]) for i in range(s0, s1 - step, step)]
    if not frames:
        return t_around
    peak_v = max(frames)
    last_active = -1
    for idx, val in enumerate(frames):
        if val >= peak_v - 9.0:
            last_active = idx
    if 0 <= last_active < len(frames) - 1:
        return min(A["dur"] - 0.2, (s0 + (last_active + 1) * step) / SR)
    return t_around


def match_gain_b_body(A, s_a_ref, B, s_b_body, max_db=4.0):
    ra = rms_db(A["audio"][max(0, s_a_ref - 8 * SR):s_a_ref])
    rb = rms_db(B["audio"][s_b_body:min(len(B["audio"]), s_b_body + 10 * SR)])
    diff = float(np.clip(ra - rb, -max_db, max_db))
    return 10.0 ** (diff / 20.0), diff


def causal_svf_hpf(seg, freqs_hz, q_vals):
    n = len(seg)
    out = np.zeros_like(seg)
    blk = 32
    ic1 = np.zeros(2, dtype=np.float64)
    ic2 = np.zeros(2, dtype=np.float64)
    for start in range(0, n, blk):
        end = min(n, start + blk)
        fc = float(np.clip(freqs_hz[start], 25.0, SR * 0.40))
        q = float(np.clip(q_vals[start], 0.5, 1.5))
        g = np.tan(np.pi * fc / SR)
        k = 1.0 / q
        a1 = 1.0 / (1.0 + g * (g + k))
        a2 = g * a1
        a3 = g * a2
        x_blk = seg[start:end]
        for i in range(end - start):
            v0 = x_blk[i]
            v3 = v0 - ic2
            v1 = a1 * ic1 + a2 * v3
            v2 = ic2 + a2 * ic1 + a3 * v3
            ic1 = 2.0 * v1 - ic1
            ic2 = 2.0 * v2 - ic2
            out[start + i] = v0 - k * v1 - v2
    return out


def running_djm_echo(send_sig, delay_s, feedback=0.55, cross=0.24):
    n = len(send_sig)
    d = max(1, int(delay_s))
    wet = np.zeros((n, 2), dtype=np.float64)
    a_lp = float(np.exp(-2.0 * np.pi * 5000.0 / SR))
    a_hp = float(np.exp(-2.0 * np.pi * 250.0 / SR))
    lp_state = np.zeros(2, dtype=np.float64)
    hp_prev_x = np.zeros(2, dtype=np.float64)
    hp_prev_y = np.zeros(2, dtype=np.float64)
    fb_direct = feedback * (1.0 - cross)
    fb_cross = feedback * cross
    for i in range(d, n):
        raw = np.array([
            send_sig[i - d, 0] + fb_direct * wet[i - d, 0] + fb_cross * wet[i - d, 1],
            send_sig[i - d, 1] + fb_direct * wet[i - d, 1] + fb_cross * wet[i - d, 0],
        ])
        lp_state = (1.0 - a_lp) * raw + a_lp * lp_state
        hp_y = a_hp * (hp_prev_y + lp_state - hp_prev_x)
        hp_prev_x = lp_state
        hp_prev_y = hp_y
        wet[i] = hp_y
    return wet


def vinyl_brake_true_platter(audio_full, s_start, n_out):
    t = np.linspace(0.0, 1.0, n_out)
    speed = np.maximum(0.015, (1.0 - t ** 1.15) ** 1.45)
    pos = np.cumsum(speed) - speed[0]
    n_src = int(np.ceil(pos[-1])) + 2
    src = audio_full[s_start:min(len(audio_full), s_start + n_src)]
    if len(src) < n_src:
        src = np.vstack([src, np.zeros((n_src - len(src), 2))])
    idx = np.arange(len(src), dtype=np.float64)
    out = np.column_stack([np.interp(pos, idx, src[:, c]) for c in range(2)])
    freqs = np.geomspace(12000.0, 480.0, 6)
    stages = []
    for f in freqs:
        sos = butter(2, float(f), btype="lowpass", fs=SR, output="sos")
        stages.append(np.column_stack([sosfiltfilt(sos, out[:, c]) for c in range(2)]))
    filt = np.zeros_like(out)
    chunk = n_out / 5.0
    for k in range(5):
        i0, i1 = int(round(k * chunk)), int(round((k + 1) * chunk))
        p = np.linspace(0.0, 1.0, max(1, i1 - i0))[:, None]
        filt[i0:i1] = stages[k][i0:i1] * (1.0 - p) + stages[k + 1][i0:i1] * p
    fade = np.cos(0.5 * np.pi * np.clip((t - 0.80) / 0.20, 0.0, 1.0))[:, None]
    return filt * fade


def choose_and_render_transition(A, B, work_dir, step_idx, last_used_step):
    t_exit, idx_end_a, _, _ = auto_pick_exit(A)
    b_info = auto_analyze_entry(B)
    s_ex = int(round(t_exit * SR))
    gb, gb_db = match_gain_b_body(A, s_ex, B, b_info["b_body_s"])

    beat_a = local_beat_sec(A, t_exit)
    beat_b = local_beat_sec(B, b_info["t_drop"])
    bpm_a, bpm_b = 60.0 / beat_a, 60.0 / beat_b

    ratio_candidates = [bpm_a / bpm_b, bpm_a / (bpm_b * 2.0), (bpm_a * 2.0) / bpm_b]
    bpm_ok = min(abs(r - 1.0) for r in ratio_candidates) <= 0.075

    a_vox_db = rms_db(A["stems"]["vocals"][max(0, s_ex - int(3.0 * SR)):s_ex])
    a_bass_db = rms_db(A["stems"]["bass"][max(0, s_ex - int(4.0 * SR)):s_ex])
    a_rhythm_db = rms_db((A["stems"]["drums"] + A["stems"]["bass"])[max(0, s_ex - int(4.0 * SR)):s_ex])

    airgap_ok, ag_params = False, None
    d_idx = b_info["drop_idx"]
    if bpm_ok and idx_end_a is not None and idx_end_a >= 4 and b_info["has_intro"]:
        for na in (4, 8):
            for nb in (4, 8):
                half_b = nb // 2
                if idx_end_a - na < 0 or d_idx < half_b or d_idx + half_b >= len(B["downbeats"]):
                    continue
                da = float(A["downbeats"][idx_end_a] - A["downbeats"][idx_end_a - na])
                db = float(B["downbeats"][d_idx + half_b] - B["downbeats"][d_idx - half_b])
                if 6.0 <= db <= 19.0 and abs((da / db) - 1.0) <= 0.075:
                    airgap_ok = True
                    ag_params = (na, nb, da / db, d_idx - half_b)
                    break
            if airgap_ok:
                break

    acapella_ok = (a_vox_db > -21.0 and b_info["intro_oth_db"] > -28.0 and b_info["intro_vox_db"] < -24.0)
    hpf_ok = (a_bass_db > -14.5 and b_info["drop_rhythm_db"] > -14.0 and idx_end_a is not None and idx_end_a >= 2)
    echo_ok = (a_rhythm_db > -22.0 or a_vox_db > -22.0)
    vinyl_ok = (a_rhythm_db > -24.0)
    heavy_to_airy = (a_bass_db > -12.0 and b_info["drop_rhythm_db"] < a_rhythm_db - 3.0)

    candidates = []
    if airgap_ok:
        candidates.append(("airgap_drop", 9.0 if heavy_to_airy else 11.5))
    if hpf_ok:
        candidates.append(("hpf_svf_wash", 12.0 if heavy_to_airy else 9.8))
    if acapella_ok:
        candidates.append(("acapella_smooth_bed", 9.6))
    if echo_ok:
        candidates.append(("echo_out_djm", 9.5))
    if vinyl_ok:
        candidates.append(("vinyl_brake_platter", 9.0 + (1.2 if not bpm_ok else 0.0)))

    if not candidates:
        recipe = "clean_segue"
    else:
        scored = []
        for name, base_score in candidates:
            dist = step_idx - last_used_step.get(name, -99)
            penalty = (24.0 / dist) if dist <= 4 else 0.0
            scored.append((base_score - penalty, name))
        scored.sort(reverse=True)
        recipe = scored[0][1]

    last_used_step[recipe] = step_idx
    s_b_start, b_entry_desc = resolve_b_start(b_info, recipe)
    meta_str = f"BPM {bpm_a:.0f}->{bpm_b:.0f} | A={t_exit:.1f}s/{A['dur']:.0f}s | B={b_entry_desc} | gb={gb_db:+.1f}dB"

    if recipe == "airgap_drop":
        na, nb, ratio, idx_b_start = ag_params
        t_a0, t_a1 = float(A["downbeats"][idx_end_a - na]), float(A["downbeats"][idx_end_a])
        t_b0, t_b1 = float(B["downbeats"][idx_b_start]), float(B["downbeats"][idx_b_start + nb])
        s_a0, s_a1 = int(round(t_a0 * SR)), int(round(t_a1 * SR))
        s_b0, s_b1 = int(round(t_b0 * SR)), int(round(t_b1 * SR))
        ov_len = s_b1 - s_b0
        sa = {}
        need_st = abs((s_a1 - s_a0) - ov_len) > int(0.002 * SR)
        for k in ("drums", "bass", "other", "vocals"):
            seg = A["stems"][k][s_a0:s_a1]
            st = stretch_float(seg, ratio, work_dir) if need_st else seg.copy()
            if len(st) < ov_len:
                st = np.vstack([st, np.zeros((ov_len - len(st), 2))])
            sa[k] = st[:ov_len]
        sb = {k: B["stems"][k][s_b0:s_b1] * gb for k in ("drums", "bass", "other", "vocals")}
        seg_b = B["audio"][s_b0:s_b1] * gb
        b_bars = [int(round((B["downbeats"][idx_b_start + k] - t_b0) * SR)) for k in range(nb + 1)]
        q1, mid = b_bars[nb // 4], b_bars[nb // 2]
        beat_sec_ov = ((t_b1 - t_b0) / nb) / 4.0
        beat_s_ov = int(round(beat_sec_ov * SR))
        gap_beats = 3 if (beat_sec_ov * 2.0 < 1.00) else 2
        gap_start = max(int(q1 * 0.5), mid - beat_s_ov * gap_beats)

        ov = np.zeros((ov_len, 2), dtype=np.float64)
        t_pre = np.linspace(0.0, 1.0, gap_start)[:, None]
        ov[:gap_start] = (
            sa["bass"][:gap_start] * np.cos(0.5 * np.pi * np.clip((t_pre - 0.30) / 0.70, 0.0, 1.0))
            + sa["drums"][:gap_start] + sa["other"][:gap_start] + sa["vocals"][:gap_start]
            + sb["drums"][:gap_start] * (0.60 * np.sin(0.5 * np.pi * t_pre))
        )
        n_cut = min(int(0.015 * SR), gap_start)
        ov[gap_start - n_cut:gap_start] *= np.cos(0.5 * np.pi * np.linspace(0.0, 1.0, n_cut))[:, None]

        send_s = min(gap_start, beat_s_ov * 2)
        gap_len, sec_len = mid - gap_start, ov_len - mid
        ebuf = np.zeros((send_s + gap_len + sec_len, 2), dtype=np.float64)
        ebuf[:send_s] = (sa["vocals"][gap_start - send_s:gap_start] + 0.50 * sa["other"][gap_start - send_s:gap_start]) * np.sin(0.5 * np.pi * np.linspace(0.0, 1.0, send_s))[:, None]
        wet = running_djm_echo(ebuf, int(round(beat_sec_ov * 0.75 * SR)), feedback=0.52, cross=0.25) * 0.60
        ov[gap_start - send_s:gap_start] += wet[:send_s] * 0.5
        ov[gap_start:mid] = wet[send_s:send_s + gap_len]
        b_drop = seg_b[mid:].copy()
        n_bd = min(int(0.005 * SR), sec_len)
        b_drop[:n_bd] *= np.sin(0.5 * np.pi * np.linspace(0.0, 1.0, n_bd))[:, None]
        ov[mid:] = b_drop + wet[send_s + gap_len:] * (np.cos(0.5 * np.pi * np.linspace(0.0, 1.0, sec_len))[:, None] ** 1.5)
        return ov, s_a0, s_b1, gb, recipe, f"{meta_str} | gap={gap_len/SR:.2f}s"

    if recipe == "acapella_smooth_bed":
        t_vox_rel = find_vocal_phrase_release(A, t_exit)
        s_vox_end = int(round(t_vox_rel * SR))
        pull_dur = min(3.4, max(2.4, beat_a * 4.0))
        s_pull = max(int(2.0 * SR), s_vox_end - int(round(pull_dur * SR)))
        b_beat0 = local_beat_sec(B, 1.0)
        b_lead_s = int(round(float(np.clip(b_beat0 * 2.0, 1.0, 1.6)) * SR))
        b_full_s = int(round(float(np.clip(b_beat0 * 4.0, 2.0, 3.2)) * SR))
        taper_s = int(0.16 * SR)
        cut_len = (s_vox_end - s_pull) + taper_s
        M = s_vox_end - s_pull
        total_len = M - b_lead_s + b_full_s
        out = np.zeros((total_len, 2), dtype=np.float64)

        bed = A["stems"]["drums"][s_pull:s_pull + cut_len] + A["stems"]["bass"][s_pull:s_pull + cut_len] + A["stems"]["other"][s_pull:s_pull + cut_len]
        vox = A["stems"]["vocals"][s_pull:s_pull + cut_len].copy()
        pull_s = min(int(round(beat_a * 1.5 * SR)), (s_vox_end - s_pull) // 2)
        warm_s = min(int(0.5 * SR), s_pull)
        bed_warm = np.vstack([A["stems"]["drums"][s_pull - warm_s:s_pull] + A["stems"]["bass"][s_pull - warm_s:s_pull] + A["stems"]["other"][s_pull - warm_s:s_pull], bed[:pull_s]])
        bed_filt = causal_svf_hpf(bed_warm, np.concatenate([np.full(warm_s, 30.0), np.geomspace(40.0, 1800.0, pull_s)]), np.concatenate([np.full(warm_s, 0.71), np.full(pull_s, 0.75)]))[warm_s:]
        out[:pull_s] += bed_filt * (np.cos(0.5 * np.pi * np.linspace(0.0, 1.0, pull_s))[:, None] ** 1.4)
        vox[-taper_s:] *= np.cos(0.5 * np.pi * np.linspace(0.0, 1.0, taper_s))[:, None] ** 1.3
        out[:min(total_len, cut_len)] += vox[:min(total_len, cut_len)]

        es0 = max(0, M - int(round(beat_a * 1.5 * SR)))
        ebuf = np.zeros((total_len - es0, 2), dtype=np.float64)
        v_len = min(cut_len - es0, len(ebuf))
        ebuf[:v_len] = vox[es0:es0 + v_len] * np.sin(0.5 * np.pi * np.linspace(0.0, 1.0, v_len))[:, None] * 0.35
        out[es0:] += running_djm_echo(ebuf, int(round(beat_a * 0.5 * SR)), feedback=0.40, cross=0.25)

        b_m0 = M - b_lead_s
        b_other = B["stems"]["other"][:b_full_s] * gb
        b_drums = B["stems"]["drums"][:b_full_s] * gb
        b_bass = B["stems"]["bass"][:b_full_s] * gb
        b_vox = B["stems"]["vocals"][:b_full_s] * gb
        sos_hp = butter(2, 160.0, btype="highpass", fs=SR, output="sos")
        b_oth_hp = np.column_stack([sosfiltfilt(sos_hp, b_other[:, c]) for c in range(2)])
        b_mix = np.zeros((b_full_s, 2), dtype=np.float64)
        b_mix[:b_lead_s] = b_oth_hp[:b_lead_s] * (0.50 * np.sin(0.5 * np.pi * np.linspace(0.0, 1.0, b_lead_s))[:, None])
        bl_s = b_full_s - b_lead_s
        t_bl = np.linspace(0.0, 1.0, bl_s)[:, None]
        s_bl = np.sin(0.5 * np.pi * t_bl)
        b_mix[b_lead_s:] = b_oth_hp[b_lead_s:] * (0.50 * (1.0 - s_bl)) + b_other[b_lead_s:] * (0.50 + 0.50 * s_bl) + (b_drums[b_lead_s:] + b_bass[b_lead_s:]) * s_bl + b_vox[b_lead_s:] * np.clip((t_bl - 0.20) / 0.80, 0.0, 1.0)
        out[b_m0:b_m0 + b_full_s] += b_mix
        return out, s_pull, b_full_s, gb, recipe, f"{meta_str} | vox_rel={t_vox_rel:.1f}s"

    if recipe == "hpf_svf_wash":
        n_bars_build = 1 if (beat_a * 4.0) > 2.2 else 2
        s_b0 = int(round(A["downbeats"][max(0, idx_end_a - n_bars_build)] * SR))
        s_b1 = s_ex
        beat8_s = int(round(beat_a * SR))
        s_dry_close = max(s_b0 + beat8_s, s_b1 - beat8_s)
        sweep_s = s_dry_close - s_b0
        warm_s = min(beat8_s, s_b0)
        mid_s = sweep_s // 2
        svf_out = causal_svf_hpf(
            A["audio"][s_b0 - warm_s:s_dry_close],
            np.concatenate([np.full(warm_s, 35.0), np.geomspace(35.0, 180.0, mid_s), np.geomspace(180.0, 1150.0, sweep_s - mid_s)]),
            np.concatenate([np.full(warm_s, 0.72), np.linspace(0.80, 1.05, sweep_s)]),
        )[warm_s:]
        b1_s = min(beat8_s, sweep_s)
        bl = np.sin(0.5 * np.pi * np.linspace(0.0, 1.0, b1_s))[:, None]
        svf_out[:b1_s] = A["audio"][s_b0:s_b0 + b1_s] * (1.0 - bl) + svf_out[:b1_s] * bl
        nf = min(int(0.012 * SR), sweep_s)
        svf_out[-nf:] *= np.cos(0.5 * np.pi * np.linspace(0.0, 1.0, nf))[:, None]

        wash_send_s = sweep_s - mid_s
        decay_b_s = int(round(beat_b * 1.2 * SR))
        ebuf = np.zeros((wash_send_s + beat8_s + decay_b_s, 2), dtype=np.float64)
        ebuf[:wash_send_s] = svf_out[mid_s:] * np.linspace(0.25, 1.0, wash_send_s)[:, None]
        wet = running_djm_echo(ebuf, int(round(beat_a * 0.5 * SR)), feedback=0.48, cross=0.25) * 0.55
        b_rel = wash_send_s + beat8_s
        wet[b_rel:b_rel + decay_b_s] *= np.cos(0.5 * np.pi * np.linspace(0.0, 1.0, decay_b_s))[:, None] ** 1.4

        b_off = first_audible_offset(B["audio"], s_b_start)
        b_m0 = max(0, (sweep_s + beat8_s) - b_off)
        b_tail_len = decay_b_s + b_off
        total_len = b_m0 + b_tail_len
        out = np.zeros((total_len, 2), dtype=np.float64)
        out[:sweep_s] = svf_out
        out[mid_s:min(total_len, mid_s + len(wet))] += wet[:min(len(wet), total_len - mid_s)]
        b_seg = B["audio"][s_b_start:s_b_start + b_tail_len].copy() * gb
        ni = min(int(0.004 * SR), len(b_seg))
        b_seg[:ni] *= np.sin(0.5 * np.pi * np.linspace(0.0, 1.0, ni))[:, None]
        out[b_m0:b_m0 + len(b_seg)] += b_seg
        return out, s_b0, s_b_start + b_tail_len, gb, recipe, f"{meta_str} | sweep={(s_b1-s_b0)/SR:.2f}s"

    if recipe == "echo_out_djm":
        send_s = int(round(beat_a * 2.0 * SR))
        gap_s = int(round(beat_a * (3.0 if beat_a * 2.0 < 0.95 else 2.0) * SR))
        decay_b_s = int(round(beat_b * 1.4 * SR))
        s_a0 = max(0, s_ex - send_s)
        actual_send_s = s_ex - s_a0
        dry_a = A["audio"][s_a0:s_ex].copy()
        nf = min(int(0.012 * SR), actual_send_s)
        dry_a[-nf:] *= np.cos(0.5 * np.pi * np.linspace(0.0, 1.0, nf))[:, None]

        ebuf = np.zeros((actual_send_s + gap_s + decay_b_s, 2), dtype=np.float64)
        send_src = A["stems"]["vocals"][s_a0:s_ex] + A["stems"]["other"][s_a0:s_ex] + 0.45 * A["stems"]["drums"][s_a0:s_ex]
        ramp1 = min(int(round(beat_a * SR)), actual_send_s)
        s_env = np.ones((actual_send_s, 1), dtype=np.float64)
        s_env[:ramp1, 0] = np.sin(0.5 * np.pi * np.linspace(0.0, 1.0, ramp1))
        s_env[-nf:, 0] *= np.cos(0.5 * np.pi * np.linspace(0.0, 1.0, nf))
        ebuf[:actual_send_s] = send_src * s_env
        wet = running_djm_echo(ebuf, int(round(beat_a * 0.5 * SR)), feedback=0.56, cross=0.25) * 0.52
        b_rel = actual_send_s + gap_s
        wet[b_rel:b_rel + decay_b_s] *= np.cos(0.5 * np.pi * np.linspace(0.0, 1.0, decay_b_s))[:, None] ** 1.4

        b_off = first_audible_offset(B["audio"], s_b_start)
        b_m0 = max(0, b_rel - b_off)
        b_tail_len = decay_b_s + b_off
        total_len = b_m0 + b_tail_len
        out = np.zeros((total_len, 2), dtype=np.float64)
        out[:actual_send_s] = dry_a
        out[:min(total_len, len(wet))] += wet[:min(len(wet), total_len)]
        b_seg = B["audio"][s_b_start:s_b_start + b_tail_len].copy() * gb
        ni = min(int(0.004 * SR), len(b_seg))
        b_seg[:ni] *= np.sin(0.5 * np.pi * np.linspace(0.0, 1.0, ni))[:, None]
        out[b_m0:b_m0 + len(b_seg)] += b_seg
        return out, s_a0, s_b_start + b_tail_len, gb, recipe, f"{meta_str} | gap={gap_s/SR:.2f}s"

    if recipe == "vinyl_brake_platter":
        n_beats = max(3, int(round(2.15 / beat_a)))
        brake_sec = float(np.clip(n_beats * beat_a, 1.85, 2.45))
        n_out = int(round(brake_sec * SR))
        s_a0 = max(0, s_ex - int(round(brake_sec * 0.48 * SR)))
        fx = vinyl_brake_true_platter(A["audio"], s_a0, n_out)
        breath = np.zeros((int(0.11 * SR), 2), dtype=np.float64)
        b_head = int(0.05 * SR)
        b_seg = B["audio"][s_b_start:s_b_start + b_head].copy() * gb
        ni = min(int(0.005 * SR), len(b_seg))
        b_seg[:ni] *= np.sin(0.5 * np.pi * np.linspace(0.0, 1.0, ni))[:, None]
        return np.vstack([fx, breath, b_seg]), s_a0, s_b_start + b_head, gb, recipe, f"{meta_str} | brake={brake_sec:.2f}s"

    nf = int(0.03 * SR)
    a_end = A["audio"][max(0, s_ex - nf):s_ex].copy()
    a_end *= np.cos(0.5 * np.pi * np.linspace(0.0, 1.0, len(a_end)))[:, None]
    breath = np.zeros((int(0.12 * SR), 2), dtype=np.float64)
    b_head = int(0.05 * SR)
    b_seg = B["audio"][s_b_start:s_b_start + b_head].copy() * gb
    ni = min(int(0.006 * SR), len(b_seg))
    b_seg[:ni] *= np.sin(0.5 * np.pi * np.linspace(0.0, 1.0, ni))[:, None]
    return np.vstack([a_end, breath, b_seg]), max(0, s_ex - nf), s_b_start + b_head, gb, "clean_segue", meta_str
