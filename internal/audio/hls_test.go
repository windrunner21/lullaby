package audio

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestFetchHLS(t *testing.T) {
	ffmpeg := ffmpegPath(t)
	// Three seconds in one-second AAC pieces of fragmented MP4 after a header
	// piece: how SoundCloud sends songs.
	dir := t.TempDir()
	out, err := exec.Command(ffmpeg, "-v", "error", "-f", "lavfi", "-i", "sine=frequency=440:duration=3",
		"-c:a", "aac", "-f", "hls", "-hls_time", "1", "-hls_segment_type", "fmp4", "-hls_playlist_type", "vod",
		filepath.Join(dir, "song.m3u8")).CombinedOutput()
	if err != nil {
		t.Fatalf("make a test playlist: %v: %s", err, out)
	}
	var mu sync.Mutex
	asked := map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		asked[r.URL.Path] = r.Header.Get("User-Agent")
		mu.Unlock()
		http.FileServer(http.Dir(dir)).ServeHTTP(w, r)
	}))
	defer srv.Close()

	// ffmpeg starts first, as it does while a song is looked up.
	s, err := Start(context.Background(), ffmpeg)
	if err != nil {
		t.Fatal(err)
	}
	pieces, _, err := FetchHLS(context.Background(), context.Background(), srv.Client(), Source{URL: srv.URL + "/song.m3u8", Header: http.Header{"User-Agent": {"test-agent"}}})
	if err != nil {
		t.Fatal(err)
	}
	s.Feed(pieces)
	n := play(t, s)
	s.Close()
	if err := s.Err(); err != nil {
		t.Fatal(err)
	}
	if n < 148 || n > 156 {
		t.Errorf("%d frames, want about 150 for three seconds", n)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(asked) < 5 {
		t.Errorf("asked for %d files, want the playlist, the header piece and three pieces", len(asked))
	}
	for path, agent := range asked {
		if agent != "test-agent" {
			t.Errorf("%s was asked for as %q, want the site's headers on every request", path, agent)
		}
	}
}

func TestParsePlaylist(t *testing.T) {
	base, _ := url.Parse("https://cdn.example/song/aac/playlist.m3u8?expires=1")
	const pieces = "#EXTINF:10.0,\npiece0.m4s\n#EXTINF:10.0,\nhttps://other.example/piece1.m4s\n"
	tests := []struct {
		name    string
		text    string
		want    []string
		variant string
		simple  bool
	}{
		{"finished", "#EXTM3U\n#EXT-X-PLAYLIST-TYPE:VOD\n#EXT-X-MAP:URI=\"init.mp4\"\n" + pieces + "#EXT-X-ENDLIST\n",
			[]string{"https://cdn.example/song/aac/init.mp4", "https://cdn.example/song/aac/piece0.m4s", "https://other.example/piece1.m4s"}, "", true},
		{"no encryption said out loud", "#EXTM3U\n#EXT-X-KEY:METHOD=NONE\n" + pieces + "#EXT-X-ENDLIST\n",
			[]string{"https://cdn.example/song/aac/piece0.m4s", "https://other.example/piece1.m4s"}, "", true},
		{"playlist of playlists", "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=96000\nlow/playlist.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=256000\nhigh/playlist.m3u8\n",
			nil, "https://cdn.example/song/aac/low/playlist.m3u8", true},
		{"live", "#EXTM3U\n" + pieces, nil, "", false},
		{"encrypted", "#EXTM3U\n#EXT-X-KEY:METHOD=AES-128,URI=\"key\"\n" + pieces + "#EXT-X-ENDLIST\n", nil, "", false},
		{"byte ranges", "#EXTM3U\n#EXTINF:10.0,\n#EXT-X-BYTERANGE:1000@0\nsong.mp4\n#EXT-X-ENDLIST\n", nil, "", false},
	}
	for _, tt := range tests {
		pl, variant, _, err := parsePlaylist(tt.text, base, variantKey{})
		if errors.Is(err, ErrNotSimple) == tt.simple {
			t.Errorf("%s: error = %v", tt.name, err)
			continue
		}
		if strings.Join(pl.pieces, " ") != strings.Join(tt.want, " ") || variant != tt.variant {
			t.Errorf("%s: pieces %q, variant %q; want %q, %q", tt.name, pl.pieces, variant, tt.want, tt.variant)
		}
	}
	if _, _, _, err := parsePlaylist("<html>not a playlist</html>", base, variantKey{}); err == nil {
		t.Error("a web page passed as a playlist")
	}
}

