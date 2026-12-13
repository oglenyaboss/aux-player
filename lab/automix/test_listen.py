import io
import os
import subprocess
import sys
import tempfile
import types
import unittest
import wave
import xml.etree.ElementTree as ET
from contextlib import redirect_stderr, redirect_stdout
from unittest import mock

sys.dont_write_bytecode = True
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

import numpy as np

import listen

NS = "{http://www.w3.org/2000/svg}"


def frames(base, n):
    return (base + np.arange(n * 2, dtype=np.float64)).reshape(n, 2) / 1000.0


def parse_wav(data):
    with wave.open(io.BytesIO(data)) as w:
        assert w.getnchannels() == 2 and w.getsampwidth() == 2
        raw = w.readframes(w.getnframes())
        rate = w.getframerate()
    return np.frombuffer(raw, dtype="<i2").reshape(-1, 2).astype(np.float64) / 32768.0, rate


def write_wav(path, arr, rate=44100):
    pcm = np.rint(np.clip(arr, -1, 1) * 32767).astype("<i2")
    with wave.open(path, "wb") as w:
        w.setnchannels(2)
        w.setsampwidth(2)
        w.setframerate(rate)
        w.writeframes(pcm.tobytes())


class FakeRefusal(ValueError):
    def __init__(self, message, code):
        super().__init__(message)
        self.code = code


def fake_stems(n, scale=1.0):
    ch = [np.full(n, 0.1 * scale), np.full(n, 0.2 * scale)]
    return {k: [c.copy() for c in ch] for k in ("drums", "bass", "vocals", "other")}


def run_main(with_grid=True, refuse=False, play_fail=False):
    a = frames(10, 8)
    b = frames(200, 9)
    bridge = frames(400, 2)
    played = []
    grid_seen = {}

    worker = types.ModuleType("automix_worker")
    worker.RenderRefusal = FakeRefusal

    def analyze(path, rate, side, req, workdir, models, timings):
        n = 8 if side == "tail" else 9
        feat = {"bpm": 120.0, "beats": [0.0], "downbeats": [0.0]}
        return feat, fake_stems(n), {}

    def run_bridge(req):
        worker.analyze_heavy(req["a_wav"], req["sample_rate"], "tail", req["a"], req["workdir"], None, {})
        worker.analyze_heavy(req["b_wav"], req["sample_rate"], "head", req["b"], req["workdir"], None, {})
        if refuse:
            raise FakeRefusal("no feasible transition", "infeasible\nraw")
        write_wav(req["bridge_wav"], bridge, req["sample_rate"])
        return {
            "a_local_start": 5,
            "a_local_end": 7,
            "b_entry": 1,
            "b_resume": 3,
            "recipe": "test-recipe",
        }

    worker.analyze_heavy = analyze
    worker.run_bridge = run_bridge

    grid_mod = types.ModuleType("grid")

    def grid(ga, gb, fa, fb, sa, sb, rate):
        grid_seen.update(a=ga, b=gb, fa=fa, rate=rate, sa=sa, sb=sb)
        if not with_grid:
            return None
        return np.vstack([ga[:6], gb[2:]]), 6, 2

    grid_mod.grid = grid

    old_env = dict(os.environ)
    old_modules = {k: sys.modules.get(k) for k in ("automix_worker", "grid")}
    chart_path = []

    def fake_run(cmd, input=None, check=False, **kw):
        played.append((list(cmd), input))
        if play_fail:
            raise subprocess.CalledProcessError(1, cmd)
        return types.SimpleNamespace(returncode=0)

    with tempfile.TemporaryDirectory() as tmp:
        d = os.path.join(tmp, "scratch")
        os.mkdir(d)
        write_wav(os.path.join(d, "a.wav"), a)
        write_wav(os.path.join(d, "b.wav"), b)
        for name in ("beat", "demucs"):
            open(os.path.join(tmp, name), "w").close()
        os.environ["AUX_AUTOMIX_BEAT_CKPT"] = os.path.join(tmp, "beat")
        os.environ["AUX_AUTOMIX_DEMUCS_CKPT"] = os.path.join(tmp, "demucs")
        os.environ["AUX_AUTOMIX_THREADS"] = "2"
        sys.modules["automix_worker"] = worker
        sys.modules["grid"] = grid_mod
        out, err = io.StringIO(), io.StringIO()
        try:
            with mock.patch.object(listen.subprocess, "run", fake_run):
                with redirect_stdout(out), redirect_stderr(err):
                    code = listen.main([d, "44108", "44100"])
        finally:
            for k, v in old_modules.items():
                if v is None:
                    sys.modules.pop(k, None)
                else:
                    sys.modules[k] = v
            os.environ.clear()
            os.environ.update(old_env)
        text = out.getvalue()
        for word in text.split():
            if word.startswith("/tmp/aux-beats-") and word.endswith(".svg"):
                chart_path.append(word)
    return {
        "a": a, "b": b, "bridge": bridge, "played": played, "grid_seen": grid_seen,
        "code": code, "stdout": text, "stderr": err.getvalue(), "chart": chart_path[:1],
    }


