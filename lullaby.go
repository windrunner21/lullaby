// Package lullaby plays music in Discord voice channels for bots built on
// disgo: songs one after another in each server, without a gap between them.
// It finds songs on YouTube, YouTube Music, SoundCloud and the music
// services, has ffmpeg encode them to Opus, and sends them through disgo's
// voice package, encrypted with dave-go. Package songs has the Song type and
// the errors songs fail with. How the music shows, like a bot's song cards,
// is up to the app, which Events tells what happens.
//
// Times in the comments were measured on a Raspberry Pi 5 with 8 GB, "the
// Pi", on a home connection.
package lullaby

import (
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/disgoorg/disgo/voice"
	"github.com/disgoorg/snowflake/v2"

	"github.com/windrunner21/lullaby/internal/audio"
	"github.com/windrunner21/lullaby/internal/netguard"
	"github.com/windrunner21/lullaby/internal/redact"
	"github.com/windrunner21/lullaby/internal/sources"
	"github.com/windrunner21/lullaby/songs"
)

const (
	// IdleFor is how long the player stays in voice once the music stops.
	IdleFor = 2 * time.Minute
	// earlyFor is how long the player stays after joining early, while
	// someone typed, if no song comes.
	earlyFor = 30 * time.Second
	// MaxPause is how long a song may stay paused before the player leaves.
	MaxPause = 10 * time.Minute
	// joinTimeout is how long joining a voice channel may take.
	joinTimeout = 10 * time.Second
	// leaveTimeout is how long leaving may take.
	leaveTimeout = 5 * time.Second
	// seekTimeout bounds an asynchronous Seek lookup, playlist fetch, or
	// first-frame wait so a stalled network can't wedge playback.
	seekTimeout = 30 * time.Second
	// MaxSuggestions is how many songs Suggest suggests at most.
	MaxSuggestions = 10
	// suggestedFor is how long suggestions are remembered.
	suggestedFor = 15 * time.Minute
	// maxSuggested is how many suggestions are remembered at most.
	maxSuggested = 500
	// searchedFor is how long a search's results are reused for the same
	// words, unless Config.SearchMemory says otherwise.
	searchedFor = 10 * time.Minute
	// emptyFor is how long a search that found nothing is believed, however
	// long others are kept.
	emptyFor = time.Minute
	// maxSearched is how many searches are remembered at most. Every
	// keystroke's words are one, and one of 20 songs takes about 10 KB, so
	// a full memory is about 10 MB.
	maxSearched = 1000
	// searchTimeout is the longest a search may take, even with nobody
	// waiting for it anymore.
	searchTimeout = 10 * time.Second
	// maxRadios is how many songs' radios are remembered at most. One is
	// about 50 songs, about 24 KB on the Pi, so a full memory is about 5 MB.
	maxRadios = 200
	// settleAfter is how long someone has stopped typing before the first
	// song suggested to them is looked up: long enough that a fast typist's
	// keystrokes don't each cost a lookup, short enough that it's ready
	// before they've picked it.
	settleAfter = 300 * time.Millisecond
	// maxLookAhead, maxLookAheadDay and maxLookingAhead bound the early
	// lookups that ask YouTube: in an hour, in a day, and at once. They're
	// far more than friends typing songs need, so only a runaway, like a
	// script typing, meets them, and then songs are looked up when they're
	// played, as without early lookups. Each asks YouTube once, or twice for
	// a catalog's song: its search and its lookup.
	maxLookAhead    = 60
	maxLookAheadDay = 300
	maxLookingAhead = 2
	// maxTypists is how many typists' last keystrokes are remembered; ones
	// idle for typistIdle are forgotten to make room.
	maxTypists = 64
	typistIdle = 2 * time.Minute
	// touchEvery is how often someone typing warms up YouTube's API.
	touchEvery = time.Minute
	// minNarrowed is how many songs an earlier search, narrowed down to the
	// words typed since, must keep to be suggested at once.
	minNarrowed = 3
	// MaxQueue is how many songs can wait in a server's queue.
	MaxQueue = 100
	// freshFor is how long a song's link must still work when it gets ready
	// to play. YouTube's work for 6 hours, so one that waited long in the
	// queue is looked up again.
	freshFor = 10 * time.Minute
	// metaMinInterval throttles live MetadataEvents notifications per track so
	// rapid ICY updates coalesce to the latest title without flooding the app.
	metaMinInterval = time.Second
)

var (
	// ErrNotFound is returned by Play when a search finds no song.
	ErrNotFound = errors.New("no song found")
	// ErrJoin is returned by Play when joining the voice channel failed.
	ErrJoin = errors.New("couldn't join voice")
	// ErrFull is returned by Play when the queue has MaxQueue songs.
	ErrFull = errors.New("the queue is full")
	// ErrStopped is returned by Play when the music was stopped before the
	// song could start.
	ErrStopped = errors.New("the music stopped")
	// ErrNoRadio is returned by Radio for a song without a YouTube video,
	// like SoundCloud's, which YouTube Music has no radio for.
	ErrNoRadio = errors.New("no radio for this song")
	// ErrNotPlaying is returned by Seek when the given track isn't the song
	// playing in the server.
	ErrNotPlaying = errors.New("not playing")
	// ErrCantSeek is returned by Seek for a position outside the song or a
	// live stream that can't be sought.
	ErrCantSeek = errors.New("can't seek in this song")
)

