package audio

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"mime"
	"net"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/windrunner21/lullaby/internal/netguard"
)

const (
	// liveAhead bounds how much compressed audio a live stream buffers ahead of
	// ffmpeg: 64 KiB (~4 s at 128 kbps), hard-capped so SetAhead cannot grow it
	// to 4 MiB and push radio minutes behind live.
	liveAhead = 64 << 10
	// maxRadioPlaylist caps .m3u/.pls radio playlist bodies so a bogus link
	// can't fill memory.
	maxRadioPlaylist = 256 << 10
	// maxPlaylistDepth caps recursive .m3u/.pls indirection.
	maxPlaylistDepth = 2
	// maxPlaylistEntries caps how many fallback stream URLs from one .m3u/.pls
	// playlist are tried.
	maxPlaylistEntries = 4
	// minICYMetaInt and maxICYMetaInt bound icy-metaint so a hostile server
	// can't send icy-metaint: 1 (metadata spam) or an absurdly huge interval.
	minICYMetaInt = 512
	maxICYMetaInt = 1 << 20
	// maxMetaRunes caps reported ICY metadata strings.
	maxMetaRunes = 256
	// liveHealthyAfter is how long audio bytes must flow cleanly on one
	// connection before resetting the reconnect outage budget.
	liveHealthyAfter = 15 * time.Second
	// liveConnectTimeout bounds a single live stream dial / header read.
	liveConnectTimeout = 15 * time.Second
	liveUserAgent      = "lullaby"
)

var (
	// ErrNotAudio is returned by FetchLive when the URL serves a web page or
	// other non-audio content instead of an audio stream or radio playlist.
	ErrNotAudio = errors.New("not an audio stream")
	// ErrPermanent is returned for permanent HTTP client errors (401/403/404/410)
	// on live streams so the engine classifies them as songs.ErrUnplayable.
	ErrPermanent = errors.New("stream unavailable")

	// liveQuietFor is how long a live server may send zero bytes before the
	// connection is treated as stalled and reconnected. Must stay strictly
	// shorter than liveHealthyAfter and quick enough to recover from blips.
	liveQuietFor = 10 * time.Second
	// liveReconnectBudget is how long consecutive reconnect attempts keep
	// trying (covering brief outages and router reboots) before ending the stream.
	liveReconnectBudget = 2 * time.Minute
	liveBackoffs        = []time.Duration{
		500 * time.Millisecond,
		time.Second,
		2 * time.Second,
		4 * time.Second,
		8 * time.Second,
		10 * time.Second,
	}
)

// LiveMeta holds metadata reported by a live streaming source, such as
// Icecast/Shoutcast ICY response headers and inline StreamTitle updates.
type LiveMeta struct {
	Title   string
	Station string
	Genre   string
	Bitrate int
}

