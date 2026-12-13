#!/usr/bin/env python3
"""Offline AutoMix worker: window analysis, shared planner and bridge DSP."""

import array
import bisect
import inspect
import io
import json
import math
import os
import shutil
import subprocess
import sys
import tempfile
import time
import wave

VERSION = 1
MAX_WINDOW_S = 28.0
MAX_BEATS = 4096
MAX_JSON_BYTES = 262144
CEILING = 0.84
RATES = (44100, 48000)
STEMS = ("drums", "bass", "other", "vocals")


class RenderRefusal(ValueError):
    def __init__(self, message, code):
        super().__init__(message)
        self.code = code


def clamp(v, lo, hi):
    return lo if v < lo else (hi if v > hi else v)


def zeros(n):
    n = max(0, int(n))
    return array.array("d", [0.0]) * n


def stereo_zeros(n):
    return [zeros(n), zeros(n)]


def clone_st(x):
    return [array.array("d", ch) for ch in x]


def slice_st(x, a, b):
    a = clamp(int(a), 0, len(x[0]))
    b = clamp(int(b), a, len(x[0]))
    return [array.array("d", ch[a:b]) for ch in x]


def scale_st(x, g):
    return [array.array("d", (v * g for v in ch)) for ch in x]


def add_st(dst, src, offset=0, gain=1.0):
    offset = int(offset)
    for c in range(2):
        ch = dst[c]
        for i, v in enumerate(src[c]):
            j = offset + i
            if 0 <= j < len(ch):
                ch[j] += v * gain


def rms_db(x, a=0, b=None):
    b = len(x[0]) if b is None else min(int(b), len(x[0]))
    a = clamp(int(a), 0, b)
    s = 0.0
    n = 0
    for ch in x:
        for i in range(a, b):
            v = ch[i]
            s += v * v
            n += 1
    if n == 0:
        return -90.0
    return 20.0 * math.log10(math.sqrt(s / n) + 1e-9)


def peak_st(x, a=0, b=None):
    b = len(x[0]) if b is None else min(int(b), len(x[0]))
    a = clamp(int(a), 0, b)
    return max((abs(ch[i]) for ch in x for i in range(a, b)), default=0.0)


def max_diff(a, b):
    return max((abs(a[c][i] - b[c][i]) for c in range(2) for i in range(min(len(a[c]), len(b[c])))), default=0.0)


def fade_env(n, kind, lo=0.0, hi=1.0):
    if n <= 0:
        return []
    env = []
    for i in range(n):
        p = clamp((i / max(1, n - 1) - lo) / max(1e-12, hi - lo), 0.0, 1.0)
        if kind == "cos":
            env.append(math.cos(0.5 * math.pi * p))
        elif kind == "sin":
            env.append(math.sin(0.5 * math.pi * p))
        else:
            env.append(p)
    return env


def apply_env(x, env, start=0):
    start = int(start)
    for c in range(2):
        ch = x[c]
        for i, g in enumerate(env):
            j = start + i
            if 0 <= j < len(ch):
                ch[j] *= g


def read_wav(path):
    with wave.open(path, "rb") as w:
        rate = w.getframerate()
        channels = w.getnchannels()
        width = w.getsampwidth()
        frames = w.getnframes()
        if rate not in RATES or channels != 2 or width != 2:
            raise ValueError("unsupported WAV: rate=%d channels=%d width=%d" % (rate, channels, width))
        raw = w.readframes(frames)
    if len(raw) != frames * 4:
        raise ValueError("truncated WAV data")
    smp = array.array("h")
    smp.frombytes(raw)
    if sys.byteorder != "little":
        smp.byteswap()
    out = [array.array("d", (smp[i] / 32768.0 for i in range(0, len(smp), 2))),
           array.array("d", (smp[i + 1] / 32768.0 for i in range(0, len(smp), 2)))]
    return out, rate


def write_wav(path, x, rate):
    n = len(x[0])
    smp = array.array("h")
    for i in range(n):
        for c in range(2):
            smp.append(int(clamp(round(x[c][i] * 32767.0), -32768, 32767)))
    if sys.byteorder != "little":
        smp.byteswap()
    with wave.open(path, "wb") as w:
        w.setnchannels(2)
        w.setsampwidth(2)
        w.setframerate(rate)
        w.writeframes(smp.tobytes())


def resample_st(x, src_rate, dst_rate, workdir, tag):
    if src_rate == dst_rate:
        return clone_st(x)
    inp = os.path.join(workdir, "rs_%s_in.wav" % tag)
    out = os.path.join(workdir, "rs_%s_out.wav" % tag)
    write_wav(inp, x, src_rate)
    subprocess.run(["ffmpeg", "-y", "-v", "error", "-i", inp, "-ar", str(dst_rate), "-ac", "2", "-c:a", "pcm_s16le", out], check=True)
    y, _ = read_wav(out)
    return y


