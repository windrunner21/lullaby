package sources

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/windrunner21/lullaby/songs"
)

// fakeLookup answers every lookup with the same song or error.
type fakeLookup struct {
	song  songs.Song
	err   error
	asked []string
}

func (f *fakeLookup) Lookup(_ context.Context, s string) (songs.Song, error) {
	f.asked = append(f.asked, s)
	return f.song, f.err
}

func TestFind(t *testing.T) {
	fast := songs.Song{Title: "from the fast path"}
	backup := songs.Song{Title: "from yt-dlp"}
	broken := fmt.Errorf("x: %w", songs.ErrNoAudio)
	tests := []struct {
		name    string
		link    string
		fastErr error
		want    string
		yt, sc  []string // what the fast paths were asked
		dl      []string // what yt-dlp was asked
	}{
		{"YouTube", "https://youtu.be/LDY_XyxBu8A", nil,
			"from the fast path", []string{"LDY_XyxBu8A"}, nil, nil},
		{"YouTube breaks", "https://youtu.be/LDY_XyxBu8A", broken,
			"from yt-dlp", []string{"LDY_XyxBu8A"}, nil, []string{"https://www.youtube.com/watch?v=LDY_XyxBu8A"}},
		{"YouTube video gone", "https://youtu.be/LDY_XyxBu8A", fmt.Errorf("x: %w", songs.ErrUnplayable),
			"", []string{"LDY_XyxBu8A"}, nil, nil},
		{"YouTube's bot check", "https://youtu.be/LDY_XyxBu8A", fmt.Errorf("x: %w", songs.ErrBotCheck),
			"", []string{"LDY_XyxBu8A"}, nil, nil},
		{"SoundCloud", "https://soundcloud.com/someone/a-song", nil,
			"from the fast path", nil, []string{"https://soundcloud.com/someone/a-song"}, nil},
		{"SoundCloud breaks", "https://soundcloud.com/someone/a-song", broken,
			"from yt-dlp", nil, []string{"https://soundcloud.com/someone/a-song"}, []string{"https://soundcloud.com/someone/a-song"}},
		{"SoundCloud playlist", "https://soundcloud.com/someone/sets/an-album", fmt.Errorf("x: %w", songs.ErrPlaylist),
			"", nil, []string{"https://soundcloud.com/someone/sets/an-album"}, nil},
		{"another site", "https://bandcamp.com/a-song", nil,
			"from yt-dlp", nil, nil, []string{"https://bandcamp.com/a-song"}},
	}
	for _, tt := range tests {
		song := fast
		if tt.fastErr != nil {
			song = songs.Song{}
		}
		yt := &fakeLookup{song: song, err: tt.fastErr}
		sc := &fakeLookup{song: song, err: tt.fastErr}
		dl := &fakeLookup{song: backup}
		f := &Finder{youtube: yt, soundcloud: sc, ytdlp: dl}

		got, err := f.Find(context.Background(), tt.link)
		if got.Title != tt.want {
			t.Errorf("%s: got %q (err %v), want %q", tt.name, got.Title, err, tt.want)
		}
		if !slices.Equal(yt.asked, tt.yt) || !slices.Equal(sc.asked, tt.sc) || !slices.Equal(dl.asked, tt.dl) {
			t.Errorf("%s: asked YouTube %q, SoundCloud %q and yt-dlp %q; want %q, %q and %q", tt.name, yt.asked, sc.asked, dl.asked, tt.yt, tt.sc, tt.dl)
		}
	}
}

func TestFindWithoutYTDLP(t *testing.T) {
	broken := fmt.Errorf("youtube: %w", songs.ErrNoAudio)
	f := &Finder{youtube: &fakeLookup{err: broken}}
	if _, err := f.Find(context.Background(), "https://bandcamp.com/a-song"); !errors.Is(err, songs.ErrNoYTDLP) {
		t.Errorf("another site without yt-dlp: %v, want ErrNoYTDLP", err)
	}
	if _, err := f.Find(context.Background(), "https://youtu.be/LDY_XyxBu8A"); !errors.Is(err, songs.ErrNoAudio) {
		t.Errorf("YouTube failing without yt-dlp: %v, want the fast path's own error", err)
	}
	if f := NewFinder(nil, nil, nil, nil); f.ytdlp != nil || f.signedIn != nil {
		t.Error("NewFinder without yt-dlp kept a nil *YTDLP, which would crash when used")
	}
}