// FetchLive opens a live HTTP/HTTPS audio stream (Icecast, Shoutcast v1/v2,
// direct AAC/MP3/Ogg/FLAC), unwraps .m3u/.pls radio playlists, strips inline
// ICY metadata (reporting changes via src.OnMeta), and streams audio bytes
// into pooled slabs with automatic reconnect on transient drops.
//
// When the URL resolves to a live HLS playlist (.m3u8 / #EXTM3U with HLS
// tags), FetchLive delegates to FetchLiveHLS (keeping every segment on the
// netguard-protected client). Only encrypted or byte-range live HLS playlists
// return (nil, safeEff, ErrLive) for ffmpeg fallback.
//
// wait bounds the initial connection and playlist resolution; life bounds the
// ongoing stream and reconnect loop.
func FetchLive(wait, life context.Context, client *http.Client, src Source) (io.ReadCloser, Source, error) {
	if err := wait.Err(); err != nil {
		return nil, src, err
	}
	liveClient := liveHTTPClient(client, src.URL, true)
	conn, eff, hlsBody, err := dialLive(wait, life, liveClient, src, parseOrigin(src.URL), 0)
	if errors.Is(err, ErrLive) {
		// Delegate live HLS to the in-process guarded HLS live reader,
		// reusing the playlist body we already downloaded to save a round-trip.
		rc, hlsEff, herr := fetchLiveHLS(wait, life, liveHTTPClient(client, src.URL, false), eff, hlsBody)
		if herr == nil {
			return rc, hlsEff, nil
		}
		if errors.Is(herr, ErrNotSimple) {
			return nil, hlsEff, fmt.Errorf("live hls: %w", ErrLive)
		}
		return nil, hlsEff, herr
	}
	if err != nil {
		return nil, eff, err
	}

	limit := src.Ahead
	if limit <= 0 || limit > liveAhead {
		limit = liveAhead
	}
	f, streamCtx := newCappedFetcher(life, limit)
	stopInitCancel := context.AfterFunc(streamCtx, conn.cancel)

	if src.OnMeta != nil && conn.meta != (LiveMeta{}) {
		src.OnMeta(conn.meta)
	}
	go func() {
		pump := &livePump{
			client:         liveClient,
			origSrc:        src,
			origOrigin:     parseOrigin(src.URL),
			baseType:       conn.mediaType,
			lastMeta:       conn.meta,
			onMeta:         src.OnMeta,
			writeSlab:      f.writeSlab,
			stopInitCancel: stopInitCancel,
		}
		f.end(pump.run(streamCtx, conn))
	}()
	return f, eff, nil
}

// icyTransport marks a cloned *http.Transport whose DialContext already wraps
// connections in icyConn, so liveHTTPClient can reuse it across streams without
// cloning a fresh connection pool or losing warm TLS session tickets.
type icyTransport struct {
	*http.Transport
}

// NewLiveClient returns an HTTP client derived from base for long-lived live
// streams: Timeout is cleared, and when base uses an *http.Transport it is
// cloned once with Shoutcast v1 ICY status rewriting while keeping base's
// netguard dialer and TLS session cache. Sharing one client across an Engine
// preserves warm TCP connections and TLS tickets across station switches.
func NewLiveClient(base *http.Client) *http.Client {
	if base == nil {
		base = &http.Client{}
	}
	c := *base
	c.Timeout = 0
	transport := base.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	if _, already := transport.(*icyTransport); already {
		return &c
	}
	if t, ok := transport.(*http.Transport); ok {
		cloned := t.Clone()
		dial := cloned.DialContext
		if dial == nil {
			d := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
			dial = d.DialContext
		}
		cloned.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, err := dial(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			return &icyConn{Conn: conn}, nil
		}
		c.Transport = &icyTransport{Transport: cloned}
	}
	return &c
}

// liveHTTPClient returns a shallow copy of base suitable for one live stream's
// origin: Timeout is cleared, cross-origin redirects strip sensitive headers,
// and when wrapICY is true, Shoutcast v1 "ICY 200 OK" status lines are
// normalized while reusing an already-wrapped icyTransport when present.
func liveHTTPClient(base *http.Client, origURL string, wrapICY bool) *http.Client {
	if base == nil {
		base = &http.Client{}
	}
	c := *base
	c.Timeout = 0
	if wrapICY {
		if _, already := c.Transport.(*icyTransport); !already {
			c = *NewLiveClient(base)
		}
	}
	orig := parseOrigin(origURL)
	prevRedirect := base.CheckRedirect
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if prevRedirect != nil {
			if err := prevRedirect(req, via); err != nil {
				return err
			}
		} else if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		if len(via) > 0 {
			if orig.host == "" || parseOrigin(req.URL.String()) != orig {
				for k := range req.Header {
					if isSensitiveHeader(k) {
						req.Header.Del(k)
					}
				}
			}
		}
		return nil
	}
	return &c
}

// icyConn wraps a net.Conn so Shoutcast v1 responses starting with "ICY 200 OK"
// are rewritten to "HTTP/1.0 200 OK" before Go's net/http parser reads them.
// On ordinary HTTP and TLS responses, the first Read passes straight through
// in a single syscall with zero copies or allocations.
type icyConn struct {
	net.Conn
	checked bool
	pending []byte
}

