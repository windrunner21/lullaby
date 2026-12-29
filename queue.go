package lullaby

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"runtime"
	"slices"
	"time"

	"github.com/disgoorg/snowflake/v2"

	"github.com/windrunner21/lullaby/internal/audio"
	"github.com/windrunner21/lullaby/internal/netguard"
	"github.com/windrunner21/lullaby/internal/redact"
	"github.com/windrunner21/lullaby/songs"
)

func (t *Track) setFound(query string, song songs.Song, cacheable bool) {
	if !cacheable {
		t.noCache = true
	}
	if t.noCache {
		song.Link = cleanPrivateLink(song.Link)
	}
	t.song = song
	t.resolved = true
	if song.Audio.Live {
		t.live = true
	}
	if t.noCache && isLink(query) && song.ID == "" {
		t.refreshLink = query
	}
}

func (e *Engine) onTrackMeta(guildID snowflake.ID, t *Track) func(audio.LiveMeta) {
	return func(m audio.LiveMeta) {
		if t == nil {
			return
		}
		meta := StreamMeta{
			Title:   m.Title,
			Station: m.Station,
			Genre:   m.Genre,
			Bitrate: m.Bitrate,
		}
		e.mu.Lock()
		if t.ending || t.streamMeta == meta {
			e.mu.Unlock()
			return
		}
		t.streamMeta = meta
		t.metaPending = true
		if p, ok := e.players[guildID]; ok && p.playing == t {
			e.scheduleMetaLocked(guildID, t)
		}
		e.mu.Unlock()
	}
}

// flushMetaLocked schedules delivery of any live metadata received before t
// became the playing track. e.mu must be held.
func (e *Engine) flushMetaLocked(guildID snowflake.ID, t *Track) {
	if t != nil && t.metaPending && t.streamMeta != t.metaSent {
		e.scheduleMetaLocked(guildID, t)
	}
}

// scheduleMetaLocked starts the single coalescing metadata notifier for t if
// Config.Events implements MetadataEvents and no notifier is already running.
// e.mu must be held.
func (e *Engine) scheduleMetaLocked(guildID snowflake.ID, t *Track) {
	me, ok := e.events.(MetadataEvents)
	if !ok || t.metaRunning || t.ending || e.lifeLocked().Err() != nil {
		return
	}
	t.metaRunning = true
	life := e.lifeLocked()
	interval := e.metaInterval
	if interval == 0 {
		interval = metaMinInterval
	}
	go e.runMetaNotifier(life, guildID, t, me, interval)
}

func (e *Engine) runMetaNotifier(life context.Context, guildID snowflake.ID, t *Track, me MetadataEvents, interval time.Duration) {
	for {
		e.mu.Lock()
		p, ok := e.players[guildID]
		if !ok || p.playing != t || t.ending || life.Err() != nil || !t.metaPending || t.streamMeta == t.metaSent {
			t.metaRunning = false
			e.mu.Unlock()
			return
		}
		m := t.streamMeta
		t.metaPending = false
		t.metaSent = m
		e.mu.Unlock()

		me.MetadataChanged(guildID, t, m)

		if interval > 0 {
			timer := time.NewTimer(interval)
			select {
			case <-timer.C:
			case <-life.Done():
				timer.Stop()
				e.mu.Lock()
				t.metaRunning = false
				e.mu.Unlock()
				return
			}
		}
	}
}

// cancelOnClose cancels an Audio.Open lifecycle context when the stream closes.
type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c *cancelOnClose) Close() error {
	c.cancel()
	return c.ReadCloser.Close()
}

func closeStreams(streams []*audio.Stream) {
	for _, s := range streams {
		s.Close()
	}
}

func (e *Engine) markNoCache(t *Track) {
	if t == nil {
		return
	}
	e.mu.Lock()
	t.noCache = true
	e.mu.Unlock()
}

// audioOwner ties reactive link refreshes to one stream instance so candidate
// streams never mutate t.song.Audio before winning installation, and a surviving
// stream keeps publishing refreshes even after a later Seek fails.
type audioOwner struct {
	stream *audio.Stream // set under e.mu once installed on t
	latest songs.Audio   // latest refreshed audio, guarded by e.mu
}

// trackRefreshedAudio returns an onRefresh callback bound to owner. Before
// owner.stream is installed it buffers the refresh in owner.latest; once
// installed it publishes straight to t.song.Audio while t.stream == owner.stream.
func (e *Engine) trackRefreshedAudio(t *Track, owner *audioOwner) func(songs.Audio) {
	return func(a songs.Audio) {
		if t == nil {
			return
		}
		e.mu.Lock()
		cp := ownedAudio(a)
		owner.latest = cp
		if !t.ending && owner.stream != nil && t.stream == owner.stream {
			t.song.Audio = ownedAudio(cp)
		}
		e.mu.Unlock()
	}
}

// start plays query in a voice channel, or puts it in the queue when a song is
// playing already: at the front with next, or in place of the playing track
// when t.replace is set. Concurrent cold starts on an idle server serialize
// through e.starting so only one spawns ffmpeg while the rest resolve metadata
// in parallel and enqueue behind it. It returns the song's place in the queue,
// or 0 when it plays now. It waits until ctx is done at most.
func (e *Engine) start(ctx context.Context, guildID, channelID snowflake.ID, query string, t *Track, next bool) (int, error) {
	if !t.direct {
		t.noCache = e.queryIsPrivate(query)
	}
	if t.autoplay {
		return e.startPick(ctx, guildID, query, t, next)
	}
	for {
		e.mu.Lock()
		var playing *player
		if p, ok := e.players[guildID]; ok && p.playing != nil {
			playing = p
		}
		var waitStart chan struct{}
		var claim chan struct{}
		if playing == nil {
			if existing, busy := e.starting[guildID]; busy {
				waitStart = existing
			} else {
				claim = make(chan struct{})
				if e.starting == nil {
					e.starting = make(map[snowflake.ID]chan struct{})
				}
				e.starting[guildID] = claim
			}
		}
		e.mu.Unlock()

		if playing != nil {
			if t.replace {
				e.mu.Lock()
				var gen uint64
				var target *Track
				if p, ok := e.players[guildID]; ok && p == playing && p.playing != nil {
					p.replaceGen++
					gen = p.replaceGen
					target = p.playing
				}
				e.mu.Unlock()
				if target == nil {
					continue
				}
				return e.replacePlaying(ctx, guildID, playing, target, gen, query, t)
			}
			if !t.resolved {
				song, cacheable, err := e.findFor(ctx, query)
				if err != nil {
					return 0, err
				}
				t.setFound(query, song, cacheable)
			}
			if place, err := e.enqueue(guildID, playing, t, next); place > 0 || err != nil {
				return place, err
			}
			// The music ran out while the song was being found; retry to claim start.
			continue
		}
		if waitStart != nil {
			if !t.resolved {
				song, cacheable, err := e.findFor(ctx, query)
				if err != nil {
					return 0, err
				}
				t.setFound(query, song, cacheable)
			}
			select {
			case <-waitStart:
				continue
			case <-ctx.Done():
				return 0, ctx.Err()
			}
		}

		defer func() {
			e.mu.Lock()
			if e.starting[guildID] == claim {
				delete(e.starting, guildID)
			}
			e.mu.Unlock()
			close(claim)
		}()
		return e.playNow(ctx, guildID, channelID, query, t, next)
	}
}

