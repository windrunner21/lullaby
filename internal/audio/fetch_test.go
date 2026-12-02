package audio

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// noise is n bytes that stand in for a song.
func noise(n int) []byte {
	b := make([]byte, n)
	rand.NewChaCha8([32]byte{}).Read(b)
	return b
}

// serve starts a server that answers with h and counts the requests.
func serve(t *testing.T, h http.HandlerFunc) (*httptest.Server, *atomic.Int32) {
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		h(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, &n
}

// ranges answers range requests for data, like YouTube's video servers.
func ranges(data []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "song.webm", time.Time{}, bytes.NewReader(data))
	}
}

func readAll(t *testing.T, r io.ReadCloser) []byte {
	t.Helper()
	defer r.Close()
	got, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestFetchInPieces(t *testing.T) {
	data := noise(2*piece + piece/2)
	srv, n := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("User-Agent") != "test-agent" {
			http.Error(w, "the site's headers went missing", http.StatusForbidden)
			return
		}
		ranges(data)(w, r)
	})
	got := readAll(t, Fetch(context.Background(), srv.Client(), Source{URL: srv.URL, Header: http.Header{"User-Agent": {"test-agent"}}}))
	if !bytes.Equal(got, data) {
		t.Fatalf("got %d bytes, want the same %d", len(got), len(data))
	}
	if n.Load() != 3 {
		t.Errorf("%d requests, want 3 pieces", n.Load())
	}
}

func TestFetcherKeepsOrder(t *testing.T) {
	// Bytes written and read in every size, across slabs, come out as they went in.
	data := noise(5*chunk + 123)
	f := &fetcher{cancel: func() {}}
	f.changed.L = &f.mu
	go func() {
		rest := data
		for i := 0; len(rest) > 0; i++ {
			n := min([]int{1, chunk - 1, 2, chunk, 3 * chunk / 2, 77}[i%6], len(rest))
			f.write(rest[:n])
			rest = rest[n:]
		}
		f.end(nil)
	}()
	var got []byte
	for i := 0; ; i++ {
		buf := make([]byte, []int{1, 1000, chunk, chunk + 5, 3}[i%5])
		n, err := f.Read(buf)
		got = append(got, buf[:n]...)
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("got %d bytes, want the same %d", len(got), len(data))
	}
}

func TestFetchExactPieces(t *testing.T) {
	data := noise(2 * piece)
	srv, n := serve(t, ranges(data))
	if got := readAll(t, Fetch(context.Background(), srv.Client(), Source{URL: srv.URL})); !bytes.Equal(got, data) {
		t.Fatalf("got %d bytes, want the same %d", len(got), len(data))
	}
	if n.Load() != 2 {
		t.Errorf("%d requests, want 2 and none past the end", n.Load())
	}
}

func TestFetchWithoutRanges(t *testing.T) {
	data := noise(piece + 1234)
	srv, n := serve(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write(data) // ignores the Range header
	})
	if got := readAll(t, Fetch(context.Background(), srv.Client(), Source{URL: srv.URL})); !bytes.Equal(got, data) {
		t.Fatalf("got %d bytes, want the same %d", len(got), len(data))
	}
	if n.Load() != 1 {
		t.Errorf("%d requests, want 1", n.Load())
	}
}

func TestFetchRetriesABusyServer(t *testing.T) {
	data := noise(piece + piece/2)
	var failed atomic.Bool
	srv, n := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") != "bytes=0-1048575" && !failed.Swap(true) {
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return
		}
		ranges(data)(w, r)
	})
	if got := readAll(t, Fetch(context.Background(), srv.Client(), Source{URL: srv.URL})); !bytes.Equal(got, data) {
		t.Fatalf("got %d bytes, want the same %d", len(got), len(data))
	}
	if n.Load() != 3 {
		t.Errorf("%d requests, want 2 pieces and the busy one again", n.Load())
	}
}

