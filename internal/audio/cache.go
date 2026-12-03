package audio

import (
	"bufio"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// DefaultCacheSize is the default disk cache limit when a cache folder is
	// configured: 512 MiB, about 150 average songs at 128 kbps Opus.
	DefaultCacheSize int64 = 512 << 20
	// maxCacheEntry is the largest single song cached on disk: 32 MiB, about
	// 33 minutes of 128 kbps Opus, so a multi-hour mix doesn't evict the rest.
	maxCacheEntry int64 = 32 << 20
	// MaxCachedDuration skips recording songs whose known length can't fit in
	// maxCacheEntry, avoiding writing 32 MiB to flash storage only to discard it.
	MaxCachedDuration = 33 * time.Minute
	// maxCacheMeta bounds the metadata header stored at the start of a file.
	maxCacheMeta = 64 << 10
	// maxOpusFrame bounds one Opus packet read from or written to disk.
	maxOpusFrame = 16 << 10
	// recBufFrames holds the initial Stream frame burst (buffered = 500) plus
	// headroom so lazy temp-file creation never stalls or drops a normal song,
	// while still bounding RAM (~200 KB) and aborting if storage hangs.
	recBufFrames = buffered + 128
	// touchInterval throttles on-disk mtime updates for repeated plays.
	touchInterval = time.Hour

	cacheMagic      = "LBY2"
	cacheHeaderSize = 16 // 4-byte magic + 4-byte metaLen + 8-byte totalSize
	cacheExt        = ".lby"
	cacheTmp        = ".tmp-"
)

// cacheDigest is the raw SHA-256 key of a cached song. Using [32]byte as the
// map key keeps the index noscan and lets Has() run with zero allocations.
type cacheDigest [sha256.Size]byte

func (d cacheDigest) hex() string {
	return hex.EncodeToString(d[:])
}

// Cache stores played songs' encoded 20 ms Opus frames and metadata on disk,
// dropping the songs played least lately once it exceeds its size limit.
// A cache directory must belong to one Engine at a time.
type Cache struct {
	// Logger logs background cache write errors when non-nil.
	Logger *slog.Logger

	dir         string
	maxBytes    int64
	maxEntry    int64
	maxInFlight int64
	warned      atomic.Bool

	mu            sync.Mutex
	entries       map[cacheDigest]*cacheEntry
	inFlight      map[cacheDigest]int64
	inFlightBytes int64
	total         int64
	seq           uint64
}

type cacheEntry struct {
	id      cacheDigest
	size    int64
	used    time.Time
	touched time.Time
	seq     uint64
}

// OpenCache opens or creates the disk cache in dir with a size limit of
// maxBytes (DefaultCacheSize when <= 0), sweeping leftover cache temporary
// files from earlier runs and trimming existing cache entries past the limit.
// Unrelated files in dir are left untouched.
func OpenCache(dir string, maxBytes int64) (*Cache, error) {
	if maxBytes <= 0 {
		maxBytes = DefaultCacheSize
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	dirEntries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	maxEntry := min(maxCacheEntry, maxBytes)
	c := &Cache{
		dir:         dir,
		maxBytes:    maxBytes,
		maxEntry:    maxEntry,
		maxInFlight: min(maxBytes, max(maxEntry, maxBytes/4)),
		entries:     make(map[cacheDigest]*cacheEntry),
		inFlight:    make(map[cacheDigest]int64),
	}
	for _, de := range dirEntries {
		if de.IsDir() {
			continue
		}
		name := de.Name()
		if id, _, ok := strings.Cut(name, cacheTmp); ok && isCacheDigest(id) {
			_ = os.Remove(filepath.Join(dir, name))
			continue
		}
		if !strings.HasSuffix(name, cacheExt) {
			continue
		}
		id, ok := parseCacheDigest(strings.TrimSuffix(name, cacheExt))
		if !ok {
			continue
		}
		info, err := de.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		if info.Size() <= cacheHeaderSize+2 || info.Size() > c.maxEntry {
			_ = os.Remove(filepath.Join(dir, name))
			continue
		}
		mt := info.ModTime()
		c.entries[id] = &cacheEntry{id: id, size: info.Size(), used: mt, touched: mt}
		c.total += info.Size()
	}
	c.mu.Lock()
	unlink := c.evictLocked(cacheDigest{}, false)
	c.mu.Unlock()
	removeFiles(unlink)
	return c, nil
}

func isCacheDigest(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := range len(s) {
		b := s[i]
		if !((b >= '0' && b <= '9') || (b >= 'a' && b <= 'f')) {
			return false
		}
	}
	return true
}

func parseCacheDigest(s string) (cacheDigest, bool) {
	if len(s) != 64 {
		return cacheDigest{}, false
	}
	var d cacheDigest
	for i := range len(d) {
		hi, ok1 := hexNibble(s[2*i])
		lo, ok2 := hexNibble(s[2*i+1])
		if !ok1 || !ok2 {
			return cacheDigest{}, false
		}
		d[i] = hi<<4 | lo
	}
	return d, true
}

func hexNibble(b byte) (byte, bool) {
	switch {
	case b >= '0' && b <= '9':
		return b - '0', true
	case b >= 'a' && b <= 'f':
		return b - 'a' + 10, true
	}
	return 0, false
}

func cacheKey(key string) cacheDigest {
	if len(key) <= 256 {
		var buf [256]byte
		n := copy(buf[:], key)
		return sha256.Sum256(buf[:n])
	}
	return sha256.Sum256([]byte(key))
}

func cacheID(key string) string {
	d := cacheKey(key)
	return d.hex()
}

func (c *Cache) path(id cacheDigest) string {
	return filepath.Join(c.dir, id.hex()+cacheExt)
}

// Has reports whether key is currently in the cache without touching disk.
func (c *Cache) Has(key string) bool {
	id := cacheKey(key)
	c.mu.Lock()
	_, ok := c.entries[id]
	c.mu.Unlock()
	return ok
}

// Size reports the total size of cached files in bytes.
func (c *Cache) Size() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.total
}

