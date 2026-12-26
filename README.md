# AUX

A terminal music player for Apple Music: describe a vibe, an AI agent picks the tracks.

![AUX in a terminal, cutting between album scenes](assets/demo.gif)

[Watch the full demo with sound](assets/demo.mp4), 1:14 at 1080p60. `lab/promo` renders it frame by frame from the real stage. The agent's answers are scripted and its wait is cut short.

You type what you want to hear ("late-night coding, like Westside Gunn but calmer"). The agent may ask one quick question with real tracks to choose from, then plays portions of five tracks, keeps the next portion ready while the current one plays, and learns from what you skip, finish, and rate. It remembers your stable preferences between sessions.

Thirteen albums have their own animated scene, among them *Yeezus*, *UTOPIA*, *Currents* and *WILD EA$T*. Everything else plays on the usual stage. The **Easter eggs** switch in settings turns the scenes off.

## Requirements

- Linux (amd64 or arm64). macOS and Windows builds are not published yet.
- An Apple Music subscription.
- GStreamer 1.0 with an AAC decoder: `gstreamer`, `gst-plugins-base`, `gst-plugins-good` and `gst-libav` from your package manager.
- An OpenAI-compatible LLM endpoint with tool calling, and its API key.

No Apple Developer account is needed: AUX uses the public developer token of the Apple Music web player. The Widevine CDM that decrypts playback is downloaded on first run into `~/.cache/aux/cdm`.

## Install

From a release:

```sh
curl --proto '=https' --tlsv1.2 -sSf \
  https://raw.githubusercontent.com/oglenyaboss/aux-player/main/scripts/install.sh | sh
```

The script installs `aux` into `~/.local/bin` (override with `AUX_INSTALL_DIR`), verifies the release checksum and adds a desktop entry and icon. Read it before running.

From source, with Go 1.26+ and the GStreamer development packages:

```sh
git clone https://github.com/oglenyaboss/aux-player
cd aux-player
make build      # produces ./aux
make install    # builds and copies aux to ~/.local/bin (PREFIX=/usr/local to change)
```

`make build` embeds Last.fm API keys when `LASTFM_API_KEY` and `LASTFM_API_SECRET` are set in the environment or a local `.env`.

## First run

Run `aux`. The onboarding walks through four screens:

1. **Language**: English or Russian. `←`/`→` to choose, `enter` to continue.
2. **Apple Music**: `enter` opens a browser to sign in with your Apple ID; the screen waits for the sign-in to finish.
3. **Agent**: enter the API address and key of your LLM provider, pick a model that supports tools, then the reasoning effort. The screen checks the provider and fetches its model list.
4. **Last.fm**: optional scrobbling. `enter` connects with API credentials from `last.fm/api/account/create`; `tab` skips the step.

`ctrl+s` reopens these screens as settings. Settings also hold the **Easter eggs** switch (saved as `vibe_eggs` in the config).

## Keys

One set of keys works on every screen, on English and Russian keyboard layouts alike: a letter acts as the Latin letter on the same physical key (`т` is `n`, `.` is `/`, `,` is `?`), except in a text field, where letters stay text. `ctrl+k` (and `?` in the player) lists the keys that work on the screen you are on; `esc` removes one layer at a time.

| Key | Action |
|-----|--------|
| `space` | Play / pause (on every screen that is not taking text) |
| `n` | Next track |
| `p` | Previous track |
| `←` / `→` | Seek backward / forward 10 s |
| `/` | Talk to the agent |
| `m` | Music |
| `t` | Lyrics |
| `+` | More like this |
| `-` | Less like this |
| `w` | Save the whole queue as a playlist, in order. Pressing it again adds only tracks appended at the end; after a middle edit it saves a new playlist |
| `↑` / `↓` (or `k` / `j`) | Move the queue cursor over the waiting tracks |
| `enter` | Play the track under the queue cursor |
| `d` | Remove the track under the queue cursor |
| `esc` | Drop the queue cursor |
| `l` | Add the playing track (or the one under the cursor) to the Apple Music library |
| `f` | Add the playing track (or the one under the cursor) to Favorites |
| `s`, `ctrl+s` | Settings |
| `r` | New stream: gather another stream beside this one; it replaces the queue when its first portion is ready |
| `?`, `ctrl+k` | List of keys that work here |
| `esc` | Step back / close one layer |
| `tab` | Music on the intro; switch music/agent in the palette; skip the Last.fm step during onboarding |
| `q` twice, `ctrl+c` | Quit |