func TestFetchPicksUpWhereItWasCut(t *testing.T) {
	data := noise(piece + piece/2)
	var cut atomic.Bool
	var asked []string
	var mu sync.Mutex
	srv, _ := serve(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		asked = append(asked, r.Header.Get("Range"))
		mu.Unlock()
		if !cut.Swap(true) {
			// Promise the whole piece, send a third of it, and hang up.
			w.Header().Set("Content-Range", "bytes 0-1048575/"+strconv.Itoa(len(data)))
			w.Header().Set("Content-Length", strconv.Itoa(piece))
			w.WriteHeader(http.StatusPartialContent)
			w.Write(data[:300000])
			return
		}
		ranges(data)(w, r)
	})
	if got := readAll(t, Fetch(context.Background(), srv.Client(), Source{URL: srv.URL})); !bytes.Equal(got, data) {
		t.Fatalf("got %d bytes, want the same %d", len(got), len(data))
	}
	mu.Lock()
	defer mu.Unlock()
	if len(asked) < 2 || asked[1] != "bytes=300000-1348575" {
		t.Errorf("asked for %q, want the second request to start where the first was cut", asked)
	}
}

func TestFetchPassesBytesOnRightAway(t *testing.T) {
	data := noise(piece)
	release := make(chan struct{})
	srv, _ := serve(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Range", "bytes 0-1048575/"+strconv.Itoa(len(data)))
		w.Header().Set("Content-Length", strconv.Itoa(piece))
		w.WriteHeader(http.StatusPartialContent)
		w.Write(data[:4096])
		w.(http.Flusher).Flush()
		<-release // the rest of the piece is slow to come
		w.Write(data[4096:])
	})
	defer close(release)
	f := Fetch(context.Background(), srv.Client(), Source{URL: srv.URL})
	defer f.Close()

	got := make(chan error, 1)
	go func() {
		_, err := io.ReadFull(f, make([]byte, 4096))
		got <- err
	}()
	select {
	case err := <-got:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the first bytes waited for the rest of the piece")
	}
}

func TestFetchGivesUp(t *testing.T) {
	srv, n := serve(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "expired", http.StatusForbidden)
	})
	f := Fetch(context.Background(), srv.Client(), Source{URL: srv.URL})
	defer f.Close()
	if _, err := io.ReadAll(f); err == nil || !strings.Contains(err.Error(), "403") {
		t.Errorf("error = %v, want the 403", err)
	}
	if n.Load() != 1 {
		t.Errorf("%d requests, want 1: a site that says no won't change its mind", n.Load())
	}
}

func TestFetchWaitsForANewLink(t *testing.T) {
	data := noise(piece / 2)
	var refused atomic.Int32
	srv, _ := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if refused.Add(1) <= 2 {
			http.Error(w, "not yet", http.StatusForbidden)
			return
		}
		ranges(data)(w, r)
	})
	src := Source{URL: srv.URL, Ready: time.Now().Add(5 * time.Second)}
	start := time.Now()
	if got := readAll(t, Fetch(context.Background(), srv.Client(), src)); !bytes.Equal(got, data) {
		t.Fatalf("got %d bytes, want the same %d", len(got), len(data))
	}
	// Two refusals cost two short waits, not the 5 s until Ready.
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("took %v, want it to start as soon as the link worked", took)
	}
}

func TestFetchStaysAhead(t *testing.T) {
	data := noise(24 * piece)
	srv, n := serve(t, ranges(data))
	f := Fetch(context.Background(), srv.Client(), Source{URL: srv.URL})

	// Nobody reads yet, so the download should stop about 16 pieces ahead.
	last, stable := int32(-1), time.Now()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline) && time.Since(stable) < 200*time.Millisecond; {
		if now := n.Load(); now != last {
			last, stable = now, time.Now()
		}
		time.Sleep(10 * time.Millisecond)
	}
	if last > ahead/piece+2 {
		t.Errorf("downloaded %d pieces with nobody reading, want at most %d", last, ahead/piece+2)
	}
	if got := readAll(t, f); !bytes.Equal(got, data) {
		t.Fatalf("got %d bytes, want the same %d", len(got), len(data))
	}
}

func TestFetchClose(t *testing.T) {
	srv, _ := serve(t, ranges(noise(24*piece)))
	f := Fetch(context.Background(), srv.Client(), Source{URL: srv.URL})
	f.Close()
	if _, err := io.ReadAll(f); !errors.Is(err, context.Canceled) {
		t.Errorf("reading after Close: %v, want context.Canceled", err)
	}
}

func TestContentRange(t *testing.T) {
	tests := []struct {
		in                string
		start, end, total int64
		ok                bool
	}{
		{"bytes 0-1048575/4767222", 0, 1048575, 4767222, true},
		{"bytes 1048576-2097151/*", 1048576, 2097151, -1, true},
		{"", 0, 0, 0, false},
		{"bytes */4767222", 0, 0, 0, false},
	}
	for _, tt := range tests {
		start, end, total, ok := contentRange(tt.in)
		if start != tt.start || end != tt.end || total != tt.total || ok != tt.ok {
			t.Errorf("contentRange(%q) = %d, %d, %d, %v", tt.in, start, end, total, ok)
		}
	}
}

