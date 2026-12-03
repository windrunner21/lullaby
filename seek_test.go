package lullaby

import (
	"bytes"
	"context"
	"encoding/binary"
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

	"github.com/disgoorg/snowflake/v2"

	"github.com/windrunner21/lullaby/internal/audio"
	"github.com/windrunner21/lullaby/songs"
)

// taggedEncoder makes a stand-in ffmpeg that consumes stdin, logs its argv to
// path+".args", and writes count uniquely tagged Opus frames: {tag, byte(i)}.
func taggedEncoder(t *testing.T, tag byte, count int) (path, argsFile string) {
	t.Helper()
	var data []byte
	page := func(packet []byte) {
		h := make([]byte, 28)
		copy(h, "OggS")
		h[26], h[27] = 1, byte(len(packet))
		data = append(data, h...)
		data = append(data, packet...)
	}
	head := make([]byte, 19)
	copy(head, "OpusHead")
	head[8], head[9] = 1, 2
	binary.LittleEndian.PutUint32(head[12:], 48000)
	page(head)
	tags := make([]byte, 16)
	copy(tags, "OpusTags")
	page(tags)
	for i := range count {
		page([]byte{tag, byte(i)})
	}
	path = filepath.Join(t.TempDir(), "encoder")
	argsFile = path + ".args"
	if err := os.WriteFile(path+".ogg", data, 0o600); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\necho \"$*\" >> \"$0.args\"\ncat > /dev/null && exec cat \"$0.ogg\"\n"
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return path, argsFile
}

// nextFrame pulls the next non-nil Opus frame from f, failing if none arrives.
func nextFrame(t *testing.T, f *frames) []byte {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); {
		frame, err := f.ProvideOpusFrame()
		if err != nil {
			t.Fatalf("ProvideOpusFrame: %v", err)
		}
		if frame != nil {
			return frame
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("timed out waiting for next Opus frame")
	return nil
}

// waitStream waits until track has a non-nil stream (e.g. after prepare).
func waitStream(t *testing.T, e *Engine, tr *Track) *audio.Stream {
	t.Helper()
	return waitStreamSwap(t, e, tr, nil)
}

// waitStreamSwap waits until tr.stream is non-nil and different from old.
func waitStreamSwap(t *testing.T, e *Engine, tr *Track, old *audio.Stream) *audio.Stream {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); {
		e.mu.Lock()
		s := tr.stream
		e.mu.Unlock()
		if s != nil && s != old {
			return s
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("timed out waiting for track stream swap")
	return nil
}

// waitSeekIdle waits until any in-flight Seek on tr has finished (succeeded or failed).
func waitSeekIdle(t *testing.T, e *Engine, tr *Track) {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); {
		e.mu.Lock()
		busy := tr.seeking || tr.stopSeek != nil
		e.mu.Unlock()
		if !busy {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("timed out waiting for Seek to finish")
}

func playerFrames(t *testing.T, e *Engine, guildID snowflake.ID) *frames {
	t.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	p := e.players[guildID]
	if p == nil {
		t.Fatalf("no player for guild %d", guildID)
	}
	return p.frames
}

func answerHLS(body string) *http.Response {
	return &http.Response{
		StatusCode:    http.StatusOK,
		Header:        http.Header{},
		ContentLength: int64(len(body)),
		Body:          io.NopCloser(strings.NewReader(body)),
	}
}

func TestExportedLimits(t *testing.T) {
	if MaxPause != 10*time.Minute {
		t.Errorf("MaxPause = %v, want 10m", MaxPause)
	}
	if IdleFor != 2*time.Minute {
		t.Errorf("IdleFor = %v, want 2m", IdleFor)
	}
}

func TestSeekDiskCache(t *testing.T) {
	cacheDir := t.TempDir()
	enc, argsFile := taggedEncoder(t, 0xAA, 100) // 100 frames = 2s

	online := &http.Client{Transport: fakeTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/youtubei/v1/player" {
			return answer200(`{"playabilityStatus":{"status":"OK"},"videoDetails":{"title":"Snooze","author":"SZA","lengthSeconds":"2"},"streamingData":{"expiresInSeconds":"21600","adaptiveFormats":[{"mimeType":"audio/mp4","bitrate":128000,"url":"https://audio.invalid/a"}]}}`), nil
		}
		return answer200("fake-audio"), nil
	})}
	// Populate the disk cache with a normal full play.
	e1 := cachedEngine(t, online, enc, cacheDir, 10<<20)
	t1, _, err := e1.Play(context.Background(), Request{GuildID: 1, ChannelID: 100, Query: songs.WatchLink("seekcache01")})
	if err != nil {
		t.Fatal(err)
	}
	if _, serr := drainOpus(t, t1.stream); serr != nil {
		t.Fatalf("seed cache stream.Err() = %v", serr)
	}
	e1.Stop(1)
	if !e1.hasCached(songs.WatchLink("seekcache01")) {
		t.Fatal("song was not cached")
	}

	// Second engine: strictly offline, tracking Started and Ended events.
	var httpCalls atomic.Int32
	offline := &http.Client{Transport: fakeTransport(func(r *http.Request) (*http.Response, error) {
		httpCalls.Add(1)
		return nil, errors.New("unexpected network call: " + r.URL.String())
	})}
	var startedCount atomic.Int32
	ended := make(chan End, 4)
	e2, err := New(Config{
		Voice:             quietManager(),
		DAVE:              NewDAVE(),
		HTTP:              offline,
		AllowPrivateLinks: true,
		FFmpeg:            enc,
		SongCache:         cacheDir,
		SongCacheSize:     10 << 20,
		Events: app{
			started: func(*Track) { startedCount.Add(1) },
			ended:   func(_ *Track, end End) { ended <- end },
		},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e2.Stop(1) })

	tr, place, err := e2.Play(context.Background(), Request{GuildID: 1, ChannelID: 100, Query: songs.WatchLink("seekcache01")})
	if err != nil || place != 0 {
		t.Fatalf("Play cached = place %d, %v", place, err)
	}
	f := playerFrames(t, e2, 1)

	// Consume 20 frames (400 ms).
	for i := range 20 {
		got := nextFrame(t, f)
		if !bytes.Equal(got, []byte{0xAA, byte(i)}) {
			t.Fatalf("frame %d = %x, want [aa %02x]", i, got, i)
		}
	}
	if got := tr.Played(); got != 400*time.Millisecond {
		t.Fatalf("Played before seek = %v, want 400ms", got)
	}

	// Seek(0) restarts synchronously from disk cache.
	prevStream := tr.stream
	if err := e2.Seek(1, tr, 0); err != nil {
		t.Fatalf("Seek(0): %v", err)
	}
	e2.mu.Lock()
	syncStream := tr.stream
	e2.mu.Unlock()
	if syncStream == nil || syncStream == prevStream {
		t.Fatal("Seek on cached track didn't swap stream synchronously")
	}
	if got := tr.Played(); got != 0 {
		t.Errorf("Played immediately after Seek(0) = %v, want 0", got)
	}
	if got := nextFrame(t, f); !bytes.Equal(got, []byte{0xAA, 0}) {
		t.Errorf("first frame after Seek(0) = %x, want [aa 00]", got)
	}

	// Seek to 55 ms truncates to the 20 ms frame boundary (40 ms, frame 2).
	if err := e2.Seek(1, tr, 55*time.Millisecond); err != nil {
		t.Fatalf("Seek(55ms): %v", err)
	}
	if got := tr.Played(); got != 40*time.Millisecond {
		t.Errorf("Played after Seek(55ms) = %v, want 40ms", got)
	}
	if got := nextFrame(t, f); !bytes.Equal(got, []byte{0xAA, 2}) {
		t.Errorf("first frame after Seek(55ms) = %x, want [aa 02]", got)
	}

	// Seek to 1s (frame 50) mid-song and drain to natural end.
	if err := e2.Seek(1, tr, time.Second); err != nil {
		t.Fatalf("Seek(1s): %v", err)
	}
	if got := tr.Played(); got != time.Second {
		t.Errorf("Played immediately after Seek(1s) = %v, want 1s", got)
	}
	for i := 50; i < 100; i++ {
		got := nextFrame(t, f)
		if !bytes.Equal(got, []byte{0xAA, byte(i)}) {
			t.Fatalf("frame %d after Seek(1s) = %x, want [aa %02x]", i, got, i)
		}
	}
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); {
		_, _ = f.ProvideOpusFrame()
		select {
		case end := <-ended:
			if end.Err != nil || end.SkippedBy != 0 {
				t.Errorf("final End = %+v, want clean end", end)
			}
			goto finished
		default:
			time.Sleep(time.Millisecond)
		}
	}
	t.Fatal("Ended never fired after cached song ran out")
