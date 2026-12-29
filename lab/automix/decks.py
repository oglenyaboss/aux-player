import numpy as np

if __package__:
    from .grid import STEMS, _period, _series
else:
    from grid import STEMS, _period, _series


MAX_DRIFT_S = .045
MAX_LEVEL_RATIO = 2.2


def _rms(x):
    return np.sqrt(np.mean(x * x)) if x.size else 0.0


def _phrases(audio, feat, stems, rate, incoming):
    duration = len(audio) / rate
    beats = _series(feat, "beats", duration)
    bars = _series(feat, "downbeats", duration)
    if beats is None or bars is None:
        return
    for left, middle, right in zip(bars, bars[1:], bars[2:]):
        if (incoming and left > 6) or (not incoming and duration - right > 12):
            continue
        period = _period(beats, left, middle, right)
        if period is None or not .26 <= period <= 1:
            continue
        i = np.argmin(abs(beats - left))
        marks = beats[i:i + 9].copy()
        marks[::4] = left, middle, right
        frames = np.rint(marks * rate).astype(int)
        lo, mid, hi = frames[::4]
        bar = slice(lo, mid) if incoming else slice(mid, hi)
        level = _rms(audio[bar])
        drums = stems["drums"]
        if level < .025 or _rms(drums[bar]) < max(.005, .1 * level):
            continue
        if incoming:
            if _rms(audio[mid:hi]) < .55 * level:
                continue
            if _rms(drums[lo:lo + int(.15 * rate)]) < .12 * level:
                continue
            if _rms(stems["vocals"][:lo]) > .3 * level:
                continue
            if _rms(stems["vocals"][lo:lo + int(.15 * rate)]) > .45 * level:
                continue
        elif _rms(audio[frames[-2]:hi]) < .45 * level:
            continue
        yield frames, level


def _fade(length, start, end):
    x = np.clip((np.arange(length) - start) / (end - start), 0, 1)
    return (.5 - .5 * np.cos(x * np.pi))[:, None]


def _cut(a, b, exit_frame, cue, rate):
    n = round(.009 * rate)
    start = exit_frame - n
    fade = _fade(n, 0, n - 1)
    bridge = a[start:exit_frame] * (1 - fade)
    if cue >= n:
        return start, bridge + b[cue - n:cue] * fade, cue
    return start, np.vstack((bridge, b[cue:cue + n] * fade)), cue + n


def _blend(a, b, sa, sb, start, mb, rate, beats, handoff):
    cue, end = mb[0], mb[beats]
    n = end - cue
    left, right = slice(start, start + n), slice(cue, end)
    if beats == 8:
        mid = mb[4] - cue
        swap = _fade(n, mid - .03 * rate, mid + .03 * rate)
        backing = np.linspace(0, 1, n)[:, None]
        part = "bass"
    else:
        swap = _fade(n, 0, .018 * rate)
        backing = _fade(n, mb[3] - cue, n - 1)
        part = "drums"
    ax, bx = sa[part][left], sb[part][right]
    av, bv = sa["vocals"][left], sb["vocals"][right]
    out = (a[left] - ax - av) * np.cos(backing * np.pi / 2)
    out += (b[right] - bx - bv) * np.sin(backing * np.pi / 2)
    out += ax * (1 - swap) + bx * swap
    change = mb[handoff] - cue
    if handoff == 0:
        change = round(.01 * rate)
    out += av * (1 - _fade(n, max(0, change - .1 * rate), change))
    out += bv * _fade(n, change, change + .04 * rate)
    return start, out, end


def _has_gap(bridge, level, rate):
    width = round(.2 * rate)
    if len(bridge) < width:
        return False
    energy = np.cumsum(np.r_[0., np.mean(bridge * bridge, axis=1)])
    return np.min(energy[width:] - energy[:-width]) < width * (.1 * level) ** 2


def deck_choices(a, b, fa, fb, sa, sb, rate):
    if not np.isfinite(rate) or rate < 1000:
        return {}
    for audio, stems in ((a, sa), (b, sb)):
        if audio.ndim != 2 or audio.shape[1] != 2 or not np.isfinite(audio).all():
            return {}
        if any(k not in stems or stems[k].shape != audio.shape or
               not np.isfinite(stems[k]).all() for k in STEMS):
            return {}
    heads = list(_phrases(b, fb, sb, rate, True))
    options = []
    guard = round(.14 * rate)
    phrase = round(.5 * rate)
    for ma, la in _phrases(a, fa, sa, rate, False):
        for mb, lb in heads:
            if max(la, lb) > MAX_LEVEL_RATIO * min(la, lb):
                continue
            tempo = abs((ma[8] - ma[0]) / (mb[8] - mb[0]) - 1)
            if tempo > .08:
                continue
            for name, count, switch in (("slam_cut", 0, 0), ("drum_swap", 4, 3), ("bass_swap", 8, 4)):
                marks = ma[8 - count:]
                start = marks[0]
                drift = max(abs((marks - start) - (mb[:count + 1] - mb[0])))
                if drift > MAX_DRIFT_S * rate or start + mb[count] - mb[0] > len(a):
                    continue
                if count == 8 and (_rms(a[start:ma[4]]) < .55 * la or
                                   _rms(sa["bass"][start:ma[4]]) < .12 * la or
                                   _rms(sb["bass"][mb[4]:mb[8]]) < .12 * lb):
                    continue
                if count and _rms(sa["vocals"][start:marks[-1]]) < .06 * la:
                    switch = 0
                cut = start + mb[switch] - mb[0]
                voice = _rms(sa["vocals"][max(0, cut - guard):cut + guard]) / la
                recent = _rms(sa["vocals"][max(0, cut - phrase):cut]) / la
                missed = _rms(sb["vocals"][mb[0]:mb[switch]]) / lb
                if voice > .28 or recent > .25 or missed > .2:
                    continue
                score = voice + missed + (len(a) - ma[8] + mb[0]) / (20 * rate) + drift / rate
                options.append((score, name, start, mb, count, switch, min(la, lb)))
    results = {}
    for _, name, start, mb, count, switch, level in sorted(options, key=lambda x: x[0]):
        if name in results:
            continue
        if name == "slam_cut":
            result = _cut(a, b, start, mb[0], rate)
        else:
            result = _blend(a, b, sa, sb, start, mb, rate, count, switch)
        bridge = result[1]
        if np.max(abs(bridge)) > 1.6 or _rms(bridge) < .45 * level or _has_gap(bridge, level, rate):
            continue
        results[name] = result
    return results
