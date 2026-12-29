import numpy as np

if __package__:
    from .compare import SR
    from .decks import _fade
else:
    from compare import SR
    from decks import _fade


ROUTINES = ("mashup", "tease", "fake_drop", "relay", "juggle", "roll",
            "slip", "brake", "scratch", "dub", "break", "pivot")


def validate(name, bpm):
    if name not in ROUTINES or not 60 <= bpm <= 200:
        raise ValueError("Check routine and tempo (60–200 BPM)")


def render(name, a, b, exit_s, cue_s, bpm):
    validate(name, bpm)
    if not (0 <= exit_s <= len(a["mix"]) / SR and 0 <= cue_s <= len(b["mix"]) / SR):
        raise ValueError("Cues outside the windows")
    cut, cue = round(exit_s * SR), round(cue_s * SR)
    beat = round(60 * SR / bpm)
    bar = 4 * beat
    span = round(8 * 60 * SR / bpm)
    if cut < span or cue + span > len(b["mix"]):
        raise ValueError("Need eight beats before exit and after cue")

    mix = np.vstack((a["mix"][:cut], b["mix"][cue:]))
    left = mix[cut - span:cut]
    right = mix[cut:cut + span]
    voice = b["vocals"][cue:cue + span]
    bed = right - voice
    edge = round(.005 * SR)
    up = _fade(edge, 0, edge - 1)

    def scan(x, positions):
        frames = np.arange(len(x))
        return np.column_stack([np.interp(positions, frames, ch) for ch in x.T])

    def edges(x):
        y = x.copy()
        y[:edge] *= up
        y[-edge:] *= 1 - up
        return y

    if name == "mashup":
        lead = a["vocals"][cut:cut + span]
        if len(lead) < span:
            raise ValueError("Need eight beats of A after exit")
        left[-edge:] += up * (a["vocals"][cut - edge:cut] - left[-edge:])
        right += (lead - voice) * (1 - _fade(len(right), span - beat // 4, span - 1))
        right[:edge] -= bed[:edge] * (1 - up)
        return mix
    elif name == "tease":
        outgoing = a["vocals"][cut - span:cut]
        for start, n in ((2 * beat, 2 * beat), (5 * beat, beat)):
            slot = slice(start, start + n)
            left[slot] += edges(voice[:n] - outgoing[slot])
    elif name == "fake_drop":
        left[-bar:] -= a["bass"][cut - bar:cut] * _fade(bar, 0, 2 * beat)
        left[-beat:] *= 1 - _fade(beat, beat // 2, beat - 1)
        right[:bar] -= bed[:bar] * (1 - _fade(bar, bar - edge, bar - 1))
    elif name == "relay":
        call = a["vocals"][cut - 2 * beat:cut]
        for start in (0, bar):
            slot = slice(start, start + 2 * beat)
            right[slot] += edges(call - voice[slot])
    elif name == "juggle":
        for start, n in ((2 * beat, 2 * beat), (5 * beat, beat),
                         (6 * beat + beat // 2, beat // 2)):
            slot = slice(start, start + n)
            right[slot] += edges(left[-bar:-bar + n] - right[slot])
    elif name == "roll":
        hit = a["drums"][cut - 3 * beat:cut - 2 * beat]
        backing = left[-bar:] - a["drums"][cut - bar:cut]
        build = backing * (1 - .8 * _fade(bar, 0, bar - 1))
        for i in range(4):
            marks = np.linspace(i * beat, (i + 1) * beat, 2**i + 1, dtype=int)
            for start, end in zip(marks, marks[1:]):
                build[start:end] += edges(hit[:end - start])
        left[-bar:] += edges(build - left[-bar:])
    elif name == "slip":
        part = left[-bar:-2 * beat]
        part += edges(part[::-1] - part)
        left[-beat:] += .65 * edges(bed[:beat][::-1])
    elif name == "brake":
        part = left[-2 * beat:]
        t = np.arange(len(part))
        part[:] = scan(part, t - t * t / (2 * len(part)))
        part *= 1 - _fade(len(part), beat, len(part) - 1)
    elif name == "scratch":
        part = left[-2 * beat:]
        strokes = []
        for n in (beat, beat // 2, beat - beat // 2):
            pos = .15 * n * (1 - np.cos(2 * np.pi * np.arange(n) / n))
            strokes.append(scan(voice[:beat], pos))
        part += edges(np.vstack(strokes) - a["vocals"][cut - 2 * beat:cut])
    elif name == "dub":
        throw = edges(a["vocals"][cut - beat:cut])
        release = _fade(bar, 0, bar - 1)
        right[:bar] = bed[:bar] * (.5 + .5 * release) + voice[:bar] * release**3
        for i in range(5):
            start = i * 3 * beat // 4
            pan = [.4, 1] if i % 2 else [1, .4]
            right[start:start + beat] += throw * pan * .72**i
    elif name == "break":
        kit = b["drums"][cue:cue + bar]
        fill = np.zeros_like(kit)
        for i, index in enumerate((0, 1, 2, 2, 1, 0, 3, 1)):
            slot = slice(i * beat // 2, (i + 1) * beat // 2)
            start = index * beat
            fill[slot] = edges(kit[start:start + len(fill[slot])])
        left[-bar:] += edges(fill - a["drums"][cut - bar:cut])
    elif name == "pivot":
        n = 6 * beat
        pulse = edges(b["drums"][cue:cue + beat])
        change = _fade(n, 0, n - 1)
        left[-n:] -= change * a["drums"][cut - n:cut]
        left[-n:] += (.35 + .65 * change) * np.tile(pulse, (6, 1))

    left[-edge:] *= 1 - up
    right[:edge] *= up
    return mix