func TestGetPiecesInOrder(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/0" {
			time.Sleep(100 * time.Millisecond) // the first piece is the slowest
		}
		io.WriteString(w, "piece"+r.URL.Path)
	}))
	defer srv.Close()
	var links []string
	for i := range 7 {
		links = append(links, fmt.Sprintf("%s/%d", srv.URL, i))
	}
	var got bytes.Buffer
	err := getPieces(context.Background(), srv.Client(), Source{}, playlistInfo{pieces: links}, -1, 0, 0, func(b []byte) error {
		got.Write(b)
		got.WriteByte(' ')
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := "piece/0 piece/1 piece/2 piece/3 piece/4 piece/5 piece/6 "; got.String() != want {
		t.Errorf("got %q, want the pieces in order", got.String())
	}
}

func TestFetchHLSLeavesLiveToFFmpeg(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "#EXTM3U\n#EXTINF:2.0,\nlive0.ts\n#EXTINF:2.0,\nlive1.ts\n")
	}))
	defer srv.Close()
	if _, _, err := FetchHLS(context.Background(), context.Background(), srv.Client(), Source{URL: srv.URL + "/live.m3u8"}); !errors.Is(err, ErrNotSimple) {
		t.Errorf("a live playlist: %v, want ErrNotSimple", err)
	}
}

func TestHLSLinksAfterRedirects(t *testing.T) {
	// Relative links are relative to where a playlist is found in the end, as
	// ffmpeg has them, not to where it was asked for.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/old/master.m3u8":
			http.Redirect(w, r, "/a/master.m3u8", http.StatusFound)
		case "/a/master.m3u8":
			io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=96000\nlow/playlist.m3u8\n")
		case "/a/low/playlist.m3u8":
			http.Redirect(w, r, "/b/playlist.m3u8", http.StatusFound)
		case "/b/playlist.m3u8":
			io.WriteString(w, "#EXTM3U\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:1,\npiece0.m4s\n#EXT-X-ENDLIST\n")
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	pl, err := hlsPieces(context.Background(), srv.Client(), Source{URL: srv.URL + "/old/master.m3u8"}, variantKey{})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{srv.URL + "/b/init.mp4", srv.URL + "/b/piece0.m4s"}; strings.Join(pl.pieces, " ") != strings.Join(want, " ") {
		t.Errorf("pieces %q, want %q", pl.pieces, want)
	}
}

func TestGetPiecesCancelsInFlightOnError(t *testing.T) {
	// Piece 0 fails immediately while piece 1 is still downloading: piece 1
	// is canceled instead of running on in the background.
	inFlight, canceled := make(chan struct{}), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/0":
			<-inFlight
			http.NotFound(w, r)
		case "/1":
			close(inFlight)
			<-r.Context().Done()
			close(canceled)
		}
	}))
	defer srv.Close()
	err := getPieces(context.Background(), srv.Client(), Source{}, playlistInfo{pieces: []string{srv.URL + "/0", srv.URL + "/1"}}, -1, 0, 0, func([]byte) error {
		return nil
	})
	if err == nil {
		t.Fatal("getPieces succeeded despite a 404")
	}
	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("the sibling piece kept downloading after piece 0 failed")
	}
}

func TestFetchHLSRefreshesExpiredPieces(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/old.m3u8":
			io.WriteString(w, "#EXTM3U\n#EXTINF:1,\np0?t=old\n#EXTINF:1,\np1?t=old\n#EXTINF:1,\np2?t=old\n#EXTINF:1,\np3?t=old\n#EXTINF:1,\np4?t=old\n#EXT-X-ENDLIST\n")
		case "/new.m3u8":
			io.WriteString(w, "#EXTM3U\n#EXTINF:1,\np0?t=new\n#EXTINF:1,\np1?t=new\n#EXTINF:1,\np2?t=new\n#EXTINF:1,\np3?t=new\n#EXTINF:1,\np4?t=new\n#EXT-X-ENDLIST\n")
		default:
			if r.URL.Query().Get("t") == "old" && (r.URL.Path == "/p3" || r.URL.Path == "/p4") {
				http.Error(w, "expired", http.StatusForbidden)
				return
			}
			if r.URL.Query().Get("t") == "new" && r.Header.Get("X-Fresh") != "1" {
				http.Error(w, "missing header", http.StatusForbidden)
				return
			}
			io.WriteString(w, r.URL.Path+" ")
		}
	}))
	defer srv.Close()

	var refreshes atomic.Int32
	src := Source{
		URL:      srv.URL + "/old.m3u8",
		Playlist: true,
		Refresh: func(context.Context) (Source, error) {
			refreshes.Add(1)
			return Source{URL: srv.URL + "/new.m3u8", Header: http.Header{"X-Fresh": {"1"}}, Playlist: true}, nil
		},
	}
	r, _, err := FetchHLS(context.Background(), context.Background(), srv.Client(), src)
	if err != nil {
		t.Fatal(err)
	}
	got := string(readAll(t, r))
	if want := "/p0 /p1 /p2 /p3 /p4 "; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if n := refreshes.Load(); n != 1 {
		t.Errorf("refreshed %d times, want 1", n)
	}
}

