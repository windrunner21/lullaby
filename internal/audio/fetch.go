// Package audio turns a song's audio into the 20 ms Opus frames Discord
// plays: it downloads the audio in pieces, has ffmpeg encode it, and hands the
// frames out without ever making Discord wait.
package audio

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/windrunner21/lullaby/internal/netguard"
)

const (
	// piece is how much each download request asks for. YouTube sends a 1 MB
	// piece at full speed, but throttles one long download to about twice
	// playback speed.
	piece = 1 << 20
	// ahead is how much a playing song downloads ahead of playback: about 4
	// minutes of 128 kbps audio, with expired links refreshing mid-song.
	ahead = 4 * piece
	// PreparedAhead is how much a queued-next song downloads before playback
	// starts, raised to ahead once its first frame plays.
	PreparedAhead = piece
	// globalAheadCap bounds total buffered download bytes across all guilds so
	// many concurrent mixes can't exhaust RAM; each stream still gets at least
	// one piece so active playback never starves.
	globalAheadCap int64 = 64 << 20
	// chunk is the most that's passed on at a time.
	chunk = 64 << 10
	// notReadyWait is how long to wait before asking again for a link that
	// isn't ready yet.
	notReadyWait = 250 * time.Millisecond
	// maxRefreshes bounds how many times one download asks for a fresh link:
	// enough for a 24-hour YouTube mix (~6 h per link) while keeping repeated
	// 403s (bot checks or geo-blocks) from hammering the site.
	maxRefreshes = 3
)

// quietFor is how long a server may send nothing before its request is given
// up and asked again. Waiting for room ahead doesn't count.
var quietFor = 30 * time.Second

// retries are how long to wait before asking for a piece again.
var retries = []time.Duration{250 * time.Millisecond, time.Second, 3 * time.Second}

// Source is where to download a song's audio.
type Source struct {
	URL string
	// Header is sent with every request.
	Header http.Header
	// Ready is when the link starts working. YouTube turns some links down
	// for a moment after handing them out, so until then a refusal is tried
	// again. On the Pi they worked 0 to 0.6 s after yt-dlp gave them, well
	// before the time YouTube says.
	Ready time.Time
	// Playlist is true when URL is an HLS playlist of short pieces.
	Playlist bool
	// Live is true for a live stream without a fixed end.
	Live bool
	// Refresh returns a fresh Source for the same song when this one expires
	// mid-download, or nil if the source can't be refreshed.
	Refresh func(ctx context.Context) (Source, error)
	// Ahead bounds initial buffered download bytes for this stream; <= 0 uses
	// the default playing read-ahead (4 MiB).
	Ahead int
	// OnMeta is called whenever a live stream reports new metadata (such as
	// Icecast/Shoutcast ICY headers or inline StreamTitle updates).
	OnMeta func(LiveMeta)
}

// Fetch downloads src in pieces and passes the bytes on as they arrive, up to
// ahead of whoever reads them, until the end, until ctx is done or until the
// reader is closed. Reading returns the download's error if it failed. Close
// the reader when done with it.
func Fetch(ctx context.Context, client *http.Client, src Source) io.ReadCloser {
	return fetchWithBudget(ctx, client, src, 0)
}

func fetchWithBudget(ctx context.Context, client *http.Client, src Source, usedRefreshes int) io.ReadCloser {
	f, ctx := newFetcher(ctx, src.Ahead)
	go func() {
		d := &download{
			client:    client,
			src:       src,
			total:     -1,
			refreshes: usedRefreshes,
			write:     f.write,
			writeSlab: f.writeSlab,
		}
		f.end(d.run(ctx))
	}()
	return f
}

// slabs hold downloads until ffmpeg reads them, and are used again from one
// song to the next. With one growing buffer instead, a 3.2 MB song took the
// process to 19 MB on the Pi, rather than 13 MB, and stayed there until it
// was over.
var slabs = sync.Pool{New: func() any { return new([chunk]byte) }}

// Process-wide accounting for bytes held in fetcher slabs across all guilds.
// Lock order when both are taken is strictly f.mu -> bufMu. In the normal case
// (below globalAheadCap with no waiters), accounting is a single atomic add.
var (
	bufTotal   atomic.Int64
	bufWaiting atomic.Bool
	bufMu      sync.Mutex
	bufRoom    = make(chan struct{})
)

