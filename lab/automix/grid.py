import numpy as np

STEMS = ("vocals", "bass", "drums", "other")
EPS = 1e-6


def _series(feat, key, hi):
    if not isinstance(feat, dict) or key not in feat:
        return None
    try:
        values = np.asarray(feat[key], dtype=np.float64).ravel()
    except (TypeError, ValueError):
        return None
    values = values[np.isfinite(values)]
    values = values[(values >= -EPS) & (values <= hi + EPS)]
    return np.unique(values) if values.size else None


def _period(beats, lo, hi):
    diffs = np.diff(beats)
    keep = (
        (beats[:-1] >= lo - EPS)
        & (beats[1:] <= hi + EPS)
        & (diffs > 0.1)
        & (diffs < 2.0)
    )
    if np.count_nonzero(keep) < 6:
        return None
    return float(np.median(diffs[keep]))


def _measured_period(beats, downbeats, index):
    t = downbeats[index]
    end = int(np.argmin(np.abs(beats - t)))
    if end < 8 or abs(beats[end] - t) > 0.06 + EPS:
        return None
    intervals = np.diff(beats[end - 8:end + 1])
    period = float(np.median(intervals))
    if period <= 0.1 or period >= 2.0:
        return None
    if any(abs(value - period) > 0.10 * period + EPS for value in intervals):
        return None
    bar = 4 * period
    unsplit = index >= 2 and all(
        abs(span - bar) <= 0.08 * bar + EPS
        for span in np.diff(downbeats[index - 2:index + 1])
    )
    split = False
    if index >= 3:
        spans = (
            downbeats[index - 2] - downbeats[index - 3],
            downbeats[index] - downbeats[index - 2],
        )
        halves = np.diff(downbeats[index - 2:index + 1])
        split = all(
            abs(span - bar) <= 0.08 * bar + EPS for span in spans
        ) and all(
            abs(half - 2 * period) <= 0.10 * 2 * period + EPS
            for half in halves
        )
    if split:
        expected = (downbeats[index - 3], downbeats[index - 2])
    elif unsplit:
        expected = (downbeats[index - 2], downbeats[index - 1])
    else:
        return None
    if abs(beats[end - 8] - expected[0]) > 0.06 + EPS:
        return None
    if abs(beats[end - 4] - expected[1]) > 0.06 + EPS:
        return None
    return period


def _mean_square(values):
    return float(np.mean(values * values)) if values.size else 0.0