// replacePlaying opens t in the background while want's current track keeps
// playing, verifies that t produces its first Opus frame, and atomically swaps
// it in place of the playing track without leaving voice or losing the queue.
func (e *Engine) replacePlaying(ctx context.Context, guildID snowflake.ID, want *player, target *Track, gen uint64, query string, t *Track) (int, error) {
	life := e.life()
	var stream *audio.Stream
	var err error
	if t.resolved && t.live {
		if stream, err = audio.StartLive(life, e.ffmpeg); err != nil {
			return 0, err
		}
	} else if !e.willHitCache(t, query) {
		if stream, err = e.ffmpegFor(life); err != nil {
			return 0, err
		}
	}
	if !t.resolved {
		song, cacheable, err := e.findFor(ctx, query)
		if err != nil {
			if stream != nil {
				stream.Close()
			}
			return 0, err
		}
		t.setFound(query, song, cacheable)
	}
	owner := &audioOwner{}
	wait, cancel := context.WithCancel(ctx)
	defer cancel()
	stopLife := context.AfterFunc(life, cancel)
	defer stopLife()

	res, err := e.openStream(wait, life, openOpts{
		stream:      stream,
		song:        t.song,
		direct:      t.direct,
		noCache:     t.noCache,
		noRecord:    t.autoplay,
		refreshLink: t.refreshLink,
		onPrivate:   func() { e.markNoCache(t) },
		onRefresh:   e.trackRefreshedAudio(t, owner),
		onMeta:      e.onTrackMeta(guildID, t),
	})
	if err != nil {
		return 0, err
	}
	if err := res.stream.WaitReady(wait); err != nil {
		res.stream.Close()
		if errors.Is(err, io.EOF) {
			return 0, fmt.Errorf("%w: stream produced no audio", songs.ErrUnplayable)
		}
		return 0, err
	}
	if res.live {
		res.song.Audio.Live = true
	}
	cover := e.coverAhead(res.song)
	e.mu.Lock()
	if owner.latest.URL != "" {
		res.song.Audio = ownedAudio(owner.latest)
	}
	owner.stream = res.stream
	t.song, t.live, t.stream, t.cover = res.song, res.live, res.stream, cover
	e.mu.Unlock()
	return e.swapPlaying(ctx, guildID, want, target, gen, t, nil)
}

// swapPlaying atomically replaces want's currently playing track with t,
// closing the old stream and firing Ended(Replaced: true) once outside e.mu.
// Only the newest Replace (matching gen) and a non-cancelled ctx may win. If
// target finished and a queued track took over while t was opening, that queued
// track is pushed back to the front of p.queue rather than being lost.
func (e *Engine) swapPlaying(ctx context.Context, guildID snowflake.ID, want *player, target *Track, gen uint64, t *Track, started func()) (int, error) {
	for {
		e.mu.Lock()
		if e.lifeLocked().Err() != nil {
			e.mu.Unlock()
			t.stream.Close()
			return 0, ErrStopped
		}
		if err := ctx.Err(); err != nil {
			e.mu.Unlock()
			t.stream.Close()
			return 0, err
		}
		p, ok := e.players[guildID]
		if !ok || p != want || p.conn == nil || (gen != 0 && p.replaceGen != gen) {
			e.mu.Unlock()
			t.stream.Close()
			return 0, ErrStopped
		}
		old := p.playing
		if old == nil {
			p.playLocked(t, started)
			e.flushMetaLocked(guildID, t)
			needPrep := !t.live && len(p.queue) > 0
			e.mu.Unlock()
			if needPrep {
				go e.prepare(guildID)
			}
			return 0, nil
		}
		if old.stream != nil && p.frames.replace(old.stream, t.stream) {
			// If target finished naturally and moved() promoted a queued song
			// into p.playing while we were opening, push that song back to
			// queue[0] so Replace never destroys the queue.
			if target != nil && old != target && !old.ending {
				p.queue = slices.Insert(p.queue, 0, old)
				var displaced []*audio.Stream
				if t.live {
					if s := old.detachStreamLocked(); s != nil {
						displaced = append(displaced, s)
					}
					p.frames.queue(nil)
				} else {
					p.frames.queue(old.stream)
				}
				for _, q := range p.queue[1:] {
					if q.stopPrep != nil {
						q.stopPrep()
						q.stopPrep = nil
					}
					if q.stream != nil {
						displaced = append(displaced, q.stream)
						q.stream = nil
					}
				}
				p.playing, p.paused = t, false
				p.frames.pause(false)
				p.stopIdleLocked()
				e.flushMetaLocked(guildID, t)
				p.queueChangedLocked()
				e.mu.Unlock()
				closeStreams(displaced)
				go e.events.QueueChanged(guildID)
				return 0, nil
			}
			skipped := old.skipped
			old.ending = true
			old.seeking = false
			old.seekGen++
			stopSeek := old.stopSeek
			old.stopSeek = nil
			oldStream := old.detachStreamLocked()
			p.playing, p.paused = t, false
			p.frames.pause(false)
			p.stopIdleLocked()
			e.flushMetaLocked(guildID, t)
			needPrep := !t.live && len(p.queue) > 0
			e.mu.Unlock()
			if stopSeek != nil {
				stopSeek()
			}
			if oldStream != nil {
				oldStream.Close()
			}
			if needPrep {
				go e.prepare(guildID)
			}
			go e.events.Ended(guildID, old, End{SkippedBy: skipped, Replaced: true})
			return 0, nil
		}
		// frames.runOut already transitioned past old.stream and moved() is
		// waiting for e.mu right now; release e.mu so moved() can finish.
		e.mu.Unlock()
		if err := ctx.Err(); err != nil {
			t.stream.Close()
			return 0, err
		}
		runtime.Gosched()
		time.Sleep(time.Millisecond)
	}
}

