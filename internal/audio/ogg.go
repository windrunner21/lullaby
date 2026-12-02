package audio

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sync"
)

const (
	// frameArenaSize packs ~100 Opus frames (~2 s of audio) per backing
	// allocation, cutting per-song heap objects by ~100x without pooling
	// frames that callers or the disk cache recorder may still hold.
	frameArenaSize = 32 << 10
	// oggMagic is "OggS" in little-endian.
	oggMagic = 0x5367674f
)

var (
	bufioReaders = sync.Pool{New: func() any { return bufio.NewReaderSize(nil, chunk) }}
	bufioWriters = sync.Pool{New: func() any { return bufio.NewWriterSize(nil, chunk) }}
	emptyFrame   = []byte{}
)

// frameArena carves immutable, cap-bounded frame slices from 32 KiB slabs so
// Ogg and disk-cache readers avoid allocating a heap object per 20 ms frame.
type frameArena struct {
	buf []byte
}

func (a *frameArena) alloc(n int) []byte {
	if n == 0 {
		return emptyFrame
	}
	if n > frameArenaSize/2 {
		return make([]byte, n)
	}
	if len(a.buf) < n {
		a.buf = make([]byte, frameArenaSize)
	}
	out := a.buf[:n:n]
	a.buf = a.buf[n:]
	return out
}

func getBufioReader(r io.Reader) *bufio.Reader {
	br := bufioReaders.Get().(*bufio.Reader)
	br.Reset(r)
	return br
}

func putBufioReader(br *bufio.Reader) {
	br.Reset(nil)
	bufioReaders.Put(br)
}

func getBufioWriter(w io.Writer) *bufio.Writer {
	bw := bufioWriters.Get().(*bufio.Writer)
	bw.Reset(w)
	return bw
}

func putBufioWriter(bw *bufio.Writer) {
	bw.Reset(nil)
	bufioWriters.Put(bw)
}

// oggReader takes the Opus packets out of an Ogg stream, as ffmpeg writes it,
// and skips the two header packets at the start. Each packet is one frame.
type oggReader struct {
	r       *bufio.Reader
	arena   frameArena
	packets [][]byte // finished and waiting to be returned
	pos     int      // next packet in packets
	partial []byte   // a packet that goes on in the next page
	seen    int      // packets so far, the headers included
}

func newOggReader(r io.Reader) *oggReader {
	return &oggReader{r: getBufioReader(r)}
}

func (o *oggReader) close() {
	if o.r != nil {
		putBufioReader(o.r)
		o.r = nil
	}
	o.arena.buf = nil
	o.partial = nil
	o.packets = nil
}

// next returns the next Opus packet, or io.EOF after the last.
func (o *oggReader) next() ([]byte, error) {
	for o.pos >= len(o.packets) {
		o.packets, o.pos = o.packets[:0], 0
		if err := o.page(); err != nil {
			return nil, err
		}
	}
	p := o.packets[o.pos]
	o.packets[o.pos] = nil
	o.pos++
	return p, nil
}

// page reads one Ogg page and keeps the packets that end in it. Every valid
// Ogg page is at most 27 + 255 + 255*255 = 65,307 bytes, which fits inside our
// 64 KiB bufio.Reader, so Peek avoids per-page ReadFull calls and copies.
func (o *oggReader) page() error {
	raw, err := o.r.Peek(27)
	if err != nil {
		if err == io.EOF {
			if len(raw) == 0 {
				return io.EOF // between pages: the clean end
			}
			return fmt.Errorf("ogg: %w", io.ErrUnexpectedEOF)
		}
		return fmt.Errorf("ogg: %w", err)
	}
	if binary.LittleEndian.Uint32(raw[:4]) != oggMagic {
		return errors.New("ogg: not an Ogg page")
	}
	// The lacing values are the sizes of the page's segments. A packet ends
	// with the first segment shorter than 255 bytes.
	headLen := 27 + int(raw[26])
	raw, err = o.r.Peek(headLen)
	if err != nil {
		return fmt.Errorf("ogg: %w", unexpected(err))
	}
	size := 0
	for _, l := range raw[27:headLen] {
		size += int(l)
	}
	total := headLen + size
	raw, err = o.r.Peek(total)
	if err != nil {
		return fmt.Errorf("ogg: %w", unexpected(err))
	}
	lacing := raw[27:headLen]
	src := raw[headLen:total]

	var body []byte
	if o.seen >= 2 && size > 0 {
		body = o.arena.alloc(size)
		copy(body, src)
	}

	start, end := 0, 0
	for _, l := range lacing {
		end += int(l)
		if l == 255 {
			continue
		}
		if o.seen++; o.seen > 2 {
			var packet []byte
			if body != nil {
				packet = body[start:end:end]
			} else {
				packet = o.arena.alloc(end - start)
				copy(packet, src[start:end])
			}
			if o.partial != nil {
				packet = append(o.partial, packet...)
				o.partial = nil
			}
			o.packets = append(o.packets, packet)
		} else if o.partial != nil {
			o.partial = nil
		}
		start = end
	}
	if start < end {
		o.partial = append(o.partial, src[start:end]...)
	}
	_, _ = o.r.Discard(total)
	return nil
}

// unexpected turns an EOF in the middle of a page into io.ErrUnexpectedEOF.
func unexpected(err error) error {
	if err == io.EOF {
		return io.ErrUnexpectedEOF
	}
	return err
}