finished:
	if got := tr.Played(); got != 2*time.Second {
		t.Errorf("final Played = %v, want 2s", got)
	}
	if startedCount.Load() != 0 {
		t.Errorf("Started fired %d times during Play+Seek, want 0", startedCount.Load())
	}
	select {
	case extra := <-ended:
		t.Errorf("unexpected extra Ended event: %+v", extra)
	default:
	}
	if httpCalls.Load() != 0 {
		t.Errorf("cached Seek made %d HTTP requests, want 0", httpCalls.Load())
	}
	argsData, _ := os.ReadFile(argsFile)
	if runs := bytes.Count(argsData, []byte("-hide_banner")); runs != 1 {
		t.Errorf("ffmpeg ran %d times total, want 1 (only during cache seed)", runs)
	}
	if !e2.hasCached(songs.WatchLink("seekcache01")) {
		t.Error("cache entry disappeared after Seek")
	}

	// Overstated metadata Length on a cached song: seeking past the actual cached
	// audio must return ErrCantSeek and leave the active stream playing untouched.
	t.Run("overstated Length past actual cached EOF keeps playing", func(t *testing.T) {
		eOver := cachedEngine(t, offline, enc, cacheDir, 10<<20)
		trOver, _, err := eOver.Play(context.Background(), Request{GuildID: 1, ChannelID: 100, Query: songs.WatchLink("seekcache01")})
		if err != nil {
			t.Fatal(err)
		}
		eOver.mu.Lock()
		trOver.song.Length = 5 * time.Second // overstated vs 2s cached audio
		active := trOver.stream
		eOver.mu.Unlock()

		fOver := playerFrames(t, eOver, 1)
		if got := nextFrame(t, fOver); !bytes.Equal(got, []byte{0xAA, 0}) {
			t.Fatalf("frame 0 = %x, want [aa 00]", got)
		}
		if err := eOver.Seek(1, trOver, 3*time.Second); !errors.Is(err, ErrCantSeek) {
			t.Fatalf("Seek(3s on 2s cached audio) = %v, want ErrCantSeek", err)
		}
		eOver.mu.Lock()
		stillSame := trOver.stream == active
		eOver.mu.Unlock()
		if !stillSame {
			t.Error("rejected past-EOF cached Seek replaced active stream")
		}
		if got := nextFrame(t, fOver); !bytes.Equal(got, []byte{0xAA, 1}) {
			t.Errorf("next frame after rejected Seek = %x, want [aa 01]", got)
		}
	})

	// Evicted disk cache entry: Seek falls back to reResolve + async stream open.
	t.Run("evicted cache falls back to live re-resolve", func(t *testing.T) {
		var reResolves atomic.Int32
		reClient := &http.Client{Transport: fakeTransport(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/youtubei/v1/player" {
				reResolves.Add(1)
				return answer200(`{"playabilityStatus":{"status":"OK"},"videoDetails":{"title":"Snooze","author":"SZA","lengthSeconds":"2"},"streamingData":{"expiresInSeconds":"21600","adaptiveFormats":[{"mimeType":"audio/mp4","bitrate":128000,"url":"https://audio.invalid/a"}]}}`), nil
			}
			return answer200("fake-audio"), nil
		})}
		e3 := cachedEngine(t, reClient, enc, cacheDir, 10<<20)
		tr3, _, err := e3.Play(context.Background(), Request{GuildID: 1, ChannelID: 100, Query: songs.WatchLink("seekcache01")})
		if err != nil {
			t.Fatal(err)
		}
		oldS := tr3.stream
		// Remove the cached file from disk while tr3 is playing with song.Audio.URL == "".
		entries, err := os.ReadDir(cacheDir)
		if err != nil {
			t.Fatal(err)
		}
		for _, de := range entries {
			if err := os.Remove(filepath.Join(cacheDir, de.Name())); err != nil {
				t.Fatal(err)
			}
		}
		if err := e3.Seek(1, tr3, 500*time.Millisecond); err != nil {
			t.Fatalf("Seek after cache eviction: %v", err)
		}
		s3 := waitStreamSwap(t, e3, tr3, oldS)
		f3 := playerFrames(t, e3, 1)
		if got := nextFrame(t, f3); !bytes.Equal(got, []byte{0xAA, 0}) {
			t.Errorf("frame after cache eviction fallback = %x, want [aa 00]", got)
		}
		<-s3.Done()
		if reResolves.Load() != 1 {
			t.Errorf("re-resolve calls = %d, want 1", reResolves.Load())
		}
	})
}

func TestSeekDownloadDropsCacheRecordingAndPersistsRefreshedLink(t *testing.T) {
	cacheDir := t.TempDir()
	enc, argsFile := taggedEncoder(t, 0xBB, 50)

	var v1Calls, v2Calls, playerCalls atomic.Int32
	var expireV1 atomic.Bool
	client := &http.Client{Transport: fakeTransport(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/youtubei/v1/player":
			n := playerCalls.Add(1)
			url := "https://audio.invalid/v1"
			if n >= 2 {
				url = "https://audio.invalid/v2"
			}
			return answer200(`{"playabilityStatus":{"status":"OK"},"videoDetails":{"title":"Download","lengthSeconds":"2"},"streamingData":{"expiresInSeconds":"21600","adaptiveFormats":[{"mimeType":"audio/mp4","bitrate":128000,"url":"` + url + `"}]}}`), nil
		case "/v1":
			v1Calls.Add(1)
			if expireV1.Load() {
				return &http.Response{StatusCode: http.StatusForbidden, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("expired"))}, nil
			}
			return answer200("audio-v1"), nil
		case "/v2":
			v2Calls.Add(1)
			return answer200("audio-v2"), nil
		}
		return answer200(`{}`), nil
	})}

	var startedCount, endedCount atomic.Int32
	e, err := New(Config{
		Voice:             quietManager(),
		DAVE:              NewDAVE(),
		HTTP:              client,
		AllowPrivateLinks: true,
		FFmpeg:            enc,
		SongCache:         cacheDir,
		SongCacheSize:     10 << 20,
		Events: app{
			started: func(*Track) { startedCount.Add(1) },
			ended:   func(*Track, End) { endedCount.Add(1) },
		},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.Stop(1) })

	link := songs.WatchLink("seekdl00001")
	tr, _, err := e.Play(context.Background(), Request{GuildID: 1, ChannelID: 100, Query: link})
	if err != nil {
		t.Fatal(err)
	}
	f := playerFrames(t, e, 1)
	firstStream := tr.stream
	_ = nextFrame(t, f)
	_ = nextFrame(t, f)
	if got := tr.Played(); got != 40*time.Millisecond {
		t.Fatalf("Played = %v, want 40ms", got)
	}

	// 1. Seek to 515 ms: truncates to 500 ms (matching disk cache frame rounding),
	//    passes -ss 0.500 to ffmpeg, and aborts the interrupted first stream's cache recording.
	if err := e.Seek(1, tr, 515*time.Millisecond); err != nil {
		t.Fatalf("Seek(515ms): %v", err)
	}
	if got := tr.Played(); got != 500*time.Millisecond {
		t.Errorf("Played immediately after Seek(515ms) = %v, want 500ms", got)
	}
	s2 := waitStreamSwap(t, e, tr, firstStream)
	firstStream.WaitCommit()
	if got := nextFrame(t, f); !bytes.Equal(got, []byte{0xBB, 0}) {
		t.Errorf("first frame after Seek(515ms) = %x, want [bb 00]", got)
	}
	if got := tr.Played(); got != 520*time.Millisecond {
		t.Errorf("Played after 1 frame = %v, want 520ms", got)
	}
	argsRaw, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(argsRaw), "-i pipe:0 -ss 0.500") {
		t.Errorf("expected output-side -ss 0.500 in ffmpeg args, got:\n%s", argsRaw)
	}

	// 2. Expire /v1 so the next Seek triggers 403 -> FindFresh -> /v2.
	expireV1.Store(true)
	if err := e.Seek(1, tr, 0); err != nil {
		t.Fatalf("Seek(0) with expired link: %v", err)
	}
	if got := tr.Played(); got != 0 {
		t.Errorf("Played immediately after Seek(0) = %v, want 0", got)
	}
	s3 := waitStreamSwap(t, e, tr, s2)
	s2.WaitCommit()
	if v2Calls.Load() != 1 {
		t.Fatalf("expected 1 fetch to /v2 after 403 refresh, got %d (v1=%d player=%d)", v2Calls.Load(), v1Calls.Load(), playerCalls.Load())
	}

	// 3. A subsequent Seek must go straight to the persisted /v2 URL with no extra /v1 or player call.
	v1Before := v1Calls.Load()
	playerBefore := playerCalls.Load()
	if err := e.Seek(1, tr, 200*time.Millisecond); err != nil {
		t.Fatalf("third Seek: %v", err)
	}
	s4 := waitStreamSwap(t, e, tr, s3)
	for i := range 50 {
		got := nextFrame(t, f)
		if !bytes.Equal(got, []byte{0xBB, byte(i)}) {
			t.Fatalf("frame %d after third Seek = %x, want [bb %02x]", i, got, i)
		}
	}
	<-s4.Done()
	if serr := s4.Err(); serr != nil {
		t.Fatalf("s4.Err() = %v", serr)
	}
	s4.WaitCommit()

	if v1Calls.Load() != v1Before || playerCalls.Load() != playerBefore || v2Calls.Load() < 2 {
		t.Errorf("third Seek retried expired URL: v1 %d->%d, player %d->%d, v2=%d",
			v1Before, v1Calls.Load(), playerBefore, playerCalls.Load(), v2Calls.Load())
	}
	if startedCount.Load() != 0 || endedCount.Load() != 0 {
		t.Errorf("unexpected events before runOut: started=%d ended=%d", startedCount.Load(), endedCount.Load())
	}
	if e.hasCached(link) {
		t.Error("sought song was committed to disk cache")
	}
	entries, err := os.ReadDir(cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("leftover files in SongCache after sought song: %d", len(entries))
	}
}