func (c *icyConn) Read(p []byte) (int, error) {
	if len(c.pending) > 0 {
		n := copy(p, c.pending)
		c.pending = c.pending[n:]
		return n, nil
	}
	if c.checked || len(p) == 0 {
		return c.Conn.Read(p)
	}
	c.checked = true

	n, err := c.Conn.Read(p)
	if n == 0 || p[0] != 'I' {
		return n, err
	}
	// Candidate Shoutcast v1 prefix: gather up to 4 bytes if the first packet
	// was fragmented smaller than "ICY ".
	var buf []byte
	if n >= 4 {
		if !bytes.Equal(p[:4], []byte("ICY ")) {
			return n, err
		}
		buf = make([]byte, len("HTTP/1.0 ")+(n-4))
		copy(buf, "HTTP/1.0 ")
		copy(buf[len("HTTP/1.0 "):], p[4:n])
	} else {
		var head [4]byte
		got := copy(head[:], p[:n])
		for got < 4 && err == nil {
			if !bytes.HasPrefix([]byte("ICY "), head[:got]) {
				break
			}
			var k int
			k, err = c.Conn.Read(head[got:])
			got += k
		}
		if got == 4 && bytes.Equal(head[:4], []byte("ICY ")) {
			buf = []byte("HTTP/1.0 ")
		} else {
			buf = head[:got]
		}
	}
	k := copy(p, buf)
	if k < len(buf) {
		c.pending = append([]byte(nil), buf[k:]...)
	}
	if k > 0 && err != nil {
		// Deliver buffered bytes first; next Read surfaces EOF/error.
		return k, nil
	}
	return k, err
}

type liveConn struct {
	resp      *http.Response
	br        *bufio.Reader
	cancel    context.CancelFunc
	finalURL  string
	mediaType string
	metaInt   int
	sentICY   bool
	meta      LiveMeta
}

func (c *liveConn) close() {
	if c.cancel != nil {
		c.cancel()
	}
	if c.resp != nil && c.resp.Body != nil {
		_ = c.resp.Body.Close()
	}
}

// dialLive opens src.URL, unwrapping .m3u/.pls playlists up to maxPlaylistDepth
// and detecting HLS playlists (returning the already-read playlist text when
// ErrLive is returned so FetchLiveHLS avoids fetching it twice).
func dialLive(wait, life context.Context, client *http.Client, src Source, origOrigin urlOrigin, depth int) (*liveConn, Source, string, error) {
	if err := checkHTTPURL(src.URL); err != nil {
		return nil, src, "", err
	}
	safeHeader := stripSensitiveHeaders(src.Header)
	reqHeader := selectHeaders(origOrigin, src.URL, src.Header, safeHeader)

	conn, err := openLiveHTTP(wait, life, client, src.URL, reqHeader, true)
	if err != nil {
		// Some relays reject unknown Icy-MetaData headers with 400 or 403.
		var se *statusError
		if errors.As(err, &se) && (se.code == http.StatusBadRequest || se.code == http.StatusForbidden) {
			conn, err = openLiveHTTP(wait, life, client, src.URL, reqHeader, false)
		}
	}
	if err != nil {
		return nil, src, "", classifyLiveErr(err)
	}

	eff := src
	eff.URL = conn.finalURL
	eff.Live = true
	// Scope headers to the final redirected origin so credentials never leak
	// to cross-domain targets on playlist entries or ffmpeg fallback.
	eff.Header = selectHeaders(origOrigin, conn.finalURL, src.Header, safeHeader)

	// If the server sent a valid icy-metaint header, it's definitely an ICY audio stream.
	if conn.metaInt > 0 {
		return conn, eff, "", nil
	}

	if isNonAudioType(conn.mediaType) {
		conn.close()
		return nil, eff, "", fmt.Errorf("%w: %s", ErrNotAudio, conn.mediaType)
	}

	if isPlaylistType(conn.mediaType, conn.finalURL) {
		return handleRadioPlaylist(wait, life, client, conn, eff, origOrigin, depth)
	}

	// Sniff the first bytes on ambiguous types (empty, octet-stream, text/plain)
	// so HTML error pages and untyped .m3u/.pls/.m3u8 files are caught cleanly.
	if needsSniff(conn.mediaType) {
		peek, err := peekPrefix(wait, conn)
		if err != nil {
			conn.close()
			return nil, eff, "", err
		}
		trimmed := bytes.TrimSpace(peek)
		switch {
		case hasPrefixFold(trimmed, "#extm3u") || hasPrefixFold(trimmed, "[playlist]"):
			return handleRadioPlaylist(wait, life, client, conn, eff, origOrigin, depth)
		case hasPrefixFold(trimmed, "<!doctype html") || hasPrefixFold(trimmed, "<html") || hasPrefixFold(trimmed, "<?xml"):
			conn.close()
			return nil, eff, "", fmt.Errorf("%w: web page", ErrNotAudio)
		}
	}

	return conn, eff, "", nil
}