// startPick is start for a song the app chose by itself: it plays in the
// player already in voice in the server, at once if nothing plays there and
// nothing waits, or in its queue. It never joins voice, so a song picked as
// the music stopped can't bring the bot back, and fails with ErrStopped when
// there's no player in voice. Once ctx is done it doesn't start or go in
// line either, so the app can call a pick off while it's being found.
func (e *Engine) startPick(ctx context.Context, guildID snowflake.ID, query string, t *Track, next bool) (int, error) {
	e.mu.Lock()
	p, ok := e.players[guildID]
	inVoice := ok && p.conn != nil
	e.mu.Unlock()
	if !inVoice {
		return 0, ErrStopped
	}
	if !t.resolved {
		song, cacheable, err := e.findFor(ctx, query)
		if err != nil {
			return 0, err
		}
		t.setFound(query, song, cacheable)
	}

	// Behind songs waiting, it gets ready when its turn comes near, as
	// any song does.
	e.mu.Lock()
	if behind := len(p.queue) > 0; behind || ctx.Err() != nil || e.players[guildID] != p {
		place, displaced, err := e.pickLocked(ctx, guildID, p, t, next)
		e.mu.Unlock()
		closeStreams(displaced)
		if place > 0 {
			go e.prepare(guildID)
		}
		return place, err
	}
	e.mu.Unlock()

	// Nothing waits, so it's next or plays now: its stream starts at once.
	life := e.life()
	owner := &audioOwner{}
	res, err := e.openStreamBounded(ctx, life, openOpts{
		song:        t.song, // sanitized by setFound; raw private link stays in t.refreshLink
		direct:      t.direct,
		noCache:     t.noCache,
		noRecord:    t.autoplay,
		refreshLink: t.refreshLink,
		onPrivate:   func() { e.markNoCache(t) },
		onRefresh:   e.trackRefreshedAudio(t, owner),
		onMeta:      e.onTrackMeta(guildID, t),
	})
	if err != nil {
		return 0, err
	}
	if res.live {
		res.song.Audio.Live = true
	}
	cover := e.coverAhead(res.song)
	e.mu.Lock()
	if owner.latest.URL != "" {
		res.song.Audio = ownedAudio(owner.latest)
	}
	owner.stream = res.stream
	t.song, t.live, t.stream, t.cover = res.song, res.live, res.stream, cover
	place, displaced, err := e.pickLocked(ctx, guildID, p, t, next)
	e.mu.Unlock()
	closeStreams(displaced)
	switch {
	case err != nil:
		res.stream.Close()
	case place > 0:
		go e.prepare(guildID)
	}
	return place, err
}

// pickLocked plays t, a pick, in want now if nothing plays and nothing waits
// and it has a stream, or puts it in the queue, behind the songs waiting. It
// fails with ErrStopped if want isn't the server's player in voice anymore,
// and with ctx's error once ctx is done, checked here so that calling a pick
// off can't race with it starting. e.mu must be held.
func (e *Engine) pickLocked(ctx context.Context, guildID snowflake.ID, want *player, t *Track, next bool) (int, []*audio.Stream, error) {
	if p, ok := e.players[guildID]; !ok || p != want || p.conn == nil {
		return 0, nil, ErrStopped
	}
	if err := ctx.Err(); err != nil {
		return 0, nil, err
	}
	if want.playing == nil && len(want.queue) == 0 && t.stream != nil {
		want.playLocked(t, nil)
		e.flushMetaLocked(guildID, t)
		return 0, nil, nil
	}
	return e.insert(want, t, next)
}

// findFor finds a song for someone who waits until ctx is done at most. The
// lookup goes on with the engine's lifetime even if they stop waiting, since
// others asking for the same song share it.
func (e *Engine) findFor(ctx context.Context, query string) (songs.Song, bool, error) {
	type found struct {
		song      songs.Song
		cacheable bool
		err       error
	}
	done := make(chan found, 1)
	go func() {
		song, cacheable, err := e.find(e.life(), query)
		done <- found{song, cacheable, err}
	}()
	select {
	case f := <-done:
		return f.song, f.cacheable, f.err
	case <-ctx.Done():
		return songs.Song{}, false, ctx.Err()
	}
}

// playNow joins the voice channel, finds the song and starts it all at once:
// ffmpeg starts while the song is looked up, which took 0.25 s on the Pi. If
// another song beat it to it, it goes in the queue instead. It waits until
// ctx is done at most; the song's ffmpeg and download, and the join, live as
// long as the engine.
func (e *Engine) playNow(ctx context.Context, guildID, channelID snowflake.ID, query string, t *Track, next bool) (int, error) {
	asked := time.Now()
	life := e.life()
	type joining struct {
		p     *player
		err   error
		after time.Duration
	}
	joined := make(chan joining, 1)
	go func() {
		p, err := e.join(life, guildID, channelID, IdleFor)
		joined <- joining{p, err, time.Since(asked)}
	}()

	var stream *audio.Stream
	var err error
	if t.resolved && t.live {
		if stream, err = audio.StartLive(life, e.ffmpeg); err != nil {
			return 0, err
		}
	} else if !e.willHitCache(t, query) {
		if stream, err = e.ffmpegFor(life); err != nil {
			return 0, err
		}
	}

	if !t.resolved {
		song, cacheable, err := e.findFor(ctx, query)
		if err != nil {
			if stream != nil {
				stream.Close()
			}
			return 0, err
		}
		t.setFound(query, song, cacheable)
	}
	found := time.Since(asked)
	owner := &audioOwner{}
	res, err := e.openStreamBounded(ctx, life, openOpts{
		stream:      stream,
		song:        t.song,
		direct:      t.direct,
		noCache:     t.noCache,
		noRecord:    t.autoplay,
		refreshLink: t.refreshLink,
		onPrivate:   func() { e.markNoCache(t) },
		onRefresh:   e.trackRefreshedAudio(t, owner),
		onMeta:      e.onTrackMeta(guildID, t),
	})
	if err != nil {
		return 0, err
	}
	if res.live {
		res.song.Audio.Live = true
	}
	cover := e.coverAhead(res.song)
	e.mu.Lock()
	if owner.latest.URL != "" {
		res.song.Audio = ownedAudio(owner.latest)
	}
	owner.stream = res.stream
	t.song, t.live, t.stream, t.cover = res.song, res.live, res.stream, cover
	title, since := t.song.Title, t.asked
	e.mu.Unlock()
	var j joining
	select {
	case j = <-joined:
	case <-ctx.Done():
		// Joining goes on, and the player leaves again if nothing plays.
		res.stream.Close()
		return 0, ctx.Err()
	}
	if j.err != nil {
		res.stream.Close()
		return 0, fmt.Errorf("%w: %w", ErrJoin, j.err)
	}

	started := func() {
		args := []any{slog.String("song", title), slog.Duration("found after", found),
			slog.Duration("joined after", j.after), slog.Duration("first frame after", time.Since(asked))}
		if !since.IsZero() {
			args = append(args, slog.Duration("since asked", time.Since(since).Round(time.Millisecond)))
		}
		e.logger().Info("song started", args...)
	}
	if t.replace {
		return e.beginReplace(ctx, guildID, j.p, t, started)
	}
	return e.begin(guildID, j.p, t, next, started)
}

