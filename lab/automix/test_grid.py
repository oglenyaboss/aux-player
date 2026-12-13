import copy
import unittest

import numpy as np

try:
    from grid import grid
except ImportError:
    from lab.automix.grid import grid


RATE = 1000
STEMS = ("vocals", "bass", "drums", "other")


def make(n, vocals, bass, drums, other):
    sa = {
        "vocals": np.zeros((n, 2)),
        "bass": np.full((n, 2), bass),
        "drums": np.full((n, 2), drums),
        "other": np.full((n, 2), other),
    }
    sa["vocals"][:] = vocals
    dry = sum(sa[k] for k in STEMS)
    return dry, sa


def fixture(a_vocals=None, b_vocals=None, b_downbeats=None, b_step=0.5):
    a, sa = make(11000, 0.0 if a_vocals is None else a_vocals, 0.0, 0.10, 0.05)
    b, sb = make(10000, 0.0 if b_vocals is None else b_vocals, 0.05, 0.10, 0.02)
    if b_downbeats is None:
        b_downbeats = [1.2, 3.2, 5.2, 7.2, 9.2]
    fa = {"beats": [i * 0.5 for i in range(22)], "downbeats": [0, 2, 4, 6, 8, 10]}
    start = b_downbeats[0] % b_step
    count = int(np.ceil((10 - start) / b_step))
    fb = {
        "beats": [start + i * b_step for i in range(count)],
        "downbeats": b_downbeats,
    }
    return a, b, fa, fb, sa, sb



def live_fixture(with_phase=True):
    a, sa = make(28000, 0.0, 0.0, 0.10, 0.05)
    a[21720:] = 0.0
    for k in STEMS:
        sa[k][21720:] = 0.0
    b_vocals = np.zeros((28000, 2))
    b_vocals[100] = 1.0
    b, sb = make(28000, b_vocals, 0.05, 0.10, 0.02)
    down_a = [
        0.72, 3.74, 6.74, 9.72, 12.74, 15.74, 18.72, 20.22, 21.72, 23.22
    ]
    if not with_phase:
        down_a.remove(18.72)
    fa = {
        "beats": [
            0, 0.72, 1.48, 2.2, 2.96, 3.74, 4.48, 5.22, 5.98, 6.74, 7.46,
            8.26, 8.98, 9.72, 10.48, 11.24, 11.98, 12.74, 13.48, 14.24, 15,
            15.74, 16.48, 17.24, 17.98, 18.72, 19.48, 20.22, 20.96, 21.72,
            22.46, 23.22,
        ],
        "downbeats": down_a,
    }
    fb = {
        "beats": [
            0, 0.74, 1.50, 2.24, 2.96, 3.68, 4.44, 5.16, 5.90, 6.62, 7.4,
            8.14, 8.86,
        ],
        "downbeats": [0, 2.96, 5.90, 8.86],
    }
    return a, b, fa, fb, sa, sb