func classifyLiveErr(err error) error {
	var se *statusError
	if errors.As(err, &se) {
		switch se.code {
		case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusGone, http.StatusUnavailableForLegalReasons:
			return fmt.Errorf("%w: %w", ErrPermanent, err)
		}
	}
	return err
}

func openLiveHTTP(wait, life context.Context, client *http.Client, rawURL string, header http.Header, sendICY bool) (*liveConn, error) {
	reqCtx, cancel := context.WithCancel(life)
	timedOut := make(chan struct{})
	connectTimer := time.AfterFunc(liveConnectTimeout, func() {
		close(timedOut)
		cancel()
	})
	stopWait := context.AfterFunc(wait, cancel)
	cleanupWait := func() {
		connectTimer.Stop()
		stopWait()
	}

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, rawURL, nil)
	if err != nil {
		cleanupWait()
		cancel()
		return nil, err
	}
	if header != nil {
		req.Header = header.Clone()
	}
	if req.Header.Get("User-Agent") == "" {
		req.Header.Set("User-Agent", liveUserAgent)
	}
	if sendICY && req.Header.Get("Icy-MetaData") == "" {
		req.Header.Set("Icy-MetaData", "1")
	}

	resp, err := client.Do(req)
	cleanupWait()
	if err != nil {
		cancel()
		if wait.Err() != nil {
			return nil, wait.Err()
		}
		select {
		case <-timedOut:
			return nil, fmt.Errorf("connect live stream: %w", context.DeadlineExceeded)
		default:
		}
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		cancel()
		return nil, &statusError{resp.StatusCode}
	}

	finalURL := rawURL
	if resp.Request != nil && resp.Request.URL != nil {
		finalURL = resp.Request.URL.String()
	}
	ct := parseMediaType(resp.Header.Get("Content-Type"))
	metaInt := parseMetaInt(resp.Header.Get("icy-metaint"))
	meta := LiveMeta{
		Station: cleanMetaText(decodeText([]byte(resp.Header.Get("icy-name")))),
		Genre:   cleanMetaText(decodeText([]byte(resp.Header.Get("icy-genre")))),
		Bitrate: parseBitrate(resp.Header.Get("icy-br")),
	}
	return &liveConn{
		resp:      resp,
		br:        bufio.NewReaderSize(resp.Body, 8192),
		cancel:    cancel,
		finalURL:  finalURL,
		mediaType: ct,
		metaInt:   metaInt,
		sentICY:   sendICY,
		meta:      meta,
	}, nil
}

