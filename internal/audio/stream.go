package audio

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// Frame is how much sound one Opus frame holds, the length Discord wants.
	Frame = 20 * time.Millisecond
	frame = Frame
	// buffered is how many frames wait ready for Discord: 10 seconds.
	buffered = 500
	// liveBuffered is how many frames a live stream buffers ahead: 0.5 seconds,
	// keeping radio near the live edge while absorbing jitter.
	liveBuffered = 25
)

// Stream is a song on its way to Discord as 20 ms Opus frames. It fits disgo's
// voice.OpusFrameProvider.
type Stream struct {
	cmd      *exec.Cmd
	stdin    io.WriteCloser
	cancel   context.CancelFunc
	frames   chan []byte
	ready    chan struct{} // closed once the first frame is buffered
	done     chan struct{}
	base     time.Duration // initial playback offset when started mid-song (Seek)
	played   atomic.Int64
	gotFrame atomic.Bool
	closed   atomic.Bool
	promoted atomic.Bool
	stderr   capped

	mu         sync.Mutex
	err        error
	fed        bool          // true once Feed has taken ownership of s.stdin
	closeAudio func()        // closes what Feed was given, once
	promote    func()        // raises read-ahead limit on first played frame
	rec        *Recorder     // records encoded frames to the disk cache, if set
	sealed     *Recorder     // sealed temp file waiting for natural playback drain
	recDone    chan struct{} // closed once background seal/abort/commit finishes
	commitDone chan struct{} // closed once an async cache commit finishes
	abortDone  chan struct{} // closed once an async Close abort finishes
	reading    bool          // true once read has taken or finished past rec
	drained    bool          // true once ProvideOpusFrame observed clean EOF
}

// Start starts ffmpeg, at the path ffmpeg, for a song whose audio comes later
// through Feed. ffmpeg takes about 95 ms just to start on the Pi, so start it
// while the song is being looked up. Close the stream when done with it, even
// if it was never fed.
func Start(ctx context.Context, ffmpeg string) (*Stream, error) {
	return StartAt(ctx, ffmpeg, 0, 0)
}

// StartAt is Start trimming trim from the fed audio with output-side -ss while
// Played counts forward from base (which differs from trim when an HLS playlist
// skipped earlier segments before feeding).
func StartAt(ctx context.Context, ffmpeg string, trim, base time.Duration) (*Stream, error) {
	if trim < 0 {
		trim = 0
	}
	if base < 0 {
		base = 0
	}
	var outArgs []string
	if trim > 0 {
		// Output-side -ss works on non-seekable pipe:0 inputs across all containers.
		outArgs = []string{"-ss", formatSeek(trim)}
	}
	return start(ctx, ffmpeg, startSpec{
		input:     []string{"-i", "pipe:0"},
		outArgs:   outArgs,
		pipeStdin: true,
		base:      base,
	})
}

// StartLive is Start tuned for live streams: smaller probe limits for fast
// first-frame startup and a small Opus queue (liveBuffered, 500 ms) so
// playback stays close to the live edge.
func StartLive(ctx context.Context, ffmpeg string) (*Stream, error) {
	return start(ctx, ffmpeg, startSpec{
		input:     []string{"-probesize", "32768", "-analyzeduration", "500000", "-i", "pipe:0"},
		pipeStdin: true,
		bufSize:   liveBuffered,
	})
}

// Open starts ffmpeg reading an HLS playlist at src itself, the way SoundCloud
// and live streams come: Fetch can't download those in pieces. It only follows
// web addresses, so a playlist can't point ffmpeg at files on the machine.
func Open(ctx context.Context, ffmpeg string, src Source) (*Stream, error) {
	return OpenAt(ctx, ffmpeg, src, 0)
}

// OpenAt is Open starting playback at offset at within src.
func OpenAt(ctx context.Context, ffmpeg string, src Source, at time.Duration) (*Stream, error) {
	if at < 0 || src.Live {
		at = 0
	}
	// 30 s I/O inactivity timeout so a stalled live/encrypted HLS stream can't
	// hold a voice connection indefinitely.
	input := []string{"-rw_timeout", "30000000", "-protocol_whitelist", "http,https,tls,tcp,crypto"}
	bufSize := 0
	if src.Live {
		bufSize = liveBuffered
		input = append(input,
			"-probesize", "32768",
			"-analyzeduration", "500000",
			"-reconnect", "1",
			"-reconnect_streamed", "1",
			"-reconnect_on_network_error", "1",
			"-reconnect_delay_max", "5",
		)
	}
	var headers strings.Builder
	for k, vs := range src.Header {
		if strings.ContainsAny(k, "\r\n") {
			continue
		}
		for _, v := range vs {
			if strings.ContainsAny(v, "\r\n") {
				continue
			}
			headers.WriteString(k + ": " + v + "\r\n")
		}
	}
	if headers.Len() > 0 {
		input = append(input, "-headers", headers.String())
	}
	if at > 0 {
		input = append(input, "-ss", formatSeek(at))
	}
	return start(ctx, ffmpeg, startSpec{
		input:   append(input, "-i", src.URL),
		base:    at,
		bufSize: bufSize,
	})
}

