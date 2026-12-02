package lullaby

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/windrunner21/lullaby/songs"
)

// cover asks for a bigger copy of a YouTube Music cover than the 120 px one
// search results link to, replacing =w<digits>-h<digits> without regex overhead.
func cover(link string) string {
	const prefix = "=w"
	search, written := 0, 0
	var b strings.Builder
	for {
		i := strings.Index(link[search:], prefix)
		if i < 0 {
			break
		}
		start := search + i
		p := start + len(prefix)
		wStart := p
		for p < len(link) && link[p] >= '0' && link[p] <= '9' {
			p++
		}
		if p == wStart || p+2 >= len(link) || link[p] != '-' || link[p+1] != 'h' {
			search = start + len(prefix)
			continue
		}
		p += 2
		hStart := p
		for p < len(link) && link[p] >= '0' && link[p] <= '9' {
			p++
		}
		if p == hStart {
			search = start + len(prefix)
			continue
		}
		if written == 0 {
			b.Grow(len(link) + 8)
		}
		b.WriteString(link[written:start])
		b.WriteString("=w544-h544")
		written, search = p, p
	}
	if written == 0 {
		return link
	}
	b.WriteString(link[written:])
	return b.String()
}

// thumbnails is where YouTube keeps its videos' thumbnails.
var thumbnails = "https://i.ytimg.com/vi/"

// coverAhead starts finding the cover for a YouTube video, whose own
// thumbnail is 4:3 with black bars, so it's ready by the time the song plays.
// It returns nil when the song's own cover will do.
func (e *Engine) coverAhead(song songs.Song) func() string {
	return e.coverAheadWith(e.life(), song)
}

// coverAheadWith is coverAhead using an already-acquired engine lifetime context,
// safe to call while holding e.mu.
func (e *Engine) coverAheadWith(life context.Context, song songs.Song) func() string {
	if song.ID == "" || !strings.HasPrefix(song.Thumbnail, thumbnails) ||
		strings.HasSuffix(song.Thumbnail, "/maxresdefault.jpg") ||
		strings.HasSuffix(song.Thumbnail, "/mqdefault.jpg") {
		return nil
	}
	found := make(chan string, 1)
	go func() { found <- e.videoCover(life, song.ID) }()
	return sync.OnceValue(func() string { return <-found })
}

// videoCover finds the best picture for a YouTube video that isn't on
// YouTube Music: its HD thumbnail, which most videos have, or else the small
// one that all do. Both are 16:9 without the black bars of the 4:3 ones.
func (e *Engine) videoCover(ctx context.Context, id string) string {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	hd := thumbnails + id + "/maxresdefault.jpg"
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, hd, nil)
	if err == nil {
		if resp, err := e.http.Do(req); err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return hd
			}
		}
	}
	return thumbnails + id + "/mqdefault.jpg"
}