func TestFetchHLSRefreshesExpiredPlaylist(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/old.m3u8":
			http.Error(w, "expired", http.StatusForbidden)
		case "/new.m3u8":
			io.WriteString(w, "#EXTM3U\n#EXTINF:1,\np0\n#EXT-X-ENDLIST\n")
		case "/p0":
			io.WriteString(w, "fresh")
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	var refreshes atomic.Int32
	src := Source{
		URL:      srv.URL + "/old.m3u8",
		Playlist: true,
		Refresh: func(context.Context) (Source, error) {
			refreshes.Add(1)
			return Source{URL: srv.URL + "/new.m3u8", Playlist: true}, nil
		},
	}
	r, _, err := FetchHLS(context.Background(), context.Background(), srv.Client(), src)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(readAll(t, r)); got != "fresh" {
		t.Errorf("got %q, want %q", got, "fresh")
	}
	if n := refreshes.Load(); n != 1 {
		t.Errorf("refreshed %d times, want 1", n)
	}
}

func TestFetchHLSReturnsRefreshedSourceOnNotSimple(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/old.m3u8":
			http.Error(w, "expired", http.StatusForbidden)
		case "/live.m3u8":
			io.WriteString(w, "#EXTM3U\n#EXTINF:2,\nseg0.ts\n")
		}
	}))
	defer srv.Close()
	src := Source{
		URL:      srv.URL + "/old.m3u8",
		Playlist: true,
		Refresh: func(context.Context) (Source, error) {
			return Source{URL: srv.URL + "/live.m3u8", Playlist: true}, nil
		},
	}
	_, effective, err := FetchHLS(context.Background(), context.Background(), srv.Client(), src)
	if !errors.Is(err, ErrNotSimple) {
		t.Fatalf("err = %v, want ErrNotSimple", err)
	}
	if effective.URL != srv.URL+"/live.m3u8" {
		t.Errorf("effective.URL = %q, want refreshed live URL", effective.URL)
	}
}

func TestFetchHLSRefreshRejectsChangedPlaylist(t *testing.T) {
	cases := []struct {
		name  string
		oldPL string
		newPL string
	}{
		{
			name:  "different piece count",
			oldPL: "#EXTM3U\n#EXTINF:1,\np0.m4s\n#EXTINF:1,\np1.m4s\n#EXT-X-ENDLIST\n",
			newPL: "#EXTM3U\n#EXTINF:1,\np0.m4s\n#EXT-X-ENDLIST\n",
		},
		{
			name:  "shifted media sequence",
			oldPL: "#EXTM3U\n#EXT-X-MEDIA-SEQUENCE:0\n#EXTINF:1,\np0.m4s?t=1\n#EXTINF:1,\np1.m4s?t=1\n#EXT-X-ENDLIST\n",
			newPL: "#EXTM3U\n#EXT-X-MEDIA-SEQUENCE:5\n#EXTINF:1,\np0.m4s?t=2\n#EXTINF:1,\np1.m4s?t=2\n#EXT-X-ENDLIST\n",
		},
		{
			name:  "different format extension",
			oldPL: "#EXTM3U\n#EXTINF:1,\np0.m4s?t=1\n#EXTINF:1,\np1.m4s?t=1\n#EXT-X-ENDLIST\n",
			newPL: "#EXTM3U\n#EXTINF:1,\np0.mp3?t=2\n#EXTINF:1,\np1.mp3?t=2\n#EXT-X-ENDLIST\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/old.m3u8":
					io.WriteString(w, tc.oldPL)
				case "/new.m3u8":
					io.WriteString(w, tc.newPL)
				case "/p0.m4s":
					io.WriteString(w, "ok")
				default:
					http.Error(w, "expired", http.StatusForbidden)
				}
			}))
			defer srv.Close()

			src := Source{
				URL:      srv.URL + "/old.m3u8",
				Playlist: true,
				Refresh: func(context.Context) (Source, error) {
					return Source{URL: srv.URL + "/new.m3u8", Playlist: true}, nil
				},
			}
			r, _, err := FetchHLS(context.Background(), context.Background(), srv.Client(), src)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			if _, err := io.ReadAll(r); !errors.Is(err, errChanged) {
				t.Errorf("error = %v, want errChanged", err)
			}
		})
	}
}

