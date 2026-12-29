package audio

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func icyBlock(text string) []byte {
	if text == "" {
		return []byte{0}
	}
	n := (len(text) + 15) / 16
	b := make([]byte, 1+n*16)
	b[0] = byte(n)
	copy(b[1:], text)
	return b
}

func TestParseICYStreamTitle(t *testing.T) {
	tests := []struct {
		name   string
		in     []byte
		want   string
		wantOK bool
	}{
		{"standard", []byte("StreamTitle='Daft Punk - Digital Love';StreamUrl='';\x00\x00"), "Daft Punk - Digital Love", true},
		{"apostrophe in title", []byte("StreamTitle='Don't Stop Me Now - Queen';StreamUrl='';"), "Don't Stop Me Now - Queen", true},
		{"empty clears title", []byte("StreamTitle='';StreamUrl='';"), "", true},
		{"case insensitive key", []byte("streamtitle='Lofi Beats';"), "Lofi Beats", true},
		{"latin1 fallback", append([]byte("StreamTitle='"), append([]byte{0xc9, 'd', 'i', 't', 'h', ' ', 'P', 'i', 'a', 'f'}, []byte("';")...)...), "Édith Piaf", true},
		{"no streamtitle field", []byte("StreamUrl='https://example.com';"), "", false},
		{"all nulls", []byte{0, 0, 0, 0}, "", false},
		{"control chars stripped", []byte("StreamTitle='Line1\nLine2\x07';"), "Line1 Line2", true},
		// Unicode characters whose strings.ToLower expands byte length must never panic or skew slicing.
		{"unicode expand U+023A", []byte(strings.Repeat("Ⱥ", 12) + "StreamTitle='Safe';"), "Safe", true},
		{"unicode expand U+0130 empty", []byte("StreamUrl='İİİİİ';StreamTitle='';"), "", true},
		{"unicode expand U+0130 title", []byte("İİİStreamTitle='İstanbul FM';"), "İstanbul FM", true},
	}
	for _, tt := range tests {
		got, ok := parseICYStreamTitle(tt.in)
		if ok != tt.wantOK || got != tt.want {
			t.Errorf("%s: parseICYStreamTitle = (%q, %v), want (%q, %v)", tt.name, got, ok, tt.want, tt.wantOK)
		}
	}
	// Hostile tiny icy-metaint values are ignored.
	for _, bad := range []string{"0", "-1", "1", "64", "511", "99999999"} {
		if got := parseMetaInt(bad); got != 0 {
			t.Errorf("parseMetaInt(%q) = %d, want 0", bad, got)
		}
	}
	if got := parseMetaInt("512"); got != 512 {
		t.Errorf("parseMetaInt(512) = %d, want 512", got)
	}
}

