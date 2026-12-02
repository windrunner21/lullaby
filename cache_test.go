package lullaby

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/windrunner21/lullaby/internal/audio"
	"github.com/windrunner21/lullaby/songs"
)

func drainOpus(t *testing.T, s *audio.Stream) ([][]byte, error) {
	t.Helper()
	var frames [][]byte
	for {
		f, err := s.ProvideOpusFrame()
		if err == io.EOF {
			<-s.Done()
			s.Close()
			s.WaitCommit()
			return frames, s.Err()
		}
		if err != nil {
			t.Fatal(err)
		}
		if f == nil {
			time.Sleep(time.Millisecond)
			continue
		}
		frames = append(frames, f)
	}
}

func countingEncoder(t *testing.T) (path, runsFile string) {
	t.Helper()
	path = silentEncoder(t)
	runsFile = path + ".runs"
	script := "#!/bin/sh\necho x >> \"$0.runs\"\ncat > /dev/null && exec cat \"$0.ogg\"\n"
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return path, runsFile
}

func countRuns(t *testing.T, runsFile string) int {
	t.Helper()
	b, err := os.ReadFile(runsFile)
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return bytes.Count(b, []byte{'\n'})
}

func cachedEngine(t *testing.T, client *http.Client, encoder, cacheDir string, cacheSize int64) *Engine {
	t.Helper()
	e, err := New(Config{
		Voice:             quietManager(),
		DAVE:              NewDAVE(),
		HTTP:              client,
		AllowPrivateLinks: true,
		FFmpeg:            encoder,
		SongCache:         cacheDir,
		SongCacheSize:     cacheSize,
		Logger:            slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.Stop(1) })
	return e
}

func TestSongCachePlaysFromDiskWithoutYouTube(t *testing.T) {
	cacheDir := t.TempDir()
	encoder, runsFile := countingEncoder(t)

	var playerCalls, audioCalls atomic.Int32
	online := &http.Client{Transport: fakeTransport(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/youtubei/v1/player":
			playerCalls.Add(1)
			return answer200(`{"playabilityStatus":{"status":"OK"},"videoDetails":{"title":"Snooze","author":"SZA","lengthSeconds":"2"},"streamingData":{"expiresInSeconds":"21600","adaptiveFormats":[{"mimeType":"audio/mp4","bitrate":128000,"url":"https://audio.invalid/a"}]}}`), nil
		case "/a":
			audioCalls.Add(1)
			return answer200("fake-audio-bytes"), nil
		}
		return answer200(`{}`), nil
	})}

	// First play fetches from YouTube, encodes through ffmpeg, and saves Opus frames to disk.
	e1 := cachedEngine(t, online, encoder, cacheDir, 10<<20)
	t1, _, err := e1.Play(context.Background(), Request{GuildID: 1, ChannelID: 100, Query: songs.WatchLink("aaaaaaaaaaa")})
	if err != nil {
		t.Fatal(err)
	}
	wantFrames, serr := drainOpus(t, t1.stream)
	if serr != nil {
		t.Fatalf("first play stream.Err() = %v", serr)
	}
	if len(wantFrames) != 100 {
		t.Fatalf("first play got %d frames, want 100", len(wantFrames))
	}
	if playerCalls.Load() != 1 || audioCalls.Load() != 1 || countRuns(t, runsFile) != 1 {
		t.Fatalf("first play: player=%d audio=%d ffmpeg=%d, want 1/1/1", playerCalls.Load(), audioCalls.Load(), countRuns(t, runsFile))
	}
	e1.Stop(1)

	// Second engine (simulating a bot restart) with an offline transport that
	// refuses every HTTP request: playing a youtu.be link for the same video
	// must play straight from disk without asking YouTube or running ffmpeg.
	var offlineCalls atomic.Int32
	offline := &http.Client{Transport: fakeTransport(func(r *http.Request) (*http.Response, error) {
		offlineCalls.Add(1)
		return nil, errors.New("unexpected network request: " + r.URL.String())
	})}
	e2 := cachedEngine(t, offline, encoder, cacheDir, 10<<20)
	t2, _, err := e2.Play(context.Background(), Request{GuildID: 1, ChannelID: 100, Query: "https://youtu.be/aaaaaaaaaaa?si=share"})
	if err != nil {
		t.Fatalf("cached replay failed: %v", err)
	}
	gotFrames, serr := drainOpus(t, t2.stream)
	if serr != nil {
		t.Fatalf("cached replay stream.Err() = %v", serr)
	}
	if len(gotFrames) != len(wantFrames) {
		t.Fatalf("cached replay got %d frames, want %d", len(gotFrames), len(wantFrames))
	}
	for i := range wantFrames {
		if !bytes.Equal(gotFrames[i], wantFrames[i]) {
			t.Fatalf("frame %d differed after replay from cache", i)
		}
	}
	gotSong := t2.Song()
	if gotSong.ID != "aaaaaaaaaaa" || gotSong.Title != "Snooze" || gotSong.Artist != "SZA" || gotSong.Length != 2*time.Second {
		t.Errorf("cached Song() = %+v, want Snooze by SZA (2s)", gotSong)
	}
	if offlineCalls.Load() != 0 {
		t.Errorf("cached replay made %d HTTP requests, want 0", offlineCalls.Load())
	}
	if n := countRuns(t, runsFile); n != 1 {
		t.Errorf("ffmpeg ran %d times total, want 1 (none on cache hit)", n)
	}
}

