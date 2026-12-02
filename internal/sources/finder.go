// Package sources finds songs and their audio for lullaby: YouTube asked as
// its iPhone app does, YouTube Music's search, SoundCloud, yt-dlp as the
// backup, and Spotify, Apple Music, Deezer and Yandex Music songs matched on
// YouTube Music by name.
package sources

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/windrunner21/lullaby/internal/netguard"
	"github.com/windrunner21/lullaby/internal/redact"
	"github.com/windrunner21/lullaby/songs"
)

const (
	// keepFor is how much of a link's life is left when Finder stops reusing
	// it, so a song found from memory still plays to its end.
	keepFor = time.Hour
	// cachedKeepFor is how long a catalog-to-YouTube mapping resolved from the
	// disk cache is remembered in memory so repeat catalog links don't re-scrape.
	cachedKeepFor = 6 * time.Hour
	// maxKept is how many found songs Finder remembers.
	maxKept = 500
	// botCheckFor is how long YouTube links go straight to the spare account
	// after a bot check, before the fast path is tried again.
	botCheckFor = 15 * time.Minute
)

// searcher searches YouTube Music.
type searcher interface {
	Search(ctx context.Context, query string) ([]songs.Song, error)
}

// lookup finds the song at a link, or with an ID.
type lookup interface {
	Lookup(ctx context.Context, link string) (songs.Song, error)
}

type privateLookup interface {
	lookupPrivate(ctx context.Context, link string) (songs.Song, bool, error)
}

// Finder looks songs up the fast way first, on YouTube and SoundCloud, and
// falls back to yt-dlp, which also knows every other site.
type Finder struct {
	// Logger is where it logs. Nil is slog.Default().
	Logger *slog.Logger
	// GuardLinks refuses other sites' links on the bot host's own network
	// before yt-dlp fetches them.
	GuardLinks bool
	// Search, if set, is how catalogs' songs are searched for on YouTube
	// Music, like through the engine's searches, which are shared and
	// remembered. Nil asks YouTube Music each time.
	Search func(ctx context.Context, query string) ([]songs.Song, error)
	// Cached, if set, returns a song's metadata when its audio is already
	// cached on disk under canonical key, so Find skips asking the site.
	// FindFresh ignores it so an evicted song can still be fetched live.
	Cached func(key string) (songs.Song, bool)

	youtube    lookup // by video ID
	soundcloud lookup
	ytdlp      lookup
	signedIn   lookup // yt-dlp signed in to a spare YouTube account, or nil
	music      searcher
	catalogs   []Catalog

	mu sync.Mutex
	// kept remembers found songs by link while their links still work, so
	// a song played again doesn't wait for a lookup or ask the site again.
	kept map[string]keptSong
	// finding are the lookups on their way, by link, so a song asked for
	// twice at once, like while it's typed and again on Enter, is looked up
	// once.
	finding map[string]*finding
	// checked is when YouTube last made a bot check.
	checked time.Time
}

type keptSong struct {
	song    songs.Song
	until   time.Time
	private bool
}

// finding is a lookup on its way, which everyone asking for the same song
// waits for.
type finding struct {
	done     chan struct{}
	ahead    bool // only the fast ways, for FindAhead
	useCache bool // whether this lookup was allowed to use disk metadata
	private  bool // whether credentials/cookies/private token were used
	song     songs.Song
	err      error
}

// errAhead is a lookup FindAhead leaves for when the song is asked for.
var errAhead = errors.New("left for when it's asked for")

// NewFinder returns a Finder that uses yt for YouTube links, sc for
// SoundCloud links and dl for the rest, and for either when the fast way
// fails. dl is nil when yt-dlp isn't installed. signedIn is yt-dlp signed in
// to a spare YouTube account, for bot checks, or nil without one. The
// catalogs' links play the same songs from YouTube Music.
func NewFinder(yt *YouTube, sc *SoundCloud, dl, signedIn *YTDLP, catalogs ...Catalog) *Finder {
	f := &Finder{youtube: yt, soundcloud: sc, music: yt, catalogs: catalogs}
	if dl != nil {
		f.ytdlp = dl
	}
	if signedIn != nil {
		f.signedIn = signedIn
	}
	return f
}