// beginReplace starts t in want if nothing plays (after verifying the first
// frame for live tracks so dead streams fail fast instead of playing silence),
// or verifies its first frame and swaps it in place of whatever started while
// playNow was opening.
func (e *Engine) beginReplace(ctx context.Context, guildID snowflake.ID, want *player, t *Track, started func()) (int, error) {
	e.mu.Lock()
	p, ok := e.players[guildID]
	if !ok || p != want || p.conn == nil {
		e.mu.Unlock()
		t.stream.Close()
		return 0, ErrStopped
	}
	if p.playing == nil && !t.live {
		p.playLocked(t, started)
		e.flushMetaLocked(guildID, t)
		e.mu.Unlock()
		return 0, nil
	}
	p.replaceGen++
	gen := p.replaceGen
	target := p.playing
	stream := t.stream
	e.mu.Unlock()
	wait, cancel := context.WithCancel(ctx)
	defer cancel()
	stopLife := context.AfterFunc(e.life(), cancel)
	defer stopLife()
	if err := stream.WaitReady(wait); err != nil {
		stream.Close()
		if errors.Is(err, io.EOF) {
			return 0, fmt.Errorf("%w: stream produced no audio", songs.ErrUnplayable)
		}
		return 0, err
	}
	return e.swapPlaying(ctx, guildID, want, target, gen, t, started)
}

// begin plays t in want now if nothing is playing, or puts it in the queue if
// another song got there first. It returns its place in the queue, or 0 when
// it plays. If the music was stopped meanwhile, so the server's player isn't
// want anymore, the song doesn't play. started is called once its first frame
// goes out.
func (e *Engine) begin(guildID snowflake.ID, want *player, t *Track, next bool, started func()) (int, error) {
	e.mu.Lock()
	p, ok := e.players[guildID]
	if !ok || p != want || p.conn == nil {
		e.mu.Unlock()
		t.stream.Close()
		return 0, ErrStopped
	}
	if p.playing == nil {
		p.playLocked(t, started)
		e.flushMetaLocked(guildID, t)
		e.mu.Unlock()
		return 0, nil
	}
	place, displaced, err := e.insert(p, t, next)
	e.mu.Unlock()
	closeStreams(displaced)
	if err != nil {
		t.stream.Close()
		return 0, err
	}
	go e.prepare(guildID) // the song next in line, which can take a moment
	return place, nil
}

// enqueue puts t in want's queue, behind the song playing, at the front with
// next, and returns its place. It returns 0 when nothing is playing anymore,
// and ErrStopped when the music was stopped, so the server's player isn't
// want anymore.
func (e *Engine) enqueue(guildID snowflake.ID, want *player, t *Track, next bool) (int, error) {
	e.mu.Lock()
	p, ok := e.players[guildID]
	if !ok || p != want {
		e.mu.Unlock()
		return 0, ErrStopped
	}
	if p.playing == nil {
		e.mu.Unlock()
		return 0, nil
	}
	place, displaced, err := e.insert(p, t, next)
	e.mu.Unlock()
	closeStreams(displaced)
	if err == nil {
		go e.prepare(guildID) // the song next in line, which can take a moment
	}
	return place, err
}

// insert puts t in p's queue, at the front with next, and returns its place
// along with any displaced streams to close after unlocking e.mu. A song asked
// for goes ahead of the ones the app chose by itself. Only the song next in
// line keeps its stream started. e.mu must be held.
func (e *Engine) insert(p *player, t *Track, next bool) (int, []*audio.Stream, error) {
	if len(p.queue) >= MaxQueue {
		return 0, nil, ErrFull
	}
	i := len(p.queue)
	switch {
	case next:
		i = 0
	case !t.autoplay:
		if first := slices.IndexFunc(p.queue, (*Track).Autoplay); first >= 0 {
			i = first
		}
	}
	p.queue = slices.Insert(p.queue, i, t)
	place := i + 1
	// frames may have taken over with a song a moment before moved takes it
	// out of the queue: that one plays on. Told apart in the same step that
	// gives frames the new song next in line, so the one before can't take
	// over while its stream is being closed.
	playing := p.frames.requeue(ready(p.queue))
	var displaced []*audio.Stream
	for _, q := range p.queue[1:] {
		if q.stopPrep != nil {
			q.stopPrep()
			q.stopPrep = nil
		}
		if q.stream != nil && opus(q.stream) != playing {
			displaced = append(displaced, q.stream)
			q.stream = nil
		}
	}
	p.queueChangedLocked()
	return place, displaced, nil
}

// ready is the stream of the song next in line, for frames to take over with,
// or nil when there's none yet.
func ready(queue []*Track) opus {
	if len(queue) == 0 || queue[0].stream == nil {
		return nil
	}
	return queue[0].stream
}

// prepLocked marks t as getting ready and returns a context for its
// preparation, canceled if t is removed, displaced or the player stops.
// e.mu must be held.
func (e *Engine) prepLocked(t *Track) (ctx, life context.Context, cancel context.CancelFunc, song songs.Song) {
	life = e.lifeLocked()
	ctx, cancel = context.WithCancel(life)
	t.preparing = make(chan struct{})
	t.stopPrep = cancel
	return ctx, life, cancel, t.song
}

// prepare starts the song next in line, so it takes over the moment the one
// playing runs out. It skips preparing behind a live track (which has no end
// and would otherwise hold a second idle ffmpeg) and skips pre-connecting a
// queued live track (so it joins fresh at the live edge when its turn arrives).
func (e *Engine) prepare(guildID snowflake.ID) {
	e.mu.Lock()
	p, ok := e.players[guildID]
	if !ok || e.lifeLocked().Err() != nil || len(p.queue) == 0 ||
		(p.playing != nil && (p.playing.live || p.playing.song.Audio.Live)) ||
		p.queue[0].live || p.queue[0].song.Audio.Live ||
		p.queue[0].stream != nil || p.queue[0].preparing != nil {
		e.mu.Unlock()
		return
	}
	t := p.queue[0]
	ctx, life, cancel, song := e.prepLocked(t)
	e.mu.Unlock()
	e.getReady(ctx, life, cancel, guildID, p, t, song)
}

