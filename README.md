# songkey

**Answer one question reliably: "do I already have this song?" — before you
download it.**

songkey is a small self-hosted service that sits in front of your music
downloader. You send it a YouTube link (a song or a whole playlist). It checks
the link against your existing library, refuses duplicates, hands only the new
songs to the downloader, and files the finished downloads into a library
playlist.

It is written in Go, has no external dependencies, and idles at roughly 20 MB
of RAM, so it runs happily on old hardware.

## The idea

I listen to music from my own server, and I add songs to it from my phone: I
find something on YouTube, tap *Share*, and a shortcut sends the link to my
home server. The problem was that after a few hundred songs I no longer knew
what I already had, so the library filled up with duplicates — the same song
from the official video, the lyric video and the topic channel.

songkey is the piece in the middle that remembers. A day of use looks like
this:

1. Share a YouTube link (or a whole playlist) to a phone shortcut.
2. songkey answers in about a second: *queued*, *already have it*, or *already
   on its way*.
3. Only new songs are downloaded. When each one lands in the library, it is
   added to a playlist and a notification arrives on the phone.

The same endpoints answer in JSON (`format=json`), so a player or a dashboard
can submit links and follow their progress too.

## Project status

This is a **personal project** that I use every day on my own home server. I am
publishing it because it may be useful to someone running a similar setup
(MeTube + Navidrome on modest hardware), and as part of my portfolio.

- It is **under active development**. Until version 1.0, configuration and
  replies may change between releases; the changes are listed in each release.
- It is tested against my own setup first. Issues and pull requests are
  welcome, but support is best effort.

## Where it fits

songkey is a gate, not a downloader and not a player. It talks to two things you
probably already run:

- **[MeTube](https://github.com/alexta69/metube)** downloads the audio
  (it wraps `yt-dlp`). songkey just tells it what to fetch.
- **[Navidrome](https://www.navidrome.org/)** is your music library. songkey
  reads it to learn what you already own, and appends new songs to a playlist.

```
 phone shortcut / script / your own front-end
                  |
                  v
              songkey  ---- "already have it?" ---->  rejects duplicates
                  |
                  v  (only new songs)
               MeTube  -->  shared music folder  -->  Navidrome
                  ^                                        |
                  +----- songkey adds them to a playlist --+
```

MeTube and Navidrome are the supported backends today. The code keeps them in
separate packages (`internal/metube`, `internal/navidrome`) so other downloaders
and libraries can be added later.

> **Status:** early (v0.x). It works in daily use against MeTube + Navidrome,
> but the HTTP API is not yet versioned or stable.

## Duplicate detection

Three layers, cheapest first:

| Layer | Compares | Cost | Catches |
|---|---|---|---|
| 1 | YouTube video id | free | the same link shared twice |
| 2 | normalized title + duration | one `yt-dlp` metadata call | the same song under a different title |
| 3 | you | zero | everything else — the answer says what it found and waits |

Layer 2 strips what YouTube titles carry but songs do not: `(Official Video)`,
`[HD]`, `Lyrics`, `Remastered 2023`, `feat. …`, accents and punctuation. It also
trusts an `Artist - Song` split in the title over the channel name, so the
artist's own upload, the `- Topic` auto-channel and a fan re-upload all reduce
to the same key.

Duration is a guard, not a hint: a title match whose runtime differs by more
than four seconds is not treated as the same recording, which keeps live
versions and covers out of the duplicate bucket.

Nothing is silently discarded. A suspected duplicate is reported back with both
titles and the reason, and `&force=1` overrides it.

## Roadmap

- **Stable, versioned HTTP API** (`/v1/...`). JSON replies and job ids already
  exist (`format=json`); the next step is freezing them under a version.
- **Acoustic fingerprinting** (Chromaprint) as a fourth layer, computed *after*
  download. A fingerprint needs the audio, so it cannot replace the
  pre-download layers; it catches what slipped through.
- **Library bootstrap** that fingerprints the songs you already have.
- **More backends:** direct `yt-dlp`, other libraries.
- Artist watchlist that downloads new releases automatically.

## Why it is shaped this way

It was built for a home server with two cores from 2007 and under 2 GB of RAM,
so the design avoids work rather than parallelising it:

- **The free check runs first.** A link is reduced to its YouTube id with a
  regular expression and looked up in memory. A repeated link is rejected in
  microseconds, with no network call and no `yt-dlp` process.
- **`yt-dlp` only runs for genuinely new links**, and only to read metadata. It
  is a standalone binary invoked on demand, so no Python runtime stays resident.
- **The worker does nothing while idle.** It wakes on a timer, sees no pending
  downloads and goes back to sleep without making a request. The only idle
  traffic is one small request to MeTube every five minutes, which can be turned
  off (`METUBE_WATCH_INTERVAL=0`).
- **Library scans are incremental and batched.** One scan covers every pending
  download; a full scan is never requested.
- **No music files are needed.** songkey speaks only HTTP, so by default it cannot
  touch the library even by accident. Tagging albums is the one feature that needs
  the music folder, and it is off until you mount it.

## Quick start

Requirements: Docker, a running MeTube and a running Navidrome, and a Navidrome
user. The Navidrome music folder and MeTube's download folder must be the same
directory, so finished downloads show up in the library.

### Install

Every release publishes `ghcr.io/mrt-coder/songkey` for `linux/amd64` and
`linux/arm64` (a Raspberry Pi works), so nothing is compiled on the server.
Tags: `latest`, `0.3` and `0.3.0`.

Put [`songkey.yml`](songkey.yml) and your `.env` in one folder:

```bash
curl -fsSLO https://raw.githubusercontent.com/MrT-coder/songkey/main/songkey.yml
curl -fsSL -o .env https://raw.githubusercontent.com/MrT-coder/songkey/main/env.example
nano .env          # Navidrome URL/user/password, MeTube URL, API_TOKEN
docker compose -f songkey.yml up -d
docker compose -f songkey.yml logs -f   # the first line names the running version
```

On first run the catalog is empty, so songkey seeds it from the playlist named
in `NAVIDROME_PLAYLIST` — one API call instead of a filesystem scan. The log
reports how many tracks it indexed.

The compose file pins `0.2` rather than `latest`: it follows every `0.2.x` fix,
but a new minor version may change configuration or replies while the project
is below 1.0. Move the tag by hand after reading the release notes.

### Updating

```bash
docker compose -f songkey.yml pull
docker compose -f songkey.yml up -d
```

The catalog lives in `./data`, so it survives the new container.

### Running on OpenMediaVault

The OMV Compose plugin does not detect files copied by hand. Use
*Services → Compose → Files → Import*, and keep the folder name and the `.yml`
name identical (`songkey/songkey.yml`), with the `.env` beside it. Updating is
*Pull* and then *Up* on that stack.

### Building from source

```bash
docker build -t songkey .        # multi-stage; needs no local Go toolchain
```

Or cross-compile just the binary (`.uild.ps1` on Windows runs the tests first):

```bash
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -ldflags="-s -w" -o bin/songkey ./cmd/server
```

Standalone binaries for `amd64` and `arm64` are also attached to every
[release](https://github.com/MrT-coder/songkey/releases).

## Use

```
http://<host>:8090/add?url=<SHARED_URL>&token=<API_TOKEN>
```

Replies are plain text so a phone shortcut can show them directly:

```
QUEUED
Bad Bunny - Tití Me Preguntó (Video Oficial)
Job 3fa91c

You will get a notification with the result.
```

A playlist link is acknowledged the same way, naming the playlist:

```
PLAYLIST RECEIVED
Un Verano Sin Ti
Checking it against your library.
```

The name comes from YouTube's oEmbed endpoint, which answers in well under a
second and is cut off after four; if it is slow or unavailable the reply simply
omits the name. The request is acknowledged immediately and the slow work (reading metadata,
duplicate check, handing off to MeTube) continues in the background, so the
shortcut never times out. Every request ends in exactly one outcome, always with
a reason, delivered as a notification and visible in `/status`:

| State | Meaning |
|---|---|
| `received` | accepted, resolving metadata |
| `queued` | MeTube accepted it and is downloading |
| `downloaded` | MeTube finished; waiting for Navidrome to index the file |
| `retrying` | something broke; the reason says what, and it will be tried again |
| `filed` | in the playlist |
| `duplicate` | skipped on purpose; the reason names the existing track |
| `failed` | the retries ran out, or the error is final (a private or removed video) |
| `expanded` | a playlist request whose songs are now jobs of their own |

A link whose video id is already in the library is still rejected instantly,
since that check costs nothing:

```
ALREADY HAVE IT
Bad Bunny - Tití Me Preguntó

Add &force=1 to download anyway.
```

A playlist link queues everything in it that is missing and answers
asynchronously (expanding a long playlist can take a while on slow hardware):

```
Un Verano Sin Ti
23 songs found
downloading: 5
already had: 18
Job 7be210
```

When the last of its songs has an outcome, a second notification says whether the
album is complete and, if not, which songs are missing and why. Every song is
written down before the first is handed to MeTube, so a playlist interrupted by a
power cut continues after the restart.

A link that names both a video and a playlist — a song shared while a playlist
happened to be open — is treated as that single song.

## Albums and artists

YouTube names the channel instead of the artist and gives a video no album, so a
library fills up with *Unknown Album* and several spellings of the same artist.
With the music folder mounted, songkey fixes the tags of each download before it is
filed:

- **A playlist that is an album** (YouTube Music links with `OLAK5uy_`) becomes that
  album, with its songs in order.
- **A single song** goes to the real album it is on. If your library already has part
  of that album, the song joins it.
- **An artist keeps one name**: the spelling your library already uses. A song with
  guests is filed under its main artist.
- **A song no album lists** becomes a single, never *Unknown Album*.

To turn it on, uncomment the two marked parts of `songkey.yml`, so that the folder
MeTube downloads to is mounted and `MUSIC_DIR` points at it. The title, artist and
album of the song are looked up in Deezer's public catalogue, which needs no account.

Only the artist, album, album artist, track number and year change. The audio, cover,
title and every other tag are kept byte for byte, and the file is replaced in one
step, so a power cut cannot leave it half written. If a song cannot be tagged, it is
filed as it came. `/status?job=<id>` shows the tags it got, or why it got none.

When an artist publishes under another name, say so with
`ARTIST_ALIASES=Other name=Artist;Another=Artist`.

Only mp3 files are tagged, and only downloads that go through songkey: the files you
already have are not touched, and neither is a download made in MeTube itself that
ends before songkey sees it there (`METUBE_WATCH_INTERVAL`).

## When a download fails

**It is retried.** After 10 minutes, 1 hour, 6 hours and 24 hours by default
(`RETRY_DELAYS`). Many YouTube errors go away by themselves. If one keeps coming
back, the MeTube image is usually out of date: the failure says so when the error
points that way.

**It is detected even if MeTube says nothing.** A download that MeTube no longer
lists and that is not in the library after ten checks counts as lost, and is
requested again. This happens when MeTube is killed with songs in its queue.

**It is recorded.** Each step of each song is appended to
`./data/catalog.events.jsonl` with its time, the stage and the original error, and
is never trimmed. `/status?job=<id>` shows the history of one job:

```
HISTORY
  2026-12-10 22:29:02  received   request
  2026-12-10 22:29:07  queued     metube_download
  2026-12-10 22:30:11  retrying   metube_download: MeTube: Error solving 2 challenge requests…
  2026-12-10 22:40:15  received   metube_download: MeTube: Error solving 2 challenge requests…
  2026-12-10 22:40:21  queued     metube_download
  2026-12-10 22:41:11  downloaded navidrome
  2026-12-10 22:42:11  filed      playlist
```

The stage is one of `request`, `metadata`, `metube_handoff`, `metube_download`,
`navidrome` or `playlist`.

**What never arrived is listed** in `/failed`, with its reason. `/retry?job=<id>`
starts one again and `/retry?all=1` all of them.

Downloads started on MeTube's own page are watched too: one that is still in its
queue, or failed, becomes a songkey job. songkey can only know about those while
MeTube still lists them, so one that fails and is cleared within five minutes goes
unseen. Downloads in a format other than `METUBE_FORMAT` are left alone.

A song counts as `filed` only when Navidrome has the file MeTube reported, or a
song with the same artist, title and duration.

### Clearing MeTube's list

Clear it with `/metube/clear` rather than in MeTube. songkey reads the outcome of
each download from that list; when an entry disappears too early, the song is taken
for lost and downloaded again. `/metube/clear` leaves the entries still in use and
never cancels a download in progress.

**Check `DELETE_FILE_ON_TRASHCAN` in MeTube first.** When it is `true`, MeTube
deletes the music file along with the entry, whoever asks for it, and songkey can
neither see nor override that. It is off by default.

## Filing into another playlist too

Every song goes into the main playlist. Add `target=<id>` to `/add` and it also
goes into a second one; `/playlists` lists the ids. With a YouTube playlist the
target applies to all of its songs.

- A song you already have is added to the target without downloading it again.
- A song already there is not added twice.
- If Navidrome refuses the target, the song stays in the main playlist. Passing
  problems are tried again for a few minutes; after that you get a notification.
- Songs are added as they arrive, so the order of an album is not guaranteed.

The target must belong to the `NAVIDROME_USER` songkey runs with. Smart playlists
and those of other users are refused before anything is downloaded.

## Keeping the playlist in sync

The worker only files what songkey itself queued and managed to recognise in
Navidrome. A song whose tags differ from what yt-dlp reported, or one dropped
into the music folder by hand, would otherwise stay out of the playlist
forever. So, shortly after boot and then every `RECONCILE_INTERVAL` (default
`1h`), songkey asks Navidrome for every song and for the playlist, adds the
difference — never a song already there — and sends a notification listing what
it repaired. Set `RECONCILE_INTERVAL=0` to turn it off if you remove songs from
the playlist on purpose.

## Exposing it publicly

Every endpoint except `/health` requires `API_TOKEN`. If the service sits behind
a public hostname (a Cloudflare Tunnel, for instance):

- Use a long random token: `openssl rand -hex 32`. An empty `API_TOKEN` leaves
  the service open to anyone who can reach it.
- Send it as a header, `Authorization: Bearer <token>`, instead of `?token=`.
  URLs end up in access logs; headers do not.
- Tokens are compared in constant time, and a client that sends ten wrong ones
  within ten minutes is refused for fifteen (`429`, with `Retry-After`) — even if
  its next attempt is correct, so a guesser gains nothing by continuing. The
  client is identified by `CF-Connecting-IP` when present, otherwise
  `X-Forwarded-For`, otherwise the socket address.
- Publish only what the phone needs. In Cloudflare, allow just `/add` and
  `/health` and leave the other endpoints reachable from the LAN only.

## Endpoints

| Endpoint | Purpose |
|---|---|
| `GET/POST /add?url=…` | check, enqueue and file. `&force=1` overrides a duplicate verdict, `&target=<id>` also adds it to another playlist |
| `POST /reindex` | rebuild the catalog from the playlist |
| `GET /status` | jobs in progress and the 20 most recent finished ones, each with its state and reason |
| `GET /status?job=<id>` | everything known about one job (by job id or YouTube video id), with its history; for a playlist, also its songs |
| `GET /failed` | every song that was requested and never arrived, with where and why |
| `GET /playlists` | the Navidrome playlists that can be a `target`, with their ids |
| `GET/POST /retry?job=<id>` | try a failed job again, or bring a scheduled retry forward. `?all=1` retries everything in `/failed` |
| `POST /metube/clear?what=finished` | tidy MeTube's completed list: `finished`, `failed` or `all` |
| `GET /health` | liveness |

### JSON replies

`/add`, `/status`, `/failed`, `/retry`, `/playlists` and `/metube/clear` answer in plain text by default. Add `format=json` (query
parameter, form field or JSON body field) to get the same outcome as data, for
a player, a dashboard or a script. The HTTP status is the same in both shapes.

`/add` returns a `result` plus the details that go with it:

| `result` | Status | Also carries |
|---|---|---|
| `queued` | 202 | `job` |
| `already_queued` | 200 | `job` (the one already in flight) |
| `already_have` | 409 | `track` (the song in your library) |
| `playlist_received` | 202 | `playlist` (`id`, `name`), `job` |

```json
{
  "result": "queued",
  "message": "QUEUED\nBad Bunny - Tití Me Preguntó\nJob 3fa91c\n\n...",
  "job": {
    "id": "3fa91c", "state": "received", "video_id": "Cr8K88UcO5s",
    "url": "https://www.youtube.com/watch?v=Cr8K88UcO5s",
    "title": "Tití Me Preguntó", "artist": "", "duration": 0,
    "force": false, "attempts": 0,
    "created": "2026-11-24T10:00:00Z", "updated": "2026-11-24T10:00:00Z"
  },
  "notify": true
}
```

`message` is the text reply, ready to show to a person. `notify` says whether
the outcome will also arrive as a notification; otherwise poll
`/status?job=<id>&format=json`, which returns `{"job": {...}}`.

With `target=<id>`, every reply also has `target`: `id`, `name`, `state` and, when
it failed, `reason`. Its `state` is `pending`, `added`, `already_there` or
`failed`. `already_have` usually settles it at once, and stays a 409 even when the
song was added to the target. If Navidrome could not do it right then, it is
`pending` and the reply also has the `job` that goes on with it; that job ends as
`duplicate`, because nothing was downloaded. Naming the main playlist is the same as naming none.

A job's `state` is one of `received`, `queued`, `downloaded`, `retrying`, `filed`,
`failed`, `duplicate` or `expanded`. `reason` explains `retrying`, `failed` and
`duplicate`, and `stage` says where it happened. A `retrying` job also carries
`retries` and `next_try`. The job of a playlist request has `playlist` and an empty
`video_id`; its songs point back to it with `batch`. `source` is `metube` for a
download that was started in MeTube itself. `tagged` says which album and artist its
file was given, or why it was left alone. `targets` lists the extra playlists of a
job, in the same form as `target`: there can be several when the same song was
asked for more than once. Once a playlist request is `expanded` it has no `targets`
of its own; they are on its songs. A song skipped because another job is already
bringing it has none either: that job, named in `reason`, carries them.

`/status?job=<id>&format=json` adds `events` (`time`, `state`, `stage`, `detail`)
and, for a playlist, `songs`. `/failed?format=json` returns `{"failed": [...]}` and
`/retry?format=json` returns `{"retrying": [...]}`, both lists of jobs.
`/playlists?format=json` returns `{"playlists": [{"id", "name", "song_count",
"default"}]}`, where `default` marks the main one. `/metube/clear?format=json`
returns `{"cleared": 12, "kept": 1}`; `kept` counts the entries still in use.

`/status?format=json` returns:

```json
{
  "playlist": { "id": "…", "name": "songkey" },
  "indexed": 1212,
  "active": [ { "id": "3fa91c", "state": "queued", "...": "..." } ],
  "recent": [ { "id": "9b02de", "state": "failed", "reason": "…" } ],
  "version": "v0.3.0",
  "features": ["target", "metube_clear"]
}
```

`features` tells a client what this server can do. Servers older than v0.3.0 do not
send it.

Errors carry a stable `code` and a human `message`:

```json
{ "error": { "code": "invalid_url", "message": "could not read a YouTube video id from that link" } }
```

| `code` | Status |
|---|---|
| `missing_url`, `invalid_url`, `channel_not_supported`, `invalid_what` | 400 |
| `unauthorized` | 401 |
| `target_not_writable` | 403 |
| `job_not_found`, `target_not_found` | 404 |
| `method_not_allowed` | 405 |
| `not_retryable` | 409 |
| `too_many_attempts` | 429 |
| `history_unreadable` | 500 |
| `target_unavailable`, `navidrome_unreachable`, `metube_unreachable` | 502 |

## Configuration

See [`env.example`](env.example). Notable variables: `NAVIDROME_URL`,
`NAVIDROME_USER`, `NAVIDROME_PASS`, `NAVIDROME_PLAYLIST`, `METUBE_URL`,
`API_TOKEN`, `NTFY_URL` (optional phone notifications), `LISTEN_ADDR`,
`RETRY_DELAYS`, `METUBE_WATCH_INTERVAL`, `MUSIC_DIR` and `ARTIST_ALIASES` (see
[Albums and artists](#albums-and-artists)).

## Security notes

- Set `API_TOKEN` before exposing the service beyond a network you trust. Treat
  it like a password and never commit your `.env`.
- An ntfy topic name is effectively a secret: anyone who knows it can read your
  notifications. Use a long random one.
- Songs are appended with Subsonic `updatePlaylist`, never `createPlaylist`: the
  latter defines a playlist's entire contents and would erase every existing
  track.

## Notes

- `./data/catalog.json` holds the index. Keep the volume — losing it means every
  duplicate check starts from scratch until the next reindex.
- songkey is not affiliated with MeTube, Navidrome or YouTube. Only download
  content you have the right to download.

## License

[MIT](LICENSE)