func peekPrefix(wait context.Context, conn *liveConn) ([]byte, error) {
	timedOut := make(chan struct{})
	stopWait := context.AfterFunc(wait, conn.cancel)
	timer := time.AfterFunc(liveConnectTimeout, func() {
		close(timedOut)
		conn.cancel()
	})
	defer func() {
		timer.Stop()
		stopWait()
	}()
	// Read 1 byte to fill bufio.Reader with whatever the server sent first.
	b, err := conn.br.Peek(1)
	if err != nil && err != io.EOF {
		if wait.Err() != nil {
			return nil, wait.Err()
		}
		select {
		case <-timedOut:
			return nil, fmt.Errorf("sniff live stream: %w", context.DeadlineExceeded)
		default:
		}
		return nil, err
	}
	if len(b) == 0 {
		return nil, io.ErrUnexpectedEOF
	}
	n := min(conn.br.Buffered(), 256)
	peek, _ := conn.br.Peek(n)
	return peek, nil
}

func handleRadioPlaylist(wait, life context.Context, client *http.Client, conn *liveConn, eff Source, origOrigin urlOrigin, depth int) (*liveConn, Source, string, error) {
	timedOut := make(chan struct{})
	stopWait := context.AfterFunc(wait, conn.cancel)
	timer := time.AfterFunc(liveConnectTimeout, func() {
		close(timedOut)
		conn.cancel()
	})
	body, err := io.ReadAll(io.LimitReader(conn.br, maxRadioPlaylist+1))
	timer.Stop()
	stopWait()
	finalURL := conn.finalURL
	conn.close()
	if err != nil {
		if wait.Err() != nil {
			return nil, eff, "", wait.Err()
		}
		select {
		case <-timedOut:
			return nil, eff, "", fmt.Errorf("read radio playlist: %w", context.DeadlineExceeded)
		default:
		}
		return nil, eff, "", err
	}
	if len(body) > maxRadioPlaylist {
		return nil, eff, "", fmt.Errorf("radio playlist: %w: over %d bytes", ErrTooBig, maxRadioPlaylist)
	}
	text := string(body)
	if looksLikeHLS(text) {
		eff.URL = finalURL
		eff.Playlist = true
		eff.Live = true
		return nil, eff, text, fmt.Errorf("live hls: %w", ErrLive)
	}
	if depth >= maxPlaylistDepth {
		return nil, eff, "", fmt.Errorf("%w: too many playlist redirects", ErrNotAudio)
	}
	base, err := url.Parse(finalURL)
	if err != nil {
		return nil, eff, "", err
	}
	entries := parseRadioPlaylist(text, base)
	if len(entries) == 0 {
		return nil, eff, "", fmt.Errorf("%w: empty radio playlist", ErrNotAudio)
	}
	var lastErr error
	for _, entry := range entries[:min(len(entries), maxPlaylistEntries)] {
		nextSrc := eff
		nextSrc.URL = entry
		c, resolved, hlsText, err := dialLive(wait, life, client, nextSrc, origOrigin, depth+1)
		if err == nil || errors.Is(err, ErrLive) {
			return c, resolved, hlsText, err
		}
		lastErr = err
		if wait.Err() != nil {
			return nil, eff, "", wait.Err()
		}
	}
	return nil, eff, "", lastErr
}

type livePump struct {
	client         *http.Client
	origSrc        Source
	origOrigin     urlOrigin
	baseType       string
	lastMeta       LiveMeta
	onMeta         func(LiveMeta)
	writeSlab      func(slab []byte, onPause func()) error
	stopInitCancel func() bool
}

func (p *livePump) run(ctx context.Context, conn *liveConn) error {
	var outageStart time.Time
	attempt := 0
	for {
		flowed, err := p.streamConn(ctx, conn)
		if p.stopInitCancel != nil {
			p.stopInitCancel()
			p.stopInitCancel = nil
		}
		conn.close()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if flowed >= liveHealthyAfter {
			outageStart = time.Time{}
			attempt = 0
		}
		if outageStart.IsZero() {
			outageStart = time.Now()
		}
		nextConn, rerr := p.reconnect(ctx, outageStart, &attempt, err)
		if rerr != nil {
			return rerr
		}
		conn = nextConn
	}
}