func TestFetchRefreshesExpiredLink(t *testing.T) {
	data := noise(2*piece + piece/2)
	srv, _ := serve(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1":
			if r.Header.Get("Range") != "bytes=0-1048575" {
				http.Error(w, "expired", http.StatusForbidden)
				return
			}
		case "/v2":
			if r.Header.Get("X-Token") != "t2" || r.Header.Get("Range") != "bytes=1048576-2097151" {
				http.Error(w, "expired", http.StatusUnauthorized)
				return
			}
		case "/v3":
			if r.Header.Get("X-Token") != "t3" {
				http.Error(w, "bad token", http.StatusForbidden)
				return
			}
		default:
			http.NotFound(w, r)
			return
		}
		ranges(data)(w, r)
	})
	var refreshes atomic.Int32
	src := Source{
		URL: srv.URL + "/v1",
		Refresh: func(context.Context) (Source, error) {
			switch refreshes.Add(1) {
			case 1:
				return Source{URL: srv.URL + "/v2", Header: http.Header{"X-Token": {"t2"}}}, nil
			default:
				return Source{URL: srv.URL + "/v3", Header: http.Header{"X-Token": {"t3"}}}, nil
			}
		},
	}
	got := readAll(t, Fetch(context.Background(), srv.Client(), src))
	if !bytes.Equal(got, data) {
		t.Fatalf("got %d bytes, want the same %d", len(got), len(data))
	}
	if n := refreshes.Load(); n != 2 {
		t.Errorf("refreshed %d times, want 2", n)
	}
}

func TestFetchRefreshDoesNotLoop(t *testing.T) {
	srv, n := serve(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "still forbidden", http.StatusForbidden)
	})
	var refreshes atomic.Int32
	src := Source{
		URL: srv.URL + "/v1",
		Refresh: func(context.Context) (Source, error) {
			refreshes.Add(1)
			return Source{URL: srv.URL + "/v2"}, nil
		},
	}
	f := Fetch(context.Background(), srv.Client(), src)
	defer f.Close()
	if _, err := io.ReadAll(f); err == nil || !strings.Contains(err.Error(), "403") {
		t.Errorf("error = %v, want 403", err)
	}
	if refreshes.Load() != 1 || n.Load() != 2 {
		t.Errorf("refreshed %d times with %d HTTP requests, want 1 and 2", refreshes.Load(), n.Load())
	}
}

func TestFetchRefreshRejectsDifferentSize(t *testing.T) {
	first := noise(2*piece + 100)
	other := noise(3*piece + 200)
	srv, n := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1" {
			if r.Header.Get("Range") != "bytes=0-1048575" {
				http.Error(w, "expired", http.StatusForbidden)
				return
			}
			ranges(first)(w, r)
			return
		}
		ranges(other)(w, r)
	})
	src := Source{
		URL: srv.URL + "/v1",
		Refresh: func(context.Context) (Source, error) {
			return Source{URL: srv.URL + "/other"}, nil
		},
	}
	f := Fetch(context.Background(), srv.Client(), src)
	defer f.Close()
	if _, err := io.ReadAll(f); !errors.Is(err, errChanged) {
		t.Errorf("error = %v, want errChanged", err)
	}
	if n.Load() != 3 {
		t.Errorf("%d requests, want 3 (piece 0, 403 on piece 1, single rejected probe on /other)", n.Load())
	}
}

func TestFetchRefreshRejectsShorterFile416(t *testing.T) {
	first := noise(2*piece + 100)
	shorter := noise(piece) // shorter than first -> piece 1 asks past its end -> 416
	srv, _ := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1" {
			if r.Header.Get("Range") != "bytes=0-1048575" {
				http.Error(w, "expired", http.StatusForbidden)
				return
			}
			ranges(first)(w, r)
			return
		}
		ranges(shorter)(w, r)
	})
	src := Source{
		URL: srv.URL + "/v1",
		Refresh: func(context.Context) (Source, error) {
			return Source{URL: srv.URL + "/shorter"}, nil
		},
	}
	f := Fetch(context.Background(), srv.Client(), src)
	defer f.Close()
	if _, err := io.ReadAll(f); !errors.Is(err, errChanged) {
		t.Errorf("error = %v, want errChanged on premature 416", err)
	}
}