func TestFetchLiveICYDemuxAndMetadataAndHardCap(t *testing.T) {
	const metaInt = 512
	part1 := bytes.Repeat([]byte("A"), metaInt)
	part2 := bytes.Repeat([]byte("B"), metaInt)
	part3 := bytes.Repeat([]byte("C"), 12)

	var wire bytes.Buffer
	wire.Write(part1)
	wire.Write(icyBlock("StreamTitle='Don't Stop Me Now';StreamUrl='';"))
	wire.Write(part2)
	wire.Write(icyBlock("StreamTitle='Boards of Canada - Roygbiv';"))
	wire.Write(part3)

	var gotICYHeader string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotICYHeader = r.Header.Get("Icy-MetaData")
		w.Header().Set("Content-Type", "audio/mpeg")
		// Latin-1 encoded station name ("Café Radio")
		w.Header().Set("icy-name", string([]byte{'C', 'a', 'f', 0xe9, ' ', 'R', 'a', 'd', 'i', 'o'}))
		w.Header().Set("icy-genre", "Ambient")
		w.Header().Set("icy-br", "128")
		w.Header().Set("icy-metaint", fmt.Sprint(metaInt))
		_, _ = w.Write(wire.Bytes())
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		<-r.Context().Done()
	}))
	defer srv.Close()

	var mu sync.Mutex
	var metas []LiveMeta
	metaCh := make(chan LiveMeta, 8)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Even when the caller's HTTP client has a tiny Timeout, FetchLive clears it.
	client := srv.Client()
	client.Timeout = 20 * time.Millisecond

	rc, _, err := FetchLive(ctx, ctx, client, Source{
		URL:  srv.URL + "/live",
		Live: true,
		OnMeta: func(m LiveMeta) {
			mu.Lock()
			metas = append(metas, m)
			mu.Unlock()
			metaCh <- m
		},
	})
	if err != nil {
		t.Fatalf("FetchLive: %v", err)
	}
	defer rc.Close()

	// Verify SetAhead cannot raise a live fetcher's hard cap to 4 MiB.
	if f, ok := rc.(*fetcher); ok {
		f.SetAhead(ahead)
		f.mu.Lock()
		gotLimit := f.limit
		f.mu.Unlock()
		if gotLimit > liveAhead {
			t.Fatalf("live fetcher limit promoted to %d, want <= %d", gotLimit, liveAhead)
		}
	}

	if gotICYHeader != "1" {
		t.Errorf("Icy-MetaData header = %q, want 1", gotICYHeader)
	}

	wantAudio := append(append(append([]byte{}, part1...), part2...), part3...)
	gotAudio := make([]byte, len(wantAudio))
	if _, err := io.ReadFull(rc, gotAudio); err != nil {
		t.Fatalf("ReadFull: %v", err)
	}
	if !bytes.Equal(gotAudio, wantAudio) {
		t.Fatalf("audio bytes corrupted by ICY framing")
	}

	deadline := time.After(3 * time.Second)
	for {
		mu.Lock()
		n := len(metas)
		mu.Unlock()
		if n >= 3 {
			break
		}
		select {
		case <-metaCh:
		case <-deadline:
			t.Fatalf("got %d metadata events, want 3: %+v", n, metas)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if metas[0] != (LiveMeta{Station: "Café Radio", Genre: "Ambient", Bitrate: 128}) {
		t.Errorf("metas[0] = %+v", metas[0])
	}
	if metas[1].Title != "Don't Stop Me Now" || metas[1].Station != "Café Radio" {
		t.Errorf("metas[1] = %+v", metas[1])
	}
	if metas[2].Title != "Boards of Canada - Roygbiv" {
		t.Errorf("metas[2] = %+v", metas[2])
	}
}

func TestFetchLiveShoutcastV1(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	done := make(chan struct{})
	defer close(done)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		buf := make([]byte, 1024)
		_, _ = conn.Read(buf)
		_, _ = conn.Write([]byte("ICY 200 OK\r\nicy-name:Retro Shoutcast\r\ncontent-type:audio/mpeg\r\n\r\nSHOUTCAST"))
		<-done
	}()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rc, _, err := FetchLive(ctx, ctx, &http.Client{}, Source{
		URL:  "http://" + ln.Addr().String() + "/;",
		Live: true,
	})
	if err != nil {
		t.Fatalf("Shoutcast v1 FetchLive: %v", err)
	}
	defer rc.Close()

	got := make([]byte, len("SHOUTCAST"))
	if _, err := io.ReadFull(rc, got); err != nil || string(got) != "SHOUTCAST" {
		t.Fatalf("Shoutcast v1 audio = %q, %v", got, err)
	}
}

func TestFetchLiveCrossOriginRedirectStripsSensitiveHeaders(t *testing.T) {
	var leaked atomic.Value
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, k := range []string{"Authorization", "Cookie", "X-Api-Key", "X-Auth-Token"} {
			if v := r.Header.Get(k); v != "" {
				leaked.Store(k + "=" + v)
			}
		}
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write([]byte("OK"))
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		<-r.Context().Done()
	}))
	defer target.Close()

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/edge", http.StatusFound)
	}))
	defer origin.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rc, eff, err := FetchLive(ctx, ctx, origin.Client(), Source{
		URL:  origin.URL + "/stream",
		Live: true,
		Header: http.Header{
			"Authorization": {"Bearer topsecret"},
			"Cookie":        {"sid=secret"},
			"X-Api-Key":     {"k-secret"},
			"X-Auth-Token":  {"t-secret"},
			"X-Custom":      {"harmless"},
		},
	})
	if err != nil {
		t.Fatalf("FetchLive redirect: %v", err)
	}
	defer rc.Close()

	buf := make([]byte, 2)
	if _, err := io.ReadFull(rc, buf); err != nil {
		t.Fatal(err)
	}
	if v := leaked.Load(); v != nil {
		t.Fatalf("sensitive header leaked across redirect: %v", v)
	}
	for _, k := range []string{"Authorization", "Cookie", "X-Api-Key", "X-Auth-Token"} {
		if eff.Header.Get(k) != "" {
			t.Errorf("eff.Header retained sensitive %s after cross-origin redirect", k)
		}
	}
	if eff.Header.Get("X-Custom") != "harmless" {
		t.Errorf("eff.Header lost safe header: %+v", eff.Header)
	}
}