// Config is what an Engine works with. Voice and DAVE are needed; the rest
// have defaults.
type Config struct {
	// Voice is disgo's voice manager, set up with DAVE's sessions:
	// bot.WithVoiceManagerConfigOpts(voice.WithDaveSessionCreateFunc(dave.Create)).
	Voice voice.Manager
	// DAVE keeps the voice connections' encryption sessions, which the
	// engine waits on so the start of a song isn't lost.
	DAVE *DAVE
	// Events hears what happens to the music. Nil hears nothing.
	Events Events
	// HTTP asks the sites for songs and downloads them. Nil is NewClient's.
	// Unless AllowPrivateLinks, the engine uses a copy: an *http.Transport is
	// copied, with connections of its own and the engine's dialer in place of
	// its dial hooks; another kind of transport has each request's host
	// looked up and checked before it's sent. yt-dlp, and ffmpeg reading a
	// playlist it was left, do their own networking.
	HTTP *http.Client
	// Logger is where the engine logs. Nil is slog.Default().
	Logger *slog.Logger

	// FFmpeg is ffmpeg's path, or its name on PATH, which encodes every
	// song. Empty is "ffmpeg". New fails when it can't find it.
	FFmpeg string
	// YTDLP is yt-dlp's path or name: the backup for YouTube and SoundCloud,
	// and the way to every other site. Empty is without it.
	YTDLP string
	// Bun is Bun's path or name, which yt-dlp runs YouTube's JavaScript
	// with. Empty leaves it to yt-dlp. Ignored when YTDLP is empty.
	Bun string
	// Cache is where yt-dlp keeps what it learned about YouTube's JavaScript.
	// Empty is yt-dlp's own.
	Cache string
	// SongCache is a dedicated folder (owned by one Engine) where played songs'
	// 20 ms Opus frames and metadata are kept on disk, so repeats play at once
	// without asking YouTube or running ffmpeg again. Only user-requested songs
	// that play to the end cleanly are saved, up to the smaller of 32 MiB (~33
	// minutes) and SongCacheSize each; private or credential-bearing links are
	// never cached, and Autoplay picks play from the cache when present without
	// writing new entries. Empty turns disk caching off.
	SongCache string
	// SongCacheSize is the most bytes of committed songs SongCache may keep,
	// dropping the songs played least lately first. Zero or less is 512 MiB
	// when SongCache is set. Active recordings use a separate bounded temporary
	// budget (up to the larger of one max-size song and a quarter of
	// SongCacheSize, capped at SongCacheSize) until committed or aborted.
	SongCacheSize int64
	// Cookies is a cookies.txt file from a spare YouTube account, which
	// yt-dlp signs in with during a bot check, so it needs YTDLP too. Empty
	// is never signing in.
	Cookies string

	// AllowPrivateLinks lets songs come from the bot host's own network,
	// like a music server at home. Off, links to private addresses fail with
	// songs.ErrUnplayable, so a stranger's link can't make the bot fetch its
	// owner's router or a cloud's metadata service. Through an
	// *http.Transport, the engine's requests are checked as they connect,
	// redirects included; through another kind of transport, each request's
	// host is checked first, which can't promise where it then connects.
	// Links handed to yt-dlp, or to ffmpeg to read itself, are checked
	// first, but those programs resolve and follow redirects on their own.
	AllowPrivateLinks bool

	// SearchMemory is how long what a search found is reused for the same
	// words, and narrowed down for longer ones. Zero is 10 minutes. A bot
	// whose listeners play the same songs again can keep searches for a day:
	// typing a song again then suggests it at once, without asking YouTube
	// Music, which takes about half a second, though a day-old search may
	// miss a song released since. Only the same words are answered from a
	// longer memory: an earlier search narrowed down for longer words is 10
	// minutes old at most. It doesn't change how long found songs' audio
	// links are reused, which goes by when they expire.
	SearchMemory time.Duration
}

// noEvents hears nothing, for an Engine without Config.Events.
type noEvents struct{}

func (noEvents) Started(snowflake.ID, *Track)    {}
func (noEvents) Ended(snowflake.ID, *Track, End) {}
func (noEvents) Left(snowflake.ID, *Track)       {}
func (noEvents) QueueChanged(snowflake.ID)       {}

// Events hears what happens to the music, so the app can show it. The engine
// never calls them while it holds its own lock, so they may call the engine,
// and the app may call the engine while holding a lock its events take. They
// can be called at the same time from different goroutines, for different
// servers or for one, so they must be safe for that, and in no set order: a
// song that breaks off as soon as it starts can be told about as Ended
// before Started. Playing says what plays now.
type Events interface {
	// Started is called when a song from the queue starts playing by itself,
	// after the one before it. A song Play starts at once isn't told about.
	Started(guildID snowflake.ID, t *Track)
	// Ended is called once a song that played is over by itself: it ran
	// out, broke off or was skipped. A song stopped isn't told about: Stop
	// and Disconnected return the song that was playing, and StopSong's
	// caller has it already. Nor is the end of the engine's lifetime.
	Ended(guildID snowflake.ID, t *Track, end End)
	// Left is called when the engine leaves voice by itself: because nothing
	// played, a song stayed paused for a while, or the voice audio sender
	// stopped unexpectedly while connected. playing is the song that was
	// playing, or nil.
	Left(guildID snowflake.ID, playing *Track)
	// QueueChanged is called when the queue changes by itself: a song that
	// won't start is passed over.
	QueueChanged(guildID snowflake.ID)
}