In the music palette:

| Key | Action |
|-----|--------|
| `ctrl+l` | Add the selected track to the library |
| `ctrl+f` | Add the selected track to Favorites |
| `ctrl+e` | Queue the selected track last |
| `ctrl+n` | Play the selected track (or a whole album/playlist) next |
| `ctrl+k` | Actions for the selected row (play, queue, save, agent continues, sort, refresh, settings) |

When the agent asks a question with track cards:

| Key | Action |
|-----|--------|
| `←` `→` `↑` `↓` or `k` `j` | Move between options |
| `1`–`9` | Pick an option by number |
| `enter` | Choose |
| `a` | Take all options |
| `/` | Answer in your own words |
| `esc` | None of these |

## Command line

| Command / flag | What it does |
|----------------|--------------|
| `aux auth login`, `logout`, `status` | Manage the Apple Music session |
| `aux auth lastfm` | Manage Last.fm scrobbling |
| `aux update` | Check for a newer release and install it now |
| `aux version` | Print the version |
| `--demo` | Built-in fake tracks, no account or internet needed |
| `--local`, `--music-dir` | Play local music files instead of Apple Music |
| `--no-update` | Skip the update check |
| `--no-discord` | Disable Discord Rich Presence |
| `--debug` | Debug logging |
| `--config` | Use another config file |

Release builds check GitHub for a newer release once a day and update themselves; `--no-update` turns this off, `aux update` checks right away. Builds from source report version `dev` and are never replaced.

## Data

- `~/.config/aux/config.json`: settings and tokens, written with `0600` permissions.
- `~/.config/aux/vibe-signals.jsonl`: your reactions (skips, finishes, ratings) that the agent learns from.
- `~/.config/aux/vibe-memory.md`: what the agent remembers about your taste.
- `~/.cache/aux/`: the developer token, agent session logs under `vibe/runs`, and the Widevine CDM under `cdm`.
- `~/.cache/aux/library/`: your library, Favorites, albums and playlists, checked against Apple Music in the background.
- `~/.cache/aux/art/`: cover art, up to 256 MB.
- `~/.cache/aux/audio/`: encrypted audio segments for replays, up to 2 GB; the license is still requested on every play. Set `"audio_cache_mb"` in `config.json` to change the cap, or to `-1` to turn the cache off.
- Set `"vibe_context_limit"` in `config.json` to change how many tokens the picker's conversation may grow to before it compacts older turns (default 200000).

## Credits

AUX is based on [vibez](https://github.com/simonepelosi/vibez) by Simone Pelosi, released under the MIT license. See `LICENSE` and `NOTICE`.

Some Easter egg scenes quote album artwork: *Blonde* by Frank Ocean, *My Beautiful Dark Twisted Fantasy* by Kanye West (paintings by George Condo), *The Dark Side of the Moon* by Pink Floyd (design by Hipgnosis), *Unknown Pleasures* by Joy Division (design by Peter Saville) and *IGOR* by Tyler, the Creator. All rights belong to their owners.

The demo video uses iTunes previews and cover art of tracks by SALUKI, Kanye West, Travis Scott, Metro Boomin, Tyler, the Creator and Tame Impala. All rights belong to their owners.

Apple Music is a trademark of Apple Inc. AUX is not affiliated with or endorsed by Apple.