func TestFetchLiveUnwrapsPLSAndM3UAndHandlesLiveHLSInGo(t *testing.T) {
	var hlsPolls atomic.Int32
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/station.pls":
			w.Header().Set("Content-Type", "audio/x-scpls")
			fmt.Fprintf(w, "[playlist]\nNumberOfEntries=2\nFile1=%s/dead\nFile2=%s/stream\n", srv.URL, srv.URL)
		case r.URL.Path == "/station.m3u":
			w.Header().Set("Content-Type", "audio/x-mpegurl")
			fmt.Fprintf(w, "#EXTM3U\n#EXTINF:-1,My Radio\n/stream\n")
		case r.URL.Path == "/live.m3u8":
			n := hlsPolls.Add(1)
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			if n == 2 {
				// Simulate a brief 503 outage; FetchLiveHLS must recover instead of ending EOF.
				http.Error(w, "brief outage", http.StatusServiceUnavailable)
				return
			}
			seq := int(n)
			if seq > 2 {
				seq = 2
			}
			fmt.Fprintf(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:%d\n#EXTINF:1.0,\n/seg-%d.ts\n", seq, seq)
		case r.URL.Path == "/seg-1.ts":
			_, _ = w.Write([]byte("SEG1"))
		case r.URL.Path == "/seg-2.ts":
			_, _ = w.Write([]byte("SEG2"))
		case r.URL.Path == "/enc.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			fmt.Fprint(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:6\n#EXT-X-KEY:METHOD=AES-128,URI=\"k.key\"\n#EXTINF:6.0,\nseg1.ts\n")
		case r.URL.Path == "/page.html":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, "<html><body>Station offline</body></html>")
		case r.URL.Path == "/untyped-html":
			w.Header().Set("Content-Type", "application/octet-stream")
			fmt.Fprint(w, "<!DOCTYPE html><html>error</html>")
		case r.URL.Path == "/dead":
			http.Error(w, "gone", http.StatusNotFound)
		case r.URL.Path == "/stream":
			w.Header().Set("Content-Type", "audio/mpeg")
			_, _ = w.Write([]byte("REALAUDIO"))
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			<-r.Context().Done()
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	oldBackoffs := liveBackoffs
	liveBackoffs = []time.Duration{5 * time.Millisecond}
	t.Cleanup(func() { liveBackoffs = oldBackoffs })

	// .pls falls through dead File1 to working File2.
	ctx, cancel := context.WithCancel(context.Background())
	rc, eff, err := FetchLive(ctx, ctx, srv.Client(), Source{URL: srv.URL + "/station.pls", Live: true})
	if err != nil {
		t.Fatalf(".pls FetchLive: %v", err)
	}
	buf := make([]byte, 9)
	if _, err := io.ReadFull(rc, buf); err != nil || string(buf) != "REALAUDIO" {
		t.Fatalf(".pls audio = %q, %v", buf, err)
	}
	if eff.URL != srv.URL+"/stream" {
		t.Errorf(".pls effective URL = %q, want /stream", eff.URL)
	}
	rc.Close()
	cancel()

	// .m3u with relative URL unwraps to /stream.
	ctx, cancel = context.WithCancel(context.Background())
	rc, _, err = FetchLive(ctx, ctx, srv.Client(), Source{URL: srv.URL + "/station.m3u", Live: true})
	if err != nil {
		t.Fatalf(".m3u FetchLive: %v", err)
	}
	if _, err := io.ReadFull(rc, buf); err != nil || string(buf) != "REALAUDIO" {
		t.Fatalf(".m3u audio = %q, %v", buf, err)
	}
	rc.Close()
	cancel()

	// Plain live HLS runs in-process in Go and survives a temporary 503 playlist outage.
	ctx, cancel = context.WithCancel(context.Background())
	rc, eff, err = FetchLive(ctx, ctx, srv.Client(), Source{URL: srv.URL + "/live.m3u8", Live: true})
	if err != nil || !eff.Playlist || !eff.Live {
		t.Fatalf("live HLS FetchLive = %+v, %v", eff, err)
	}
	hlsBuf := make([]byte, 8)
	if _, err := io.ReadFull(rc, hlsBuf); err != nil || string(hlsBuf) != "SEG1SEG2" {
		t.Fatalf("live HLS audio across 503 outage = %q, %v; want SEG1SEG2", hlsBuf, err)
	}
	rc.Close()
	cancel()

	// Encrypted live HLS falls back cleanly with ErrLive.
	_, eff, err = FetchLive(context.Background(), context.Background(), srv.Client(), Source{URL: srv.URL + "/enc.m3u8", Live: true})
	if !errors.Is(err, ErrLive) || !eff.Playlist || !eff.Live {
		t.Fatalf("encrypted HLS FetchLive = %+v, %v; want ErrLive", eff, err)
	}

	// HTML pages fail with ErrNotAudio; 404 fails with ErrPermanent.
	for _, p := range []string{"/page.html", "/untyped-html"} {
		_, _, err := FetchLive(context.Background(), context.Background(), srv.Client(), Source{URL: srv.URL + p, Live: true})
		if !errors.Is(err, ErrNotAudio) {
			t.Errorf("%s: err = %v, want ErrNotAudio", p, err)
		}
	}
	if _, _, err := FetchLive(context.Background(), context.Background(), srv.Client(), Source{URL: srv.URL + "/dead", Live: true}); !errors.Is(err, ErrPermanent) {
		t.Errorf("/dead err = %v, want ErrPermanent", err)
	}
}