// getReady starts the stream of t, the song next in line in p, which its
// caller has marked as preparing, and has it take over once the song playing
// runs out, if it's still next in line by then.
func (e *Engine) getReady(ctx, life context.Context, cancel context.CancelFunc, guildID snowflake.ID, p *player, t *Track, song songs.Song) {
	defer cancel()
	e.mu.Lock()
	direct, noCache, refreshLink := t.direct, t.noCache, t.refreshLink
	e.mu.Unlock()
	if !direct && (noCache || !e.hasCached(lookupLink(song))) {
		var cacheable bool
		song, cacheable = e.fresh(ctx, life, song, refreshLink)
		if !cacheable {
			noCache = true
			song.Link = cleanPrivateLink(song.Link)
		}
	}
	var res openResult
	owner := &audioOwner{}
	err := ctx.Err()
	if err == nil {
		res, err = e.openStream(ctx, life, openOpts{
			song:        song,
			direct:      direct,
			noCache:     noCache,
			noRecord:    t.autoplay,
			refreshLink: refreshLink,
			ahead:       audio.PreparedAhead,
			onPrivate:   func() { e.markNoCache(t) },
			onRefresh:   e.trackRefreshedAudio(t, owner),
			onMeta:      e.onTrackMeta(guildID, t),
		})
	}
	if err == nil && res.live {
		res.song.Audio.Live = true
	}

	e.mu.Lock()
	close(t.preparing)
	t.preparing, t.stopPrep = nil, nil
	if noCache {
		t.noCache = true
	}
	current := e.players[guildID] == p && len(p.queue) > 0 && p.queue[0] == t && t.stream == nil
	var discard *audio.Stream
	var warnErr error
	switch {
	case err != nil && ctx.Err() != nil:
		// Preparation was canceled while t was displaced, then t returned to the front.
		if current && e.lifeLocked().Err() == nil {
			go e.prepare(guildID)
		}
	case err != nil:
		if current && e.lifeLocked().Err() == nil {
			warnErr = err
			// It would fail again when its turn came, so the one after it gets ready instead.
			p.queue = slices.Delete(p.queue, 0, 1)
			go e.prepare(guildID)
			go e.events.QueueChanged(guildID)
		}
	case current:
		if owner.latest.URL != "" {
			res.song.Audio = ownedAudio(owner.latest)
		}
		owner.stream = res.stream
		t.song, t.live, t.stream, t.cover = res.song, res.live, res.stream, e.coverAheadWith(life, res.song)
		p.frames.queue(res.stream)
	default:
		discard = res.stream // the queue changed meanwhile
	}
	e.mu.Unlock()
	if warnErr != nil {
		e.logger().Warn("next song won't start", slog.String("song", song.Title), redact.Attr(warnErr))
	}
	if discard != nil {
		discard.Close()
	}
}

// fresh looks a song up again if its link stops working before long, and
// keeps its title, artist and cover. It stops waiting when ctx ends, while
// letting a shared lookup finish with life.
func (e *Engine) fresh(ctx, life context.Context, song songs.Song, refreshLink string) (songs.Song, bool) {
	if song.Audio.Expires.IsZero() || time.Until(song.Audio.Expires) > freshFor {
		return song, true
	}
	link := refreshTarget(song, refreshLink)
	if e.finder == nil || link == "" {
		return song, true
	}
	if again, cacheable, err := e.finder.FindFresh(ctx, life, link, song.Audio.URL); err == nil {
		song.Audio = again.Audio
		return song, cacheable
	}
	return song, true
}

// openOpts configures openStream for initial Play, pre-buffering, and Seek.
type openOpts struct {
	stream      *audio.Stream
	song        songs.Song
	direct      bool // true for Request.Song; never calls Finder or SongCache
	noCache     bool
	noRecord    bool
	seeking     bool // true when called from finishSeek
	refreshLink string
	ahead       int
	at          time.Duration
	onPrivate   func()
	onRefresh   func(songs.Audio)
	onMeta      func(audio.LiveMeta)
}

// openResult is what openStream produces: the stream, any re-resolved song
// metadata, and whether the stream turned out to be live.
type openResult struct {
	stream *audio.Stream
	song   songs.Song
	live   bool
}

// seekJob carries the immutable snapshot for an asynchronous Seek open.
type seekJob struct {
	ctx         context.Context
	life        context.Context
	cancel      context.CancelFunc
	guildID     snowflake.ID
	p           *player
	t           *Track
	gen         uint64
	song        songs.Song
	direct      bool
	noCache     bool
	refreshLink string
	at          time.Duration
}

// finishSeek opens the replacement stream for Seek in the background while the
// old stream keeps playing, waits for its first frame, and atomically swaps it
// into t and p.frames if this seek is still current. If opening fails, playback
// continues uninterrupted on the existing stream.
func (e *Engine) finishSeek(job seekJob) {
	defer job.cancel()
	song, noCache := job.song, job.noCache
	if !job.direct && song.Audio.URL != "" {
		var cacheable bool
		song, cacheable = e.fresh(job.ctx, job.life, song, job.refreshLink)
		if !cacheable {
			noCache = true
			song.Link = cleanPrivateLink(song.Link)
		}
	}
	owner := &audioOwner{}
	res, err := e.openStream(job.ctx, job.life, openOpts{
		song:        song,
		direct:      job.direct,
		noCache:     noCache,
		noRecord:    true,
		seeking:     true,
		refreshLink: job.refreshLink,
		at:          job.at,
		onPrivate:   func() { e.markNoCache(job.t) },
		onRefresh:   e.trackRefreshedAudio(job.t, owner),
	})
	if err == nil {
		if werr := res.stream.WaitReady(job.ctx); werr != nil {
			res.stream.Close()
			res.stream = nil
			err = werr
		}
	}

	e.mu.Lock()
	if !e.seekCurrentLocked(job.guildID, job.p, job.t, job.gen) {
		e.mu.Unlock()
		if res.stream != nil {
			res.stream.Close()
		}
		return
	}
	job.t.stopSeek = nil
	job.t.seeking = false
	if res.live {
		job.t.live = true
	}
	if noCache {
		job.t.noCache = true
	}
	if err != nil {
		e.mu.Unlock()
		if !errors.Is(err, context.Canceled) && !e.over() {
			if errors.Is(err, io.EOF) || errors.Is(err, audio.ErrPastEnd) || errors.Is(err, ErrCantSeek) {
				e.logger().Debug("seek past end or unseekable, keeping current playback", redact.Attr(err))
			} else {
				e.logger().Warn("seek failed, keeping current playback", redact.Attr(err))
			}
		}
		return
	}
	oldStream := job.t.stream
	if oldStream == nil || !job.p.frames.replace(oldStream, res.stream) {
		e.mu.Unlock()
		res.stream.Close()
		return
	}
	if owner.latest.URL != "" {
		res.song.Audio = ownedAudio(owner.latest)
	}
	owner.stream = res.stream
	job.t.song = res.song
	job.t.stream = res.stream
	e.mu.Unlock()
	oldStream.Close()
}

