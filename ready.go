package lullaby

import (
	"context"
	"time"

	"github.com/disgoorg/snowflake/v2"

	"github.com/windrunner21/lullaby/internal/audio"
	"github.com/windrunner21/lullaby/internal/redact"
)

// JoinEarly starts joining a voice channel for someone typing a song's name,
// so the player is there by the time they pick one. Joining took about
// 1.1 s, which came before the first song's first sound. If no song comes,
// it leaves after 30 seconds. It does nothing while the player is in voice in
// the server already.
func (e *Engine) JoinEarly(guildID, channelID snowflake.ID) {
	if _, busy := e.Channel(guildID); busy {
		return
	}
	go func() {
		if _, err := e.join(e.life(), guildID, channelID, earlyFor); err != nil {
			e.logger().Debug("joining voice early failed", redact.Attr(err))
		}
	}()
}

// GetReady gets the rest ready for someone typing a song's name, beside
// joining voice: an ffmpeg for their song, and a connection to YouTube's
// API, which Go closes when it's been unused for a while.
func (e *Engine) GetReady() {
	e.mu.Lock()
	if e.lifeLocked().Err() != nil {
		e.mu.Unlock()
		return
	}
	touch := time.Since(e.touched) > touchEvery
	if touch {
		e.touched = time.Now()
	}
	spare := e.spare == nil && !e.sparing
	if spare {
		e.sparing = true
	}
	e.mu.Unlock()
	if touch {
		go e.yt.Touch(e.life())
	}
	if spare {
		go e.startSpare()
	}
}

// startSpare starts an ffmpeg for a song someone is typing. When the song is
// found at once, like one played before, the lookup no longer hides the
// 95 ms ffmpeg takes to start. Unused after earlyFor, it's closed.
func (e *Engine) startSpare() {
	life := e.life()
	if life.Err() != nil {
		e.mu.Lock()
		e.sparing = false
		e.mu.Unlock()
		return
	}
	s, err := audio.Start(life, e.ffmpeg)
	if err != nil {
		e.mu.Lock()
		e.sparing = false
		e.mu.Unlock()
		e.logger().Debug("spare ffmpeg failed", redact.Attr(err))
		return
	}
	e.mu.Lock()
	e.sparing = false
	if e.lifeLocked().Err() != nil {
		e.mu.Unlock()
		s.Close()
		return
	}
	e.spare = s
	e.spareTimer = time.AfterFunc(earlyFor, func() {
		e.mu.Lock()
		unused := e.spare == s
		if unused {
			e.spare, e.spareTimer = nil, nil
		}
		e.mu.Unlock()
		if unused {
			s.Close()
		}
	})
	e.mu.Unlock()
}

// ffmpegFor returns an ffmpeg for a song about to play: the spare, if one is
// waiting and still running, or a new one.
func (e *Engine) ffmpegFor(ctx context.Context) (*audio.Stream, error) {
	e.mu.Lock()
	s, timer := e.spare, e.spareTimer
	e.spare, e.spareTimer = nil, nil
	e.mu.Unlock()
	if timer != nil {
		timer.Stop()
	}
	if s != nil {
		select {
		case <-s.Done():
			s.Close() // it stopped by itself
		default:
			return s, nil
		}
	}
	return audio.Start(ctx, e.ffmpeg)
}