func TestFetchWildcardTotalPreservesKnownTotal(t *testing.T) {
	data := noise(3 * piece)
	srv, _ := serve(t, func(w http.ResponseWriter, r *http.Request) {
		var start, end int
		fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &start, &end)
		if start == 0 {
			ranges(data)(w, r)
			return
		}
		if start == piece {
			// Piece 1 returns unknown total "*"; piece 2 returns 416 prematurely.
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/*", start, end))
			w.WriteHeader(http.StatusPartialContent)
			w.Write(data[start : end+1])
			return
		}
		w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
	})
	f := Fetch(context.Background(), srv.Client(), Source{URL: srv.URL})
	defer f.Close()
	if _, err := io.ReadAll(f); !errors.Is(err, errChanged) {
		t.Errorf("error = %v, want errChanged (known total must not be cleared by *)", err)
	}
}

func TestFetchRefreshAllowsHeaderOnlyAndChecksIdentity(t *testing.T) {
	data := noise(piece + piece/2)
	srv, _ := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") != "bytes=0-1048575" && r.Header.Get("Authorization") != "Bearer fresh" {
			http.Error(w, "expired", http.StatusUnauthorized)
			return
		}
		ranges(data)(w, r)
	})
	src := Source{
		URL:    srv.URL + "/audio?itag=140&clen=1572864",
		Header: http.Header{"Authorization": {"Bearer old"}},
		Refresh: func(context.Context) (Source, error) {
			return Source{
				URL:    srv.URL + "/audio?itag=140&clen=1572864",
				Header: http.Header{"Authorization": {"Bearer fresh"}},
			}, nil
		},
	}
	if got := readAll(t, Fetch(context.Background(), srv.Client(), src)); !bytes.Equal(got, data) {
		t.Fatalf("header-only refresh got %d bytes, want %d", len(got), len(data))
	}

	// Changing itag on refresh is rejected before splicing bytes.
	bad := Source{
		URL: srv.URL + "/audio?itag=140",
		Refresh: func(context.Context) (Source, error) {
			return Source{URL: srv.URL + "/audio?itag=251"}, nil
		},
	}
	f := Fetch(context.Background(), srv.Client(), bad)
	defer f.Close()
	if _, err := io.ReadAll(f); !errors.Is(err, errChanged) {
		t.Errorf("itag mismatch error = %v, want errChanged", err)
	}
}

func TestFetchRefreshBudgetCap(t *testing.T) {
	data := noise((maxRefreshes + 2) * piece)
	var step atomic.Int32
	srv, _ := serve(t, func(w http.ResponseWriter, r *http.Request) {
		wantPath := fmt.Sprintf("/v%d", step.Load())
		if r.URL.Path != wantPath {
			http.Error(w, "expired", http.StatusForbidden)
			return
		}
		// Expire immediately after serving one piece on each version.
		step.Add(1)
		ranges(data)(w, r)
	})
	var refreshes atomic.Int32
	src := Source{
		URL: srv.URL + "/v0",
		Refresh: func(context.Context) (Source, error) {
			n := refreshes.Add(1)
			return Source{URL: fmt.Sprintf("%s/v%d", srv.URL, n)}, nil
		},
	}
	f := Fetch(context.Background(), srv.Client(), src)
	defer f.Close()
	if _, err := io.ReadAll(f); err == nil {
		t.Fatal("expected download to fail once refresh budget ran out")
	}
	if n := int(refreshes.Load()); n != maxRefreshes {
		t.Errorf("refreshed %d times, want cap of %d", n, maxRefreshes)
	}
}

func TestFetch416UnsatisfiedRangeChecksTotal(t *testing.T) {
	data := noise(2 * piece)
	t.Run("shorter file after wildcard 206", func(t *testing.T) {
		srv, _ := serve(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Range") == "bytes=0-1048575" {
				w.Header().Set("Content-Range", "bytes 0-1048575/*")
				w.WriteHeader(http.StatusPartialContent)
				w.Write(data[:piece])
				return
			}
			w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", piece/2))
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		})
		f := Fetch(context.Background(), srv.Client(), Source{URL: srv.URL})
		defer f.Close()
		if _, err := io.ReadAll(f); !errors.Is(err, errChanged) {
			t.Errorf("error = %v, want errChanged for 416 bytes */%d at offset %d", err, piece/2, piece)
		}
	})
	t.Run("longer file after wildcard 206", func(t *testing.T) {
		srv, _ := serve(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Range") == "bytes=0-1048575" {
				w.Header().Set("Content-Range", "bytes 0-1048575/*")
				w.WriteHeader(http.StatusPartialContent)
				w.Write(data[:piece])
				return
			}
			w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", 2*piece))
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		})
		f := Fetch(context.Background(), srv.Client(), Source{URL: srv.URL})
		defer f.Close()
		if _, err := io.ReadAll(f); !errors.Is(err, errChanged) {
			t.Errorf("error = %v, want errChanged for 416 bytes */%d at offset %d", err, 2*piece, piece)
		}
	})
	t.Run("exact end after wildcard 206 is clean EOF", func(t *testing.T) {
		srv, _ := serve(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Range") == "bytes=0-1048575" {
				w.Header().Set("Content-Range", "bytes 0-1048575/*")
				w.WriteHeader(http.StatusPartialContent)
				w.Write(data[:piece])
				return
			}
			w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", piece))
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		})
		got := readAll(t, Fetch(context.Background(), srv.Client(), Source{URL: srv.URL}))
		if !bytes.Equal(got, data[:piece]) {
			t.Fatalf("got %d bytes, want %d", len(got), piece)
		}
	})
}

