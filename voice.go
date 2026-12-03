package lullaby

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/disgoorg/disgo/voice"
	"github.com/disgoorg/snowflake/v2"

	"github.com/windrunner21/lullaby/internal/audio"
)

// senderClosedWait is how long senderClosed waits before deciding disgo's
// audio sender died on a still-open connection rather than during a close.
const senderClosedWait = 100 * time.Millisecond

// Stop stops the music in a server and leaves voice, in the background. It
// returns the song that was playing, if any, and whether the player was in
// voice there, or on its way.
func (e *Engine) Stop(guildID snowflake.ID) (*Track, bool) {
	p := e.take(guildID, func(*player) bool { return true })
	if p == nil {
		return nil, false
	}
	return p.playing, true
}

// StopSong is Stop, but only while t is playing, so an old song's buttons
// can't stop a newer one. It reports whether it stopped.
func (e *Engine) StopSong(guildID snowflake.ID, t *Track) bool {
	return e.take(guildID, func(p *player) bool { return p.playing != nil && p.playing == t }) != nil
}

// Disconnected stops the music in a server after someone took the player out
// of voice. It returns the song that was playing, if any, and whether it
// stopped: a player still joining is left to finish.
func (e *Engine) Disconnected(guildID snowflake.ID) (*Track, bool) {
	p := e.take(guildID, func(p *player) bool { return p.conn != nil })
	if p == nil {
		return nil, false
	}
	return p.playing, true
}

// Moved follows the player to the voice channel someone moved it to.
func (e *Engine) Moved(guildID, channelID snowflake.ID) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if p, ok := e.players[guildID]; ok {
		p.channelID = channelID
	}
}

// stopAll stops the music in every server and leaves voice, once the
// engine's lifetime is over.
func (e *Engine) stopAll() {
	e.mu.Lock()
	guilds := slices.Collect(maps.Keys(e.players))
	spare, timer := e.spare, e.spareTimer
	e.spare, e.spareTimer = nil, nil
	e.mu.Unlock()
	if timer != nil {
		timer.Stop()
	}
	if spare != nil {
		spare.Close()
	}
	for _, guildID := range guilds {
		e.take(guildID, func(*player) bool { return true })
	}
}

// leaveIfIdle leaves when nothing has played, or the song has been paused,
// for a while. It checks idleUntil so a stale AfterFunc callback that raced
// with Reset(MaxPause) or Stop can't disconnect an active or freshly sought player.
func (e *Engine) leaveIfIdle(guildID snowflake.ID, p *player) {
	if e.over() {
		return // stopAll sees to it, without telling anyone
	}
	if left := e.take(guildID, func(q *player) bool {
		return q == p && (q.playing == nil || q.paused) && !q.idleUntil.IsZero() && !time.Now().Before(q.idleUntil)
	}); left != nil {
		e.events.Left(guildID, left.playing)
	}
}

// take forgets a server's player if want says so, stops its music, leaves
// voice in the background and returns it, or returns nil.
func (e *Engine) take(guildID snowflake.ID, want func(*player) bool) *player {
	e.mu.Lock()
	p, ok := e.players[guildID]
	if !ok || !want(p) {
		e.mu.Unlock()
		return nil
	}
	delete(e.players, guildID)
	p.stopIdleLocked()
	var stopPreps []context.CancelFunc
	var streams []*audio.Stream
	stopTrack := func(t *Track) {
		if t == nil {
			return
		}
		t.ending = true
		t.seeking = false
		if t.stopPrep != nil {
			stopPreps = append(stopPreps, t.stopPrep)
			t.stopPrep = nil
		}
		if t.stopSeek != nil {
			stopPreps = append(stopPreps, t.stopSeek)
			t.stopSeek = nil
			t.seekGen++
		}
		if s := t.detachStreamLocked(); s != nil {
			streams = append(streams, s)
		}
	}
	stopTrack(p.playing)
	for _, t := range p.queue {
		stopTrack(t)
	}
	p.queueChangedLocked()
	var gone func()
	if p.conn != nil { // still joining otherwise: join hangs up itself once it sees the music was stopped
		gone = e.leavingLocked(guildID)
	}
	e.mu.Unlock()
	for _, stop := range stopPreps {
		stop()
	}
	closeStreams(streams)
	if gone != nil {
		go func() {
			e.hangUp(guildID, p.conn)
			gone()
		}()
	}
	return p
}

// leavingLocked marks a server's voice connection as on its way out, and
// returns what to call once it's gone. Joining the server waits until then:
// disgo's voice manager knows connections by server, so joining sooner would
// get the old connection back, just before it closes. e.mu must be held.
func (e *Engine) leavingLocked(guildID snowflake.ID) func() {
	gone := make(chan struct{})
	e.leaving[guildID] = gone
	return func() {
		e.mu.Lock()
		if e.leaving[guildID] == gone {
			delete(e.leaving, guildID)
		}
		e.mu.Unlock()
		close(gone)
	}
}