func addGlobalBuf(delta int64) {
	if delta == 0 {
		return
	}
	total := bufTotal.Add(delta)
	if delta < 0 && total < globalAheadCap && bufWaiting.Load() {
		bufMu.Lock()
		if bufTotal.Load() < globalAheadCap && bufWaiting.Load() {
			close(bufRoom)
			bufRoom = make(chan struct{})
			bufWaiting.Store(false)
		}
		bufMu.Unlock()
	}
}

func waitGlobalBuf() <-chan struct{} {
	if bufTotal.Load() < globalAheadCap {
		return nil
	}
	bufMu.Lock()
	bufWaiting.Store(true)
	if bufTotal.Load() < globalAheadCap {
		bufMu.Unlock()
		return nil
	}
	ch := bufRoom
	bufMu.Unlock()
	return ch
}

// fetcher hands a download out as it arrives.
type fetcher struct {
	cancel   context.CancelFunc
	stopCh   chan struct{}
	stopOnce sync.Once

	mu       sync.Mutex
	changed  sync.Cond // when bytes arrive or are read, and when the download ends
	limit    int       // max buffered bytes for this stream
	maxLimit int       // hard upper bound on limit (0 means uncapped); live streams set this
	waiting  [][]byte  // arrived but not read yet, in slabs (from head)
	head     int       // index of first live slab in waiting
	read     int       // how much of the first slab has been read
	size     int       // how many bytes are waiting
	done     bool      // the download has ended
	stopped  bool      // closed, so what's left is dropped
	err      error     // why the download ended early, or was stopped
}

func newFetcher(ctx context.Context, limit int) (*fetcher, context.Context) {
	if limit <= 0 {
		limit = ahead
	}
	ctx, cancel := context.WithCancel(ctx)
	f := &fetcher{cancel: cancel, stopCh: make(chan struct{}), limit: limit}
	f.changed.L = &f.mu
	context.AfterFunc(ctx, func() { f.stop(ctx.Err()) })
	return f, ctx
}

// newCappedFetcher is newFetcher with a hard upper bound that SetAhead cannot
// raise, so live streams stay near the live edge instead of promoting to 4 MiB.
func newCappedFetcher(ctx context.Context, limit int) (*fetcher, context.Context) {
	f, ctx := newFetcher(ctx, limit)
	f.maxLimit = f.limit
	return f, ctx
}

// SetAhead updates the stream's read-ahead limit (e.g. promoting a prepared
// song to the full playing budget once its first frame goes out), clamped to
// maxLimit when set.
func (f *fetcher) SetAhead(n int) {
	if n <= 0 {
		n = ahead
	}
	f.mu.Lock()
	if f.maxLimit > 0 && n > f.maxLimit {
		n = f.maxLimit
	}
	f.limit = n
	f.changed.Broadcast()
	f.mu.Unlock()
}

func (f *fetcher) Read(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for f.size == 0 && !f.done && !f.stopped {
		f.changed.Wait()
	}
	switch {
	case f.stopped:
		return 0, f.err
	case f.size > 0:
		first := f.waiting[f.head]
		n := copy(p, first[f.read:])
		f.read += n
		f.size -= n
		addGlobalBuf(-int64(n))
		if f.read == len(first) {
			slabs.Put((*[chunk]byte)(first[:chunk]))
			f.waiting[f.head] = nil
			f.head++
			f.read = 0
			switch {
			case f.head == len(f.waiting):
				f.waiting, f.head = f.waiting[:0], 0
			case f.head >= 64 && f.head*2 >= len(f.waiting):
				rem := copy(f.waiting, f.waiting[f.head:])
				clear(f.waiting[rem:])
				f.waiting, f.head = f.waiting[:rem], 0
			}
		}
		f.changed.Broadcast() // room for more
		return n, nil
	case f.err != nil:
		return 0, f.err
	}
	return 0, io.EOF
}

// popSlab removes and returns the front waiting slab (and its unread offset).
// The caller owns the returned slab and must return it to slabs when done.
func (f *fetcher) popSlab() ([]byte, int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for f.size == 0 && !f.done && !f.stopped {
		f.changed.Wait()
	}
	switch {
	case f.stopped:
		return nil, 0, f.err
	case f.size > 0:
		first := f.waiting[f.head]
		start := f.read
		n := len(first) - start
		f.waiting[f.head] = nil
		f.head++
		f.read = 0
		f.size -= n
		addGlobalBuf(-int64(n))
		switch {
		case f.head == len(f.waiting):
			f.waiting, f.head = f.waiting[:0], 0
		case f.head >= 64 && f.head*2 >= len(f.waiting):
			rem := copy(f.waiting, f.waiting[f.head:])
			clear(f.waiting[rem:])
			f.waiting, f.head = f.waiting[:rem], 0
		}
		f.changed.Broadcast()
		return first, start, nil
	case f.err != nil:
		return nil, 0, f.err
	}
	return nil, 0, io.EOF
}

