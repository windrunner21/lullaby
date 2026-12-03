# Contributing

Thanks for helping. This page covers how to set up, how the code is laid out, how the engine works, and what to know before you send a change.

## Setting up

You need Go 1.26 or newer, and ffmpeg. yt-dlp and Bun (up to 1.3.14) are only for the backup and for other sites' links.

| Command | What it does |
|---|---|
| `make check` | `make fmt`, `make vet` and `make test` in one go. Run it before every change you send |
| `make fmt` · `make vet` · `make test` | Format the code (this rewrites files), vet it, or test it |
| `make build-bench` | Build the benchmark for a Raspberry Pi 5 into `bin/`; [BENCHMARKS.md](BENCHMARKS.md) says how to run it |
| `make ffmpeg` | Build the lean ffmpeg for a Raspberry Pi 5 into `bin/`, cross-compiled with zig in `build/`; see `scripts/build-ffmpeg.sh` |
| `make clean` | Remove `bin/` and `build/` |

To try a change in Discord, run [`examples/bot`](examples/bot/main.go) with a test bot's token: `DISCORD_TOKEN=... go run ./examples/bot`.

## Layout

```
*.go                the engine, package lullaby: Engine, Config, Track, Events, the queue, joining and leaving
songs/              the Song type, the errors songs fail with, and helpers for YouTube and SoundCloud links
internal/sources/   finds songs and their audio: YouTube, YouTube Music, SoundCloud, the music services, yt-dlp
internal/audio/     turns audio into 20 ms Opus frames with ffmpeg, downloading it in pieces
internal/netguard/  keeps the engine's requests off the bot host's own network
internal/redact/    hides tokens in links before they're logged or handed back
cmd/voicebench/     the benchmark against Lavalink, through a stand-in Discord voice server
examples/bot/       a small music bot built on lullaby
scripts/            build-ffmpeg.sh, the lean ffmpeg's build
```

In the engine, `lullaby.go` is the API and its types, `example_test.go` the examples in its docs, `queue.go` starting songs, the queue and the changeover, `voice.go` joining and leaving, `search.go` finding songs and suggestions, `radio.go` YouTube Music's radios, `ready.go` what happens while someone types, `cache.go` the optional disk song cache, `frames.go` what disgo's audio sender plays, `dave.go` the encryption sessions, and `cover.go` the covers.

What's public is a promise to its users. Everything that follows the sites, which change often, is internal: `sources`, `audio`, and the guards. `songs` is only what an app needs to show songs and tell errors apart. Keep new code internal or unexported unless an app needs it. Settings go in `Config`, so adding one doesn't break anyone.

## How the engine works

