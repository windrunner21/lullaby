package lullaby

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/disgoorg/snowflake/v2"

	"github.com/windrunner21/lullaby/songs"
)

type metaApp struct {
	app
	meta func(snowflake.ID, *Track, StreamMeta)
}

func (a metaApp) MetadataChanged(guildID snowflake.ID, t *Track, m StreamMeta) {
	if a.meta != nil {
		a.meta(guildID, t, m)
	}
}

func icyFrame(text string) []byte {
	if text == "" {
		return []byte{0}
	}
	n := (len(text) + 15) / 16
	b := make([]byte, 1+n*16)
	b[0] = byte(n)
	copy(b[1:], text)
	return b
}

// drainingEncoder is a stand-in "ffmpeg" that reads stdin until EOF (so live
// HTTP pumps and custom io.ReadClosers actually flow) while writing a valid
// Ogg Opus fixture to stdout.
func drainingEncoder(t *testing.T) string {
	t.Helper()
	base := silentEncoder(t)
	path := filepath.Join(t.TempDir(), "draining-encoder")
	script := fmt.Sprintf("#!/bin/sh\ncat %q\nexec cat >/dev/null\n", base+".ogg")
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func newDirectEngine(t *testing.T, client *http.Client, encoder string, events Events, allowPrivate bool, songCache string) *Engine {
	t.Helper()
	e, err := New(Config{
		Voice:             quietManager(),
		DAVE:              NewDAVE(),
		Events:            events,
		HTTP:              client,
		FFmpeg:            encoder,
		AllowPrivateLinks: allowPrivate,
		SongCache:         songCache,
	})
	if err != nil {
		t.Fatal(err)
	}
	e.metaInterval = time.Millisecond // keep metadata coalescing tests fast
	ctx, cancel := context.WithCancel(context.Background())
	e.mu.Lock()
	e.ctx = ctx
	e.mu.Unlock()
	t.Cleanup(func() {
		cancel()
		e.stopAll()
	})
	return e
}

func TestPlayDirectLiveRadioAndICYMetadata(t *testing.T) {
	const metaInt = 512
	var wire bytes.Buffer
	wire.Write(bytes.Repeat([]byte("A"), metaInt))
	wire.Write(icyFrame("StreamTitle='Nujabes - Feather';"))
	wire.Write(bytes.Repeat([]byte("B"), metaInt))
	wire.Write(icyFrame("StreamTitle='J Dilla - Don't Cry';"))
	wire.Write(bytes.Repeat([]byte("C"), metaInt))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		w.Header().Set("icy-name", "Tokyo Lo-Fi FM")
		w.Header().Set("icy-genre", "Lo-Fi")
		w.Header().Set("icy-br", "192")
		w.Header().Set("icy-metaint", fmt.Sprint(metaInt))
		_, _ = w.Write(wire.Bytes())
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)

	metaCh := make(chan StreamMeta, 16)
	ev := metaApp{
		meta: func(_ snowflake.ID, _ *Track, m StreamMeta) {
			metaCh <- m
		},
	}
	cacheDir := t.TempDir()
	e := newDirectEngine(t, srv.Client(), drainingEncoder(t), ev, true, cacheDir)

	tr, place, err := e.Play(context.Background(), Request{
		GuildID:   1,
		ChannelID: 100,
		Song: &songs.Song{
			Title:  "Tokyo Lo-Fi FM",
			Artist: "Japan · lo-fi",
			Link:   "https://example.invalid/tokyo",
			Audio: songs.Audio{
				URL:  srv.URL + "/stream",
				Live: true,
			},
		},
	})
	if err != nil || place != 0 {
		t.Fatalf("Play live radio = %d, %v", place, err)
	}
	if !tr.Live() || !tr.Song().Audio.Live {
		t.Fatal("track should report Live() == true")
	}
	if sm := tr.StreamMeta(); sm.Station != "Tokyo Lo-Fi FM" || sm.Genre != "Lo-Fi" || sm.Bitrate != 192 {
		t.Errorf("initial StreamMeta = %+v", sm)
	}

	// Seeking a live stream is refused immediately.
	if err := e.Seek(1, tr, 0); !errors.Is(err, ErrCantSeek) {
		t.Errorf("Seek on live stream = %v, want ErrCantSeek", err)
	}

	// Wait for coalesced MetadataEvents to deliver the latest ICY StreamTitle.
	deadline := time.After(3 * time.Second)
	var latest StreamMeta
	for latest.Title != "J Dilla - Don't Cry" {
		select {
		case m := <-metaCh:
			latest = m
		case <-deadline:
			t.Fatalf("timed out waiting for ICY metadata events; latest = %+v, track = %+v", latest, tr.StreamMeta())
		}
	}
	if got := tr.StreamMeta().Title; got != "J Dilla - Don't Cry" {
		t.Errorf("final StreamMeta().Title = %q", got)
	}

	// Direct live streams never write to SongCache.
	entries, err := os.ReadDir(cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("SongCache was written for a live stream: %d entries", len(entries))
	}
}

