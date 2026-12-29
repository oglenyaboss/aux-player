import io
import json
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
    from . import compare, decks
else:
    import compare
    import decks


class Refusal(Exception):
    pass


class BlindTest(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.out = Path(tmp.name) / "blind"
        self.source = Path(tmp.name) / "input.wav"
        sf.write(self.source, np.full((1000, 2), .1), compare.SR)
        self.worker = Mock(RenderRefusal=Refusal)
        self.worker.analyze_heavy.return_value = ({}, {"drums": np.zeros((2, 1000))}, {})
        self.worker.run_bridge.side_effect = self.render
        self.failure = None
        self.choices = {"drum_swap": (900, np.full((100, 2), 1.9), 100)}

    def render(self, req):
        for side in ("tail", "head"):
            self.worker.analyze_heavy(None, compare.SR, side, None, None, None, None)
        if self.failure:
            raise self.failure
        sf.write(req["bridge_wav"], np.full((100, 2), .4), compare.SR, subtype="FLOAT")
        return {"recipe": "echo", "a_local_start": 900, "b_resume": 100}

    def run_lab(self, *flags):
        env = {"AUX_AUTOMIX_" + key + "_CKPT": str(self.source) for key in ("BEAT", "DEMUCS")}
        argv = ["compare.py", *flags, str(self.source), str(self.source), str(self.out)]
        self.stdout = io.StringIO()
        with (patch.dict(os.environ, env), patch.object(sys, "argv", argv),
              patch.object(sys, "path", sys.path.copy()),
              patch.dict(sys.modules, automix_worker=self.worker, decks=decks, automix_reference=None),
              patch.object(decks, "deck_choices", return_value=self.choices) as choose,
              redirect_stdout(self.stdout), redirect_stderr(io.StringIO())):
            code = compare.main()
            if code == 0:
                self.assertEqual(choose.call_args.args[4]["drums"].shape, (1000, 2))
            return code

    def test_blind(self):
        self.assertEqual(self.run_lab("--decks"), 0)
        self.worker.run_bridge.assert_called_once()
        self.assertEqual(self.out.stat().st_mode & 0o777, 0o700)
        self.assertEqual(sorted(p.name for p in self.out.iterdir()), ["01.wav", "02.wav", "key.json"])
        levels = {}
        for name, info in json.loads((self.out / "key.json").read_text()).items():
            data, rate = sf.read(self.out / name)
            self.assertEqual((len(data), rate, info["bridge_frames"]), (1900, compare.SR, 100))
            levels[info["recipe"]] = np.max(abs(data))
        self.assertAlmostEqual(levels["drum_swap"], .95, places=4)
        self.assertAlmostEqual(levels["player:echo"], .2, places=4)
        self.assertNotRegex(self.stdout.getvalue(), "drum_swap|echo")
        self.assertEqual(self.run_lab("--decks"), 2)
        self.worker.run_bridge.assert_called_once()

    def test_only_render_refusal_means_gapless(self):
        self.failure = RuntimeError()
        self.assertEqual(self.run_lab("--decks"), 1)
        self.assertFalse(self.out.exists())
        self.failure = Refusal()
        self.assertEqual(self.run_lab("--decks"), 0)
        key = json.loads((self.out / "key.json").read_text())
        self.assertIn({"recipe": "player:gapless", "bridge_frames": 0}, key.values())

    def test_no_safe_choices(self):
        self.choices.clear()
        self.assertEqual(self.run_lab("--decks"), 1)
        self.assertFalse(self.out.exists())