- **One player per server.** It holds the voice connection, the song playing, the queue and whether it's paused, all guarded by the engine's lock (`mu`). Searches, radios, suggestions and lookahead live under their own lock (`searchMu`) so autocomplete never contends with gapless handovers, while `frames` and `DAVE` read lock-free on the 20 ms audio tick.
- **One frame provider per connection.** `frames` is set once, when the player joins, and plays whichever song it's given. The song next in line waits ready, with its ffmpeg running, and takes over in the same 20 ms as the last frame of the one before. `Seek` keeps the current stream playing while opening the replacement (outside `e.mu` so disk cache I/O never contends with other guilds or `moved`), then atomically swaps it in with `frames.replace` without touching `frames.next` or an unfired `started` callback; a per-track `seekGen` counter and `ending` flag ensure rapid seeks, `Skip` or `Stop` cancel stale opens cleanly and can't resurrect a skipped song.
- **The changeover keeps the books first.** When a song runs out, `frames` switches to the next one and calls `moved` right away, inside disgo's audio sender, so the queue, pause and skips always match what plays. `moved` only keeps the books, under the lock. Everything slow waits for `afterMove`: getting the song after ready, waiting for the old ffmpeg, and telling the app.
- **The app is told outside the lock.** The engine never calls `Events` while holding its lock, so an app may call the engine from its events, and may call the engine while holding a lock its events take. Keep it that way.
- **Joining and leaving a server take turns.** disgo's voice manager knows connections by server, so a join waits until the server's old connection is gone, and a stopped join hangs up before letting go of its turn.
- **Contexts.** `Start`'s context is the engine's lifetime: songs, their ffmpeg and downloads, joins and lookups live as long as it. The context given to `Play`, `Suggest` or `SuggestFor` only bounds how long the caller waits, since lookups and searches are shared, and a song plays on after `Play` returns.
- **Requests are shared.** Searches and lookups for the same thing at the same time share one request. Searches are remembered for `Config.SearchMemory`, 10 minutes unless it says otherwise, for the same words; for longer words they're narrowed down only while 10 minutes old at most, since narrowed choices stand in for a search and an old one could show fewer. At 1000, the one used longest ago goes first, narrowing counting as use, and one that found nothing is believed for a minute. A catalog's song is remembered by its ID (`Catalog.Key`), so two shares of one Spotify song, which differ in `si=`, are one song; a short link is named by the catalog's own link for the song once it's followed, but a link with a name of its own keeps it, since that can name another country's Apple store, and its YouTube Music search goes through the engine's, remembered like a typed one. A pasted link is looked up while someone is still choosing, through the fast ways only (`sources.Finder.FindAhead`). A song's radio is remembered as long as searches, by its video ID, up to 200 (`maxRadios`), and two asking for one at once share its request. Suggestions and radios' songs are remembered for 15 minutes, up to 500, so a pick plays under YouTube Music's name; when there are too many, the ones remembered longest ago go, a tenth more than needed, so a radio's 49 songs push out the oldest choices rather than all of them.
- **Songs the app chose wait behind.** A song asked for without `Next` goes in ahead of the first one queued with `Request.Autoplay`. Such a song never joins voice (`startPick`): it plays in the player already there, at once only if nothing plays and nothing waits for a late handover. `pickLocked` checks, in the same hold of the lock that starts it or puts it in line, that it's still the same player in voice and that `Play`'s ctx isn't done, so a pick found while someone stops the music can't bring the bot back, and one the app called off neither starts nor goes in line. One that goes in behind songs waiting gets no stream until its turn comes near, as any song does; only one with nothing waiting starts its ffmpeg and download at once. Whenever the song next in line changes, `frames` is told in the same step that says which song plays (`requeue` in `insert`, `unqueue` in `Remove`), since disgo's audio sender could otherwise start the old one while its stream is being closed; one that has taken over already stays. When a song runs out before the next is ready, `advance` takes over, one at a time per player: another asked for meanwhile leaves a note (`again`) for the one at work, so two can't take songs from the queue and start them out of order, and the one at work checks the note under the same lock in which it decides it's done. A song not ready yet is marked as getting ready and readied in the background (`getReady`, as for `prepare`), staying first in line, so no song behind it can get ready and take over first; `advance` waits for it, and any change to the queue wakes it (`queueChangedLocked`), since another song may be next now. A ready song is taken from the queue and started in one hold of the lock (`playLocked`), so no other song can start in between. It tells the app about the songs it started once it's done, so a slow `Started`, like a song card posted to Discord, doesn't hold up the song after.
- **The first song suggested is looked up** 300 ms (`settleAfter`) after the keystroke it was found for, or as soon as its search is back if that took longer, unless the same person (`SuggestFor`'s guild and user) typed again: one lookup per pause, not per keystroke, and a slow search for an old keystroke can't replace a newer one's. A pasted link takes the same path without the pause. A song already remembered asks nobody; the other early lookups are capped at 2 at once, 60 an hour and 300 a day (`maxLookingAhead`, `maxLookAhead`, `maxLookAheadDay`), and none happen during a bot check, including a catalog song's search. The caps count lookups, not requests: one may look a song up on YouTube and, for a catalog's song, search YouTube Music for it too, while a SoundCloud song asks YouTube nothing. Renewing the visitor ID and warming up connections are separate. Past the caps, or for a 65th person typing at once (`maxTypists`), songs are looked up when they're played. Play itself is never limited. YouTube Music's search box (`music/get_search_suggestions`) answers in 0.12–0.14 s where a search takes 0.49–0.59 s, but it suggests a few songs at most, often slowed or sped-up versions, and none for half-typed words. Suggestions from it were tried on 2026-10-23 and taken out the same day: they were worse, and felt no faster in Discord, where the trip there and back takes longer than the search.
- **A `Track`'s own data rides along as `Meta`**, which the engine never looks at. Its song, stream and cover are guarded by the engine's lock, so read them with `Song`, `Played` and `Cover`.
- **Played songs can be kept on disk** when `Config.SongCache` points at a dedicated folder for one engine (`internal/audio.Cache`). While ffmpeg encodes a song, `Stream.Record` passes its 20 ms Opus frames to a bounded background writer that opens a temporary file lazily on the first frame, so disk stalls abandon recording instead of stuttering audio. Only songs that play all the way to the end cleanly, match their expected length, stay under 32 MiB (and 33 minutes), weren't queued with `Request.Autoplay`, and didn't come from private or credential-bearing links are sealed with their size and EOF marker, synced, and renamed into place; skipped, removed or broken songs delete their temp file, and startup sweeps only cache-shaped temp files (`<64-hex>.tmp-*`) without touching unrelated files. Cache hits stream frames straight from disk without asking YouTube or starting ffmpeg (including for autoplay tracks), throttling `mtime` updates to once an hour and evicting 10% past `SongCacheSize` when full. If a queued song is evicted before its turn, `openStream` falls back to `Finder.FindLive`.

## Tests

Tests never contact anything outside the machine; some open sockets on localhost. Sites are `httptest` servers or fake transports that answer with real responses saved from them; voice connections are fakes kept by disgo's own manager, so its habits are the real ones; ffmpeg is a shell script that writes Opus silence, except in `internal/audio`'s stream tests, which use ffmpeg when it's installed and skip otherwise. Tests should pass offline and finish in seconds.

A test that looped forever with `-race` once filled 31 GB of RAM. `make test` gives up after a minute. On Linux with systemd, cap new tests' memory too:

```
systemd-run --user --scope -q -p MemoryMax=4G -p MemorySwapMax=0 go test -race -timeout 120s ./...
```

## Writing

Comments are short, plain sentences that say why, not what. Match the code around you: its naming, its comments and its idioms. When a comment gives a time, say what it was measured on; "the Pi" means a Raspberry Pi 5 with 8 GB on a home connection.

## Things to know

- **YouTube** is asked for songs as its iPhone app does, with a visitor ID, which is renewed in the background. When YouTube stops accepting `iosVersion` in `internal/sources/youtube.go`, songs still play through yt-dlp, and a newer version from youtube-source's `Ios.java` usually fixes it. The iOS client only gives AAC, so every song is encoded to Opus. One long download from YouTube is throttled to about twice playback speed, which is why `audio.Fetch` asks for 1 MB pieces, up to 4 MB ahead while playing (1 MB while queued ahead, and 64 MB across all streams), kept in reused 64 KB slabs. YouTube turns yt-dlp's links down for a moment after handing them out, so `audio.Fetch` retries a 403 until the link's `Ready` time.
- **Bot checks.** YouTube judges the internet address asking: a few hundred automated requests in a day got one address asked to "Sign in to confirm you're not a bot" for nearly every video, for hours. Test against YouTube gently. With `Config.Cookies`, `sources.Finder` signs in through yt-dlp for 15 minutes at a time, one lookup at a time. We chose a spare account's cookies over OAuth, which youtube-source uses: YouTube only accepts OAuth from its TV client, whose links have to be unscrambled with YouTube's own JavaScript, and yt-dlp dropped OAuth in 2024 for that reason.
- **YouTube Music's radio** is its `next` endpoint, asked for the playlist `RDAMVM` and the video ID, as its web app asks for a song's radio. A song's radio is songs, with their album covers and every artist; a music video's is mostly music videos. On the Pi, 49 songs came in 0.81 s, about 570 KB, and 1.0 s with the first visitor ID and connection. Songs YouTube won't play there (`unplayableText`) are left out.
- **The API's answers are read whole into kept buffers** (`answers` in `internal/sources/youtube.go`), then decoded. `json.Decoder` grows a buffer of its own for each answer: on the Pi, a radio took about 6 ms and made 2.2 MB of garbage that way, against 3.8 ms and 0.16 MB. Searches and lookups go the same way. `BenchmarkDecode` measures it, with a radio's whole answer from `testdata/`; BENCHMARKS.md says how to run it on the Pi.
- **SoundCloud** is asked with the key its website's scripts hold, found again whenever SoundCloud refuses it. It sends HLS playlists of short pieces, which `audio.FetchHLS` downloads three at a time into the ffmpeg started during the lookup, about 0.6 s sooner than ffmpeg reading the playlist itself. Live streams and playlists it doesn't handle go to `audio.Open`, which has ffmpeg read them, following web addresses only.
- **Spotify, Apple Music, Deezer and Yandex Music** never give bots whole songs: Deezer's are encrypted, and Yandex only gives them to a signed-in account. Each is a `sources.Catalog` that reads a song's name, artists, length and cover from its public pages or API, and `Finder` plays the same song from YouTube Music. A match needs two of the three: the title, one of the artists, and a length within 3 s. Anything over 10 s off, like an acoustic version, never counts.
- **yt-dlp** runs with Bun as its JavaScript runtime, in its own process group with a 30-second limit, so stopping it stops Bun too. YouTube playlist and channel links never reach it, since it would look up every video on them, and it's asked with `--flat-playlist`, so another site's playlist comes back as one record.
- **Every song is encoded to 20 ms Opus**, even one that's Opus already: other sites' Opus can come in other frame lengths. ffmpeg takes about 95 ms to start on the Pi, so it starts while the song is looked up, or earlier, as the spare from `GetReady`. Its flags don't change how soon the first frame comes.
- **DAVE.** Discord has required end-to-end encrypted voice since 2026-03-01. dave-go is pure Go, so bots stay one static binary. It's young and hasn't had an outside audit, so it's pinned to a commit with its October 2026 fixes. A connection's first frames wait while its encryption is set up (`ShouldHoldFrames`), or the start of a song would be dropped.
- **Strangers' links.** In a public server, anyone can paste a link, so the engine's own requests connect only to public addresses (`netguard.Client`, which checks each address as it's dialed), links handed to yt-dlp or to ffmpeg are checked before, and `Config.AllowPrivateLinks` turns it off. Answers have sizes far above any song's: yt-dlp's (8 MiB), playlists (2 MiB, 10,000 pieces) and pieces (8 MiB); errors past those aren't retried or left to ffmpeg. Sensitive headers (`Authorization`, `Cookie`, API keys) on HLS requests are sent only to the source URL's origin. yt-dlp runs with `--ignore-config` and at most 3 anonymous subprocesses at once. Logs and the errors handed back have links' query values, passwords, and SoundCloud share tokens (including opaque `on.soundcloud.com` paths) hidden (`redact`), since a private SoundCloud link's `secret_token` or a music server's API key can be in them; YouTube's `v=` stays.
- **The lean ffmpeg** (`scripts/build-ffmpeg.sh`, `make ffmpeg`) is built the way it is for these reasons:
  - **Why at all.** Every song goes through ffmpeg, and up to three run at once (briefly four while a seek opens). A distribution's loads hundreds of libraries and fills in their addresses every time it starts (Debian's: 213 and 44,950), which is most of its 95 ms start and 23 MB waiting. BENCHMARKS.md has the numbers.
  - **zig** cross-compiles from any machine to any other with one download, and brings musl for the target, so there's no cross toolchain, Docker, or building on the Pi.
  - **musl, static, at a fixed address** (not PIE): there's nothing to load and nothing to fill in, so it starts in 0.2 ms, and ffmpegs running at once share the file's pages. A static build at a picked address still fills in every table's addresses at start: the ready-made 117 MB build waits in 12 MB.
  - **Only what's used**, with `--disable-everything`: the audio decoders and containers songs come in, libopus and the Ogg muxer for lullaby's output, the protocols lullaby passes (`pipe` for songs it downloads, `http,https,tls,tcp,crypto` for playlists ffmpeg reads itself), and the filters ffmpeg's command line needs for seeking (`atrim`), sample rates and channels. Leaving out the rest is also less code reading strangers' files.
  - **`--enable-pthreads`**: `--disable-autodetect`, which keeps the build machine's libraries out, also turns threads off, and ffmpeg's command line isn't built without them.
  - **OpenSSL for https**, because ffmpeg with it trusts the system's certificates by itself, from `/etc/ssl` (`--openssldir=/etc/ssl`) or `SSL_CERT_FILE` and `SSL_CERT_DIR`. ffmpeg 9 checks certificates by default, and with mbedtls, the first choice for its size, it trusts none until it's given `-ca_file`, which it doesn't pass on to an HLS playlist's pieces, so they'd fail. OpenSSL 3 is Apache-licensed, so the build has `--enable-version3`, making it LGPL 3.
  - **Pinned sources**: each version has its checksum in the script, from a tarball whose signature checked out, ffmpeg's with FFmpeg's release key and OpenSSL's with OpenSSL's. To update, change the version and checksum, check the signature, build, and run the formats and https tests in BENCHMARKS.md before using it. Nothing updates it by itself.
- **disgo surprises**, all checked in its v0.20.0 source:
  - The voice manager knows connections by server: `CreateConn` hands back the server's connection if it still has one, and closing an old connection after a new one opened in the same server drops the new one.
  - The audio sender sets up its cancel function in its own goroutine, so replacing a connection's frame provider right after setting one can crash. That's why there's one provider per connection.
  - `SetOpusFrameProvider` doesn't wait for the old sender, so the sender can't deadlock against a join.
  - For a frame too big for its 512-byte encrypt buffer, the UDP connection grows the buffer's capacity but passes it at its old length. dave-go reads the length and drops the frame, which made songs stutter. `roomy` in `dave.go` hands dave-go the whole capacity.
  - When a voice gateway closes with a reconnectable code, `connImpl` closes UDP and reopens with a fresh session, but `defaultAudioSender` exits on `net.ErrClosed` and closes its frame provider without being restarted. `senderClosed` in `voice.go` leaves voice if the sender stops while the connection is still open, so the player isn't wedged in silence.

## Benchmarks

Measure on real hardware, not a laptop: [BENCHMARKS.md](BENCHMARKS.md) has the method and how to run `cmd/voicebench` against Lavalink. Keep YouTube gentle there too.

## Sending a change

Fork the repository, make the change on a branch, and open a pull request against `main`. CI runs `make check`'s steps on Go 1.26 and the newest Go, and both have to pass before it can be merged; from a fork, CI starts once a maintainer has let it run. Found a security problem? Report it privately, from the repository's Security tab, rather than in an issue.

- `make check` passes.
- Say what you tried in Discord: timing and voice only show up live.
- Keep each change to one thing, and match the code around it.

## Releases

User-facing changes go under `Unreleased` in [CHANGELOG.md](CHANGELOG.md). To cut a release:

1. Move `Unreleased` to a new dated heading (`## [vX.Y.Z] — YYYY-MM-DD`) and update the compare links at the bottom of `CHANGELOG.md`.
2. Run `make check` and `go test -race -timeout 120s ./...`.
3. Tag `vX.Y.Z` on `main`, push the tag, and publish a GitHub Release with that section as its notes.