// Len reports how many songs are currently in the cache.
func (c *Cache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

// Meta reads and validates the header and metadata for key without updating
// LRU order. If the caller rejects the metadata, calling the returned drop
// function removes that exact file inode without disturbing a newer commit.
func (c *Cache) Meta(key string) (meta []byte, drop func(), ok bool) {
	id := cacheKey(key)
	c.mu.Lock()
	_, exists := c.entries[id]
	c.mu.Unlock()
	if !exists {
		return nil, nil, false
	}
	f, err := os.Open(c.path(id))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			c.dropIfNotExist(id)
		}
		return nil, nil, false
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, nil, false
	}
	meta, totalSize, err := readCacheMeta(f)
	if err != nil || totalSize != info.Size() {
		c.dropIfSame(id, info)
		return nil, nil, false
	}
	return meta, func() { c.dropIfSame(id, info) }, true
}

var (
	// ErrPastEnd is returned when a seek position lands at or past the end of the audio.
	ErrPastEnd = errors.New("past end of song")
	// ErrNotCached is returned by OpenStreamAt when the song isn't in the cache
	// (or was corrupt and dropped).
	ErrNotCached = errors.New("not in cache")
)

// OpenStream opens key from disk as a Stream of 20 ms Opus frames without
// starting ffmpeg, verifying the file size against its header and updating
// LRU recency.
func (c *Cache) OpenStream(ctx context.Context, key string) (*Stream, bool) {
	s, err := c.OpenStreamAt(ctx, ctx, key, 0)
	return s, err == nil
}

