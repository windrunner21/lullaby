package audio

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func recordSong(t *testing.T, c *Cache, key string, meta []byte, frames [][]byte) {
	t.Helper()
	rec, err := c.Record(key, meta, 0)
	if err != nil {
		t.Fatal(err)
	}
	if rec == nil {
		t.Fatalf("Record(%q) returned nil", key)
	}
	for _, f := range frames {
		rec.WriteFrame(f)
	}
	if err := rec.Commit(); err != nil {
		t.Fatal(err)
	}
}

func drainStream(t *testing.T, s *Stream) ([][]byte, error) {
	t.Helper()
	var got [][]byte
	for {
		f, err := s.ProvideOpusFrame()
		if err == io.EOF {
			<-s.Done()
			s.Close()
			s.WaitCommit()
			return got, s.Err()
		}
		if err != nil {
			t.Fatal(err)
		}
		if f == nil {
			time.Sleep(time.Millisecond)
			continue
		}
		got = append(got, f)
	}
}

func oggFixture(t *testing.T, packets [][]byte) []byte {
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
	for _, p := range packets {
		page(p)
	}
	return data
}

func stdinWaitingEncoder(t *testing.T, packets [][]byte) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "encoder")
	if err := os.WriteFile(path+".ogg", oggFixture(t, packets), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\ncat > /dev/null && exec cat \"$0.ogg\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestCacheRoundTripReopenAndPreservesUnrelatedFiles(t *testing.T) {
	dir := t.TempDir()
	// A leftover cache temp file (64-hex digest) is swept on open, while
	// unrelated .tmp- and .lby files in the same folder must survive.
	staleTmp := filepath.Join(dir, cacheID("crashed")+cacheTmp+"1234")
	keepTmp := filepath.Join(dir, "user-backup.tmp-999")
	keepLby := filepath.Join(dir, "notes.lby")
	for _, f := range []string{staleTmp, keepTmp, keepLby} {
		if err := os.WriteFile(f, []byte("keep-or-sweep"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	c, err := OpenCache(dir, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(staleTmp); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale cache temp file wasn't removed: %v", err)
	}
	for _, f := range []string{keepTmp, keepLby} {
		if _, err := os.Stat(f); err != nil {
			t.Fatalf("unrelated file %s was deleted on OpenCache: %v", filepath.Base(f), err)
		}
	}
	if c.Len() != 0 {
		t.Fatalf("unrelated .lby file was counted in cache index: len=%d", c.Len())
	}

	meta := []byte(`{"title":"Snooze","artist":"SZA"}`)
	want := [][]byte{{0xf8, 0xff, 0xfe}, {1, 2, 3, 4, 5}, {9, 8, 7}}
	recordSong(t, c, "song-a", meta, want)

	if !c.Has("song-a") || c.Len() != 1 || c.Size() <= 0 {
		t.Fatalf("cache state: has=%v len=%d size=%d", c.Has("song-a"), c.Len(), c.Size())
	}
	gotMeta, _, ok := c.Meta("song-a")
	if !ok || !bytes.Equal(gotMeta, meta) {
		t.Fatalf("Meta = %q (%v), want %q", gotMeta, ok, meta)
	}

	// Reopen on the same folder (simulating a bot restart).
	c2, err := OpenCache(dir, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if !c2.Has("song-a") || c2.Len() != 1 {
		t.Fatalf("reopened cache missing song-a: has=%v len=%d", c2.Has("song-a"), c2.Len())
	}
	s, ok := c2.OpenStream(context.Background(), "song-a")
	if !ok {
		t.Fatal("OpenStream missed after reopen")
	}
	defer s.Close()
	got, serr := drainStream(t, s)
	if serr != nil {
		t.Fatalf("stream.Err() = %v", serr)
	}
	if len(got) != len(want) {
		t.Fatalf("got %d frames, want %d", len(got), len(want))
	}
	for i := range want {
		if !bytes.Equal(got[i], want[i]) {
			t.Errorf("frame %d = %x, want %x", i, got[i], want[i])
		}
	}
}

func TestCacheEvictsLRU(t *testing.T) {
	dir := t.TempDir()
	frame := bytes.Repeat([]byte{0x42}, 100)
	meta := []byte(`{"t":"x"}`)
	// One LBY2 entry = 16 header + 9 meta + 2 len + 100 frame + 2 eof = 129 bytes.
	// Cap at 300 bytes (90% slack target = 270) -> fits 2 (258 bytes), not 3 (387 bytes).
	c, err := OpenCache(dir, 300)
	if err != nil {
		t.Fatal(err)
	}
	recordSong(t, c, "a", meta, [][]byte{frame})
	recordSong(t, c, "b", meta, [][]byte{frame})
	if c.Len() != 2 {
		t.Fatalf("len = %d, want 2", c.Len())
	}

	// Play "a" so "b" becomes least recently used.
	s, ok := c.OpenStream(context.Background(), "a")
	if !ok {
		t.Fatal("missing a")
	}
	s.Close()
	<-s.Done()

	// Adding "c" must evict "b", keeping "a" and "c".
	recordSong(t, c, "c", meta, [][]byte{frame})
	if c.Has("b") {
		t.Error("expected b to be evicted as LRU")
	}
	if !c.Has("a") || !c.Has("c") {
		t.Errorf("expected a and c to remain: has(a)=%v has(c)=%v", c.Has("a"), c.Has("c"))
	}
	if c.Size() > 300 {
		t.Errorf("size = %d, exceeds 300", c.Size())
	}

	// Reopening with a smaller limit immediately trims down to 1 entry.
	c2, err := OpenCache(dir, 140)
	if err != nil {
		t.Fatal(err)
	}
	if c2.Len() != 1 || c2.Size() > 140 {
		t.Errorf("after shrinking limit: len=%d size=%d", c2.Len(), c2.Size())
	}
}

func TestCacheSkipsOversizedLongInFlightAndAborted(t *testing.T) {
	dir := t.TempDir()
	c, err := OpenCache(dir, 220)
	if err != nil {
		t.Fatal(err)
	}

	// Known duration exceeding MaxCachedDuration returns (nil, nil) without disk writes.
	if rec, err := c.Record("mix", []byte(`{}`), 2*time.Hour); err != nil || rec != nil {
		t.Fatalf("Record(2h) = %v, %v; want nil, nil", rec, err)
	}

	// Song exceeding the per-song cap is quietly discarded without leaving temp files.
	rec, err := c.Record("too-big", []byte(`{}`), 0)
	if err != nil {
		t.Fatal(err)
	}
	for range 5 {
		rec.WriteFrame(bytes.Repeat([]byte{1}, 60))
	}
	if err := rec.Commit(); err != nil {
		t.Fatal(err)
	}
	if c.Has("too-big") {
		t.Error("oversized song was cached")
	}

	// In-flight deduplication: a second concurrent Record for the same key returns nil.
	recA, err := c.Record("dup", []byte(`{}`), 0)
	if err != nil || recA == nil {
		t.Fatalf("first Record(dup) = %v, %v", recA, err)
	}
	if recB, err := c.Record("dup", []byte(`{}`), 0); err != nil || recB != nil {
		t.Fatalf("duplicate Record(dup) = %v, %v; want nil, nil", recB, err)
	}
	recA.Abort()

	// Empty 0-frame commit leaves no files and releases inFlight.
	rec3, err := c.Record("dup", []byte(`{}`), 0)
	if err != nil || rec3 == nil {
		t.Fatalf("Record(dup) after Abort = %v, %v", rec3, err)
	}
	if err := rec3.Commit(); err != nil {
		t.Fatal(err)
	}
	if c.Has("dup") {
		t.Error("empty song was cached")
	}

	// Encoded duration far shorter than expectedLen is rejected before committing.
	shortRec, err := c.Record("truncated-encode", []byte(`{}`), 3*time.Minute)
	if err != nil || shortRec == nil {
		t.Fatalf("Record(truncated-encode) = %v, %v", shortRec, err)
	}
	shortRec.WriteFrame([]byte{1, 2, 3})
	if err := shortRec.Commit(); err != nil {
		t.Fatal(err)
	}
	if c.Has("truncated-encode") {
		t.Error("short song far below expectedLen was cached")
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("leftover files in cache dir: %d", len(entries))
	}
}

func TestCacheDropsCorruptAndTruncatedFiles(t *testing.T) {
	dir := t.TempDir()
	c, err := OpenCache(dir, 1<<20)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Record a valid 2-frame song, then truncate it cleanly on a frame boundary
	// (removing the second frame + EOF sentinel). LBY2's stored totalSize must
	// detect the cut immediately on Meta/OpenStream before playback starts.
	recordSong(t, c, "cut-on-boundary", []byte(`{"t":"cut"}`), [][]byte{{1, 2, 3, 4}, {5, 6, 7, 8}})
	cutPath := c.path(cacheKey("cut-on-boundary"))
	raw, err := os.ReadFile(cutPath)
	if err != nil {
		t.Fatal(err)
	}
	// Trim last frame (2+4 bytes) and 2-byte EOF sentinel -> cut lands cleanly between frames.
	if err := os.WriteFile(cutPath, raw[:len(raw)-8], 0o600); err != nil {
		t.Fatal(err)
	}

	// 2. Bad header magic.
	badID := cacheID("bad-header")
	if err := os.WriteFile(filepath.Join(dir, badID+cacheExt), bytes.Repeat([]byte("X"), 32), 0o600); err != nil {
		t.Fatal(err)
	}

	// 3. Valid header and matching totalSize, but corrupt mid-stream frame size (> maxOpusFrame).
	midID := cacheID("bad-frame")
	var buf bytes.Buffer
	buf.WriteString(cacheMagic)
	binary.Write(&buf, binary.BigEndian, uint32(2))
	binary.Write(&buf, binary.BigEndian, int64(cacheHeaderSize+2+4))
	buf.WriteString("{}")
	binary.Write(&buf, binary.BigEndian, uint16(maxOpusFrame+1))
	buf.Write([]byte{0, 0})
	if err := os.WriteFile(filepath.Join(dir, midID+cacheExt), buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}

	c2, err := OpenCache(dir, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, ok := c2.Meta("bad-header"); ok || c2.Has("bad-header") {
		t.Error("corrupt header wasn't rejected and dropped")
	}
	if s, ok := c2.OpenStream(context.Background(), "cut-on-boundary"); ok || c2.Has("cut-on-boundary") {
		if s != nil {
			s.Close()
		}
		t.Error("file truncated on frame boundary wasn't caught and dropped before playback")
	}
	s, ok := c2.OpenStream(context.Background(), "bad-frame")
	if !ok {
		t.Fatal("expected bad-frame header to open before frame read fails")
	}
	defer s.Close()
	_, serr := drainStream(t, s)
	if serr == nil {
		t.Error("expected stream error on corrupt cached frame")
	}
	if c2.Has("bad-frame") {
		t.Error("corrupt cache entry wasn't dropped after read error")
	}
}

func TestStreamRecordCommitAndAbort(t *testing.T) {
	packets := [][]byte{{0xf8, 0xff, 0xfe}, {0xaa, 0xbb, 0xcc}, {0x11, 0x22}}
	enc := stdinWaitingEncoder(t, packets)

	t.Run("clean finish commits after natural playback", func(t *testing.T) {
		c, err := OpenCache(t.TempDir(), 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		s, err := Start(context.Background(), enc)
		if err != nil {
			t.Fatal(err)
		}
		rec, err := c.Record("clean", []byte(`{"title":"ok"}`), 0)
		if err != nil {
			t.Fatal(err)
		}
		s.Record(rec)
		s.Feed(io.NopCloser(bytes.NewReader([]byte("audio"))))
		got, serr := drainStream(t, s)
		if serr != nil {
			t.Fatalf("stream.Err() = %v", serr)
		}
		if len(got) != len(packets) {
			t.Fatalf("got %d frames, want %d", len(got), len(packets))
		}
		if !c.Has("clean") {
			t.Fatal("finished song wasn't committed to cache")
		}
		cs, ok := c.OpenStream(context.Background(), "clean")
		if !ok {
			t.Fatal("OpenStream missed committed song")
		}
		defer cs.Close()
		// Calling Record on a cached stream must abort immediately without leaking.
		extra, err := c.Record("extra", []byte(`{}`), 0)
		if err != nil {
			t.Fatal(err)
		}
		cs.Record(extra)
		if c.Has("extra") {
			t.Error("Record on a cached stream shouldn't cache anything")
		}
		replayed, rerr := drainStream(t, cs)
		if rerr != nil {
			t.Fatalf("cached stream.Err() = %v", rerr)
		}
		if len(replayed) != len(packets) {
			t.Fatalf("replayed %d frames, want %d", len(replayed), len(packets))
		}
		for i := range packets {
			if !bytes.Equal(replayed[i], packets[i]) {
				t.Errorf("frame %d = %x, want %x", i, replayed[i], packets[i])
			}
		}
	})

	t.Run("buffered short song closed before playing is not cached", func(t *testing.T) {
		dir := t.TempDir()
		c, err := OpenCache(dir, 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		s, err := Start(context.Background(), enc)
		if err != nil {
			t.Fatal(err)
		}
		rec, err := c.Record("removed-before-play", []byte(`{"title":"short"}`), 0)
		if err != nil {
			t.Fatal(err)
		}
		s.Record(rec)
		s.Feed(io.NopCloser(bytes.NewReader([]byte("audio"))))
		// Wait until ffmpeg finished encoding and background sealing completed,
		// then close without playing (simulating Remove on a queued track).
		s.WaitCommit()
		s.Close()
		if c.Has("removed-before-play") {
			t.Error("unplayed queued track was committed to cache")
		}
		for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(2 * time.Millisecond) {
			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) == 0 {
				break
			}
			if time.Now().After(deadline) {
				t.Errorf("temp file leaked after Close of sealed stream: %d entries", len(entries))
				break
			}
		}
	})

	t.Run("download error aborts", func(t *testing.T) {
		c, err := OpenCache(t.TempDir(), 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		s, err := Start(context.Background(), enc)
		if err != nil {
			t.Fatal(err)
		}
		rec, err := c.Record("broken", []byte(`{"title":"broken"}`), 0)
		if err != nil {
			t.Fatal(err)
		}
		s.Record(rec)
		s.Feed(errReader{err: errors.New("network dropped")})
		_, serr := drainStream(t, s)
		if serr == nil {
			t.Fatal("expected download error on stream")
		}
		if c.Has("broken") {
			t.Error("song with download error was cached")
		}
	})

	t.Run("close before finish aborts", func(t *testing.T) {
		blockEnc := filepath.Join(t.TempDir(), "block")
		if err := os.WriteFile(blockEnc, []byte("#!/bin/sh\nexec sleep 30\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		c, err := OpenCache(dir, 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		s, err := Start(context.Background(), blockEnc)
		if err != nil {
			t.Fatal(err)
		}
		rec, err := c.Record("skipped", []byte(`{"title":"skipped"}`), 0)
		if err != nil {
			t.Fatal(err)
		}
		s.Record(rec)
		s.Close()
		s.WaitCommit()
		if c.Has("skipped") {
			t.Error("skipped song was cached")
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Errorf("temp file leaked after Close: %d entries", len(entries))
		}
	})

	t.Run("real ffmpeg round trip", func(t *testing.T) {
		sys := systemFFmpeg(t)
		ffmpeg := ffmpegPath(t)
		aac := tone(t, sys, "-c:a", "aac", "-f", "adts")
		c, err := OpenCache(t.TempDir(), 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		s, err := Start(context.Background(), ffmpeg)
		if err != nil {
			t.Fatal(err)
		}
		rec, err := c.Record("sine", []byte(`{"title":"440Hz"}`), time.Second)
		if err != nil {
			t.Fatal(err)
		}
		s.Record(rec)
		s.Feed(io.NopCloser(bytes.NewReader(aac)))
		want, serr := drainStream(t, s)
		if serr != nil {
			t.Fatalf("ffmpeg stream.Err() = %v", serr)
		}
		if len(want) < 40 {
			t.Fatalf("expected ~50 Opus frames for 1s tone, got %d", len(want))
		}
		cs, ok := c.OpenStream(context.Background(), "sine")
		if !ok {
			t.Fatal("real ffmpeg song wasn't cached")
		}
		defer cs.Close()
		got, cerr := drainStream(t, cs)
		if cerr != nil {
			t.Fatalf("cached stream.Err() = %v", cerr)
		}
		if len(got) != len(want) {
			t.Fatalf("replayed %d frames, want %d", len(got), len(want))
		}
		for i := range want {
			if !bytes.Equal(got[i], want[i]) {
				t.Fatalf("frame %d differed between live ffmpeg and disk cache", i)
			}
		}
	})
}

type errReader struct{ err error }

func (r errReader) Read([]byte) (int, error) { return 0, r.err }
func (errReader) Close() error               { return nil }

func TestCacheConcurrentEvictionAndReaders(t *testing.T) {
	dir := t.TempDir()
	// Each entry is ~149 bytes; 500-byte limit forces frequent eviction across 12 keys.
	const limit = 500
	c, err := OpenCache(dir, limit)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for g := range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 25 {
				key := fmt.Sprintf("song-%d", (g*7+i)%12)
				rec, err := c.Record(key, []byte(`{"t":"s"}`), 0)
				if err != nil {
					t.Errorf("Record(%s): %v", key, err)
					return
				}
				if rec != nil {
					rec.WriteFrame(bytes.Repeat([]byte{byte(i + 1)}, 120))
					if err := rec.Commit(); err != nil {
						t.Errorf("Commit(%s): %v", key, err)
						return
					}
				}
				c.Has(key)
				c.Meta(key)
				if s, ok := c.OpenStream(context.Background(), key); ok {
					// Drain one frame while other workers concurrently evict.
					_, _ = s.ProvideOpusFrame()
					s.Close()
					<-s.Done()
				}
			}
		}()
	}
	wg.Wait()
	if c.Size() > limit {
		t.Errorf("cache exceeded limit: %d > %d", c.Size(), limit)
	}
	// Verify on-disk directory contents match the in-memory index exactly.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var diskCount int
	var diskBytes int64
	for _, de := range entries {
		if strings.Contains(de.Name(), cacheTmp) {
			t.Errorf("leftover temp file: %s", de.Name())
			continue
		}
		info, err := de.Info()
		if err != nil {
			t.Fatal(err)
		}
		diskCount++
		diskBytes += info.Size()
	}
	if diskCount != c.Len() || diskBytes != c.Size() {
		t.Errorf("disk (%d files, %d bytes) != index (%d files, %d bytes)", diskCount, diskBytes, c.Len(), c.Size())
	}
}

func FuzzCacheRead(f *testing.F) {
	// Seed with a valid LBY2 file and several malformed inputs.
	var valid bytes.Buffer
	valid.WriteString(cacheMagic)
	binary.Write(&valid, binary.BigEndian, uint32(2))
	binary.Write(&valid, binary.BigEndian, int64(cacheHeaderSize+2+5+2))
	valid.WriteString("{}")
	binary.Write(&valid, binary.BigEndian, uint16(3))
	valid.Write([]byte{1, 2, 3})
	binary.Write(&valid, binary.BigEndian, uint16(0))
	f.Add(valid.Bytes())
	f.Add([]byte("LBY2"))
	f.Add([]byte("NOPE1234567890123456"))

	f.Fuzz(func(t *testing.T, data []byte) {
		dir := t.TempDir()
		p := filepath.Join(dir, cacheID("fuzz")+cacheExt)
		if err := os.WriteFile(p, data, 0o600); err != nil {
			t.Fatal(err)
		}
		c, err := OpenCache(dir, 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		c.Meta("fuzz")
		if s, ok := c.OpenStream(context.Background(), "fuzz"); ok {
			for {
				_, err := s.ProvideOpusFrame()
				if err == io.EOF {
					break
				}
				time.Sleep(time.Millisecond)
			}
			<-s.Done()
			s.Close()
		}
	})
}

func TestRecorderIdempotentFinalize(t *testing.T) {
	dir := t.TempDir()
	c, err := OpenCache(dir, 1<<20)
	if err != nil {
		t.Fatal(err)
	}

	// WriteFrame -> Abort -> Seal -> Commit must not panic or commit.
	r1, err := c.Record("abort-then-seal", []byte(`{}`), 0)
	if err != nil || r1 == nil {
		t.Fatalf("Record = %v, %v", r1, err)
	}
	r1.WriteFrame([]byte{1, 2, 3})
	r1.Abort()
	if r1.Seal() {
		t.Error("Seal returned true after Abort")
	}
	if err := r1.Commit(); err != nil {
		t.Errorf("Commit after Abort: %v", err)
	}
	if c.Has("abort-then-seal") {
		t.Error("aborted recording was committed")
	}

	// WriteFrame -> Seal -> Seal -> Commit -> Commit must observe sealed state without panicking.
	r2, err := c.Record("double-seal", []byte(`{}`), 0)
	if err != nil || r2 == nil {
		t.Fatalf("Record = %v, %v", r2, err)
	}
	r2.WriteFrame([]byte{4, 5, 6})
	if !r2.Seal() || !r2.Seal() {
		t.Error("repeated Seal should keep returning true")
	}
	if err := r2.Commit(); err != nil {
		t.Fatalf("first Commit: %v", err)
	}
	if err := r2.Commit(); err != nil {
		t.Fatalf("second Commit: %v", err)
	}
	if !c.Has("double-seal") {
		t.Error("double-sealed recording wasn't committed")
	}

	// Repeated Commit after a failed rename returns the same error instead of nil.
	r3, err := c.Record("commit-err", []byte(`{}`), 0)
	if err != nil || r3 == nil {
		t.Fatalf("Record = %v, %v", r3, err)
	}
	r3.WriteFrame([]byte{7, 8, 9})
	if !r3.Seal() {
		t.Fatal("Seal failed")
	}
	if err := os.Remove(r3.tmpPath); err != nil {
		t.Fatal(err)
	}
	err1 := r3.Commit()
	err2 := r3.Commit()
	if err1 == nil || err2 == nil || err1.Error() != err2.Error() {
		t.Errorf("repeated Commit errors = (%v, %v), want same non-nil error", err1, err2)
	}

	c.mu.Lock()
	leftInFlight, leftBytes := len(c.inFlight), c.inFlightBytes
	c.mu.Unlock()
	if leftInFlight != 0 || leftBytes != 0 {
		t.Errorf("inFlight leaked: count=%d bytes=%d", leftInFlight, leftBytes)
	}
}

func TestCacheConcurrentInFlightBudget(t *testing.T) {
	dir := t.TempDir()
	// Each recording with 180-byte frame takes 16+2+2+180+2 = 202 bytes.
	// With maxBytes = 420, at most 2 concurrent recordings can fit in flight.
	c, err := OpenCache(dir, 420)
	if err != nil {
		t.Fatal(err)
	}
	var recs []*Recorder
	for i := range 4 {
		r, err := c.Record(fmt.Sprintf("k%d", i), []byte(`{}`), 0)
		if err != nil || r == nil {
			t.Fatalf("Record(k%d) = %v, %v", i, r, err)
		}
		recs = append(recs, r)
	}
	// Write one frame to each and seal them all before committing any,
	// forcing all temp files to coexist against inFlightBytes.
	sealed := 0
	for _, r := range recs {
		r.WriteFrame(bytes.Repeat([]byte{0x55}, 180))
		if r.Seal() {
			sealed++
		}
	}
	c.mu.Lock()
	peakInFlight := c.inFlightBytes
	c.mu.Unlock()
	if peakInFlight > 420 {
		t.Errorf("inFlightBytes = %d, exceeded maxBytes 420", peakInFlight)
	}
	if sealed > 2 {
		t.Errorf("%d concurrent recordings sealed, want at most 2 within 420-byte budget", sealed)
	}
	if sealed == 0 {
		t.Error("expected at least 1 recording to succeed within budget")
	}
	for _, r := range recs {
		r.Abort()
	}
	c.mu.Lock()
	leftInFlight, leftBytes := len(c.inFlight), c.inFlightBytes
	c.mu.Unlock()
	if leftInFlight != 0 || leftBytes != 0 {
		t.Errorf("inFlight leaked after Abort: count=%d bytes=%d", leftInFlight, leftBytes)
	}

	// Verify in-flight cap scaling for default (512 MiB -> 128 MiB), medium (100 MiB -> 32 MiB), and small (16 MiB -> 16 MiB).
	for _, tc := range []struct {
		maxBytes int64
		wantCap  int64
	}{
		{DefaultCacheSize, DefaultCacheSize / 4},
		{100 << 20, maxCacheEntry},
		{16 << 20, 16 << 20},
	} {
		cc, err := OpenCache(t.TempDir(), tc.maxBytes)
		if err != nil {
			t.Fatal(err)
		}
		if cc.maxInFlight != tc.wantCap {
			t.Errorf("OpenCache(%d).maxInFlight = %d, want %d", tc.maxBytes, cc.maxInFlight, tc.wantCap)
		}
	}
}

func TestCacheFrequentPlaysStillUpdateMtime(t *testing.T) {
	dir := t.TempDir()
	c, err := OpenCache(dir, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	recordSong(t, c, "popular", []byte(`{"t":"hit"}`), [][]byte{{1, 2, 3}})
	id := cacheKey("popular")
	p := c.path(id)

	// Simulate a song originally touched 2 hours ago that was played 10 minutes ago.
	old := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	if err := os.Chtimes(p, old, old); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	c.entries[id].touched = old
	c.entries[id].used = time.Now().Add(-10 * time.Minute)
	c.mu.Unlock()

	s, ok := c.OpenStream(context.Background(), "popular")
	if !ok {
		t.Fatal("OpenStream missed popular")
	}
	s.Close()
	<-s.Done()

	for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(2 * time.Millisecond) {
		info, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if time.Since(info.ModTime()) <= time.Minute {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("disk mtime wasn't refreshed despite last disk touch > 1h ago: %v", info.ModTime())
		}
	}
}

func TestStreamClosePreventsDrainedCommit(t *testing.T) {
	packets := [][]byte{{0xf8, 0xff, 0xfe}, {0xaa, 0xbb}, {0x11, 0x22}}
	enc := stdinWaitingEncoder(t, packets)
	dir := t.TempDir()
	c, err := OpenCache(dir, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	s, err := Start(context.Background(), enc)
	if err != nil {
		t.Fatal(err)
	}
	rec, err := c.Record("closed-race", []byte(`{"t":"skip"}`), 0)
	if err != nil {
		t.Fatal(err)
	}
	s.Record(rec)
	s.Feed(io.NopCloser(bytes.NewReader([]byte("audio"))))
	s.WaitCommit()

	// Simulate Close racing with a ProvideOpusFrame that passed the closed check
	// and later invokes onDrained after Close's drain goroutine empties s.frames.
	s.Close()
	s.onDrained()
	s.WaitCommit()

	if c.Has("closed-race") {
		t.Error("closed stream committed recording after onDrained")
	}
	for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(2 * time.Millisecond) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("leftover files after Close: %d", len(entries))
		}
	}
}

func TestCacheOpenStreamAt(t *testing.T) {
	dir := t.TempDir()
	c, err := OpenCache(dir, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	want := [][]byte{
		{0x01, 0x10},
		{0x02, 0x20},
		{0x03, 0x30},
		{0x04, 0x40},
		{0x05, 0x50},
	}
	recordSong(t, c, "seekable", []byte(`{"title":"Seek"}`), want)

	t.Run("zero starts at beginning", func(t *testing.T) {
		s, err := c.OpenStreamAt(context.Background(), context.Background(), "seekable", 0)
		if err != nil {
			t.Fatalf("OpenStreamAt(0) = %v", err)
		}
		if got := s.Played(); got != 0 {
			t.Errorf("initial Played = %v, want 0", got)
		}
		frames, serr := drainStream(t, s)
		if serr != nil {
			t.Fatalf("stream.Err() = %v", serr)
		}
		if len(frames) != len(want) {
			t.Fatalf("got %d frames, want %d", len(frames), len(want))
		}
		for i := range want {
			if !bytes.Equal(frames[i], want[i]) {
				t.Errorf("frame %d = %x, want %x", i, frames[i], want[i])
			}
		}
		if got := s.Played(); got != 5*frame {
			t.Errorf("final Played = %v, want %v", got, 5*frame)
		}
	})

	t.Run("mid-song skips exact frames and counts Played forward", func(t *testing.T) {
		s, err := c.OpenStreamAt(context.Background(), context.Background(), "seekable", 3*frame)
		if err != nil {
			t.Fatalf("OpenStreamAt(60ms) = %v", err)
		}
		if got := s.Played(); got != 3*frame {
			t.Errorf("initial Played = %v, want %v", got, 3*frame)
		}
		frames, serr := drainStream(t, s)
		if serr != nil {
			t.Fatalf("stream.Err() = %v", serr)
		}
		if len(frames) != 2 {
			t.Fatalf("got %d frames, want 2", len(frames))
		}
		if !bytes.Equal(frames[0], want[3]) || !bytes.Equal(frames[1], want[4]) {
			t.Errorf("frames = %x, want %x", frames, want[3:])
		}
		if got := s.Played(); got != 5*frame {
			t.Errorf("final Played = %v, want %v", got, 5*frame)
		}
	})

	t.Run("non-multiple truncates to 20ms boundary", func(t *testing.T) {
		s, err := c.OpenStreamAt(context.Background(), context.Background(), "seekable", 55*time.Millisecond)
		if err != nil {
			t.Fatalf("OpenStreamAt(55ms) = %v", err)
		}
		if got := s.Played(); got != 2*frame {
			t.Errorf("initial Played = %v, want %v", got, 2*frame)
		}
		frames, serr := drainStream(t, s)
		if serr != nil {
			t.Fatalf("stream.Err() = %v", serr)
		}
		if len(frames) != 3 || !bytes.Equal(frames[0], want[2]) {
			t.Errorf("got %d frames starting %x, want 3 starting %x", len(frames), frames, want[2])
		}
	})

	t.Run("exact end, past end, and huge offsets return ErrPastEnd without dropping cache", func(t *testing.T) {
		// Include an offset > (1<<31)*20ms (~497 days) to guard 32-bit builds.
		for _, at := range []time.Duration{5 * frame, 500 * time.Millisecond, 600 * 24 * time.Hour} {
			s, err := c.OpenStreamAt(context.Background(), context.Background(), "seekable", at)
			if !errors.Is(err, ErrPastEnd) || s != nil {
				if s != nil {
					s.Close()
				}
				t.Errorf("at %v: OpenStreamAt = %v, %v; want nil, ErrPastEnd", at, s, err)
			}
			if !c.Has("seekable") {
				t.Errorf("at %v: cache entry was dropped", at)
			}
		}
	})

	t.Run("canceled wait aborts scan without dropping cache", func(t *testing.T) {
		canceled, cancel := context.WithCancel(context.Background())
		cancel()
		s, err := c.OpenStreamAt(canceled, context.Background(), "seekable", 3*frame)
		if !errors.Is(err, context.Canceled) || s != nil {
			if s != nil {
				s.Close()
			}
			t.Errorf("canceled OpenStreamAt = %v, %v; want nil, context.Canceled", s, err)
		}
		if !c.Has("seekable") {
			t.Error("cache entry was dropped after canceled scan")
		}
	})

	t.Run("negative offset clamps to zero", func(t *testing.T) {
		s, err := c.OpenStreamAt(context.Background(), context.Background(), "seekable", -50*time.Millisecond)
		if err != nil {
			t.Fatalf("OpenStreamAt(-50ms) = %v", err)
		}
		frames, serr := drainStream(t, s)
		if serr != nil || len(frames) != len(want) {
			t.Errorf("got %d frames, err=%v; want %d, nil", len(frames), serr, len(want))
		}
	})

	t.Run("corrupt frame encountered while skipping drops entry", func(t *testing.T) {
		badID := cacheID("bad-skip")
		var buf bytes.Buffer
		buf.WriteString(cacheMagic)
		binary.Write(&buf, binary.BigEndian, uint32(2))
		binary.Write(&buf, binary.BigEndian, int64(cacheHeaderSize+2+4))
		buf.WriteString("{}")
		binary.Write(&buf, binary.BigEndian, uint16(maxOpusFrame+1))
		buf.Write([]byte{0, 0})
		if err := os.WriteFile(filepath.Join(dir, badID+cacheExt), buf.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		c2, err := OpenCache(dir, 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		if s, err := c2.OpenStreamAt(context.Background(), context.Background(), "bad-skip", 2*frame); !errors.Is(err, ErrNotCached) {
			if s != nil {
				s.Close()
			}
			t.Errorf("OpenStreamAt on corrupt file = %v, %v; want ErrNotCached", s, err)
		}
		if c2.Has("bad-skip") {
			t.Error("corrupt cache entry wasn't dropped after skip failure")
		}
	})
}

func BenchmarkCacheHas(b *testing.B) {
	c, err := OpenCache(b.TempDir(), DefaultCacheSize)
	if err != nil {
		b.Fatal(err)
	}
	r, err := c.Record("https://www.youtube.com/watch?v=dQw4w9WgXcQ", []byte(`{"id":"dQw4w9WgXcQ"}`), 0)
	if err != nil {
		b.Fatal(err)
	}
	r.WriteFrame([]byte{0xfc, 0xff, 0xfe})
	if err := r.Commit(); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		if !c.Has("https://www.youtube.com/watch?v=dQw4w9WgXcQ") {
			b.Fatal("Has missed")
		}
	}
}

func BenchmarkCacheMeta(b *testing.B) {
	c, err := OpenCache(b.TempDir(), DefaultCacheSize)
	if err != nil {
		b.Fatal(err)
	}
	r, err := c.Record("https://www.youtube.com/watch?v=dQw4w9WgXcQ", []byte(`{"id":"dQw4w9WgXcQ","link":"https://www.youtube.com/watch?v=dQw4w9WgXcQ","title":"Never Gonna Give You Up","artist":"Rick Astley","length":213000000000}`), 0)
	if err != nil {
		b.Fatal(err)
	}
	r.WriteFrame([]byte{0xfc, 0xff, 0xfe})
	if err := r.Commit(); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		meta, _, ok := c.Meta("https://www.youtube.com/watch?v=dQw4w9WgXcQ")
		if !ok || len(meta) == 0 {
			b.Fatal("Meta missed")
		}
	}
}

func BenchmarkCacheRead(b *testing.B) {
	dir := b.TempDir()
	meta := []byte(`{"id":"dQw4w9WgXcQ","title":"Bench"}`)
	frame := bytes.Repeat([]byte{0xfc}, 320)
	const nFrames = 12000
	totalSize := int64(cacheHeaderSize + len(meta) + nFrames*(2+len(frame)) + 2)
	var buf bytes.Buffer
	buf.Grow(int(totalSize))
	var hdr [cacheHeaderSize]byte
	copy(hdr[:4], cacheMagic)
	binary.BigEndian.PutUint32(hdr[4:8], uint32(len(meta)))
	binary.BigEndian.PutUint64(hdr[8:16], uint64(totalSize))
	buf.Write(hdr[:])
	buf.Write(meta)
	var lb [2]byte
	binary.BigEndian.PutUint16(lb[:], uint16(len(frame)))
	for range nFrames {
		buf.Write(lb[:])
		buf.Write(frame)
	}
	buf.Write([]byte{0, 0})
	if err := os.WriteFile(filepath.Join(dir, cacheID("bench-song")+cacheExt), buf.Bytes(), 0o600); err != nil {
		b.Fatal(err)
	}
	c, err := OpenCache(dir, DefaultCacheSize)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		s, ok := c.OpenStream(context.Background(), "bench-song")
		if !ok {
			b.Fatal("OpenStream missed")
		}
		for range s.frames {
		}
		<-s.Done()
		if err := s.Err(); err != nil {
			b.Fatal(err)
		}
		s.Close()
	}
}

func BenchmarkCacheOpenStreamAt(b *testing.B) {
	dir := b.TempDir()
	meta := []byte(`{"id":"dQw4w9WgXcQ","title":"Bench"}`)
	frameBytes := bytes.Repeat([]byte{0xfc}, 320)
	const nFrames = 12000 // 4 minutes
	totalSize := int64(cacheHeaderSize + len(meta) + nFrames*(2+len(frameBytes)) + 2)
	var buf bytes.Buffer
	buf.Grow(int(totalSize))
	var hdr [cacheHeaderSize]byte
	copy(hdr[:4], cacheMagic)
	binary.BigEndian.PutUint32(hdr[4:8], uint32(len(meta)))
	binary.BigEndian.PutUint64(hdr[8:16], uint64(totalSize))
	buf.Write(hdr[:])
	buf.Write(meta)
	var lb [2]byte
	binary.BigEndian.PutUint16(lb[:], uint16(len(frameBytes)))
	for range nFrames {
		buf.Write(lb[:])
		buf.Write(frameBytes)
	}
	buf.Write([]byte{0, 0})
	if err := os.WriteFile(filepath.Join(dir, cacheID("bench-seek")+cacheExt), buf.Bytes(), 0o600); err != nil {
		b.Fatal(err)
	}
	c, err := OpenCache(dir, DefaultCacheSize)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		s, err := c.OpenStreamAt(context.Background(), context.Background(), "bench-seek", 2*time.Minute)
		if err != nil {
			b.Fatalf("OpenStreamAt: %v", err)
		}
		s.Close()
		<-s.Done()
	}
}