func TestSeekHLSSkipsSegmentsAndEncryptedStartsSingleFFmpeg(t *testing.T) {
	enc, argsFile := taggedEncoder(t, 0xCC, 40)
	var playlistCalls, p0Calls, p1Calls, p2Calls atomic.Int32
	client := &http.Client{Transport: fakeTransport(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.URL.Host == "soundcloud.com" && r.URL.Path == "/":
			return answer200(`<html><script crossorigin src="https://soundcloud.com/a.js"></script></html>`), nil
		case r.URL.Path == "/a.js":
			return answer200(`client_id:"abcdefghijklmnopqrstuvwxyz012345"`), nil
		case r.URL.Path == "/resolve":
			return answer200(`{"kind":"track","title":"HLS Track","permalink_url":"https://soundcloud.com/a/hls","duration":3000,"media":{"transcodings":[{"url":"https://api-v2.soundcloud.com/media/hls","format":{"protocol":"hls","mime_type":"audio/mpeg"}}]}}`), nil
		case r.URL.Path == "/media/hls":
			return answer200(`{"url":"https://audio.invalid/song.m3u8"}`), nil
		case r.URL.Path == "/song.m3u8":
			playlistCalls.Add(1)
			return answerHLS("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXTINF:1.0,\nhttps://audio.invalid/p0.ts\n#EXTINF:1.0,\nhttps://audio.invalid/p1.ts\n#EXTINF:1.0,\nhttps://audio.invalid/p2.ts\n#EXT-X-ENDLIST\n"), nil
		case r.URL.Path == "/p0.ts":
			p0Calls.Add(1)
			return answerHLS("ts-0"), nil
		case r.URL.Path == "/p1.ts":
			p1Calls.Add(1)
			return answerHLS("ts-1"), nil
		case r.URL.Path == "/p2.ts":
			p2Calls.Add(1)
			return answerHLS("ts-2"), nil
		}
		return answer200(`{}`), nil
	})}

	var startedCount, endedCount atomic.Int32
	e, err := New(Config{
		Voice:             quietManager(),
		DAVE:              NewDAVE(),
		HTTP:              client,
		AllowPrivateLinks: true,
		FFmpeg:            enc,
		Events: app{
			started: func(*Track) { startedCount.Add(1) },
			ended:   func(*Track, End) { endedCount.Add(1) },
		},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.Stop(1) })

	tr, _, err := e.Play(context.Background(), Request{GuildID: 1, ChannelID: 100, Query: "https://soundcloud.com/a/hls"})
	if err != nil {
		t.Fatal(err)
	}
	f := playerFrames(t, e, 1)
	s1 := tr.stream
	_ = nextFrame(t, f)
	<-s1.Done()
	p0Before := p0Calls.Load()

	// Seek to 1.5s: skips p0.ts (0..1s), starts at p1.ts, and passes only -ss 0.500 to ffmpeg.
	if err := e.Seek(1, tr, 1500*time.Millisecond); err != nil {
		t.Fatalf("Seek HLS(1.5s): %v", err)
	}
	s2 := waitStreamSwap(t, e, tr, s1)
	if got := nextFrame(t, f); !bytes.Equal(got, []byte{0xCC, 0}) {
		t.Errorf("first frame after HLS Seek = %x, want [cc 00]", got)
	}
	if got := tr.Played(); got != 1520*time.Millisecond {
		t.Errorf("Played after 1 frame = %v, want 1520ms", got)
	}
	<-s2.Done()
	if serr := s2.Err(); serr != nil {
		t.Fatalf("HLS stream after Seek: %v", serr)
	}
	if p0Calls.Load() != p0Before {
		t.Errorf("HLS Seek(1.5s) re-fetched skipped p0.ts: before=%d after=%d", p0Before, p0Calls.Load())
	}
	if playlistCalls.Load() < 2 || p1Calls.Load() < 2 || p2Calls.Load() < 2 {
		t.Errorf("HLS seek didn't fetch from p1 onward: pl=%d p1=%d p2=%d", playlistCalls.Load(), p1Calls.Load(), p2Calls.Load())
	}
	rawArgs, _ := os.ReadFile(argsFile)
	if !strings.Contains(string(rawArgs), "-i pipe:0 -ss 0.500") {
		t.Errorf("expected intra-segment -ss 0.500 in ffmpeg args, got:\n%s", rawArgs)
	}
	if startedCount.Load() != 0 || endedCount.Load() != 0 {
		t.Errorf("unexpected events on HLS Seek: started=%d ended=%d", startedCount.Load(), endedCount.Load())
	}

	// Encrypted VOD HLS falls back to direct audio.OpenAt (input-side -ss before -i),
	// is NOT rejected as live, and must spawn only ONE ffmpeg for the seek (not two).
	t.Run("direct audio.OpenAt fallback on encrypted VOD HLS spawns one ffmpeg", func(t *testing.T) {
		encDirect, directArgs := taggedEncoder(t, 0xCD, 40)
		encClient := &http.Client{Transport: fakeTransport(func(r *http.Request) (*http.Response, error) {
			switch {
			case r.URL.Host == "soundcloud.com" && r.URL.Path == "/":
				return answer200(`<html><script crossorigin src="https://soundcloud.com/a.js"></script></html>`), nil
			case r.URL.Path == "/a.js":
				return answer200(`client_id:"abcdefghijklmnopqrstuvwxyz012345"`), nil
			case r.URL.Path == "/resolve":
				return answer200(`{"kind":"track","title":"Encrypted HLS","permalink_url":"https://soundcloud.com/a/enc","duration":5000,"media":{"transcodings":[{"url":"https://api-v2.soundcloud.com/media/enc","format":{"protocol":"hls","mime_type":"audio/mpeg"}}]}}`), nil
			case r.URL.Path == "/media/enc":
				return answer200(`{"url":"https://audio.invalid/enc.m3u8"}`), nil
			case r.URL.Path == "/enc.m3u8":
				return answerHLS("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-KEY:METHOD=AES-128,URI=\"https://audio.invalid/k\"\n#EXTINF:1.0,\nhttps://audio.invalid/p0.ts\n#EXT-X-ENDLIST\n"), nil
			}
			return answer200("audio"), nil
		})}
		eDir, err := New(Config{
			Voice:             quietManager(),
			DAVE:              NewDAVE(),
			HTTP:              encClient,
			AllowPrivateLinks: true,
			FFmpeg:            encDirect,
			Logger:            slog.New(slog.NewTextHandler(io.Discard, nil)),
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { eDir.Stop(1) })

		trDir, _, err := eDir.Play(context.Background(), Request{GuildID: 1, ChannelID: 100, Query: "https://soundcloud.com/a/enc"})
		if err != nil {
			t.Fatal(err)
		}
		oldS := trDir.stream
		<-oldS.Done()
		beforeData, _ := os.ReadFile(directArgs)
		runsBefore := bytes.Count(beforeData, []byte("-hide_banner"))

		if err := eDir.Seek(1, trDir, 1500*time.Millisecond); err != nil {
			t.Fatalf("Seek encrypted VOD HLS: %v", err)
		}
		sDir := waitStreamSwap(t, eDir, trDir, oldS)
		<-sDir.Done()
		afterData, err := os.ReadFile(directArgs)
		if err != nil {
			t.Fatal(err)
		}
		if runs := bytes.Count(afterData, []byte("-hide_banner")) - runsBefore; runs != 1 {
			t.Errorf("encrypted VOD HLS seek spawned %d ffmpeg processes, want 1:\n%s", runs, afterData)
		}
		if !strings.Contains(string(afterData), "-ss 1.500 -i https://audio.invalid/enc.m3u8") {
			t.Errorf("expected input-side -ss 1.500 before -i in ffmpeg args, got:\n%s", afterData)
		}
	})
}

func TestAutoplaySanitizesPrivateDisplayLink(t *testing.T) {
	enc, _ := taggedEncoder(t, 0x33, 20)
	client := &http.Client{Transport: fakeTransport(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.URL.Host == "soundcloud.com" && r.URL.Path == "/":
			return answer200(`<html><script crossorigin src="https://soundcloud.com/a.js"></script></html>`), nil
		case r.URL.Path == "/a.js":
			return answer200(`client_id:"abcdefghijklmnopqrstuvwxyz012345"`), nil
		case r.URL.Path == "/resolve":
			return answer200(`{"kind":"track","title":"Secret Pick","permalink_url":"https://soundcloud.com/artist/demo/s-TopSecretToken?secret_token=s-TopSecretToken","sharing":"private","duration":2000,"media":{"transcodings":[{"url":"https://api-v2.soundcloud.com/media/1","format":{"protocol":"progressive","mime_type":"audio/mpeg"}}]}}`), nil
		case r.URL.Path == "/media/1":
			return answer200(`{"url":"https://audio.invalid/sc"}`), nil
		}
		return answer200("audio"), nil
	})}
	e, err := New(Config{
		Voice:             quietManager(),
		DAVE:              NewDAVE(),
		HTTP:              client,
		AllowPrivateLinks: true,
		FFmpeg:            enc,
		Logger:            slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.Stop(1) })

	if _, err := e.join(context.Background(), 1, 100, time.Hour); err != nil {
		t.Fatal(err)
	}
	tr, place, err := e.Play(context.Background(), Request{
		GuildID:   1,
		ChannelID: 100,
		Query:     "https://soundcloud.com/artist/demo/s-TopSecretToken",
		Autoplay:  true,
	})
	if err != nil || place != 0 {
		t.Fatalf("Play autoplay = place %d, %v", place, err)
	}
	if link := tr.Song().Link; strings.Contains(link, "TopSecretToken") || strings.Contains(link, "secret_token") {
		t.Errorf("autoplay leaked private token into Track.Song().Link = %q", link)
	}
}