// OpenStreamAt is OpenStream starting at offset at within the cached song
// (truncated to the 20 ms frame boundary). Played counts forward from that
// position. wait bounds the initial frame scan; life bounds the returned
// stream's reader goroutine. It returns ErrPastEnd (without dropping the cache
// entry) when at lands at or past the song's last frame, ErrNotCached on a miss
// or corrupt entry, or wait.Err() if wait is canceled while skipping.
func (c *Cache) OpenStreamAt(wait, life context.Context, key string, at time.Duration) (*Stream, error) {
	if at < 0 {
		at = 0
	}
	id := cacheKey(key)
	now := time.Now()
	c.mu.Lock()
	e, ok := c.entries[id]
	if !ok {
		c.mu.Unlock()
		return nil, ErrNotCached
	}
	needChtimes := now.Sub(e.touched) > touchInterval
	c.seq++
	e.used, e.seq = now, c.seq
	c.mu.Unlock()

	p := c.path(id)
	f, err := os.Open(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			c.dropIfNotExist(id)
		}
		return nil, ErrNotCached
	}
	if needChtimes {
		go func() {
			if err := os.Chtimes(p, now, now); err == nil {
				c.mu.Lock()
				if cur, ok := c.entries[id]; ok && now.After(cur.touched) {
					cur.touched = now
				}
				c.mu.Unlock()
			}
		}()
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, ErrNotCached
	}
	br := getBufioReader(f)
	totalSize, err := skipCacheHeader(br)
	if err != nil || totalSize != info.Size() {
		putBufioReader(br)
		f.Close()
		c.dropIfSame(id, info)
		return nil, ErrNotCached
	}
	skipFrames := int64(at / frame)
	if skipFrames > 0 {
		eof, serr := skipCachedFrames(wait, br, skipFrames)
		if serr != nil {
			putBufioReader(br)
			f.Close()
			if wait.Err() != nil && errors.Is(serr, wait.Err()) {
				return nil, serr
			}
			c.dropIfSame(id, info)
			return nil, ErrNotCached
		}
		if eof {
			putBufioReader(br)
			f.Close()
			return nil, ErrPastEnd
		}
	}
	streamCtx, cancel := context.WithCancel(life)
	s := &Stream{
		cancel:  cancel,
		frames:  make(chan []byte, buffered),
		ready:   make(chan struct{}),
		done:    make(chan struct{}),
		base:    time.Duration(skipFrames) * frame,
		reading: true,
	}
	go s.readCached(streamCtx, f, br, skipFrames, func() { c.dropIfSame(id, info) })
	return s, nil
}

// nextCachedHeader peeks the next LBY2 frame length header without advancing
// past non-EOF frames. When the 0x0000 EOF sentinel is reached, it consumes the
// sentinel and verifies no trailing bytes remain.
func nextCachedHeader(br *bufio.Reader) (size int, eof bool, err error) {
	raw, err := br.Peek(2)
	if err != nil {
		return 0, false, fmt.Errorf("cache: %w", unexpected(err))
	}
	n := int(binary.BigEndian.Uint16(raw[:2]))
	if n == 0 {
		_, _ = br.Discard(2)
		if _, err := br.Peek(1); err != io.EOF {
			return 0, false, errors.New("cache: trailing data after end")
		}
		return 0, true, nil
	}
	if n > maxOpusFrame {
		return 0, false, fmt.Errorf("cache: invalid frame size %d", n)
	}
	return n, false, nil
}

// skipCachedFrames advances br past want 20 ms frames without allocating, and
// checks that at least one frame remains afterward. eof is true when the valid
// end-of-stream sentinel is reached at or before want.
func skipCachedFrames(ctx context.Context, br *bufio.Reader, want int64) (eof bool, err error) {
	var skipped int64
	for skipped < want {
		if skipped&255 == 0 {
			if err := ctx.Err(); err != nil {
				return false, err
			}
		}
		n, hitEOF, rerr := nextCachedHeader(br)
		if rerr != nil {
			return false, rerr
		}
		if hitEOF {
			if skipped == 0 {
				return false, errors.New("cache: empty song")
			}
			return true, nil
		}
		if _, rerr := br.Discard(2 + n); rerr != nil {
			return false, fmt.Errorf("cache: %w", unexpected(rerr))
		}
		skipped++
	}
	// Check whether want landed right on the EOF sentinel (0 remaining frames).
	_, hitEOF, rerr := nextCachedHeader(br)
	if rerr != nil {
		return false, rerr
	}
	return hitEOF, nil
}

// Drop removes key from the cache immediately.
func (c *Cache) Drop(key string) {
	id := cacheKey(key)
	c.mu.Lock()
	err := os.Remove(c.path(id))
	if err == nil || errors.Is(err, os.ErrNotExist) {
		c.forgetLocked(id)
	}
	c.mu.Unlock()
}

// dropIfNotExist drops id from the index only if its file is still missing
// when checked under c.mu, so a concurrent commit isn't forgotten.
func (c *Cache) dropIfNotExist(id cacheDigest) {
	c.mu.Lock()
	if _, err := os.Stat(c.path(id)); errors.Is(err, os.ErrNotExist) {
		c.forgetLocked(id)
	}
	c.mu.Unlock()
}