func TestFindSignsIn(t *testing.T) {
	works := songs.Song{Title: "Snooze", Audio: songs.Audio{URL: "a"}}
	yt := &fakeLookup{err: fmt.Errorf("youtube: %w", songs.ErrBotCheck)}
	dl := &fakeLookup{song: works}
	signedIn := &fakeLookup{song: works}
	f := &Finder{youtube: yt, ytdlp: dl, signedIn: signedIn}

	song, err := f.Find(context.Background(), "https://youtu.be/LDY_XyxBu8A")
	if err != nil || song.Title != "Snooze" {
		t.Fatalf("Find = %q, %v; want it from the spare account", song.Title, err)
	}
	if !slices.Equal(signedIn.asked, []string{"https://www.youtube.com/watch?v=LDY_XyxBu8A"}) || len(dl.asked) != 0 {
		t.Errorf("signed in for %q, signed out for %q; want only signed in", signedIn.asked, dl.asked)
	}

	// For a while, songs go straight to the account, without asking the
	// fast path to be turned down again.
	f.Find(context.Background(), "https://youtu.be/MX7FSAnRPug")
	if len(yt.asked) != 1 || len(signedIn.asked) != 2 {
		t.Errorf("asked the fast path %d times and the account %d, want 1 and 2", len(yt.asked), len(signedIn.asked))
	}
	// Then the fast path gets another try.
	f.checked = time.Now().Add(-botCheckFor - time.Minute)
	yt.err = nil
	yt.song = songs.Song{Title: "from the fast path"}
	if song, _ := f.Find(context.Background(), "https://youtu.be/9bZkp7q19f0"); song.Title != "from the fast path" {
		t.Errorf("after %v, got %q, want the fast path again", botCheckFor, song.Title)
	}

	// Cookies opened in a browser again stop working: that's the bot check
	// for the person who asked, and a warning in the log.
	f.checked = time.Now()
	signedIn.err = fmt.Errorf("yt-dlp: %w", errOldCookies)
	if _, err := f.Find(context.Background(), "https://youtu.be/kJQP7kiw5Fk"); !errors.Is(err, songs.ErrBotCheck) {
		t.Errorf("with old cookies: %v, want ErrBotCheck", err)
	}

	// Without an account, the bot check is the answer, and nothing is asked.
	f = &Finder{youtube: &fakeLookup{err: fmt.Errorf("youtube: %w", songs.ErrBotCheck)}, ytdlp: dl}
	if _, err := f.Find(context.Background(), "https://youtu.be/LDY_XyxBu8A"); !errors.Is(err, songs.ErrBotCheck) || len(dl.asked) != 0 {
		t.Errorf("without an account: %v, and yt-dlp asked %q; want ErrBotCheck and nothing", err, dl.asked)
	}
}

func TestFindRemembers(t *testing.T) {
	works := songs.Song{Title: "Snooze", Audio: songs.Audio{URL: "a", Expires: time.Now().Add(6 * time.Hour)}}
	yt := &fakeLookup{song: works}
	f := &Finder{youtube: yt}

	for _, link := range []string{"https://youtu.be/LDY_XyxBu8A", "https://www.youtube.com/watch?v=LDY_XyxBu8A&t=42s"} {
		if song, err := f.Find(context.Background(), link); err != nil || song.Title != "Snooze" {
			t.Fatalf("Find(%s) = %v, %v", link, song.Title, err)
		}
	}
	if len(yt.asked) != 1 {
		t.Errorf("asked YouTube %d times for one song by two links, want once", len(yt.asked))
	}

	// A link close to stopping isn't reused, so the song can play to its end.
	f.kept["https://www.youtube.com/watch?v=LDY_XyxBu8A"] = keptSong{
		song:  songs.Song{Audio: songs.Audio{URL: "expiring", Expires: time.Now().Add(keepFor / 2)}},
		until: time.Now().Add(-keepFor / 2),
	}
	f.Find(context.Background(), "https://youtu.be/LDY_XyxBu8A")
	if len(yt.asked) != 2 {
		t.Errorf("reused a link with %v left", keepFor/2)
	}

	// A song whose link doesn't say when it stops isn't remembered.
	sc := &fakeLookup{song: songs.Song{Title: "A Song", Audio: songs.Audio{URL: "b"}}}
	f.soundcloud = sc
	for range 2 {
		f.Find(context.Background(), "https://soundcloud.com/someone/a-song")
	}
	if len(sc.asked) != 2 {
		t.Errorf("asked SoundCloud %d times, want each time", len(sc.asked))
	}
}