func TestFetchLiveReconnectsFromOriginalURLAndSurvivesHTMLOutage(t *testing.T) {
	oldBackoffs := liveBackoffs
	liveBackoffs = []time.Duration{5 * time.Millisecond}
	t.Cleanup(func() { liveBackoffs = oldBackoffs })

	var originCalls atomic.Int32
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/start":
			n := originCalls.Add(1)
			switch n {
			case 1:
				// First call rejects Icy-MetaData to verify no-ICY fallback.
				if r.Header.Get("Icy-MetaData") != "" {
					http.Error(w, "no icy", http.StatusForbidden)
					return
				}
			case 2:
				http.Redirect(w, r, srv.URL+"/edge-1", http.StatusFound)
				return
			case 3:
				// Transient HTML maintenance page during reconnect must be retried, not fatal.
				w.Header().Set("Content-Type", "text/html")
				fmt.Fprint(w, "<html>restarting</html>")
				return
			default:
				http.Redirect(w, r, srv.URL+"/edge-2", http.StatusFound)
				return
			}
			http.Redirect(w, r, srv.URL+"/edge-1", http.StatusFound)
		case "/edge-1":
			w.Header().Set("Content-Type", "audio/mpeg")
			_, _ = w.Write([]byte("FIRST"))
			// Drop abruptly right after FIRST (simulating retired edge node).
		case "/edge-2":
			w.Header().Set("Content-Type", "audio/mpeg")
			_, _ = w.Write([]byte("SECOND"))
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			<-r.Context().Done()
		}
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rc, _, err := FetchLive(ctx, ctx, srv.Client(), Source{URL: srv.URL + "/start", Live: true})
	if err != nil {
		t.Fatalf("FetchLive: %v", err)
	}
	defer rc.Close()

	got := make([]byte, len("FIRSTSECOND"))
	if _, err := io.ReadFull(rc, got); err != nil {
		t.Fatalf("ReadFull across origin-redial + HTML retry: %v", err)
	}
	if string(got) != "FIRSTSECOND" {
		t.Errorf("got %q, want FIRSTSECOND", got)
	}
}

func TestFetchLiveStalledStreamDoesNotReconnectForever(t *testing.T) {
	oldQuiet, oldBudget, oldBackoffs := liveQuietFor, liveReconnectBudget, liveBackoffs
	liveQuietFor = 25 * time.Millisecond
	liveReconnectBudget = 120 * time.Millisecond
	liveBackoffs = []time.Duration{5 * time.Millisecond}
	t.Cleanup(func() {
		liveQuietFor, liveReconnectBudget, liveBackoffs = oldQuiet, oldBudget, oldBackoffs
	})

	// Server sends 200 OK headers and then zero bytes forever.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		w.WriteHeader(http.StatusOK)
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		<-r.Context().Done()
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	rc, _, err := FetchLive(ctx, ctx, srv.Client(), Source{URL: srv.URL + "/stall", Live: true})
	if err != nil {
		t.Fatalf("FetchLive: %v", err)
	}
	defer rc.Close()

	buf := make([]byte, 16)
	_, rerr := rc.Read(buf)
	if rerr == nil {
		t.Fatal("stalled stream returned nil error")
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Fatal("stalled stream reconnected forever instead of respecting liveReconnectBudget")
	}
}