func TestFetchHLSRefreshHeaderOnly(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/list.m3u8":
			io.WriteString(w, "#EXTM3U\n#EXTINF:1,\np0.ts\n#EXTINF:1,\np1.ts\n#EXT-X-ENDLIST\n")
		case "/p0.ts":
			io.WriteString(w, "a")
		case "/p1.ts":
			if r.Header.Get("Authorization") != "Bearer new" {
				http.Error(w, "expired", http.StatusUnauthorized)
				return
			}
			io.WriteString(w, "b")
		}
	}))
	defer srv.Close()
	src := Source{
		URL:      srv.URL + "/list.m3u8",
		Header:   http.Header{"Authorization": {"Bearer old"}},
		Playlist: true,
		Refresh: func(context.Context) (Source, error) {
			return Source{
				URL:      srv.URL + "/list.m3u8",
				Header:   http.Header{"Authorization": {"Bearer new"}},
				Playlist: true,
			}, nil
		},
	}
	r, _, err := FetchHLS(context.Background(), context.Background(), srv.Client(), src)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(readAll(t, r)); got != "ab" {
		t.Errorf("got %q, want ab", got)
	}
}

func TestFetchHLSInitialRefreshToProgressive(t *testing.T) {
	data := noise(piece / 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/old.m3u8":
			http.Error(w, "expired", http.StatusForbidden)
		case "/progressive":
			ranges(data)(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	src := Source{
		URL:      srv.URL + "/old.m3u8",
		Playlist: true,
		Refresh: func(context.Context) (Source, error) {
			return Source{URL: srv.URL + "/progressive", Playlist: false}, nil
		},
	}
	r, effective, err := FetchHLS(context.Background(), context.Background(), srv.Client(), src)
	if err != nil {
		t.Fatal(err)
	}
	if effective.Playlist || effective.URL != srv.URL+"/progressive" {
		t.Fatalf("effective = %+v, want progressive URL", effective)
	}
	if got := readAll(t, r); !bytes.Equal(got, data) {
		t.Fatalf("got %d bytes, want %d", len(got), len(data))
	}
}

func TestFetchHLSSharedRefreshBudgetCap(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v0.m3u8":
			// Initial manifest is expired -> uses refresh #1.
			http.Error(w, "expired", http.StatusForbidden)
		case "/v1.m3u8", "/v2.m3u8", "/v3.m3u8", "/v4.m3u8":
			v := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/"), ".m3u8")
			var b strings.Builder
			b.WriteString("#EXTM3U\n")
			for i := range 5 {
				fmt.Fprintf(&b, "#EXTINF:1,\np%d?v=%s\n", i, v)
			}
			b.WriteString("#EXT-X-ENDLIST\n")
			io.WriteString(w, b.String())
		default:
			// Version vN only serves pieces < N (v1 serves p0, v2 serves p0..p1,
			// v3 serves p0..p2), so p1/p2/p3 each require a refresh.
			var ver, idx int
			if _, err := fmt.Sscanf(r.URL.Query().Get("v"), "v%d", &ver); err != nil {
				http.NotFound(w, r)
				return
			}
			if _, err := fmt.Sscanf(r.URL.Path, "/p%d", &idx); err != nil {
				http.NotFound(w, r)
				return
			}
			if idx >= ver {
				http.Error(w, "expired", http.StatusForbidden)
				return
			}
			io.WriteString(w, r.URL.Path)
		}
	}))
	defer srv.Close()

	var refreshes atomic.Int32
	src := Source{
		URL:      srv.URL + "/v0.m3u8",
		Playlist: true,
		Refresh: func(context.Context) (Source, error) {
			n := refreshes.Add(1)
			return Source{URL: fmt.Sprintf("%s/v%d.m3u8", srv.URL, n), Playlist: true}, nil
		},
	}
	r, _, err := FetchHLS(context.Background(), context.Background(), srv.Client(), src)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := io.ReadAll(r); err == nil {
		t.Fatal("expected failure once shared refresh budget ran out")
	}
	if n := int(refreshes.Load()); n != maxRefreshes {
		t.Errorf("refreshed %d times across manifest and pieces, want cap of %d", n, maxRefreshes)
	}
}