func (p *livePump) reconnect(ctx context.Context, outageStart time.Time, attempt *int, lastErr error) (*liveConn, error) {
	for {
		if time.Since(outageStart) >= liveReconnectBudget {
			if lastErr != nil {
				return nil, lastErr
			}
			return nil, io.ErrUnexpectedEOF
		}
		base := liveBackoffs[min(*attempt, len(liveBackoffs)-1)]
		*attempt++
		// Add +/-20% jitter so multiple guilds don't hammer a recovering station in lockstep.
		delay := jitterDuration(base)
		if rem := liveReconnectBudget - time.Since(outageStart); rem < delay {
			delay = max(rem, 0)
		}
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		}
		// Redial from the original URL so expired CDN tokens and .pls failover
		// mirrors work automatically on reconnect.
		nextConn, _, _, err := dialLive(ctx, ctx, p.client, p.origSrc, p.origOrigin, 0)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if errors.Is(err, netguard.ErrPrivate) {
				return nil, err
			}
			lastErr = err
			continue
		}
		if !compatibleMediaType(p.baseType, nextConn.mediaType) {
			nextConn.close()
			lastErr = fmt.Errorf("%w: stream format changed from %q to %q", ErrNotAudio, p.baseType, nextConn.mediaType)
			continue
		}
		if nextConn.meta.Station != "" || nextConn.meta.Genre != "" || nextConn.meta.Bitrate != 0 {
			m := p.lastMeta
			if nextConn.meta.Station != "" {
				m.Station = nextConn.meta.Station
			}
			if nextConn.meta.Genre != "" {
				m.Genre = nextConn.meta.Genre
			}
			if nextConn.meta.Bitrate != 0 {
				m.Bitrate = nextConn.meta.Bitrate
			}
			p.publishMeta(m)
		}
		return nextConn, nil
	}
}

func jitterDuration(d time.Duration) time.Duration {
	if d <= 0 {
		return 0
	}
	span := int64(d) / 5
	if span <= 0 {
		return d
	}
	return d - time.Duration(span) + time.Duration(rand.Int64N(2*span+1))
}

// streamConn forwards audio bytes from conn until EOF, error, or ctx cancel,
// returning how long audio actually flowed cleanly (from first audio byte to
// last audio byte) so stalled connections never reset the reconnect budget.
func (p *livePump) streamConn(ctx context.Context, conn *liveConn) (time.Duration, error) {
	quiet := time.AfterFunc(liveQuietFor, conn.cancel)
	defer quiet.Stop()

	var slab *[chunk]byte
	filled := 0
	defer func() {
		if slab != nil {
			slabs.Put(slab)
		}
	}()
	lastReset := time.Now()
	resetEvery := max(liveQuietFor/4, time.Millisecond)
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
		if err := p.writeSlab(s, onPause); err != nil {
			return err
		}
		if paused || time.Since(lastReset) >= resetEvery {
			quiet.Reset(liveQuietFor)
			lastReset = time.Now()
			paused = false
		}
		return nil
	}

	var metaBuf [255 * 16]byte
	metaInt := conn.metaInt
	rem := metaInt
	var firstByte, lastByte time.Time
	flowed := func() time.Duration {
		if firstByte.IsZero() {
			return 0
		}
		return lastByte.Sub(firstByte)
	}

	for {
		if metaInt > 0 && rem == 0 {
			lenByte, err := conn.br.ReadByte()
			if err != nil {
				return flowed(), err
			}
			if lenByte > 0 {
				metaLen := int(lenByte) * 16
				if _, err := io.ReadFull(conn.br, metaBuf[:metaLen]); err != nil {
					return flowed(), err
				}
				if title, ok := parseICYStreamTitle(metaBuf[:metaLen]); ok {
					m := p.lastMeta
					m.Title = title
					p.publishMeta(m)
				}
			}
			rem = metaInt
			if time.Since(lastReset) >= resetEvery {
				quiet.Reset(liveQuietFor)
				lastReset = time.Now()
			}
			continue
		}

		if slab == nil {
			slab = slabs.Get().(*[chunk]byte)
		}
		maxRead := chunk - filled
		if metaInt > 0 && rem < maxRead {
			maxRead = rem
		}
		k, err := conn.br.Read(slab[filled : filled+maxRead])
		if k > 0 {
			now := time.Now()
			if firstByte.IsZero() {
				firstByte = now
			}
			lastByte = now
			filled += k
			if metaInt > 0 {
				rem -= k
			}
			// Forward live reads immediately so low-bitrate streams don't stall;
			// fetcher.writeSlab packs small reads into the tail slab automatically.
			if werr := flush(); werr != nil {
				return flowed(), werr
			}
		}
		if err != nil {
			return flowed(), err
		}
	}
}