// slowLookup answers once release is closed, and counts what it's asked.
type slowLookup struct {
	release chan struct{}
	mu      sync.Mutex
	asked   int
}

func (l *slowLookup) Lookup(context.Context, string) (songs.Song, error) {
	l.mu.Lock()
	l.asked++
	l.mu.Unlock()
	<-l.release
	return songs.Song{Title: "Snooze", Audio: songs.Audio{URL: "a", Expires: time.Now().Add(6 * time.Hour)}}, nil
}

func TestFindSharesLookups(t *testing.T) {
	yt := &slowLookup{release: make(chan struct{})}
	f := &Finder{youtube: yt}
	// Someone pastes a link, the Finder starts looking it up while they type, and
	// they press Enter before it's back. Another asker gives up meanwhile.
	quitter, quit := context.WithCancel(context.Background())
	results := make(chan error, 3)
	for _, ctx := range []context.Context{context.Background(), quitter, context.Background()} {
		go func() {
			_, err := f.Find(ctx, "https://youtu.be/LDY_XyxBu8A")
			results <- err
		}()
	}
	time.Sleep(50 * time.Millisecond)
	quit()
	if err := <-results; !errors.Is(err, context.Canceled) {
		t.Errorf("the one who gave up got %v, want context.Canceled", err)
	}
	close(yt.release)
	for range 2 {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	if yt.asked != 1 {
		t.Errorf("looked one song up %d times at once, want once", yt.asked)
	}
}

func TestFindYouTubePages(t *testing.T) {
	dl := &fakeLookup{}
	f := &Finder{ytdlp: dl}
	for _, link := range []string{
		"https://www.youtube.com/playlist?list=PLx0sYbCqOb8TBPRdmBHs5Iftvv9TPboYG",
		"https://music.youtube.com/playlist?list=OLAK5uy_example",
		"https://www.youtube.com/@SZA",
		"https://m.youtube.com/channel/UCxyz",
	} {
		if _, err := f.Find(context.Background(), link); !errors.Is(err, songs.ErrPlaylist) {
			t.Errorf("%s: %v, want ErrPlaylist", link, err)
		}
	}
	// yt-dlp would look up every video on them, one after another.
	if len(dl.asked) != 0 {
		t.Errorf("sent %q to yt-dlp", dl.asked)
	}
}

func TestFast(t *testing.T) {
	f := &Finder{catalogs: []Catalog{NewSpotify(nil, SpotifySite)}}
	for link, want := range map[string]bool{
		"https://youtu.be/LDY_XyxBu8A":                          true,
		"https://soundcloud.com/someone/a-song":                 true,
		"https://open.spotify.com/track/4iZ4pt7kvcaH6Yo8UoZ4s2": true,
		"https://youtu.be/LDY_Xy":                               false, // still being typed
		"https://vimeo.com/76979871":                            false, // yt-dlp's
	} {
		if got := f.Fast(link); got != want {
			t.Errorf("Fast(%s) = %v, want %v", link, got, want)
		}
	}
}

func TestFindGivesUpWhenCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	yt := &fakeLookup{err: context.Canceled}
	dl := &fakeLookup{}
	f := &Finder{youtube: yt, ytdlp: dl}
	if _, err := f.Find(ctx, "https://youtu.be/LDY_XyxBu8A"); !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want context.Canceled", err)
	}
	if len(dl.asked) != 0 {
		t.Errorf("tried yt-dlp after being canceled")
	}
}