class GridTest(unittest.TestCase):
    def test_r1_quiet_a_aligns_b_downbeat_and_preserves_intro(self):
        b_vocals = np.zeros((10000, 2))
        b_vocals[100] = 1.0
        a, b, fa, fb, sa, sb = fixture(b_vocals=b_vocals)
        a0, b0 = a.copy(), b.copy()
        sa0, sb0 = copy.deepcopy(sa), copy.deepcopy(sb)
        mix, exit_frame, anchor_frame = grid(a, b, fa, fb, sa, sb, RATE)
        self.assertEqual((exit_frame, anchor_frame, len(mix)), (10000, 1200, 18800))
        np.testing.assert_array_equal(mix[:8800], a[:8800])
        np.testing.assert_array_equal(mix[10000:], b[1200:])
        self.assertGreater(mix[8900, 0], mix[8899, 0] + 0.5)
        self.assertGreater(mix[8900, 0], 0.9)
        np.testing.assert_array_equal(a, a0)
        np.testing.assert_array_equal(b, b0)
        for k in STEMS:
            np.testing.assert_array_equal(sa[k], sa0[k])
            np.testing.assert_array_equal(sb[k], sb0[k])

    def test_r2_quieter_vocal_boundary_wins(self):
        a_vocals = np.zeros((11000, 2))
        a_vocals[9800:10200] = 1.0
        a, b, fa, fb, sa, sb = fixture(a_vocals=a_vocals)
        mix, exit_frame, anchor_frame = grid(a, b, fa, fb, sa, sb, RATE)
        self.assertEqual((exit_frame, anchor_frame, len(mix)), (8000, 1200, 16800))
        np.testing.assert_array_equal(mix[8000:], b[1200:])

    def test_r2_start_vocal_penalty_wins(self):
        a_vocals = np.zeros((11000, 2))
        a_vocals[8600:9000] = 1.0
        a, b, fa, fb, sa, sb = fixture(a_vocals=a_vocals)
        mix, exit_frame, anchor_frame = grid(a, b, fa, fb, sa, sb, RATE)
        self.assertEqual((exit_frame, anchor_frame, len(mix)), (8000, 1200, 16800))
        np.testing.assert_array_equal(mix[8000:], b[1200:])

    def test_forward_live_fixture(self):
        a, b, fa, fb, sa, sb = live_fixture()
        mix, exit_frame, anchor_frame = grid(a, b, fa, fb, sa, sb, RATE)
        self.assertEqual(
            (exit_frame, anchor_frame, len(mix)), (24680, 2960, 49720)
        )
        np.testing.assert_array_equal(mix[:21720], a[:21720])
        np.testing.assert_array_equal(mix[24680:], b[2960:])
        self.assertGreater(mix[21820, 0], mix[21819, 0] + 0.5)
        self.assertGreater(mix[21820, 0], 0.9)

    def test_forward_requires_phase_marker(self):
        a, b, fa, fb, sa, sb = live_fixture(with_phase=False)
        self.assertIsNone(grid(a, b, fa, fb, sa, sb, RATE))

    def test_r3_malformed_b_bars_missing_beat(self):
        a, b, fa, fb, sa, sb = fixture()
        fb["downbeats"] = [1, 3, 5]
        fb["beats"] = [1, 1.5, 2, 2.5, 3, 3.5, 4, 5]
        self.assertIsNone(grid(a, b, fa, fb, sa, sb, RATE))

    def test_r3_malformed_b_bars_irregular_intervals(self):
        a, b, fa, fb, sa, sb = fixture()
        fb["downbeats"] = [1, 3, 5]
        fb["beats"] = [1, 1.2, 1.4, 1.6, 3, 3.5, 4, 4.5, 5]
        self.assertIsNone(grid(a, b, fa, fb, sa, sb, RATE))

    def test_r3_missing_beats(self):
        a, b, fa, fb, sa, sb = fixture()
        self.assertIsNone(grid(a, b, {"beats": [], "downbeats": []}, fb, sa, sb, RATE))
        self.assertIsNone(grid(a, b, fa, {"beats": [], "downbeats": []}, sa, sb, RATE))

    def test_r3_incompatible_tempo(self):
        a, b, fa, fb, sa, sb = fixture(b_step=0.75, b_downbeats=[1.5, 4.5, 7.5])
        self.assertIsNone(grid(a, b, fa, fb, sa, sb, RATE))

    def test_r3_broken_first_bars(self):
        a, b, fa, fb, sa, sb = fixture(b_downbeats=[1.2, 3.0, 5.5, 7.5, 9.5])
        self.assertIsNone(grid(a, b, fa, fb, sa, sb, RATE))

    def test_r3_out_of_window_evidence(self):
        a, _b, fa, _fb, sa, _sb = fixture()
        b, sb = make(2000, 0.0, 0.05, 0.10, 0.02)
        fb_bad = {
            "beats": [i * 0.5 for i in range(11)],
            "downbeats": [1.2, 3.2, 5.2],
        }
        self.assertIsNone(grid(a, b, fa, fb_bad, sa, sb, RATE))

    def test_r3_out_of_bounds(self):
        a, b, fa, fb, sa, sb = fixture()
        fa_bad = {"beats": fa["beats"], "downbeats": [2, 4, 6, 12.0]}
        self.assertIsNone(grid(a, b, fa_bad, fb, sa, sb, RATE))


if __name__ == "__main__":
    unittest.main()
