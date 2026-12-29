import unittest

import numpy as np

try:
    from decks import deck_choices
except ImportError:
    from lab.automix.decks import deck_choices


RATE = 1000


def window(drums, bass, step=0.5):
    beats = np.arange(0, 12, step)
    grid = {"beats": beats, "downbeats": beats[::4]}
    stems = {name: np.zeros((12000, 2)) for name in ("drums", "bass", "vocals", "other")}
    stems["drums"][:, 0] = drums
    stems["bass"][:, 1] = bass
    return grid, stems


class DeckTest(unittest.TestCase):
    def setUp(self):
        self.fa, self.sa = window(.2, .1)
        self.fb, self.sb = window(.15, -.1)

    def choices(self):
        return deck_choices(sum(self.sa.values()), sum(self.sb.values()),
                            self.fa, self.fb, self.sa, self.sb, RATE)

    def test_downbeat_handoffs(self):
        choices = self.choices()
        self.assertEqual(set(choices), {"drum_swap", "bass_swap", "slam_cut"})
        for start, bridge, resume in choices.values():
            self.assertEqual(bridge.shape[1], 2)
            np.testing.assert_allclose(bridge[0], [.2, .1], atol=1e-12)
            np.testing.assert_allclose(bridge[-1], [.15, -.1], atol=1e-12)
            self.assertEqual(start + len(bridge), 10000 if resume > 20 else 10000 + resume)
        start, cut, resume = choices["slam_cut"]
        self.assertLessEqual(len(cut), 20)
        self.assertGreater(resume, 0)
        self.assertLess(start, 10000)
        self.assertLess(np.abs(np.diff(cut, axis=0)).max(), .09)
        start, drums, resume = choices["drum_swap"]
        self.assertEqual((start, len(drums), resume), (8000, 2000, 2000))
        np.testing.assert_allclose(drums[500], [.15, .1])
        start, bass, resume = choices["bass_swap"]
        self.assertEqual((start, len(bass), resume), (6000, 4000, 4000))
        np.testing.assert_allclose(bass[[1800, 2200], 1], [.1, -.1])
        self.assertLessEqual(abs(bass[:, 1]).max(), .100001)

    def test_rejects_bad_grid_and_accumulated_drift(self):
        for step in (.38, .65):
            self.fb, self.sb = window(.15, -.1, step)
            self.assertEqual(self.choices(), {})
        self.fb, self.sb = window(.15, -.1, .51)
        self.assertNotIn("bass_swap", self.choices())
        self.fb["downbeats"] = []
        self.assertEqual(self.choices(), {})

    def test_refuses_silence_weak_attacks_and_cut_vocals(self):
        for stems in (self.sa, self.sb):
            stems["vocals"][:] = .15
            self.assertEqual(self.choices(), {})
            stems["vocals"][:] = 0
            orig = stems["drums"].copy()
            stems["drums"][:] = 0
            self.assertEqual(self.choices(), {})
            stems["drums"][:] = orig
        self.sb["bass"][:] = 0
        self.assertEqual(set(self.choices()), {"drum_swap", "slam_cut"})
        for i in range(0, 12000, 2000):
            self.sb["drums"][i:i + 200] = 0
        self.assertEqual(self.choices(), {})

    def test_skips_no_sung_intro(self):
        self.fb["downbeats"] = self.fb["downbeats"][1:]
        self.assertEqual(self.choices()["drum_swap"][2], 4000)
        self.sb["vocals"][400:1600] = .2
        self.assertEqual(self.choices(), {})

    def test_does_not_silence_a_new_lead_over_an_instrumental(self):
        instrumental = self.choices()
        self.sb["vocals"][100:1900, 0] = .12
        results = self.choices()
        for name in ("bass_swap", "drum_swap"):
            self.assertEqual(results[name][2], 4000 if name == "bass_swap" else 2000)
            self.assertAlmostEqual(results[name][1][500, 0] - instrumental[name][1][500, 0], .12)

    def test_rejects_an_empty_first_bar_or_collapsing_next_bar(self):
        self.fa["downbeats"] = np.array([6, 8, 10])
        self.fb["downbeats"] = np.array([0, 2, 4])
        for stem in self.sa.values():
            stem[:8000] *= .14
        self.assertNotIn("bass_swap", self.choices())
        for stem in self.sb.values():
            stem[2000:] *= .1
        self.assertEqual(self.choices(), {})

    def test_rejects_a_hole_inside_an_otherwise_loud_swap(self):
        self.fa["downbeats"] = np.array([6, 8, 10])
        self.fb["downbeats"] = np.array([0, 2, 4])
        self.sa["bass"][8500:8900] = 0
        self.sb["drums"][500:900] = 0
        results = self.choices()
        self.assertIn("slam_cut", results)
        self.assertNotIn("drum_swap", results)

    def test_prefers_the_last_instrumental_bar_to_a_pause_between_words(self):
        self.sa["vocals"][8200:9840] = .08
        start, cut, resume = self.choices()["slam_cut"]
        self.assertEqual(start + len(cut) - resume, 8000)

    def test_incoming_pickup_survives_the_crossfade(self):
        self.fb["beats"] += .012
        self.fb["downbeats"] = self.fb["beats"][::4]
        self.sb["drums"][11, 0] = .42
        start, cut, resume = self.choices()["slam_cut"]
        self.assertEqual((start + len(cut), resume), (10000, 12))
        self.assertAlmostEqual(cut[-1, 0], .42)

    def test_short_pickup_does_not_shift_the_downbeat(self):
        self.fb["beats"] += .004
        self.fb["downbeats"] = self.fb["beats"][::4]
        start, cut, resume = self.choices()["slam_cut"]
        self.assertEqual(start + len(cut) - (resume - 4), 10000)
        self.assertTrue(np.isfinite(cut).all())

    def test_invalid_audio(self):
        a, b = sum(self.sa.values()), sum(self.sb.values())
        for bad in (np.zeros((1, 2)), np.full_like(a, np.nan)):
            self.sa["bass"] = bad
            self.assertEqual(deck_choices(a, b, self.fa, self.fb, self.sa, self.sb, RATE), {})