func TestFetchHLSPinsVariantAndChecksMap(t *testing.T) {
	t.Run("reordered master keeps original variant", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/master-old.m3u8":
				io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=128000\nhigh/list.m3u8?t=old\n#EXT-X-STREAM-INF:BANDWIDTH=64000\nlow/list.m3u8?t=old\n")
			case "/master-new.m3u8":
				// Reordered: low comes first, high comes second.
				io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=64000\nlow/list.m3u8?t=new\n#EXT-X-STREAM-INF:BANDWIDTH=128000\nhigh/list.m3u8?t=new\n")
			case "/high/list.m3u8":
				tok := r.URL.Query().Get("t")
				io.WriteString(w, "#EXTM3U\n#EXT-X-MAP:URI=\"init.mp4?t="+tok+"\"\n#EXTINF:1,\np0.m4s?t="+tok+"\n#EXTINF:1,\np1.m4s?t="+tok+"\n#EXT-X-ENDLIST\n")
			case "/low/list.m3u8":
				tok := r.URL.Query().Get("t")
				io.WriteString(w, "#EXTM3U\n#EXT-X-MAP:URI=\"init.mp4?t="+tok+"\"\n#EXTINF:1,\np0.m4s?t="+tok+"\n#EXTINF:1,\np1.m4s?t="+tok+"\n#EXT-X-ENDLIST\n")
			case "/high/p1.m4s":
				if r.URL.Query().Get("t") == "old" {
					http.Error(w, "expired", http.StatusForbidden)
					return
				}
				io.WriteString(w, "HIGH1")
			case "/high/init.mp4":
				io.WriteString(w, "HIGHINIT:")
			case "/high/p0.m4s":
				io.WriteString(w, "HIGH0:")
			case "/low/p1.m4s":
				io.WriteString(w, "LOW1")
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		src := Source{
			URL:      srv.URL + "/master-old.m3u8",
			Playlist: true,
			Refresh: func(context.Context) (Source, error) {
				return Source{URL: srv.URL + "/master-new.m3u8", Playlist: true}, nil
			},
		}
		r, _, err := FetchHLS(context.Background(), context.Background(), srv.Client(), src)
		if err != nil {
			t.Fatal(err)
		}
		if got := string(readAll(t, r)); got != "HIGHINIT:HIGH0:HIGH1" {
			t.Errorf("got %q, want HIGHINIT:HIGH0:HIGH1 (pinned variant)", got)
		}
	})

	t.Run("missing pinned variant or changed init map rejected", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			newMap string
			drop   bool
		}{
			{"dropped variant", "init.mp4", true},
			{"changed init map", "other-init.mp4", false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/master-old.m3u8":
						io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=128000\nhigh/list.m3u8?t=old\n")
					case "/master-new.m3u8":
						if tc.drop {
							io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=64000\nlow/list.m3u8?t=new\n")
							return
						}
						io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=128000\nhigh/list.m3u8?t=new\n")
					case "/high/list.m3u8":
						tok := r.URL.Query().Get("t")
						m := "init.mp4"
						if tok == "new" {
							m = tc.newMap
						}
						io.WriteString(w, "#EXTM3U\n#EXT-X-MAP:URI=\""+m+"?t="+tok+"\"\n#EXTINF:1,\np0.m4s?t="+tok+"\n#EXTINF:1,\np1.m4s?t="+tok+"\n#EXT-X-ENDLIST\n")
					case "/low/list.m3u8":
						io.WriteString(w, "#EXTM3U\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:1,\np0.m4s\n#EXTINF:1,\np1.m4s\n#EXT-X-ENDLIST\n")
					case "/high/init.mp4", "/high/p0.m4s":
						io.WriteString(w, "ok")
					default:
						http.Error(w, "expired", http.StatusForbidden)
					}
				}))
				defer srv.Close()

				src := Source{
					URL:      srv.URL + "/master-old.m3u8",
					Playlist: true,
					Refresh: func(context.Context) (Source, error) {
						return Source{URL: srv.URL + "/master-new.m3u8", Playlist: true}, nil
					},
				}
				r, _, err := FetchHLS(context.Background(), context.Background(), srv.Client(), src)
				if err != nil {
					t.Fatal(err)
				}
				defer r.Close()
				if _, err := io.ReadAll(r); !errors.Is(err, errChanged) {
					t.Errorf("error = %v, want errChanged", err)
				}
			})
		}
	})

	t.Run("same-path variants pinned by bandwidth and ambiguous variants rejected", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/master-old.m3u8":
				io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=128000,CODECS=\"mp4a.40.2\"\nstream.m3u8?q=high&t=old\n#EXT-X-STREAM-INF:BANDWIDTH=64000,CODECS=\"mp4a.40.2\"\nstream.m3u8?q=low&t=old\n")
			case "/master-new.m3u8":
				// Reordered with same path /stream.m3u8: low comes first, high comes second.
				io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=64000,CODECS=\"mp4a.40.2\"\nstream.m3u8?q=low&t=new\n#EXT-X-STREAM-INF:BANDWIDTH=128000,CODECS=\"mp4a.40.2\"\nstream.m3u8?q=high&t=new\n")
			case "/master-ambig.m3u8":
				// Identical path + bandwidth + codecs -> ambiguous on refresh.
				io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=128000,CODECS=\"mp4a.40.2\"\nstream.m3u8?q=low&t=new\n#EXT-X-STREAM-INF:BANDWIDTH=128000,CODECS=\"mp4a.40.2\"\nstream.m3u8?q=high&t=new\n")
			case "/stream.m3u8":
				q, tok := r.URL.Query().Get("q"), r.URL.Query().Get("t")
				io.WriteString(w, "#EXTM3U\n#EXTINF:1,\np0.m4s?q="+q+"&t="+tok+"\n#EXTINF:1,\np1.m4s?q="+q+"&t="+tok+"\n#EXT-X-ENDLIST\n")
			case "/p0.m4s":
				io.WriteString(w, r.URL.Query().Get("q")+"0:")
			case "/p1.m4s":
				if r.URL.Query().Get("t") == "old" {
					http.Error(w, "expired", http.StatusForbidden)
					return
				}
				io.WriteString(w, r.URL.Query().Get("q")+"1")
			}
		}))
		defer srv.Close()

		src := Source{
			URL:      srv.URL + "/master-old.m3u8",
			Playlist: true,
			Refresh: func(context.Context) (Source, error) {
				return Source{URL: srv.URL + "/master-new.m3u8", Playlist: true}, nil
			},
		}
		r, _, err := FetchHLS(context.Background(), context.Background(), srv.Client(), src)
		if err != nil {
			t.Fatal(err)
		}
		if got := string(readAll(t, r)); got != "high0:high1" {
			t.Errorf("got %q, want high0:high1", got)
		}

		ambig := Source{
			URL:      srv.URL + "/master-old.m3u8",
			Playlist: true,
			Refresh: func(context.Context) (Source, error) {
				return Source{URL: srv.URL + "/master-ambig.m3u8", Playlist: true}, nil
			},
		}
		r2, _, err := FetchHLS(context.Background(), context.Background(), srv.Client(), ambig)
		if err != nil {
			t.Fatal(err)
		}
		defer r2.Close()
		if _, err := io.ReadAll(r2); !errors.Is(err, errChanged) {
			t.Errorf("ambiguous same-path variants error = %v, want errChanged", err)
		}
	})

	t.Run("changed second EXT-X-MAP rejected", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/old.m3u8":
				io.WriteString(w, "#EXTM3U\n#EXT-X-MAP:URI=\"init1.mp4\"\n#EXTINF:1,\np0.m4s?t=old\n#EXT-X-MAP:URI=\"init2a.mp4\"\n#EXTINF:1,\np1.m4s?t=old\n#EXT-X-ENDLIST\n")
			case "/new.m3u8":
				io.WriteString(w, "#EXTM3U\n#EXT-X-MAP:URI=\"init1.mp4\"\n#EXTINF:1,\np0.m4s?t=new\n#EXT-X-MAP:URI=\"init2b.mp4\"\n#EXTINF:1,\np1.m4s?t=new\n#EXT-X-ENDLIST\n")
			case "/init1.mp4", "/p0.m4s", "/init2a.mp4":
				io.WriteString(w, "ok")
			default:
				http.Error(w, "expired", http.StatusForbidden)
			}
		}))
		defer srv.Close()

		src := Source{
			URL:      srv.URL + "/old.m3u8",
			Playlist: true,
			Refresh: func(context.Context) (Source, error) {
				return Source{URL: srv.URL + "/new.m3u8", Playlist: true}, nil
			},
		}
		r, _, err := FetchHLS(context.Background(), context.Background(), srv.Client(), src)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		if _, err := io.ReadAll(r); !errors.Is(err, errChanged) {
			t.Errorf("changed second map error = %v, want errChanged", err)
		}
	})

	t.Run("moved EXT-X-MAP boundary rejected", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/old.m3u8":
				io.WriteString(w, "#EXTM3U\n#EXT-X-MAP:URI=\"init1.m4s\"\n#EXTINF:1,\np0.m4s?t=old\n#EXT-X-MAP:URI=\"init2.m4s\"\n#EXTINF:1,\np1.m4s?t=old\n#EXTINF:1,\np2.m4s?t=old\n#EXT-X-ENDLIST\n")
			case "/new.m3u8":
				// Same map paths in same order, but init2 moved past p1!
				io.WriteString(w, "#EXTM3U\n#EXT-X-MAP:URI=\"init1.m4s\"\n#EXTINF:1,\np0.m4s?t=new\n#EXTINF:1,\np1.m4s?t=new\n#EXT-X-MAP:URI=\"init2.m4s\"\n#EXTINF:1,\np2.m4s?t=new\n#EXT-X-ENDLIST\n")
			case "/init1.m4s", "/p0.m4s", "/init2.m4s":
				io.WriteString(w, "ok")
			default:
				http.Error(w, "expired", http.StatusForbidden)
			}
		}))
		defer srv.Close()

		src := Source{
			URL:      srv.URL + "/old.m3u8",
			Playlist: true,
			Refresh: func(context.Context) (Source, error) {
				return Source{URL: srv.URL + "/new.m3u8", Playlist: true}, nil
			},
		}
		r, _, err := FetchHLS(context.Background(), context.Background(), srv.Client(), src)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		if _, err := io.ReadAll(r); !errors.Is(err, errChanged) {
			t.Errorf("moved map boundary error = %v, want errChanged", err)
		}
	})
}