// dropIfSame removes id only if the file currently at id's path is the same
// inode as info, so a corrupt-file drop can't delete a newer replacement.
func (c *Cache) dropIfSame(id cacheDigest, info os.FileInfo) {
	c.mu.Lock()
	defer c.mu.Unlock()
	p := c.path(id)
	if info != nil {
		cur, err := os.Stat(p)
		if err != nil || !os.SameFile(info, cur) {
			return
		}
	}
	if err := os.Remove(p); err == nil || errors.Is(err, os.ErrNotExist) {
		c.forgetLocked(id)
	}
}

func (c *Cache) forgetLocked(id cacheDigest) {
	if e, ok := c.entries[id]; ok {
		c.total -= e.size
		delete(c.entries, id)
	}
}

func (c *Cache) reserveInFlight(id cacheDigest, minAdd, wantAdd int64) int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	cur, ok := c.inFlight[id]
	if !ok {
		return 0
	}
	avail := c.maxInFlight - c.inFlightBytes
	if avail < minAdd {
		return 0
	}
	grant := min(wantAdd, avail)
	c.inFlight[id] = cur + grant
	c.inFlightBytes += grant
	return grant
}

func (c *Cache) freeInFlightBytes(id cacheDigest) {
	c.mu.Lock()
	if n, ok := c.inFlight[id]; ok && n > 0 {
		c.inFlightBytes -= n
		c.inFlight[id] = 0
	}
	c.mu.Unlock()
}

func (c *Cache) shrinkInFlightBytes(id cacheDigest, actual int64) {
	c.mu.Lock()
	if n, ok := c.inFlight[id]; ok && n > actual {
		c.inFlightBytes -= n - actual
		c.inFlight[id] = actual
	}
	c.mu.Unlock()
}

func (c *Cache) releaseInFlightLocked(id cacheDigest) {
	if n, ok := c.inFlight[id]; ok {
		c.inFlightBytes -= n
		delete(c.inFlight, id)
	}
}

func (c *Cache) releaseInFlight(id cacheDigest) {
	c.mu.Lock()
	c.releaseInFlightLocked(id)
	c.mu.Unlock()
}

func (c *Cache) commit(id cacheDigest, tmpPath string, size int64) error {
	now := time.Now()
	_ = os.Chtimes(tmpPath, now, now)
	c.mu.Lock()
	dst := c.path(id)
	if err := os.Rename(tmpPath, dst); err != nil {
		c.releaseInFlightLocked(id)
		c.mu.Unlock()
		_ = os.Remove(tmpPath)
		c.logDiskErr("commit cache file", err)
		return err
	}
	c.releaseInFlightLocked(id)
	c.forgetLocked(id)
	c.seq++
	c.entries[id] = &cacheEntry{id: id, size: size, used: now, touched: now, seq: c.seq}
	c.total += size
	unlink := c.evictLocked(id, true)
	c.mu.Unlock()
	removeFiles(unlink)
	return nil
}

func removeFiles(paths []string) {
	for _, p := range paths {
		_ = os.Remove(p)
	}
}

// evictLocked drops least-recently-used entries until total <= target (leaving
// ~10% slack when evicting so subsequent commits don't re-sort every entry),
// keeping keepID (when hasKeep is true) even if the system clock jumped
// backwards. Victims are renamed to cache temp names under c.mu and returned
// for unlinking after unlocking so slow deletes don't stall cache lookups.
// c.mu must be held.
func (c *Cache) evictLocked(keepID cacheDigest, hasKeep bool) []string {
	if c.total <= c.maxBytes {
		return nil
	}
	target := c.maxBytes - c.maxBytes/10
	if hasKeep {
		if keep, ok := c.entries[keepID]; ok && target < keep.size {
			target = c.maxBytes
		}
	}
	victims := make([]*cacheEntry, 0, len(c.entries))
	for _, e := range c.entries {
		if !hasKeep || e.id != keepID {
			victims = append(victims, e)
		}
	}
	slices.SortFunc(victims, func(a, b *cacheEntry) int {
		if d := a.used.Compare(b.used); d != 0 {
			return d
		}
		return cmp.Compare(a.seq, b.seq)
	})
	var unlink []string
	for _, v := range victims {
		if c.total <= target || (c.total <= c.maxBytes && len(c.entries) <= 1) {
			break
		}
		c.seq++
		src := c.path(v.id)
		tmp := filepath.Join(c.dir, fmt.Sprintf("%s%se-%d", v.id.hex(), cacheTmp, c.seq))
		err := os.Rename(src, tmp)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			c.logDiskErr("evict cache file", err)
			continue
		}
		if err == nil {
			unlink = append(unlink, tmp)
		}
		c.forgetLocked(v.id)
	}
	return unlink
}

