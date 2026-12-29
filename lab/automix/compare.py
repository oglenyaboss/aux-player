#!/usr/bin/env python3
import argparse
import collections
import json
import os
import random
import subprocess
import sys
import tempfile
import wave

sys.dont_write_bytecode = True

SR = 44100
WINDOW_S = 28.0
PAD_FRAMES = 4 * SR
FRAME_BYTES = 4


def decode(src, dst, tail):
    limit_bytes = int(WINDOW_S * SR) * FRAME_BYTES
    cmd = ["ffmpeg", "-nostdin", "-protocol_whitelist", "file", "-i", os.path.abspath(src)]
    if not tail:
        cmd += ["-t", "%.3f" % WINDOW_S]
    cmd += ["-ar", str(SR), "-ac", "2", "-f", "s16le", "pipe:1"]
    chunks = collections.deque(maxlen=limit_bytes // 65536 + 2)
    with subprocess.Popen(
            cmd, stdin=subprocess.DEVNULL, stdout=subprocess.PIPE,
            stderr=subprocess.DEVNULL) as proc:
        for chunk in iter(lambda: proc.stdout.read(65536), b""):
            chunks.append(chunk)
        returncode = proc.wait()
    if returncode != 0:
        raise ValueError("cannot decode input")
    data = b"".join(chunks)
    if not data or len(data) % FRAME_BYTES:
        raise ValueError("cannot decode input")
    data = data[-limit_bytes:] if tail else data[:limit_bytes]
    try:
        with wave.open(os.path.abspath(dst), "wb") as out:
            out.setnchannels(2)
            out.setsampwidth(2)
            out.setframerate(SR)
            out.writeframes(data)
    except OSError:
        raise ValueError("cannot decode input")


def short_error(exc):
    text = "%s: %s" % (type(exc).__name__, exc)
    lines = text.splitlines()
    if not lines:
        return text
    return lines[0][:300]


def write_blind(out, excerpts):
    import numpy as np
    import soundfile as sf

    peak = max(np.max(np.abs(audio)) for _, audio, _ in excerpts)
    gain = min(1.0, .95 / max(peak, 1e-9))
    random.SystemRandom().shuffle(excerpts)
    os.mkdir(out, 0o700)
    key = {}
    for i, (recipe, audio, frames) in enumerate(excerpts, 1):
        name = f"{i:02d}.wav"
        sf.write(os.path.join(out, name), audio * gain, SR, subtype="PCM_16")
        key[name] = {"recipe": recipe, "bridge_frames": frames}
    with open(os.path.join(out, "key.json"), "w", encoding="utf-8") as f:
        json.dump(key, f, indent=2)
        f.write("\n")
    print(f"{len(key)} blind excerpts. Listen in order, then reveal with key.json.")


def main():
    parser = argparse.ArgumentParser(
        description="Offline A/B listening comparison: reference DSP vs player worker "
                    "on the same decoded 28 s windows. Writes reference.wav and "
                    "player.wav excerpts to a new output directory.")
    parser.add_argument("a", help="first local audio file, its last up-to-28 s tail is used")
    parser.add_argument("b", help="second local audio file, its first up-to-28 s head is used")
    parser.add_argument("out", help="new output directory, must not already exist")
    parser.add_argument("--decks", action="store_true",
                        help="instead, compare the player with eligible DJ transitions in blind order")
    args = parser.parse_args()

    if os.path.lexists(args.out):
        print("error: output already exists", file=sys.stderr)
        return 2
    if not os.path.isfile(args.a):
        print("error: first input is not an existing local file", file=sys.stderr)
        return 2
    if not os.path.isfile(args.b):
        print("error: second input is not an existing local file", file=sys.stderr)
        return 2
    source_a = os.path.abspath(args.a)
    source_b = os.path.abspath(args.b)
    output_dir = os.path.abspath(args.out)

    beat = os.environ.get("AUX_AUTOMIX_BEAT_CKPT", "")
    demucs = os.environ.get("AUX_AUTOMIX_DEMUCS_CKPT", "")
    if not beat or not os.path.isfile(os.path.abspath(beat)):
        print("error: AUX_AUTOMIX_BEAT_CKPT must name an existing local checkpoint", file=sys.stderr)
        return 2
    if not demucs or not os.path.isfile(os.path.abspath(demucs)):
        print("error: AUX_AUTOMIX_DEMUCS_CKPT must name an existing local checkpoint", file=sys.stderr)
        return 2
    try:
        threads = int(os.environ.get("AUX_AUTOMIX_THREADS", "3"))
    except ValueError:
        threads = 0
    if threads not in (2, 3):
        print("error: AUX_AUTOMIX_THREADS must be 2 or 3", file=sys.stderr)
        return 2

    import numpy as np
    import soundfile as sf

    for key in ("HF_HUB_OFFLINE", "TRANSFORMERS_OFFLINE"):
        os.environ.setdefault(key, "1")

    repo = os.path.abspath(os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", ".."))
    sys.path.insert(0, os.path.join(repo, "internal", "automix"))
    sys.path.insert(0, os.path.join(repo, "docs", "research"))
    import automix_worker as worker
    if args.decks:
        if __package__:
            from . import decks
        else:
            import decks
    else:
        import automix_reference as reference

    def track(feat, stems, dry):
        intro = float(feat.get("intro_end") or 0.0)
        if intro > 0:
            segments = [{"label": "intro", "end": intro}]
        else:
            segments = [{"label": "start", "end": 0.0}]
        return {
            "name": "window",
            "audio": dry,
            "dur": len(dry) / SR,
            "bpm": float(feat.get("bpm") or 0.0),
            "beats": np.asarray(feat["beats"], dtype=np.float64),
            "downbeats": np.asarray(feat["downbeats"], dtype=np.float64),
            "segments": segments,
            "stems": {name: np.asarray(stem).T for name, stem in stems.items()},
        }

    def assemble(a_audio, a_start, transition, b_audio, b_start, b_gain=1.0):
        pre = a_audio[max(0, a_start - PAD_FRAMES):a_start]
        post = b_audio[b_start:b_start + PAD_FRAMES] * b_gain
        parts = [part for part in (pre, transition, post) if len(part)]
        if not parts:
            return np.zeros((0, 2), dtype=np.float64)
        return np.vstack(parts)

    with tempfile.TemporaryDirectory(prefix="aux-ab-") as tmp:
        a_wav = os.path.join(tmp, "a.wav")
        b_wav = os.path.join(tmp, "b.wav")
        bridge_wav = os.path.join(tmp, "bridge.wav")
        try:
            decode(source_a, a_wav, tail=True)
            decode(source_b, b_wav, tail=False)
        except ValueError:
            print("error: cannot decode inputs", file=sys.stderr)
            return 1

        dry_a, rate_a = sf.read(a_wav, dtype="float64")
        dry_b, rate_b = sf.read(b_wav, dtype="float64")
        if rate_a != SR or rate_b != SR or len(dry_a) == 0 or len(dry_b) == 0:
            print("error: decoded window is empty or invalid", file=sys.stderr)
            return 1

        req = {
            "mode": "full",
            "sample_rate": SR,
            "workdir": tmp,
            "a": {
                "catalog_id": "a",
                "rendition": "window",
                "start_sample": 0,
                "total_samples": len(dry_a),
                "frames": len(dry_a),
            },
            "b": {
                "catalog_id": "b",
                "rendition": "window",
                "start_sample": 0,
                "total_samples": len(dry_b),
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

        def capture(path, rate, side, req_in, workdir, models, timings):
            feat, stems, qa = original_analyze(path, rate, side, req_in, workdir, models, timings)
            captured[side] = (feat, stems)
            return feat, stems, qa

        worker.analyze_heavy = capture
        resp = None
        player_error = ""
        try:
            resp = worker.run_bridge(req)
        except Exception as exc:
            if not (args.decks and isinstance(exc, worker.RenderRefusal)):
                player_error = short_error(exc)
        finally:
            worker.analyze_heavy = original_analyze

        if set(captured) != {"tail", "head"}:
            print("player failed: %s" % (player_error or "worker analysis incomplete"), file=sys.stderr)
            return 1

        results = {}
        ref_error = ""
        if resp is not None:
            try:
                bridge, bridge_rate = sf.read(bridge_wav, dtype="float64")
                if bridge_rate != SR:
                    raise ValueError("bridge has unexpected sample rate")
                excerpt = assemble(dry_a, int(resp["a_local_start"]), bridge, dry_b, int(resp["b_resume"]))
                results["player"] = (excerpt, str(resp["recipe"]), len(bridge))
            except Exception as exc:
                player_error = short_error(exc)

        if args.decks:
            if player_error:
                print("player failed: %s" % player_error, file=sys.stderr)
                return 1
            if resp is None:
                gapless = np.vstack((dry_a[-PAD_FRAMES:], dry_b[:PAD_FRAMES]))
                results["player"] = (gapless, "gapless", 0)
            baseline, recipe, frames = results["player"]
            excerpts = [("player:" + recipe, baseline, frames)]
            fa, sa = captured["tail"]
            fb, sb = captured["head"]
            choices = decks.deck_choices(dry_a, dry_b, fa, fb,
                                         {k: np.asarray(v).T for k, v in sa.items()},
                                         {k: np.asarray(v).T for k, v in sb.items()}, SR)
            if not choices:
                print("no eligible deck transitions for this pair", file=sys.stderr)
                return 1
            for name, (start, bridge, resume) in choices.items():
                excerpts.append((name, assemble(dry_a, start, bridge, dry_b, resume), len(bridge)))
            write_blind(output_dir, excerpts)
            return 0

        try:
            track_a = track(captured["tail"][0], captured["tail"][1], dry_a)
            track_b = track(captured["head"][0], captured["head"][1], dry_b)
            rendered, ref_a_start, ref_b_end, gain_b, recipe, meta = reference.choose_and_render_transition(
                track_a, track_b, tmp, 0, {})
            transition = np.asarray(rendered, dtype=np.float64)
            if transition.ndim == 1:
                transition = np.column_stack([transition, transition])
            excerpt = reference.stereo_limit(
                assemble(dry_a, int(ref_a_start), transition, dry_b, int(ref_b_end), float(gain_b)))
            results["reference"] = (excerpt, str(recipe), len(transition))
        except Exception as exc:
            ref_error = short_error(exc)

        if not results:
            print("player failed: %s" % player_error, file=sys.stderr)
            print("reference failed: %s" % ref_error, file=sys.stderr)
            return 1

        os.mkdir(output_dir, 0o700)
        for name in ("reference", "player"):
            if name not in results:
                continue
            excerpt, recipe, transition_frames = results[name]
            sf.write(os.path.join(output_dir, name + ".wav"), excerpt, SR, subtype="PCM_16")
            excerpt_peak = float(np.max(np.abs(excerpt))) if len(excerpt) else 0.0
            print("%s recipe=%s transition=%.3fs excerpt=%.3fs excerpt_peak=%.4f file=%s.wav"
                  % (name, recipe, transition_frames / SR, len(excerpt) / SR, excerpt_peak, name))
        if player_error:
            print("player failed: %s" % player_error)
        if ref_error:
            print("reference failed: %s" % ref_error)
        if player_error or ref_error:
            return 1
        return 0


if __name__ == "__main__":
    sys.exit(main())
