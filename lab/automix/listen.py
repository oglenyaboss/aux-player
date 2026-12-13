#!/usr/bin/env python3
import argparse
import io
import os
import re
import subprocess
import sys
import tempfile
import wave
from xml.sax.saxutils import escape

import numpy as np

sys.dont_write_bytecode = True

LEFT = 80
PLOT_W = 700
PANEL_H = 120
WIDTH = 810
HEIGHT = 565
STEMS = ("drums", "vocals", "bass")
ALL_STEMS = ("vocals", "bass", "drums", "other")
COLORS = {
    "drums": "#d62728", "vocals": "#9467bd", "bass": "#2ca02c",
    "beat": "#888888", "downbeat": "#111111",
    "player": "#ff7f0e", "grid": "#1f77b4",
}


def fmt(t):
    return "%.3fs" % float(t)


def _code(value):
    text = re.sub(r"[^A-Za-z0-9_-]", "_", str(value or ""))
    return text[:40].strip("_") or "refused"


def build_concat(a, b):
    return np.vstack([a, b])


def build_player(a, bridge, b, a_local_start, b_resume):
    parts = [a[:int(a_local_start)], bridge, b[int(b_resume):]]
    parts = [part for part in parts if len(part)]
    if not parts:
        return np.zeros((0, 2), dtype=np.float64)
    return np.vstack(parts)


def common_gain(arrays):
    peak = 0.0
    for array in arrays:
        if array.size:
            peak = max(peak, float(np.max(np.abs(array))))
    return 0.9 / peak if peak > 0.9 else 1.0


def wav_bytes(audio, rate):
    pcm = np.rint(np.clip(audio, -1, 1) * 32767).astype("<i2")
    buf = io.BytesIO()
    with wave.open(buf, "wb") as out:
        out.setnchannels(2)
        out.setsampwidth(2)
        out.setframerate(int(rate))
        out.writeframes(pcm.tobytes())
    return buf.getvalue()


def play(label, audio, rate):
    print(label, flush=True)
    cmd = ["mpv", "--no-config", "--no-video", "--no-terminal",
           "--no-resume-playback", "--really-quiet", "-"]
    subprocess.run(cmd, input=wav_bytes(audio, rate), check=True)