func TestFindFresh(t *testing.T) {
	yt := &fakeLookup{song: songs.Song{Title: "Snooze", Audio: songs.Audio{URL: "old", Expires: time.Now().Add(6 * time.Hour)}}}
	f := &Finder{youtube: yt}
	link := "https://youtu.be/LDY_XyxBu8A"

	got, err := f.Find(context.Background(), link)
	if err != nil || got.Audio.URL != "old" {
		t.Fatalf("Find = %q, %v; want old", got.Audio.URL, err)
	}
	yt.song.Audio.URL = "fresh"
	got, _, err = f.FindFresh(context.Background(), context.Background(), link, "old")
	if err != nil || got.Audio.URL != "fresh" {
		t.Fatalf("FindFresh = %q, %v; want fresh", got.Audio.URL, err)
	}
	if len(yt.asked) != 2 {
		t.Fatalf("asked YouTube %d times, want 2", len(yt.asked))
	}
	// Another caller refreshing the same stale URL reuses the fresh one already kept.
	got, _, err = f.FindFresh(context.Background(), context.Background(), link, "old")
	if err != nil || got.Audio.URL != "fresh" || len(yt.asked) != 2 {
		t.Errorf("second FindFresh(old) = %q (%v), asked %d times; want cached fresh", got.Audio.URL, err, len(yt.asked))
	}
}

func TestFinderCachedAndKey(t *testing.T) {
	yt := &fakeLookup{song: songs.Song{
		ID:    "aaaaaaaaaaa",
		Link:  songs.WatchLink("aaaaaaaaaaa"),
		Title: "Live",
		Audio: songs.Audio{URL: "live-url", Expires: time.Now().Add(6 * time.Hour)},
	}}
	f := &Finder{youtube: yt}
	canonical := songs.WatchLink("aaaaaaaaaaa")
	if got := f.Key("https://youtu.be/aaaaaaaaaaa?si=abc"); got != canonical {
		t.Fatalf("Key = %q, want %q", got, canonical)
	}
	f.Cached = func(key string) (songs.Song, bool) {
		if key == canonical {
			return songs.Song{ID: "aaaaaaaaaaa", Link: canonical, Title: "From Disk"}, true
		}
		return songs.Song{}, false
	}

	got, err := f.Find(context.Background(), "https://youtu.be/aaaaaaaaaaa")
	if err != nil || got.Title != "From Disk" || len(yt.asked) != 0 {
		t.Fatalf("Find = %+v (%v), asked %d; want From Disk without asking YouTube", got, err, len(yt.asked))
	}
	// FindLive bypasses Cached and fetches live without evicting valid kept entries.
	got, _, err = f.FindLive(context.Background(), context.Background(), canonical)
	if err != nil || got.Audio.URL != "live-url" || len(yt.asked) != 1 {
		t.Fatalf("FindLive = %+v (%v), asked %d; want live-url", got, err, len(yt.asked))
	}
	// A second FindLive reuses the live kept entry instead of evicting it.
	got, _, err = f.FindLive(context.Background(), context.Background(), canonical)
	if err != nil || got.Audio.URL != "live-url" || len(yt.asked) != 1 {
		t.Fatalf("second FindLive = %+v (%v), asked %d; want cached live-url", got, err, len(yt.asked))
	}
	// FindFresh evicts staleURL and fetches a new live URL.
	yt.song.Audio.URL = "live-url-2"
	got, _, err = f.FindFresh(context.Background(), context.Background(), canonical, "live-url")
	if err != nil || got.Audio.URL != "live-url-2" || len(yt.asked) != 2 {
		t.Fatalf("FindFresh = %+v (%v), asked %d; want live-url-2", got, err, len(yt.asked))
	}
}