// Find looks up the song at link, or remembers it from before. If the same
// song is being looked up already, it waits for that lookup, which runs with
// the first asker's ctx.
func (f *Finder) Find(ctx context.Context, link string) (songs.Song, error) {
	song, _, err := f.lookup(ctx, ctx, link, false, true)
	return song, err
}

// FindTrack is Find and also reports whether the resolved song is eligible for
// the shared disk cache (false for private SoundCloud links or signed-in
// YouTube fallbacks).
func (f *Finder) FindTrack(ctx context.Context, link string) (song songs.Song, cacheable bool, err error) {
	song, private, err := f.lookup(ctx, ctx, link, false, true)
	return song, !private, err
}

// FindLive looks up a live audio URL for link, skipping the disk cache without
// evicting any valid live entry already kept in memory. The shared lookup runs
// under life while the caller stops waiting when wait ends.
func (f *Finder) FindLive(wait, life context.Context, link string) (song songs.Song, cacheable bool, err error) {
	song, private, err := f.lookup(wait, life, link, false, false)
	return song, !private, err
}

// FindFresh looks up the song at link, forgetting any remembered copy whose
// audio URL is staleURL and bypassing Cached, for when a link expires mid-song.
// The shared lookup runs under life so one canceled waiter can't abort another's.
func (f *Finder) FindFresh(wait, life context.Context, link, staleURL string) (song songs.Song, cacheable bool, err error) {
	key := f.Key(link)
	f.mu.Lock()
	if e, ok := f.kept[key]; ok && (staleURL == "" || e.song.Audio.URL == staleURL) {
		delete(f.kept, key)
	}
	f.mu.Unlock()
	song, private, err := f.lookup(wait, life, link, false, false)
	return song, !private, err
}

// Knows reports whether the song at link is remembered, so finding it asks
// nobody.
func (f *Finder) Knows(link string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, _, ok := f.recallLocked(f.Key(link), true)
	return ok
}

// Peek returns a remembered non-private song for link without asking any site
// or touching disk, e.g. so playNow can detect cached catalog tracks.
func (f *Finder) Peek(link string) (songs.Song, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	song, private, ok := f.recallLocked(f.Key(link), true)
	if !ok || private {
		return songs.Song{}, false
	}
	return song, true
}

// FindAhead looks up the song at link while someone is still choosing it, so
// Find finds it ready. It only takes the fast ways, never yt-dlp, and leaves
// YouTube alone during a bot check: a lookup nobody ends
// up asking for mustn't cost seconds, or tie up the spare account.
func (f *Finder) FindAhead(ctx context.Context, link string) {
	if f.Fast(link) {
		f.lookup(ctx, ctx, link, true, true)
	}
}

func (f *Finder) lookup(wait, life context.Context, link string, ahead, useCache bool) (songs.Song, bool, error) {
	key := f.Key(link)
	f.mu.Lock()
	if song, private, ok := f.recallLocked(key, useCache); ok {
		f.mu.Unlock()
		return song, private, nil
	}
	f.mu.Unlock()
	if useCache && f.Cached != nil {
		if song, ok := f.Cached(key); ok {
			return song, false, nil
		}
	}
	if err := wait.Err(); err != nil {
		return songs.Song{}, false, err
	}
	f.mu.Lock()
	if song, private, ok := f.recallLocked(key, useCache); ok {
		f.mu.Unlock()
		return song, private, nil
	}
	w, ok := f.finding[key]
	if !ok {
		w = &finding{done: make(chan struct{}), ahead: ahead, useCache: useCache}
		if f.finding == nil {
			f.finding = make(map[string]*finding)
		}
		f.finding[key] = w
		go func() {
			w.song, w.private, w.err = f.find(life, link, ahead, useCache)
			if w.err == nil {
				f.keep(key, w.song, w.private)
			}
			f.mu.Lock()
			delete(f.finding, key)
			f.mu.Unlock()
			close(w.done)
		}()
	}
	f.mu.Unlock()
	select {
	case <-w.done:
		if w.err != nil && w.ahead && !ahead {
			return f.lookup(wait, life, link, false, useCache) // ahead, only the fast ways were tried
		}
		if w.err == nil && !useCache && w.song.Audio.URL == "" {
			if w.useCache {
				return f.lookup(wait, life, link, false, false) // joined an earlier cached-only lookup
			}
			return songs.Song{}, false, fmt.Errorf("%s: %w", link, songs.ErrNoAudio)
		}
		return w.song, w.private, w.err
	case <-wait.Done():
		return songs.Song{}, false, wait.Err()
	}
}

