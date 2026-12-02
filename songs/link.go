package songs

import (
	"net/url"
	"strings"
)

// YouTubeID returns the video ID in a YouTube link, like youtube.com/watch?v=ID,
// youtu.be/ID, music.youtube.com/watch?v=ID or youtube.com/shorts/ID.
func YouTubeID(link string) (string, bool) {
	link = strings.TrimSpace(link)
	if len(link) < 11 {
		return "", false
	}
	rest := link
	if i := strings.Index(rest, "://"); i >= 0 {
		if !validScheme(rest[:i]) {
			return "", false
		}
		rest = rest[i+3:]
	}
	authEnd := strings.IndexAny(rest, "/?#")
	var auth, tail string
	if authEnd < 0 {
		auth = rest
	} else {
		auth, tail = rest[:authEnd], rest[authEnd:]
	}
	if hasControlOrSpace(auth) {
		return "", false
	}
	if at := strings.LastIndexByte(auth, '@'); at >= 0 {
		auth = auth[at+1:]
	}
	if strings.HasPrefix(auth, "[") {
		return "", false // IPv6 literal is never a YouTube hostname
	}
	if col := strings.IndexByte(auth, ':'); col >= 0 {
		auth = auth[:col]
	}
	host := trimFoldPrefix(trimFoldPrefix(auth, "www."), "m.")

	var pathPart, queryPart string
	if tail != "" {
		if hash := strings.IndexByte(tail, '#'); hash >= 0 {
			tail = tail[:hash]
		}
		if q := strings.IndexByte(tail, '?'); q >= 0 {
			pathPart, queryPart = tail[:q], tail[q+1:]
		} else {
			pathPart = tail
		}
	}
	p := strings.Trim(pathPart, "/")
	seg0, after0, hasMore := strings.Cut(p, "/")

	var id string
	switch {
	case equalFoldASCII(host, "youtu.be"):
		id = unescapePathSeg(seg0)
	case equalFoldASCII(host, "youtube.com"), equalFoldASCII(host, "music.youtube.com"), equalFoldASCII(host, "youtube-nocookie.com"):
		switch {
		case !hasMore && seg0 == "watch":
			id = queryParam(queryPart, "v")
		case hasMore && (seg0 == "shorts" || seg0 == "live" || seg0 == "embed"):
			seg1, _, _ := strings.Cut(after0, "/")
			id = unescapePathSeg(seg1)
		}
	default:
		return "", false
	}
	if !validID(id) {
		return "", false
	}
	return id, true
}

// IsYouTube reports whether link is YouTube's: a video, or anything else
// there, like a playlist or a channel.
func IsYouTube(link string) bool {
	h := trimFoldPrefix(trimFoldPrefix(extractHost(link), "www."), "m.")
	return equalFoldASCII(h, "youtube.com") || equalFoldASCII(h, "music.youtube.com") ||
		equalFoldASCII(h, "youtu.be") || equalFoldASCII(h, "youtube-nocookie.com")
}

// WatchLink is the link to the YouTube video with the given ID.
func WatchLink(id string) string {
	return "https://www.youtube.com/watch?v=" + id
}

// validID reports whether id looks like a YouTube video ID: 11 letters,
// digits, dashes and underscores.
func validID(id string) bool {
	if len(id) != 11 {
		return false
	}
	for i := range len(id) {
		b := id[i]
		if !((b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '-' || b == '_') {
			return false
		}
	}
	return true
}

// IsSoundCloud reports whether link is a SoundCloud link, short ones included.
func IsSoundCloud(link string) bool {
	h := trimFoldPrefix(extractHost(link), "www.")
	return equalFoldASCII(h, "soundcloud.com") || equalFoldASCII(h, "m.soundcloud.com") || equalFoldASCII(h, "on.soundcloud.com")
}

// extractHost returns the hostname slice of a schemed URL without allocating,
// or empty when link has no valid scheme://authority.
func extractHost(link string) string {
	link = strings.TrimSpace(link)
	i := strings.Index(link, "://")
	if i < 1 || !validScheme(link[:i]) {
		return ""
	}
	rest := link[i+3:]
	if end := strings.IndexAny(rest, "/?#"); end >= 0 {
		rest = rest[:end]
	}
	if hasControlOrSpace(rest) {
		return ""
	}
	if at := strings.LastIndexByte(rest, '@'); at >= 0 {
		rest = rest[at+1:]
	}
	if strings.HasPrefix(rest, "[") {
		if end := strings.IndexByte(rest, ']'); end > 0 {
			return rest[1:end]
		}
		return ""
	}
	if col := strings.IndexByte(rest, ':'); col >= 0 {
		rest = rest[:col]
	}
	return rest
}

func validScheme(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := range len(s) {
		b := s[i]
		letter := (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
		if i == 0 {
			if !letter {
				return false
			}
			continue
		}
		if !letter && !(b >= '0' && b <= '9') && b != '+' && b != '-' && b != '.' {
			return false
		}
	}
	return true
}

func hasControlOrSpace(s string) bool {
	for i := range len(s) {
		if s[i] <= ' ' || s[i] == 0x7f {
			return true
		}
	}
	return false
}

func trimFoldPrefix(s, prefix string) string {
	if len(s) >= len(prefix) && equalFoldASCII(s[:len(prefix)], prefix) {
		return s[len(prefix):]
	}
	return s
}

func equalFoldASCII(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range len(a) {
		ca, cb := a[i], b[i]
		if ca >= 'A' && ca <= 'Z' {
			ca += 'a' - 'A'
		}
		if cb >= 'A' && cb <= 'Z' {
			cb += 'a' - 'A'
		}
		if ca != cb {
			return false
		}
	}
	return true
}

func unescapePathSeg(seg string) string {
	if strings.IndexByte(seg, '%') < 0 {
		return seg
	}
	if u, err := url.PathUnescape(seg); err == nil {
		return u
	}
	return ""
}

func queryParam(rawQuery, name string) string {
	for rest := rawQuery; rest != ""; {
		var part string
		part, rest, _ = strings.Cut(rest, "&")
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		if strings.IndexByte(k, '%') >= 0 || strings.IndexByte(k, '+') >= 0 {
			var err error
			if k, err = url.QueryUnescape(k); err != nil {
				continue
			}
		}
		if k != name {
			continue
		}
		if strings.IndexByte(v, '%') >= 0 || strings.IndexByte(v, '+') >= 0 {
			if u, err := url.QueryUnescape(v); err == nil {
				return u
			}
			return ""
		}
		return v
	}
	return ""
}