// openSong starts turning a found song into frames.
func (e *Engine) openSong(ctx context.Context, song songs.Song) (*audio.Stream, error) {
	res, err := e.openStream(ctx, ctx, openOpts{song: song})
	return res.stream, err
}

// feed gives a started stream its song's audio.
func (e *Engine) feed(ctx context.Context, stream *audio.Stream, song songs.Song) (*audio.Stream, error) {
	res, err := e.openStream(ctx, ctx, openOpts{stream: stream, song: song})
	return res.stream, err
}

// openStreamBounded opens or feeds song while waiting until ctx (or life) ends
// at most; the resulting stream lives as long as life.
func (e *Engine) openStreamBounded(ctx, life context.Context, opts openOpts) (openResult, error) {
	wait, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(life, cancel)
	defer stop()
	return e.openStream(wait, life, opts)
}

// openStream turns song into an audio.Stream: straight from the disk cache if
// available, or through stream (starting ffmpeg lazily if nil) downloading in
// pieces or HLS segments. Playlists FetchHLS leaves alone, like live streams,
// get an ffmpeg that reads them itself. wait bounds playlist fetches and live
// fallback lookups; life bounds the running stream and download.
func (e *Engine) openStream(wait, life context.Context, opts openOpts) (openResult, error) {
	stream, song, noCache := opts.stream, opts.song, opts.noCache
	closeStream := func() {
		if stream != nil {
			stream.Close()
			stream = nil
		}
	}
	if err := wait.Err(); err != nil {
		closeStream()
		return openResult{}, err
	}
	if !opts.seeking && !opts.direct && !song.Audio.Live && song.Audio.Open == nil {
		if cached, cerr := e.openCachedAt(wait, life, song, noCache, opts.at); cerr == nil {
			closeStream()
			return openResult{stream: cached, song: song}, nil
		} else if errors.Is(cerr, audio.ErrPastEnd) {
			closeStream()
			return openResult{}, cerr
		}
	}
	if song.Audio.Open != nil {
		if opts.seeking && (song.Audio.Live || (opts.at > 0 && song.Length <= 0)) {
			closeStream()
			return openResult{song: song, live: song.Audio.Live}, ErrCantSeek
		}
		if opts.at > 0 {
			closeStream()
		}
		// Bind Open's context to life (not wait) so streaming readers like TTS
		// or HTTP bodies stay alive after Play/getReady returns; wait only
		// aborts while Open itself is still returning.
		openCtx, openCancel := context.WithCancel(life)
		stopWait := context.AfterFunc(wait, openCancel)
		rc, err := song.Audio.Open(openCtx)
		stopWait()
		if err != nil {
			openCancel()
			closeStream()
			return openResult{}, err
		}
		if rc == nil {
			openCancel()
			closeStream()
			return openResult{}, fmt.Errorf("%w: Audio.Open returned a nil reader", songs.ErrUnplayable)
		}
		rc = &cancelOnClose{ReadCloser: rc, cancel: openCancel}
		if stream == nil {
			if err := wait.Err(); err != nil {
				_ = rc.Close()
				return openResult{}, err
			}
			switch {
			case opts.at > 0:
				stream, err = audio.StartAt(life, e.ffmpeg, opts.at, opts.at)
			case song.Audio.Live:
				stream, err = audio.StartLive(life, e.ffmpeg)
			default:
				stream, err = e.ffmpegFor(life)
			}
			if err != nil {
				_ = rc.Close()
				return openResult{}, err
			}
		}
		stream.Feed(rc)
		return openResult{stream: stream, song: song, live: song.Audio.Live}, nil
	}
	if song.Audio.URL == "" && !opts.direct && e.finder != nil {
		var cacheable bool
		var err error
		if song, cacheable, err = e.reResolve(wait, life, song, opts.refreshLink); err != nil {
			closeStream()
			return openResult{}, err
		}
		if !cacheable {
			noCache = true
			if opts.onPrivate != nil {
				opts.onPrivate()
			}
		}
	}
	if opts.seeking && (song.Audio.Live || (opts.at > 0 && song.Length <= 0)) {
		closeStream()
		return openResult{song: song, live: song.Audio.Live}, ErrCantSeek
	}
	if opts.at > 0 {
		// Pre-started streams don't have -ss; start a fresh ffmpeg at opts.at.
		closeStream()
	}
	noRecord := opts.direct || noCache || opts.noRecord || opts.at > 0 || song.Audio.Live
	if song.Audio.Live {
		liveSrc := audio.Source{
			URL:      song.Audio.URL,
			Header:   song.Audio.Header,
			Playlist: song.Audio.Playlist,
			Live:     true,
			Ahead:    opts.ahead,
			OnMeta:   opts.onMeta,
		}
		var (
			rc  io.ReadCloser
			eff audio.Source
			err error
		)
		liveClient := e.liveHTTP
		if liveClient == nil {
			liveClient = e.http
		}
		if song.Audio.Playlist {
			rc, eff, err = audio.FetchLiveHLS(wait, life, e.http, liveSrc)
		} else {
			rc, eff, err = audio.FetchLive(wait, life, liveClient, liveSrc)
		}
		if err == nil {
			if err := wait.Err(); err != nil {
				_ = rc.Close()
				closeStream()
				return openResult{}, err
			}
			if stream == nil {
				stream, err = audio.StartLive(life, e.ffmpeg)
				if err != nil {
					_ = rc.Close()
					return openResult{}, err
				}
			}
			if eff.Playlist {
				song.Audio.Playlist = true
			}
			song.Audio.Live = true
			stream.Feed(rc)
			return openResult{stream: stream, song: song, live: true}, nil
		}
		closeStream()
		if !errors.Is(err, audio.ErrLive) && !errors.Is(err, audio.ErrNotSimple) {
			return openResult{}, err
		}
		// Only encrypted or byte-range live HLS playlists fall back to ffmpeg.
		// When guardLinks is enabled, refuse the ffmpeg fallback for direct
		// songs because ffmpeg fetches key and segment URLs without netguard.
		if e.guardLinks && opts.direct {
			return openResult{}, fmt.Errorf("%w: encrypted or byte-range live HLS is blocked when private link protection is enabled", songs.ErrUnplayable)
		}
		if e.guardLinks {
			if err := netguard.CheckLink(wait, eff.URL); err != nil {
				if wait.Err() != nil {
					return openResult{}, wait.Err()
				}
				return openResult{}, fmt.Errorf("%w: %w", songs.ErrUnplayable, err)
			}
		}
		if err := wait.Err(); err != nil {
			return openResult{}, err
		}
		eff.Live = true
		song.Audio.Playlist = true
		song.Audio.Live = true
		s, err := audio.OpenAt(life, e.ffmpeg, eff, 0)
		return openResult{stream: s, song: song, live: true}, err
	}
	if !song.Audio.Playlist {
		if stream == nil {
			if err := wait.Err(); err != nil {
				return openResult{}, err
			}
			var err error
			if opts.at > 0 {
				stream, err = audio.StartAt(life, e.ffmpeg, opts.at, opts.at)
			} else {
				stream, err = e.ffmpegFor(life)
			}
			if err != nil {
				return openResult{}, err
			}
		}
		rec := e.startRecord(song, noRecord)
		stream.Record(rec)
		stream.Feed(audio.Fetch(life, e.http, e.source(life, song, opts.direct, opts.refreshLink, opts.ahead, rec, opts.onPrivate, opts.onRefresh)))
		return openResult{stream: stream, song: song}, nil
	}
	// On at == 0, start ffmpeg before fetching the playlist so its ~95 ms
	// cold start on the Pi overlaps the HTTP fetch. On at > 0, probe first so
	// we know the intra-segment remainder and avoid spawning two ffmpegs on
	// encrypted VOD fallbacks.
	if stream == nil && opts.at == 0 {
		if err := wait.Err(); err != nil {
			return openResult{}, err
		}
		var err error
		if stream, err = e.ffmpegFor(life); err != nil {
			return openResult{}, err
		}
	}
	rec := e.startRecord(song, noRecord)
	pieces, effective, rem, err := audio.FetchHLSAt(wait, life, e.http, e.source(life, song, opts.direct, opts.refreshLink, opts.ahead, rec, opts.onPrivate, opts.onRefresh), opts.at)
	if err == nil {
		if err := wait.Err(); err != nil {
			pieces.Close()
			rec.Abort()
			closeStream()
			return openResult{}, err
		}
		if stream == nil {
			stream, err = audio.StartAt(life, e.ffmpeg, rem, opts.at)
			if err != nil {
				pieces.Close()
				rec.Abort()
				return openResult{}, err
			}
		}
		stream.Record(rec)
		stream.Feed(pieces)
		return openResult{stream: stream, song: song}, nil
	}
	rec.Abort()
	closeStream()
	if errors.Is(err, audio.ErrPastEnd) {
		return openResult{}, err
	}
	if errors.Is(err, audio.ErrTooBig) || errors.Is(err, netguard.ErrPrivate) {
		// Not left to ffmpeg, which would read it all, or go where it was
		// refused.
		return openResult{}, fmt.Errorf("%w: %w", songs.ErrUnplayable, err)
	}
	if wait.Err() != nil {
		return openResult{}, wait.Err()
	}
	isLive := errors.Is(err, audio.ErrLive)
	if isLive && opts.seeking {
		return openResult{song: song, live: true}, ErrCantSeek
	}
	if isLive {
		// Try the guarded in-process live HLS reader before falling back to ffmpeg.
		effective.Live = true
		if rc, hlsEff, herr := audio.FetchLiveHLS(wait, life, e.http, effective); herr == nil {
			if err := wait.Err(); err != nil {
				_ = rc.Close()
				return openResult{}, err
			}
			s, serr := audio.StartLive(life, e.ffmpeg)
			if serr != nil {
				_ = rc.Close()
				return openResult{}, serr
			}
			song.Audio.Live = true
			s.Feed(rc)
			return openResult{stream: s, song: song, live: true}, nil
		} else {
			effective = hlsEff
			if errors.Is(herr, audio.ErrTooBig) || errors.Is(herr, netguard.ErrPrivate) {
				return openResult{}, fmt.Errorf("%w: %w", songs.ErrUnplayable, herr)
			}
			if wait.Err() != nil {
				return openResult{}, wait.Err()
			}
		}
	}
	if !errors.Is(err, audio.ErrNotSimple) {
		e.logger().Debug("reading the playlist failed, ffmpeg will try", redact.Attr(err))
	}
	if e.guardLinks && opts.direct {
		return openResult{}, fmt.Errorf("%w: encrypted or unsupported HLS is blocked when private link protection is enabled", songs.ErrUnplayable)
	}
	if e.guardLinks {
		if err := netguard.CheckLink(wait, effective.URL); err != nil {
			if wait.Err() != nil {
				return openResult{}, wait.Err()
			}
			return openResult{}, fmt.Errorf("%w: %w", songs.ErrUnplayable, err)
		}
	}
	if err := wait.Err(); err != nil {
		return openResult{}, err
	}
	effective.Live = isLive
	if isLive {
		song.Audio.Live = true
	}
	s, err := audio.OpenAt(life, e.ffmpeg, effective, opts.at)
	return openResult{stream: s, song: song, live: isLive}, err
}