func TestFinderFindFreshSharedCancelDoesNotAbortOtherWaiter(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	yt := &funcLookup{fn: func(ctx context.Context, _ string) (songs.Song, error) {
		if calls.Add(1) == 1 {
			close(entered)
		}
		select {
		case <-release:
			return songs.Song{ID: "aaaaaaaaaaa", Audio: songs.Audio{URL: "fresh", Expires: time.Now().Add(6 * time.Hour)}}, nil
		case <-ctx.Done():
			return songs.Song{}, ctx.Err()
		}
	}}
	f := &Finder{youtube: yt}
	link := songs.WatchLink("aaaaaaaaaaa")

	c1, cancel1 := context.WithCancel(context.Background())
	err1 := make(chan error, 1)
	go func() {
		_, _, err := f.FindFresh(c1, context.Background(), link, "")
		err1 <- err
	}()
	<-entered

	res2 := make(chan songs.Song, 1)
	err2 := make(chan error, 1)
	go func() {
		s, _, err := f.FindFresh(context.Background(), context.Background(), link, "")
		res2 <- s
		err2 <- err
	}()
	time.Sleep(10 * time.Millisecond)
	cancel1()
	if err := <-err1; !errors.Is(err, context.Canceled) {
		t.Fatalf("first waiter = %v, want context.Canceled", err)
	}
	close(release)
	if err := <-err2; err != nil {
		t.Fatalf("second waiter failed after first canceled: %v", err)
	}
	if s := <-res2; s.Audio.URL != "fresh" {
		t.Errorf("second waiter URL = %q, want fresh", s.Audio.URL)
	}
	if n := calls.Load(); n != 1 {
		t.Errorf("lookup called %d times, want 1 shared call", n)
	}
}

type funcLookup struct {
	fn func(context.Context, string) (songs.Song, error)
}

func (f *funcLookup) Lookup(ctx context.Context, link string) (songs.Song, error) {
	return f.fn(ctx, link)
}

func TestFinderCatalogCachedStillKeptInMemory(t *testing.T) {
	cat := &countingCatalog{track: Track{Link: "https://open.spotify.com/track/123", Title: "Snooze", Artists: []string{"SZA"}, Length: 202 * time.Second}}
	music := &fakeSearch{found: []songs.Song{{ID: "LDY_XyxBu8A", Link: songs.WatchLink("LDY_XyxBu8A"), Title: "Snooze", Artist: "SZA", Length: 202 * time.Second}}}
	yt := &fakeLookup{}
	f := &Finder{youtube: yt, music: music, catalogs: []Catalog{cat}}
	f.Cached = func(key string) (songs.Song, bool) {
		if key == songs.WatchLink("LDY_XyxBu8A") {
			return songs.Song{ID: "LDY_XyxBu8A", Link: key, Title: "Snooze", Length: 202 * time.Second}, true
		}
		return songs.Song{}, false
	}

	for range 2 {
		s, err := f.Find(context.Background(), "https://open.spotify.com/track/123?si=abc")
		if err != nil {
			t.Fatal(err)
		}
		if s.ID != "LDY_XyxBu8A" || s.Title != "Snooze" {
			t.Fatalf("got %+v", s)
		}
	}
	if cat.calls != 1 {
		t.Errorf("catalog called %d times across 2 plays, want 1", cat.calls)
	}
	if len(yt.asked) != 0 {
		t.Errorf("YouTube asked %d times, want 0", len(yt.asked))
	}
}

type countingCatalog struct {
	track Track
	calls int
}

func (*countingCatalog) Owns(link string) bool { return strings.Contains(link, "open.spotify.com") }
func (*countingCatalog) Key(link string) (string, bool) {
	if strings.Contains(link, "/track/123") {
		return "spotify:123", true
	}
	return "", false
}
func (c *countingCatalog) Track(context.Context, string) (Track, error) {
	c.calls++
	return c.track, nil
}

func TestFinderFindLiveEmptyURLDoesNotRecurse(t *testing.T) {
	var calls atomic.Int32
	sc := &funcLookup{fn: func(context.Context, string) (songs.Song, error) {
		calls.Add(1)
		return songs.Song{Title: "Empty"}, nil
	}}
	f := &Finder{soundcloud: sc}
	link := "https://soundcloud.com/someone/empty"
	if _, _, err := f.FindLive(context.Background(), context.Background(), link); !errors.Is(err, songs.ErrNoAudio) {
		t.Fatalf("FindLive(empty URL) = %v, want ErrNoAudio", err)
	}
	if _, _, err := f.FindFresh(context.Background(), context.Background(), link, ""); !errors.Is(err, songs.ErrNoAudio) {
		t.Fatalf("FindFresh(empty URL) = %v, want ErrNoAudio", err)
	}
	if n := calls.Load(); n != 2 {
		t.Errorf("lookup called %d times, want 2 (1 each, no retry loop)", n)
	}
}