func TestSongCacheDoesNotSaveSkippedOrRemovedSong(t *testing.T) {
	t.Run("stopped mid-stream", func(t *testing.T) {
		cacheDir := t.TempDir()
		blockEnc := filepath.Join(t.TempDir(), "block")
		if err := os.WriteFile(blockEnc, []byte("#!/bin/sh\nexec sleep 30\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		client := &http.Client{Transport: fakeTransport(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/youtubei/v1/player" {
				return answer200(`{"playabilityStatus":{"status":"OK"},"videoDetails":{"title":"Skipped","lengthSeconds":"2"},"streamingData":{"expiresInSeconds":"21600","adaptiveFormats":[{"mimeType":"audio/mp4","bitrate":128000,"url":"https://audio.invalid/a"}]}}`), nil
			}
			return answer200("audio"), nil
		})}
		e := cachedEngine(t, client, blockEnc, cacheDir, 10<<20)
		track, _, err := e.Play(context.Background(), Request{GuildID: 1, ChannelID: 100, Query: songs.WatchLink("bbbbbbbbbbb")})
		if err != nil {
			t.Fatal(err)
		}
		s := track.stream
		e.Stop(1)
		s.WaitCommit()

		if e.hasCached(songs.WatchLink("bbbbbbbbbbb")) {
			t.Error("stopped song was cached on disk")
		}
		entries, err := os.ReadDir(cacheDir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Errorf("leftover files in SongCache after stop: %d", len(entries))
		}
	})

	t.Run("short queued song removed before playing", func(t *testing.T) {
		cacheDir := t.TempDir()
		encoder, _ := countingEncoder(t)
		client := &http.Client{Transport: fakeTransport(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/youtubei/v1/player" {
				return answer200(`{"playabilityStatus":{"status":"OK"},"videoDetails":{"title":"Queued","lengthSeconds":"2"},"streamingData":{"expiresInSeconds":"21600","adaptiveFormats":[{"mimeType":"audio/mp4","bitrate":128000,"url":"https://audio.invalid/a"}]}}`), nil
			}
			return answer200("audio"), nil
		})}
		e := cachedEngine(t, client, encoder, cacheDir, 10<<20)
		p, err := e.join(context.Background(), 1, 100, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		e.mu.Lock()
		p.playing = &Track{e: e, stream: bufferedStream(t, silentEncoder(t))}
		e.mu.Unlock()

		queued, place, err := e.Play(context.Background(), Request{GuildID: 1, ChannelID: 100, Query: songs.WatchLink("bbbbbbbbbbc")})
		if err != nil || place != 1 {
			t.Fatalf("Play queued = place %d, %v", place, err)
		}
		// Wait for getReady to finish pre-encoding the short song into its buffer.
		for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			e.mu.Lock()
			s := queued.stream
			e.mu.Unlock()
			if s != nil {
				<-s.Done()
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("queued song never prepared")
			}
		}
		if !e.Remove(1, queued) {
			t.Fatal("Remove returned false")
		}
		if e.hasCached(songs.WatchLink("bbbbbbbbbbc")) {
			t.Error("removed queued song was committed to cache")
		}
		for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(2 * time.Millisecond) {
			entries, err := os.ReadDir(cacheDir)
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) == 0 {
				break
			}
			if time.Now().After(deadline) {
				t.Errorf("leftover temp files after Remove: %d", len(entries))
				break
			}
		}
	})
}