func TestSeekTruncatedCachedTargetFrameFallsBackToNetwork(t *testing.T) {
	cacheDir := t.TempDir()
	enc, _ := taggedEncoder(t, 0x44, 50)
	var liveFetches atomic.Int32
	client := &http.Client{Transport: fakeTransport(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/youtubei/v1/player":
			return answer200(`{"playabilityStatus":{"status":"OK"},"videoDetails":{"title":"Corrupt","lengthSeconds":"2"},"streamingData":{"expiresInSeconds":"21600","adaptiveFormats":[{"mimeType":"audio/mp4","bitrate":128000,"url":"https://audio.invalid/a"}]}}`), nil
		case "/a":
			liveFetches.Add(1)
			return answer200("audio"), nil
		}
		return answer200(`{}`), nil
	})}

	// Build an LBY2 cache file with matching totalSize, valid frame 0, and frame 1
	// declaring a huge payload (truncated before EOF) so OpenStreamAt scans past
	// frame 0 cleanly, then readCached fails on frame 1 -> WaitReady rejects it.
	c, err := audio.OpenCache(cacheDir, 10<<20)
	if err != nil {
		t.Fatal(err)
	}
	link := songs.WatchLink("corrupttgt1")
	rec, err := c.Record(link, []byte(`{"id":"corrupttgt1","link":"`+link+`","title":"Corrupt","length":2000000000}`), 0)
	if err != nil {
		t.Fatal(err)
	}
	rec.WriteFrame([]byte{0x44, 0x00})
	rec.WriteFrame([]byte{0x44, 0x01, 0x02, 0x03})
	if err := rec.Commit(); err != nil {
		t.Fatal(err)
	}
	// Overwrite frame 1's length header in place (keeping exact totalSize!) to 500 bytes (> remaining bytes).
	entries, err := os.ReadDir(cacheDir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("cache entries = %d, %v", len(entries), err)
	}
	cacheFile := filepath.Join(cacheDir, entries[0].Name())
	raw, err := os.ReadFile(cacheFile)
	if err != nil {
		t.Fatal(err)
	}
	// Last bytes are: [0x00,0x04] [44,01,02,03] [0x00,0x00] -> change 0x0004 to 0x01f4 (500).
	idx := len(raw) - 8
	binary.BigEndian.PutUint16(raw[idx:idx+2], 500)
	if err := os.WriteFile(cacheFile, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	var endedCount atomic.Int32
	e, err := New(Config{
		Voice:             quietManager(),
		DAVE:              NewDAVE(),
		HTTP:              client,
		AllowPrivateLinks: true,
		FFmpeg:            enc,
		SongCache:         cacheDir,
		SongCacheSize:     10 << 20,
		Events:            app{ended: func(*Track, End) { endedCount.Add(1) }},
		Logger:            slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.Stop(1) })

	// Play from network first so we have a healthy playing track, then copy its key into cache?
	// Playing link hits cache frame 0 first; keep healthy track on another engine or play network track with same song link.
	p, err := e.join(context.Background(), 1, 100, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	sHealthy := bufferedStream(t, silentEncoder(t))
	tr := &Track{
		e:      e,
		song:   songs.Song{ID: "corrupttgt1", Link: link, Title: "Corrupt", Length: 2 * time.Second},
		stream: sHealthy,
	}
	e.mu.Lock()
	p.playLocked(tr, nil)
	e.mu.Unlock()

	// Seek to 20ms (frame 1, which has valid header length 500 but truncated payload).
	// WaitReady catches readCached's error, drops the corrupt cache file, and falls back
	// to network re-resolve without ending the healthy track!
	if err := e.Seek(1, tr, 20*time.Millisecond); err != nil {
		t.Fatalf("Seek on corrupt target frame: %v", err)
	}
	sNew := waitStreamSwap(t, e, tr, sHealthy)
	<-sNew.Done()
	if liveFetches.Load() != 1 {
		t.Errorf("live fetches = %d, want 1 fallback fetch", liveFetches.Load())
	}
	if endedCount.Load() != 0 {
		t.Errorf("Ended fired %d times, want 0", endedCount.Load())
	}
	if e.hasCached(link) {
		t.Error("corrupt cache file was not dropped")
	}
}

func TestSeekSurvivingStreamKeepsPublishingRefreshAfterFailedSeek(t *testing.T) {
	enc, _ := taggedEncoder(t, 0x66, 40)
	var playerCalls, v1Calls, v2Calls atomic.Int32
	var expireV1 atomic.Bool
	var failPlaylist atomic.Bool
	p1Gate := make(chan struct{})
	p1Entered := make(chan struct{}, 2)

	client := &http.Client{Transport: fakeTransport(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.URL.Host == "soundcloud.com" && r.URL.Path == "/":
			return answer200(`<html><script crossorigin src="https://soundcloud.com/a.js"></script></html>`), nil
		case r.URL.Path == "/a.js":
			return answer200(`client_id:"abcdefghijklmnopqrstuvwxyz012345"`), nil
		case r.URL.Path == "/resolve":
			return answer200(`{"kind":"track","title":"Survive","permalink_url":"https://soundcloud.com/a/survive","duration":4000,"media":{"transcodings":[{"url":"https://api-v2.soundcloud.com/media/survive","format":{"protocol":"hls","mime_type":"audio/mpeg"}}]}}`), nil
		case r.URL.Path == "/media/survive":
			if playerCalls.Add(1) == 1 {
				return answer200(`{"url":"https://audio.invalid/v1.m3u8"}`), nil
			}
			return answer200(`{"url":"https://audio.invalid/v2.m3u8"}`), nil
		case r.URL.Path == "/v1.m3u8":
			v1Calls.Add(1)
			if failPlaylist.Load() {
				// Only 1s of #EXTINF so Seek(3s) fails with ErrPastEnd without replacing the original stream.
				return answerHLS("#EXTM3U\n#EXTINF:1.0,\nhttps://audio.invalid/p0.ts?v=1\n#EXT-X-ENDLIST\n"), nil
			}
			return answerHLS("#EXTM3U\n#EXTINF:1.0,\nhttps://audio.invalid/p0.ts?v=1\n#EXTINF:1.0,\nhttps://audio.invalid/p1.ts?v=1\n#EXT-X-ENDLIST\n"), nil
		case r.URL.Path == "/v2.m3u8":
			v2Calls.Add(1)
			return answerHLS("#EXTM3U\n#EXTINF:1.0,\nhttps://audio.invalid/p0.ts?v=2\n#EXTINF:1.0,\nhttps://audio.invalid/p1.ts?v=2\n#EXT-X-ENDLIST\n"), nil
		case r.URL.Path == "/p0.ts":
			return answerHLS("p0"), nil
		case r.URL.Path == "/p1.ts":
			if r.URL.Query().Get("v") == "1" {
				select {
				case p1Entered <- struct{}{}:
				default:
				}
				<-p1Gate
				if expireV1.Load() {
					return &http.Response{StatusCode: http.StatusForbidden, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("expired"))}, nil
				}
			}
			return answerHLS("p1"), nil
		}
		return answerHLS("audio"), nil
	})}

	e, err := New(Config{
		Voice:             quietManager(),
		DAVE:              NewDAVE(),
		HTTP:              client,
		AllowPrivateLinks: true,
		FFmpeg:            enc,
		Logger:            slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	p1Closed := false
	closeP1 := func() {
		if !p1Closed {
			p1Closed = true
			close(p1Gate)
		}
	}
	t.Cleanup(func() {
		closeP1()
		e.Stop(1)
	})

	tr, _, err := e.Play(context.Background(), Request{GuildID: 1, ChannelID: 100, Query: "https://soundcloud.com/a/survive"})
	if err != nil {
		t.Fatal(err)
	}
	origStream := tr.stream
	<-p1Entered

	// 1. Trigger a failed Seek (bumps seekGen, original stream survives!).
	failPlaylist.Store(true)
	if err := e.Seek(1, tr, 3*time.Second); err != nil {
		t.Fatalf("Seek(3s): %v", err)
	}
	waitSeekIdle(t, e, tr)

	// 2. Now expire p1 on the surviving original stream so its reactive 403 refresh
	//    fetches v2.m3u8. Even though seekGen was bumped by the failed Seek, the
	//    surviving stream still owns tr.stream and must publish v2.m3u8 onto tr.song.Audio!
	failPlaylist.Store(false)
	expireV1.Store(true)
	closeP1()
	<-origStream.Done()

	if got := tr.Song().Audio.URL; got != "https://audio.invalid/v2.m3u8" {
		t.Fatalf("surviving stream refresh didn't publish after failed Seek: Audio.URL = %q, want v2.m3u8", got)
	}
	// 3. A subsequent Seek goes straight to v2.m3u8 without touching v1.m3u8.
	v1Before := v1Calls.Load()
	v2Before := v2Calls.Load()
	if err := e.Seek(1, tr, 0); err != nil {
		t.Fatalf("Seek(0): %v", err)
	}
	_ = waitStreamSwap(t, e, tr, origStream)
	if v1Calls.Load() != v1Before || v2Calls.Load() != v2Before+1 {
		t.Errorf("Seek after surviving refresh: v1 %d->%d, v2 %d->%d; want direct v2 hit",
			v1Before, v1Calls.Load(), v2Before, v2Calls.Load())
	}
}

func TestSeekPausedStaysPausedAndGuardsStaleIdleCallback(t *testing.T) {
	cacheDir := t.TempDir()
	enc, _ := taggedEncoder(t, 0xDD, 100)
	client := &http.Client{Transport: fakeTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/youtubei/v1/player" {
			return answer200(`{"playabilityStatus":{"status":"OK"},"videoDetails":{"title":"Paused","lengthSeconds":"2"},"streamingData":{"expiresInSeconds":"21600","adaptiveFormats":[{"mimeType":"audio/mp4","bitrate":128000,"url":"https://audio.invalid/a"}]}}`), nil
		}
		return answer200("audio"), nil
	})}

	// Seed disk cache first so we test cached paused seek.
	e1 := cachedEngine(t, client, enc, cacheDir, 10<<20)
	t1, _, err := e1.Play(context.Background(), Request{GuildID: 1, ChannelID: 100, Query: songs.WatchLink("seekpause01")})
	if err != nil {
		t.Fatal(err)
	}
	if _, serr := drainOpus(t, t1.stream); serr != nil {
		t.Fatal(serr)
	}
	e1.Stop(1)

	e := cachedEngine(t, client, enc, cacheDir, 10<<20)
	tr, _, err := e.Play(context.Background(), Request{GuildID: 1, ChannelID: 100, Query: songs.WatchLink("seekpause01")})
	if err != nil {
		t.Fatal(err)
	}
	f := playerFrames(t, e, 1)
	_ = nextFrame(t, f)

	paused, ok := e.Pause(1, tr)
	if !ok || !paused {
		t.Fatalf("Pause = %v, %v; want true, true", paused, ok)
	}
	if err := e.Seek(1, tr, 600*time.Millisecond); err != nil {
		t.Fatalf("Seek while paused: %v", err)
	}
	// Simulate an expired AfterFunc pause callback acquiring e.mu right after
	// Seek reset MaxPause: it must NOT disconnect the freshly sought player.
	e.mu.Lock()
	p := e.players[1]
	e.mu.Unlock()
	e.leaveIfIdle(1, p)
	if now, ok := e.Playing(1); !ok || now != tr {
		t.Fatal("stale leaveIfIdle callback disconnected freshly sought paused track")
	}

	// Still paused: ProvideOpusFrame returns silence, Played is already 600ms.
	if got := tr.Played(); got != 600*time.Millisecond {
		t.Errorf("Played while paused after Seek = %v, want 600ms", got)
	}
	if frame, err := f.ProvideOpusFrame(); frame != nil || err != nil {
		t.Errorf("ProvideOpusFrame while paused = %x, %v; want nil, nil", frame, err)
	}
	e.mu.Lock()
	stillPaused := e.players[1].paused
	e.mu.Unlock()
	if !stillPaused {
		t.Error("player unpaused after Seek")
	}

	// Resume: plays from frame 30 (600ms) and Played advances to 620ms.
	paused, ok = e.Pause(1, tr)
	if !ok || paused {
		t.Fatalf("Resume = %v, %v; want false, true", paused, ok)
	}
	if got := nextFrame(t, f); !bytes.Equal(got, []byte{0xDD, 30}) {
		t.Errorf("first frame on resume = %x, want [dd 1e]", got)
	}
	if got := tr.Played(); got != 620*time.Millisecond {
		t.Errorf("Played after 1 resumed frame = %v, want 620ms", got)
	}

	// Non-cached async Seek while paused: finishSeek completes in the background
	// and must keep the player paused until explicitly resumed.
	t.Run("async network seek while paused", func(t *testing.T) {
		eNet, err := New(Config{
			Voice:             quietManager(),
			DAVE:              NewDAVE(),
			HTTP:              client,
			AllowPrivateLinks: true,
			FFmpeg:            enc,
			Logger:            slog.New(slog.NewTextHandler(io.Discard, nil)),
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { eNet.Stop(1) })

		trNet, _, err := eNet.Play(context.Background(), Request{GuildID: 1, ChannelID: 100, Query: songs.WatchLink("seekpause02")})
		if err != nil {
			t.Fatal(err)
		}
		oldNet := trNet.stream
		fNet := playerFrames(t, eNet, 1)
		_ = nextFrame(t, fNet)
		if paused, ok := eNet.Pause(1, trNet); !ok || !paused {
			t.Fatalf("Pause = %v, %v", paused, ok)
		}
		if err := eNet.Seek(1, trNet, 400*time.Millisecond); err != nil {
			t.Fatalf("Seek while paused: %v", err)
		}
		_ = waitStreamSwap(t, eNet, trNet, oldNet)
		if frame, err := fNet.ProvideOpusFrame(); frame != nil || err != nil {
			t.Errorf("ProvideOpusFrame while paused after async Seek = %x, %v; want nil, nil", frame, err)
		}
		if got := trNet.Played(); got != 400*time.Millisecond {
			t.Errorf("Played while paused = %v, want 400ms", got)
		}
		if paused, ok := eNet.Pause(1, trNet); !ok || paused {
			t.Fatalf("Resume = %v, %v", paused, ok)
		}
		if got := nextFrame(t, fNet); !bytes.Equal(got, []byte{0xDD, 0}) {
			t.Errorf("first frame on resume = %x, want [dd 00]", got)
		}
		if got := trNet.Played(); got != 420*time.Millisecond {
			t.Errorf("Played after 1 resumed frame = %v, want 420ms", got)
		}
	})
}