type startSpec struct {
	input     []string
	outArgs   []string
	pipeStdin bool
	base      time.Duration
	bufSize   int
}

func formatSeek(d time.Duration) string {
	return fmt.Sprintf("%.3f", d.Seconds())
}

// start runs ffmpeg with the given input and output options, ready to hand out
// frames. Opus that's already Opus is encoded again too: Discord wants 20 ms
// frames, and other sites' Opus can come in other lengths. It costs about 2% of
// one core on the Pi.
func start(ctx context.Context, ffmpeg string, spec startSpec) (*Stream, error) {
	codec := []string{"-c:a", "libopus", "-b:a", "128k", "-ar", "48000", "-ac", "2", "-frame_duration", "20"}
	args := append([]string{"-hide_banner", "-loglevel", "error"}, spec.input...)
	args = append(args, spec.outArgs...)
	args = append(append(args, "-map", "0:a:0"), codec...)
	// Small pages hand each frame out as soon as it's encoded.
	args = append(args, "-page_duration", "20000", "-f", "ogg", "pipe:1")

	bufSize := spec.bufSize
	if bufSize <= 0 {
		bufSize = buffered
	}
	ctx, cancel := context.WithCancel(ctx)
	s := &Stream{
		cancel: cancel,
		frames: make(chan []byte, bufSize),
		ready:  make(chan struct{}),
		done:   make(chan struct{}),
		base:   spec.base,
	}
	s.cmd = exec.CommandContext(ctx, ffmpeg, args...)
	s.cmd.Stderr = &s.stderr
	s.cmd.WaitDelay = 2 * time.Second
	if spec.pipeStdin {
		stdin, err := s.cmd.StdinPipe()
		if err != nil {
			cancel()
			return nil, err
		}
		s.stdin = stdin
	}
	stdout, err := s.cmd.StdoutPipe()
	if err != nil {
		if s.stdin != nil {
			_ = s.stdin.Close()
		}
		cancel()
		return nil, err
	}
	if err := s.cmd.Start(); err != nil {
		if s.stdin != nil {
			_ = s.stdin.Close()
		}
		cancel()
		return nil, fmt.Errorf("start ffmpeg: %w", err)
	}
	go s.read(ctx, stdout)
	return s, nil
}

// Record attaches rec so every Opus frame ffmpeg produces is written to the
// disk cache and committed if the song finishes cleanly. Call it before Feed;
// if the stream has already closed or started reading frames, rec is aborted.
func (s *Stream) Record(rec *Recorder) {
	if rec == nil {
		return
	}
	s.mu.Lock()
	if s.closed.Load() || s.reading || s.rec != nil {
		s.mu.Unlock()
		rec.Abort()
		return
	}
	s.rec = rec
	s.mu.Unlock()
}

// Feed gives ffmpeg the song's audio and closes audio once it's all in, or when
// the stream is closed. If the download fails, what came before it still plays.
func (s *Stream) Feed(audio io.ReadCloser) {
	if s.stdin == nil {
		audio.Close() // a stream from Open reads its audio itself
		return
	}
	closeAudio := sync.OnceFunc(func() { audio.Close() })
	var promote func()
	if a, ok := audio.(interface{ SetAhead(int) }); ok {
		promote = func() { a.SetAhead(ahead) }
	}
	s.mu.Lock()
	closed := s.closed.Load()
	var stdin io.WriteCloser
	if !closed {
		s.fed = true
		s.closeAudio = closeAudio
		s.promote = promote
		stdin = s.stdin
	}
	s.mu.Unlock()
	if closed {
		closeAudio()
		return
	}
	go func() {
		defer closeAudio()
		defer stdin.Close()
		if f, ok := audio.(*fetcher); ok {
			if _, rerr := f.feedTo(stdin); rerr != nil {
				s.fail(fmt.Errorf("download: %w", rerr))
			}
			return
		}
		buf := slabs.Get().(*[chunk]byte)
		defer slabs.Put(buf)
		for {
			n, err := audio.Read(buf[:])
			if n > 0 {
				if _, err := stdin.Write(buf[:n]); err != nil {
					return // ffmpeg stopped, and read says why
				}
			}
			if err == io.EOF {
				return
			}
			if err != nil {
				s.fail(fmt.Errorf("download: %w", err))
				return
			}
		}
	}()
}