// Fast reports whether link goes to one of the fast ways, not to yt-dlp: a
// YouTube video, SoundCloud, or a catalog like Spotify. Those are cheap to
// look up ahead of time, while someone is still typing.
func (f *Finder) Fast(link string) bool {
	if _, ok := songs.YouTubeID(link); ok || songs.IsSoundCloud(link) {
		return true
	}
	for _, c := range f.catalogs {
		if c.Owns(link) {
			return true
		}
	}
	return false
}

// find looks the song at link up. ahead, it only takes the fast ways.
// private is true when cookies, credentials or a private share token were used.
func (f *Finder) find(ctx context.Context, link string, ahead, useCache bool) (songs.Song, bool, error) {
	if id, ok := songs.YouTubeID(link); ok {
		checked := f.botChecked()
		switch {
		case checked && ahead:
			return songs.Song{}, false, errAhead
		case checked && f.signedIn != nil:
			song, err := f.asSignedIn(ctx, songs.WatchLink(id))
			return song, true, err
		}
		song, err := f.youtube.Lookup(ctx, id)
		if errors.Is(err, songs.ErrBotCheck) {
			f.mu.Lock()
			f.checked = time.Now()
			f.mu.Unlock()
			if f.signedIn != nil && !ahead {
				logger(f.Logger).Info("youtube made a bot check, so the spare account signs in for a while", slog.String("link", songs.WatchLink(id)))
				song, err := f.asSignedIn(ctx, songs.WatchLink(id))
				return song, true, err
			}
		}
		if ahead {
			return song, false, err
		}
		song, err = f.orBackup(ctx, song, err, "youtube", songs.WatchLink(id))
		return song, err == nil && hasAuthHeader(song.Audio.Header), err
	}
	if songs.IsYouTube(link) {
		// A playlist, a channel, or another page that isn't one video. yt-dlp
		// would look up every video on it, which is how the bot check starts.
		return songs.Song{}, false, fmt.Errorf("youtube %s: %w", link, songs.ErrPlaylist)
	}
	if songs.IsSoundCloud(link) {
		var song songs.Song
		var private bool
		var err error
		if pl, ok := f.soundcloud.(privateLookup); ok {
			song, private, err = pl.lookupPrivate(ctx, link)
		} else {
			song, err = f.soundcloud.Lookup(ctx, link)
			private = isPrivateSoundCloudLink(link)
		}
		if ahead {
			return song, private, err
		}
		if err != nil {
			song, err = f.orBackup(ctx, song, err, "soundcloud", link)
			if err == nil && (host(link) == "on.soundcloud.com" || isPrivateSoundCloudLink(link) || isPrivateSoundCloudLink(song.Link) || hasAuthHeader(song.Audio.Header)) {
				private = true
			}
		}
		return song, private, err
	}
	for _, c := range f.catalogs {
		if c.Owns(link) {
			return f.byName(ctx, c, link, ahead, useCache)
		}
	}
	if ahead {
		return songs.Song{}, false, errAhead
	}
	if f.ytdlp == nil {
		return songs.Song{}, false, fmt.Errorf("%s: %w", link, songs.ErrNoYTDLP)
	}
	if f.GuardLinks {
		if err := netguard.CheckLink(ctx, link); err != nil {
			return songs.Song{}, false, fmt.Errorf("%w: %w", songs.ErrUnplayable, err)
		}
	}
	song, err := f.ytdlp.Lookup(ctx, link)
	private := err == nil && (hasAuthHeader(song.Audio.Header) || redact.Link(link) != link || redact.Link(song.Link) != song.Link)
	return song, private, err
}

// Key is how the song at link is remembered: the same for every link to it,
// like youtu.be and youtube.com links, or two shares of a Spotify song.
func (f *Finder) Key(link string) string {
	if id, ok := songs.YouTubeID(link); ok {
		return songs.WatchLink(id)
	}
	for _, c := range f.catalogs {
		if c.Owns(link) {
			if key, ok := c.Key(link); ok {
				return key
			}
			break
		}
	}
	return link
}