func TestAudioOpenContextSurvivesPlayAndCancelsOnStop(t *testing.T) {
	e := newDirectEngine(t, &http.Client{}, drainingEncoder(t), app{}, true, "")

	var openCtx atomic.Value
	closed := make(chan struct{})
	playCtx, playCancel := context.WithTimeout(context.Background(), 5*time.Second)
	tr, place, err := e.Play(playCtx, Request{
		GuildID:   1,
		ChannelID: 100,
		Song: &songs.Song{
			Title: "Streaming TTS",
			Audio: songs.Audio{
				Live: true,
				Open: func(ctx context.Context) (io.ReadCloser, error) {
					openCtx.Store(ctx)
					pr, pw := io.Pipe()
					go func() {
						defer close(closed)
						defer pw.Close()
						_, _ = pw.Write([]byte("tts-chunk-1"))
						<-ctx.Done()
					}()
					return pr, nil
				},
			},
		},
	})
	if err != nil || place != 0 || tr == nil {
		t.Fatalf("Play Audio.Open = %d, %v", place, err)
	}
	// Cancel Play's wait context after Play has returned: Open's ctx must stay alive!
	playCancel()
	time.Sleep(20 * time.Millisecond)
	ctx := openCtx.Load().(context.Context)
	if ctx.Err() != nil {
		t.Fatalf("Audio.Open context was canceled after Play returned: %v", ctx.Err())
	}

	// Stopping playback cancels Audio.Open's context cleanly.
	e.Stop(1)
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("Audio.Open context was not canceled when Stop ran")
	}
}