func TestFetchOffsetZeroRefreshAllowsChangedItag(t *testing.T) {
	data := noise(piece / 2)
	srv, _ := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("itag") == "140" {
			http.Error(w, "expired", http.StatusForbidden)
			return
		}
		ranges(data)(w, r)
	})
	src := Source{
		URL: srv.URL + "/audio?itag=140&clen=999999",
		Refresh: func(context.Context) (Source, error) {
			return Source{URL: srv.URL + "/audio?itag=251&clen=" + strconv.Itoa(len(data))}, nil
		},
	}
	got := readAll(t, Fetch(context.Background(), srv.Client(), src))
	if !bytes.Equal(got, data) {
		t.Fatalf("got %d bytes, want %d", len(got), len(data))
	}

	// An interrupted zero-byte 206 sets d.total, then a 403 refreshes at offset 0
	// to a different itag/length: resetting d.total lets the new length succeed.
	var step atomic.Int32
	srv2, _ := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("itag") == "140" {
			if step.Add(1) == 1 {
				w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-1048575/%d", 3*piece))
				w.Header().Set("Content-Length", strconv.Itoa(piece))
				w.WriteHeader(http.StatusPartialContent)
				return // 0 bytes delivered before disconnect
			}
			http.Error(w, "expired", http.StatusForbidden)
			return
		}
		ranges(data)(w, r)
	})
	src2 := Source{
		URL: srv2.URL + "/audio?itag=140",
		Refresh: func(context.Context) (Source, error) {
			return Source{URL: srv2.URL + "/audio?itag=251"}, nil
		},
	}
	got2 := readAll(t, Fetch(context.Background(), srv2.Client(), src2))
	if !bytes.Equal(got2, data) {
		t.Fatalf("offset-0 stale-total refresh got %d bytes, want %d", len(got2), len(data))
	}
}

func TestFetchRejectsOversized206AndRangePastTotal(t *testing.T) {
	t.Run("206 body longer than declared Content-Range", func(t *testing.T) {
		srv, _ := serve(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Range", "bytes 0-9/20")
			w.WriteHeader(http.StatusPartialContent)
			w.Write([]byte("0123456789EXTRA"))
		})
		f := Fetch(context.Background(), srv.Client(), Source{URL: srv.URL})
		defer f.Close()
		got, err := io.ReadAll(f)
		if !errors.Is(err, errChanged) {
			t.Errorf("error = %v, want errChanged for oversized 206", err)
		}
		if string(got) != "0123456789" {
			t.Errorf("forwarded %q, must not forward bytes past declared range", got)
		}
	})

	t.Run("206 range end past total", func(t *testing.T) {
		srv, _ := serve(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Range", "bytes 0-20/20")
			w.WriteHeader(http.StatusPartialContent)
			w.Write(make([]byte, 21))
		})
		f := Fetch(context.Background(), srv.Client(), Source{URL: srv.URL})
		defer f.Close()
		if _, err := io.ReadAll(f); !errors.Is(err, errChanged) {
			t.Errorf("error = %v, want errChanged for end >= total", err)
		}
	})
}