func TestSongCacheSkipsPrivateAndCredentialLinks(t *testing.T) {
	cacheDir := t.TempDir()
	encoder, _ := countingEncoder(t)

	dl := filepath.Join(t.TempDir(), "yt-dlp")
	if err := os.WriteFile(dl, []byte("#!/bin/sh\nprintf '%s' '{\"title\":\"Private\",\"webpage_url\":\"https://user:secret@music.invalid/track?api_key=k\",\"url\":\"https://audio.invalid/a\",\"protocol\":\"https\",\"duration\":2}'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	var resolveURLs []string
	client := &http.Client{Transport: fakeTransport(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.URL.Host == "on.soundcloud.com" && r.URL.Path == "/secret":
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": {"https://soundcloud.com/artist/secret-demo/s-SecretToken123"}},
				Body:       io.NopCloser(strings.NewReader("")),
				Request:    r,
			}, nil
		case r.URL.Host == "soundcloud.com" && r.URL.Path == "/":
			return answer200(`<html><script crossorigin src="https://soundcloud.com/a.js"></script></html>`), nil
		case r.URL.Path == "/a.js":
			return answer200(`client_id:"abcdefghijklmnopqrstuvwxyz012345"`), nil
		case r.URL.Path == "/resolve":
			u := r.URL.Query().Get("url")
			resolveURLs = append(resolveURLs, u)
			if !strings.Contains(u, "s-SecretToken123") {
				return &http.Response{StatusCode: http.StatusNotFound, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("not found"))}, nil
			}
			// Private link resolves to a permalink echoing /s-SecretToken123 to test sanitization.
			return answer200(`{"kind":"track","title":"Secret Demo","permalink_url":"https://soundcloud.com/artist/secret-demo/s-SecretToken123?secret_token=s-SecretToken123","duration":2000,"media":{"transcodings":[{"url":"https://api-v2.soundcloud.com/media/1","format":{"protocol":"progressive","mime_type":"audio/mpeg"}}]}}`), nil
		case r.URL.Path == "/media/1":
			return answer200(`{"url":"https://audio.invalid/sc"}`), nil
		default:
			return answer200("audio"), nil
		}
	})}
	e, err := New(Config{
		Voice:             quietManager(),
		DAVE:              NewDAVE(),
		HTTP:              client,
		AllowPrivateLinks: true,
		FFmpeg:            encoder,
		YTDLP:             dl,
		SongCache:         cacheDir,
		SongCacheSize:     10 << 20,
		Logger:            slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.Stop(1) })

	// 1. Private SoundCloud share link must not be cached even though SoundCloud
	// returned a plain permalink, and keeps the authorized link in memory for refresh.
	t1, _, err := e.Play(context.Background(), Request{GuildID: 1, ChannelID: 100, Query: "https://soundcloud.com/artist/secret-demo/s-SecretToken123"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(t1.Song().Link, "s-SecretToken123") {
		t.Errorf("Track.Song().Link leaked secret token: %q", t1.Song().Link)
	}
	if t1.refreshLink != "https://soundcloud.com/artist/secret-demo/s-SecretToken123" {
		t.Errorf("refreshLink = %q, want authorized link", t1.refreshLink)
	}
	if _, err := drainOpus(t, t1.stream); err != nil {
		t.Fatal(err)
	}
	e.Stop(1)

	// 2. Private on.soundcloud.com short link redirecting to /s-SECRET must not be
	// cached, and a later replay by plain permalink must fail instead of hitting disk.
	tShort, _, err := e.Play(context.Background(), Request{GuildID: 1, ChannelID: 100, Query: "https://on.soundcloud.com/secret"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(tShort.Song().Link, "s-SecretToken123") {
		t.Errorf("short link Track.Song().Link leaked secret token: %q", tShort.Song().Link)
	}
	if tShort.refreshLink != "https://on.soundcloud.com/secret" {
		t.Errorf("short link refreshLink = %q, want short link", tShort.refreshLink)
	}
	if _, err := drainOpus(t, tShort.stream); err != nil {
		t.Fatal(err)
	}
	e.Stop(1)
	if _, _, err := e.Play(context.Background(), Request{GuildID: 1, ChannelID: 100, Query: "https://soundcloud.com/artist/secret-demo"}); !errors.Is(err, songs.ErrUnplayable) {
		t.Errorf("plain permalink replay after private short link = %v, want ErrUnplayable", err)
	}

	// 3. Credential-bearing yt-dlp link must not be cached and must strip secrets from Song().Link.
	t2, _, err := e.Play(context.Background(), Request{GuildID: 1, ChannelID: 100, Query: "https://user:secret@music.invalid/track?api_key=k"})
	if err != nil {
		t.Fatal(err)
	}
	if got := t2.Song().Link; got != "https://music.invalid/track" {
		t.Errorf("credential yt-dlp Track.Song().Link = %q, want sanitized https://music.invalid/track", got)
	}
	if _, err := drainOpus(t, t2.stream); err != nil {
		t.Fatal(err)
	}
	e.Stop(1)

	entries, err := os.ReadDir(cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("private/credential songs were written to disk cache (%d files)", len(entries))
	}
	if len(resolveURLs) < 3 {
		t.Errorf("expected /resolve calls for direct, short, and plain replay; got %v", resolveURLs)
	}
}

func TestSongCacheSkipsSignedInYouTubeAndUnknownLength(t *testing.T) {
	t.Run("signed-in YouTube fallback", func(t *testing.T) {
		cacheDir := t.TempDir()
		encoder, _ := countingEncoder(t)
		cookies := filepath.Join(t.TempDir(), "cookies.txt")
		if err := os.WriteFile(cookies, []byte("# Netscape HTTP Cookie File\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		dl := filepath.Join(t.TempDir(), "yt-dlp")
		if err := os.WriteFile(dl, []byte("#!/bin/sh\nprintf '%s' '{\"id\":\"eeeeeeeeeea\",\"title\":\"Members\",\"webpage_url\":\"https://www.youtube.com/watch?v=eeeeeeeeeea\",\"url\":\"https://audio.invalid/a\",\"protocol\":\"https\",\"duration\":2}'\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		client := &http.Client{Transport: fakeTransport(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/youtubei/v1/player" {
				return answer200(`{"playabilityStatus":{"status":"LOGIN_REQUIRED","reason":"Sign in to confirm you're not a bot"}}`), nil
			}
			return answer200("audio"), nil
		})}
		e, err := New(Config{
			Voice:             quietManager(),
			DAVE:              NewDAVE(),
			HTTP:              client,
			AllowPrivateLinks: true,
			FFmpeg:            encoder,
			YTDLP:             dl,
			Cookies:           cookies,
			SongCache:         cacheDir,
			SongCacheSize:     10 << 20,
			Logger:            slog.New(slog.NewTextHandler(io.Discard, nil)),
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { e.Stop(1) })
		tr, _, err := e.Play(context.Background(), Request{GuildID: 1, ChannelID: 100, Query: songs.WatchLink("eeeeeeeeeea")})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := drainOpus(t, tr.stream); err != nil {
			t.Fatal(err)
		}
		e.Stop(1)
		entries, err := os.ReadDir(cacheDir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Errorf("signed-in YouTube song was cached on disk (%d files)", len(entries))
		}
	})

	t.Run("unknown length stream", func(t *testing.T) {
		cacheDir := t.TempDir()
		encoder, _ := countingEncoder(t)
		client := &http.Client{Transport: fakeTransport(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/youtubei/v1/player" {
				return answer200(`{"playabilityStatus":{"status":"OK"},"videoDetails":{"title":"Radio","lengthSeconds":"0"},"streamingData":{"expiresInSeconds":"21600","adaptiveFormats":[{"mimeType":"audio/mp4","bitrate":128000,"url":"https://audio.invalid/a"}]}}`), nil
			}
			return answer200("audio"), nil
		})}
		e := cachedEngine(t, client, encoder, cacheDir, 10<<20)
		tr, _, err := e.Play(context.Background(), Request{GuildID: 1, ChannelID: 100, Query: songs.WatchLink("eeeeeeeeeeb")})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := drainOpus(t, tr.stream); err != nil {
			t.Fatal(err)
		}
		e.Stop(1)
		entries, err := os.ReadDir(cacheDir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Errorf("unknown-length song was cached on disk (%d files)", len(entries))
		}
	})
}

func TestSongCachePreservesNoCacheAcrossDisplacementAndMidSongRefresh(t *testing.T) {
	t.Run("getReady persists noCache after displacement", func(t *testing.T) {
		cacheDir := t.TempDir()
		encoder, _ := countingEncoder(t)
		cookies := filepath.Join(t.TempDir(), "cookies.txt")
		if err := os.WriteFile(cookies, []byte("# Netscape HTTP Cookie File\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		dl := filepath.Join(t.TempDir(), "yt-dlp")
		if err := os.WriteFile(dl, []byte("#!/bin/sh\nprintf '%s' '{\"id\":\"ffffffffffa\",\"title\":\"Displaced\",\"webpage_url\":\"https://www.youtube.com/watch?v=ffffffffffa\",\"url\":\"https://audio.invalid/a\",\"protocol\":\"https\",\"duration\":2}'\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		client := &http.Client{Transport: fakeTransport(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/youtubei/v1/player" {
				return answer200(`{"playabilityStatus":{"status":"LOGIN_REQUIRED","reason":"Sign in to confirm you're not a bot"}}`), nil
			}
			return answer200("audio"), nil
		})}
		e, err := New(Config{
			Voice:             quietManager(),
			DAVE:              NewDAVE(),
			HTTP:              client,
			AllowPrivateLinks: true,
			FFmpeg:            encoder,
			YTDLP:             dl,
			Cookies:           cookies,
			SongCache:         cacheDir,
			SongCacheSize:     10 << 20,
			Logger:            slog.New(slog.NewTextHandler(io.Discard, nil)),
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { e.Stop(1) })
		p, err := e.join(context.Background(), 1, 100, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		track := &Track{e: e, song: songs.Song{
			ID:     "ffffffffffa",
			Link:   songs.WatchLink("ffffffffffa"),
			Title:  "Displaced",
			Length: 2 * time.Second,
			Audio:  songs.Audio{URL: "https://stale.invalid/a", Expires: time.Now().Add(time.Minute)},
		}}
		e.mu.Lock()
		p.playing = &Track{e: e, stream: bufferedStream(t, silentEncoder(t))}
		// Place track at index 1 so getReady finishes fresh() as non-current (displaced).
		p.queue = []*Track{{e: e, song: songs.Song{Title: "Ahead"}}, track}
		ctx, life, cancel, song := e.prepLocked(track)
		e.mu.Unlock()
		e.getReady(ctx, life, cancel, 1, p, track, song)

		e.mu.Lock()
		gotNoCache := track.noCache
		e.mu.Unlock()
		if !gotNoCache {
			t.Fatal("getReady did not persist noCache=true on displaced track after signed-in refresh")
		}
	})

	t.Run("mid-song signed-in refresh discards active recording", func(t *testing.T) {
		cacheDir := t.TempDir()
		encoder, _ := countingEncoder(t)
		cookies := filepath.Join(t.TempDir(), "cookies.txt")
		if err := os.WriteFile(cookies, []byte("# Netscape HTTP Cookie File\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		dl := filepath.Join(t.TempDir(), "yt-dlp")
		if err := os.WriteFile(dl, []byte("#!/bin/sh\nprintf '%s' '{\"id\":\"ffffffffffb\",\"title\":\"MidRefresh\",\"webpage_url\":\"https://www.youtube.com/watch?v=ffffffffffb\",\"url\":\"https://audio.invalid/v2\",\"protocol\":\"https\",\"duration\":2}'\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		var playerCalls atomic.Int32
		client := &http.Client{Transport: fakeTransport(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/youtubei/v1/player":
				if playerCalls.Add(1) == 1 {
					return answer200(`{"playabilityStatus":{"status":"OK"},"videoDetails":{"title":"MidRefresh","lengthSeconds":"2"},"streamingData":{"expiresInSeconds":"21600","adaptiveFormats":[{"mimeType":"audio/mp4","bitrate":128000,"url":"https://audio.invalid/v1"}]}}`), nil
				}
				return answer200(`{"playabilityStatus":{"status":"LOGIN_REQUIRED","reason":"Sign in to confirm you're not a bot"}}`), nil
			case "/v1":
				if r.Header.Get("Range") == "bytes=0-1048575" {
					body := "0123456789abcdef"
					return &http.Response{
						StatusCode:    http.StatusPartialContent,
						Header:        http.Header{"Content-Range": {"bytes 0-15/32"}},
						ContentLength: int64(len(body)),
						Body:          io.NopCloser(strings.NewReader(body)),
					}, nil
				}
				return &http.Response{StatusCode: http.StatusForbidden, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("expired"))}, nil
			case "/v2":
				body := "ghijklmnopqrstuv"
				return &http.Response{
					StatusCode:    http.StatusPartialContent,
					Header:        http.Header{"Content-Range": {"bytes 16-31/32"}},
					ContentLength: int64(len(body)),
					Body:          io.NopCloser(strings.NewReader(body)),
				}, nil
			}
			return answer200("audio"), nil
		})}
		e, err := New(Config{
			Voice:             quietManager(),
			DAVE:              NewDAVE(),
			HTTP:              client,
			AllowPrivateLinks: true,
			FFmpeg:            encoder,
			YTDLP:             dl,
			Cookies:           cookies,
			SongCache:         cacheDir,
			SongCacheSize:     10 << 20,
			Logger:            slog.New(slog.NewTextHandler(io.Discard, nil)),
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { e.Stop(1) })

		tr, _, err := e.Play(context.Background(), Request{GuildID: 1, ChannelID: 100, Query: songs.WatchLink("ffffffffffb")})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := drainOpus(t, tr.stream); err != nil {
			t.Fatalf("stream.Err() = %v", err)
		}
		e.Stop(1)

		entries, err := os.ReadDir(cacheDir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Errorf("song refreshed mid-stream via signedIn was committed to disk (%d files)", len(entries))
		}
	})
}

func TestSongCacheIdleCatalogReplaySkipsFFmpeg(t *testing.T) {
	cacheDir := t.TempDir()
	encoder, runsFile := countingEncoder(t)
	client := &http.Client{Transport: fakeTransport(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.URL.Host == "api.deezer.com" && r.URL.Path == "/track/123":
			return answer200(`{"title":"Snooze","link":"https://www.deezer.com/track/123","duration":2,"artist":{"name":"SZA"}}`), nil
		case r.URL.Path == "/youtubei/v1/player":
			return answer200(`{"playabilityStatus":{"status":"OK"},"videoDetails":{"title":"Snooze","author":"SZA","lengthSeconds":"2"},"streamingData":{"expiresInSeconds":"21600","adaptiveFormats":[{"mimeType":"audio/mp4","bitrate":128000,"url":"https://audio.invalid/a"}]}}`), nil
		default:
			return answer200("audio"), nil
		}
	})}
	e := cachedEngine(t, client, encoder, cacheDir, 10<<20)
	e.finder.Search = func(context.Context, string) ([]songs.Song, error) {
		return []songs.Song{{ID: "eeeeeeeeeec", Link: songs.WatchLink("eeeeeeeeeec"), Title: "Snooze", Artist: "SZA", Length: 2 * time.Second}}, nil
	}

	// First play resolves catalog -> YouTube, runs ffmpeg once, and caches on disk.
	t1, _, err := e.Play(context.Background(), Request{GuildID: 1, ChannelID: 100, Query: "https://www.deezer.com/track/123"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := drainOpus(t, t1.stream); err != nil {
		t.Fatal(err)
	}
	e.Stop(1)
	if n := countRuns(t, runsFile); n != 1 {
		t.Fatalf("first catalog play ran ffmpeg %d times, want 1", n)
	}

	// Second play on an idle player with the same catalog link must detect the
	// cached YouTube match via Finder.Peek and avoid starting ffmpeg.
	t2, _, err := e.Play(context.Background(), Request{GuildID: 1, ChannelID: 100, Query: "https://www.deezer.com/track/123"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := drainOpus(t, t2.stream); err != nil {
		t.Fatal(err)
	}
	if n := countRuns(t, runsFile); n != 1 {
		t.Errorf("idle catalog replay ran ffmpeg %d times total, want 1", n)
	}
}

func TestSongCacheCorruptJSONAndEvictionFallback(t *testing.T) {
	cacheDir := t.TempDir()
	encoder, _ := countingEncoder(t)

	c, err := audio.OpenCache(cacheDir, 10<<20)
	if err != nil {
		t.Fatal(err)
	}
	// 1. Valid JSON "{}" with empty link must be dropped and fall back to YouTube.
	badLink := songs.WatchLink("cccccccccca")
	recBad, err := c.Record(badLink, []byte(`{}`), 0)
	if err != nil {
		t.Fatal(err)
	}
	recBad.WriteFrame([]byte{0xf8, 0xff, 0xfe})
	if err := recBad.Commit(); err != nil {
		t.Fatal(err)
	}

	// 2. Valid cached song that gets evicted while queued.
	evictLink := songs.WatchLink("ccccccccccc")
	recOk, err := c.Record(evictLink, []byte(`{"id":"ccccccccccc","link":"https://www.youtube.com/watch?v=ccccccccccc","title":"Evicted"}`), 0)
	if err != nil {
		t.Fatal(err)
	}
	recOk.WriteFrame([]byte{0xf8, 0xff, 0xfe})
	if err := recOk.Commit(); err != nil {
		t.Fatal(err)
	}

	var playerCalls atomic.Int32
	client := &http.Client{Transport: fakeTransport(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/youtubei/v1/player":
			playerCalls.Add(1)
			return answer200(`{"playabilityStatus":{"status":"OK"},"videoDetails":{"title":"Live","lengthSeconds":"2"},"streamingData":{"expiresInSeconds":"21600","adaptiveFormats":[{"mimeType":"audio/mp4","bitrate":128000,"url":"https://audio.invalid/live"}]}}`), nil
		case "/live":
			return answer200("live-audio"), nil
		}
		return answer200(`{}`), nil
	})}
	e := cachedEngine(t, client, encoder, cacheDir, 10<<20)

	// Finding badLink drops "{}" and fetches live.
	gotBad, _, err := e.findFor(context.Background(), badLink)
	if err != nil || gotBad.Audio.URL == "" {
		t.Fatalf("findFor(corrupt {}) = %+v, %v; want live fallback", gotBad, err)
	}
	if e.hasCached(badLink) {
		t.Error("corrupt {} metadata entry wasn't dropped")
	}

	// Finding evictLink hits disk (0 extra YouTube calls, Audio.URL empty).
	callsBefore := playerCalls.Load()
	song, _, err := e.findFor(context.Background(), evictLink)
	if err != nil || song.Audio.URL != "" || playerCalls.Load() != callsBefore {
		t.Fatalf("expected disk hit without YouTube lookup: url=%q deltaCalls=%d", song.Audio.URL, playerCalls.Load()-callsBefore)
	}

	// Evict before playback starts -> openSong falls back to FindLive cleanly.
	e.songCache.Drop(evictLink)
	s, err := e.openSong(context.Background(), song)
	if err != nil {
		t.Fatalf("openSong after eviction failed: %v", err)
	}
	frames, serr := drainOpus(t, s)
	if serr != nil || len(frames) != 100 {
		t.Fatalf("fallback stream got %d frames, err=%v", len(frames), serr)
	}
	if playerCalls.Load() != callsBefore+1 {
		t.Errorf("expected 1 live lookup after eviction, got %d", playerCalls.Load()-callsBefore)
	}
}

func TestSongCacheHLSStartPickAndGetReady(t *testing.T) {
	cacheDir := t.TempDir()
	encoder, runsFile := countingEncoder(t)

	var hlsCalls, playerCalls atomic.Int32
	client := &http.Client{Transport: fakeTransport(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.URL.Host == "soundcloud.com" && r.URL.Path == "/":
			return answer200(`<html><script crossorigin src="https://soundcloud.com/a.js"></script></html>`), nil
		case r.URL.Path == "/a.js":
			return answer200(`client_id:"abcdefghijklmnopqrstuvwxyz012345"`), nil
		case r.URL.Path == "/resolve":
			return answer200(`{"kind":"track","title":"SC Track","permalink_url":"https://soundcloud.com/artist/sc-track","duration":2000,"media":{"transcodings":[{"url":"https://api-v2.soundcloud.com/media/1","format":{"protocol":"hls","mime_type":"audio/mp4"}}]}}`), nil
		case r.URL.Path == "/media/1":
			return answer200(`{"url":"https://cdn.invalid/list.m3u8"}`), nil
		case r.URL.Path == "/list.m3u8":
			hlsCalls.Add(1)
			body := "#EXTM3U\n#EXTINF:2,\np0.m4s\n#EXT-X-ENDLIST\n"
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, ContentLength: int64(len(body)), Body: io.NopCloser(strings.NewReader(body))}, nil
		case r.URL.Path == "/p0.m4s":
			body := "hls-audio"
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, ContentLength: int64(len(body)), Body: io.NopCloser(strings.NewReader(body))}, nil
		case r.URL.Path == "/youtubei/v1/player":
			playerCalls.Add(1)
			return answer200(`{"playabilityStatus":{"status":"OK"},"videoDetails":{"title":"Pick","lengthSeconds":"2"},"streamingData":{"expiresInSeconds":"21600","adaptiveFormats":[{"mimeType":"audio/mp4","bitrate":128000,"url":"https://audio.invalid/a"}]}}`), nil
		}
		return answer200("audio"), nil
	})}

	// 1. Public SoundCloud HLS track plays and caches to disk.
	e := cachedEngine(t, client, encoder, cacheDir, 10<<20)
	t1, _, err := e.Play(context.Background(), Request{GuildID: 1, ChannelID: 100, Query: "https://soundcloud.com/artist/sc-track"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := drainOpus(t, t1.stream); err != nil {
		t.Fatal(err)
	}
	if hlsCalls.Load() != 1 || countRuns(t, runsFile) != 1 {
		t.Fatalf("first HLS play: hls=%d ffmpeg=%d, want 1/1", hlsCalls.Load(), countRuns(t, runsFile))
	}
	e.Stop(1)

	// 2. Autoplay pick (startPick) replays the cached SoundCloud song without HLS or ffmpeg.
	p, err := e.join(context.Background(), 1, 100, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	pick, place, err := e.Play(context.Background(), Request{GuildID: 1, ChannelID: 100, Query: "https://soundcloud.com/artist/sc-track", Autoplay: true})
	if err != nil || place != 0 {
		t.Fatalf("startPick cached = place %d, %v", place, err)
	}
	if _, err := drainOpus(t, pick.stream); err != nil {
		t.Fatal(err)
	}
	if hlsCalls.Load() != 1 || countRuns(t, runsFile) != 1 {
		t.Errorf("startPick replay hit network or ffmpeg: hls=%d ffmpeg=%d", hlsCalls.Load(), countRuns(t, runsFile))
	}

	// 3. getReady skips fresh() for an expiring song already in the disk cache.
	e.mu.Lock()
	p.playing = &Track{e: e, stream: bufferedStream(t, silentEncoder(t))}
	nextTrack := &Track{e: e, song: songs.Song{
		Link:  "https://soundcloud.com/artist/sc-track",
		Title: "SC Track",
		Audio: songs.Audio{URL: "https://stale.invalid/x", Expires: time.Now().Add(time.Minute)},
	}}
	p.queue = []*Track{nextTrack}
	ctx, life, cancel, song := e.prepLocked(nextTrack)
	e.mu.Unlock()
	e.getReady(ctx, life, cancel, 1, p, nextTrack, song)
	if nextTrack.stream == nil {
		t.Fatal("getReady didn't open cached stream")
	}
	if hlsCalls.Load() != 1 || countRuns(t, runsFile) != 1 {
		t.Errorf("getReady on cached song ran fresh/ffmpeg: hls=%d ffmpeg=%d", hlsCalls.Load(), countRuns(t, runsFile))
	}
}

func TestSongCacheSuggestSkipsFindAhead(t *testing.T) {
	cacheDir := t.TempDir()
	c, err := audio.OpenCache(cacheDir, 10<<20)
	if err != nil {
		t.Fatal(err)
	}
	link := songs.WatchLink("ddddddddddd")
	rec, err := c.Record(link, []byte(`{"id":"ddddddddddd","link":"https://www.youtube.com/watch?v=ddddddddddd","title":"Cached"}`), 0)
	if err != nil {
		t.Fatal(err)
	}
	rec.WriteFrame([]byte{0xf8, 0xff, 0xfe})
	if err := rec.Commit(); err != nil {
		t.Fatal(err)
	}

	var asked atomic.Int32
	client := &http.Client{Transport: fakeTransport(func(r *http.Request) (*http.Response, error) {
		if strings.Contains(r.URL.Path, "player") {
			asked.Add(1)
		}
		return answer200(`{}`), nil
	})}
	e := cachedEngine(t, client, silentEncoder(t), cacheDir, 10<<20)
	e.SuggestFor(context.Background(), SuggestRequest{GuildID: 1, UserID: 2, Query: "https://youtu.be/ddddddddddd"})
	// Wait until settle's timer callback has completely finished and cleared t.timer.
	for deadline := time.Now().Add(time.Second); ; time.Sleep(time.Millisecond) {
		e.searchMu.Lock()
		typ := e.typing[typist{1, 2}]
		done := typ != nil && typ.timer == nil
		e.searchMu.Unlock()
		if done {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("settle timer never fired")
		}
	}
	e.searchMu.Lock()
	lookedAhead, lookingAhead := len(e.lookedAhead), e.lookingAhead
	e.searchMu.Unlock()
	if lookedAhead != 0 || lookingAhead != 0 {
		t.Errorf("SuggestFor consumed lookahead budget for a cached song: lookedAhead=%d lookingAhead=%d", lookedAhead, lookingAhead)
	}
	if n := asked.Load(); n != 0 {
		t.Errorf("SuggestFor asked YouTube %d times for a cached song, want 0", n)
	}
}

func TestNewInvalidSongCachePath(t *testing.T) {
	file := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := New(Config{
		Voice:     quietManager(),
		DAVE:      NewDAVE(),
		FFmpeg:    silentEncoder(t),
		SongCache: file,
	})
	if err == nil {
		t.Error("New succeeded when SongCache pointed at a regular file")
	}
}

func TestSongCacheAutoplaySkipsRecording(t *testing.T) {
	cacheDir := t.TempDir()
	encoder, _ := countingEncoder(t)
	client := &http.Client{Transport: fakeTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/youtubei/v1/player" {
			return answer200(`{"playabilityStatus":{"status":"OK"},"videoDetails":{"title":"Radio Pick","lengthSeconds":"2"},"streamingData":{"expiresInSeconds":"21600","adaptiveFormats":[{"mimeType":"audio/mp4","bitrate":128000,"url":"https://audio.invalid/a"}]}}`), nil
		}
		return answer200("audio"), nil
	})}
	e := cachedEngine(t, client, encoder, cacheDir, 10<<20)
	if _, err := e.join(context.Background(), 1, 100, time.Hour); err != nil {
		t.Fatal(err)
	}
	tr, place, err := e.Play(context.Background(), Request{GuildID: 1, ChannelID: 100, Query: songs.WatchLink("gggggggggga"), Autoplay: true})
	if err != nil || place != 0 {
		t.Fatalf("Play Autoplay = place %d, %v", place, err)
	}
	if _, err := drainOpus(t, tr.stream); err != nil {
		t.Fatal(err)
	}
	e.Stop(1)
	entries, err := os.ReadDir(cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("Autoplay pick wrote %d files to disk cache, want 0", len(entries))
	}
}

func TestConcurrentColdPlayStartsOneFFmpeg(t *testing.T) {
	encoder, runsFile := countingEncoder(t)
	client := &http.Client{Transport: fakeTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/youtubei/v1/player" {
			time.Sleep(15 * time.Millisecond)
			return answer200(`{"playabilityStatus":{"status":"OK"},"videoDetails":{"title":"Track","lengthSeconds":"2"},"streamingData":{"expiresInSeconds":"21600","adaptiveFormats":[{"mimeType":"audio/mp4","bitrate":128000,"url":"https://audio.invalid/a"}]}}`), nil
		}
		return answer200("audio"), nil
	})}
	e := cachedEngine(t, client, encoder, "", 0)

	type res struct {
		place int
		err   error
	}
	out := make(chan res, 4)
	for i := range 4 {
		q := songs.WatchLink("hhhhhhhhhh" + string(rune('a'+i)))
		go func() {
			_, place, err := e.Play(context.Background(), Request{GuildID: 1, ChannelID: 100, Query: q})
			out <- res{place, err}
		}()
	}
	playingCount := 0
	for range 4 {
		r := <-out
		if r.err != nil {
			t.Fatalf("concurrent Play failed: %v", r.err)
		}
		if r.place == 0 {
			playingCount++
		}
	}
	if playingCount != 1 {
		t.Errorf("playingCount = %d, want 1", playingCount)
	}
	// At most 2 ffmpegs total: 1 playing + 1 prepared next in queue (never 4 cold starts).
	if n := countRuns(t, runsFile); n > 2 {
		t.Errorf("4 concurrent cold Play calls spawned %d ffmpegs, want <= 2", n)
	}
}

func TestTrackDetachStreamAndCoverMemoization(t *testing.T) {
	var headCalls atomic.Int32
	client := &http.Client{Transport: fakeTransport(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodHead {
			headCalls.Add(1)
			return answer200(""), nil
		}
		if r.URL.Path == "/youtubei/v1/player" {
			return answer200(`{"playabilityStatus":{"status":"OK"},"videoDetails":{"title":"Cover","lengthSeconds":"2","thumbnail":{"thumbnails":[{"url":"https://i.ytimg.com/vi/iiiiiiiiiii/sddefault.jpg","width":640}]}},"streamingData":{"expiresInSeconds":"21600","adaptiveFormats":[{"mimeType":"audio/mp4","bitrate":128000,"url":"https://audio.invalid/a"}]}}`), nil
		}
		return answer200("audio"), nil
	})}
	e := cachedEngine(t, client, silentEncoder(t), "", 0)

	// Cover() on a queued track without coverAhead memoizes its HEAD check.
	q := &Track{e: e, song: songs.Song{ID: "iiiiiiiiiii", Thumbnail: "https://i.ytimg.com/vi/iiiiiiiiiii/sddefault.jpg"}}
	c1 := q.Cover()
	c2 := q.Cover()
	if c1 != c2 || !strings.HasSuffix(c1, "/maxresdefault.jpg") {
		t.Errorf("Cover() = (%q, %q), want maxresdefault.jpg", c1, c2)
	}
	if n := headCalls.Load(); n != 1 {
		t.Errorf("Cover() made %d HEAD requests across 2 calls, want 1", n)
	}

	// Stopping a playing track detaches t.stream while preserving Played().
	tr, _, err := e.Play(context.Background(), Request{GuildID: 1, ChannelID: 100, Query: songs.WatchLink("iiiiiiiiiii")})
	if err != nil {
		t.Fatal(err)
	}
	// Read 2 frames so Played() > 0 before stopping.
	for got := 0; got < 2; {
		f, err := tr.stream.ProvideOpusFrame()
		if err != nil {
			t.Fatal(err)
		}
		if f != nil {
			got++
			continue
		}
		time.Sleep(time.Millisecond)
	}
	wantPlayed := tr.Played()
	stopped, ok := e.Stop(1)
	if !ok || stopped != tr {
		t.Fatalf("Stop = %v, %v", stopped, ok)
	}
	e.mu.Lock()
	detached := tr.stream == nil
	e.mu.Unlock()
	if !detached {
		t.Error("Stop did not detach Track.stream")
	}
	if got := tr.Played(); got != wantPlayed || got == 0 {
		t.Errorf("Played() after Stop = %v, want %v", got, wantPlayed)
	}
}