// botChecked reports whether YouTube made a bot check within botCheckFor.
func (f *Finder) botChecked() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return time.Since(f.checked) < botCheckFor
}

// asSignedIn asks yt-dlp for a YouTube song, signed in to the spare account.
func (f *Finder) asSignedIn(ctx context.Context, link string) (songs.Song, error) {
	song, err := f.signedIn.Lookup(ctx, link)
	if errors.Is(err, errOldCookies) {
		logger(f.Logger).Warn("the spare YouTube account's cookies stopped working: export them again, as lullaby's README says")
		return songs.Song{}, fmt.Errorf("%w: %w", songs.ErrBotCheck, err)
	}
	return song, err
}

// recallLocked returns a remembered song if it is still valid for this lookup.
// When useCache is false, disk-backed entries without a live audio URL are
// skipped. f.mu must be held.
func (f *Finder) recallLocked(key string, useCache bool) (songs.Song, bool, bool) {
	e, ok := f.kept[key]
	if !ok || !time.Now().Before(e.until) {
		return songs.Song{}, false, false
	}
	if !useCache && e.song.Audio.URL == "" {
		return songs.Song{}, false, false
	}
	return e.song, e.private, true
}

// keep remembers a found song while its link is fresh, or for cachedKeepFor
// when it's a non-private catalog match backed by the disk cache.
func (f *Finder) keep(key string, song songs.Song, private bool) {
	var until time.Time
	switch {
	case song.Audio.URL != "":
		if time.Until(song.Audio.Expires) < keepFor {
			return
		}
		until = song.Audio.Expires.Add(-keepFor)
	case song.ID != "" && !private:
		until = time.Now().Add(cachedKeepFor)
	default:
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.kept == nil {
		f.kept = make(map[string]keptSong)
	}
	now := time.Now()
	if len(f.kept) >= maxKept {
		for k, e := range f.kept {
			if !now.Before(e.until) {
				delete(f.kept, k)
			}
		}
	}
	if over := len(f.kept) - maxKept + 1; over > 0 {
		type entry struct {
			key   string
			until time.Time
		}
		entries := make([]entry, 0, len(f.kept))
		for k, e := range f.kept {
			entries = append(entries, entry{k, e.until})
		}
		slices.SortFunc(entries, func(a, b entry) int {
			return a.until.Compare(b.until)
		})
		for _, item := range entries[:min(over+maxKept/10, len(entries))] {
			delete(f.kept, item.key)
		}
	}
	f.kept[key] = keptSong{song: song, until: until, private: private}
}

// orBackup returns what the fast way found, or asks yt-dlp when it failed.
// yt-dlp can't play a song the site says is gone either, and would only take
// a few more seconds to say so. Nor can it get past YouTube's bot check from
// the same address, and its requests would only keep the check going.
func (f *Finder) orBackup(ctx context.Context, song songs.Song, err error, site, link string) (songs.Song, error) {
	if err == nil || errors.Is(err, songs.ErrUnplayable) || errors.Is(err, songs.ErrPlaylist) || errors.Is(err, songs.ErrBotCheck) || ctx.Err() != nil || f.ytdlp == nil {
		return song, err
	}
	if errors.Is(err, netguard.ErrPrivate) {
		// yt-dlp would follow the same link where it was refused.
		return song, fmt.Errorf("%w: %w", songs.ErrUnplayable, err)
	}
	logger(f.Logger).Warn(site+" fast path failed, trying yt-dlp", slog.String("link", logLink(link)), redact.Attr(err))
	return f.ytdlp.Lookup(ctx, link)
}

func logLink(link string) string {
	if host(link) == "on.soundcloud.com" {
		return "https://on.soundcloud.com/…"
	}
	return redact.Link(link)
}

func hasAuthHeader(h http.Header) bool {
	for k := range h {
		switch strings.ToLower(k) {
		case "authorization", "cookie", "proxy-authorization", "x-api-key", "api-key", "x-auth-token":
			return true
		}
	}
	return false
}