// End is how a song came to be over.
type End struct {
	// SkippedBy is who skipped it, if anyone.
	SkippedBy snowflake.ID
	// Replaced is true when another track took its place via Request.Replace.
	Replaced bool
	// Err says why it broke off, if it did.
	Err error
}

// StreamMeta holds live metadata reported by a streaming source, such as
// Icecast/Shoutcast ICY response headers and inline StreamTitle updates.
type StreamMeta struct {
	// Title is the current song or program title reported by the stream
	// (ICY StreamTitle), e.g. "Artist - Track".
	Title string
	// Station is the station or stream name (ICY icy-name), when reported.
	Station string
	// Genre is the stream's genre (ICY icy-genre), when reported.
	Genre string
	// Bitrate is the stream's advertised bitrate in kbps (ICY icy-br), or 0.
	Bitrate int
}

// MetadataEvents is an optional interface that Config.Events may also
// implement to hear live metadata updates for a playing stream, such as a
// radio station's current track changing. Like Events, MetadataChanged is
// never called while the engine holds its own lock.
type MetadataEvents interface {
	MetadataChanged(guildID snowflake.ID, t *Track, meta StreamMeta)
}

// Request is a song asked for.
type Request struct {
	// GuildID is the server to play it in.
	GuildID snowflake.ID
	// ChannelID is the voice channel to play it in. If the engine is in voice
	// in the server already, it stays in its channel: the app decides who may
	// ask for songs there.
	ChannelID snowflake.ID
	// Query is a song's name, or a link. Leave empty when Song is set.
	Query string
	// Song plays a pre-resolved song or live stream directly, skipping search
	// and site lookups (YouTube, SoundCloud, catalogs, yt-dlp). Either
	// Song.Audio.URL (http/https) or Song.Audio.Open must be set. Direct
	// songs are never read from or written to Config.SongCache.
	Song *songs.Song
	// Next puts it at the front of the queue.
	Next bool
	// Replace plays this track right away in place of whatever is currently
	// playing, without leaving voice or disturbing the queue. The replacement
	// stream is opened and verified for its first frame before swapping, so a
	// dead or broken source leaves the current track playing undisturbed.
	// When nothing is playing, Replace behaves like a normal Play. Cannot be
	// combined with Autoplay.
	Replace bool
	// Meta is the Track's.
	Meta any
	// Asked is when it was asked for, which the log counts from. It may be
	// zero.
	Asked time.Time
	// Autoplay marks a song the app chose by itself, like one from Radio
	// when the queue ran out: songs asked for without Next go ahead of it.
	// It plays only in the player already in voice, at once if nothing
	// plays and nothing waits there, and Play never joins voice for it, so
	// a pick found as the music stopped can't bring the bot back: it fails
	// with ErrStopped. Once Play's ctx is done, it neither starts nor goes
	// in line, so the app can call a pick off while it's being found.
	Autoplay bool
}

// Track is a song in a server, playing or waiting its turn.
type Track struct {
	// Meta is the app's own, like who asked for the song and where, from
	// Request.Meta. The engine never looks at it; an app that changes it
	// while others read it keeps it safe itself.
	Meta any

	e           *Engine
	autoplay    bool   // Request.Autoplay's, which never changes
	direct      bool   // created from Request.Song; skips Finder and SongCache
	replace     bool   // Request.Replace's, which never changes
	refreshLink string // authorized lookup link kept in memory for refresh
	// The rest is guarded by e.mu.
	resolved    bool       // true once t.song has been populated
	noCache     bool       // private or account-only audio; never cached on disk
	live        bool       // live stream that can't be sought
	streamMeta  StreamMeta // latest live stream metadata (ICY headers / StreamTitle)
	metaSent    StreamMeta // last metadata delivered to MetadataEvents
	metaPending bool       // streamMeta changed and awaits delivery to MetadataEvents
	metaRunning bool       // single coalescing metadata notifier goroutine is running
	ending      bool       // Skip or Stop is ending this track; Seek and Pause must reject it
	seeking     bool       // an async Seek is opening a replacement stream while stream keeps playing
	seekTarget  time.Duration
	song        songs.Song
	stream      *audio.Stream // started once it plays, or is next in line; cleared once over
	played      time.Duration // final played duration once detached
	skipped     snowflake.ID  // who skipped it, if anyone
	asked       time.Time
	// cover is its cover, found while the song starts, or nil for the
	// song's own.
	cover func() string
	// preparing is closed once its stream has been started, or failed to;
	// nil when that isn't happening. It's started once.
	preparing chan struct{}
	// stopPrep cancels an in-flight getReady for this track, if any (guarded by e.mu).
	stopPrep context.CancelFunc
	// seekGen increments on each Seek (or end) so stale seeks discard their
	// streams; stopSeek cancels an in-flight seek.
	seekGen  uint64
	stopSeek context.CancelFunc
}