func TestFetchLiveEndToEndWithFFmpegAndReconnect(t *testing.T) {
	sys := systemFFmpeg(t)
	ffmpeg := ffmpegPath(t)
	ogg := tone(t, sys, "-c:a", "libopus", "-f", "ogg")
	const metaInt = 512
	var framed bytes.Buffer
	for i := 0; i < len(ogg); i += metaInt {
		end := min(i+metaInt, len(ogg))
		framed.Write(ogg[i:end])
		if end-i == metaInt {
			if i == 0 {
				framed.Write(icyBlock("StreamTitle='Radio Test - Track 1';"))
			} else {
				framed.Write(icyBlock(""))
			}
		}
	}

	oldBackoffs := liveBackoffs
	liveBackoffs = []time.Duration{5 * time.Millisecond}
	t.Cleanup(func() { liveBackoffs = oldBackoffs })

	var conns atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := conns.Add(1)
		w.Header().Set("Content-Type", "audio/ogg")
		w.Header().Set("icy-name", "Test FM")
		w.Header().Set("icy-metaint", fmt.Sprint(metaInt))
		_, _ = w.Write(framed.Bytes())
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		if n == 1 {
			// Close first connection cleanly to verify chained Ogg reconnect into ffmpeg.
			return
		}
		<-r.Context().Done()
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	gotTitle := make(chan string, 4)
	rc, _, err := FetchLive(ctx, ctx, srv.Client(), Source{
		URL:  srv.URL + "/live.ogg",
		Live: true,
		OnMeta: func(m LiveMeta) {
			if m.Title != "" {
				gotTitle <- m.Title
			}
		},
	})
	if err != nil {
		t.Fatalf("FetchLive: %v", err)
	}
	s, err := StartLive(ctx, ffmpeg)
	if err != nil {
		rc.Close()
		t.Fatal(err)
	}
	defer s.Close()
	s.Feed(rc)

	if err := s.WaitReady(ctx); err != nil {
		t.Fatalf("WaitReady: %v", err)
	}
	// Read 75 Opus frames (~1.5 s > single 1 s clip) to prove playback crosses the reconnect cleanly!
	for got := 0; got < 75; {
		f, err := s.ProvideOpusFrame()
		if err != nil {
			t.Fatalf("ProvideOpusFrame after %d frames: %v (stream err: %v)", got, err, s.Err())
		}
		if f == nil {
			time.Sleep(time.Millisecond)
			continue
		}
		got++
	}
	if conns.Load() < 2 {
		t.Errorf("conns = %d, want >= 2 (reconnect)", conns.Load())
	}
	select {
	case title := <-gotTitle:
		if title != "Radio Test - Track 1" {
			t.Errorf("title = %q", title)
		}
	case <-time.After(2 * time.Second):
		t.Error("never received ICY StreamTitle")
	}
}

func BenchmarkParseICYStreamTitle(b *testing.B) {
	block := append([]byte("StreamTitle='Daft Punk - Digital Love';StreamUrl='';"), make([]byte, 20)...)
	b.ReportAllocs()
	for b.Loop() {
		title, ok := parseICYStreamTitle(block)
		if !ok || title == "" {
			b.Fatal("parse failed")
		}
	}
}

func BenchmarkParseLiveHLS(b *testing.B) {
	base, _ := url.Parse("https://radio.example/live/playlist.m3u8")
	var sb strings.Builder
	sb.WriteString("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:4\n#EXT-X-MEDIA-SEQUENCE:1000\n")
	for i := range 10 {
		fmt.Fprintf(&sb, "#EXTINF:4.0,\nseg-%d.ts\n", 1000+i)
	}
	text := sb.String()
	b.ReportAllocs()
	for b.Loop() {
		pl, _, _, err := parseLiveHLS(text, base, variantKey{})
		if err != nil || len(pl.segments) != 10 {
			b.Fatal(err)
		}
	}
}