func TestFetchPreparedAheadPromotesAndAccountsGlobalBuf(t *testing.T) {
	data := noise(6 * piece)
	srv, n := serve(t, ranges(data))
	r := Fetch(context.Background(), srv.Client(), Source{URL: srv.URL, Ahead: PreparedAhead})
	// Prepared stream stops around PreparedAhead (1 piece) with nobody reading.
	last, stable := int32(-1), time.Now()
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline) && time.Since(stable) < 150*time.Millisecond; {
		if now := n.Load(); now != last {
			last, stable = now, time.Now()
		}
		time.Sleep(10 * time.Millisecond)
	}
	if last > PreparedAhead/piece+2 {
		t.Errorf("prepared stream downloaded %d pieces before playback, want <= %d", last, PreparedAhead/piece+2)
	}
	// Promote raises read-ahead limit and delivers the full song.
	r.(interface{ SetAhead(int) }).SetAhead(ahead)
	if got := readAll(t, r); !bytes.Equal(got, data) {
		t.Fatalf("got %d bytes, want %d", len(got), len(data))
	}
	if left := bufTotal.Load(); left != 0 {
		t.Errorf("global bufTotal = %d after stream finished, want 0", left)
	}
}

func TestFetcherWriteToAndGlobalBufWakeup(t *testing.T) {
	// Partial Read followed by WriteTo delivers the exact remaining bytes.
	f, _ := newFetcher(context.Background(), ahead)
	want := noise(2*chunk + 1234)
	go func() {
		for off := 0; off < len(want); off += chunk {
			end := min(off+chunk, len(want))
			s := slabs.Get().(*[chunk]byte)
			n := copy(s[:], want[off:end])
			if err := f.writeSlab(s[:n], nil); err != nil {
				return
			}
		}
		f.end(nil)
	}()
	head := make([]byte, 500)
	if _, err := io.ReadFull(f, head); err != nil {
		t.Fatal(err)
	}
	var tail bytes.Buffer
	if _, err := f.WriteTo(&tail); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(append(head, tail.Bytes()...), want) {
		t.Fatal("Read + WriteTo corrupted bytes")
	}

	// Simulate hitting globalAheadCap so waitGlobalBuf blocks and addGlobalBuf wakes it.
	addGlobalBuf(globalAheadCap)
	ch := waitGlobalBuf()
	if ch == nil {
		addGlobalBuf(-globalAheadCap)
		t.Fatal("waitGlobalBuf returned nil while at globalAheadCap")
	}
	addGlobalBuf(-globalAheadCap)
	select {
	case <-ch:
	case <-time.After(time.Second):
		t.Fatal("addGlobalBuf did not wake waitGlobalBuf waiter")
	}
	if left := bufTotal.Load(); left != 0 {
		t.Errorf("bufTotal = %d after release, want 0", left)
	}
}

func BenchmarkFetcherTransfer(b *testing.B) {
	data := bytes.Repeat([]byte{0xab}, 4*piece)
	b.Run("Read", func(b *testing.B) {
		b.SetBytes(int64(len(data)))
		b.ReportAllocs()
		for b.Loop() {
			f, _ := newFetcher(context.Background(), ahead)
			go func() {
				for off := 0; off < len(data); off += chunk {
					if err := f.write(data[off : off+chunk]); err != nil {
						return
					}
				}
				f.end(nil)
			}()
			buf := make([]byte, chunk)
			for {
				_, err := f.Read(buf)
				if err == io.EOF {
					break
				}
				if err != nil {
					b.Fatal(err)
				}
			}
			f.Close()
		}
	})
	b.Run("WriteTo", func(b *testing.B) {
		b.SetBytes(int64(len(data)))
		b.ReportAllocs()
		for b.Loop() {
			f, _ := newFetcher(context.Background(), ahead)
			go func() {
				for off := 0; off < len(data); off += chunk {
					s := slabs.Get().(*[chunk]byte)
					copy(s[:], data[off:off+chunk])
					if err := f.writeSlab(s[:], nil); err != nil {
						return
					}
				}
				f.end(nil)
			}()
			if _, err := f.WriteTo(io.Discard); err != nil {
				b.Fatal(err)
			}
			f.Close()
		}
	})
}