// Song is the song: its title, artist, length, link and its own cover. It's
// a copy the caller may change.
func (t *Track) Song() songs.Song {
	t.e.mu.Lock()
	defer t.e.mu.Unlock()
	return owned(t.song)
}

// Live reports whether the track is a live stream without a fixed end.
func (t *Track) Live() bool {
	t.e.mu.Lock()
	defer t.e.mu.Unlock()
	return t.live || t.song.Audio.Live
}

// StreamMeta returns the latest live metadata reported by the stream, such as
// a radio station's current track title (ICY StreamTitle).
func (t *Track) StreamMeta() StreamMeta {
	t.e.mu.Lock()
	defer t.e.mu.Unlock()
	return t.streamMeta
}

// Autoplay reports whether the app chose the song by itself, with
// Request.Autoplay.
func (t *Track) Autoplay() bool { return t.autoplay }

// owned is a copy of song that doesn't share its header map, for callers
// that may change what they're given.
func owned(song songs.Song) songs.Song {
	song.Audio = ownedAudio(song.Audio)
	return song
}

func ownedAudio(a songs.Audio) songs.Audio {
	a.Header = a.Header.Clone()
	return a
}

// Played is how much of the song has played, exact to the frame.
func (t *Track) Played() time.Duration {
	t.e.mu.Lock()
	stream, played, seeking, target := t.stream, t.played, t.seeking, t.seekTarget
	t.e.mu.Unlock()
	if seeking {
		return target
	}
	if stream == nil {
		return played
	}
	return stream.Played()
}

// detachStreamLocked snapshots Played and clears t.stream so finished or
// stopped tracks retained by the app don't keep playback buffers alive.
// e.mu must be held.
func (t *Track) detachStreamLocked() *audio.Stream {
	s := t.stream
	if s != nil {
		t.played = s.Played()
		t.stream = nil
	}
	return s
}

// Cover is the best picture for the song. A YouTube video's own is 4:3 with
// black bars, so a better one is found while the song starts, and waited for
// here if it isn't in yet, for up to a second.
func (t *Track) Cover() string {
	t.e.mu.Lock()
	song, cover := t.song, t.cover
	if cover == nil {
		cover = t.e.coverAheadWith(t.e.lifeLocked(), song)
		t.cover = cover
	}
	t.e.mu.Unlock()
	if cover == nil {
		return song.Thumbnail
	}
	return cover()
}

// player is the music in one server's voice channel.
type player struct {
	channelID snowflake.ID
	joined    chan struct{} // closed once joining has finished
	joinErr   error         // why joining failed; read once joined is closed
	conn      voice.Conn    // nil until joined
	frames    *frames       // what conn plays
	playing   *Track        // nil while quiet
	queue     []*Track      // queue[0] plays next; its stream starts early, so it plays without a gap
	paused    bool
	idle      *time.Timer // leaves once nothing has played for a while
	idleUntil time.Time   // earliest deadline for leaveIfIdle; guards against stale AfterFunc callbacks
	// advancing is true while an advance is at work, and again when another
	// was asked for meanwhile.
	advancing, again bool
	// changed is closed when the queue changes, for an advance waiting for
	// the song next in line, which may not be next anymore; nil while none
	// waits.
	changed chan struct{}
	// replaceGen increments on each Request.Replace so a newer Replace always
	// wins over an older slower one.
	replaceGen uint64
}

// playLocked plays t now, in a player with nothing playing. e.mu must be
// held.
func (p *player) playLocked(t *Track, started func()) {
	p.playing, p.paused = t, false
	p.frames.pause(false)
	p.frames.play(t.stream, started)
	p.stopIdleLocked()
}

// resetIdleLocked schedules the idle leave deadline d from now. e.mu must be held.
func (p *player) resetIdleLocked(d time.Duration) {
	p.idleUntil = time.Now().Add(d)
	if p.idle != nil {
		p.idle.Reset(d)
	}
}

// stopIdleLocked clears the idle leave deadline so even an AfterFunc callback
// already waiting for e.mu won't disconnect the player. e.mu must be held.
func (p *player) stopIdleLocked() {
	p.idleUntil = time.Time{}
	if p.idle != nil {
		p.idle.Stop()
	}
}

// queueChangedLocked wakes an advance waiting for the song next in line.
// e.mu must be held.
func (p *player) queueChangedLocked() {
	if p.changed != nil {
		close(p.changed)
		p.changed = nil
	}
}

