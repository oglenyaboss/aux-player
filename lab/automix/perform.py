#!/usr/bin/env python3
import argparse
import importlib
import math
import os
import sys
import tempfile

sys.dont_write_bytecode = True

if __package__:
    from . import compare
else:
    import compare


def publish(out, audio):
    import numpy as np
    import soundfile as sf

    audio = np.asarray(audio, dtype=np.float64)
    if audio.ndim != 2 or audio.shape[1] != 2 or not len(audio) or not np.isfinite(audio).all():
        raise ValueError("audio must be finite stereo")
    peak = float(np.max(np.abs(audio)))
    gain = 1.0 if peak == 0.0 else min(1.0, .95 / peak)
    os.mkdir(out, 0o700)
    sf.write(os.path.join(out, "mix.wav"), audio * gain, compare.SR, subtype="PCM_16")


def analyze(src, side, catalog_id, tail, worker, models, timings, tmp):
    import numpy as np
    import soundfile as sf

    wav = os.path.join(tmp, side + ".wav")
    compare.decode(src, wav, tail=tail)
    dry, _ = sf.read(wav, dtype="float64")
    req = {"catalog_id": catalog_id, "rendition": "window", "start_sample": 0,
           "total_samples": len(dry), "frames": len(dry)}
    _, stems, _ = worker.analyze_heavy(wav, compare.SR, side, req, tmp, models, timings)
    return {"mix": dry, **{name: np.asarray(stem).T for name, stem in stems.items()}}


def main(argv=None):
    parser = argparse.ArgumentParser(
        description="Offline manually cued routine from two local files. "
                    "Uses the last up-to-28 s tail of the first file and the "
                    "first up-to-28 s head of the second. Writes mix.wav to "
                    "a new output directory.")
    parser.add_argument("a", metavar="A", help="first local audio file, its last up-to-28 s tail is used")
    parser.add_argument("b", metavar="B", help="second local audio file, its first up-to-28 s head is used")
    parser.add_argument("out", metavar="OUT_DIR", help="new output directory, must not already exist")
    parser.add_argument("routine", metavar="ROUTINE", help="routine name passed to the score")
    parser.add_argument("exit_s", metavar="EXIT_S", help="A exit time in seconds")
    parser.add_argument("cue_s", metavar="CUE_S", help="B cue time in seconds")
    parser.add_argument("bpm", metavar="BPM", help="target tempo in BPM")
    values = sys.argv[1:] if argv is None else list(argv)
    args = parser.parse_args(["--", *values] if len(values) == 7 else values)

    try:
        if (os.path.lexists(args.out) or not os.path.isfile(args.a)
                or not os.path.isfile(args.b)):
            raise ValueError
        exit_s, cue_s, bpm = map(float, (args.exit_s, args.cue_s, args.bpm))
        if not all(map(math.isfinite, (exit_s, cue_s))) or min(exit_s, cue_s) < 0:
            raise ValueError
        score = importlib.import_module(f"{__package__}.score" if __package__ else "score")
        score.validate(args.routine, bpm)
        beat = os.path.abspath(os.environ.get("AUX_AUTOMIX_BEAT_CKPT", ""))
        demucs = os.path.abspath(os.environ.get("AUX_AUTOMIX_DEMUCS_CKPT", ""))
        threads = int(os.environ.get("AUX_AUTOMIX_THREADS", "3"))
        if not os.path.isfile(beat) or not os.path.isfile(demucs) or threads not in (2, 3):
            raise ValueError
    except Exception:
        print("error: invalid input", file=sys.stderr)
        return 2

    for key in ("HF_HUB_OFFLINE", "TRANSFORMERS_OFFLINE"):
        os.environ.setdefault(key, "1")
    try:
        repo = os.path.abspath(os.path.join(
            os.path.dirname(os.path.abspath(__file__)), "..", ".."))
        sys.path.insert(0, os.path.join(repo, "internal", "automix"))
        import automix_worker as worker

        with tempfile.TemporaryDirectory(prefix="aux-perform-") as tmp:
            timings = {}
            models = worker.load_models(beat, demucs, threads, timings)
            a = analyze(os.path.abspath(args.a), "tail", "a", True,
                        worker, models, timings, tmp)
            b = analyze(os.path.abspath(args.b), "head", "b", False,
                        worker, models, timings, tmp)
            publish(os.path.abspath(args.out),
                    score.render(args.routine, a, b, exit_s, cue_s, bpm))
    except Exception:
        print("error: processing failed", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