func TestSeekPreservesGaplessNextAndUnfiredStarted(t *testing.T) {
	cacheDir := t.TempDir()
	encA, _ := taggedEncoder(t, 0x11, 100)
	encB, _ := taggedEncoder(t, 0x22, 20)

	client := &http.Client{Transport: fakeTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/youtubei/v1/player" {
			body, _ := io.ReadAll(r.Body)
			if strings.Contains(string(body), "gapless0001") {
				return answer200(`{"playabilityStatus":{"status":"OK"},"videoDetails":{"title":"Song A","lengthSeconds":"2"},"streamingData":{"expiresInSeconds":"21600","adaptiveFormats":[{"mimeType":"audio/mp4","bitrate":128000,"url":"https://audio.invalid/a"}]}}`), nil
			}
			return answer200(`{"playabilityStatus":{"status":"OK"},"videoDetails":{"title":"Song B","lengthSeconds":"1"},"streamingData":{"expiresInSeconds":"21600","adaptiveFormats":[{"mimeType":"audio/mp4","bitrate":128000,"url":"https://audio.invalid/b"}]}}`), nil
		}
		return answer200("audio"), nil
	})}

	for _, seed := range []struct {
		id, enc string
	}{
		{"gapless0001", encA},
		{"gapless0002", encB},
	} {
		es := cachedEngine(t, client, seed.enc, cacheDir, 10<<20)
		ts, _, err := es.Play(context.Background(), Request{GuildID: 1, ChannelID: 100, Query: songs.WatchLink(seed.id)})
		if err != nil {
			t.Fatal(err)
		}
		if _, serr := drainOpus(t, ts.stream); serr != nil {
			t.Fatal(serr)
		}
		es.Stop(1)
	}

	ended := make(chan *Track, 4)
	started := make(chan *Track, 4)
	e, err := New(Config{
		Voice:             quietManager(),
		DAVE:              NewDAVE(),
		HTTP:              client,
		AllowPrivateLinks: true,
		FFmpeg:            encA,
		SongCache:         cacheDir,
		SongCacheSize:     10 << 20,
		Events: app{
			started: func(tr *Track) { started <- tr },
			ended:   func(tr *Track, _ End) { ended <- tr },
		},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.Stop(1) })

	tA, _, err := e.Play(context.Background(), Request{GuildID: 1, ChannelID: 100, Query: songs.WatchLink("gapless0001")})
	if err != nil {
		t.Fatal(err)
	}
	tB, place, err := e.Play(context.Background(), Request{GuildID: 1, ChannelID: 100, Query: songs.WatchLink("gapless0002")})
	if err != nil || place != 1 {
		t.Fatalf("Play B = place %d, %v", place, err)
	}
	nextStream := waitStream(t, e, tB)
	<-nextStream.Done()
	f := playerFrames(t, e, 1)

	// Install an unfired started callback (like playNow's) before any frame is played,
	// then Seek and verify replace preserved it so it fires on the first played frame.
	startedFired := make(chan struct{}, 1)
	f.mu.Lock()
	f.started = func() { startedFired <- struct{}{} }
	f.hasStarted.Store(true)
	f.mu.Unlock()

	// Seek Song A to frame 98 (1960 ms — 2 frames left).
	if err := e.Seek(1, tA, 1960*time.Millisecond); err != nil {
		t.Fatalf("Seek A: %v", err)
	}
	f.mu.Lock()
	queued := f.next
	f.mu.Unlock()
	if queued != opus(nextStream) {
		t.Fatal("Seek disturbed queue[0]'s prepared stream")
	}

	// Drain Song A's last 2 frames (98, 99).
	for _, wantIdx := range []byte{98, 99} {
		if got := nextFrame(t, f); !bytes.Equal(got, []byte{0x11, wantIdx}) {
			t.Fatalf("Song A frame = %x, want [11 %02x]", got, wantIdx)
		}
	}
	select {
	case <-startedFired:
	case <-time.After(2 * time.Second):
		t.Error("frames.replace cleared unfired started callback")
	}
	<-tA.stream.Done()

	// Next single ProvideOpusFrame call must seamlessly return Song B's frame 0 (gapless!).
	got, err := f.ProvideOpusFrame()
	if err != nil || !bytes.Equal(got, []byte{0x22, 0}) {
		t.Fatalf("handover frame = %x, %v; want Song B's frame 0 [22 00]", got, err)
	}
	select {
	case gotEnded := <-ended:
		if gotEnded != tA {
			t.Errorf("Ended = %v, want Song A", gotEnded)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Ended didn't fire for Song A")
	}
	select {
	case gotStarted := <-started:
		if gotStarted != tB {
			t.Errorf("Started = %v, want Song B", gotStarted)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Started didn't fire for Song B")
	}
}

func TestSeekDoesNotResurrectSkippedTrack(t *testing.T) {
	encA, _ := taggedEncoder(t, 0xA1, 50)
	client := &http.Client{Transport: fakeTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/youtubei/v1/player" {
			return answer200(`{"playabilityStatus":{"status":"OK"},"videoDetails":{"title":"Song","lengthSeconds":"2"},"streamingData":{"expiresInSeconds":"21600","adaptiveFormats":[{"mimeType":"audio/mp4","bitrate":128000,"url":"https://audio.invalid/a"}]}}`), nil
		}
		return answer200("audio"), nil
	})}
	ended := make(chan End, 4)
	started := make(chan *Track, 4)
	e, err := New(Config{
		Voice:             quietManager(),
		DAVE:              NewDAVE(),
		HTTP:              client,
		AllowPrivateLinks: true,
		FFmpeg:            encA,
		Events: app{
			started: func(tr *Track) { started <- tr },
			ended:   func(_ *Track, end End) { ended <- end },
		},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.Stop(1) })

	t1, _, err := e.Play(context.Background(), Request{GuildID: 1, ChannelID: 100, Query: songs.WatchLink("skipseek001")})
	if err != nil {
		t.Fatal(err)
	}
	t2, _, err := e.Play(context.Background(), Request{GuildID: 1, ChannelID: 100, Query: songs.WatchLink("skipseek002")})
	if err != nil {
		t.Fatal(err)
	}
	s2 := waitStream(t, e, t2)
	<-s2.Done()
	f := playerFrames(t, e, 1)
	_ = nextFrame(t, f)

	// Skip with SkippedBy == 0 (valid!) and immediately call Seek and Pause
	// BEFORE the next 20 ms voice tick observes EOF on t1.stream.
	if !e.Skip(1, 0) {
		t.Fatal("Skip returned false")
	}
	if e.Skip(1, 99) {
		t.Error("second Skip before voice tick should return false")
	}
	if err := e.Seek(1, t1, 0); !errors.Is(err, ErrNotPlaying) {
		t.Fatalf("Seek after Skip before voice tick = %v, want ErrNotPlaying", err)
	}
	if _, ok := e.Pause(1, t1); ok {
		t.Error("Pause after Skip before voice tick returned ok=true")
	}

	// Next voice tick must move straight to t2 without resurrecting t1.
	_ = nextFrame(t, f)
	if now, ok := e.Playing(1); !ok || now != t2 {
		t.Fatalf("Playing after tick = %v (%v), want t2", now, ok)
	}
	select {
	case <-ended:
	case <-time.After(2 * time.Second):
		t.Fatal("Ended didn't fire for skipped t1")
	}
	select {
	case got := <-started:
		if got != t2 {
			t.Errorf("Started = %v, want t2", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Started didn't fire for t2")
	}
}

func TestSeekValidationLiveUnknownLengthAndStaleTrack(t *testing.T) {
	enc, _ := taggedEncoder(t, 0xEE, 50)
	ytdlpLive := filepath.Join(t.TempDir(), "yt-dlp-live")
	if err := os.WriteFile(ytdlpLive, []byte("#!/bin/sh\nprintf '%s' '{\"title\":\"Live Stream\",\"webpage_url\":\"https://radio.invalid/live\",\"url\":\"https://audio.invalid/live\",\"protocol\":\"https\",\"is_live\":true}'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: fakeTransport(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.URL.Path == "/youtubei/v1/player":
			body, _ := io.ReadAll(r.Body)
			if strings.Contains(string(body), "unknownlen1") {
				return answer200(`{"playabilityStatus":{"status":"OK"},"videoDetails":{"title":"Unknown Len","lengthSeconds":"0"},"streamingData":{"expiresInSeconds":"21600","adaptiveFormats":[{"mimeType":"audio/mp4","bitrate":128000,"url":"https://audio.invalid/u"}]}}`), nil
			}
			return answer200(`{"playabilityStatus":{"status":"OK"},"videoDetails":{"title":"Bounded","lengthSeconds":"2"},"streamingData":{"expiresInSeconds":"21600","adaptiveFormats":[{"mimeType":"audio/mp4","bitrate":128000,"url":"https://audio.invalid/a"}]}}`), nil
		case r.URL.Host == "soundcloud.com" && r.URL.Path == "/":
			return answer200(`<html><script crossorigin src="https://soundcloud.com/a.js"></script></html>`), nil
		case r.URL.Path == "/a.js":
			return answer200(`client_id:"abcdefghijklmnopqrstuvwxyz012345"`), nil
		case r.URL.Path == "/resolve":
			u := r.URL.Query().Get("url")
			switch {
			case strings.Contains(u, "live-enc"):
				return answer200(`{"kind":"track","title":"Enc Live","permalink_url":"https://soundcloud.com/a/live-enc","duration":0,"media":{"transcodings":[{"url":"https://api-v2.soundcloud.com/media/live-enc","format":{"protocol":"hls","mime_type":"audio/mpeg"}}]}}`), nil
			case strings.Contains(u, "live-br"):
				return answer200(`{"kind":"track","title":"BR Live","permalink_url":"https://soundcloud.com/a/live-br","duration":0,"media":{"transcodings":[{"url":"https://api-v2.soundcloud.com/media/live-br","format":{"protocol":"hls","mime_type":"audio/mpeg"}}]}}`), nil
			default:
				return answer200(`{"kind":"track","title":"Live Radio","permalink_url":"https://soundcloud.com/a/live","duration":0,"media":{"transcodings":[{"url":"https://api-v2.soundcloud.com/media/live","format":{"protocol":"hls","mime_type":"audio/mpeg"}}]}}`), nil
			}
		case r.URL.Path == "/media/live":
			return answer200(`{"url":"https://audio.invalid/live.m3u8"}`), nil
		case r.URL.Path == "/media/live-enc":
			return answer200(`{"url":"https://audio.invalid/live-enc.m3u8"}`), nil
		case r.URL.Path == "/media/live-br":
			return answer200(`{"url":"https://audio.invalid/live-br.m3u8"}`), nil
		case r.URL.Path == "/live.m3u8":
			return answerHLS("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXTINF:1.0,\nhttps://audio.invalid/live0.ts\n"), nil
		case r.URL.Path == "/live-enc.m3u8":
			return answerHLS("#EXTM3U\n#EXT-X-KEY:METHOD=AES-128,URI=\"https://audio.invalid/k\"\n#EXTINF:1.0,\nhttps://audio.invalid/live0.ts\n"), nil
		case r.URL.Path == "/live-br.m3u8":
			return answerHLS("#EXTM3U\n#EXTINF:1.0,\n#EXT-X-BYTERANGE:100@0\nhttps://audio.invalid/live0.ts\n"), nil
		}
		return answer200("audio"), nil
	})}

	e, err := New(Config{
		Voice:             quietManager(),
		DAVE:              NewDAVE(),
		HTTP:              client,
		AllowPrivateLinks: true,
		FFmpeg:            enc,
		YTDLP:             ytdlpLive,
		Logger:            slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.Stop(1) })

	if err := e.Seek(1, nil, 0); !errors.Is(err, ErrNotPlaying) {
		t.Errorf("Seek(nil) = %v, want ErrNotPlaying", err)
	}

	t1, _, err := e.Play(context.Background(), Request{GuildID: 1, ChannelID: 100, Query: songs.WatchLink("seekval0001")})
	if err != nil {
		t.Fatal(err)
	}
	t2, place, err := e.Play(context.Background(), Request{GuildID: 1, ChannelID: 100, Query: songs.WatchLink("seekval0002")})
	if err != nil || place != 1 {
		t.Fatalf("Play queued = place %d, %v", place, err)
	}

	if err := e.Seek(999, t1, 0); !errors.Is(err, ErrNotPlaying) {
		t.Errorf("Seek wrong guild = %v, want ErrNotPlaying", err)
	}
	if err := e.Seek(1, t2, 0); !errors.Is(err, ErrNotPlaying) {
		t.Errorf("Seek queued track = %v, want ErrNotPlaying", err)
	}
	if err := e.Seek(1, t1, -time.Millisecond); !errors.Is(err, ErrCantSeek) {
		t.Errorf("Seek(-1ms) = %v, want ErrCantSeek", err)
	}
	if err := e.Seek(1, t1, 2*time.Second); !errors.Is(err, ErrCantSeek) {
		t.Errorf("Seek(Length) = %v, want ErrCantSeek", err)
	}
	if err := e.Seek(1, t1, 5*time.Second); !errors.Is(err, ErrCantSeek) {
		t.Errorf("Seek(>Length) = %v, want ErrCantSeek", err)
	}

	// Simulate frames.runOut having already moved on before moved acquires e.mu:
	// both Seek and Skip must reject t1 without touching s2 or crediting t1.skipped.
	f := playerFrames(t, e, 1)
	s2 := waitStream(t, e, t2)
	f.mu.Lock()
	f.setSongLocked(s2)
	f.mu.Unlock()
	if err := e.Seek(1, t1, 0); !errors.Is(err, ErrNotPlaying) {
		t.Errorf("Seek after frames moved on = %v, want ErrNotPlaying", err)
	}
	if e.Skip(1, 77) {
		t.Error("Skip after frames moved on returned true")
	}
	e.mu.Lock()
	t1Skipped := t1.skipped
	e.mu.Unlock()
	if t1Skipped != 0 {
		t.Errorf("Skip during handover window credited SkippedBy = %d, want 0", t1Skipped)
	}
	if cur := f.current(); cur != opus(s2) {
		t.Error("rejected Seek/Skip disturbed the newly active stream in frames")
	}

	e.Stop(1)
	if err := e.Seek(1, t1, 0); !errors.Is(err, ErrNotPlaying) {
		t.Errorf("Seek after Stop = %v, want ErrNotPlaying", err)
	}

	// Plain live HLS, encrypted live HLS, byte-range live HLS, and yt-dlp is_live
	// must all be rejected with ErrCantSeek while preserving the active stream.
	for _, tc := range []struct {
		name  string
		query string
	}{
		{"plain live HLS", "https://soundcloud.com/a/live"},
		{"encrypted live HLS", "https://soundcloud.com/a/live-enc"},
		{"byte-range live HLS", "https://soundcloud.com/a/live-br"},
		{"yt-dlp is_live HTTP", "https://radio.invalid/live"},
	} {
		tr, _, err := e.Play(context.Background(), Request{GuildID: 1, ChannelID: 100, Query: tc.query})
		if err != nil {
			t.Fatalf("%s Play: %v", tc.name, err)
		}
		active := tr.stream
		if err := e.Seek(1, tr, 0); !errors.Is(err, ErrCantSeek) {
			t.Errorf("%s Seek(0) = %v, want ErrCantSeek", tc.name, err)
		}
		if tr.stream != active || playerFrames(t, e, 1).current() != opus(active) {
			t.Errorf("%s rejected Seek disturbed the active stream", tc.name)
		}
		e.Stop(1)
	}

	// Unknown-length non-live stream: at > 0 returns ErrCantSeek (keeping active stream),
	// while at == 0 restart works.
	trUnk, _, err := e.Play(context.Background(), Request{GuildID: 1, ChannelID: 100, Query: songs.WatchLink("unknownlen1")})
	if err != nil {
		t.Fatalf("Play unknown length: %v", err)
	}
	origUnk := trUnk.stream
	if err := e.Seek(1, trUnk, time.Second); !errors.Is(err, ErrCantSeek) {
		t.Errorf("Seek(>0 on unknown length) = %v, want ErrCantSeek", err)
	}
	if trUnk.stream != origUnk {
		t.Error("rejected Seek on unknown length disturbed active stream")
	}
	if err := e.Seek(1, trUnk, 0); err != nil {
		t.Errorf("Seek(0 on unknown length non-live) = %v, want nil", err)
	}
	_ = waitStreamSwap(t, e, trUnk, origUnk)
}