// Engine plays music in any number of servers.
type Engine struct {
	ffmpeg   string
	http     *http.Client
	liveHTTP *http.Client // shared Timeout:0 client with ICY support for live streams
	yt       *sources.YouTube
	sc       *sources.SoundCloud
	finder   *sources.Finder
	conns    voice.Manager
	dave     *DAVE
	events   Events
	log      *slog.Logger // nil in tests: see logger
	// guardLinks keeps links handed to ffmpeg off the private network. It's
	// on unless Config.AllowPrivateLinks.
	guardLinks bool
	// searchFor is Config.SearchMemory; zero is searchedFor.
	searchFor time.Duration
	// senderWait is how long senderClosed waits; zero is senderClosedWait.
	senderWait time.Duration
	// metaInterval overrides metaMinInterval in tests; zero is metaMinInterval.
	metaInterval time.Duration
	// songCache keeps played songs' Opus audio on disk when Config.SongCache is set.
	songCache *audio.Cache

	mu       sync.Mutex
	ctx      context.Context // the app's lifetime, from Start: music stops with it
	players  map[snowflake.ID]*player
	turns    map[snowflake.ID]*turnLock     // so joining and leaving a server take turns; pruned when idle
	starting map[snowflake.ID]chan struct{} // in-flight cold starts on idle servers, avoiding duplicate ffmpegs
	// leaving is closed once a server's old voice connection is gone.
	leaving map[snowflake.ID]chan struct{}
	// spare is an ffmpeg started while someone types, for their song.
	spare      *audio.Stream
	spareTimer *time.Timer
	sparing    bool      // a spare is starting
	touched    time.Time // when YouTube's API was last warmed up for someone typing
	started    bool      // Start was called

	// searchMu guards autocomplete, search, radio, and lookahead caches so
	// typing work never contends with gapless handovers on mu.
	searchMu  sync.Mutex
	suggested map[string]suggestion // by link
	searched  map[string]search     // by searchKey
	searching map[string]*searching // searches on their way, by searchKey
	radios    map[string]search     // by video ID
	radioing  map[string]*searching // radios on their way, by video ID
	typing    map[typist]*typing    // each typist's last keystroke
	// lookedAhead is when the early lookups in the last day asked YouTube,
	// and lookingAhead how many are asking now.
	lookedAhead  []time.Time
	lookingAhead int
}

// NewClient returns an HTTP client made for the engine, which the app can
// share. It's a copy of http.DefaultTransport, TLS settings included, that
// keeps connections open between songs and resumes TLS sessions with the
// audio servers. If the app has replaced http.DefaultTransport with a
// transport of its own, say for tracing, the client uses that as it is.
func NewClient() *http.Client {
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return &http.Client{Transport: http.DefaultTransport}
	}
	transport := base.Clone()
	transport.TLSClientConfig = transport.TLSClientConfig.Clone()
	if transport.TLSClientConfig == nil {
		transport.TLSClientConfig = &tls.Config{}
	}
	transport.TLSClientConfig.ClientSessionCache = tls.NewLRUClientSessionCache(64)
	// Go closes connections after 90 s unused by default, and opening one
	// again cost about 0.25 s on the Pi. SoundCloud's pieces come three at a
	// time.
	transport.IdleConnTimeout = 10 * time.Minute
	transport.MaxIdleConns = 32
	transport.MaxIdleConnsPerHost = 8
	return &http.Client{Transport: transport}
}

// New returns an engine. It fails without Config.Voice or Config.DAVE, or
// when it can't find ffmpeg, or yt-dlp (and Bun with it) when they're given.
func New(cfg Config) (*Engine, error) {
	switch {
	case cfg.Voice == nil:
		return nil, errors.New("lullaby: Config.Voice is needed")
	case cfg.DAVE == nil:
		return nil, errors.New("lullaby: Config.DAVE is needed")
	}
	ffmpeg, err := exec.LookPath(cmp.Or(cfg.FFmpeg, "ffmpeg"))
	if err != nil {
		return nil, fmt.Errorf("lullaby: ffmpeg, which every song needs: %w", err)
	}
	if cfg.YTDLP == "" {
		cfg.Bun = ""
	} else {
		if cfg.YTDLP, err = exec.LookPath(cfg.YTDLP); err != nil {
			return nil, fmt.Errorf("lullaby: %w", err)
		}
		if cfg.Bun != "" {
			if cfg.Bun, err = exec.LookPath(cfg.Bun); err != nil {
				return nil, fmt.Errorf("lullaby: %w", err)
			}
		}
	}
	client := cfg.HTTP
	if client == nil {
		client = NewClient()
	}
	if !cfg.AllowPrivateLinks {
		client = netguard.Client(client)
	}
	logger := cmp.Or(cfg.Logger, slog.Default())
	var songCache *audio.Cache
	if cfg.SongCache != "" {
		if songCache, err = audio.OpenCache(cfg.SongCache, cfg.SongCacheSize); err != nil {
			return nil, fmt.Errorf("lullaby: song cache: %w", err)
		}
		songCache.Logger = logger
	}
	events := cfg.Events
	if events == nil {
		events = noEvents{}
	}

	yt := sources.NewYouTube(client, sources.BaseURL, sources.MusicBaseURL)
	yt.Logger = logger
	sc := sources.NewSoundCloud(client, sources.SoundCloudSite, sources.SoundCloudAPI)
	var dl, signedIn *sources.YTDLP
	if cfg.YTDLP != "" {
		dl = sources.NewYTDLP(cfg.YTDLP, cfg.Bun, cfg.Cache)
		if cfg.Cookies != "" {
			signedIn = dl.SignedIn(cfg.Cookies)
		}
	}
	// Songs from these play from YouTube Music, found by name.
	catalogs := []sources.Catalog{
		sources.NewSpotify(client, sources.SpotifySite),
		sources.NewAppleMusic(client, sources.AppleAPI),
		sources.NewDeezer(client, sources.DeezerAPI),
		sources.NewYandexMusic(client, sources.YandexAPI),
	}
	finder := sources.NewFinder(yt, sc, dl, signedIn, catalogs...)
	finder.Logger = logger
	finder.GuardLinks = !cfg.AllowPrivateLinks
	e := &Engine{
		ffmpeg:     ffmpeg,
		http:       client,
		liveHTTP:   audio.NewLiveClient(client),
		yt:         yt,
		sc:         sc,
		finder:     finder,
		conns:      cfg.Voice,
		dave:       cfg.DAVE,
		events:     events,
		log:        logger,
		guardLinks: !cfg.AllowPrivateLinks,
		searchFor:  max(cfg.SearchMemory, 0),
		songCache:  songCache,
		ctx:        context.Background(),
		players:    make(map[snowflake.ID]*player),
		turns:      make(map[snowflake.ID]*turnLock),
		starting:   make(map[snowflake.ID]chan struct{}),
		suggested:  make(map[string]suggestion),
		searched:   make(map[string]search),
		searching:  make(map[string]*searching),
		leaving:    make(map[snowflake.ID]chan struct{}),
	}
	// A Spotify song's search is remembered like anyone's typed one.
	finder.Search = e.search
	if songCache != nil {
		finder.Cached = e.cachedSongMeta
	}
	return e, nil
}