class TestAssembly(unittest.TestCase):
    def test_r1_lengths_player_resume_and_concat(self):
        a, b, bridge = frames(0, 8), frames(100, 9), frames(200, 2)
        concat = listen.build_concat(a, b)
        player = listen.build_player(a, bridge, b, 5, 3)
        self.assertEqual((len(concat), len(player)), (17, 13))
        np.testing.assert_array_equal(concat, np.vstack([a, b]))
        np.testing.assert_array_equal(player, np.vstack([a[:5], bridge, b[3:]]))
        np.testing.assert_array_equal(player[7], b[3])
        self.assertFalse(np.array_equal(player[7], b[1]))

    def test_r2_common_gain_caps_two_peak(self):
        a = np.array([[0.5, -0.25], [0.1, 0.1]])
        mix = np.array([[2.0, 0.0], [1.0, 0.5]])
        gain = listen.common_gain([a, mix])
        self.assertAlmostEqual(gain, 0.45)
        scaled = [x * gain for x in (a, mix)]
        self.assertLessEqual(max(float(np.max(np.abs(x))) for x in scaled), 0.901)
        np.testing.assert_array_equal(scaled[0][0], a[0] * gain)

    def test_r2_main_grid_plays_three_in_order(self):
        r = run_main(with_grid=True)
        self.assertEqual(r["code"], 0, r["stderr"])
        self.assertEqual(len(r["played"]), 3)
        for cmd, _ in r["played"]:
            self.assertEqual(cmd, ["mpv", "--no-config", "--no-video", "--no-terminal",
                                   "--no-resume-playback", "--really-quiet", "-"])
        sounds = [parse_wav(data)[0] for _, data in r["played"]]
        self.assertEqual([len(s) for s in sounds], [17, 13, 13])
        self.assertLessEqual(max(float(np.max(np.abs(s))) for s in sounds), 0.901)
        np.testing.assert_allclose(sounds[0][:8], r["a"], atol=1 / 32768)
        np.testing.assert_allclose(sounds[1][:5], r["a"][:5], atol=1 / 32768)
        np.testing.assert_allclose(sounds[1][7:], r["b"][3:], atol=1 / 32768)
        np.testing.assert_allclose(sounds[2][:6], r["a"][:6], atol=1 / 32768)
        np.testing.assert_allclose(sounds[2][6:], r["b"][2:], atol=1 / 32768)
        self.assertEqual(r["grid_seen"]["sa"]["drums"].shape, (8, 2))
        self.assertEqual(r["grid_seen"]["rate"], 44100)
        labels = [r["stdout"].index(w) for w in ("variant 1", "variant 2", "variant 3")]
        self.assertEqual(labels, sorted(labels))
        self.assertIn("test-recipe", r["stdout"])
        self.assertIn("A end frame 44107", r["stdout"])
        self.assertIn("A FX start (bridge)", r["stdout"])
        self.assertTrue(r["chart"] and os.path.isfile(r["chart"][0]))
        try:
            root = ET.parse(r["chart"][0]).getroot()
            cue_x = {
                e.get("data-cue"): float(e.get("x1"))
                for e in root.iter(NS + "line")
                if e.get("data-cue")
            }
            self.assertAlmostEqual(
                cue_x["player-a"], listen.LEFT + listen.PLOT_W * 7 / 9, places=1)
            self.assertAlmostEqual(
                cue_x["player-fx-a"], listen.LEFT + listen.PLOT_W * 5 / 9, places=1)
        finally:
            os.unlink(r["chart"][0])

    def test_r2_main_grid_none_skips_third(self):
        r = run_main(with_grid=False)
        self.assertEqual(r["code"], 0, r["stderr"])
        self.assertEqual(len(r["played"]), 2)
        self.assertIn("grid", r["stdout"])
        self.assertIn("unreliable", r["stdout"])
        if r["chart"]:
            os.unlink(r["chart"][0])

    def test_r2_main_refusal_plays_dry_fallback(self):
        r = run_main(with_grid=True, refuse=True)
        self.assertEqual(r["code"], 0, r["stderr"])
        self.assertEqual(len(r["played"]), 3)
        self.assertIn("fallback", r["stdout"])
        self.assertIn("infeasible_raw", r["stdout"])
        self.assertNotIn("no feasible transition", r["stdout"] + r["stderr"])
        self.assertEqual(r["played"][1][1], r["played"][0][1])
        if r["chart"]:
            os.unlink(r["chart"][0])

    def test_r2_main_playback_failure_aborts_nonzero(self):
        r = run_main(with_grid=True, play_fail=True)
        self.assertEqual(r["code"], 1)
        self.assertEqual(len(r["played"]), 1)
        self.assertIn("playback failed", r["stderr"])
        if r["chart"]:
            os.unlink(r["chart"][0])