// reResolve fetches a live audio link when song came from the disk cache and
// was evicted before playback started, without evicting valid kept links.
func (e *Engine) reResolve(wait, life context.Context, song songs.Song, refreshLink string) (songs.Song, bool, error) {
	link := refreshTarget(song, refreshLink)
	if link == "" {
		return songs.Song{}, false, fmt.Errorf("%w: no audio link", songs.ErrUnplayable)
	}
	again, cacheable, err := e.finder.FindLive(wait, life, link)
	if err != nil {
		return songs.Song{}, false, err
	}
	song.Audio = again.Audio
	return song, cacheable, nil
}

// lookupLink is the link to ask for song's audio again: its YouTube watch link
// when it plays from YouTube (including songs matched from a catalog like
// Spotify), or its page link otherwise.
func lookupLink(song songs.Song) string {
	if song.ID != "" {
		return songs.WatchLink(song.ID)
	}
	return song.Link
}

func refreshTarget(song songs.Song, refreshLink string) string {
	if refreshLink != "" {
		return refreshLink
	}
	return lookupLink(song)
}

func (e *Engine) source(life context.Context, song songs.Song, direct bool, refreshLink string, aheadBytes int, rec *audio.Recorder, onPrivate func(), onRefresh func(songs.Audio)) audio.Source {
	src := audio.Source{
		URL:      song.Audio.URL,
		Header:   song.Audio.Header,
		Ready:    song.Audio.Ready,
		Playlist: song.Audio.Playlist,
		Live:     song.Audio.Live,
		Ahead:    aheadBytes,
	}
	if direct {
		return src
	}
	link := refreshTarget(song, refreshLink)
	if e.finder == nil || link == "" {
		return src
	}
	cur, title := song.Audio.URL, song.Title
	src.Refresh = func(ctx context.Context) (audio.Source, error) {
		again, cacheable, err := e.finder.FindFresh(ctx, life, link, cur)
		if err != nil {
			return audio.Source{}, err
		}
		if !cacheable {
			rec.Discard()
			if onPrivate != nil {
				onPrivate()
			}
		}
		if onRefresh != nil {
			onRefresh(again.Audio)
		}
		cur = again.Audio.URL
		e.logger().Debug("refreshed expired audio link", slog.String("song", title))
		return audio.Source{
			URL:      again.Audio.URL,
			Header:   again.Audio.Header,
			Ready:    again.Audio.Ready,
			Playlist: again.Audio.Playlist,
			Ahead:    aheadBytes,
		}, nil
	}
	return src
}