// logger is where the engine logs: Config.Logger, or slog's default for an
// engine made without New, as in tests.
func (e *Engine) logger() *slog.Logger {
	if e.log == nil {
		return slog.Default()
	}
	return e.log
}

// Start warms up the connections to YouTube and finds SoundCloud's API key,
// so the first song doesn't wait for them. ctx is the engine's lifetime: once
// it's done, the engine stops the music in every server and leaves voice,
// without telling Events, and Play fails with ErrStopped. Start can be called
// once; an engine that's never started lives until the program ends.
func (e *Engine) Start(ctx context.Context) error {
	e.mu.Lock()
	if e.started {
		e.mu.Unlock()
		return errors.New("lullaby: Start was called already")
	}
	e.started, e.ctx = true, ctx
	e.mu.Unlock()
	context.AfterFunc(ctx, e.stopAll)
	go func() {
		if err := e.yt.Warm(ctx); err != nil {
			e.logger().Warn("youtube warm-up failed", redact.Attr(err))
		}
	}()
	go func() {
		if err := e.sc.Warm(ctx); err != nil {
			e.logger().Warn("soundcloud warm-up failed", redact.Attr(err))
		}
	}()
	return nil
}

func (e *Engine) life() context.Context {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.lifeLocked()
}

// over reports whether the engine's lifetime is over.
func (e *Engine) over() bool {
	return e.life().Err() != nil
}

// public is err as the app sees it: lullaby's own reasons a song can't play,
// like an answer too big or an address refused, are songs.ErrUnplayable, and
// the links in it are redacted, since they can hold tokens.
func public(err error) error {
	if err == nil {
		return nil
	}
	if (errors.Is(err, audio.ErrTooBig) || errors.Is(err, audio.ErrNotAudio) || errors.Is(err, audio.ErrPermanent) || errors.Is(err, netguard.ErrPrivate)) && !errors.Is(err, songs.ErrUnplayable) {
		err = fmt.Errorf("%w: %w", songs.ErrUnplayable, err)
	}
	return redact.Error(err)
}

// lifeLocked is life for whoever holds e.mu. An engine made without New, as
// in tests, lives until the program ends.
func (e *Engine) lifeLocked() context.Context {
	if e.ctx == nil {
		return context.Background()
	}
	return e.ctx
}

// Play plays a song in a voice channel, or puts it in the queue when one is
// playing already. It returns the song and its place in the queue, or 0 when
// it plays now. It joins the channel, finds the song and starts ffmpeg all at
// once. ctx only bounds the wait: once Play returns, the song plays on until
// it's over or the engine stops, and a lookup or join given up on goes on
// for whoever asks next.
func (e *Engine) Play(ctx context.Context, r Request) (*Track, int, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	if e.life().Err() != nil {
		return nil, 0, fmt.Errorf("%w: the engine's lifetime is over", ErrStopped)
	}
	if r.Autoplay && r.Replace {
		return nil, 0, errors.New("lullaby: Request.Replace cannot be used with Request.Autoplay")
	}
	t := &Track{Meta: r.Meta, e: e, asked: r.Asked, autoplay: r.Autoplay, replace: r.Replace}
	if r.Song != nil {
		song := owned(*r.Song)
		switch {
		case song.Audio.URL == "" && song.Audio.Open == nil:
			return nil, 0, fmt.Errorf("%w: Song needs Audio.URL or Audio.Open", songs.ErrUnplayable)
		case song.Audio.URL != "" && song.Audio.Open != nil:
			return nil, 0, fmt.Errorf("%w: Song cannot set both Audio.URL and Audio.Open", songs.ErrUnplayable)
		case song.Audio.URL != "":
			if err := validateAudioURL(song.Audio.URL); err != nil {
				return nil, 0, public(err)
			}
		}
		t.direct = true
		t.resolved = true
		t.noCache = true
		t.live = song.Audio.Live
		t.song = song
	}
	place, err := e.start(ctx, r.GuildID, r.ChannelID, r.Query, t, r.Next)
	if err != nil {
		return nil, 0, public(err)
	}
	return t, place, nil
}

func validateAudioURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("%w: %w", songs.ErrUnplayable, err)
	}
	if !strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https") {
		return fmt.Errorf("%w: unsupported audio URL scheme %q", songs.ErrUnplayable, u.Scheme)
	}
	if u.Hostname() == "" {
		return fmt.Errorf("%w: audio URL has no host", songs.ErrUnplayable)
	}
	return nil
}

// Playing returns the song playing in a server, if any.
func (e *Engine) Playing(guildID snowflake.ID) (*Track, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	p, ok := e.players[guildID]
	if !ok || p.playing == nil {
		return nil, false
	}
	return p.playing, true
}

// UpNext returns the song next in line in a server and how many come after
// it, if any.
func (e *Engine) UpNext(guildID snowflake.ID) (songs.Song, int, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	p, ok := e.players[guildID]
	if !ok || len(p.queue) == 0 {
		return songs.Song{}, 0, false
	}
	return owned(p.queue[0].song), len(p.queue) - 1, true
}

// Queue returns the songs waiting in a server's queue, the next first. It's
// a copy, and the queue can change as soon as it's returned.
func (e *Engine) Queue(guildID snowflake.ID) []*Track {
	e.mu.Lock()
	defer e.mu.Unlock()
	p, ok := e.players[guildID]
	if !ok {
		return nil
	}
	return slices.Clone(p.queue)
}

// UpNextTrack is UpNext with the song's Track, for its Meta.
func (e *Engine) UpNextTrack(guildID snowflake.ID) (*Track, int, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	p, ok := e.players[guildID]
	if !ok || len(p.queue) == 0 {
		return nil, 0, false
	}
	return p.queue[0], len(p.queue) - 1, true
}

// Remove takes t out of a server's queue before its turn, like a song the
// app chose by itself that's no longer wanted, and reports whether it was
// waiting there. The song after it gets ready in its place. A song that has
// started isn't removed: Skip it or StopSong it instead.
func (e *Engine) Remove(guildID snowflake.ID, t *Track) bool {
	e.mu.Lock()
	p, ok := e.players[guildID]
	if !ok {
		e.mu.Unlock()
		return false
	}
	i := slices.Index(p.queue, t)
	// frames may have taken over with it a moment before moved takes it out
	// of the queue: then it's playing.
	if i < 0 || t.stream != nil && !p.frames.unqueue(t.stream) {
		e.mu.Unlock()
		return false
	}
	p.queue = slices.Delete(p.queue, i, i+1)
	stream := t.detachStreamLocked()
	stopPrep := t.stopPrep
	t.stopPrep = nil
	p.queueChangedLocked()
	e.mu.Unlock()
	if stopPrep != nil {
		stopPrep()
	}
	if stream != nil {
		stream.Close()
	}
	if i == 0 {
		go e.prepare(guildID) // the song next in line now, unless it's ready or on its way
	}
	return true
}

// Channel returns the voice channel the player is in, or on its way to, in
// a server.
func (e *Engine) Channel(guildID snowflake.ID) (snowflake.ID, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	p, ok := e.players[guildID]
	if !ok {
		return 0, false
	}
	return p.channelID, true
}

// Pause pauses t, or lets it go on if it's paused, and reports whether it's
// paused now. ok is false when t isn't playing anymore.
func (e *Engine) Pause(guildID snowflake.ID, t *Track) (paused, ok bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	p, ok := e.players[guildID]
	if !ok || p.playing == nil || p.playing != t || t.ending {
		return false, false
	}
	p.paused = !p.paused
	p.frames.pause(p.paused)
	if p.paused {
		p.resetIdleLocked(MaxPause)
	} else {
		p.stopIdleLocked()
	}
	return p.paused, true
}

// playingTrackLocked reports whether t is still the active, non-ending track
// in guildID's player p while the engine is alive. e.mu must be held.
func (e *Engine) playingTrackLocked(guildID snowflake.ID, p *player, t *Track) bool {
	return e.players[guildID] == p && p.playing == t && !t.ending && e.lifeLocked().Err() == nil
}

// seekCurrentLocked reports whether t is still playing in p at seek generation
// gen while the engine is alive. e.mu must be held.
func (e *Engine) seekCurrentLocked(guildID snowflake.ID, p *player, t *Track, gen uint64) bool {
	return e.playingTrackLocked(guildID, p, t) && t.seekGen == gen
}