class TestChart(unittest.TestCase):
    def test_r3_beats_geometry_stems_and_cues(self):
        n = 28 * 100

        def stems(drums):
            return {k: np.full((n, 2), v) for k, v in
                    (("drums", drums), ("bass", 0.4), ("vocals", 0.2), ("other", 0.1))}

        svg = listen.svg_text(
            np.zeros((n, 2)), np.zeros((n, 2)), stems(0.8), stems(0.4),
            {"beats": [1.0, 14.0], "downbeats": [1.0]},
            {"beats": [2.0], "downbeats": [2.0]},
            100, a_start_s=100.0, player_a_s=101.0, player_fx_a_s=100.5,
            player_b_s=2.0, grid_a_s=114.0, grid_b_s=9.0)
        root = ET.fromstring(svg)
        texts = " ".join(e.text or "" for e in root.iter(NS + "text"))
        for word in ("drums", "vocals", "bass", "player A exit", "grid A exit",
                     "player A FX start (bridge)", "100.500s",
                     "101.000s", "114.000s", "2.000s", "9.000s"):
            self.assertIn(word, texts)
        beat_lines = [e for e in root.iter(NS + "line")
                      if e.get("data-kind") == "beat" and e.get("data-panel") == "a"]
        self.assertEqual(len(beat_lines), 2)
        dist = abs(float(beat_lines[1].get("x1")) - float(beat_lines[0].get("x1")))
        self.assertAlmostEqual(dist, listen.PLOT_W * 13 / 28, places=2)
        kinds = {e.get("data-stem") for e in root.iter(NS + "polyline")}
        self.assertTrue({"bass", "drums", "vocals"} <= kinds)
        cue_lines = {e.get("data-cue") for e in root.iter(NS + "line") if e.get("data-cue")}
        self.assertTrue(
            {"player-a", "player-fx-a", "player-b", "grid-a", "grid-b"} <= cue_lines)
        elements = list(root.iter())
        beat_at = next(i for i, e in enumerate(elements) if e.get("data-kind") == "beat")
        stem_at = next(i for i, e in enumerate(elements) if e.tag == NS + "polyline")
        cue_at = next(i for i, e in enumerate(elements) if e.get("data-cue"))
        self.assertLess(beat_at, stem_at)
        self.assertLess(stem_at, cue_at)
        tick_a_y = max(
            float(e.get("y")) for e in root.iter(NS + "text")
            if e.get("data-panel") == "a")
        cue_b_y = next(
            float(e.get("y")) for e in root.iter(NS + "text")
            if (e.text or "").startswith("player B entry"))
        self.assertGreaterEqual(cue_b_y - tick_a_y, 40)
        rects = [e for e in root.iter(NS + "rect") if e.get("fill") == "none"]
        drums_y = {}
        for e in root.iter(NS + "polyline"):
            if e.get("data-stem") == "drums":
                drums_y[e.get("data-panel")] = float(e.get("points").split()[0].split(",")[1])
        height_a = float(rects[0].get("y")) + 120 - drums_y["a"]
        height_b = float(rects[1].get("y")) + 120 - drums_y["b"]
        self.assertAlmostEqual(height_b / height_a, 0.5, places=2)
        self.assertEqual(root.get("font-family"), "sans-serif")
        title_y = next(
            float(e.get("y")) for e in root.iter(NS + "text")
            if e.text == "A tail")
        label_ys = [
            float(e.get("y")) for e in root.iter(NS + "text")
            if (e.text or "").startswith(
                ("player A exit", "player A FX start", "grid A exit"))]
        self.assertEqual(len(label_ys), 3)
        for y in label_ys:
            self.assertGreaterEqual(abs(title_y - y), 16)
        ticks = {
            panel: [e.text for e in root.iter(NS + "text")
                    if e.get("data-panel") == panel]
            for panel in ("a", "b")}
        self.assertIn("128.000s", ticks["a"])
        self.assertIn("28.000s", ticks["b"])
        small = np.zeros((2700, 2))
        small_stems = {k: np.full((2700, 2), 0.1) for k in
                       ("drums", "bass", "vocals", "other")}
        svg_small = listen.svg_text(
            small, small, small_stems, small_stems, {}, {}, 100,
            a_start_s=100.0)
        root_small = ET.fromstring(svg_small)
        ticks_small = {
            panel: [e.text for e in root_small.iter(NS + "text")
                    if e.get("data-panel") == panel]
            for panel in ("a", "b")}
        self.assertIn("127.000s", ticks_small["a"])
        self.assertNotIn("125.000s", ticks_small["a"])
        self.assertIn("27.000s", ticks_small["b"])
        self.assertNotIn("25.000s", ticks_small["b"])

        def rms_labels(chart_root):
            return {
                (e.get("data-rms-panel"), e.get("data-rms")): e.text
                for e in chart_root.iter(NS + "text")
                if e.get("data-rms")}

        labels = rms_labels(root)
        for panel in ("a", "b"):
            self.assertEqual(labels[(panel, "title")], "RMS")
            self.assertEqual(labels[(panel, "max")], "0.800")
            self.assertEqual(labels[(panel, "half")], "0.400")
            self.assertEqual(labels[(panel, "zero")], "0.000")
        rms_ys = {}
        for e in root.iter(NS + "text"):
            if e.get("data-rms"):
                rms_ys.setdefault(e.get("data-rms-panel"), []).append(
                    float(e.get("y")))
        for ys in rms_ys.values():
            ys.sort()
            for prev, cur in zip(ys, ys[1:]):
                self.assertGreaterEqual(cur - prev, 16)
        scaled_a = {k: v * 0.1 for k, v in stems(0.8).items()}
        scaled_b = {k: v * 0.1 for k, v in stems(0.4).items()}
        svg_scaled = listen.svg_text(
            np.zeros((n, 2)), np.zeros((n, 2)), scaled_a, scaled_b,
            {}, {}, 100, a_start_s=100.0)
        scaled_labels = rms_labels(ET.fromstring(svg_scaled))
        self.assertEqual(scaled_labels[("a", "max")], "0.080")
        self.assertEqual(scaled_labels[("b", "half")], "0.040")
        self.assertNotEqual(labels, scaled_labels)
        tiny_a = {k: v * 0.0005 for k, v in stems(0.8).items()}
        tiny_b = {k: v * 0.0005 for k, v in stems(0.4).items()}
        svg_tiny = listen.svg_text(
            np.zeros((n, 2)), np.zeros((n, 2)), tiny_a, tiny_b,
            {}, {}, 100, a_start_s=100.0)
        tiny_labels = rms_labels(ET.fromstring(svg_tiny))
        for panel in ("a", "b"):
            self.assertEqual(tiny_labels[(panel, "max")], "0.0004")
            self.assertEqual(tiny_labels[(panel, "half")], "0.0002")
            self.assertEqual(tiny_labels[(panel, "zero")], "0.000")


if __name__ == "__main__":
    unittest.main()
