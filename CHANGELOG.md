# Changelog

Notable changes to lullaby, newest first. Until `v1.0.0`, the public API may still change between minor versions.

## [Unreleased]

## [v0.6.0] — 2026-12-29

*Direct audio playback, live radio & HLS streaming, ICY metadata, and seamless in-place switching.*

### Added

- Direct playback via `Request.Song` (`*songs.Song`) to play pre-resolved HTTP/HTTPS audio URLs (internet radio, podcasts, self-hosted music servers, CDNs with custom headers) or in-process `io.ReadCloser` sources via `songs.Audio.Open` (soundboards, TTS, local files; Open's context lives for the duration of the stream and cancels on close) without going through search, `yt-dlp`, or `SongCache`, while keeping `netguard` SSRF protection intact.
- First-class live streaming (`internal/audio.FetchLive` & `internal/audio.FetchLiveHLS`): Shoutcast v1 (`ICY 200 OK` via single-syscall zero-copy `icyConn`) and Icecast/Shoutcast v2 support, `.m3u`/`.pls` radio playlist unwrapping, in-process `netguard`-protected live HLS streaming (avoiding `ffmpeg` network access and silent EOF on brief outages, falling back to `ffmpeg` with `-reconnect` only for encrypted/byte-range live HLS), low-latency live buffering (hard-capped 64 KiB fetcher, 25-frame / 500 ms Opus queue, `-probesize 32768 -analyzeduration 500000`), shared warm live HTTP transport (`NewLiveClient`), cross-origin sensitive header stripping on redirects, original-URL reconnect with jittered 2-minute outage budget and audio-progress stall detection, HTML/non-audio & permanent 4xx rejection (`songs.ErrUnplayable`), and ASCII-safe byte-exact ICY metadata demuxing (`icy-name`, `icy-genre`, `icy-br`, `StreamTitle` with ISO-8859-1 fallback).
- `Track.Live()`, `Track.StreamMeta()`, `StreamMeta`, and optional non-breaking `MetadataEvents` (`MetadataChanged`, coalesced and delivered in order per track, flushing initial metadata once playing) so bots receive live "Now Playing" updates.
- `Request.Replace` and `End.Replaced` to switch what's currently playing (e.g. changing radio stations or interrupting a live stream with a song) without leaving voice or losing the queue—verifying the replacement's first Opus frame before swapping, ensuring the newest `Replace` wins, pushing any just-promoted queue track back to `queue[0]`, and leaving current playback undisturbed if the replacement fails.

### Fixed

- Sanitize `\r` and `\n` out of HTTP headers passed to `ffmpeg` in `audio.OpenAt`, skip pre-preparing queued tracks behind a live stream or pre-connecting queued live tracks before their turn, and mirror dynamically detected live HLS status onto `Track.Song().Audio.Live`.

## [v0.5.1] — 2026-12-22

*disgo v0.21.0 and no more encrypt buffer workaround.*

### Changed

- Require disgo `v0.21.0` (which includes upstream `disgo#675` fixing the UDP encrypt/decrypt buffer slice length bug) and remove the temporary `roomy` DAVE wrapper in `dave.go`.

## [v0.5.0] — 2026-12-03

*Seeking within the playing song and exported pause/idle limits.*

### Added

- `Engine.Seek(guildID, track, at)` to jump within or restart (`at == 0`) the playing track (truncated to 20 ms frames) while keeping the same `*Track` and `queue[0]`'s prepared stream intact, preserving paused state (resetting `MaxPause`), updating `Track.Played()` immediately, and firing no `Started`/`Ended` events; switches synchronously from `SongCache` or opens the replacement in the background while the current stream keeps playing (skipping earlier HLS segments, persisting reactively refreshed links, dropping in-progress cache recordings on swap, and keeping playback undisturbed if a background seek fails), with `ErrNotPlaying`, `ErrCantSeek`, and `songs.Audio.Live`.
- Export `MaxPause` (`10 * time.Minute`) and `IdleFor` (`2 * time.Minute`) so callers can read the pause and idle leave limits directly.
- Include `atrim` in `scripts/build-ffmpeg.sh` so lean ffmpeg builds support `-ss` seeking (rebuild lean binaries with `make ffmpeg` after upgrading).

### Changed

- `Engine.Skip` returns `false` if the playing track is already ending or has just handed over to the next song, and `Engine.Pause` returns `false` on an ending track, preventing duplicate skips or pauses in the 20 ms window before the next voice tick.

## [v0.4.0] — 2026-12-02

*disgo v0.20, optional disk cache, mid-song link refresh, and leaner audio.*

### Added

- Opt-in disk cache (`Config.SongCache` and `Config.SongCacheSize`, default 512 MiB, 32 MiB / 33-minute per-song cap) storing played songs' 20 ms Opus frames and metadata with LRU eviction across restarts, so repeats play straight from disk without asking YouTube for audio or starting `ffmpeg` (skipping private/credential-bearing links, unknown-length streams, unplayed/skipped tracks, and recording new `Autoplay` picks while still reading cached hits for them).
- Fetch a fresh audio link when a signed link expires mid-song (`401`/`403`/`410`, up to 3 refreshes per download), resuming byte-range downloads at the same offset and HLS playlists at the same piece while verifying format, size, range bounds, rendition variant, `#EXT-X-MAP` positions, durations, and segment extensions so long mixes keep playing uninterrupted.
- Offline hot-path microbenchmarks across the engine, audio pipeline, disk cache, HLS parser, link parsing, and redaction (`go test -run '^$' -bench . -benchmem ./...`), documented in [BENCHMARKS.md](BENCHMARKS.md).

### Changed

- **Breaking:** Require disgo `v0.20.0` and godave `v0.3.0` (`Config.Voice` uses disgo's `voice.Manager` type).
- Ignore `Config.Bun` in `New` when `Config.YTDLP` is empty.
- Lower download read-ahead from 16 MiB to 4 MiB while playing and 1 MiB while queued ahead (`PreparedAhead`, promoted to 4 MiB on the first played frame), bounded by a 64 MiB process-wide cap across guilds that still guarantees at least 1 MiB per active stream.
- Scope sensitive HTTP headers (`Authorization`, `Cookie`, `Proxy-Authorization`, `X-Api-Key`, `Api-Key`, `X-Auth-Token`) to the source URL's origin in HLS fetches, recognize all of them as non-cacheable auth headers, and mask opaque `on.soundcloud.com/<token>` short links in `redact.Link`.
- Cap `NewClient` idle connections (`MaxIdleConns = 32`), bound concurrent anonymous `yt-dlp` lookups to 3, enforce a whole-operation deadline and byte budget on SoundCloud key discovery, and set `-rw_timeout` (30 s) and `WaitDelay` (2 s) on `ffmpeg`.

### Fixed

- Leave voice cleanly and call `Events.Left` if disgo's audio sender closes its frame provider while the connection is still open (as happens during a disgo `v0.20.0` voice gateway reconnect), preventing the player from staying wedged in silence.
- Coordinate concurrent cold `Play` calls on an idle server so only one spawns `ffmpeg` while the rest resolve metadata in parallel and enqueue behind it, and start joining voice in parallel with `ffmpegFor`.
- Wake `advance` and cancel in-flight preparation (canceling playlist fetches and link checks, and stopping waiting on fresh lookups) when a server stops, a waiting song is removed, or another song goes ahead of it.
- Persist `noCache` across cache-eviction `reResolve` and mid-song link refreshes; move `getReady` warn logging outside `e.mu`; prune ref-counted per-guild `turns` locks when idle; detach finished/removed `Track.stream` references while preserving `Track.Played()`; memoize `Track.Cover()` and skip HEAD probes for already-upgraded thumbnails.
- Cancel sibling in-flight HLS piece downloads immediately when a piece fails while letting already-buffered audio finish playing; reject oversized `206` bodies past their declared `Content-Range` without forwarding extra bytes.
- Deduplicate concurrent SoundCloud API key refreshes without holding the lock across HTTP requests, honor caller context cancellation, and preserve existing query parameters on transcoding links.
- Close the audio reader immediately if `Stream.Feed` is called after `Stream.Close`, close unfed `stdin` pipes on startup error or `Close`, await async `Close` cache aborts in `WaitCommit`, and stop the spare ffmpeg's idle timer once taken or shut down.

### Performance

- Carve Opus frames from 32 KiB arenas with `bufio.Peek` fast paths in `oggReader` and `Stream.readCached` (~99× fewer allocations in `BenchmarkOgg`, ~87× fewer in `BenchmarkCacheRead`), and pool 64 KiB `bufio` readers/writers.
- Stream pooled 64 KiB slabs zero-copy across `Fetch`, `FetchHLS`, and `Stream.Feed` (`fetcher.WriteTo`/`feedTo`, `writeSlab`, `getWholeSlabs`), use lock-free atomic global buffer accounting, scan HLS playlists without a 64 KiB `bufio.Scanner`, precompute HLS headers per source, and throttle `quiet` timer resets.
- Make the 20 ms voice frame path lock-free via a copy-on-write `DAVE` session snapshot and atomic `frames` state (`BenchmarkProvideOpusFrame` 2.5× faster).
- Split autocomplete, search, radio, and lookahead state onto `searchMu`, replace `narrowed`'s $O(N)$ map scan with $O(L)$ reverse prefix probing and zero-alloc ASCII matching (6.1× faster, 1 alloc), sweep expired radios, and use flat-slice sorting in `remember` and `Finder.keep` (evicting the oldest 10% instead of clearing all 500 entries).
- Key the disk cache index by `noscan` `[32]byte` SHA-256 digests (`BenchmarkCacheHas` 3.5× faster, 0 allocs), read header + metadata in one syscall in `Meta`, skip metadata allocation in `OpenStream`, rename eviction victims under the lock and unlink outside it, and throttle hourly `mtime` updates asynchronously.
- Replace regex and `url.Parse` hot paths in `songs.YouTubeID`/`IsYouTube`/`IsSoundCloud`, `sources.host`, `redact.Link` (with lazy `redact.Attr`), `cover`, `isLink`, and `searchKey` with linear zero-alloc scanners (11–141× faster, 0 allocs on clean links/queries).
- Use typed request structs in `YouTube`, pooled `decode()` in `SoundCloud`, 0-alloc `isVideoID` and `parseLength`, single-run fast paths in `runs.String()`/`musicItem.column()`, inline `radioItem.Song` (`BenchmarkDecode` 1,384 → 832 allocs), and `slices.Delete` when popping queues.

## [v0.3.2] — 2026-10-25

*Playlists that redirect play their pieces.*

### Fixed

- Resolve relative HLS playlist links (and master-to-variant links) against the final URL after redirects, matching ffmpeg, while falling back to the requested URL for transports that don't set `Response.Request`.

## [v0.3.1] — 2026-10-24

*Picks that never join voice, and can be called off.*

### Added

- `Engine.Queue`, returning a copy of the tracks waiting in a server's queue.

### Changed

- Songs queued with `Request.Autoplay` never join voice and fail with `ErrStopped` when no player is in voice, so a pick found as the music stops can't bring the bot back.
- Check `Play`'s context under the same lock that starts or queues an autoplay pick, so a cancelled pick neither starts nor enters the queue.
- Defer starting ffmpeg and downloading for an autoplay pick queued behind waiting songs until its turn comes near.

## [v0.3.0] — 2026-10-24

*Radios, autoplay picks, and a steadier queue.*

### Added

- `Engine.Radio` and `ErrNoRadio` for YouTube Music song radios (about 50 songs, cached up to 200 entries).
- `Request.Autoplay`, `Track.Autoplay`, `Engine.Remove`, and `Engine.UpNextTrack` so bot-chosen songs wait behind user requests and can be removed before starting.
- `BenchmarkDecode` for YouTube API JSON decoding on a saved radio response.

### Changed

- Serialize queue advancement per player, prepare late next songs in place, wake waiting advances on queue changes, and call `Events.Started` outside the advance loop.
- Update `frames`'s next stream in the same step as checking what plays in `insert` and `Remove`, so the audio sender can't start a track as its stream closes.
- Read YouTube API answers whole into pooled buffers (up to 8 MB) before decoding, cutting radio decode time and garbage.
- Evict the oldest cached suggestions when full instead of clearing the entire suggestion cache.

## [v0.2.0] — 2026-10-23

*Faster suggestions and a lean ffmpeg.*

### Added

- `Config.SearchMemory` with LRU eviction past 1,000 searches, 1-minute caching for empty searches, and a 10-minute cap on narrowing earlier searches.
- `Engine.SuggestFor` with per-typist debounced lookahead (300 ms after typing stops, immediately for pasted links), bounded at 2 concurrent / 60 per hour / 300 per day and paused during bot checks.
- `scripts/build-ffmpeg.sh` (`make ffmpeg`) to cross-compile a static, audio-only ffmpeg with zig and OpenSSL from pinned sources.

### Changed

- Cache Spotify, Apple Music, Deezer, and Yandex Music songs by canonical ID and share their YouTube Music searches with the engine's search cache.

## [v0.1.0] — 2026-10-23

*Initial release.*

- In-process Discord music engine for disgo bots: YouTube, YouTube Music, SoundCloud, optional yt-dlp backup, and Spotify / Apple Music / Deezer / Yandex Music catalog matching.
- Per-server gapless queue with pause, skip, stop, idle leave, early voice join (`JoinEarly`), and warm-up (`GetReady`).
- Pure-Go DAVE end-to-end voice encryption via `dave-go` and `godave`.
- Private-network guard (`netguard`), size limits on playlists, pieces, and yt-dlp output, and link token redaction in logs and errors.
- Example bot (`examples/bot`), Lavalink benchmark harness (`cmd/voicebench`), and CI on Go 1.26 and stable.

[Unreleased]: https://github.com/windrunner21/lullaby/compare/v0.6.0...HEAD
[v0.6.0]: https://github.com/windrunner21/lullaby/compare/v0.5.1...v0.6.0
[v0.5.1]: https://github.com/windrunner21/lullaby/compare/v0.5.0...v0.5.1
[v0.5.0]: https://github.com/windrunner21/lullaby/compare/v0.4.0...v0.5.0
[v0.4.0]: https://github.com/windrunner21/lullaby/compare/v0.3.2...v0.4.0
[v0.3.2]: https://github.com/windrunner21/lullaby/compare/v0.3.1...v0.3.2
[v0.3.1]: https://github.com/windrunner21/lullaby/compare/v0.3.0...v0.3.1
[v0.3.0]: https://github.com/windrunner21/lullaby/compare/v0.2.0...v0.3.0
[v0.2.0]: https://github.com/windrunner21/lullaby/compare/v0.1.0...v0.2.0
[v0.1.0]: https://github.com/windrunner21/lullaby/releases/tag/v0.1.0