// WriteTo streams buffered slabs straight to w without an extra copy.
func (f *fetcher) WriteTo(w io.Writer) (int64, error) {
	var total int64
	for {
		slab, start, err := f.popSlab()
		if err == io.EOF {
			return total, nil
		}
		if err != nil {
			return total, err
		}
		n, werr := w.Write(slab[start:])
		slabs.Put((*[chunk]byte)(slab[:chunk]))
		total += int64(n)
		if werr != nil {
			return total, werr
		}
	}
}

// feedTo streams buffered slabs straight to w, separating writer failures
// (ffmpeg closed stdin) from download failures.
func (f *fetcher) feedTo(w io.Writer) (writeErr, readErr error) {
	for {
		slab, start, err := f.popSlab()
		if err == io.EOF {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		_, werr := w.Write(slab[start:])
		slabs.Put((*[chunk]byte)(slab[:chunk]))
		if werr != nil {
			return werr, nil
		}
	}
}

// Close stops the download.
func (f *fetcher) Close() error {
	f.cancel()
	return nil
}

func (f *fetcher) limitLocked() int {
	if f.limit <= 0 {
		return ahead
	}
	return f.limit
}

// waitRoomLocked waits until this stream has buffer room under both its own
// limit and the global cap, returning with f.mu held on success or unlocked on
// error. onPause, if non-nil, is called right before blocking.
func (f *fetcher) waitRoomLocked(onPause func()) error {
	for {
		for f.size >= f.limitLocked() && !f.stopped {
			if onPause != nil {
				onPause()
			}
			f.changed.Wait()
		}
		if f.stopped {
			err := f.err
			f.mu.Unlock()
			return err
		}
		if f.size < piece {
			return nil
		}
		ch := waitGlobalBuf()
		if ch == nil {
			return nil
		}
		stopCh := f.stopCh
		f.mu.Unlock()
		if onPause != nil {
			onPause()
		}
		select {
		case <-ch:
		case <-stopCh:
			f.mu.Lock()
			err := f.err
			f.mu.Unlock()
			return err
		}
		f.mu.Lock()
		if f.stopped {
			err := f.err
			f.mu.Unlock()
			return err
		}
	}
}

// writeSlab takes ownership of a pooled slab (cap == chunk) and appends it
// directly to f.waiting without copying, or packs small slabs into a partially
// filled tail slab to avoid wasting backing capacity.
func (f *fetcher) writeSlab(slab []byte, onPause func()) error {
	if len(slab) == 0 {
		slabs.Put((*[chunk]byte)(slab[:chunk]))
		return nil
	}
	f.mu.Lock()
	if err := f.waitRoomLocked(onPause); err != nil {
		slabs.Put((*[chunk]byte)(slab[:chunk]))
		return err
	}
	f.size += len(slab)
	addGlobalBuf(int64(len(slab)))
	last := len(f.waiting) - 1
	if len(slab) < chunk/2 && last >= f.head && chunk-len(f.waiting[last]) >= len(slab) {
		f.waiting[last] = append(f.waiting[last], slab...)
		slabs.Put((*[chunk]byte)(slab[:chunk]))
	} else {
		f.waiting = append(f.waiting, slab)
	}
	f.changed.Broadcast()
	f.mu.Unlock()
	return nil
}

// write keeps downloaded bytes, waiting while the stream or global buffer is
// full and chunking large inputs (like HLS segments) to respect the limit.
func (f *fetcher) write(b []byte) error {
	for len(b) > 0 {
		f.mu.Lock()
		if err := f.waitRoomLocked(nil); err != nil {
			return err
		}
		room := max(f.limitLocked()-f.size, chunk)
		take := min(len(b), room)
		part := b[:take]
		b = b[take:]
		f.size += len(part)
		addGlobalBuf(int64(len(part)))
		for len(part) > 0 {
			last := len(f.waiting) - 1
			if last < f.head || len(f.waiting[last]) == chunk {
				f.waiting = append(f.waiting, slabs.Get().(*[chunk]byte)[:0])
				last++
			}
			n := copy(f.waiting[last][len(f.waiting[last]):chunk], part)
			f.waiting[last] = f.waiting[last][:len(f.waiting[last])+n]
			part = part[n:]
		}
		f.changed.Broadcast()
		f.mu.Unlock()
	}
	return nil
}

// end marks the download as over; reads get what's left, then err.
func (f *fetcher) end(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.done && !f.stopped {
		f.done, f.err = true, err
	}
	f.changed.Broadcast()
}

// stop drops what's left once the download is stopped.
func (f *fetcher) stop(err error) {
	f.mu.Lock()
	if !f.stopped {
		f.stopped, f.err = true, err
		for _, slab := range f.waiting[f.head:] {
			slabs.Put((*[chunk]byte)(slab[:chunk]))
		}
		addGlobalBuf(-int64(f.size))
		f.waiting, f.head, f.read, f.size = nil, 0, 0, 0
		if f.stopCh != nil {
			f.stopOnce.Do(func() { close(f.stopCh) })
		}
		f.changed.Broadcast()
	}
	f.mu.Unlock()
}

// download asks for a file a piece at a time.
type download struct {
	client    *http.Client
	src       Source
	offset    int64 // how much has been passed on
	total     int64 // the file's size, or -1 when unknown
	refreshes int
	buf       []byte
	write     func([]byte) error
	writeSlab func(slab []byte, onPause func()) error
}

func (d *download) run(ctx context.Context) error {
	refreshedAt := int64(-1)
	for d.total < 0 || d.offset < d.total {
		var done bool
		err := retry(ctx, func() error {
			var err error
			done, err = d.whenReady(ctx)
			return err
		})
		if err != nil && expired(err) && d.src.Refresh != nil && d.refreshes < maxRefreshes && refreshedAt != d.offset {
			refreshedAt = d.offset
			d.refreshes++
			if rerr := d.refresh(ctx); rerr != nil {
				return rerr
			}
			continue
		}
		if err != nil || done {
			return err
		}
	}
	return nil
}

// refresh replaces d.src with a fresh link for the same song.
func (d *download) refresh(ctx context.Context) error {
	fresh, err := d.src.Refresh(ctx)
	if err != nil {
		return fmt.Errorf("refresh link: %w", err)
	}
	if fresh.Playlist || fresh.URL == "" || (fresh.URL == d.src.URL && equalHeader(fresh.Header, d.src.Header)) {
		return errors.New("refresh link: no new audio link")
	}
	if d.offset > 0 && !sameAudioIdentity(d.src.URL, fresh.URL) {
		return fmt.Errorf("refresh link: %w: different format or length", errChanged)
	}
	if d.offset == 0 {
		d.total = -1
	}
	fresh.Refresh = d.src.Refresh
	d.src = fresh
	return nil
}

// sameAudioIdentity checks YouTube's itag and clen query parameters when both
// links carry them, so a refresh can't splice a different format or file.
func sameAudioIdentity(oldURL, newURL string) bool {
	u1, err1 := url.Parse(oldURL)
	u2, err2 := url.Parse(newURL)
	if err1 != nil || err2 != nil {
		return true
	}
	q1, q2 := u1.Query(), u2.Query()
	for _, key := range []string{"itag", "clen"} {
		v1, v2 := q1.Get(key), q2.Get(key)
		if v1 != "" && v2 != "" && v1 != v2 {
			return false
		}
	}
	return true
}

func equalHeader(a, b http.Header) bool {
	if len(a) != len(b) {
		return false
	}
	for k, vs := range a {
		if !slices.Equal(vs, b[k]) {
			return false
		}
	}
	return true
}

// whenReady asks for the next piece, and again every notReadyWait while
// YouTube turns down a link that isn't ready yet.
func (d *download) whenReady(ctx context.Context) (bool, error) {
	for {
		done, err := d.piece(ctx)
		var s *statusError
		if !errors.As(err, &s) || s.code != http.StatusForbidden || !time.Now().Before(d.src.Ready) {
			return done, err
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(notReadyWait):
		}
	}
}

// piece asks for the next piece and passes it on as it arrives. A piece cut
// short is picked up where it stopped by the next try. done is true once the
// whole file is in.
func (d *download) piece(ctx context.Context) (done bool, err error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	quiet := time.AfterFunc(quietFor, cancel)
	defer quiet.Stop()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.src.URL, nil)
	if err != nil {
		return false, err
	}
	if d.src.Header != nil {
		req.Header = d.src.Header.Clone()
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", d.offset, d.offset+piece-1))
	resp, err := d.client.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()

	want := int64(-1) // how much this answer holds, when it says
	switch {
	case resp.StatusCode == http.StatusOK && d.offset == 0:
		// The server ignores ranges and sends everything in one go.
	case resp.StatusCode == http.StatusRequestedRangeNotSatisfiable && d.offset > 0:
		if d.total >= 0 && d.offset < d.total {
			return false, fmt.Errorf("%w: ended early at %d of %d", errChanged, d.offset, d.total)
		}
		if n, ok := unsatisfiedTotal(resp.Header.Get("Content-Range")); ok && n != d.offset {
			return false, fmt.Errorf("%w: size %d does not match offset %d", errChanged, n, d.offset)
		}
		return true, nil // asked past the end
	case resp.StatusCode != http.StatusPartialContent:
		return false, &statusError{resp.StatusCode}
	default:
		if start, end, total, ok := contentRange(resp.Header.Get("Content-Range")); ok {
			if start != d.offset || end < start || end-start >= piece {
				return false, fmt.Errorf("asked for bytes from %d, got %d-%d", d.offset, start, end)
			}
			if d.total >= 0 && total >= 0 && total != d.total {
				return false, fmt.Errorf("%w: size %d, had %d", errChanged, total, d.total)
			}
			if total >= 0 {
				d.total = total
			}
			if d.total >= 0 && end >= d.total {
				return false, fmt.Errorf("%w: range end %d past total %d", errChanged, end, d.total)
			}
			want = end - start + 1
		}
	}

	n, err := d.pass(resp.Body, quiet, want)
	switch {
	case err != nil:
		return false, err
	case resp.StatusCode == http.StatusOK:
		return true, nil
	case want >= 0 && n < want:
		return false, io.ErrUnexpectedEOF
	case want < 0 && n < piece:
		if d.total >= 0 && d.offset < d.total {
			return false, io.ErrUnexpectedEOF
		}
		return true, nil // a short piece of a file whose size nobody said is the last
	}
	return false, nil
}

// pass hands body on as it arrives (up to limit bytes when >= 0) and returns
// how much there was. quiet gives the request up when the server goes quiet
// for quietFor; it's stopped while the bytes wait for room ahead.
func (d *download) pass(body io.Reader, quiet *time.Timer, limit int64) (int64, error) {
	if d.writeSlab != nil {
		return d.passSlabs(body, quiet, limit)
	}
	var n int64
	for {
		buf := d.buf
		if len(buf) == 0 {
			slab := slabs.Get().(*[chunk]byte)
			defer slabs.Put(slab)
			d.buf = slab[:]
			buf = d.buf
		}
		if limit >= 0 {
			rem := limit - n
			if rem == 0 {
				var extra [1]byte
				k, err := body.Read(extra[:])
				if k > 0 {
					return n, fmt.Errorf("%w: response exceeded declared range of %d bytes", errChanged, limit)
				}
				if err == io.EOF || err == nil {
					return n, nil
				}
				return n, err
			}
			if rem < int64(len(buf)) {
				buf = buf[:rem]
			}
		}
		k, err := body.Read(buf)
		if k > 0 {
			quiet.Stop()
			if err := d.write(buf[:k]); err != nil {
				return n, err
			}
			quiet.Reset(quietFor)
			n += int64(k)
			d.offset += int64(k)
		}
		if err == io.EOF {
			return n, nil
		}
		if err != nil {
			return n, err
		}
	}
}

// passSlabs reads body straight into pooled slabs and transfers full slabs
// directly to fetcher without copying, throttling quiet timer resets when writes
// don't block.
func (d *download) passSlabs(body io.Reader, quiet *time.Timer, limit int64) (int64, error) {
	var n int64
	var slab *[chunk]byte
	filled := 0
	defer func() {
		if slab != nil {
			slabs.Put(slab)
		}
	}()
	lastReset := time.Now()
	resetEvery := quietFor / 4
	paused := false
	onPause := func() {
		quiet.Stop()
		paused = true
	}
	flush := func() error {
		if filled == 0 {
			return nil
		}
		s := slab[:filled]
		slab, filled = nil, 0
		if err := d.writeSlab(s, onPause); err != nil {
			return err
		}
		if paused || time.Since(lastReset) >= resetEvery {
			quiet.Reset(quietFor)
			lastReset = time.Now()
			paused = false
		}
		return nil
	}

	for {
		if limit >= 0 && n == limit {
			if err := flush(); err != nil {
				return n, err
			}
			var extra [1]byte
			k, err := body.Read(extra[:])
			if k > 0 {
				return n, fmt.Errorf("%w: response exceeded declared range of %d bytes", errChanged, limit)
			}
			if err == io.EOF || err == nil {
				return n, nil
			}
			return n, err
		}
		if slab == nil {
			slab = slabs.Get().(*[chunk]byte)
		}
		maxRead := chunk - filled
		if limit >= 0 {
			if rem := limit - n; rem < int64(maxRead) {
				maxRead = int(rem)
			}
		}
		k, err := body.Read(slab[filled : filled+maxRead])
		if k > 0 {
			filled += k
			n += int64(k)
			d.offset += int64(k)
			// Forward immediately for the first slab so playback starts without
			// waiting to fill 48 KiB; pack subsequent reads to keep slabs full.
			if filled >= chunk*3/4 || d.offset <= chunk || err != nil || (limit >= 0 && n == limit) {
				if werr := flush(); werr != nil {
					return n, werr
				}
			} else if time.Since(lastReset) >= resetEvery {
				quiet.Reset(quietFor)
				lastReset = time.Now()
			}
		}
		if err == io.EOF {
			if werr := flush(); werr != nil {
				return n, werr
			}
			return n, nil
		}
		if err != nil {
			if werr := flush(); werr != nil {
				return n, werr
			}
			return n, err
		}
	}
}

// contentRange reads a Content-Range header like "bytes 0-1048575/4767222".
// total is -1 when the server doesn't know it.
func contentRange(h string) (start, end, total int64, ok bool) {
	rest, hasPrefix := strings.CutPrefix(h, "bytes ")
	if !hasPrefix {
		return 0, 0, 0, false
	}
	rangePart, sizePart, ok := strings.Cut(rest, "/")
	if !ok {
		return 0, 0, 0, false
	}
	startStr, endStr, ok := strings.Cut(rangePart, "-")
	if !ok {
		return 0, 0, 0, false
	}
	var err error
	if start, err = strconv.ParseInt(startStr, 10, 64); err != nil || start < 0 {
		return 0, 0, 0, false
	}
	if end, err = strconv.ParseInt(endStr, 10, 64); err != nil || end < 0 {
		return 0, 0, 0, false
	}
	total = -1
	if sizePart != "*" {
		if total, err = strconv.ParseInt(sizePart, 10, 64); err != nil || total < 0 {
			return 0, 0, 0, false
		}
	}
	return start, end, total, true
}

// unsatisfiedTotal reads the total length from a 416 Content-Range header like
// "bytes */1048576".
func unsatisfiedTotal(h string) (int64, bool) {
	rest, ok := strings.CutPrefix(h, "bytes */")
	if !ok {
		return 0, false
	}
	n, err := strconv.ParseInt(rest, 10, 64)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

// statusError is a request answered with an HTTP error.
type statusError struct{ code int }

func (e *statusError) Error() string {
	return fmt.Sprintf("%d %s", e.code, http.StatusText(e.code))
}

// retry runs try until it works, it fails for good, or the retries run out.
func retry(ctx context.Context, try func() error) error {
	for attempt := 0; ; attempt++ {
		err := try()
		if err == nil || !temporary(err) || attempt == len(retries) || ctx.Err() != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(retries[attempt]):
		}
	}
}

// errChanged is returned when a refreshed link points at a different file.
var errChanged = errors.New("audio changed")

// expired reports whether err looks like a signed audio link that expired.
func expired(err error) bool {
	var s *statusError
	if !errors.As(err, &s) {
		return false
	}
	return s.code == http.StatusForbidden || s.code == http.StatusUnauthorized || s.code == http.StatusGone
}

// temporary reports whether asking again might work. A server that says no,
// like YouTube once a link has expired, won't change its mind, and an answer
// too big stays too big, as does an address refused.
func temporary(err error) bool {
	if errors.Is(err, ErrTooBig) || errors.Is(err, netguard.ErrPrivate) || errors.Is(err, errChanged) {
		return false
	}
	var s *statusError
	if errors.As(err, &s) {
		return s.code == http.StatusTooManyRequests || s.code >= 500
	}
	return true
}