// Seek moves the song playing in a server to at (truncated to a 20 ms frame;
// 0 starts it over), keeping the same Track and the next song's prepared
// stream intact, without sending Started or Ended. Like Pause, it only moves t
// while t is playing now, returning ErrNotPlaying otherwise, and ErrCantSeek
// for a negative position, a position at or past the song's length, an
// unknown-length stream sought past 0, or a live stream. A paused song stays
// paused at at (with its pause timeout reset), and Played counts from at
// immediately. From the disk cache it switches before returning; otherwise the
// current stream keeps playing while the replacement opens in the background
// (dropping any in-progress disk cache recording on swap, and keeping playback
// intact with Played restored if the background seek fails).
func (e *Engine) Seek(guildID snowflake.ID, t *Track, at time.Duration) error {
	if t == nil {
		return ErrNotPlaying
	}
	e.mu.Lock()
	life := e.lifeLocked()
	p, ok := e.players[guildID]
	if life.Err() != nil || !ok || p.playing != t || t.ending || p.conn == nil {
		e.mu.Unlock()
		return ErrNotPlaying
	}
	if at < 0 || t.live || t.song.Audio.Live || (at > 0 && t.song.Length <= 0) || (t.song.Length > 0 && at >= t.song.Length) {
		e.mu.Unlock()
		return ErrCantSeek
	}
	at = at.Truncate(audio.Frame)
	if t.stream == nil || p.frames.current() != opus(t.stream) {
		// frames.runOut already moved on to the next song a moment before moved ran.
		e.mu.Unlock()
		return ErrNotPlaying
	}
	prevStop := t.stopSeek
	t.stopSeek = nil
	t.seeking = false
	t.seekGen++
	gen := t.seekGen
	song, noCache, refreshLink := t.song, t.noCache, t.refreshLink
	tryCache := e.songCache != nil && !noCache
	seekCtx, cancel := context.WithTimeout(life, seekTimeout)
	t.stopSeek = cancel
	if p.paused {
		// Extend the pause deadline under the initial lock so an expired
		// leaveIfIdle callback can't disconnect during a synchronous cache scan.
		p.resetIdleLocked(MaxPause)
	}
	if !tryCache {
		t.seeking = true
		t.seekTarget = at
	}
	e.mu.Unlock()

	if prevStop != nil {
		prevStop()
	}

	if tryCache {
		// Open outside e.mu so Cache.mu disk work can't block other guilds or
		// frames.moved; the current stream keeps playing until the first cached
		// frame is verified and swapped in.
		cached, cerr := e.openCachedAt(seekCtx, life, song, false, at)
		if cerr == nil {
			if werr := cached.WaitReady(seekCtx); werr != nil {
				cached.Close()
				cached = nil
				cerr = werr
			}
		}
		switch {
		case cerr == nil:
			cancel()
			e.mu.Lock()
			if !e.seekCurrentLocked(guildID, p, t, gen) {
				stillPlaying := e.playingTrackLocked(guildID, p, t)
				e.mu.Unlock()
				cached.Close()
				if !stillPlaying {
					return ErrNotPlaying
				}
				return nil // superseded by a newer Seek on the same track
			}
			t.stopSeek = nil
			curStream := t.stream
			if curStream == nil || !p.frames.replace(curStream, cached) {
				e.mu.Unlock()
				cached.Close()
				return ErrNotPlaying
			}
			t.stream = cached
			t.seeking = false
			e.mu.Unlock()
			curStream.Close()
			return nil
		case errors.Is(cerr, audio.ErrPastEnd):
			cancel()
			e.mu.Lock()
			if e.seekCurrentLocked(guildID, p, t, gen) {
				t.stopSeek = nil
			}
			e.mu.Unlock()
			return ErrCantSeek
		}
		// Cache miss, evicted, corrupt, or timed out: fall back to async network
		// seek if this seek is still current and still has budget.
		e.mu.Lock()
		if !e.seekCurrentLocked(guildID, p, t, gen) {
			stillPlaying := e.playingTrackLocked(guildID, p, t)
			e.mu.Unlock()
			cancel()
			if !stillPlaying {
				return ErrNotPlaying
			}
			return nil
		}
		if err := seekCtx.Err(); err != nil {
			t.stopSeek = nil
			e.mu.Unlock()
			cancel()
			return err
		}
		t.seeking = true
		t.seekTarget = at
		e.mu.Unlock()
	}

	go e.finishSeek(seekJob{
		ctx:         seekCtx,
		life:        life,
		cancel:      cancel,
		guildID:     guildID,
		p:           p,
		t:           t,
		gen:         gen,
		song:        song,
		direct:      t.direct,
		noCache:     noCache,
		refreshLink: refreshLink,
		at:          at,
	})
	return nil
}

// Skip ends the song playing in a server, and the next one takes over. It
// reports whether a song was playing.
func (e *Engine) Skip(guildID, by snowflake.ID) bool {
	e.mu.Lock()
	p, ok := e.players[guildID]
	if !ok || p.playing == nil || p.playing.ending || p.playing.stream == nil || p.frames.current() != opus(p.playing.stream) {
		e.mu.Unlock()
		return false
	}
	old := p.playing
	old.ending = true
	old.skipped = by
	old.seeking = false
	old.seekGen++
	stopSeek := old.stopSeek
	old.stopSeek = nil
	stream := old.stream
	if p.paused {
		p.paused = false
		p.frames.pause(false)
		p.stopIdleLocked()
	}
	e.mu.Unlock()
	if stopSeek != nil {
		stopSeek()
	}
	// Closed, the song runs out at once, and the next takes over as if it ended.
	stream.Close()
	return true
}