func (c *Cache) logDiskErr(msg string, err error) {
	if c == nil || c.Logger == nil {
		return
	}
	if !c.warned.Swap(true) {
		c.Logger.Warn("song cache: "+msg, slog.Any("err", err))
		return
	}
	c.Logger.Debug("song cache: "+msg, slog.Any("err", err))
}

// Recorder streams one song's Opus frames asynchronously to a temporary file
// in a Cache, sealing it after a clean encode and atomically renaming it into
// place only when Commit is called after natural playback completion.
type Recorder struct {
	cache       *Cache
	id          cacheDigest
	meta        []byte
	expectedLen time.Duration
	maxSize     int64

	ch       chan []byte
	closeCh  sync.Once
	started  atomic.Bool
	overflow atomic.Bool

	done chan struct{}

	mu         sync.Mutex
	sealed     bool
	finished   bool
	tmpPath    string
	written    int64
	commitDone chan struct{}
	commitErr  error
}

// Record reserves key for recording without touching disk; the temporary file
// is created lazily on the first frame written. It returns (nil, nil) when key
// is already cached or being recorded, when expectedLen exceeds
// MaxCachedDuration, or when meta wouldn't fit inside the per-song size limit.
func (c *Cache) Record(key string, meta []byte, expectedLen time.Duration) (*Recorder, error) {
	if len(meta) > maxCacheMeta {
		return nil, fmt.Errorf("cache: metadata of %d bytes is over the limit", len(meta))
	}
	if expectedLen > MaxCachedDuration {
		return nil, nil
	}
	headSize := int64(cacheHeaderSize + len(meta))
	if headSize+2 >= c.maxEntry {
		return nil, nil
	}
	id := cacheKey(key)
	c.mu.Lock()
	if _, exists := c.entries[id]; exists {
		c.mu.Unlock()
		return nil, nil
	}
	if _, busy := c.inFlight[id]; busy {
		c.mu.Unlock()
		return nil, nil
	}
	c.inFlight[id] = 0
	c.mu.Unlock()

	metaCopy := make([]byte, len(meta))
	copy(metaCopy, meta)
	return &Recorder{
		cache:       c,
		id:          id,
		meta:        metaCopy,
		expectedLen: expectedLen,
		maxSize:     c.maxEntry,
		ch:          make(chan []byte, recBufFrames),
		done:        make(chan struct{}),
	}, nil
}

func (r *Recorder) closeInput() {
	r.closeCh.Do(func() {
		close(r.ch)
	})
}

// Discard marks the recording to be dropped without closing r.ch, so it is
// safe to call concurrently with WriteFrame (e.g. if a mid-song link refresh
// switches to signed-in/private audio).
func (r *Recorder) Discard() {
	if r == nil {
		return
	}
	r.overflow.Store(true)
}

// WriteFrame enqueues one Opus frame without blocking playback. If disk I/O
// falls behind the buffer, recording aborts quietly so audio never stutters.
// Must be called from a single goroutine before Seal or Abort.
func (r *Recorder) WriteFrame(p []byte) {
	if r == nil || r.overflow.Load() {
		return
	}
	if !r.started.Load() {
		r.mu.Lock()
		if r.finished {
			r.mu.Unlock()
			return
		}
		if !r.started.Swap(true) {
			go r.writeLoop()
		}
		r.mu.Unlock()
	}
	select {
	case r.ch <- p:
	default:
		r.overflow.Store(true)
	}
}

