import importlib
import io
import os
import sys
import tempfile
import unittest
from contextlib import redirect_stderr, redirect_stdout
from pathlib import Path
from unittest.mock import Mock, patch

import numpy as np
import soundfile as sf

if __package__:
    from . import perform
else:
    import perform

STEMS = ("drums", "vocals", "bass", "other")
SCORE_NAME = f"{perform.__package__}.score" if perform.__package__ else "score"


class PublishTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.out = Path(self.tmp.name) / "out"

    def test_stereo_attenuated_pcm16(self):
        perform.publish(self.out, np.array([[2., -1.], [.5, 0.]]))
        self.assertEqual(self.out.stat().st_mode & 0o777, 0o700)
        self.assertEqual([p.name for p in self.out.iterdir()], ["mix.wav"])
        info = sf.info(self.out / "mix.wav")
        self.assertEqual((info.samplerate, info.subtype, info.channels), (44100, "PCM_16", 2))
        data, rate = sf.read(self.out / "mix.wav", dtype="float64")
        self.assertEqual(rate, 44100)
        np.testing.assert_allclose(data, [[.95, -.475], [.2375, 0.]], atol=1 / 32768)

    def test_rerun_refuses_and_preserves(self):
        perform.publish(self.out, np.array([[2., -1.], [.5, 0.]]))
        before = (self.out / "mix.wav").read_bytes()
        with self.assertRaises(FileExistsError):
            perform.publish(self.out, np.array([[1., 1.]]))
        self.assertEqual((self.out / "mix.wav").read_bytes(), before)

    def test_nonfinite_and_empty_refused_before_mkdir(self):
        for i, bad in enumerate((np.array([[np.nan, 0.]]), np.array([[np.inf, 0.]]),
                                 np.zeros((0, 2)))):
            out = Path(self.tmp.name) / f"bad{i}"
            with self.assertRaises(ValueError):
                perform.publish(out, bad)
            self.assertFalse(out.exists())

    def test_silence_publishes(self):
        perform.publish(self.out, np.zeros((2, 2)))
        data, _ = sf.read(self.out / "mix.wav", dtype="float64")
        np.testing.assert_array_equal(data, np.zeros((2, 2)))


class MainTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.root = Path(self.tmp.name)
        self.out = self.root / "out"

    def run_main(self, argv):
        stderr = io.StringIO()
        with redirect_stdout(io.StringIO()), redirect_stderr(stderr):
            code = perform.main(argv)
        return code, stderr.getvalue()

    def run_mocked(self, outcome, frames=(1000, 800), routine="roll", cue="2.5", bpm="126"):
        sources = []
        for name, count, value in (("a.wav", frames[0], .1), ("b.wav", frames[1], .2)):
            source = self.root / name
            sf.write(source, np.full((count, 2), value), 44100)
            sources.append(source)
        worker = Mock()
        worker.load_models.return_value = object()
        worker.analyze_heavy.side_effect = lambda path, rate, side, req, workdir, models, timings: (
            {}, {name: np.zeros((2, req["total_samples"])) for name in STEMS}, {})
        score = Mock(wraps=importlib.import_module(SCORE_NAME))
        if isinstance(outcome, Exception):
            score.render.side_effect = outcome
        else:
            score.render.return_value = outcome
        env = {"AUX_AUTOMIX_BEAT_CKPT": str(sources[0]),
               "AUX_AUTOMIX_DEMUCS_CKPT": str(sources[1]),
               "AUX_AUTOMIX_THREADS": "3"}
        modules = {"automix_worker": worker, SCORE_NAME: score}
        stderr = io.StringIO()
        argv = [str(sources[0]), str(sources[1]), str(self.out),
                routine, "1.5", cue, bpm]
        with (patch.dict(os.environ, env), patch.object(sys, "path", sys.path.copy()),
              patch.dict(sys.modules, modules),
              redirect_stdout(io.StringIO()), redirect_stderr(stderr)):
            code = perform.main(argv)
        return code, stderr.getvalue(), worker, score, sources

    def test_help(self):
        stdout = io.StringIO()
        with redirect_stdout(stdout), self.assertRaises(SystemExit) as caught:
            perform.main(["--help"])
        self.assertEqual(caught.exception.code, 0)
        self.assertIn("ROUTINE", stdout.getvalue())

    def test_missing_inputs_no_output(self):
        argv = [str(self.root / "a.wav"), str(self.root / "b.wav"), str(self.out),
                "routine", "1", "2", "120"]
        code, stderr = self.run_main(argv)
        self.assertNotEqual(code, 0)
        self.assertFalse(self.out.exists())
        self.assertNotIn(str(self.root), stderr)
        self.assertNotIn("Traceback", stderr)

    def test_existing_output_rejected_first(self):
        self.out.mkdir()
        code, stderr, worker, _, _ = self.run_mocked(None)
        self.assertEqual(code, 2)
        worker.load_models.assert_not_called()
        self.assertEqual(list(self.out.iterdir()), [])
        self.assertNotIn(str(self.root), stderr)

    def test_bad_arguments_refused_before_analysis(self):
        for args in ({"cue": "nan"}, {"cue": "inf"}, {"cue": "-inf"},
                     {"bpm": "210"}, {"routine": "typo"}):
            with self.subTest(args=args):
                code, _, worker, _, _ = self.run_mocked(None, **args)
                self.assertEqual(code, 2)
                worker.load_models.assert_not_called()
                self.assertFalse(self.out.exists())

    def test_render_flow(self):
        code, stderr, worker, score, sources = self.run_mocked(
            np.array([[2., -1.], [.5, 0.]]))
        self.assertEqual(code, 0, stderr)
        worker.load_models.assert_called_once()
        self.assertEqual(worker.load_models.call_args.args[0], os.path.abspath(str(sources[0])))
        self.assertEqual(worker.load_models.call_args.args[1], os.path.abspath(str(sources[1])))
        self.assertEqual(worker.load_models.call_args.args[2], 3)
        self.assertEqual([c.args[2] for c in worker.analyze_heavy.call_args_list], ["tail", "head"])
        reqs = [c.args[3] for c in worker.analyze_heavy.call_args_list]
        self.assertEqual(reqs[0]["catalog_id"], "a")
        self.assertEqual(reqs[1]["catalog_id"], "b")
        for req, frames in zip(reqs, (1000, 800)):
            self.assertEqual(req["rendition"], "window")
            self.assertEqual(req["start_sample"], 0)
            self.assertEqual(req["total_samples"], frames)
        score.render.assert_called_once()
        name, side_a, side_b, exit_s, cue_s, bpm = score.render.call_args.args
        self.assertEqual((name, exit_s, cue_s, bpm), ("roll", 1.5, 2.5, 126.0))
        self.assertEqual(side_a["mix"].shape, (1000, 2))
        self.assertEqual(side_b["mix"].shape, (800, 2))
        for side, frames in ((side_a, 1000), (side_b, 800)):
            self.assertEqual(set(side), {"mix", *STEMS})
            for stem in side.values():
                self.assertEqual(stem.shape, (frames, 2))
        self.assertEqual([p.name for p in self.out.iterdir()], ["mix.wav"])
        data, rate = sf.read(self.out / "mix.wav", dtype="float64")
        self.assertEqual(rate, 44100)
        np.testing.assert_allclose(data, [[.95, -.475], [.2375, 0.]], atol=1 / 32768)

    def test_score_refusal_no_output(self):
        code, stderr, worker, score, sources = self.run_mocked(
            ValueError("cannot render /hidden/path"), frames=(100, 100))
        self.assertNotEqual(code, 0)
        self.assertFalse(self.out.exists())
        self.assertNotIn("/hidden/path", stderr)
        self.assertNotIn("Traceback", stderr)


if __name__ == "__main__":
    unittest.main()
