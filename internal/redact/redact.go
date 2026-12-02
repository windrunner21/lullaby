// Package redact hides what could give access in links before they're logged
// or handed back: query values, which can hold tokens like a private
// SoundCloud song's secret_token or a music server's API key, and passwords.
package redact

import (
	"log/slog"
	"net/url"
	"regexp"
	"strings"
)

var links = regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.-]*://[^\s"'<>]+`)

// Link hides a link's query values and its password, and a private
// SoundCloud song's share token. A YouTube video's ID stays, since it never
// gives access and tells links apart. Returns link without allocating when
// nothing needs redaction.
func Link(link string) string {
	var host string
	hasUserinfo := false
	authStart, hostStart, authEnd := 0, 0, 0
	if schemeIdx := strings.Index(link, "://"); schemeIdx >= 1 && validScheme(link[:schemeIdx]) {
		authStart = schemeIdx + 3
		authEnd = len(link)
		if end := strings.IndexAny(link[authStart:], "/?#"); end >= 0 {
			authEnd = authStart + end
		}
		auth := link[authStart:authEnd]
		hostStart = authStart
		if at := strings.LastIndexByte(auth, '@'); at >= 0 {
			hasUserinfo = true
			hostStart = authStart + at + 1
			auth = auth[at+1:]
		}
		if strings.HasPrefix(auth, "[") {
			host = auth
		} else if col := strings.IndexByte(auth, ':'); col >= 0 {
			host = auth[:col]
		} else {
			host = auth
		}
		host = trimFoldPrefix(trimFoldPrefix(host, "www."), "m.")
	}

	youtube := equalFoldASCII(host, "youtube.com") || equalFoldASCII(host, "music.youtube.com") || equalFoldASCII(host, "youtube-nocookie.com")
	soundcloud := equalFoldASCII(host, "soundcloud.com") || hasFoldSuffix(host, ".soundcloud.com")
	onSoundCloud := equalFoldASCII(host, "on.soundcloud.com")

	qIdx := strings.IndexByte(link, '?')
	pathEnd := len(link)
	if qIdx >= 0 {
		pathEnd = qIdx
	}

	needPath := soundcloud && authEnd < pathEnd && link[authEnd] == '/' && soundCloudPathNeedsMask(link[authEnd+1:pathEnd], onSoundCloud)
	needQuery := qIdx >= 0 && queryNeedsMask(link[qIdx+1:], youtube)

	if !hasUserinfo && !needPath && !needQuery {
		return link
	}

	var b strings.Builder
	b.Grow(len(link) + 8)
	if hasUserinfo {
		b.WriteString(link[:authStart])
		b.WriteString("…@")
		b.WriteString(link[hostStart:authEnd])
	} else {
		b.WriteString(link[:authEnd])
	}
	if needPath {
		b.WriteByte('/')
		writeMaskedSoundCloudPath(&b, link[authEnd+1:pathEnd], onSoundCloud)
	} else {
		b.WriteString(link[authEnd:pathEnd])
	}
	if qIdx >= 0 {
		b.WriteByte('?')
		if needQuery {
			writeMaskedQuery(&b, link[qIdx+1:], youtube)
		} else {
			b.WriteString(link[qIdx+1:])
		}
	}
	return b.String()
}

func soundCloudPathNeedsMask(p string, shortHost bool) bool {
	if p == "" {
		return false
	}
	hasToken := false
	for rest := p; ; {
		seg, next, more := strings.Cut(rest, "/")
		if isShareToken(seg) {
			if seg != "s-…" {
				return true
			}
			hasToken = true
		}
		if !more {
			break
		}
		rest = next
	}
	return shortHost && !hasToken && p != "…"
}

func writeMaskedSoundCloudPath(b *strings.Builder, p string, shortHost bool) {
	// Check whether any segment is an s- token first so on.soundcloud.com
	// links with an explicit s- segment mask only that segment.
	hasToken := false
	for rest := p; ; {
		seg, next, more := strings.Cut(rest, "/")
		if isShareToken(seg) {
			hasToken = true
			break
		}
		if !more {
			break
		}
		rest = next
	}
	if shortHost && !hasToken {
		b.WriteString("…")
		return
	}
	for rest := p; ; {
		seg, next, more := strings.Cut(rest, "/")
		if isShareToken(seg) {
			b.WriteString("s-…")
		} else {
			b.WriteString(seg)
		}
		if !more {
			break
		}
		b.WriteByte('/')
		rest = next
	}
}

func isShareToken(seg string) bool {
	if strings.HasPrefix(seg, "s-") {
		return true
	}
	if strings.IndexByte(seg, '%') < 0 {
		return false
	}
	plain, err := url.PathUnescape(seg)
	return err == nil && strings.HasPrefix(plain, "s-")
}

func queryNeedsMask(raw string, youtube bool) bool {
	q, _, _ := strings.Cut(raw, "#")
	for rest := q; ; {
		part, next, more := strings.Cut(rest, "&")
		if k, v, ok := strings.Cut(part, "="); ok {
			if !(youtube && k == "v" && isVideoID(v)) && v != "…" {
				return true
			}
		}
		if !more {
			break
		}
		rest = next
	}
	return false
}

func writeMaskedQuery(b *strings.Builder, raw string, youtube bool) {
	q, frag, hasFrag := strings.Cut(raw, "#")
	for rest := q; ; {
		part, next, more := strings.Cut(rest, "&")
		if k, v, ok := strings.Cut(part, "="); ok {
			b.WriteString(k)
			b.WriteByte('=')
			if youtube && k == "v" && isVideoID(v) {
				b.WriteString(v)
			} else {
				b.WriteString("…")
			}
		} else {
			b.WriteString(part)
		}
		if !more {
			break
		}
		b.WriteByte('&')
		rest = next
	}
	if hasFrag {
		b.WriteByte('#')
		b.WriteString(frag)
	}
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

func isVideoID(id string) bool {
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

func trimFoldPrefix(s, prefix string) string {
	if len(s) >= len(prefix) && equalFoldASCII(s[:len(prefix)], prefix) {
		return s[len(prefix):]
	}
	return s
}

func hasFoldSuffix(s, suffix string) bool {
	return len(s) >= len(suffix) && equalFoldASCII(s[len(s)-len(suffix):], suffix)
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

// Text hides the query values and passwords of every link in s.
func Text(s string) string {
	if !strings.Contains(s, "://") {
		return s
	}
	return links.ReplaceAllStringFunc(s, func(m string) string {
		// Punctuation after a link, like the colon in "link: 404", isn't
		// the link's.
		link := strings.TrimRight(m, ".,:;)]}")
		return Link(link) + m[len(link):]
	})
}

// Error is err with the links in its message redacted. errors.Is and
// errors.As still see err.
func Error(err error) error {
	if err == nil {
		return nil
	}
	if msg := Text(err.Error()); msg != err.Error() {
		return redacted{msg, err}
	}
	return err
}

type redacted struct {
	msg string
	err error
}

func (r redacted) Error() string { return r.msg }
func (r redacted) Unwrap() error { return r.err }

// Attr is err for a log, as "err", with the links in it redacted lazily when
// the log record is actually emitted.
func Attr(err error) slog.Attr {
	if err == nil {
		return slog.String("err", "")
	}
	return slog.Any("err", lazyAttr{err})
}

type lazyAttr struct{ err error }

func (a lazyAttr) LogValue() slog.Value {
	return slog.StringValue(Text(a.err.Error()))
}