func (r *Recorder) writeLoop() {
	defer close(r.done)

	var f *os.File
	var bw *bufio.Writer
	defer func() {
		if bw != nil {
			putBufioWriter(bw)
		}
	}()
	var written int64
	var reserved int64
	var lb [2]byte
	frames := 0
	aborted := false
	reserveChunk := min(int64(256<<10), r.maxSize)

	fail := func(msg string, err error) {
		if err != nil {
			r.cache.logDiskErr(msg, err)
		}
		aborted = true
		if bw != nil {
			putBufioWriter(bw)
			bw = nil
		}
		if f != nil {
			name := f.Name()
			_ = f.Close()
			_ = os.Remove(name)
			f = nil
		}
		if reserved > 0 {
			r.cache.freeInFlightBytes(r.id)
			reserved = 0
		}
	}

	reserve := func(target int64) bool {
		if target <= reserved {
			return true
		}
		minAdd := target - reserved
		wantAdd := min(max(minAdd, reserveChunk), r.maxSize-reserved)
		got := r.cache.reserveInFlight(r.id, minAdd, wantAdd)
		if got == 0 {
			return false
		}
		reserved += got
		return true
	}

	for p := range r.ch {
		if aborted || r.overflow.Load() {
			if !aborted {
				fail("", nil)
			}
			continue
		}
		if len(p) == 0 || len(p) > maxOpusFrame {
			fail("", nil)
			continue
		}
		// Reserve 2 bytes for the trailing uint16(0) EOF sentinel.
		need := int64(2 + len(p))
		head := int64(0)
		if f == nil {
			head = int64(cacheHeaderSize + len(r.meta))
		}
		target := written + head + need + 2
		if target > r.maxSize || !reserve(target) {
			fail("", nil)
			continue
		}
		if f == nil {
			var err error
			f, err = os.CreateTemp(r.cache.dir, r.id.hex()+cacheTmp+"*")
			if err != nil {
				fail("create temp cache file", err)
				continue
			}
			bw = getBufioWriter(f)
			var hdr [cacheHeaderSize]byte
			copy(hdr[:4], cacheMagic)
			binary.BigEndian.PutUint32(hdr[4:8], uint32(len(r.meta)))
			if _, err := bw.Write(hdr[:]); err != nil {
				fail("write cache header", err)
				continue
			}
			if _, err := bw.Write(r.meta); err != nil {
				fail("write cache metadata", err)
				continue
			}
			written = head
		}
		binary.BigEndian.PutUint16(lb[:], uint16(len(p)))
		if _, err := bw.Write(lb[:]); err != nil {
			fail("write cache frame", err)
			continue
		}
		if _, err := bw.Write(p); err != nil {
			fail("write cache frame", err)
			continue
		}
		written += need
		frames++
	}

	if aborted || r.overflow.Load() || f == nil || frames == 0 {
		fail("", nil)
		return
	}
	if r.expectedLen > 0 {
		encoded := time.Duration(frames) * frame
		tol := max(5*time.Second, r.expectedLen/20)
		if encoded+tol < r.expectedLen || encoded > r.expectedLen+tol {
			fail("", nil)
			return
		}
	}
	var eof [2]byte
	if _, err := bw.Write(eof[:]); err != nil {
		fail("write cache footer", err)
		return
	}
	written += 2
	if err := bw.Flush(); err != nil {
		fail("flush cache file", err)
		return
	}
	var sizeBuf [8]byte
	binary.BigEndian.PutUint64(sizeBuf[:], uint64(written))
	if _, err := f.WriteAt(sizeBuf[:], 8); err != nil {
		fail("write cache size", err)
		return
	}
	if err := f.Sync(); err != nil {
		fail("sync cache file", err)
		return
	}
	name := f.Name()
	if err := f.Close(); err != nil {
		_ = os.Remove(name)
		r.cache.freeInFlightBytes(r.id)
		r.cache.logDiskErr("close cache file", err)
		return
	}
	r.cache.shrinkInFlightBytes(r.id, written)
	r.mu.Lock()
	if r.finished {
		r.mu.Unlock()
		_ = os.Remove(name)
		r.cache.freeInFlightBytes(r.id)
		return
	}
	r.tmpPath = name
	r.written = written
	r.sealed = true
	r.mu.Unlock()
}

// Seal finishes writing and syncing the temporary file so a later Commit is a
// single atomic rename. Must be called by the WriteFrame producer after all
// frames are written. Returns false if recording was aborted or empty.
func (r *Recorder) Seal() bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	if r.finished {
		r.mu.Unlock()
		return false
	}
	if r.sealed {
		r.mu.Unlock()
		return true
	}
	if !r.started.Load() {
		r.finished = true
		r.mu.Unlock()
		r.cache.releaseInFlight(r.id)
		return false
	}
	r.mu.Unlock()

	r.closeInput()
	<-r.done

	r.mu.Lock()
	if r.finished {
		r.mu.Unlock()
		return false
	}
	if r.sealed {
		r.mu.Unlock()
		return true
	}
	r.finished = true
	r.mu.Unlock()
	r.cache.releaseInFlight(r.id)
	return false
}

