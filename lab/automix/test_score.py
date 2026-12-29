import unittest

import numpy as np

if __package__:
    from . import score
else:
    import score


RATE = 44100
BEAT = RATE // 2
EXIT = 6 * RATE
CUE = RATE


def deck():
    return {key: np.zeros((12 * RATE, 2), dtype=np.float64)
            for key in ("drums", "bass", "other", "vocals", "mix")}


class Performance(unittest.TestCase):
    def setUp(self):
        self.a, self.b = deck(), deck()

    def play(self, name):
        self.a["mix"] = sum(self.a[k] for k in ("bass", "drums", "vocals", "other"))
        self.b["mix"] = sum(self.b[k] for k in ("bass", "drums", "vocals", "other"))
        return score.render(name, self.a, self.b, 6, 1, 120)

    def test_mashup_continues_a_voice_over_b_without_replaying_either(self):
        self.a["vocals"][EXIT + BEAT] = (.1, .2)
        self.a["bass"][:] = .4
        self.b["drums"][:] = .3
        self.b["vocals"][:] = .6
        mix = self.play("mashup")
        np.testing.assert_allclose(mix[EXIT + BEAT], [.4, .5])
        np.testing.assert_allclose(mix[EXIT + 2 * BEAT], .3)
        np.testing.assert_allclose(mix[EXIT + 8 * BEAT], .9)

    def test_tease_previews_the_cued_hook_then_returns_to_a(self):
        self.a["vocals"][:] = .1
        self.a["bass"][:] = .2
        self.b["vocals"][CUE:CUE + BEAT] = .5
        self.b["bass"][:] = .4
        mix = self.play("tease")
        np.testing.assert_allclose(mix[EXIT - 6 * BEAT + 1000], .7)
        np.testing.assert_allclose(mix[EXIT - BEAT], .3)
        np.testing.assert_allclose(mix[EXIT + 1000], .9)

    def test_fake_drop_strips_the_last_a_bass_then_defers_b_band_one_bar(self):
        self.a["bass"][:] = .4
        self.a["drums"][:] = .1
        self.b["vocals"][:] = .2
        self.b["bass"][:] = .3
        mix = self.play("fake_drop")
        np.testing.assert_allclose(mix[EXIT - BEAT], .1, atol=.001)
        np.testing.assert_allclose(mix[EXIT + BEAT], .2)
        np.testing.assert_allclose(mix[EXIT + 4 * BEAT], .5)

    def test_relay_repeats_a_call_between_two_different_b_answers(self):
        self.a["vocals"][EXIT - 2 * BEAT:EXIT] = .25
        self.b["drums"][:] = .1
        self.b["vocals"][CUE:CUE + 4 * BEAT] = .4
        self.b["vocals"][CUE + 4 * BEAT:] = .2
        y = self.play("relay")
        np.testing.assert_allclose(y[EXIT + BEAT:EXIT + 8 * BEAT:2 * BEAT, 0],
                                   [.35, .5, .35, .3])

    def test_juggle_steals_shorter_slices_without_delaying_b(self):
        self.a["other"][:] = .1
        self.b["other"][:] = .5
        self.b["other"][CUE + 7 * BEAT] = .7
        y = self.play("juggle")
        np.testing.assert_allclose(y[EXIT + np.array([1, 3, 5]) * BEAT + 1000, 0],
                                   [.5, .1, .1])
        np.testing.assert_allclose(y[EXIT + 7 * BEAT], .7)

    def test_roll_doubles_the_backbeat_rate_on_each_beat(self):
        self.a["drums"][EXIT - 3 * BEAT + 500] = .4
        y = self.play("roll")
        hits = (y[EXIT - 4 * BEAT:EXIT, 0] > .01).reshape(4, BEAT)
        np.testing.assert_array_equal(hits.sum(axis=1), [1, 2, 4, 8])

    def test_slip_reverses_two_beats_then_recovers_on_grid(self):
        self.a["other"][EXIT - 4 * BEAT + 1200] = .4
        self.a["other"][EXIT - BEAT] = .2
        y = self.play("slip")
        np.testing.assert_allclose(y[EXIT - 2 * BEAT - 1201], .4)
        np.testing.assert_allclose(y[EXIT - BEAT], .2)
        np.testing.assert_allclose(y[EXIT - 4 * BEAT + 1200], 0)

    def test_brake_scans_three_quarters_of_a_beat_in_the_first_beat(self):
        ramp = np.arange(2 * BEAT) / BEAT
        self.a["other"][EXIT - 2 * BEAT:EXIT, 0] = ramp
        y = self.play("brake")
        self.assertAlmostEqual(y[EXIT - BEAT, 0], .75)
        self.assertLess(y[EXIT - 50, 0], .01)

    def test_scratch_rocks_the_incoming_voice_over_a_drums(self):
        self.b["vocals"][CUE:CUE + BEAT] = np.arange(BEAT)[:, None] / BEAT
        self.a["drums"][:] = .1
        self.a["vocals"][:] = .6
        y = self.play("scratch")
        t = EXIT - 2 * BEAT
        self.assertGreater(y[t + BEAT // 2, 0], .3)
        self.assertAlmostEqual(y[t + 1000, 0], y[t + BEAT - 1000, 0], places=4)
        self.assertLess(y[t + 1000, 0], .15)

    def test_dub_echo_bounces_across_channels_and_decays(self):
        self.a["vocals"][EXIT - BEAT + 1000] = .5
        y = self.play("dub")
        first = y[EXIT + 1000]
        second = y[EXIT + 1000 + 3 * BEAT // 4]
        self.assertGreater(first[0], first[1])
        self.assertGreater(second[1], second[0])
        self.assertGreater(first[0], second[1])
        self.assertGreater(second[1], 0)

    def test_break_reorders_incoming_drums_under_outgoing_music(self):
        for i in range(4):
            self.b["drums"][CUE + i * BEAT + 500] = .1 * (i + 1)
        self.a["other"][:] = .1
        self.a["drums"][:] = .6
        y = self.play("break")
        np.testing.assert_allclose(y[EXIT - 4 * BEAT + 500:EXIT:BEAT, 0],
                                   [.2, .4, .3, .5])

    def test_three_for_two_lays_six_new_hits_over_four_old_beats(self):
        self.b["drums"][CUE + 500] = .5
        for i in range(4):
            self.a["other"][EXIT - 6 * BEAT + i * 3 * BEAT // 2 + 1500] = .1
        y = self.play("pivot")
        pre = y[EXIT - 6 * BEAT:EXIT, 0]
        self.assertEqual(np.count_nonzero(pre > .11), 6)
        np.testing.assert_allclose(pre[1500::3 * BEAT // 2], .1)

    def test_mashup_does_not_gate_the_continuing_lead_at_the_cut(self):
        self.a["vocals"][:] = .15
        y = self.play("mashup")
        np.testing.assert_allclose(y[EXIT - 300:EXIT + 300], .15)

    def test_dub_makes_space_for_the_first_repeat_then_releases_the_band(self):
        self.b["other"][:] = .4
        self.a["vocals"][EXIT - BEAT:EXIT] = .2
        y = self.play("dub")
        self.assertLess(y[EXIT + 1000, 1], .4)
        np.testing.assert_allclose(y[EXIT + 4 * BEAT], .4)

    def test_bad_cues_never_wrap_or_truncate(self):
        for name, end, start, tempo in (("bad", 6, 1, 120), ("dub", 3.99, 1, 120),
                                        ("roll", 6, 8.01, 120), ("brake", 6, -1, 120),
                                        ("slip", 6, 1, np.nan), ("mashup", 9, 0, 120)):
            with self.subTest(name=name), self.assertRaises(ValueError):
                score.render(name, self.a, self.b, end, start, tempo)

    def test_all_routines_keep_dry_context_and_b_position_at_odd_periods(self):
        self.a["mix"][:, 0] = np.arange(len(self.a["mix"])) / RATE
        self.b["mix"][:, 1] = -self.a["mix"][:, 0]
        for name in score.ROUTINES:
            with self.subTest(name=name):
                y = score.render(name, self.a, self.b, 6, 1, 122)
                self.assertEqual(len(y), 17 * RATE)
                np.testing.assert_array_equal(y[:2 * RATE], self.a["mix"][:2 * RATE])
                np.testing.assert_array_equal(y[10 * RATE:], self.b["mix"][5 * RATE:])

    def test_exact_eight_beat_windows_at_128_bpm(self):
        for name, end, start in (("brake", 3.75, 0), ("brake", 4, 8.25),
                                 ("mashup", 8.25, 0)):
            with self.subTest(name=name, end=end):
                y = score.render(name, self.a, self.b, end, start, 128)
                self.assertEqual(len(y), round((12 + end - start) * RATE))