func TestFetchHLSScopesSensitiveHeadersToOrigin(t *testing.T) {
	var otherAuth, otherCookie, otherUA string
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		otherAuth = r.Header.Get("Authorization")
		otherCookie = r.Header.Get("Cookie")
		otherUA = r.Header.Get("User-Agent")
		io.WriteString(w, "remote")
	}))
	defer other.Close()

	var sameAuth string
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/list.m3u8":
			sameAuth = r.Header.Get("Authorization")
			io.WriteString(w, "#EXTM3U\n#EXTINF:1,\n"+other.URL+"/seg.m4s\n#EXT-X-ENDLIST\n")
		default:
			http.NotFound(w, r)
		}
	}))
	defer origin.Close()

	src := Source{
		URL: origin.URL + "/list.m3u8",
		Header: http.Header{
			"Authorization": {"Bearer secret"},
			"Cookie":        {"sid=secret"},
			"User-Agent":    {"test-agent"},
		},
		Playlist: true,
	}
	r, _, err := FetchHLS(context.Background(), context.Background(), origin.Client(), src)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(readAll(t, r)); got != "remote" {
		t.Fatalf("got %q, want remote", got)
	}
	if sameAuth != "Bearer secret" {
		t.Errorf("same-origin Authorization = %q, want Bearer secret", sameAuth)
	}
	if otherAuth != "" || otherCookie != "" {
		t.Errorf("cross-origin leaked sensitive headers: Authorization=%q Cookie=%q", otherAuth, otherCookie)
	}
	if otherUA != "test-agent" {
		t.Errorf("cross-origin User-Agent = %q, want test-agent", otherUA)
	}
}