func TestFinderSignedInNotCacheableAndPeek(t *testing.T) {
	yt := &fakeLookup{err: songs.ErrBotCheck}
	signedIn := &fakeLookup{song: songs.Song{
		ID:    "LDY_XyxBu8A",
		Link:  songs.WatchLink("LDY_XyxBu8A"),
		Title: "Account Only",
		Audio: songs.Audio{URL: "https://audio.invalid/a", Expires: time.Now().Add(6 * time.Hour)},
	}}
	f := &Finder{youtube: yt, signedIn: signedIn}
	link := songs.WatchLink("LDY_XyxBu8A")
	_, cacheable, err := f.FindTrack(context.Background(), link)
	if err != nil {
		t.Fatal(err)
	}
	if cacheable {
		t.Error("signedIn YouTube result should not be cacheable")
	}
	// Remembered private song must remain non-cacheable and hidden from Peek.
	_, cacheable, err = f.FindTrack(context.Background(), link)
	if err != nil || cacheable {
		t.Errorf("second FindTrack = cacheable %v (%v), want false", cacheable, err)
	}
	if _, ok := f.Peek(link); ok {
		t.Error("Peek exposed a private signed-in song")
	}

	// Non-private song is cacheable and visible via Peek.
	pub := &Finder{youtube: &fakeLookup{song: songs.Song{
		ID:    "aaaaaaaaaaa",
		Link:  songs.WatchLink("aaaaaaaaaaa"),
		Title: "Public",
		Audio: songs.Audio{URL: "https://audio.invalid/p", Expires: time.Now().Add(6 * time.Hour)},
	}}}
	_, cacheable, err = pub.FindTrack(context.Background(), songs.WatchLink("aaaaaaaaaaa"))
	if err != nil || !cacheable {
		t.Fatalf("public FindTrack = cacheable %v (%v), want true", cacheable, err)
	}
	if got, ok := pub.Peek(songs.WatchLink("aaaaaaaaaaa")); !ok || got.ID != "aaaaaaaaaaa" {
		t.Errorf("Peek(public) = %+v, %v", got, ok)
	}
}

func TestFinderPrivateFallbackAuthHeadersAndShortLinkLogs(t *testing.T) {
	t.Run("private SoundCloud keeps private across yt-dlp fallback", func(t *testing.T) {
		var srvURL string
		privTrack := strings.Replace(soundcloudTrack, `"policy": "ALLOW"`, `"policy": "ALLOW", "sharing": "private"`, 1)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.URL.Path == "/":
				io.WriteString(w, `<html><script crossorigin src="`+srvURL+`/a.js"></script></html>`)
			case r.URL.Path == "/a.js":
				io.WriteString(w, `client_id:"abcdefghijklmnopqrstuvwxyz012345"`)
			case r.URL.Path == "/resolve":
				io.WriteString(w, strings.ReplaceAll(privTrack, "SERVER", srvURL))
			case strings.HasPrefix(r.URL.Path, "/media/"):
				http.Error(w, "upstream error", http.StatusInternalServerError)
			}
		}))
		defer srv.Close()
		srvURL = srv.URL

		sc := NewSoundCloud(srv.Client(), srvURL, srvURL)
		dl := &fakeLookup{song: songs.Song{
			Link:  "https://soundcloud.com/someone/a-song",
			Title: "Private",
			Audio: songs.Audio{URL: "https://audio.invalid/a", Expires: time.Now().Add(6 * time.Hour)},
		}}
		f := &Finder{soundcloud: sc, ytdlp: dl}
		_, cacheable, err := f.FindTrack(context.Background(), "https://soundcloud.com/someone/a-song")
		if err != nil {
			t.Fatal(err)
		}
		if cacheable {
			t.Error("private SoundCloud track became cacheable after yt-dlp fallback")
		}
	})

	t.Run("generic yt-dlp with auth headers is not cacheable", func(t *testing.T) {
		for _, hdr := range []http.Header{
			{"Authorization": {"Bearer secret"}},
			{"Cookie": {"session=secret"}},
		} {
			dl := &fakeLookup{song: songs.Song{
				Link:  "https://music.invalid/track",
				Title: "Auth",
				Audio: songs.Audio{URL: "https://audio.invalid/a", Header: hdr, Expires: time.Now().Add(6 * time.Hour)},
			}}
			f := &Finder{ytdlp: dl}
			_, cacheable, err := f.FindTrack(context.Background(), "https://music.invalid/track")
			if err != nil {
				t.Fatal(err)
			}
			if cacheable {
				t.Errorf("yt-dlp result with %v header was marked cacheable", hdr)
			}
		}
	})

	t.Run("on.soundcloud.com short path is redacted in fallback logs", func(t *testing.T) {
		var log bytes.Buffer
		f := &Finder{
			Logger:     slog.New(slog.NewTextHandler(&log, nil)),
			soundcloud: &fakeLookup{err: errors.New(`Get "https://on.soundcloud.com/OpaqueSecretPath": timeout`)},
			ytdlp: &fakeLookup{song: songs.Song{
				Link:  "https://soundcloud.com/someone/secret",
				Title: "Secret",
				Audio: songs.Audio{URL: "https://audio.invalid/a"},
			}},
		}
		_, cacheable, err := f.FindTrack(context.Background(), "https://on.soundcloud.com/OpaqueSecretPath")
		if err != nil {
			t.Fatal(err)
		}
		if cacheable {
			t.Error("on.soundcloud.com yt-dlp fallback was marked cacheable")
		}
		if strings.Contains(log.String(), "OpaqueSecretPath") {
			t.Errorf("fallback log leaked short link path: %s", log.String())
		}
	})
}