def stretch_float(seg, ratio, rate, workdir):
    if abs(ratio - 1.0) < 0.002 or len(seg[0]) < 100:
        return clone_st(seg)
    inp = os.path.join(workdir, "rb_in.wav")
    out = os.path.join(workdir, "rb_out.wav")
    write_wav(inp, scale_st(seg, 0.5), rate)
    subprocess.run(["rubberband", "-q", "-3", "-t", "%.6f" % (1.0 / ratio), inp, out],
                   check=True, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    y, _ = read_wav(out)
    return scale_st(y, 2.0)


def causal_svf_hpf(seg, freqs, qs, rate):
    n = len(seg[0])
    out = stereo_zeros(n)
    ic1 = [0.0, 0.0]
    ic2 = [0.0, 0.0]
    k = 1.0 / clamp(qs[0], 0.5, 1.5)
    a1 = a2 = a3 = 0.0
    for start in range(0, n, 32):
        end = min(n, start + 32)
        fc = clamp(freqs[min(start, len(freqs) - 1)], 25.0, rate * 0.40)
        q = clamp(qs[min(start, len(qs) - 1)], 0.5, 1.5)
        g = math.tan(math.pi * fc / rate)
        k = 1.0 / q
        a1 = 1.0 / (1.0 + g * (g + k))
        a2 = g * a1
        a3 = g * a2
        for c in range(2):
            src = seg[c]
            dst = out[c]
            ci1 = ic1[c]
            ci2 = ic2[c]
            for i in range(start, end):
                v0 = src[i]
                v3 = v0 - ci2
                v1 = a1 * ci1 + a2 * v3
                v2 = ci2 + a2 * ci1 + a3 * v3
                ci1 = 2.0 * v1 - ci1
                ci2 = 2.0 * v2 - ci2
                dst[i] = v0 - k * v1 - v2
            ic1[c] = ci1
            ic2[c] = ci2
    return out


def running_djm_echo(send, delay, feedback, cross, rate):
    n = len(send[0])
    d = max(1, int(delay))
    wet = stereo_zeros(n)
    a_lp = math.exp(-2.0 * math.pi * 5000.0 / rate)
    a_hp = math.exp(-2.0 * math.pi * 250.0 / rate)
    lp_state = [0.0, 0.0]
    hp_prev_x = [0.0, 0.0]
    hp_prev_y = [0.0, 0.0]
    fb_direct = feedback * (1.0 - cross)
    fb_cross = feedback * cross
    for i in range(d, n):
        j = i - d
        raw0 = send[0][j] + fb_direct * wet[0][j] + fb_cross * wet[1][j]
        raw1 = send[1][j] + fb_direct * wet[1][j] + fb_cross * wet[0][j]
        lp_state[0] = (1.0 - a_lp) * raw0 + a_lp * lp_state[0]
        lp_state[1] = (1.0 - a_lp) * raw1 + a_lp * lp_state[1]
        hp0 = a_hp * (hp_prev_y[0] + lp_state[0] - hp_prev_x[0])
        hp1 = a_hp * (hp_prev_y[1] + lp_state[1] - hp_prev_x[1])
        hp_prev_x[0] = lp_state[0]
        hp_prev_x[1] = lp_state[1]
        hp_prev_y[0] = hp0
        hp_prev_y[1] = hp1
        wet[0][i] = hp0
        wet[1][i] = hp1
    return wet


def progressive_lpf(seg, rate, n_out):
    freqs = [12000.0 * (480.0 / 12000.0) ** (i / 5.0) for i in range(6)]
    stages = []
    for fc in freqs:
        a = math.exp(-2.0 * math.pi * min(fc, rate * 0.45) / rate)
        out = stereo_zeros(len(seg[0]))
        for c in range(2):
            src = seg[c]
            s = src[0] if len(src) else 0.0
            dst = out[c]
            for i, v in enumerate(src):
                s = (1.0 - a) * v + a * s
                dst[i] = s
        stages.append(out)
    filt = stereo_zeros(len(seg[0]))
    chunk = max(1, len(seg[0]) / 5.0)
    for k in range(5):
        i0 = min(len(seg[0]), int(round(k * chunk)))
        i1 = min(len(seg[0]), int(round((k + 1) * chunk)))
        p = fade_env(max(0, i1 - i0), "linear")
        for c in range(2):
            for j, w in enumerate(p):
                filt[c][i0 + j] = stages[k][c][i0 + j] * (1.0 - w) + stages[k + 1][c][i0 + j] * w
    return filt


def vinyl_brake(audio, s_start, n_out, rate):
    n_out = max(1, int(n_out))
    speed = [max(0.015, (1.0 - (i / max(1, n_out - 1)) ** 1.15) ** 1.45) for i in range(n_out)]
    pos = []
    acc = 0.0
    for v in speed:
        acc += v
        pos.append(acc - speed[0])
    n_src = int(math.ceil(pos[-1])) + 2
    consumed = min(n_src, max(0, len(audio[0]) - s_start))
    src = slice_st(audio, s_start, s_start + consumed)
    if len(src[0]) < n_src:
        src[0].extend(zeros(n_src - len(src[0])))
        src[1].extend(zeros(n_src - len(src[1])))
    out = stereo_zeros(n_out)
    for c in range(2):
        src_ch = src[c]
        last = len(src_ch) - 1
        for i, p in enumerate(pos):
            p = clamp(p, 0.0, last)
            j = min(int(math.floor(p)), max(0, last - 1))
            f = p - j
            out[c][i] = src_ch[j] * (1.0 - f) + src_ch[min(j + 1, last)] * f
    filt = progressive_lpf(out, rate, n_out)
    fade = fade_env(n_out, "cos", 0.80, 1.0)
    apply_env(filt, fade)
    return filt, speed[0], consumed


def first_audible_offset(audio, s_start, rate):
    win = max(1, int(0.005 * rate))
    limit = min(len(audio[0]) - win, s_start + int(0.25 * rate))
    for i in range(max(0, s_start), limit, win):
        if rms_db(audio, i, i + win) >= -26.0:
            return i - s_start
    return 0


def reconstruction_error(dry, stems):
    err = 0.0
    for c in range(2):
        for i, v in enumerate(dry[c]):
            total = 0.0
            for name in STEMS:
                total += stems[name][c][i]
            err = max(err, abs(v - total))
    return err


def synthetic_stems(dry, levels):
    out = {}
    for name in STEMS:
        g = 10.0 ** (float(levels.get(name, -60.0)) / 20.0)
        out[name] = scale_st(dry, g)
    residual = clone_st(dry)
    for name in STEMS:
        for c in range(2):
            for i, v in enumerate(out[name][c]):
                residual[c][i] -= v
    before = max((abs(v) for c in range(2) for v in residual[c]), default=0.0)
    for c in range(2):
        for i, v in enumerate(residual[c]):
            out["other"][c][i] += v
    return out, before


def median(vals):
    v = sorted(vals)
    n = len(v)
    if n == 0:
        return 0.0
    return v[n // 2] if n % 2 else 0.5 * (v[n // 2 - 1] + v[n // 2])


def local_beat_sec(beats, bpm, t_ref):
    if len(beats) >= 2:
        idx = bisect.bisect_left(beats, t_ref)
        lo = max(0, idx - 5)
        hi = min(len(beats), idx + 1)
        diffs = [beats[i + 1] - beats[i] for i in range(lo, hi - 1)]
        diffs = [d for d in diffs if 0.25 < d < 1.5]
        if diffs:
            return median(diffs)
    return 60.0 / bpm if bpm > 0 else 0.5


def natural_eof(audio, rate):
    step = max(1, int(0.1 * rate))
    n = len(audio[0])
    for i in range(max(0, n - step), 0, -step):
        if rms_db(audio, i, min(n, i + step)) > -48.0:
            return min(n, i + step + int(0.15 * rate))
    return n


def bounded_natural_exit(audio, rate):
    dur = len(audio[0]) / rate
    return clamp(natural_eof(audio, rate) / rate, max(0.0, dur - 18.0), dur)


def auto_pick_exit(feat, audio, rate):
    dur = len(audio[0]) / rate
    down = feat["downbeats"]
    nat = natural_eof(audio, rate) / rate
    p85 = float(feat.get("energy_db", -12.0)) + 6.0
    min_exit = max(0.0, dur - 18.0)
    cand = [i for i, t in enumerate(down) if min_exit <= t <= nat - 0.4]
    for i in reversed(cand):
        t = float(down[i])
        s0 = max(0, int((t - 2.0) * rate))
        s1 = int(t * rate)
        if rms_db(audio, s0, s1) >= p85 - 11.0:
            return t, i, (nat - t) <= 4.0
    return bounded_natural_exit(audio, rate), None, True


def select_exit(feat, audio, rate):
    dur = len(audio[0]) / rate
    lower = max(0.0, dur - 18.0)
    upper = bounded_natural_exit(audio, rate)
    planned = feat.get("planned_exit")
    if planned and finite_number(planned.get("t", -1)):
        t = float(planned["t"])
        if lower - 1e-9 <= t <= upper + 1e-9:
            idx = int(planned.get("idx", -1))
            return t, (None if idx < 0 else idx), upper
    return auto_pick_exit(feat, audio, rate)[:2] + (upper,)


def finite_number(v):
    try:
        return math.isfinite(float(v))
    except (TypeError, ValueError):
        return False


def analyze_entry(feat, down, audio, rate):
    intro = clamp(float(feat.get("intro_end", 0.0)), 0.0, MAX_B_INTRO_SKIP_S)
    feasible = [i for i, t in enumerate(down) if 0.0 <= t <= MAX_B_INTRO_SKIP_S + 1e-9]
    if not feasible:
        return {"t_drop": 0.0, "s_drop": 0, "has_intro": False, "has_drop": False}
    if 0.0 < intro <= MAX_B_INTRO_SKIP_S:
        idx = min(feasible, key=lambda i: abs(down[i] - intro))
    else:
        lv = feat.get("levels", {})
        energy = float(lv.get("drums", -90.0)) + float(lv.get("bass", -90.0))
        idx = next((i for i in feasible if energy > -44.0), feasible[0])
    t_drop = clamp(float(down[idx]), 0.0, MAX_B_INTRO_SKIP_S)
    return {"t_drop": t_drop, "s_drop": int(round(t_drop * rate)),
            "has_intro": True, "has_drop": True}


MAX_B_INTRO_SKIP_S = 8.0


def bpm_ratio_ok(bpm_a, bpm_b):
    if bpm_a <= 0 or bpm_b <= 0:
        return False
    ratios = [bpm_a / bpm_b, bpm_a / (2.0 * bpm_b), (2.0 * bpm_a) / bpm_b]
    return min(abs(r - 1.0) for r in ratios) <= 0.075


def find_vocal_release(feat, t_around):
    rel = feat.get("levels", {}).get("vocal_release", t_around)
    return clamp(float(rel), 0.0, float(feat.get("duration_s", t_around)))


def measure_vocal_release(vocals, t_exit, rate):
    end = int(round(t_exit * rate))
    start = max(0, end - int(round(4.0 * rate)))
    win = max(1, int(round(0.05 * rate)))
    peak_db = rms_db(vocals, start, end)
    threshold = max(-32.0, peak_db - 8.0)
    last = None
    for i in range(start, max(start, end - win + 1), win):
        if rms_db(vocals, i, min(end, i + win)) >= threshold:
            last = min(end, i + win)
    return (last or end) / rate


def measure_rhythmic_drop(dry, stems, down, rate):
    rhythm = [array.array("d", (stems["drums"][c][i] + stems["bass"][c][i]
                                 for i in range(len(dry[c])))) for c in range(2)]
    win = min(len(dry[0]), int(round(0.6 * rate)))
    for t in down:
        if t < 0.0 or t > MAX_B_INTRO_SKIP_S + 1e-9 or t + win > len(dry[0]):
            break
        if t + win > len(rhythm[0]):
            break
        s = int(round(t * rate))
        post = rms_db(rhythm, s, s + win)
        pre = rms_db(rhythm, max(0, s - int(round(0.4 * rate))), s)
        if post >= -26.0 and post - pre >= 3.0:
            return t, True
    return 0.0, False


def match_gain_b(feat_a, feat_b):
    ra = float(feat_a.get("levels", {}).get("a_ref_db", feat_a.get("energy_db", -20.0)))
    rb = float(feat_b.get("levels", {}).get("b_body_db", feat_b.get("energy_db", -20.0)))
    return clamp(ra - rb, -4.0, 4.0)


def plan(feat_a, feat_b, history, rate, qa, audio_a=None):
    beats_a = feat_a["beats"]
    down_a = feat_a["downbeats"]
    audio_a_len = int(feat_a["frames"])
    audio_b_len = int(feat_b["frames"])
    if audio_a is None:
        audio_a = [zeros(audio_a_len), zeros(audio_a_len)]
    t_exit, idx_a, natural = select_exit(feat_a, audio_a, rate)
    s_exit = min(audio_a_len, int(round(t_exit * rate)))
    entry = analyze_entry(feat_b, feat_b["downbeats"], None, rate)
    bpm_a = float(feat_a.get("bpm", 0.0))
    bpm_b = float(feat_b.get("bpm", 0.0))
    beat_a = local_beat_sec(beats_a, bpm_a, t_exit)
    beat_b = local_beat_sec(feat_b["beats"], bpm_b, entry["t_drop"])
    bpm_ok = bpm_ratio_ok(bpm_a, bpm_b)
    lv_a = feat_a.get("levels", {})
    lv_b = feat_b.get("levels", {})
    vox_db = float(lv_a.get("vocals", -90.0))
    bass_db = float(lv_a.get("bass", -90.0))
    rhythm_db = float(lv_a.get("rhythm_db", max(float(lv_a.get("drums", -90.0)), float(lv_a.get("bass", -90.0))) + 3.0))
    drop_db = float(lv_b.get("drop_rhythm", -90.0))
    intro_oth = float(lv_b.get("intro_other", -90.0))
    intro_vox = float(lv_b.get("intro_vocals", -90.0))
    gb_db = match_gain_b(feat_a, feat_b)
    release = find_vocal_release(feat_a, t_exit)

    airgap = None
    d_idx = bisect.bisect_left(feat_b["downbeats"], entry["t_drop"])
    if d_idx < len(feat_b["downbeats"]) and abs(feat_b["downbeats"][d_idx] - entry["t_drop"]) > 1e-6:
        d_idx = max(0, d_idx - 1)
    gap_beats = 3 if bpm_b >= 115.0 else 2
    if bpm_ok and idx_a is not None and idx_a >= 4 and entry["has_drop"] and len(feat_b["downbeats"]) > 0:
        for na in (4, 8):
            for nb in (4, 8):
                half = nb // 2
                if idx_a - na < 0 or d_idx < half or d_idx + half >= len(feat_b["downbeats"]):
                    continue
                da = down_a[idx_a] - down_a[idx_a - na]
                db = feat_b["downbeats"][d_idx + half] - feat_b["downbeats"][d_idx - half]
                if not (6.0 <= db <= 19.0) or abs(da / db - 1.0) > 0.075:
                    continue
                beat_ov = db / (nb * 4.0)
                gap_s = beat_ov * gap_beats
                if not (1.0 - 1e-9 <= gap_s <= 1.45 + 1e-9):
                    continue
                overlap = int(round(db * rate))
                if overlap <= 0 or overlap > audio_b_len - int(round(feat_b["downbeats"][d_idx - half] * rate)):
                    continue
                airgap = {"na": na, "nb": nb, "ratio": da / db, "idx_b": d_idx - half,
                          "gap_beats": gap_beats, "gap_s": gap_s, "bar_s": 4.0 * beat_ov}
                break
            if airgap:
                break

    bar_a_s = (down_a[idx_a] - down_a[idx_a - 1]) if idx_a is not None and idx_a >= 1 else 4.0 * beat_a
    hpf_bars = 1 if bar_a_s > 0 and 240.0 / bar_a_s <= 108.0 else 2
    hpf_sweep = hpf_bars * bar_a_s
    hpf_ok = (bass_db > -14.5 and drop_db > -14.0 and idx_a is not None and idx_a >= 2
              and bpm_ok and entry["has_drop"] and 2.4 - 1e-9 <= hpf_sweep <= 3.9 + 1e-9)
    acapella_ok = (vox_db > -21.0 and intro_oth > -28.0 and intro_vox < -24.0
                   and release <= t_exit - 0.05 + 1e-9)
    echo_ok = rhythm_db > -22.0 or vox_db > -22.0
    vinyl_ok = rhythm_db > -24.0
    heavy_to_airy = bass_db > -12.0 and drop_db < rhythm_db - 3.0

    candidates = []
    if airgap and not heavy_to_airy:
        candidates.append(("airgap_drop", 11.5))
    if hpf_ok:
        candidates.append(("hpf_svf_wash", 12.0 if heavy_to_airy else 9.8))
    if acapella_ok:
        candidates.append(("acapella_smooth_bed", 9.6))
    if echo_ok:
        candidates.append(("echo_out_djm", 9.5))
    if vinyl_ok:
        candidates.append(("vinyl_brake_platter", 9.0 + (1.2 if not bpm_ok else 0.0)))

    scored = []
    used = [h if isinstance(h, str) else h.get("recipe", "") for h in history]
    for name, base in candidates:
        dist = used.index(name) + 1 if name in used else 99
        penalty = 24.0 / dist if dist <= 4 else 0.0
        scored.append((base - penalty, name))
    scored.sort(key=lambda p: (-p[0], p[1]))
    recipe = scored[0][1] if scored else "clean_segue"

    if recipe == "clean_segue":
        t_exit, idx_a = natural, None
        s_exit = min(audio_a_len, int(round(t_exit * rate)))

    b_entry = 0
    if recipe == "hpf_svf_wash":
        b_entry = min(entry["s_drop"], int(MAX_B_INTRO_SKIP_S * rate))
        b_entry = min(b_entry, max(0, audio_b_len - 1))
    elif recipe == "airgap_drop":
        b_entry = min(int(round(feat_b["downbeats"][airgap["idx_b"]] * rate)), max(0, audio_b_len - 1))

    a_start = max(0, s_exit - int(round(beat_a * 2.0 * rate)))
    if recipe == "vinyl_brake_platter":
        a_start = max(0, s_exit - int(round(clamp(max(3, int(round(2.15 / beat_a))) * beat_a, 1.85, 2.45) * 0.48 * rate)))
    out = {"recipe": recipe, "a_exit": s_exit, "a_exit_idx": -1 if idx_a is None else idx_a,
           "a_start": a_start, "b_entry": b_entry, "gain_b_db": gb_db,
           "gain_b": 10.0 ** (gb_db / 20.0), "bpm_a": bpm_a, "bpm_b": bpm_b,
           "beat_a_s": beat_a, "beat_b_s": beat_b, "airgap": airgap,
           "bar_a_s": bar_a_s, "hpf_bars": hpf_bars, "hpf_sweep_s": hpf_sweep,
           "gap_beats": gap_beats, "vocal_release": release, "candidates": [n for _, n in scored]}
    out["b_resume"] = min(audio_b_len, b_entry + int(round(beat_b * 2.0 * rate)))
    if recipe == "airgap_drop":
        ag = airgap
        t_a0 = down_a[idx_a - ag["na"]]
        t_b0 = feat_b["downbeats"][ag["idx_b"]]
        out["a_start"] = int(round(t_a0 * rate))
        out["b_resume"] = min(audio_b_len, int(round((t_b0 + ag["nb"] * ag["bar_s"]) * rate)))
    qa["candidates"] = out["candidates"]
    return out


def bar_beat_seconds(ag, feat_b, rate):
    half = ag["nb"] // 2
    d = ag["idx_b"] + half
    return (feat_b["downbeats"][d + half] - feat_b["downbeats"][d - half]) / (ag["nb"] * 4.0)


def stereo_limit_preserve_entry(x, edges):
    peak = peak_st(x)
    if peak <= CEILING:
        return x, False, peak
    g = CEILING / peak
    e = min(max(1, edges), max(1, len(x[0]) // 2))
    env = fade_env(e, "sin")
    y = scale_st(x, g)
    for c in range(2):
        for i, w in enumerate(env):
            y[c][i] = x[c][i] * (1.0 - w) + y[c][i] * w
    return y, True, peak


def ramp_to_unmodified_b(x, unmodified, rate):
    n = min(int(round(0.25 * rate)), len(x[0]), len(unmodified[0]))
    if n <= 0:
        return 0
    at = len(x[0]) - n
    for c in range(2):
        for i in range(n):
            p = i / max(1, n - 1)
            w = p * p * (3.0 - 2.0 * p)
            src = unmodified[c][len(unmodified[0]) - n + i]
            x[c][at + i] = x[c][at + i] * (1.0 - w) + src * w
    return n


def find_safe_run(audio, lo, hi, width, latest=False):
    lo = max(0, int(lo))
    hi = min(len(audio[0]), int(hi))
    if width <= 0 or hi - lo < width:
        return None
    c0, c1 = audio[0], audio[1]
    run = 0
    for i in range(hi - 1, lo - 1, -1) if latest else range(lo, hi):
        if abs(c0[i]) > CEILING or abs(c1[i]) > CEILING:
            run = 0
        else:
            run += 1
            if run == width:
                return i if latest else i + 1 - width
    return None


def boundary_hot(audio_a, a_start, audio_b, b_resume, rate):
    post_n = int(0.01 * rate)
    return (peak_st(audio_a, a_start, a_start + post_n) > CEILING,
            peak_st(audio_b, b_resume, b_resume + post_n) > CEILING)


def render_airgap(A, B, sa, plan, rate, workdir, qa):
    ag = plan["airgap"]
    a0 = plan["a_start"]
    a1 = plan["a_exit"]
    d = ag["idx_b"]
    t_b0 = B["downbeats"][d]
    b0 = plan["b_entry"]
    beat = bar_beat_seconds(ag, B, rate)
    ov_len = int(round(ag["nb"] * ag["bar_s"] * rate))
    ov_len = min(ov_len, len(B["audio"][0]) - b0)
    if ov_len <= 0:
        return None
    ratio = ag["ratio"]
    sa2 = {}
    for name in STEMS:
        seg = slice_st(A["stems"][name], a0, min(len(A["audio"][0]), a1))
        st = stretch_float(seg, ratio, rate, workdir)
        if name == "other":
            qa["airgap_stretch_in"] = len(seg[0])
            qa["airgap_stretch_out"] = len(st[0])
        if abs(len(st[0]) - ov_len) > max(4, int(0.005 * rate)):
            return None
        if len(st[0]) < ov_len:
            st[0].extend(zeros(ov_len - len(st[0])))
            st[1].extend(zeros(ov_len - len(st[1])))
        sa2[name] = slice_st(st, 0, ov_len)
    gb = plan["gain_b"]
    sb = {k: scale_st(slice_st(B["stems"][k], b0, b0 + ov_len), gb) for k in STEMS}
    b_audio = slice_st(B["audio"], b0, b0 + ov_len)
    bars = [min(ov_len, int(round((B["downbeats"][min(d + k, len(B["downbeats"]) - 1)] - t_b0) * rate))) for k in range(ag["nb"] + 1)]
    q1 = min(ov_len, bars[ag["nb"] // 4])
    mid = min(ov_len, bars[ag["nb"] // 2])
    beat_s = max(1, int(round(beat * rate)))
    gap_beats = ag["gap_beats"]
    gap_start = max(int(q1 * 0.5), mid - beat_s * gap_beats)
    gap_start = clamp(gap_start, 0, max(0, mid - 1))
    ov = stereo_zeros(ov_len)
    t_pre = fade_env(gap_start, "linear", 0.30, 1.0)
    for i in range(gap_start):
        g = math.cos(0.5 * math.pi * t_pre[i])
        for c in range(2):
            v = sa2["bass"][c][i] * g + sa2["drums"][c][i] + sa2["other"][c][i] + sa2["vocals"][c][i] + sb["drums"][c][i] * (0.60 * math.sin(0.5 * math.pi * (i / max(1, gap_start - 1))))
            ov[c][i] = v
    n_cut = min(int(0.015 * rate), gap_start)
    if n_cut > 0:
        apply_env(ov, fade_env(n_cut, "cos"), gap_start - n_cut)
    send_s = min(gap_start, beat_s * 2)
    ebuf = stereo_zeros(send_s + (mid - gap_start) + (ov_len - mid))
    src0 = max(0, gap_start - send_s)
    for c in range(2):
        for i in range(send_s):
            ebuf[c][i] = (sa2["vocals"][c][src0 + i] + 0.50 * sa2["other"][c][src0 + i]) * math.sin(0.5 * math.pi * (i / max(1, send_s - 1)))
    wet = scale_st(running_djm_echo(ebuf, int(round(beat * 0.75 * rate)), 0.52, 0.25, rate), 0.60)
    for c in range(2):
        for i in range(send_s):
            ov[c][gap_start - send_s + i] += wet[c][i] * 0.5
        for i in range(mid - gap_start):
            ov[c][gap_start + i] = wet[c][send_s + i]
        sec = ov_len - mid
        env = [math.cos(0.5 * math.pi * p) ** 1.5 for p in fade_env(sec, "linear")]
        for i in range(sec):
            ni = min(int(0.005 * rate), sec)
            g = math.sin(0.5 * math.pi * (i / max(1, ni - 1))) if i < ni else 1.0
            ov[c][mid + i] = b_audio[c][mid + i] * gb * g + wet[c][send_s + mid - gap_start + i] * env[i]
    qa["wet_pre_cut_peak"] = peak_st(scale_st(slice_st(wet, 0, send_s), 0.5))
    return ov, a0, min(a1, len(A["audio"][0])), min(len(B["audio"][0]), b0 + ov_len), gb


def render_acapella(A, B, sa, plan, rate, workdir, qa):
    audio_a = A["audio"]
    M0 = sa
    s_exit = plan["a_exit"]
    t_rel = clamp(plan["vocal_release"], M0 / rate, s_exit / rate)
    s_vox_end = clamp(int(round(t_rel * rate)), M0, s_exit)
    beat_a = plan["beat_a_s"]
    pull = min(3.4, max(2.4, beat_a * 4.0))
    s_pull = max(0, max(M0, s_vox_end - int(round(pull * rate))))
    b_beat = local_beat_sec(B["beats"], plan["bpm_b"], 1.0)
    lead_wanted = int(round(clamp(b_beat * 2.0, 1.0, 1.6) * rate))
    full = min(len(B["audio"][0]), int(round(clamp(b_beat * 4.0, 2.0, 3.2) * rate)))
    if full <= 0:
        return None
    m = s_vox_end - s_pull
    if m <= 0:
        return None
    taper = min(int(0.16 * rate), m, s_exit - s_vox_end)
    lead = min(lead_wanted, m, full)
    mix_start = m - lead
    total = mix_start + full
    out = stereo_zeros(total)
    bed = stereo_zeros(m + taper)
    for name in ("drums", "bass", "other"):
        add_st(bed, slice_st(A["stems"][name], s_pull, min(len(audio_a[0]), s_pull + m + taper)))
    vox = slice_st(A["stems"]["vocals"], s_pull, min(len(audio_a[0]), s_pull + m + taper))
    pull_s = min(int(round(beat_a * 1.5 * rate)), max(0, m // 2))
    warm_s = min(int(0.5 * rate), s_pull - M0)
    warm_start = s_pull - warm_s
    bed_warm = stereo_zeros(warm_s + pull_s)
    for name in ("drums", "bass", "other"):
        add_st(bed_warm, slice_st(A["stems"][name], warm_start, warm_start + warm_s), 0, 1.0)
        add_st(bed_warm, slice_st(A["stems"][name], s_pull, s_pull + pull_s), warm_s, 1.0)
    freqs = [30.0] * warm_s + [40.0 * (1800.0 / 40.0) ** (i / max(1, pull_s - 1)) for i in range(pull_s)]
    qs = [0.71] * warm_s + [0.75] * pull_s
    bed_filt = slice_st(causal_svf_hpf(bed_warm, freqs, qs, rate), warm_s, warm_s + pull_s)
    apply_env(bed_filt, [math.cos(0.5 * math.pi * p) ** 1.4 for p in fade_env(pull_s, "linear")])
    add_st(out, bed_filt)
    if taper > 0:
        apply_env(vox, fade_env(taper, "cos", 0, 1), max(0, len(vox[0]) - taper))
    add_st(out, vox, 0, 1.0)
    es0 = max(0, m - int(round(beat_a * 1.5 * rate)))
    eb = stereo_zeros(total - es0)
    vlen = min(max(0, len(vox[0]) - es0), len(eb[0]))
    if vlen > 0:
        seg = slice_st(vox, es0, es0 + vlen)
        apply_env(seg, [math.sin(0.5 * math.pi * p) for p in fade_env(vlen, "linear")])
        add_st(eb, scale_st(seg, 0.35))
    echo_wet = running_djm_echo(eb, max(1, int(round(beat_a * 0.5 * rate))), 0.40, 0.25, rate)
    qa["wet_pre_cut_peak"] = peak_st(scale_st(slice_st(echo_wet, es0, min(len(echo_wet[0]), es0 + vlen)), 0.35))
    add_st(out, echo_wet, es0)
    gb = plan["gain_b"]
    b_oth = scale_st(slice_st(B["stems"]["other"], 0, full), gb)
    hp_other = [array.array("d", b_oth[c]) for c in range(2)]
    a_hp = math.exp(-2.0 * math.pi * 160.0 / rate)
    for c in range(2):
        prev_x = 0.0
        prev_y = 0.0
        src = b_oth[c]
        for i, v in enumerate(src):
            y = a_hp * (prev_y + v - prev_x)
            prev_x = v
            prev_y = y
            hp_other[c][i] = y
    b_drums = scale_st(slice_st(B["stems"]["drums"], 0, full), gb)
    b_bass = scale_st(slice_st(B["stems"]["bass"], 0, full), gb)
    b_vox = scale_st(slice_st(B["stems"]["vocals"], 0, full), gb)
    dmix = stereo_zeros(full)
    lead = min(lead, full)
    for c in range(2):
        for i in range(lead):
            dmix[c][i] = hp_other[c][i] * (0.50 * math.sin(0.5 * math.pi * (i / max(1, lead - 1))))
        bl = full - lead
        for i in range(bl):
            p = i / max(1, bl - 1)
            s = math.sin(0.5 * math.pi * p)
            dmix[c][lead + i] = (hp_other[c][lead + i] * (0.50 * (1.0 - s))
                                 + b_oth[c][lead + i] * (0.50 + 0.50 * s)
                                 + (b_drums[c][lead + i] + b_bass[c][lead + i]) * s
                                 + b_vox[c][lead + i] * clamp((p - 0.20) / 0.80, 0.0, 1.0))
    add_st(out, dmix, mix_start)
    qa["acapella_b_lead"] = lead / rate
    return out, s_pull, min(len(audio_a[0]), s_pull + m + taper), min(len(B["audio"][0]), full), gb


def render_hpf(A, B, sa, plan, rate, workdir, qa):
    audio_a = A["audio"]
    s_exit = plan["a_exit"]
    beat = plan["beat_a_s"]
    n_bars = plan["hpf_bars"]
    down = A["downbeats"]
    exit_idx = max((i for i, t in enumerate(down) if int(round(t * rate)) <= s_exit), default=-1)
    if exit_idx < n_bars:
        return None
    s0 = int(round(down[exit_idx - n_bars] * rate))
    if s0 < sa:
        return None
    beat_s = max(1, int(round(beat * rate)))
    sweep = s_exit - s0
    if sweep <= 0:
        return None
    warm_start = max(sa, s0 - beat_s)
    if exit_idx - n_bars > 0:
        prev = int(round(down[exit_idx - n_bars - 1] * rate))
        if sa <= prev <= s0 and s0 - prev <= beat_s * 2:
            warm_start = prev
    warm = s0 - warm_start
    if warm < 0:
        return None
    mid = sweep // 2
    freqs = [35.0] * warm + [35.0 * (180.0 / 35.0) ** (i / max(1, mid - 1)) for i in range(mid)] + [180.0 * (1150.0 / 180.0) ** (i / max(1, sweep - mid - 1)) for i in range(sweep - mid)]
    qs = [0.72] * warm + [0.80 + (1.05 - 0.80) * (i / max(1, sweep - 1)) for i in range(sweep)]
    svf = slice_st(causal_svf_hpf(slice_st(audio_a, warm_start, s_exit), freqs, qs, rate), warm, warm + sweep)
    first = min(beat_s, sweep)
    blend = [math.sin(0.5 * math.pi * p) for p in fade_env(first, "linear")]
    raw = slice_st(audio_a, s0, s_exit)
    if len(raw[0]) < sweep:
        return None
    for c in range(2):
        for i in range(first):
            svf[c][i] = raw[c][i] * (1.0 - blend[i]) + svf[c][i] * blend[i]
    nf = min(int(0.012 * rate), sweep)
    if nf > 0:
        apply_env(svf, fade_env(nf, "cos"), sweep - nf)
    b_entry = plan["b_entry"]
    off = first_audible_offset(B["audio"], b_entry, rate)
    decay = int(round(plan["beat_b_s"] * 1.2 * rate))
    wash = sweep - mid
    eb = stereo_zeros(wash + beat_s + decay)
    seg = slice_st(svf, mid, sweep)
    for c in range(2):
        for i in range(wash):
            eb[c][i] = seg[c][i] * (0.25 + 0.75 * (i / max(1, wash - 1)))
    wet = scale_st(running_djm_echo(eb, max(1, int(round(beat * 0.5 * rate))), 0.48, 0.25, rate), 0.55)
    b_rel = wash + beat_s
    if b_rel + decay <= len(wet[0]):
        for c in range(2):
            for i in range(decay):
                wet[c][b_rel + i] *= math.cos(0.5 * math.pi * (i / max(1, decay - 1))) ** 1.4
    attack = mid + b_rel
    b_m0 = max(0, attack - off)
    tail = min(decay + off, len(B["audio"][0]) - b_entry)
    if tail <= 0:
        return None
    total = max(attack, b_m0 + tail)
    out = stereo_zeros(total)
    add_st(out, svf, 0, 1.0)
    add_st(out, wet, mid, 1.0)
    bseg = scale_st(slice_st(B["audio"], b_entry, b_entry + tail), plan["gain_b"])
    ni = min(int(0.004 * rate), len(bseg[0]))
    if ni > 0:
        apply_env(bseg, fade_env(ni, "sin"))
    add_st(out, bseg, b_m0)
    qa["wet_pre_cut_peak"] = peak_st(scale_st(slice_st(wet, 0, wash), 0.5))
    qa["hpf_bars"] = n_bars
    qa["hpf_sweep_s"] = sweep / rate
    qa["b_attack_bridge_sample"] = attack
    return out, s0, s_exit, min(len(B["audio"][0]), b_entry + tail), plan["gain_b"]


def render_echo(A, B, sa, plan, rate, workdir, qa):
    audio_a = A["audio"]
    s_exit = plan["a_exit"]
    beat_a = plan["beat_a_s"]
    beat_b = plan["beat_b_s"]
    send = int(round(beat_a * 2.0 * rate))
    actual_send = min(send, s_exit - sa)
    if actual_send <= 0:
        return None
    gap = int(round(beat_a * (3.0 if beat_a * 2.0 < 0.95 else 2.0) * rate))
    decay = int(round(beat_b * 1.4 * rate))
    s0 = s_exit - actual_send
    dry = slice_st(audio_a, s0, s_exit)
    nf = min(int(0.012 * rate), actual_send)
    if nf > 0:
        apply_env(dry, fade_env(nf, "cos"), actual_send - nf)
    eb = stereo_zeros(actual_send + gap + decay)
    src = stereo_zeros(actual_send)
    for name, g in (("vocals", 1.0), ("other", 1.0), ("drums", 0.45)):
        add_st(src, slice_st(A["stems"][name], s0, s_exit), 0, g)
    ramp = min(int(round(beat_a * rate)), actual_send)
    env = [1.0] * actual_send
    for i in range(ramp):
        env[i] = math.sin(0.5 * math.pi * (i / max(1, ramp - 1)))
    if nf > 0:
        for i in range(nf):
            env[actual_send - nf + i] *= math.cos(0.5 * math.pi * (i / max(1, nf - 1)))
    for c in range(2):
        for i in range(actual_send):
            eb[c][i] = src[c][i] * env[i]
    wet = scale_st(running_djm_echo(eb, max(1, int(round(beat_a * 0.5 * rate))), 0.56, 0.25, rate), 0.52)
    b_rel = actual_send + gap
    if b_rel + decay <= len(wet[0]):
        for c in range(2):
            for i in range(decay):
                wet[c][b_rel + i] *= math.cos(0.5 * math.pi * (i / max(1, decay - 1))) ** 1.4
    b_entry = plan["b_entry"]
    off = first_audible_offset(B["audio"], b_entry, rate)
    b_m0 = max(0, b_rel - off)
    tail = min(decay + off, len(B["audio"][0]) - b_entry)
    total = max(1, b_m0 + tail)
    out = stereo_zeros(total)
    add_st(out, dry)
    add_st(out, wet)
    bseg = scale_st(slice_st(B["audio"], b_entry, b_entry + tail), plan["gain_b"])
    ni = min(int(0.004 * rate), len(bseg[0]))
    if ni > 0:
        apply_env(bseg, fade_env(ni, "sin"))
    add_st(out, bseg, b_m0)
    qa["wet_pre_cut_peak"] = peak_st(scale_st(slice_st(wet, 0, actual_send), 0.5))
    qa["b_attack_bridge_sample"] = b_m0 + off
    return out, s0, s_exit, min(len(B["audio"][0]), b_entry + tail), plan["gain_b"]


def render_vinyl(A, B, sa, plan, rate, workdir, qa):
    beat = plan["beat_a_s"]
    n_beats = max(3, int(round(2.15 / beat)))
    brake = clamp(n_beats * beat, 1.85, 2.45)
    n_out = int(round(brake * rate))
    s0 = max(sa, plan["a_exit"] - int(round(brake * 0.48 * rate)))
    fx, initial_speed, consumed = vinyl_brake(A["audio"], s0, n_out, rate)
    qa["platter_initial_speed"] = initial_speed
    qa["vinyl_a_extent"] = consumed
    breath = zeros(int(0.11 * rate))
    head = min(len(B["audio"][0]) - plan["b_entry"], int(0.05 * rate))
    if head <= 0:
        return None
    bseg = scale_st(slice_st(B["audio"], plan["b_entry"], plan["b_entry"] + head), plan["gain_b"])
    ni = min(int(0.005 * rate), len(bseg[0]))
    if ni > 0:
        apply_env(bseg, fade_env(ni, "sin"))
    out = [array.array("d", fx[0]) + array.array("d", breath) + array.array("d", bseg[0]),
           array.array("d", fx[1]) + array.array("d", breath) + array.array("d", bseg[1])]
    return out, s0, min(len(A["audio"][0]), s0 + consumed), min(len(B["audio"][0]), plan["b_entry"] + head), plan["gain_b"]


def render_clean(A, B, sa, plan, rate, workdir, qa):
    s_end = plan["a_exit"]
    nf = min(int(0.03 * rate), s_end - sa)
    if nf <= 0:
        return None
    a_end = slice_st(A["audio"], s_end - nf, s_end)
    apply_env(a_end, fade_env(nf, "cos"))
    breath = zeros(int(0.12 * rate))
    head = min(len(B["audio"][0]) - plan["b_entry"], int(0.05 * rate))
    if head <= 0:
        return None
    bseg = scale_st(slice_st(B["audio"], plan["b_entry"], plan["b_entry"] + head), plan["gain_b"])
    ni = min(int(0.006 * rate), len(bseg[0]))
    if ni > 0:
        apply_env(bseg, fade_env(ni, "sin"))
    out = [array.array("d", a_end[0]) + array.array("d", breath) + array.array("d", bseg[0]),
           array.array("d", a_end[1]) + array.array("d", breath) + array.array("d", bseg[1])]
    return out, s_end - nf, s_end, min(len(B["audio"][0]), plan["b_entry"] + head), plan["gain_b"]


def render(A, B, sa, plan, rate, workdir, qa):
    recipe = plan["recipe"]
    fn = {"airgap_drop": render_airgap, "acapella_smooth_bed": render_acapella,
          "hpf_svf_wash": render_hpf, "echo_out_djm": render_echo,
          "vinyl_brake_platter": render_vinyl, "clean_segue": render_clean}[recipe]
    res = fn(A, B, sa, plan, rate, workdir, qa)
    if res is None:
        return None
    bridge, a_start, a_end, b_resume, gb = res
    n = min(len(bridge[0]), len(bridge[1]))
    bridge = [array.array("d", bridge[0][:n]), array.array("d", bridge[1][:n])]
    a_end = clamp(a_end, a_start, len(A["audio"][0]))
    b_resume = min(b_resume, len(B["audio"][0]))
    if n <= 0 or a_end <= a_start or b_resume <= 0:
        qa["fail"] = "empty source interval"
        qa["fail_code"] = "infeasible"
        return None
    edge_n = int(round(0.02 * rate))
    entry_n = min(edge_n, n, a_end - a_start)
    if recipe in ("acapella_smooth_bed", "airgap_drop"):
        blend_n = entry_n
        for i in range(blend_n):
            p = i / max(1, blend_n - 1)
            w = p * p * (3.0 - 2.0 * p)
            for c in range(2):
                bridge[c][i] = A["audio"][c][a_start + i] * (1.0 - w) + bridge[c][i] * w
    b_tail_n = min(int(round(0.25 * rate)), n, b_resume)
    a_post_hot, b_post_hot = boundary_hot(A["audio"], a_start, B["audio"], b_resume, rate)
    if peak_st(A["audio"], a_start, a_start + entry_n) > CEILING or a_post_hot:
        new_start = find_safe_run(A["audio"], max(sa, a_start - rate), a_start, edge_n, latest=True)
        if new_start is None:
            qa["fail"] = "unprocessed A entry exceeds ceiling"
            qa["fail_code"] = "peak_a"
            return None
        delta = a_start - new_start
        prefix = slice_st(A["audio"], new_start, a_start)
        bridge = [prefix[c] + bridge[c] for c in range(2)]
        n += delta
        if "b_attack_bridge_sample" in qa:
            qa["b_attack_bridge_sample"] += delta
        a_start = new_start
    if peak_st(B["audio"], b_resume - b_tail_n, b_resume) > CEILING or b_post_hot:
        post_n = int(0.01 * rate)
        run_start = find_safe_run(B["audio"], b_resume,
                                  b_resume + rate + post_n,
                                  edge_n + post_n)
        if run_start is None:
            qa["fail"] = "unprocessed boundary exceeds ceiling"
            qa["fail_code"] = "peak_b"
            return None
        new_resume = run_start + edge_n
        ramp_to_unmodified_b(bridge, slice_st(B["audio"], b_resume - b_tail_n, b_resume), rate)
        suffix = slice_st(B["audio"], b_resume, new_resume)
        bridge = [bridge[c] + suffix[c] for c in range(2)]
        n += new_resume - b_resume
        b_resume = new_resume
        b_tail_n = edge_n
    entry_n = min(edge_n, n, a_end - a_start)
    raw_peak = peak_st(bridge)
    bridge, limited, _ = stereo_limit_preserve_entry(bridge, entry_n)
    qa["raw_render_peak"] = raw_peak
    qa["headroom_limited"] = limited
    qa["return_ramp_frames"] = ramp_to_unmodified_b(
        bridge, slice_st(B["audio"], b_resume - b_tail_n, b_resume), rate)
    final_peak = peak_st(bridge)
    if final_peak > CEILING + 1e-9:
        qa["fail"] = "raw %.4f peak %.4f after headroom" % (raw_peak, final_peak)
        qa["fail_code"] = "peak_limited"
        return None
    return {"bridge": bridge, "a_start": clamp(a_start, sa, a_end),
            "a_end": a_end, "b_resume": b_resume, "gain_b": gb, "frames": n}


def feature_levels(dry, stems, rate, t_drop, t_exit):
    lv = {}
    for name in STEMS:
        lv[name] = rms_db(stems[name], max(0, int((t_exit - 4.0 if name in ("drums", "bass") else t_exit - 3.0) * rate)), int(t_exit * rate))
    drop0 = max(0, int(round(t_drop * rate)))
    drop1 = min(len(stems["drums"][0]), drop0 + int(round(2.5 * rate)))
    rhythm = [array.array("d", (stems["drums"][c][i] + stems["bass"][c][i] for i in range(drop0, drop1))) for c in range(2)]
    lv["drop_rhythm"] = rms_db(rhythm)
    n_a = min(len(stems["drums"][0]), int(t_exit * rate))
    a_rhythm = [array.array("d", (stems["drums"][c][i] + stems["bass"][c][i] for i in range(max(0, n_a - 4 * rate), n_a))) for c in range(2)]
    lv["rhythm_db"] = rms_db(a_rhythm)
    lv["intro_other"] = rms_db(stems["other"], 0, int(2.5 * rate))
    lv["intro_vocals"] = rms_db(stems["vocals"], 0, int(2.5 * rate))
    lv["a_ref_db"] = rms_db(dry, max(0, int((t_exit - 8.0) * rate)), int(t_exit * rate))
    lv["b_body_db"] = rms_db(dry, drop0, min(len(dry[0]), drop0 + int(round(10.0 * rate))))
    lv["vocal_release"] = measure_vocal_release(stems["vocals"], t_exit, rate)
    return lv


def estimate_intro(audio, down, rate):
    step = max(1, int(0.01 * rate))
    limit = min(len(audio[0]) // step, int(8.0 * rate) // step)
    for i in range(limit):
        if rms_db(audio, i * step, (i + 1) * step) >= -26.0:
            t = i * 0.01
            if down:
                return min(float(min(d for d in down if d >= t)), MAX_B_INTRO_SKIP_S) if any(d >= t for d in down) else min(t, MAX_B_INTRO_SKIP_S)
            return min(t, MAX_B_INTRO_SKIP_S)
    return 0.0


def local_checkpoint_bytes(path):
    if not isinstance(path, str) or not os.path.isabs(path):
        raise ValueError("checkpoint must be an absolute local path")
    if os.path.islink(path) or not os.path.isfile(path):
        raise ValueError("checkpoint is not a regular local file")
    with open(path, "rb") as fh:
        raw = fh.read()
    if not raw:
        raise ValueError("checkpoint is empty")
    return raw


def local_beat_detector(path, torch):
    from beat_this.inference import File2Beats
    from beat_this.model.beat_tracker import BeatThis
    from beat_this.model.postprocessor import Postprocessor
    from beat_this.preprocessing import LogMelSpect
    from beat_this.utils import replace_state_dict_key
    checkpoint = torch.load(io.BytesIO(local_checkpoint_bytes(path)), map_location="cpu", weights_only=True)
    params = {k: v for k, v in checkpoint["hyper_parameters"].items() if k in inspect.signature(BeatThis).parameters}
    model = BeatThis(**params)
    model.load_state_dict(replace_state_dict_key(checkpoint["state_dict"], "model.", ""))
    detector = File2Beats.__new__(File2Beats)
    detector.device = torch.device("cpu")
    detector.float16 = False
    detector.model = model.to(detector.device).eval()
    detector.spect = LogMelSpect(device=detector.device)
    detector.frames2beats = Postprocessor(type="minimal")
    return detector


def load_models(ckpt_beat, ckpt_demucs, threads, timings):
    t0 = time.perf_counter()
    import numpy as np
    import torch
    from demucs.apply import apply_model
    from demucs.states import load_model
    torch.set_num_threads(threads)
    try:
        torch.set_num_interop_threads(1)
    except RuntimeError:
        pass
    timings["import_s"] = time.perf_counter() - t0
    bt = local_beat_detector(ckpt_beat, torch)
    timings["beat_init_s"] = time.perf_counter() - t0 - timings["import_s"]
    package = torch.load(io.BytesIO(local_checkpoint_bytes(ckpt_demucs)), map_location="cpu", weights_only=False)
    model = load_model(package)
    model.cpu().eval()
    timings["model_load_s"] = time.perf_counter() - t0 - timings["import_s"] - timings["beat_init_s"]
    return (bt, model, np, torch, apply_model)


def analyze_heavy(path, rate, side, req, workdir, models, timings):
    bt, model, np, torch, apply_model = models
    model_path = path if rate == 44100 else os.path.join(workdir, "model_%s_44k.wav" % side)
    if rate != 44100:
        subprocess.run(["ffmpeg", "-y", "-v", "error", "-i", path, "-ar", "44100", "-ac", "2", "-c:a", "pcm_s16le", model_path], check=True)
    t0 = time.perf_counter()
    beats, downbeats = bt(model_path)
    timings["beat_%s_s" % side] = time.perf_counter() - t0
    beats = [float(v) for v in np.asarray(beats).ravel()]
    downbeats = [float(v) for v in np.asarray(downbeats).ravel()]
    y44, sr44 = read_wav(model_path)
    x = np.asarray(np.stack(y44), dtype=np.float32)[None]
    t0 = time.perf_counter()
    with torch.inference_mode():
        out = apply_model(model, torch.from_numpy(x), device="cpu", split=True, shifts=0, overlap=0.25)
    timings["separate_%s_s" % side] = time.perf_counter() - t0
    names = list(getattr(model, "sources", STEMS))
    stems44 = {}
    for i, name in enumerate(names):
        arr = out[0, i].detach().cpu().numpy()
        stems44[name] = [array.array("d", arr[0]), array.array("d", arr[1])]
    dry_model = clone_st(y44)
    residual = clone_st(dry_model)
    for name in STEMS:
        stem = stems44.get(name, zeros_like_st(dry_model))
        for c in range(2):
            for i, v in enumerate(stem[c]):
                residual[c][i] -= v
    if "other" in stems44:
        for c in range(2):
            for i, v in enumerate(residual[c]):
                stems44["other"][c][i] += v
    dry, _ = read_wav(path)
    stems = {}
    for name in STEMS:
        arr = stems44.get(name, zeros_like_st(dry_model))
        stems[name] = resample_st(arr, 44100, rate, workdir, "%s_%s" % (side, name))
        for c in range(2):
            if len(stems[name][c]) < len(dry[c]):
                stems[name][c].extend(zeros(len(dry[c]) - len(stems[name][c])))
            stems[name][c] = stems[name][c][:len(dry[c])]
    corr = clone_st(dry)
    for name in STEMS:
        for c in range(2):
            for i, v in enumerate(stems[name][c]):
                corr[c][i] -= v
    residual_before = 0.0
    for c in range(2):
        for i, v in enumerate(corr[c]):
            residual_before = max(residual_before, abs(v))
            stems["other"][c][i] += v
    residual_err = reconstruction_error(dry, stems)
    duration = len(dry[0]) / rate
    bpm = 60.0 / median([b for b in [beats[i + 1] - beats[i] for i in range(max(0, len(beats) - 5), len(beats) - 1)] if 0.25 < b < 1.5]) if len(beats) > 2 else 0.0
    drop_t = 0.0
    intro = estimate_intro(dry, downbeats, rate)
    if side == "head":
        measured_drop, has_drop = measure_rhythmic_drop(dry, stems, downbeats, rate)
        if has_drop:
            drop_t = measured_drop
            intro = measured_drop
    feat = {"version": VERSION, "catalog_id": req["catalog_id"], "rendition": req["rendition"],
            "window": side, "sample_rate": rate, "frames": len(dry[0]),
            "start_sample": req["start_sample"], "total_samples": req["total_samples"],
            "duration_s": duration, "bpm": bpm, "beats": beats[:MAX_BEATS],
            "downbeats": downbeats[:MAX_BEATS], "energy_db": rms_db(dry),
            "onsets_10ms": bounded_onsets(dry, rate), "intro_end": intro}
    if side == "head":
        feat["levels"] = feature_levels(dry, stems, rate, drop_t, duration)
    return feat, stems, {"residual_max_error": residual_err, "residual_before_max": residual_before, "rhythmic_drop_s": drop_t}


def zeros_like_st(x):
    return stereo_zeros(len(x[0]))


def bounded_onsets(audio, rate):
    hop = max(1, int(0.01 * rate))
    n = len(audio[0]) // hop
    prev = 0.0
    count = 0
    for i in range(n):
        e = rms_db(audio, i * hop, (i + 1) * hop)
        if e - prev > 0.01:
            count += 1
        prev = e
    return count


def normalize_injected(feat, req, rate, side):
    f = dict(feat)
    f["version"] = VERSION
    f["window"] = side
    f["sample_rate"] = rate
    f["frames"] = int(req["frames"])
    f["start_sample"] = int(req["start_sample"])
    f["total_samples"] = int(req["total_samples"])
    f["duration_s"] = int(req["frames"]) / rate
    for key in ("beats", "downbeats"):
        arr = [float(v) for v in f.get(key, [])[:MAX_BEATS]]
        arr.sort()
        f[key] = arr
    f.setdefault("bpm", 0.0)
    f.setdefault("energy_db", -90.0)
    f.setdefault("intro_end", 0.0)
    f.setdefault("levels", {})
    return f


def compact_feature(feat):
    keys = ("version", "catalog_id", "rendition", "window", "sample_rate", "frames",
            "start_sample", "total_samples", "duration_s", "bpm", "beats", "downbeats",
            "energy_db", "onsets_10ms", "intro_end", "levels", "planned_exit")
    return {k: feat[k] for k in keys if k in feat}


def run_bridge(req):
    rate = int(req["sample_rate"])
    workdir = req["workdir"]
    injected = req.get("features")
    timings = {}
    if req["mode"] == "plan":
        fa = normalize_injected(injected["a"], req["a"], rate, "tail")
        fb = normalize_injected(injected["b"], req["b"], rate, "head")
        pl = plan(fa, fb, req.get("history") or [], rate, {}, None)
        return {"ok": True, "plan": pl, "features": {"a": compact_feature(fa), "b": compact_feature(fb)}, "timings": timings}
    a, rate_a = read_wav(req["a_wav"])
    b, rate_b = read_wav(req["b_wav"])
    if rate_a != rate or rate_b != rate:
        raise ValueError("WAV rate mismatch")
    if len(a[0]) != req["a"]["frames"] or len(b[0]) != req["b"]["frames"]:
        raise ValueError("WAV frame count mismatch")
    if injected:
        fa = normalize_injected(injected["a"], req["a"], rate, "tail")
        fb = normalize_injected(injected["b"], req["b"], rate, "head")
        stems_a, before_a = synthetic_stems(a, fa["levels"])
        stems_b, before_b = synthetic_stems(b, fb["levels"])
        qa = {"residual_max_error": max(reconstruction_error(a, stems_a), reconstruction_error(b, stems_b)),
              "residual_before_max": max(before_a, before_b)}
    else:
        ck_beat = req["beat_checkpoint"]
        ck_demucs = req["demucs_checkpoint"]
        threads = int(req.get("threads", 3))
        models = load_models(ck_beat, ck_demucs, threads, timings)
        fa, stems_a, qa_a = analyze_heavy(req["a_wav"], rate, "tail", req["a"], workdir, models, timings)
        fb, stems_b, qa_b = analyze_heavy(req["b_wav"], rate, "head", req["b"], workdir, models, timings)
        qa = {"residual_max_error": max(qa_a["residual_max_error"], qa_b["residual_max_error"]),
              "residual_before_max": max(qa_a["residual_before_max"], qa_b["residual_before_max"]),
              "rhythmic_drop_s": qa_b["rhythmic_drop_s"]}
    A = {"audio": a, "stems": stems_a, "beats": fa["beats"], "downbeats": fa["downbeats"], "duration": len(a[0]) / rate}
    B = {"audio": b, "stems": stems_b, "beats": fb["beats"], "downbeats": fb["downbeats"], "duration": len(b[0]) / rate}
    if not injected:
        t_exit, idx_exit, _ = auto_pick_exit(fa, a, rate)
        fa["levels"] = feature_levels(a, stems_a, rate, 0.0, t_exit)
        fa["planned_exit"] = {"t": t_exit, "idx": -1 if idx_exit is None else idx_exit}
    pl = plan(fa, fb, req.get("history") or [], rate, qa, a)
    if injected:
        fa["planned_exit"] = {"t": pl["a_exit"] / rate, "idx": pl["a_exit_idx"]}
    out = render(A, B, 0, pl, rate, workdir, qa)
    if out is None:
        raise RenderRefusal("no feasible transition: %s" % qa.get("fail", "render returned no bridge"), qa.get("fail_code", "infeasible"))
    bridge = out["bridge"]
    b_resume = out["b_resume"]
    a_post_hot, b_post_hot = boundary_hot(a, out["a_start"], b, b_resume, rate)
    if a_post_hot or b_post_hot:
        raise RenderRefusal("unprocessed boundary exceeds ceiling", "peak_b" if b_post_hot else "peak_a")
    out_wav = req["bridge_wav"]
    write_wav(out_wav, bridge, rate)
    decoded_wav, _ = read_wav(out_wav)
    decoded = peak_st(decoded_wav)
    qa["decoded_peak"] = decoded
    qa["wet_pre_cut_peak"] = qa.get("wet_pre_cut_peak", 0.0)
    qa["platter_initial_speed"] = qa.get("platter_initial_speed", 0.0)
    qa["headroom_limited"] = bool(qa.get("headroom_limited", False))
    qa["return_ramp_frames"] = int(qa.get("return_ramp_frames", 0))
    qa["b_attack_bridge_sample"] = int(qa.get("b_attack_bridge_sample", 0))
    qa["airgap_stretch_in"] = int(qa.get("airgap_stretch_in", 0))
    qa["airgap_stretch_out"] = int(qa.get("airgap_stretch_out", 0))
    qa["hpf_bars"] = int(qa.get("hpf_bars", 0))
    qa["hpf_sweep_s"] = float(qa.get("hpf_sweep_s", 0.0))
    qa["vinyl_a_extent"] = int(qa.get("vinyl_a_extent", 0))
    qa["acapella_b_lead"] = float(qa.get("acapella_b_lead", 0.0))
    result = {"ok": True, "sample_rate": rate, "bridge_frames": len(bridge[0]),
              "a_local_start": out["a_start"], "a_local_end": out["a_end"],
              "b_entry": pl["b_entry"], "b_resume": b_resume, "recipe": pl["recipe"],
              "gain_b": out["gain_b"], "decoded_peak": decoded, "qa": qa, "plan": pl,
              "features": {"a": compact_feature(fa), "b": compact_feature(fb)}, "timings": timings}
    return result


def main():
    if "--probe" in sys.argv[1:]:
        sys.stdout.write(json.dumps({"ok": True, "version": VERSION, "python": sys.version.split()[0]}, separators=(",", ":")) + "\n")
        return
    raw = sys.stdin.buffer.read(MAX_JSON_BYTES + 1)
    if len(raw) > MAX_JSON_BYTES:
        raise ValueError("request too large")
    req = json.loads(raw.decode("utf-8"))
    if req.get("mode") not in ("plan", "bridge", "full"):
        raise ValueError("invalid mode")
    resp = run_bridge(req)
    sys.stdout.write(json.dumps(resp, separators=(",", ":")) + "\n")


if __name__ == "__main__":
    try:
        main()
    except Exception as exc:
        code = getattr(exc, "code", "worker_error")
        if code not in ("peak_a", "peak_b", "peak_limited", "infeasible", "worker_error"):
            code = "worker_error"
        detail = "%s: %s" % (type(exc).__name__, exc)
        sys.stdout.write(json.dumps({"ok": False, "error": detail, "error_code": code}, separators=(",", ":")) + "\n")