func (p *livePump) publishMeta(m LiveMeta) {
	if m == p.lastMeta {
		return
	}
	p.lastMeta = m
	if p.onMeta != nil {
		p.onMeta(m)
	}
}

// decodeText returns b as UTF-8, falling back to ISO-8859-1 (common on older
// European Icecast/Shoutcast mounts) when b is not valid UTF-8.
func decodeText(b []byte) string {
	if utf8.Valid(b) {
		return string(b)
	}
	var out strings.Builder
	out.Grow(len(b) * 2)
	for _, c := range b {
		out.WriteRune(rune(c))
	}
	return out.String()
}

// indexFoldASCII finds needle (which must be lowercase ASCII) in s using
// ASCII-only case folding, returning an exact byte index into s so multi-byte
// Unicode characters that expand under strings.ToLower can never skew slicing.
func indexFoldASCII(s, needle string) int {
	n := len(needle)
	if n == 0 || len(s) < n {
		return -1
	}
	for i := 0; i <= len(s)-n; i++ {
		match := true
		for j := range n {
			c := s[i+j]
			if c >= 'A' && c <= 'Z' {
				c += 'a' - 'A'
			}
			if c != needle[j] {
				match = false
				break
			}
		}
		if match {
			return i
		}
	}
	return -1
}

// parseICYStreamTitle extracts StreamTitle from an Icecast/Shoutcast metadata
// block. The ok return is true whenever a StreamTitle field was present (even
// if empty, which clears a previous song title).
func parseICYStreamTitle(block []byte) (string, bool) {
	block = bytes.TrimRight(block, "\x00")
	if len(block) == 0 {
		return "", false
	}
	text := decodeText(block)
	const key = "streamtitle='"
	idx := indexFoldASCII(text, key)
	if idx < 0 {
		return "", false
	}
	rest := text[idx+len(key):]
	// Icecast terminates values with "';" (so apostrophes inside titles like
	// "Don't Stop Me Now" stay intact); fall back to a trailing "'" at EOF.
	end := strings.Index(rest, "';")
	if end >= 0 {
		rest = rest[:end]
	} else if strings.HasSuffix(rest, "'") {
		rest = rest[:len(rest)-1]
	} else if i := strings.LastIndexByte(rest, '\''); i >= 0 {
		rest = rest[:i]
	}
	return cleanMetaText(rest), true
}

func cleanMetaText(s string) string {
	s = strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' || r == '\t' {
			return ' '
		}
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) > maxMetaRunes {
		r := []rune(s)
		s = strings.TrimSpace(string(r[:maxMetaRunes]))
	}
	return s
}

func parseMetaInt(s string) int {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil || n < minICYMetaInt || n > maxICYMetaInt {
		return 0
	}
	return n
}