func TestFetchHLSAtSkipsSegmentsAndClassifiesLive(t *testing.T) {
	t.Run("skips whole segments, preserves EXT-X-MAP, and refreshes after skip", func(t *testing.T) {
		var mu sync.Mutex
		var requested []string
		expiredOnce := false
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			requested = append(requested, r.URL.Path+"?"+r.URL.RawQuery)
			mu.Unlock()
			switch r.URL.Path {
			case "/list.m3u8":
				tok := r.URL.Query().Get("t")
				io.WriteString(w, "#EXTM3U\n#EXT-X-MAP:URI=\"init.mp4?t="+tok+"\"\n"+
					"#EXTINF:10.0,\np0.m4s?t="+tok+"\n"+
					"#EXTINF:10.0,\np1.m4s?t="+tok+"\n"+
					"#EXTINF:10.0,\np2.m4s?t="+tok+"\n"+
					"#EXTINF:10.0,\np3.m4s?t="+tok+"\n"+
					"#EXT-X-ENDLIST\n")
			case "/init.mp4":
				io.WriteString(w, "INIT|")
			case "/p2.m4s":
				mu.Lock()
				first := !expiredOnce
				if first {
					expiredOnce = true
				}
				mu.Unlock()
				if first && r.URL.Query().Get("t") == "old" {
					w.WriteHeader(http.StatusForbidden)
					return
				}
				io.WriteString(w, "P2|")
			case "/p3.m4s":
				io.WriteString(w, "P3")
			default:
				t.Errorf("unexpected fetch of skipped piece %s", r.URL.Path)
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		src := Source{
			URL:      srv.URL + "/list.m3u8?t=old",
			Playlist: true,
			Refresh: func(context.Context) (Source, error) {
				return Source{URL: srv.URL + "/list.m3u8?t=new", Playlist: true}, nil
			},
		}
		r, _, rem, err := FetchHLSAt(context.Background(), context.Background(), srv.Client(), src, 23*time.Second)
		if err != nil {
			t.Fatalf("FetchHLSAt: %v", err)
		}
		if rem != 3*time.Second {
			t.Errorf("remainder = %v, want 3s", rem)
		}
		if got := string(readAll(t, r)); got != "INIT|P2|P3" {
			t.Errorf("data = %q, want INIT|P2|P3", got)
		}
	})

	t.Run("past total duration returns ErrPastEnd", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, "#EXTM3U\n#EXTINF:2.0,\np0.ts\n#EXTINF:2.0,\np1.ts\n#EXT-X-ENDLIST\n")
		}))
		defer srv.Close()
		_, _, _, err := FetchHLSAt(context.Background(), context.Background(), srv.Client(), Source{URL: srv.URL + "/list.m3u8", Playlist: true}, 5*time.Second)
		if !errors.Is(err, ErrPastEnd) {
			t.Errorf("FetchHLSAt past end = %v, want ErrPastEnd", err)
		}
	})

	t.Run("incomplete EXTINF disables segment skipping instead of misaligning", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/list.m3u8":
				// First URI lacks #EXTINF; second has #EXTINF:10.0. Must fall back to piece 0.
				io.WriteString(w, "#EXTM3U\np0.ts\n#EXTINF:10.0,\np1.ts\n#EXT-X-ENDLIST\n")
			case "/p0.ts":
				io.WriteString(w, "P0|")
			case "/p1.ts":
				io.WriteString(w, "P1")
			}
		}))
		defer srv.Close()
		r, _, rem, err := FetchHLSAt(context.Background(), context.Background(), srv.Client(), Source{URL: srv.URL + "/list.m3u8", Playlist: true}, 5*time.Second)
		if err != nil {
			t.Fatalf("FetchHLSAt: %v", err)
		}
		if rem != 5*time.Second {
			t.Errorf("remainder = %v, want full 5s fallback", rem)
		}
		if got := string(readAll(t, r)); got != "P0|P1" {
			t.Errorf("data = %q, want P0|P1 (starting from piece 0)", got)
		}
	})

	t.Run("encrypted or byte-range live playlist returns ErrLive", func(t *testing.T) {
		base, _ := url.Parse("https://audio.invalid/live.m3u8")
		for _, tc := range []struct {
			name string
			body string
		}{
			{"encrypted live", "#EXTM3U\n#EXT-X-KEY:METHOD=AES-128,URI=\"key\"\n#EXTINF:2.0,\nlive0.ts\n"},
			{"byte-range live", "#EXTM3U\n#EXTINF:2.0,\n#EXT-X-BYTERANGE:100@0\nlive0.ts\n"},
		} {
			_, _, _, err := parsePlaylist(tc.body, base, variantKey{})
			if !errors.Is(err, ErrLive) || !errors.Is(err, ErrNotSimple) {
				t.Errorf("%s: parsePlaylist err = %v, want ErrLive (wrapping ErrNotSimple)", tc.name, err)
			}
		}
	})
}

func BenchmarkParsePlaylist(b *testing.B) {
	var sb strings.Builder
	sb.WriteString("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:10\n#EXT-X-MEDIA-SEQUENCE:0\n")
	sb.WriteString("#EXT-X-MAP:URI=\"init.mp4\"\n")
	for i := range 200 {
		fmt.Fprintf(&sb, "#EXTINF:9.984,\nseg-%04d.m4s?token=abc123\n", i)
	}
	sb.WriteString("#EXT-X-ENDLIST\n")
	text := sb.String()
	base, err := url.Parse("https://cdn.example/tracks/123/playlist.m3u8")
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		pl, _, _, err := parsePlaylist(text, base, variantKey{})
		if err != nil || len(pl.pieces) != 201 {
			b.Fatalf("parsePlaylist = %d, %v", len(pl.pieces), err)
		}
	}
}
