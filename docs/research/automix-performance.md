# Twelve manual DJ transitions

What can two decks do that a crossfade cannot? They can play a phrase
that belongs to neither recording, or set up an expectation and break it.
The [offline score](../../lab/automix/score.py) tests both ideas. There is
no track selection or cue detection in this experiment.

## What the controls do

- [Traktor Pro 4 manual](https://docs.native-instruments.com/pdf-guides/traktor/Traktor-Pro-4-Manual-English-170724.pdf):
  *Working with Stems* describes putting one track's vocal over another's
  beat. *Using Flux Mode and Reverse Mode* separates the audible playhead
  from the position the track would have reached normally. *Moving Loop In
  Points and Loop Out Points* suggests shortening a loop to build a drum
  roll. *Turntable FX* describes braking and rocking a record.
- [VirtualDJ pads](https://virtualdj.com/manuals/virtualdj/interface/decks/decksadvanced/pads.html):
  a held hot cue can play a short preview. Slicer divides the track into
  beat-sized steps; Loop Roll returns to the underlying timeline on release.
- [Native Instruments on cue points](https://www.native-instruments.com/blogs/blog/cue-points-djing):
  DJs can drum a sample with a cue button, mark the boundaries of drops and
  switch quickly between two tracks during a routine.
- [DJM-A9 manual](https://downloads.support.alphatheta.com/manuals/dj-mixers/DJM-A9/DJM-A9_DRI1785B_manual.pdf),
  *Beat FX types and settings*: Echo repeats a sound in time with the beat
  and lowers the level of successive repeats.

## Arrangements to try

These are our own arrangements of those controls, not vendor presets.
Zero is the cut. Minus beats are in A and positive beats in B. A bar here
means four beats. The names are arguments to [perform.py](../../lab/automix/README.md#manual-dj-routines).

| Routine | What to listen for | Source material to cue |
| --- | --- | --- |
| `mashup` | A keeps singing over B's backing for eight beats. B takes over without restarting. | A phrase that ends two bars **after** zero; compatible harmony. |
| `scratch` | A long forward/back stroke and two short ones play B's vowel over A's last two beats. | A clear vowel right at B's cue. |
| `fake_drop` | Remove A's low end, land on B's voice alone, then let the band hit one bar late. | An exposed line in B and a strong hit four beats later. |
| `juggle` | Cut back to A's last bar for two beats, then one, then half a beat. B keeps moving underneath. | A short, distinctive attack at the top of A's last bar. |
| `relay` | A's last two beats of voice ask the same question twice; B answers differently each time. | Two-beat phrases. Check the words at each switch. |
| `brake` | A record winds down to a stop over two beats. B starts at normal speed. | A sustained sound; use A's tempo. No need for the tempos to match. |
| `tease` | Flash B's first two beats of voice at −6, one beat at −3, then reveal the full hook. | A gap in A's vocal and a recognizable entrance in B. |
| `dub` | The last beat of A's voice bounces across the stereo field five times, three quarters of a beat apart. B rises underneath it. | A strong final syllable; headphones help. |
| `roll` | Turn beat two of A's last bar into a 1, 2, 4, 8 hit build while pulling down the backing. | A clean backbeat in A; use A's tempo. |
| `slip` | Reverse the first half of A's final bar, return on time and swell into B with a reversed beat of its backing. | A textured bar and a sharp attack in B. |
| `break` | Cut B's drum hits into eight half-beat slices and play a new pattern under A's final bar. | A sparse breakdown and a varied drum kit in B. |
| `pivot` | Repeat B's opening drum beat six times while fading A's drums over four slower beats. | B close to 1.5 times A's tempo. Enter B's BPM. |

## What the audition proves

The lab rendered all twelve on hand-picked windows. The vocal material
came from continuous passages inside earlier local demos, not standalone
masters. No window intentionally spans a previous edit. Additional backing
material came from two independent CC0 recordings. We matched source levels
before rendering and faded the outside edges for the listening copies.
The CLI leaves relative levels alone.

For a new pair, listen to each dry window first. Compare the result against
A up to the exit joined to B from the cue, at the same gain. Check that the
surprise comes from the edit rather than a pre-existing drop. Check one
bar after the effect too: a clipped lyric or a lost downbeat can spoil the
payoff. The tests use isolated impulses and ramps to check the timing and
routing separately from this listening judgment.

This is not a success rate on arbitrary queues. The score will happily
scratch silence, leave a hole in a fake drop with no vocal, or put two
incompatible keys together. Choosing pairs, checking stem quality and
placing the cues are still manual.