// Commit publishes a sealed recording into the cache. If Seal hasn't been
// called yet, Commit seals it first (convenient for direct callers/tests).
// Repeated or concurrent calls wait for and return the same outcome.
func (r *Recorder) Commit() error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	if r.finished {
		done := r.commitDone
		r.mu.Unlock()
		if done != nil {
			<-done
			return r.commitErr
		}
		return nil
	}
	sealed := r.sealed
	r.mu.Unlock()

	if !sealed {
		if !r.Seal() {
			r.mu.Lock()
			done := r.commitDone
			r.mu.Unlock()
			if done != nil {
				<-done
				return r.commitErr
			}
			return nil
		}
	}

	r.mu.Lock()
	if r.finished {
		done := r.commitDone
		r.mu.Unlock()
		if done != nil {
			<-done
			return r.commitErr
		}
		return nil
	}
	r.finished = true
	done := make(chan struct{})
	r.commitDone = done
	tmpPath, written := r.tmpPath, r.written
	r.mu.Unlock()

	err := r.cache.commit(r.id, tmpPath, written)
	r.commitErr = err
	close(done)
	return err
}

// Abort discards the recording and removes any temporary file. May be called
// either by the producer before Seal or by any goroutine after Seal succeeded.
func (r *Recorder) Abort() {
	if r == nil {
		return
	}
	r.overflow.Store(true)
	r.mu.Lock()
	if r.finished {
		r.mu.Unlock()
		return
	}
	r.finished = true
	sealed := r.sealed
	started := r.started.Load()
	tmpPath := r.tmpPath
	r.mu.Unlock()

	if started {
		r.closeInput()
		<-r.done
	}
	if sealed {
		_ = os.Remove(tmpPath)
	}
	r.cache.releaseInFlight(r.id)
}

func parseCacheHeader(hdr []byte) (metaLen uint32, totalSize int64, err error) {
	if string(hdr[:4]) != cacheMagic {
		return 0, 0, errors.New("cache header: unknown format")
	}
	metaLen = binary.BigEndian.Uint32(hdr[4:8])
	if metaLen > maxCacheMeta {
		return 0, 0, fmt.Errorf("cache header: metadata of %d bytes is over the limit", metaLen)
	}
	totalSize = int64(binary.BigEndian.Uint64(hdr[8:16]))
	if totalSize < int64(cacheHeaderSize)+int64(metaLen)+2 || totalSize > maxCacheEntry {
		return 0, 0, fmt.Errorf("cache header: invalid file size %d", totalSize)
	}
	return metaLen, totalSize, nil
}

// readCacheMeta reads header and metadata in a single read syscall when the
// combined payload fits in 512 bytes (typical cachedSong JSON is ~200 bytes).
func readCacheMeta(r io.Reader) (meta []byte, totalSize int64, err error) {
	var stack [512]byte
	got := 0
	for got < cacheHeaderSize {
		n, rerr := r.Read(stack[got:])
		got += n
		if rerr != nil {
			if rerr == io.EOF && got > 0 {
				rerr = io.ErrUnexpectedEOF
			}
			return nil, 0, fmt.Errorf("cache header: %w", rerr)
		}
	}
	metaLen, totalSize, err := parseCacheHeader(stack[:cacheHeaderSize])
	if err != nil {
		return nil, 0, err
	}
	meta = make([]byte, metaLen)
	have := min(got-cacheHeaderSize, int(metaLen))
	copy(meta, stack[cacheHeaderSize:cacheHeaderSize+have])
	if have < int(metaLen) {
		if _, err := io.ReadFull(r, meta[have:]); err != nil {
			return nil, 0, fmt.Errorf("cache metadata: %w", err)
		}
	}
	return meta, totalSize, nil
}

// skipCacheHeader validates the header and discards the metadata bytes without
// allocating a metadata slice when OpenStream only needs the Opus frames.
func skipCacheHeader(br *bufio.Reader) (totalSize int64, err error) {
	var hdr [cacheHeaderSize]byte
	if _, err := io.ReadFull(br, hdr[:]); err != nil {
		return 0, fmt.Errorf("cache header: %w", err)
	}
	metaLen, totalSize, err := parseCacheHeader(hdr[:])
	if err != nil {
		return 0, err
	}
	if metaLen > 0 {
		if _, err := br.Discard(int(metaLen)); err != nil {
			return 0, fmt.Errorf("cache metadata: %w", err)
		}
	}
	return totalSize, nil
}