// read takes ffmpeg's frames as fast as it makes them, up to buffered ahead.
func (s *Stream) read(ctx context.Context, stdout io.Reader) {
	defer close(s.done)

	ogg := newOggReader(stdout)
	defer ogg.close()
	var readErr error
	var rec *Recorder
	recTaken := false
	takeRec := func() {
		if recTaken {
			return
		}
		s.mu.Lock()
		s.reading = true
		rec, s.rec = s.rec, nil
		s.mu.Unlock()
		recTaken = true
	}
loop:
	for {
		p, err := ogg.next()
		if err != nil {
			if err != io.EOF {
				readErr = err
			}
			break
		}
		takeRec()
		if rec != nil {
			rec.WriteFrame(p)
		}
		select {
		case s.frames <- p:
			s.markReady()
		case <-ctx.Done():
			break loop
		}
	}
	takeRec()

	broken := readErr != nil && ctx.Err() == nil
	if broken {
		// Nothing reads ffmpeg's output anymore, so it could wait forever to
		// write the rest.
		s.cancel()
	}
	err := s.cmd.Wait()
	switch {
	case broken:
		s.fail(fmt.Errorf("ffmpeg's output: %w", readErr))
	case ctx.Err() != nil:
		// Closed on purpose.
	case err != nil:
		s.fail(fmt.Errorf("ffmpeg: %w: %s", err, strings.TrimSpace(s.stderr.String())))
	}
	cleanEncode := !broken && ctx.Err() == nil && err == nil && !s.closed.Load() && s.Err() == nil
	// Close frames and let Done() close before finalizing the cache so gapless
	// handover, Close()'s frame drain, and Events.Ended never wait on disk I/O.
	close(s.frames)

	if rec != nil {
		recDone := make(chan struct{})
		s.mu.Lock()
		s.recDone = recDone
		s.mu.Unlock()
		go func() {
			defer close(recDone)
			if cleanEncode && rec.Seal() {
				s.mu.Lock()
				switch {
				case s.drained:
					s.mu.Unlock()
					_ = rec.Commit()
				case s.closed.Load():
					s.mu.Unlock()
					rec.Abort()
				default:
					s.sealed = rec
					s.mu.Unlock()
				}
			} else {
				rec.Abort()
			}
		}()
	}
}

// readCached streams Opus frames straight from a cached file without ffmpeg.
// Every valid frame record (2 + maxOpusFrame = 16,386 B) fits inside our 64 KiB
// bufio.Reader, so Peek avoids per-frame ReadFull calls and packs frames in
// 32 KiB arenas.
func (s *Stream) readCached(ctx context.Context, f *os.File, br *bufio.Reader, initialFrames int64, onCorrupt func()) {
	defer close(s.done)
	defer close(s.frames)
	defer putBufioReader(br)
	defer f.Close()

	var arena frameArena
	frames := initialFrames
	for {
		if ctx.Err() != nil {
			return
		}
		n, eof, err := nextCachedHeader(br)
		if err != nil {
			if ctx.Err() == nil {
				onCorrupt()
				s.fail(err)
			}
			return
		}
		if eof {
			if frames == 0 && ctx.Err() == nil {
				onCorrupt()
				s.fail(errors.New("cache: empty song"))
			}
			return
		}
		raw, err := br.Peek(2 + n)
		if err != nil {
			if ctx.Err() == nil {
				onCorrupt()
				s.fail(fmt.Errorf("cache: %w", unexpected(err)))
			}
			return
		}
		frame := arena.alloc(n)
		copy(frame, raw[2:2+n])
		_, _ = br.Discard(2 + n)
		frames++
		select {
		case s.frames <- frame:
			s.markReady()
		case <-ctx.Done():
			return
		}
	}
}

func (s *Stream) markReady() {
	if !s.gotFrame.Swap(true) && s.ready != nil {
		close(s.ready)
	}
}