func TestSeekRapidStaleCompletionSkipStopAndFailure(t *testing.T) {
	enc, _ := taggedEncoder(t, 0xFF, 40)

	type event struct {
		kind  string
		track *Track
		end   End
	}

	// 1. Rapid double Seek: truly gate the first worker before installation, let
	//    the second seek install and play, then release the first worker and verify
	//    its stream is discarded without disturbing playback or emitting events.
	t.Run("stale seek completion is discarded cleanly", func(t *testing.T) {
		g1 := make(chan struct{})
		g1Entered := make(chan struct{}, 2)
		g1Returned := make(chan struct{}, 2)
		var plCalls atomic.Int32
		client := &http.Client{Transport: fakeTransport(func(r *http.Request) (*http.Response, error) {
			switch {
			case r.URL.Host == "soundcloud.com" && r.URL.Path == "/":
				return answer200(`<html><script crossorigin src="https://soundcloud.com/a.js"></script></html>`), nil
			case r.URL.Path == "/a.js":
				return answer200(`client_id:"abcdefghijklmnopqrstuvwxyz012345"`), nil
			case r.URL.Path == "/resolve":
				return answer200(`{"kind":"track","title":"Rapid","permalink_url":"https://soundcloud.com/a/rapid","duration":5000,"media":{"transcodings":[{"url":"https://api-v2.soundcloud.com/media/rapid","format":{"protocol":"hls","mime_type":"audio/mpeg"}}]}}`), nil
			case r.URL.Path == "/media/rapid":
				return answer200(`{"url":"https://audio.invalid/rapid.m3u8"}`), nil
			case r.URL.Path == "/rapid.m3u8":
				n := plCalls.Add(1)
				if n == 2 {
					// First seek blocks here even if its context is canceled, so we test
					// stale completion after the second seek already installed!
					select {
					case g1Entered <- struct{}{}:
					default:
					}
					<-g1
					defer func() {
						select {
						case g1Returned <- struct{}{}:
						default:
						}
					}()
				}
				return answerHLS("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXTINF:2.0,\nhttps://audio.invalid/p0.ts\n#EXTINF:2.0,\nhttps://audio.invalid/p1.ts\n#EXT-X-ENDLIST\n"), nil
			}
			return answerHLS("audio"), nil
		})}
		var evCount atomic.Int32
		e, err := New(Config{
			Voice:             quietManager(),
			DAVE:              NewDAVE(),
			HTTP:              client,
			AllowPrivateLinks: true,
			FFmpeg:            enc,
			Events: app{
				started: func(*Track) { evCount.Add(1) },
				ended:   func(*Track, End) { evCount.Add(1) },
			},
			Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		})
		if err != nil {
			t.Fatal(err)
		}
		g1Closed := false
		closeG1 := func() {
			if !g1Closed {
				g1Closed = true
				close(g1)
			}
		}
		t.Cleanup(func() {
			closeG1()
			e.Stop(1)
		})

		tr, _, err := e.Play(context.Background(), Request{GuildID: 1, ChannelID: 100, Query: "https://soundcloud.com/a/rapid"})
		if err != nil {
			t.Fatal(err)
		}
		orig := tr.stream

		if err := e.Seek(1, tr, 500*time.Millisecond); err != nil {
			t.Fatalf("first Seek: %v", err)
		}
		select {
		case <-g1Entered:
		case <-time.After(2 * time.Second):
			t.Fatal("first seek worker didn't enter playlist fetch")
		}

		// Second seek runs and installs while first worker is still blocked.
		if err := e.Seek(1, tr, 1500*time.Millisecond); err != nil {
			t.Fatalf("second Seek: %v", err)
		}
		winner := waitStreamSwap(t, e, tr, orig)
		f := playerFrames(t, e, 1)
		if got := nextFrame(t, f); !bytes.Equal(got, []byte{0xFF, 0}) {
			t.Errorf("frame after second Seek = %x, want [ff 00]", got)
		}
		if got := tr.Played(); got != 1520*time.Millisecond {
			t.Errorf("Played = %v, want 1520ms", got)
		}

		// Now release the stale first worker, wait for it to return, and verify
		// it doesn't disturb winner.
		closeG1()
		select {
		case <-g1Returned:
		case <-time.After(2 * time.Second):
			t.Fatal("stale first seek worker never resumed")
		}
		waitSeekIdle(t, e, tr)
		e.mu.Lock()
		cur := tr.stream
		e.mu.Unlock()
		if cur != winner || f.current() != opus(winner) {
			t.Error("stale first seek overwrote the winning stream")
		}
		if evCount.Load() != 0 {
			t.Errorf("unexpected events: %d", evCount.Load())
		}
	})

	// 2. Skip while an HLS Seek is blocked in flight cancels the seek's request
	//    and lets the next voice tick advance seamlessly to queue[0].
	t.Run("skip during in-flight HLS seek cancels request and advances", func(t *testing.T) {
		g2 := make(chan struct{})
		plEntered := make(chan struct{}, 2)
		reqCanceled := make(chan struct{}, 2)
		var seekPlCalls atomic.Int32
		hlsClient := &http.Client{Transport: fakeTransport(func(r *http.Request) (*http.Response, error) {
			switch {
			case r.URL.Host == "soundcloud.com" && r.URL.Path == "/":
				return answer200(`<html><script crossorigin src="https://soundcloud.com/a.js"></script></html>`), nil
			case r.URL.Path == "/a.js":
				return answer200(`client_id:"abcdefghijklmnopqrstuvwxyz012345"`), nil
			case r.URL.Path == "/resolve":
				return answer200(`{"kind":"track","title":"Slow HLS","permalink_url":"https://soundcloud.com/a/slow","duration":5000,"media":{"transcodings":[{"url":"https://api-v2.soundcloud.com/media/slow","format":{"protocol":"hls","mime_type":"audio/mpeg"}}]}}`), nil
			case r.URL.Path == "/media/slow":
				return answer200(`{"url":"https://audio.invalid/slow.m3u8"}`), nil
			case r.URL.Path == "/slow.m3u8":
				if seekPlCalls.Add(1) >= 2 {
					select {
					case plEntered <- struct{}{}:
					default:
					}
					select {
					case <-g2:
					case <-r.Context().Done():
						select {
						case reqCanceled <- struct{}{}:
						default:
						}
						return nil, r.Context().Err()
					}
				}
				return answerHLS("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXTINF:2.0,\nhttps://audio.invalid/p0.ts\n#EXT-X-ENDLIST\n"), nil
			case r.URL.Path == "/youtubei/v1/player":
				return answer200(`{"playabilityStatus":{"status":"OK"},"videoDetails":{"title":"Next","lengthSeconds":"5"},"streamingData":{"expiresInSeconds":"21600","adaptiveFormats":[{"mimeType":"audio/mp4","bitrate":128000,"url":"https://audio.invalid/next"}]}}`), nil
			}
			return answerHLS("audio"), nil
		})}
		ev := make(chan event, 8)
		eHLS, err := New(Config{
			Voice:             quietManager(),
			DAVE:              NewDAVE(),
			HTTP:              hlsClient,
			AllowPrivateLinks: true,
			FFmpeg:            enc,
			Events: app{
				started: func(tr *Track) { ev <- event{kind: "started", track: tr} },
				ended:   func(tr *Track, end End) { ev <- event{kind: "ended", track: tr, end: end} },
			},
			Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			close(g2)
			eHLS.Stop(1)
		})

		ta, _, err := eHLS.Play(context.Background(), Request{GuildID: 1, ChannelID: 100, Query: "https://soundcloud.com/a/slow"})
		if err != nil {
			t.Fatal(err)
		}
		tb, place, err := eHLS.Play(context.Background(), Request{GuildID: 1, ChannelID: 100, Query: songs.WatchLink("nextsong001")})
		if err != nil || place != 1 {
			t.Fatalf("Play next = %d, %v", place, err)
		}
		sb := waitStream(t, eHLS, tb)
		<-sb.Done()

		if err := eHLS.Seek(1, ta, 1*time.Second); err != nil {
			t.Fatalf("Seek HLS: %v", err)
		}
		select {
		case <-plEntered:
		case <-time.After(2 * time.Second):
			t.Fatal("finishSeek didn't start fetching playlist")
		}
		if !eHLS.Skip(1, 42) {
			t.Fatal("Skip during in-flight Seek returned false")
		}
		select {
		case <-reqCanceled:
		case <-time.After(2 * time.Second):
			t.Fatal("Skip didn't cancel in-flight seek HTTP request")
		}
		// Next voice tick observes EOF on closed ta.stream and promotes tb.
		_ = nextFrame(t, playerFrames(t, eHLS, 1))
		if now, ok := eHLS.Playing(1); !ok || now != tb {
			t.Fatalf("Playing after Skip tick = %v (%v), want tb", now, ok)
		}
		first := <-ev
		second := <-ev
		if first.kind != "ended" || first.track != ta || first.end.SkippedBy != 42 {
			t.Errorf("first event = %+v, want Ended(ta, SkippedBy: 42)", first)
		}
		if second.kind != "started" || second.track != tb {
			t.Errorf("second event = %+v, want Started(tb)", second)
		}
	})

	// 3. Failed async seek (e.g. HLS past actual end or network failure) must keep
	//    the existing stream playing cleanly with NO Ended/Started events.
	t.Run("failed async seek keeps current song playing with no events", func(t *testing.T) {
		var plCalls atomic.Int32
		failClient := &http.Client{Transport: fakeTransport(func(r *http.Request) (*http.Response, error) {
			switch {
			case r.URL.Host == "soundcloud.com" && r.URL.Path == "/":
				return answer200(`<html><script crossorigin src="https://soundcloud.com/a.js"></script></html>`), nil
			case r.URL.Path == "/a.js":
				return answer200(`client_id:"abcdefghijklmnopqrstuvwxyz012345"`), nil
			case r.URL.Path == "/resolve":
				return answer200(`{"kind":"track","title":"Flaky","permalink_url":"https://soundcloud.com/a/flaky","duration":5000,"media":{"transcodings":[{"url":"https://api-v2.soundcloud.com/media/flaky","format":{"protocol":"hls","mime_type":"audio/mpeg"}}]}}`), nil
			case r.URL.Path == "/media/flaky":
				return answer200(`{"url":"https://audio.invalid/flaky.m3u8"}`), nil
			case r.URL.Path == "/flaky.m3u8":
				if plCalls.Add(1) >= 2 {
					// Return a playlist whose total #EXTINF (1s) is shorter than the 3s seek -> ErrPastEnd.
					return answerHLS("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXTINF:1.0,\nhttps://audio.invalid/p0.ts\n#EXT-X-ENDLIST\n"), nil
				}
				return answerHLS("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXTINF:1.0,\nhttps://audio.invalid/p0.ts\n#EXT-X-ENDLIST\n"), nil
			}
			return answerHLS("audio"), nil
		})}
		var evCount atomic.Int32
		eFail, err := New(Config{
			Voice:             quietManager(),
			DAVE:              NewDAVE(),
			HTTP:              failClient,
			AllowPrivateLinks: true,
			FFmpeg:            enc,
			Events: app{
				started: func(*Track) { evCount.Add(1) },
				ended:   func(*Track, End) { evCount.Add(1) },
			},
			Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { eFail.Stop(1) })

		ta, _, err := eFail.Play(context.Background(), Request{GuildID: 1, ChannelID: 100, Query: "https://soundcloud.com/a/flaky"})
		if err != nil {
			t.Fatal(err)
		}
		origStream := ta.stream
		fFail := playerFrames(t, eFail, 1)
		_ = nextFrame(t, fFail) // 20ms played

		if err := eFail.Seek(1, ta, 3*time.Second); err != nil {
			t.Fatalf("Seek: %v", err)
		}
		waitSeekIdle(t, eFail, ta)

		if now, ok := eFail.Playing(1); !ok || now != ta {
			t.Fatalf("Playing after failed seek = %v (%v), want ta", now, ok)
		}
		eFail.mu.Lock()
		sameStream := ta.stream == origStream
		eFail.mu.Unlock()
		if !sameStream {
			t.Error("failed async seek replaced active stream")
		}
		if got := ta.Played(); got != 20*time.Millisecond {
			t.Errorf("Played after failed seek = %v, want restored 20ms", got)
		}
		if got := nextFrame(t, fFail); !bytes.Equal(got, []byte{0xFF, 1}) {
			t.Errorf("next frame after failed seek = %x, want [ff 01]", got)
		}
		if evCount.Load() != 0 {
			t.Errorf("failed async seek fired %d events, want 0", evCount.Load())
		}
	})

	// 4. StopSong while a Seek is blocked in flight cancels the HTTP request
	//    before cleanup releases the gate.
	t.Run("stop during in-flight seek cancels request immediately", func(t *testing.T) {
		g3 := make(chan struct{})
		entered := make(chan struct{}, 2)
		canceled := make(chan struct{}, 2)
		var calls atomic.Int32
		slowClient := &http.Client{Transport: fakeTransport(func(r *http.Request) (*http.Response, error) {
			switch {
			case r.URL.Host == "soundcloud.com" && r.URL.Path == "/":
				return answer200(`<html><script crossorigin src="https://soundcloud.com/a.js"></script></html>`), nil
			case r.URL.Path == "/a.js":
				return answer200(`client_id:"abcdefghijklmnopqrstuvwxyz012345"`), nil
			case r.URL.Path == "/resolve":
				return answer200(`{"kind":"track","title":"Stop Me","permalink_url":"https://soundcloud.com/a/stopme","duration":5000,"media":{"transcodings":[{"url":"https://api-v2.soundcloud.com/media/stopme","format":{"protocol":"hls","mime_type":"audio/mpeg"}}]}}`), nil
			case r.URL.Path == "/media/stopme":
				return answer200(`{"url":"https://audio.invalid/stopme.m3u8"}`), nil
			case r.URL.Path == "/stopme.m3u8":
				if calls.Add(1) >= 2 {
					select {
					case entered <- struct{}{}:
					default:
					}
					select {
					case <-g3:
					case <-r.Context().Done():
						select {
						case canceled <- struct{}{}:
						default:
						}
						return nil, r.Context().Err()
					}
				}
				return answerHLS("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXTINF:2.0,\nhttps://audio.invalid/p0.ts\n#EXT-X-ENDLIST\n"), nil
			}
			return answerHLS("audio"), nil
		})}
		eStop, err := New(Config{
			Voice:             quietManager(),
			DAVE:              NewDAVE(),
			HTTP:              slowClient,
			AllowPrivateLinks: true,
			FFmpeg:            enc,
			Logger:            slog.New(slog.NewTextHandler(io.Discard, nil)),
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			close(g3)
			eStop.Stop(1)
		})
		ta, _, err := eStop.Play(context.Background(), Request{GuildID: 1, ChannelID: 100, Query: "https://soundcloud.com/a/stopme"})
		if err != nil {
			t.Fatal(err)
		}
		if err := eStop.Seek(1, ta, 1*time.Second); err != nil {
			t.Fatalf("Seek: %v", err)
		}
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("finishSeek didn't enter")
		}
		if !eStop.StopSong(1, ta) {
			t.Fatal("StopSong during in-flight Seek returned false")
		}
		select {
		case <-canceled:
		case <-time.After(2 * time.Second):
			t.Fatal("StopSong didn't cancel in-flight seek HTTP request")
		}
		if _, ok := eStop.Playing(1); ok {
			t.Error("track still playing after StopSong")
		}
	})
}