// moved follows a voice connection on to its next song, the moment frames
// switches to it, so the queue, pause and skips agree with what plays from
// then on. It runs in disgo's audio sender, so it only keeps the books; the
// rest waits for afterMove.
func (e *Engine) moved(guildID snowflake.ID, from, to opus) {
	e.mu.Lock()
	p, ok := e.players[guildID]
	if !ok || p.playing == nil || opus(p.playing.stream) != from {
		e.mu.Unlock()
		from.Close()
		return
	}
	old := p.playing
	stopSeek := old.stopSeek
	old.stopSeek = nil
	old.seeking = false
	old.ending = true
	old.seekGen++
	p.playing, p.paused = nil, false
	p.frames.pause(false)
	if to != nil {
		// Usually first in line, unless a song was just asked for next.
		for i, q := range p.queue {
			if opus(q.stream) == to {
				p.playing, p.queue = q, slices.Delete(p.queue, i, i+1)
				break
			}
		}
	}
	late := p.playing == nil && len(p.queue) > 0 // the next song wasn't ready in time
	if p.playing == nil && !late {
		p.resetIdleLocked(IdleFor)
	} else {
		p.stopIdleLocked()
	}
	now := p.playing
	if now != nil {
		e.flushMetaLocked(guildID, now)
	}
	e.mu.Unlock()
	if stopSeek != nil {
		stopSeek()
	}
	go e.afterMove(guildID, old, now, from, late)
}

// afterMove sees to what waits once a song has run out: the music after it
// first, then the old song's ffmpeg, and the app, which can take seconds to
// show it.
func (e *Engine) afterMove(guildID snowflake.ID, old, now *Track, from opus, late bool) {
	if e.over() {
		// The song ran out because the engine is stopping, which isn't news.
		from.Close()
		return
	}
	if late {
		go e.advance(guildID)
	} else {
		go e.prepare(guildID)
	}
	<-from.Done()
	err := from.Err()
	from.Close()
	e.mu.Lock()
	var skipped snowflake.ID
	if old != nil {
		if opus(old.stream) == from {
			old.detachStreamLocked()
		}
		skipped = old.skipped
	}
	e.mu.Unlock()
	if e.over() {
		return
	}
	if err != nil {
		e.logger().Warn("song stopped early", redact.Attr(err))
	}
	e.events.Ended(guildID, old, End{SkippedBy: skipped, Err: public(err)})
	if now != nil {
		e.events.Started(guildID, now)
	}
}

// advance plays the next song in line when it wasn't ready in time, and
// passes over songs that won't start. One advance works for a player at a
// time, so two can't start songs out of order: another one asked for
// meanwhile leaves a note for the one at work, which goes round again before
// it's done. The app is told about the songs it started once it's done, so
// a slow app doesn't hold up the next song.
func (e *Engine) advance(guildID snowflake.ID) {
	e.mu.Lock()
	p, ok := e.players[guildID]
	if !ok {
		e.mu.Unlock()
		return
	}
	if p.advancing {
		p.again = true
		e.mu.Unlock()
		return
	}
	p.advancing = true
	var started []*Track
	for {
		if t := e.advanceLocked(guildID, p); t != nil {
			started = append(started, t)
		}
		if !p.again || e.players[guildID] != p {
			break
		}
		p.again = false
	}
	p.advancing = false
	e.mu.Unlock()
	for _, t := range started {
		e.events.Started(guildID, t)
	}
}

// advanceLocked is the advance at work's: it plays the next song in line,
// once it's ready, and returns it; or nil when another song plays or none is
// left. A song not ready yet gets ready while it stays first in line, so no
// song behind it can get ready and take over first, and one that won't
// start is passed over by getReady. e.mu is held throughout, but for the
// waits, and a ready song is taken from the queue and started in one go, so
// no other song can start in between.
func (e *Engine) advanceLocked(guildID snowflake.ID, p *player) *Track {
	for {
		if e.players[guildID] != p || p.playing != nil || p.conn == nil || e.lifeLocked().Err() != nil {
			return nil
		}
		if len(p.queue) == 0 {
			p.resetIdleLocked(IdleFor)
			return nil
		}
		t := p.queue[0]
		if t.stream == nil {
			if t.preparing == nil {
				ctx, life, cancel, song := e.prepLocked(t)
				go e.getReady(ctx, life, cancel, guildID, p, t, song)
			}
			// Waited for, unless the queue changes meanwhile and another song
			// is next.
			if p.changed == nil {
				p.changed = make(chan struct{})
			}
			wait, changed := t.preparing, p.changed
			e.mu.Unlock()
			select {
			case <-wait:
			case <-changed:
			}
			e.mu.Lock()
			continue
		}
		p.queue = slices.Delete(p.queue, 0, 1)
		p.frames.queue(ready(p.queue)) // it plays now, rather than next
		p.playLocked(t, nil)
		e.flushMetaLocked(guildID, t)
		go e.prepare(guildID) // the one after it, before the app is told, which can take seconds
		return t
	}
}