// WaitReady waits until s has buffered its first Opus frame (without consuming
// it), stopped, or ctx ended. It returns nil once ready with no recorded error,
// s.Err() if s failed, io.EOF if s ended cleanly with zero frames, or ctx.Err()
// if ctx ended first.
func (s *Stream) WaitReady(ctx context.Context) error {
	if err := s.Err(); err != nil {
		return err
	}
	if s.gotFrame.Load() {
		return nil
	}
	select {
	case <-s.ready:
		if err := s.Err(); err != nil {
			return err
		}
		return nil
	case <-s.done:
		if err := s.Err(); err != nil {
			return err
		}
		if s.gotFrame.Load() {
			return nil
		}
		return io.EOF
	case <-ctx.Done():
		return ctx.Err()
	}
}

// ProvideOpusFrame returns the next frame. When none is ready yet, it returns
// nothing right away, so Discord gets a moment of silence instead of a late
// frame. After the last frame, or once the stream is closed, it returns
// io.EOF, and Err says whether the song ended early.
func (s *Stream) ProvideOpusFrame() ([]byte, error) {
	if s.closed.Load() {
		return nil, io.EOF // what's buffered is dropped, so a skip is a skip
	}
	select {
	case f, ok := <-s.frames:
		if !ok {
			s.onDrained()
			return nil, io.EOF
		}
		if !s.promoted.Load() && !s.promoted.Swap(true) {
			s.mu.Lock()
			promote := s.promote
			s.promote = nil
			s.mu.Unlock()
			if promote != nil {
				promote()
			}
		}
		s.played.Add(1)
		return f, nil
	default:
		return nil, nil
	}
}

// onDrained marks playback as having reached clean EOF and publishes any
// already-sealed recording in the background without blocking the sender.
func (s *Stream) onDrained() {
	s.mu.Lock()
	if s.drained || s.closed.Load() {
		s.mu.Unlock()
		return
	}
	s.drained = true
	rec := s.sealed
	s.sealed = nil
	var done chan struct{}
	if rec != nil {
		done = make(chan struct{})
		s.commitDone = done
	}
	s.mu.Unlock()
	if rec != nil {
		go func() {
			defer close(done)
			_ = rec.Commit()
		}()
	}
}

// Played is how much of the song has gone to Discord, exact to the frame.
func (s *Stream) Played() time.Duration {
	return s.base + time.Duration(s.played.Load())*frame
}

// Done is closed once ffmpeg has stopped and every frame it made is waiting
// in the stream.
func (s *Stream) Done() <-chan struct{} {
	return s.done
}

// Err says why the song stopped early, once Done is closed. It's nil for a
// song that played to the end or was closed.
func (s *Stream) Err() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

// Close stops ffmpeg and the download without blocking on disk cache I/O.
// The frames still waiting are dropped once ffmpeg has stopped, so a stream
// kept around after its song doesn't keep them.
func (s *Stream) Close() {
	if s.closed.Swap(true) {
		return
	}
	s.mu.Lock()
	var rec *Recorder
	var abortDone chan struct{}
	if !s.drained && s.sealed != nil {
		rec, s.sealed = s.sealed, nil
		abortDone = make(chan struct{})
		s.abortDone = abortDone
	}
	var unfedStdin io.WriteCloser
	if s.stdin != nil && !s.fed {
		unfedStdin = s.stdin
	}
	closeAudio := s.closeAudio
	s.mu.Unlock()

	s.cancel()
	select {
	case <-s.done:
		for range s.frames {
		}
	default:
		go func() {
			<-s.done
			for range s.frames {
			}
		}()
	}
	if rec != nil {
		go func() {
			defer close(abortDone)
			rec.Abort()
		}()
	}
	if unfedStdin != nil {
		_ = unfedStdin.Close()
	}
	if closeAudio != nil {
		closeAudio()
	}
}

// WaitCommit waits for any background disk-cache finalization (seal, commit,
// or abort triggered after ffmpeg finished or on Close) to complete.
func (s *Stream) WaitCommit() {
	<-s.done
	s.mu.Lock()
	recDone := s.recDone
	s.mu.Unlock()
	if recDone != nil {
		<-recDone
	}
	s.mu.Lock()
	commitDone, abortDone := s.commitDone, s.abortDone
	s.mu.Unlock()
	if commitDone != nil {
		<-commitDone
	}
	if abortDone != nil {
		<-abortDone
	}
}

// fail keeps the first reason the song stopped early. Whatever breaks after
// Close is because of it.
func (s *Stream) fail(err error) {
	if s.closed.Load() {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err == nil {
		s.err = err
	}
}

// capped keeps the start of what ffmpeg says, where the cause of an error is,
// and drops the rest.
type capped struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (c *capped) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if room := 2048 - c.buf.Len(); room > 0 {
		c.buf.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}

func (c *capped) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}