def grid(a, b, fa, fb, sa, sb, rate):
    try:
        a = np.asarray(a, dtype=np.float64)
        b = np.asarray(b, dtype=np.float64)
        rate = float(rate)
    except (TypeError, ValueError):
        return None
    if (
        rate <= 0
        or a.ndim != 2
        or b.ndim != 2
        or a.shape[1:] != (2,)
        or b.shape[1:] != (2,)
        or not a.shape[0]
        or not b.shape[0]
    ):
        return None
    if not np.isfinite(a).all() or not np.isfinite(b).all():
        return None
    stems = []
    for source, dry in ((sa, a), (sb, b)):
        if not isinstance(source, dict) or any(k not in source for k in STEMS):
            return None
        converted = {k: np.asarray(source[k], dtype=np.float64) for k in STEMS}
        if any(
            v.shape != dry.shape or not np.isfinite(v).all()
            for v in converted.values()
        ):
            return None
        stems.append(converted)
    sa, sb = stems
    dur_a = a.shape[0] / rate
    dur_b = b.shape[0] / rate
    beats_a = _series(fa, "beats", dur_a)
    beats_b = _series(fb, "beats", dur_b)
    down_a = _series(fa, "downbeats", dur_a)
    down_b = _series(fb, "downbeats", dur_b)
    if any(v is None for v in (beats_a, beats_b, down_a, down_b)):
        return None
    exits = []
    for i, t in enumerate(down_a):
        if i < 2:
            continue
        period = _period(beats_a, down_a[i - 2], t)
        if period is None or t < dur_a - 8 * period - EPS:
            continue
        spans = np.diff(down_a[i - 2:i + 1])
        if all(abs(span - 4 * period) <= 0.08 * 4 * period + EPS for span in spans):
            frame = int(round(t * rate))
            if 0 < frame <= a.shape[0]:
                exits.append((frame, period))
    anchors = []
    for j, t in enumerate(down_b):
        if j + 2 >= down_b.size or t < 0.35 - EPS:
            continue
        period = _period(beats_b, t, down_b[j + 2])
        if period is None or t > 8 * period + EPS:
            continue
        spans = np.diff(down_b[j:j + 3])
        if all(abs(span - 4 * period) <= 0.08 * 4 * period + EPS for span in spans):
            frame = int(round(t * rate))
            if 0 < frame < b.shape[0]:
                anchors.append((frame, t, period))
    forward_exits = []
    forward_anchor_frame = None
    if down_b.size >= 3 and down_b[0] <= 0.08 + EPS:
        period_b = _period(beats_b, down_b[0], down_b[2])
        spans_b = np.diff(down_b[:3])
        if period_b is not None and all(
            abs(span - 4 * period_b) <= 0.08 * 4 * period_b + EPS
            for span in spans_b
        ):
            first_frame = int(round(down_b[0] * rate))
            second_frame = int(round(down_b[1] * rate))
            if 0 < second_frame < b.shape[0]:
                forward_anchor_frame = second_frame
                if all(frame != second_frame for frame, _, _ in anchors):
                    anchors.insert(0, (second_frame, float(down_b[1]), period_b))
                for i, t in enumerate(down_a):
                    period_a = _measured_period(beats_a, down_a, i)
                    if period_a is None:
                        continue
                    start = int(round(t * rate)) - first_frame
                    exit_frame = start + second_frame
                    if start < 0 or exit_frame > a.shape[0]:
                        continue
                    if exit_frame / rate < dur_a - 8 * period_a - EPS:
                        continue
                    forward_exits.append((exit_frame, period_a))
    half = int(round(0.25 * rate))
    for anchor_frame, anchor_t, period_b in anchors:
        viable = []
        candidates = exits
        if anchor_frame == forward_anchor_frame:
            candidates = exits + forward_exits
        for exit_frame, period_a in candidates:
            if abs(period_a - period_b) > 0.06 * (period_a + period_b) / 2:
                continue
            if anchor_t * abs(period_a - period_b) / period_b > 0.10 + EPS:
                continue
            start = exit_frame - anchor_frame
            if start < 0:
                continue
            cut_exit = sa["vocals"][max(0, exit_frame - half):exit_frame + half]
            cut_start = sa["vocals"][max(0, start - half):start + half]
            score = _mean_square(cut_exit) + _mean_square(cut_start)
            tail = a[exit_frame:]
            if tail.size:
                two_bars = 8 * period_a * rate
                score += _mean_square(tail) * min(tail.shape[0], two_bars) / two_bars
            viable.append((score, -exit_frame, exit_frame, period_a, start))
        if not viable:
            continue
        _, _, exit_frame, period_a, start = min(viable)
        mix = np.zeros((start + b.shape[0], 2), dtype=np.float64)
        pre = max(0, start - int(round(period_a * rate)))
        mix[:pre] = a[:pre]
        if start > pre:
            x = (np.arange(start - pre) + 0.5) / (start - pre)
            gain = (0.5 + 0.5 * np.cos(np.pi * x))[:, None]
            drums_other = sa["drums"][pre:start] + sa["other"][pre:start]
            vocals_bass = sa["vocals"][pre:start] + sa["bass"][pre:start]
            mix[pre:start] = drums_other + vocals_bass * gain
        n = anchor_frame
        x = (np.arange(n) + 0.5) / n
        gain_a = np.cos(x * np.pi / 2)[:, None]
        gain_b = np.sin(x * np.pi / 2)[:, None]
        fast = np.ones((n, 1))
        ramp = min(n, max(1, int(round(0.02 * rate))))
        ramp_pos = (np.arange(ramp) + 0.5) / ramp
        fast[:ramp, 0] = 0.5 - 0.5 * np.cos(np.pi * ramp_pos)
        mix[start:exit_frame] = (
            (sa["drums"][start:exit_frame] + sa["other"][start:exit_frame]) * gain_a
            + (sb["drums"][:n] + sb["other"][:n]) * gain_b
            + (sb["vocals"][:n] + sb["bass"][:n]) * fast
        )
        mix[exit_frame:] = b[anchor_frame:]
        return mix, int(exit_frame), int(anchor_frame)
    return None