func TestYTDLPConcurrencyCap(t *testing.T) {
	var inFlight, peak atomic.Int32
	release := make(chan struct{})
	y := NewYTDLP("yt-dlp", "", "")
	y.run = func(ctx context.Context, _ string, _ ...string) ([]byte, error) {
		cur := inFlight.Add(1)
		for {
			old := peak.Load()
			if cur <= old || peak.CompareAndSwap(old, cur) {
				break
			}
		}
		defer inFlight.Add(-1)
		select {
		case <-release:
			return []byte(`{"title":"ok","url":"https://audio.invalid/a","protocol":"https","duration":2}`), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	errs := make(chan error, maxYTDLP+2)
	for i := range maxYTDLP + 1 {
		go func() {
			_, err := y.Lookup(context.Background(), fmt.Sprintf("https://example.invalid/%d", i))
			errs <- err
		}()
	}
	// Wait until all maxYTDLP slots are busy.
	for deadline := time.Now().Add(2 * time.Second); inFlight.Load() < maxYTDLP; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			close(release)
			t.Fatalf("only %d in flight, want %d", inFlight.Load(), maxYTDLP)
		}
	}
	// Another caller with a short context cancels cleanly while waiting for a slot.
	cctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := y.Lookup(cctx, "https://example.invalid/impatient"); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("impatient Lookup = %v, want DeadlineExceeded", err)
	}
	close(release)
	for range maxYTDLP + 1 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	if p := peak.Load(); p > maxYTDLP {
		t.Errorf("peak concurrent yt-dlp = %d, exceeds cap %d", p, maxYTDLP)
	}
}

func TestFinderKeptEvictsFractionInsteadOfClear(t *testing.T) {
	f := &Finder{}
	now := time.Now()
	for i := range maxKept {
		f.keep(fmt.Sprintf("k%d", i), songs.Song{
			Audio: songs.Audio{URL: "u", Expires: now.Add(time.Duration(2+i) * time.Hour)},
		}, false)
	}
	// Adding one more past maxKept evicts ~10% oldest, keeping the newest ~90%.
	f.keep("newest", songs.Song{Audio: songs.Audio{URL: "u", Expires: now.Add(999 * time.Hour)}}, false)
	f.mu.Lock()
	gotLen := len(f.kept)
	_, hasOldest := f.kept["k0"]
	_, hasHot := f.kept[fmt.Sprintf("k%d", maxKept-1)]
	f.mu.Unlock()
	if hasOldest || !hasHot || gotLen < maxKept-maxKept/5 {
		t.Errorf("kept after overflow: len=%d hasOldest=%v hasHot=%v; want ~10%% oldest evicted", gotLen, hasOldest, hasHot)
	}
}
