package lullaby

import (
	"io"
	"sync"
	"sync/atomic"
)

// opus is a song as Opus frames, like an *audio.Stream.
type opus interface {
	ProvideOpusFrame() ([]byte, error)
	Done() <-chan struct{}
	Err() error
	Close()
}

// frames is what disgo's audio sender plays in one voice connection. It's
// set once, when the player joins, and plays whichever song it's given:
// replacing the sender's provider for every song could catch disgo's sender
// half started.
// The song next in line waits ready and takes over in the same 20 ms as the
// last frame of the one before, so there's no gap between them. While the
// connection's encryption is being set up, it hands out nothing, which
// Discord hears as silence.
type opusSlot struct{ song opus }

type frames struct {
	hold func() bool
	// moved is called the moment a song runs out, with the one that took
	// over or nil. It runs in disgo's audio sender, so it must be quick.
	moved func(from, to opus)
	// closed is called once when disgo closes the provider, if set.
	closed func()

	hasStarted atomic.Bool              // true while started hasn't fired yet
	paused     atomic.Bool              // mirrored for lock-free ProvideOpusFrame
	cur        atomic.Pointer[opusSlot] // mirrored from song for lock-free ProvideOpusFrame

	mu      sync.Mutex
	song    opus   // nil while quiet
	next    opus   // takes over when song runs out
	started func() // called with song's first frame, then cleared
}

func (f *frames) setSongLocked(song opus) {
	f.song = song
	if song == nil {
		f.cur.Store(nil)
	} else {
		f.cur.Store(&opusSlot{song: song})
	}
}

// play switches to song now. started is called once its first frame goes out.
func (f *frames) play(song opus, started func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.started = started
	f.hasStarted.Store(started != nil)
	f.setSongLocked(song)
}

// replace switches the playing song from want to next without disturbing f.next
// or an unfired started callback, reporting whether want was still active
// (false if runOut already moved on).
func (f *frames) replace(want, next opus) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.song != want {
		return false
	}
	f.setSongLocked(next)
	return true
}

// queue has next take over once the playing song runs out.
func (f *frames) queue(next opus) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.next = next
}

// requeue is queue, and returns the song playing at that moment: one that
// took over a moment before is playing, and the song next in line before
// can't take over after.
func (f *frames) requeue(next opus) opus {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.next = next
	return f.song
}

// unqueue keeps song from taking over next, unless it has already. It
// reports whether song isn't playing.
func (f *frames) unqueue(song opus) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.song == song {
		return false
	}
	if f.next == song {
		f.next = nil
	}
	return true
}

// pause holds the song where it is, or lets it go on.
func (f *frames) pause(paused bool) {
	f.paused.Store(paused)
}

func (f *frames) ProvideOpusFrame() ([]byte, error) {
	if f.hold() || f.paused.Load() {
		return nil, nil
	}
	slot := f.cur.Load()
	if slot == nil {
		return nil, nil
	}
	song := slot.song
	frame, err := song.ProvideOpusFrame()
	if err == io.EOF {
		return f.runOut(song)
	}
	if frame != nil && f.hasStarted.Load() {
		var started func()
		f.mu.Lock()
		if f.song == song && f.started != nil {
			started, f.started = f.started, nil
			f.hasStarted.Store(false)
		}
		f.mu.Unlock()
		if started != nil {
			go started()
		}
	}
	return frame, err
}

// runOut moves on from a song that has run out to the next one, if any, and
// hands out its first frame right away.
func (f *frames) runOut(song opus) ([]byte, error) {
	f.mu.Lock()
	if f.song != song {
		f.mu.Unlock()
		return nil, nil // play switched songs meanwhile
	}
	next := f.next
	f.next, f.started = nil, nil
	f.hasStarted.Store(false)
	f.setSongLocked(next)
	f.mu.Unlock()

	// Right away, in the same 20 ms, so the queue, pause and skips agree with
	// what plays, and a song that fails at once can't be told about before
	// the one before it.
	f.moved(song, next)
	if next == nil {
		return nil, nil
	}
	frame, err := next.ProvideOpusFrame()
	if err == io.EOF {
		return nil, nil // the next call finds it over, and moves on again
	}
	return frame, err
}

// current is the song playing, or nil.
func (f *frames) current() opus {
	if slot := f.cur.Load(); slot != nil {
		return slot.song
	}
	return nil
}

// Close stops the songs it holds.
func (f *frames) Close() {
	f.mu.Lock()
	songs := [2]opus{f.song, f.next}
	closed := f.closed
	f.closed = nil
	f.mu.Unlock()
	for _, s := range songs {
		if s != nil {
			s.Close()
		}
	}
	if closed != nil {
		closed()
	}
}