// join connects to a voice channel, unless the player is there already or on
// its way, and returns the server's player. If nothing plays, it leaves again
// after idle.
func (e *Engine) join(ctx context.Context, guildID, channelID snowflake.ID, idle time.Duration) (*player, error) {
	e.mu.Lock()
	if err := e.lifeLocked().Err(); err != nil {
		// The engine is stopping, and stopAll may have looked already.
		e.mu.Unlock()
		return nil, fmt.Errorf("%w: the engine's lifetime is over", ErrStopped)
	}
	p, ok := e.players[guildID]
	if !ok {
		p = &player{channelID: channelID, joined: make(chan struct{})}
		e.players[guildID] = p
	}
	if ok {
		e.mu.Unlock()
		<-p.joined
		return p, p.joinErr
	}
	turn := e.acquireTurnLocked(guildID)
	old := e.leaving[guildID]
	e.mu.Unlock()

	if old != nil {
		<-old // at most leaveTimeout
	}
	turn.mu.Lock()
	defer func() {
		turn.mu.Unlock()
		e.releaseTurn(guildID, turn)
	}()
	e.mu.Lock()
	if e.players[guildID] != p {
		// Stopped while the old connection went: there's nothing to join for,
		// and disgo would hand this join a newer player's connection.
		p.joinErr = ErrStopped
		close(p.joined)
		e.mu.Unlock()
		return p, ErrStopped
	}
	e.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, joinTimeout)
	conn := e.conns.CreateConn(guildID)
	// Deafened: the player only plays, and never listens to anyone.
	err := conn.Open(ctx, channelID, false, true)
	cancel()

	e.mu.Lock()
	current := e.players[guildID] == p
	switch {
	case err != nil && current:
		delete(e.players, guildID)
	case err == nil && current:
		p.conn = conn
		p.frames = &frames{
			hold:   func() bool { return e.dave.hold(guildID) },
			moved:  func(from, to opus) { e.moved(guildID, from, to) },
			closed: func() { go e.senderClosed(guildID, p) },
		}
		conn.SetOpusFrameProvider(p.frames)
		p.idleUntil = time.Now().Add(idle)
		p.idle = time.AfterFunc(idle, func() { e.leaveIfIdle(guildID, p) })
	}
	p.joinErr = err
	close(p.joined)
	e.mu.Unlock()

	// Leave again if it didn't work, or the music was stopped while joining,
	// before letting go of the turn: a join after this one would get this
	// connection back from disgo.
	if err != nil || !current {
		e.closeConn(guildID, conn)
	}
	return p, err
}

// senderClosed leaves voice when disgo's audio sender stops while the
// connection stays open. In disgo v0.20.0, reopening a closed voice gateway
// closes UDP without restarting the sender, which closes its frame provider
// and would otherwise leave the player wedged in silence.
func (e *Engine) senderClosed(guildID snowflake.ID, p *player) {
	life := e.life()
	if life.Err() != nil {
		return
	}
	timer := time.NewTimer(cmp.Or(e.senderWait, senderClosedWait))
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-life.Done():
		return
	}
	if p.conn.ChannelID() == nil || (e.conns != nil && e.conns.GetConn(guildID) != p.conn) {
		return // disconnected, or conn is already closing: Disconnected handles it
	}
	if left := e.take(guildID, func(q *player) bool { return q == p }); left != nil {
		e.logger().Warn("voice sender stopped unexpectedly, leaving voice", slog.String("guild", guildID.String()))
		e.events.Left(guildID, left.playing)
	}
}

// hangUp leaves voice and closes the connection's encryption session.
func (e *Engine) hangUp(guildID snowflake.ID, conn voice.Conn) {
	e.mu.Lock()
	turn := e.acquireTurnLocked(guildID)
	e.mu.Unlock()
	turn.mu.Lock()
	defer func() {
		turn.mu.Unlock()
		e.releaseTurn(guildID, turn)
	}()
	e.closeConn(guildID, conn)
}

// closeConn is hangUp for whoever holds the server's turn lock already.
func (e *Engine) closeConn(guildID snowflake.ID, conn voice.Conn) {
	ctx, cancel := context.WithTimeout(context.Background(), leaveTimeout)
	defer cancel()
	conn.Close(ctx)
	e.dave.forget(guildID, conn)
}

type turnLock struct {
	mu   sync.Mutex
	refs int
}

// acquireTurnLocked returns the server's ref-counted turn lock so joining and
// leaving take turns, creating it if needed. Pair with releaseTurn. e.mu must
// be held.
func (e *Engine) acquireTurnLocked(guildID snowflake.ID) *turnLock {
	if e.turns == nil {
		e.turns = make(map[snowflake.ID]*turnLock)
	}
	t, ok := e.turns[guildID]
	if !ok {
		t = &turnLock{}
		e.turns[guildID] = t
	}
	t.refs++
	return t
}

func (e *Engine) releaseTurn(guildID snowflake.ID, t *turnLock) {
	e.mu.Lock()
	t.refs--
	if t.refs == 0 && e.turns[guildID] == t {
		delete(e.turns, guildID)
	}
	e.mu.Unlock()
}
