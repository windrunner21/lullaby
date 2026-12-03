package lullaby

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/url"
	"strings"
	"time"

	"github.com/windrunner21/lullaby/internal/audio"
	"github.com/windrunner21/lullaby/internal/redact"
	"github.com/windrunner21/lullaby/songs"
)

// cachedSong is the metadata written at the start of a cached song file.
// Audio links and headers are left out: they expire and may hold tokens.
type cachedSong struct {
	ID        string        `json:"id,omitempty"`
	Link      string        `json:"link,omitempty"`
	Title     string        `json:"title,omitempty"`
	Artist    string        `json:"artist,omitempty"`
	Length    time.Duration `json:"length,omitempty"`
	Thumbnail string        `json:"thumbnail,omitempty"`
}

func (c cachedSong) song() songs.Song {
	return songs.Song{
		ID:        c.ID,
		Link:      c.Link,
		Title:     c.Title,
		Artist:    c.Artist,
		Length:    c.Length,
		Thumbnail: c.Thumbnail,
	}
}

func (e *Engine) cacheKey(link string) string {
	if e.finder != nil {
		return e.finder.Key(link)
	}
	if id, ok := songs.YouTubeID(link); ok {
		return songs.WatchLink(id)
	}
	return link
}

// queryIsPrivate reports whether a requested link carries credentials or a
// private access/share token, so its audio isn't cached or served from disk
// under a broader permalink.
func (e *Engine) queryIsPrivate(query string) bool {
	if !isLink(query) {
		return false
	}
	if songs.IsSoundCloud(query) {
		u, err := url.Parse(query)
		if err != nil {
			return true
		}
		if u.User != nil || u.Query().Has("secret_token") {
			return true
		}
		if strings.EqualFold(u.Hostname(), "on.soundcloud.com") {
			// Public vs private short links are distinguished after unshortening.
			return false
		}
		pathOnly := query
		if i := strings.IndexByte(pathOnly, '?'); i >= 0 {
			pathOnly = pathOnly[:i]
		}
		return redact.Link(pathOnly) != pathOnly
	}
	if _, ok := songs.YouTubeID(query); ok {
		return false
	}
	if e.finder != nil && e.finder.Fast(query) {
		// Public catalog links (Spotify, Apple Music, Deezer, Yandex Music)
		// resolve to a public YouTube ID; ?si= is only tracking.
		u, err := url.Parse(query)
		return err != nil || u.User != nil
	}
	return redact.Link(query) != query
}

// cleanPrivateLink strips userinfo, query parameters, fragments, and SoundCloud
// share-token path segments from a private song's display link so Track.Song().Link
// never exposes access credentials.
func cleanPrivateLink(raw string) string {
	if raw == "" {
		return ""
	}
	if id, ok := songs.YouTubeID(raw); ok {
		return songs.WatchLink(id)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	if strings.EqualFold(u.Hostname(), "on.soundcloud.com") {
		// For a private short share, the opaque path itself grants access.
		return ""
	}
	u.User = nil
	u.RawQuery = ""
	u.Fragment = ""
	if songs.IsSoundCloud(raw) {
		parts := strings.Split(u.Path, "/")
		kept := parts[:0]
		for _, part := range parts {
			if plain, err := url.PathUnescape(part); err == nil && strings.HasPrefix(plain, "s-") {
				continue
			}
			kept = append(kept, part)
		}
		u.Path = strings.Join(kept, "/")
		u.RawPath = ""
	}
	return u.String()
}

// hasCached reports whether link's audio is on disk without touching the
// filesystem.
func (e *Engine) hasCached(link string) bool {
	if e.songCache == nil || link == "" || e.queryIsPrivate(link) {
		return false
	}
	return e.songCache.Has(e.cacheKey(link))
}

// cachedSongMeta returns the saved metadata for canonical key from the disk
// cache, dropping corrupt or inconsistent entries using an inode-safe drop.
func (e *Engine) cachedSongMeta(key string) (songs.Song, bool) {
	if e.songCache == nil || key == "" {
		return songs.Song{}, false
	}
	raw, drop, ok := e.songCache.Meta(key)
	if !ok {
		return songs.Song{}, false
	}
	var m cachedSong
	if err := json.Unmarshal(raw, &m); err != nil || m.Link == "" || e.cacheKey(m.Link) != key || (m.ID != "" && songs.WatchLink(m.ID) != key) {
		drop()
		return songs.Song{}, false
	}
	return m.song(), true
}

// willHitCache reports whether Play for song/query is already known to have
// its audio on disk, so playNow doesn't start an ffmpeg it won't use.
func (e *Engine) willHitCache(t *Track, query string) bool {
	if e.songCache == nil || t.noCache || e.queryIsPrivate(query) {
		return false
	}
	if t.song.Link != "" {
		return e.hasCached(lookupLink(t.song))
	}
	if isLink(query) {
		if e.hasCached(query) {
			return true
		}
		if e.finder != nil {
			if kept, ok := e.finder.Peek(query); ok {
				return e.hasCached(lookupLink(kept))
			}
		}
		return false
	}
	if found, ok := e.recallSearch(searchKey(query)); ok && len(found) > 0 {
		return e.hasCached(found[0].Link)
	}
	return false
}

// openCachedAt opens song's encoded Opus frames straight from disk starting at
// offset at, if cached. wait bounds the initial scan; life bounds the returned
// stream.
func (e *Engine) openCachedAt(wait, life context.Context, song songs.Song, noCache bool, at time.Duration) (*audio.Stream, error) {
	if e.songCache == nil || noCache {
		return nil, audio.ErrNotCached
	}
	link := lookupLink(song)
	if link == "" || redact.Link(link) != link {
		return nil, audio.ErrNotCached
	}
	s, err := e.songCache.OpenStreamAt(wait, life, e.cacheKey(link), at)
	if err == nil {
		e.logger().Debug("playing song from disk cache", slog.String("song", song.Title))
	}
	return s, err
}

// startRecord reserves song for asynchronous recording to the disk cache
// without touching disk yet. It returns nil when caching is off, the song came
// from a private/credential-bearing link, or the song's length is unknown or
// too long to cache.
func (e *Engine) startRecord(song songs.Song, noCache bool) *audio.Recorder {
	if e.songCache == nil || noCache || song.Length <= 0 {
		return nil
	}
	link := lookupLink(song)
	if link == "" || redact.Link(link) != link {
		return nil
	}
	thumb := song.Thumbnail
	if thumb != "" && redact.Link(thumb) != thumb {
		thumb = ""
	}
	raw, err := json.Marshal(cachedSong{
		ID:        song.ID,
		Link:      link,
		Title:     song.Title,
		Artist:    song.Artist,
		Length:    song.Length,
		Thumbnail: thumb,
	})
	if err != nil {
		return nil
	}
	rec, err := e.songCache.Record(e.cacheKey(link), raw, song.Length)
	if err != nil {
		e.logger().Debug("song cache record failed", slog.String("song", song.Title), redact.Attr(err))
		return nil
	}
	return rec
}