def _envelope(arr, rate):
    if not len(arr):
        return np.zeros(0), np.zeros(0)
    rms = np.sqrt(np.mean(arr * arr, axis=1))
    block = max(1, len(arr) // 240)
    vals = [float(np.sqrt(np.mean(rms[i:i + block] ** 2)))
            for i in range(0, len(arr), block)]
    times = [(i + block / 2) / rate for i in range(0, len(arr), block)]
    return np.array(times), np.array(vals)


def svg_text(a, b, stems_a, stems_b, feat_a, feat_b, rate, a_start_s=0.0,
             player_a_s=None, player_fx_a_s=None, player_b_s=None,
             grid_a_s=None, grid_b_s=None):
    dur_a = len(a) / rate
    dur_b = len(b) / rate
    scale = max(dur_a, dur_b, 1e-9)
    panels = (
        ("a", stems_a, feat_a or {}, a_start_s, dur_a, 90),
        ("b", stems_b, feat_b or {}, 0.0, dur_b, 360),
    )
    panel_envs = [
        {stem: _envelope((stems or {}).get(stem), rate) for stem in STEMS}
        for _name, stems, _feat, _start, _dur, _top in panels
    ]
    vmax = 0.0
    for envs in panel_envs:
        for _times, vals in envs.values():
            if len(vals):
                vmax = max(vmax, float(np.max(vals)))
    if vmax == 0.0:
        vmax = 1.0
    out = [
        '<svg xmlns="http://www.w3.org/2000/svg" font-family="sans-serif" '
        'width="%d" height="%d" viewBox="0 0 %d %d">'
        % (WIDTH, HEIGHT, WIDTH, HEIGHT),
        '<rect x="0" y="0" width="%d" height="%d" fill="#ffffff"/>'
        % (WIDTH, HEIGHT),
    ]
    for index, (name, _stems, feat, start_s, dur, top) in enumerate(panels):
        envs = panel_envs[index]
        title = "A tail" if name == "a" else "B head"
        out.append('<text x="%d" y="%d" font-size="15" font-weight="bold">'
                   '%s</text>' % (LEFT, top - 72, escape(title)))
        if name == "a":
            cue_specs = [
                ("player", "player-a", "player A exit", player_a_s, False),
                ("player", "player-fx-a", "player A FX start (bridge)",
                 player_fx_a_s, True),
                ("grid", "grid-a", "grid A exit", grid_a_s, False),
            ]
        else:
            cue_specs = [
                ("player", "player-b", "player B entry", player_b_s, False),
                ("grid", "grid-b", "grid B anchor", grid_b_s, False),
            ]
        cue_lines = []
        label_index = 0
        for kind, cue_id, label, src, dashed in cue_specs:
            if src is None:
                continue
            text = "%s %s" % (label, fmt(src))
            y = top - 52 + 18 * label_index
            out.append('<text x="%d" y="%d" font-size="13" fill="%s">%s</text>'
                       % (LEFT, y, COLORS[kind], escape(text)))
            frac = min(max((float(src) - start_s) / scale, 0.0), 1.0)
            x = LEFT + frac * PLOT_W
            dash = ' stroke-dasharray="5 3"' if dashed else ""
            width = "2" if dashed else "3"
            cue_lines.append(
                '<line data-cue="%s" data-kind="%s" data-t="%s" '
                'x1="%.2f" y1="%d" x2="%.2f" y2="%d" stroke="%s" '
                'stroke-width="%s"%s/>'
                % (cue_id, kind, fmt(src), x, top, x, top + PANEL_H,
                   COLORS[kind], width, dash))
            label_index += 1
        out.append('<rect x="%d" y="%d" width="%d" height="%d" fill="none" '
                   'stroke="#333333"/>' % (LEFT, top, PLOT_W, PANEL_H))
        out.append('<text data-rms-panel="%s" data-rms="title" x="%d" '
                   'y="%d" font-size="11" text-anchor="end">RMS</text>'
                   % (name, LEFT - 8, top - 10))
        for rms_id, frac, value in (("max", 1.0, vmax),
                                    ("half", 0.5, vmax / 2),
                                    ("zero", 0.0, 0.0)):
            y_plot = top + PANEL_H - frac * (PANEL_H - 4)
            out.append('<line x1="%d" y1="%.1f" x2="%d" y2="%.1f" '
                       'stroke="#333333"/>' % (LEFT - 6, y_plot, LEFT, y_plot))
            shown = "%.2g" % value if 0 < value < 0.002 else "%.3f" % value
            out.append('<text data-rms-panel="%s" data-rms="%s" x="%d" '
                       'y="%.1f" font-size="11" text-anchor="end">%s</text>'
                       % (name, rms_id, LEFT - 8, y_plot + 4, shown))
        for kind, key in (("beat", "beats"), ("downbeat", "downbeats")):
            for t in feat.get(key) or []:
                t = float(t)
                if not 0.0 <= t <= dur:
                    continue
                x = LEFT + t / scale * PLOT_W
                dash = ' stroke-dasharray="4 3"' if kind == "downbeat" else ""
                width = "2" if kind == "downbeat" else "1"
                out.append(
                    '<line data-kind="%s" data-panel="%s" data-t="%s" '
                    'x1="%.2f" y1="%d" x2="%.2f" y2="%d" stroke="%s" '
                    'stroke-width="%s"%s/>'
                    % (kind, name, fmt(start_s + t), x, top, x,
                       top + PANEL_H, COLORS[kind], width, dash))
        for stem in STEMS:
            times, vals = envs[stem]
            points = []
            for t, v in zip(times, vals):
                x = LEFT + t / scale * PLOT_W
                y = top + PANEL_H - v / vmax * (PANEL_H - 4)
                points.append("%.1f,%.1f" % (x, y))
            out.append('<polyline data-panel="%s" data-stem="%s" points="%s" '
                       'fill="none" stroke="%s" stroke-width="1.5"/>'
                       % (name, stem, " ".join(points), COLORS[stem]))
        out.extend(cue_lines)
        step = next((s for s in (0.5, 1, 2, 5, 10, 15, 30, 60, 120, 300)
                     if scale / s <= 12), 300.0)
        ticks = []
        t = 0.0
        while t <= dur + 1e-9:
            ticks.append(t)
            t += step
        if abs(ticks[-1] - dur) > 1e-9:
            gap = (dur - ticks[-1]) / scale * PLOT_W
            if gap >= 70 or len(ticks) == 1:
                ticks.append(dur)
            else:
                ticks[-1] = dur
        for t in ticks:
            x = LEFT + t / scale * PLOT_W
            out.append('<line x1="%.2f" y1="%d" x2="%.2f" y2="%d" '
                       'stroke="#333333"/>'
                       % (x, top + PANEL_H, x, top + PANEL_H + 6))
            out.append('<text data-panel="%s" x="%.2f" y="%d" font-size="11" '
                       'text-anchor="middle">%s</text>'
                       % (name, x, top + PANEL_H + 20,
                          escape(fmt(start_s + t))))
    legend = [(COLORS[stem], stem) for stem in STEMS]
    legend += [
        (COLORS["beat"], "beats"),
        (COLORS["downbeat"], "downbeats"),
        (COLORS["player"], "player exit/entry/FX start"),
        (COLORS["grid"], "grid exit/anchor"),
    ]
    for i, (color, label) in enumerate(legend):
        x = LEFT + (i % 4) * 180
        y = 530 + (i // 4) * 18
        out.append('<line x1="%d" y1="%d" x2="%d" y2="%d" stroke="%s" '
                   'stroke-width="3"/><text x="%d" y="%d" font-size="12">'
                   '%s</text>' % (x, y - 4, x + 24, y - 4, color,
                                  x + 30, y, escape(label)))
    out.append("</svg>")
    return "\n".join(out)


def main(argv=None):
    parser = argparse.ArgumentParser(
        description="Play original, player and grid variants of the "
                    "same windows.")
    parser.add_argument("dir")
    parser.add_argument("total_a", type=lambda s: int(s, 10))
    parser.add_argument("total_b", type=lambda s: int(s, 10))
    args = parser.parse_args(argv)

    def err(msg, code=1):
        print("error: " + msg, file=sys.stderr)
        return code

    if args.total_a <= 0 or args.total_b <= 0:
        return err("totals must be positive", 2)
    scratch = os.path.abspath(args.dir)
    a_wav = os.path.join(scratch, "a.wav")
    b_wav = os.path.join(scratch, "b.wav")
    if (not os.path.isdir(scratch) or not os.path.isfile(a_wav)
            or not os.path.isfile(b_wav)):
        return err("scratch directory must contain a.wav and b.wav", 2)
    beat = os.environ.get("AUX_AUTOMIX_BEAT_CKPT", "")
    demucs = os.environ.get("AUX_AUTOMIX_DEMUCS_CKPT", "")
    if (not beat or not os.path.isfile(os.path.abspath(beat))
            or not demucs or not os.path.isfile(os.path.abspath(demucs))):
        return err("checkpoint environment must name existing files", 2)
    try:
        threads = int(os.environ.get("AUX_AUTOMIX_THREADS", "3"))
    except ValueError:
        threads = 0
    if threads not in (2, 3):
        return err("AUX_AUTOMIX_THREADS must be 2 or 3", 2)
    import soundfile as sf

    for key in ("HF_HUB_OFFLINE", "TRANSFORMERS_OFFLINE"):
        os.environ.setdefault(key, "1")
    here = os.path.dirname(os.path.abspath(__file__))
    repo = os.path.abspath(os.path.join(here, "..", ".."))
    sys.path.insert(0, os.path.join(repo, "internal", "automix"))
    sys.path.insert(0, here)
    try:
        import automix_worker as worker
    except Exception:
        return err("player worker unavailable")
    with tempfile.TemporaryDirectory(prefix="listen-", dir=scratch) as tmp:
        try:
            dry_a, rate_a = sf.read(a_wav, dtype="float64")
            dry_b, rate_b = sf.read(b_wav, dtype="float64")
        except Exception:
            return err("cannot read window audio")
        rate = int(rate_a)
        if (rate_a != rate_b or rate not in (44100, 48000)
                or dry_a.ndim != 2 or dry_b.ndim != 2
                or dry_a.shape[1] != 2 or dry_b.shape[1] != 2
                or not len(dry_a) or not len(dry_b)
                or len(dry_a) > args.total_a
                or len(dry_b) > args.total_b):
            return err("window audio is invalid")
        bridge_wav = os.path.join(tmp, "bridge.wav")
        req = {
            "mode": "full",
            "sample_rate": rate,
            "workdir": tmp,
            "a": {
                "catalog_id": "a",
                "rendition": "window",
                "start_sample": args.total_a - len(dry_a),
                "total_samples": args.total_a,
                "frames": len(dry_a),
            },
            "b": {
                "catalog_id": "b",
                "rendition": "window",
                "start_sample": 0,
                "total_samples": args.total_b,
                "frames": len(dry_b),
            },
            "history": [],
            "a_wav": a_wav,
            "b_wav": b_wav,
            "bridge_wav": bridge_wav,
            "beat_checkpoint": os.path.abspath(beat),
            "demucs_checkpoint": os.path.abspath(demucs),
            "threads": threads,
        }
        captured = {}
        original_analyze = worker.analyze_heavy

        def capture(path, rate_in, side, req_in, workdir, models, timings):
            feat, stems, qa = original_analyze(
                path, rate_in, side, req_in, workdir, models, timings)
            captured[side] = (feat, stems)
            return feat, stems, qa

        resp = None
        refusal_code = ""
        worker.analyze_heavy = capture
        try:
            resp = worker.run_bridge(req)
        except worker.RenderRefusal as exc:
            refusal_code = _code(getattr(exc, "code", ""))
        finally:
            worker.analyze_heavy = original_analyze
        if set(captured) != {"tail", "head"}:
            return err("player analysis incomplete")
        sides = {}
        for side, dry in (("tail", dry_a), ("head", dry_b)):
            try:
                stems = captured[side][1]
                got = {name: np.asarray(stems[name], dtype=np.float64).T
                       for name in ALL_STEMS}
            except Exception:
                return err("player analysis invalid")
            if any(v.shape != (len(dry), 2) for v in got.values()):
                return err("player analysis invalid")
            sides[side] = (captured[side][0], got)
        fa, sa = sides["tail"]
        fb, sb = sides["head"]
        player = None
        recipe = ""
        a_start_i = 0
        a_end_i = 0
        b_entry_i = 0
        b_resume_i = 0
        if resp is not None:
            try:
                bridge, bridge_rate = sf.read(bridge_wav, dtype="float64")
                a_start_i = int(resp["a_local_start"])
                a_end_i = int(resp["a_local_end"])
                b_entry_i = int(resp["b_entry"])
                b_resume_i = int(resp["b_resume"])
                recipe = str(resp["recipe"])
                if (int(bridge_rate) != rate or bridge.ndim != 2
                        or bridge.shape[1] != 2
                        or not 0 <= a_start_i <= a_end_i <= len(dry_a)):
                    raise ValueError("player bridge invalid")
                player = build_player(dry_a, bridge, dry_b,
                                      a_start_i, b_resume_i)
            except Exception:
                return err("player bridge invalid")
        a_start_frame = args.total_a - len(dry_a)
        a_start_s = a_start_frame / rate
        try:
            import grid as grid_mod

            grid_result = grid_mod.grid(dry_a, dry_b, fa, fb, sa, sb, rate)
        except Exception:
            return err("grid failed")
        grid_mix = None
        grid_a_s = None
        grid_b_s = None
        if grid_result is not None:
            try:
                mix, exit_i, anchor_i = grid_result
                grid_mix = np.asarray(mix, dtype=np.float64)
                exit_i = int(exit_i)
                anchor_i = int(anchor_i)
                if (not 0 <= exit_i <= len(dry_a)
                        or not 0 <= anchor_i <= len(dry_b)
                        or grid_mix.ndim != 2 or grid_mix.shape[1] != 2
                        or not len(grid_mix)):
                    raise ValueError("grid result invalid")
                grid_a_s = a_start_s + exit_i / rate
                grid_b_s = anchor_i / rate
            except Exception:
                return err("grid result invalid")
        concat = build_concat(dry_a, dry_b)
        if resp is None:
            player_variant = (
                "variant 2: player gapless fallback (dry concatenation)",
                concat,
            )
        else:
            player_variant = ("variant 2: player recipe=%s" % recipe, player)
        variants = [
            ("variant 1: original concatenation", concat),
            player_variant,
        ]
        if grid_mix is not None:
            variants.append(("variant 3: grid", grid_mix))
        gain = common_gain([audio for _label, audio in variants])
        if resp is not None:
            player_a_s = a_start_s + a_end_i / rate
            player_fx_a_s = a_start_s + a_start_i / rate
            player_b_s = b_entry_i / rate
        else:
            player_a_s = None
            player_fx_a_s = None
            player_b_s = None
        try:
            fd, chart_path = tempfile.mkstemp(
                suffix=".svg", prefix="aux-beats-", dir="/tmp")
            with os.fdopen(fd, "w", encoding="utf-8") as fh:
                fh.write(svg_text(
                    dry_a, dry_b, sa, sb, fa, fb, rate,
                    a_start_s=a_start_s,
                    player_a_s=player_a_s,
                    player_fx_a_s=player_fx_a_s,
                    player_b_s=player_b_s,
                    grid_a_s=grid_a_s,
                    grid_b_s=grid_b_s,
                ))
        except Exception:
            return err("chart failed")
        print("A window: %s-%s (%d frames at %d Hz, total %d)"
              % (fmt(a_start_s), fmt(args.total_a / rate), len(dry_a),
                 rate, args.total_a))
        print("B window: %s-%s (%d frames at %d Hz, total %d)"
              % (fmt(0), fmt(len(dry_b) / rate), len(dry_b),
                 rate, args.total_b))
        print("BPM: A %.3f B %.3f"
              % (float(fa.get("bpm") or 0), float(fb.get("bpm") or 0)))
        if resp is not None:
            print("player: recipe=%s A exit %s (A end frame %d) "
                  "A FX start (bridge) %s B entry %s B resume %s"
                  % (recipe, fmt(player_a_s), a_start_frame + a_end_i,
                     fmt(player_fx_a_s), fmt(player_b_s),
                     fmt(b_resume_i / rate)))
        else:
            print("player: gapless fallback (dry concatenation, code=%s)"
                  % refusal_code)
        if grid_mix is not None:
            print("grid: A exit %s B anchor %s"
                  % (fmt(grid_a_s), fmt(grid_b_s)))
        else:
            print("grid: unreliable grid, third variant skipped")
        print("common gain: %.6f (peak cap 0.9)" % gain)
        print("chart: %s" % chart_path)
        for label, audio in variants:
            try:
                play(label, audio * gain, rate)
            except Exception:
                return err("playback failed")
        return 0


if __name__ == "__main__":
    sys.exit(main())