func TestPlayDirectOpenReaderLazyQueueAndSeekRestart(t *testing.T) {
	var opens atomic.Int32
	e := newDirectEngine(t, &http.Client{}, drainingEncoder(t), app{}, true, t.TempDir())

	tr1, place, err := e.Play(context.Background(), Request{
		GuildID:   1,
		ChannelID: 100,
		Song: &songs.Song{
			Title:  "Doorbell",
			Length: 5 * time.Second,
			Audio: songs.Audio{
				Open: func(context.Context) (io.ReadCloser, error) {
					opens.Add(1)
					return io.NopCloser(strings.NewReader("audio-bytes")), nil
				},
			},
		},
	})
	if err != nil || place != 0 {
		t.Fatalf("Play Audio.Open = %d, %v", place, err)
	}
	if tr1.Live() {
		t.Error("non-live Audio.Open reported Live() == true")
	}
	if got := opens.Load(); got != 1 {
		t.Errorf("opens = %d, want 1", got)
	}

	// Queued live track must NOT pre-open while tr1 is playing.
	var queuedLiveOpens atomic.Int32
	trLive, place, err := e.Play(context.Background(), Request{
		GuildID:   1,
		ChannelID: 100,
		Song: &songs.Song{
			Title: "Queued Radio",
			Audio: songs.Audio{
				Live: true,
				Open: func(context.Context) (io.ReadCloser, error) {
					queuedLiveOpens.Add(1)
					return io.NopCloser(strings.NewReader("live")), nil
				},
			},
		},
	})
	if err != nil || place != 1 || trLive == nil {
		t.Fatalf("queued live = %d, %v", place, err)
	}
	time.Sleep(30 * time.Millisecond)
	if queuedLiveOpens.Load() != 0 {
		t.Errorf("queued live track pre-opened %d times while non-live track played, want 0", queuedLiveOpens.Load())
	}

	// Seeking to 0 on a non-live Audio.Open track reopens cleanly.
	if err := e.Seek(1, tr1, 0); err != nil {
		t.Fatalf("Seek(0) on Audio.Open: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for opens.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if opens.Load() < 2 {
		t.Errorf("Seek(0) did not call Audio.Open again (opens=%d)", opens.Load())
	}
}

func TestQueueBehindLiveDoesNotPrePrepare(t *testing.T) {
	var queuedOpens atomic.Int32
	e := newDirectEngine(t, &http.Client{}, drainingEncoder(t), app{}, true, "")

	_, _, err := e.Play(context.Background(), Request{
		GuildID:   1,
		ChannelID: 100,
		Song: &songs.Song{
			Title: "24/7 Radio",
			Audio: songs.Audio{
				Live: true,
				Open: func(ctx context.Context) (io.ReadCloser, error) {
					pr, pw := io.Pipe()
					go func() {
						defer pw.Close()
						_, _ = pw.Write([]byte("radio"))
						<-ctx.Done()
					}()
					return pr, nil
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, place, err := e.Play(context.Background(), Request{
		GuildID:   1,
		ChannelID: 100,
		Song: &songs.Song{
			Title: "Queued Behind Radio",
			Audio: songs.Audio{
				Open: func(context.Context) (io.ReadCloser, error) {
					queuedOpens.Add(1)
					return io.NopCloser(strings.NewReader("song")), nil
				},
			},
		},
	})
	if err != nil || place != 1 {
		t.Fatalf("queued behind radio = %d, %v", place, err)
	}
	time.Sleep(30 * time.Millisecond)
	if queuedOpens.Load() != 0 {
		t.Errorf("queued track behind 24/7 live radio pre-prepared %d times, want 0", queuedOpens.Load())
	}
}

func TestRequestReplaceSwapsWithoutLeavingVoiceAndKeepsQueue(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/station-a", "/station-b":
			w.Header().Set("Content-Type", "audio/mpeg")
			_, _ = w.Write(bytes.Repeat([]byte("X"), 64))
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			<-r.Context().Done()
		case "/dead":
			http.Error(w, "offline", http.StatusServiceUnavailable)
		case "/html":
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, "<html>nope</html>")
		}
	}))
	t.Cleanup(srv.Close)

	endedCh := make(chan struct {
		t   *Track
		end End
	}, 4)
	ev := app{
		ended: func(tr *Track, end End) {
			endedCh <- struct {
				t   *Track
				end End
			}{tr, end}
		},
	}
	e := newDirectEngine(t, srv.Client(), drainingEncoder(t), ev, true, "")

	trA, place, err := e.Play(context.Background(), Request{
		GuildID:   1,
		ChannelID: 100,
		Song: &songs.Song{
			Title: "Station A",
			Audio: songs.Audio{URL: srv.URL + "/station-a", Live: true},
		},
	})
	if err != nil || place != 0 {
		t.Fatalf("Play A = %d, %v", place, err)
	}

	trQ, place, err := e.Play(context.Background(), Request{
		GuildID:   1,
		ChannelID: 100,
		Song: &songs.Song{
			Title: "Waiting Song",
			Audio: songs.Audio{
				Open: func(context.Context) (io.ReadCloser, error) {
					return io.NopCloser(strings.NewReader("wait")), nil
				},
			},
		},
	})
	if err != nil || place != 1 {
		t.Fatalf("queue waiting song = %d, %v", place, err)
	}

	e.mu.Lock()
	origConn := e.players[1].conn
	e.mu.Unlock()

	for _, bad := range []string{"/dead", "/html"} {
		if _, _, err := e.Play(context.Background(), Request{
			GuildID:   1,
			ChannelID: 100,
			Replace:   true,
			Song: &songs.Song{
				Title: "Bad",
				Audio: songs.Audio{URL: srv.URL + bad, Live: true},
			},
		}); err == nil {
			t.Errorf("Replace with %s unexpectedly succeeded", bad)
		}
		if cur, ok := e.Playing(1); !ok || cur != trA {
			t.Fatalf("after failed Replace(%s), Playing = %v, want Station A", bad, cur)
		}
	}

	trB, place, err := e.Play(context.Background(), Request{
		GuildID:   1,
		ChannelID: 100,
		Replace:   true,
		Song: &songs.Song{
			Title: "Station B",
			Audio: songs.Audio{URL: srv.URL + "/station-b", Live: true},
		},
	})
	if err != nil || place != 0 {
		t.Fatalf("Replace B = %d, %v", place, err)
	}
	if cur, ok := e.Playing(1); !ok || cur != trB {
		t.Fatalf("Playing = %v, want Station B", cur)
	}
	e.mu.Lock()
	sameConn := e.players[1].conn == origConn
	e.mu.Unlock()
	if !sameConn {
		t.Error("Replace left and rejoined voice instead of reusing the connection")
	}
	if q := e.Queue(1); len(q) != 1 || q[0] != trQ {
		t.Errorf("Queue after Replace = %v, want [Waiting Song]", q)
	}

	select {
	case got := <-endedCh:
		if got.t != trA || !got.end.Replaced || got.end.Err != nil {
			t.Errorf("Ended = (%v, %+v), want (Station A, Replaced:true)", got.t, got.end)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Ended was never called for replaced Station A")
	}
}

func TestRequestReplaceNewestWins(t *testing.T) {
	slowEnter := make(chan struct{})
	slowRelease := make(chan struct{})
	e := newDirectEngine(t, &http.Client{}, drainingEncoder(t), app{}, true, "")

	_, _, err := e.Play(context.Background(), Request{
		GuildID:   1,
		ChannelID: 100,
		Song: &songs.Song{
			Title: "Initial",
			Audio: songs.Audio{
				Live: true,
				Open: func(ctx context.Context) (io.ReadCloser, error) {
					pr, pw := io.Pipe()
					go func() {
						defer pw.Close()
						_, _ = pw.Write([]byte("init"))
						<-ctx.Done()
					}()
					return pr, nil
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Start slow Replace B.
	slowErrCh := make(chan error, 1)
	go func() {
		_, _, rerr := e.Play(context.Background(), Request{
			GuildID:   1,
			ChannelID: 100,
			Replace:   true,
			Song: &songs.Song{
				Title: "Slow B",
				Audio: songs.Audio{
					Live: true,
					Open: func(ctx context.Context) (io.ReadCloser, error) {
						close(slowEnter)
						select {
						case <-slowRelease:
							return io.NopCloser(strings.NewReader("slow-b")), nil
						case <-ctx.Done():
							return nil, ctx.Err()
						}
					},
				},
			},
		})
		slowErrCh <- rerr
	}()
	<-slowEnter

	// Start fast Replace C while B is still opening.
	trC, _, err := e.Play(context.Background(), Request{
		GuildID:   1,
		ChannelID: 100,
		Replace:   true,
		Song: &songs.Song{
			Title: "Fast C",
			Audio: songs.Audio{
				Live: true,
				Open: func(ctx context.Context) (io.ReadCloser, error) {
					pr, pw := io.Pipe()
					go func() {
						defer pw.Close()
						_, _ = pw.Write([]byte("fast-c"))
						<-ctx.Done()
					}()
					return pr, nil
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("Replace C: %v", err)
	}

	// Now unblock slow Replace B: it must lose with ErrStopped and leave C playing.
	close(slowRelease)
	if slowErr := <-slowErrCh; !errors.Is(slowErr, ErrStopped) {
		t.Errorf("stale Replace B err = %v, want ErrStopped", slowErr)
	}
	if cur, ok := e.Playing(1); !ok || cur != trC {
		t.Fatalf("Playing = %v, want Fast C", cur)
	}
}

func TestRequestReplaceAcrossBoundaryPreservesPromotedQueueTrack(t *testing.T) {
	e := newDirectEngine(t, &http.Client{}, drainingEncoder(t), app{}, true, "")

	trA, _, err := e.Play(context.Background(), Request{
		GuildID:   1,
		ChannelID: 100,
		Song: &songs.Song{
			Title: "Track A",
			Audio: songs.Audio{
				Open: func(ctx context.Context) (io.ReadCloser, error) {
					pr, pw := io.Pipe()
					go func() {
						defer pw.Close()
						_, _ = pw.Write([]byte("a"))
						<-ctx.Done()
					}()
					return pr, nil
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	trC, _, err := e.Play(context.Background(), Request{
		GuildID:   1,
		ChannelID: 100,
		Song: &songs.Song{
			Title: "Queued C",
			Audio: songs.Audio{
				Open: func(ctx context.Context) (io.ReadCloser, error) {
					pr, pw := io.Pipe()
					go func() {
						defer pw.Close()
						_, _ = pw.Write([]byte("c"))
						<-ctx.Done()
					}()
					return pr, nil
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Wait for C to prepare at queue[0].
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		e.mu.Lock()
		readyC := trC.stream != nil
		e.mu.Unlock()
		if readyC {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Simulate Replace B opening right as Track A finishes and moved() promotes Queued C.
	replaceEntered := make(chan struct{})
	replaceRelease := make(chan struct{})
	replaceDone := make(chan *Track, 1)
	go func() {
		trB, _, rerr := e.Play(context.Background(), Request{
			GuildID:   1,
			ChannelID: 100,
			Replace:   true,
			Song: &songs.Song{
				Title: "Replace B",
				Audio: songs.Audio{
					Live: true,
					Open: func(ctx context.Context) (io.ReadCloser, error) {
						close(replaceEntered)
						<-replaceRelease
						pr, pw := io.Pipe()
						go func() {
							defer pw.Close()
							_, _ = pw.Write([]byte("b"))
							<-ctx.Done()
						}()
						return pr, nil
					},
				},
			},
		})
		if rerr != nil {
			t.Errorf("Replace B failed: %v", rerr)
		}
		replaceDone <- trB
	}()
	<-replaceEntered

	// Force Track A to finish and frames.runOut -> moved() to promote Queued C into p.playing.
	e.mu.Lock()
	p := e.players[1]
	aStream := trA.stream
	e.mu.Unlock()
	aStream.Close()
	_, _ = p.frames.ProvideOpusFrame()
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cur, ok := e.Playing(1); ok && cur == trC {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}

	// Release Replace B: B becomes playing and Queued C is pushed back onto queue[0]!
	close(replaceRelease)
	trB := <-replaceDone
	if cur, ok := e.Playing(1); !ok || cur != trB {
		t.Fatalf("Playing = %v, want Replace B", cur)
	}
	if q := e.Queue(1); len(q) != 1 || q[0] != trC {
		t.Fatalf("Queue = %v, want [Queued C] preserved at front", q)
	}
}

func TestRequestSongValidationAndNetguard(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/live":
			w.Header().Set("Content-Type", "audio/mpeg")
			_, _ = w.Write([]byte("local-audio"))
		case "/live.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			fmt.Fprintf(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXTINF:2,\n%s/seg.ts\n", srv.URL)
		case "/seg.ts":
			_, _ = w.Write([]byte("seg"))
		}
	}))
	t.Cleanup(srv.Close)

	// AllowPrivateLinks = false (the safe default).
	e := newDirectEngine(t, nil, silentEncoder(t), app{}, false, "")

	if _, _, err := e.Play(context.Background(), Request{
		GuildID: 1, ChannelID: 100,
		Song: &songs.Song{Title: "Empty"},
	}); !errors.Is(err, songs.ErrUnplayable) {
		t.Errorf("empty Song err = %v, want ErrUnplayable", err)
	}

	// Rejects Song setting both Audio.URL and Audio.Open.
	if _, _, err := e.Play(context.Background(), Request{
		GuildID: 1, ChannelID: 100,
		Song: &songs.Song{
			Title: "Both",
			Audio: songs.Audio{
				URL:  "https://example.invalid/a.mp3",
				Open: func(context.Context) (io.ReadCloser, error) { return nil, nil },
			},
		},
	}); !errors.Is(err, songs.ErrUnplayable) {
		t.Errorf("both URL and Open err = %v, want ErrUnplayable", err)
	}

	for _, bad := range []string{"file:///etc/passwd", "ftp://example.com/a.mp3", "concat:a|b"} {
		if _, _, err := e.Play(context.Background(), Request{
			GuildID: 1, ChannelID: 100,
			Song: &songs.Song{Title: "Bad", Audio: songs.Audio{URL: bad, Live: true}},
		}); !errors.Is(err, songs.ErrUnplayable) {
			t.Errorf("scheme %q err = %v, want ErrUnplayable", bad, err)
		}
	}

	if _, _, err := e.Play(context.Background(), Request{
		GuildID: 1, ChannelID: 100, Autoplay: true, Replace: true,
		Song: &songs.Song{Title: "X", Audio: songs.Audio{URL: "https://example.invalid/a.mp3"}},
	}); err == nil {
		t.Error("Replace + Autoplay succeeded, want error")
	}

	for _, p := range []string{"/live", "/live.m3u8"} {
		if _, _, err := e.Play(context.Background(), Request{
			GuildID: 1, ChannelID: 100,
			Song: &songs.Song{Title: "Local", Audio: songs.Audio{URL: srv.URL + p, Live: true}},
		}); !errors.Is(err, songs.ErrUnplayable) {
			t.Errorf("private %s err = %v, want ErrUnplayable (netguard)", p, err)
		}
	}
}

func TestRequestReplaceConcurrentWithSkip(t *testing.T) {
	e := newDirectEngine(t, &http.Client{}, drainingEncoder(t), app{}, true, "")

	_, _, err := e.Play(context.Background(), Request{
		GuildID:   1,
		ChannelID: 100,
		Song: &songs.Song{
			Title: "Initial",
			Audio: songs.Audio{
				Open: func(ctx context.Context) (io.ReadCloser, error) {
					pr, pw := io.Pipe()
					go func() {
						defer pw.Close()
						_, _ = pw.Write([]byte("audio"))
						<-ctx.Done()
					}()
					return pr, nil
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	wg.Go(func() {
		e.Skip(1, 42)
	})
	wg.Go(func() {
		_, _, _ = e.Play(context.Background(), Request{
			GuildID:   1,
			ChannelID: 100,
			Replace:   true,
			Song: &songs.Song{
				Title: "Replacement",
				Audio: songs.Audio{
					Open: func(context.Context) (io.ReadCloser, error) {
						return io.NopCloser(strings.NewReader("replacement")), nil
					},
				},
			},
		})
	})
	wg.Wait()
}

func TestPlayDirectProgressiveWithHeadersAndColdReplace(t *testing.T) {
	var gotAuth atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth.Store(r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write(bytes.Repeat([]byte("M"), 256))
	}))
	t.Cleanup(srv.Close)

	cacheDir := t.TempDir()
	e := newDirectEngine(t, srv.Client(), drainingEncoder(t), app{}, true, cacheDir)

	tr, place, err := e.Play(context.Background(), Request{
		GuildID:   1,
		ChannelID: 100,
		Replace:   true,
		Song: &songs.Song{
			Title:  "Episode 42",
			Artist: "Podcast",
			Length: 30 * time.Minute,
			Audio: songs.Audio{
				URL:    srv.URL + "/ep42.mp3",
				Header: http.Header{"Authorization": {"Bearer secret-token"}},
			},
		},
	})
	if err != nil || place != 0 {
		t.Fatalf("Play direct progressive = %d, %v", place, err)
	}
	if tr.Live() {
		t.Error("progressive direct track reported Live() == true")
	}
	deadline := time.Now().Add(2 * time.Second)
	for gotAuth.Load() == nil && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got, _ := gotAuth.Load().(string); got != "Bearer secret-token" {
		t.Errorf("Authorization header = %q, want Bearer secret-token", got)
	}
	entries, err := os.ReadDir(cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("SongCache was written for a direct track: %d entries", len(entries))
	}
}

func TestPlayDirectLiveHLSInGoAndEncryptedFallback(t *testing.T) {
	var segFetches atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/live.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			fmt.Fprint(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:1\n#EXTINF:1.0,\n/seg1.ts\n")
		case "/seg1.ts":
			segFetches.Add(1)
			_, _ = w.Write([]byte("TSDATA"))
		case "/enc.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			fmt.Fprint(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:6\n#EXT-X-KEY:METHOD=AES-128,URI=\"k.key\"\n#EXTINF:6.0,\n/seg1.ts\n")
		}
	}))
	t.Cleanup(srv.Close)

	// Plain live HLS runs in Go and feeds StartLive (pipe:0 with fast probe flags).
	argsFile := filepath.Join(t.TempDir(), "args.txt")
	base := silentEncoder(t)
	spy := filepath.Join(t.TempDir(), "spy-ffmpeg")
	script := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$@\" > %q\ncat %q\nexec cat >/dev/null\n", argsFile, base+".ogg")
	if err := os.WriteFile(spy, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	e := newDirectEngine(t, srv.Client(), spy, app{}, true, "")
	tr, place, err := e.Play(context.Background(), Request{
		GuildID:   1,
		ChannelID: 100,
		Song: &songs.Song{
			Title: "HLS Radio",
			Audio: songs.Audio{
				URL:  srv.URL + "/live.m3u8",
				Live: true,
			},
		},
	})
	if err != nil || place != 0 {
		t.Fatalf("Play live HLS = %d, %v", place, err)
	}
	if !tr.Live() || !tr.Song().Audio.Live || !tr.Song().Audio.Playlist {
		t.Errorf("live HLS flags: Live=%v Audio.Live=%v Audio.Playlist=%v", tr.Live(), tr.Song().Audio.Live, tr.Song().Audio.Playlist)
	}
	deadline := time.Now().Add(2 * time.Second)
	for segFetches.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if segFetches.Load() == 0 {
		t.Error("plain live HLS did not fetch segments through Go client")
	}
	raw, _ := os.ReadFile(argsFile)
	args := string(raw)
	for _, flag := range []string{"-probesize", "-analyzeduration", "pipe:0"} {
		if !strings.Contains(args, flag) {
			t.Errorf("plain live HLS ffmpeg args missing %s:\n%s", flag, args)
		}
	}

	// Encrypted live HLS falls back to ffmpeg OpenAt with reconnect flags.
	e2 := newDirectEngine(t, srv.Client(), spy, app{}, true, "")
	if _, _, err := e2.Play(context.Background(), Request{
		GuildID:   2,
		ChannelID: 100,
		Song: &songs.Song{
			Title: "Encrypted HLS Radio",
			Audio: songs.Audio{
				URL:      srv.URL + "/enc.m3u8",
				Playlist: true,
				Live:     true,
			},
		},
	}); err != nil {
		t.Fatalf("Play encrypted live HLS: %v", err)
	}
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(argsFile); err == nil && strings.Contains(string(b), "-reconnect") {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	raw, _ = os.ReadFile(argsFile)
	t.Errorf("encrypted live HLS ffmpeg args missing -reconnect:\n%s", string(raw))
}

func TestColdReplaceLiveVerifiesFirstFrame(t *testing.T) {
	// An encoder that exits immediately with 0 bytes simulates an undecodable
	// or silent live stream. On a cold Replace (nothing playing yet), Play
	// must fail WaitReady with ErrUnplayable so callers can fall back to the
	// next station instead of showing a silent "Live" track.
	failFFmpeg := filepath.Join(t.TempDir(), "empty-ffmpeg")
	if err := os.WriteFile(failFFmpeg, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	e := newDirectEngine(t, &http.Client{}, failFFmpeg, app{}, true, "")

	_, _, err := e.Play(context.Background(), Request{
		GuildID:   1,
		ChannelID: 100,
		Replace:   true,
		Song: &songs.Song{
			Title: "Silent Station",
			Audio: songs.Audio{
				Live: true,
				Open: func(ctx context.Context) (io.ReadCloser, error) {
					return io.NopCloser(strings.NewReader("garbage")), nil
				},
			},
		},
	})
	if !errors.Is(err, songs.ErrUnplayable) {
		t.Fatalf("cold live Replace on silent stream err = %v, want ErrUnplayable", err)
	}
	if cur, ok := e.Playing(1); ok {
		t.Fatalf("Playing = %v after failed cold live Replace, want nothing playing", cur)
	}
}

func TestDirectEncryptedHLSBlockedWhenGuardLinksEnabled(t *testing.T) {
	// A public .m3u8 pointing a key/segment at a private IP must NOT fall back
	// to ffmpeg -i <url> when AllowPrivateLinks is false (guardLinks == true).
	spy := filepath.Join(t.TempDir(), "spy-ffmpeg")
	argsLog := filepath.Join(t.TempDir(), "args.log")
	script := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$@\" >> %q\nexit 0\n", argsLog)
	if err := os.WriteFile(spy, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body := "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:6\n#EXT-X-KEY:METHOD=AES-128,URI=\"http://192.168.1.1/secret\"\n#EXTINF:6.0,\nhttp://192.168.1.1/seg.ts\n"
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/vnd.apple.mpegurl"}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    r,
		}, nil
	})}

	e := newDirectEngine(t, client, spy, app{}, false, "")
	for _, live := range []bool{true, false} {
		_, _, err := e.Play(context.Background(), Request{
			GuildID:   1,
			ChannelID: 100,
			Song: &songs.Song{
				Title: "Malicious Encrypted HLS",
				Audio: songs.Audio{
					URL:      "https://1.1.1.1/enc.m3u8",
					Playlist: true,
					Live:     live,
				},
			},
		})
		if !errors.Is(err, songs.ErrUnplayable) {
			t.Errorf("live=%v encrypted direct HLS err = %v, want ErrUnplayable", live, err)
		}
	}
	if raw, err := os.ReadFile(argsLog); err == nil && strings.Contains(string(raw), "enc.m3u8") {
		t.Errorf("ffmpeg was invoked directly on guarded encrypted HLS URL:\n%s", string(raw))
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