func parseBitrate(s string) int {
	// Some servers send comma-separated bitrates like "128, 128".
	first, _, _ := strings.Cut(s, ",")
	n, err := strconv.Atoi(strings.TrimSpace(first))
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

func parseMediaType(h string) string {
	if h == "" {
		return ""
	}
	mt, _, err := mime.ParseMediaType(h)
	if err != nil {
		mt, _, _ = strings.Cut(h, ";")
		return strings.ToLower(strings.TrimSpace(mt))
	}
	return strings.ToLower(mt)
}

func isNonAudioType(ct string) bool {
	switch ct {
	case "text/html", "application/xhtml+xml", "application/json", "application/javascript", "text/css":
		return true
	}
	return strings.HasPrefix(ct, "image/")
}

func isPlaylistType(ct, rawURL string) bool {
	switch ct {
	case "application/vnd.apple.mpegurl", "application/x-mpegurl", "audio/mpegurl", "audio/x-mpegurl", "audio/x-scpls", "application/pls+xml":
		return true
	}
	if ct == "" || ct == "text/plain" || ct == "application/octet-stream" {
		if u, err := url.Parse(rawURL); err == nil {
			switch strings.ToLower(path.Ext(u.Path)) {
			case ".m3u", ".m3u8", ".pls":
				return true
			}
		}
	}
	return false
}

func needsSniff(ct string) bool {
	return ct == "" || ct == "application/octet-stream" || ct == "text/plain"
}

func looksLikeHLS(text string) bool {
	trimmed := strings.TrimSpace(text)
	if !hasPrefixFold(bytes.TrimSpace([]byte(trimmed)), "#extm3u") {
		return false
	}
	for _, tag := range []string{
		"#EXT-X-STREAM-INF",
		"#EXT-X-TARGETDURATION",
		"#EXT-X-MEDIA-SEQUENCE",
		"#EXT-X-VERSION",
		"#EXT-X-ENDLIST",
		"#EXT-X-MAP",
		"#EXT-X-KEY",
		"#EXT-X-PLAYLIST-TYPE",
	} {
		if strings.Contains(text, tag) {
			return true
		}
	}
	return false
}

// parseRadioPlaylist extracts http/https stream URLs from .pls or .m3u text.
func parseRadioPlaylist(text string, base *url.URL) []string {
	var out []string
	seen := make(map[string]bool)
	add := func(ref string) {
		ref = strings.TrimSpace(ref)
		if ref == "" {
			return
		}
		u, err := base.Parse(ref)
		if err != nil {
			return
		}
		if !strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https") || u.Hostname() == "" {
			return
		}
		link := u.String()
		if !seen[link] {
			seen[link] = true
			out = append(out, link)
		}
	}

	isPLS := hasPrefixFold(bytes.TrimSpace([]byte(text)), "[playlist]")
	for rest := text; rest != ""; {
		var line string
		line, rest, _ = strings.Cut(rest, "\n")
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if isPLS {
			k, v, ok := strings.Cut(line, "=")
			if ok && len(k) >= 5 && strings.EqualFold(k[:4], "file") {
				add(v)
			}
			continue
		}
		if strings.HasPrefix(line, "#") {
			continue
		}
		add(line)
	}
	return out
}

func compatibleMediaType(a, b string) bool {
	if a == b {
		return true
	}
	if a == "" || b == "" {
		// Ambiguous type was already sniffed by dialLive before reaching here.
		return true
	}
	return mediaFamily(a) == mediaFamily(b)
}

func mediaFamily(ct string) string {
	switch ct {
	case "audio/mpeg", "audio/mp3":
		return "mp3"
	case "audio/aac", "audio/aacp", "audio/x-aac":
		return "aac"
	case "audio/ogg", "application/ogg":
		return "ogg"
	case "audio/flac", "audio/x-flac":
		return "flac"
	default:
		return ct
	}
}

func checkHTTPURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return err
	}
	if !strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https") {
		return fmt.Errorf("%w: unsupported scheme %q", ErrNotAudio, u.Scheme)
	}
	if u.Hostname() == "" {
		return fmt.Errorf("%w: missing host", ErrNotAudio)
	}
	return nil
}

func hasPrefixFold(b []byte, prefix string) bool {
	if len(b) < len(prefix) {
		return false
	}
	return strings.EqualFold(string(b[:len(prefix)]), prefix)
}
