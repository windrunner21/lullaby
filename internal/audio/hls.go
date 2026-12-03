package audio

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	// piecesAhead is how many of a playlist's pieces download at once, so
	// one's wait overlaps the others'.
	piecesAhead = 3
	// maxPiece is far more than one piece of a song, about 120 KB at
	// SoundCloud.
	maxPiece = 8 << 20
	// maxPlaylist is far more than a playlist: a 3-hour mix's, of about
	// 1,100 pieces with long signed links, is under 0.5 MB.
	maxPlaylist = 2 << 20
	// maxPieces is far more pieces than a song has: over 27 hours of
	// SoundCloud's, the header piece included.
	maxPieces = 10000
	// maxLink and maxLinks are far longer than a piece's link, signed ones
	// included, and than all of a playlist's links together.
	maxLink  = 16 << 10
	maxLinks = 16 << 20
	// pieceTimeout is how long one piece or playlist may take.
	pieceTimeout = 30 * time.Second
)

var (
	// ErrNotSimple is returned by FetchHLS for playlists it leaves to ffmpeg:
	// live ones, encrypted ones, and ones made of byte ranges.
	ErrNotSimple = errors.New("not a finished, plain playlist")
	// ErrLive is returned by FetchHLS for live playlists (no #EXT-X-ENDLIST).
	// It wraps ErrNotSimple so callers checking ErrNotSimple keep working.
	ErrLive = fmt.Errorf("%w: live", ErrNotSimple)
	// ErrTooBig is returned for a playlist or piece far bigger than any
	// song's, which isn't left to ffmpeg either.
	ErrTooBig = errors.New("too big for a song")
)

// FetchHLS downloads the pieces of a finished HLS playlist at src, the way
// SoundCloud sends songs, and passes them on as one stream. ffmpeg, started
// while the song was looked up, can then read it from Feed instead of
// starting late to read the playlist itself: about half a second sooner.
// It returns ErrNotSimple for playlists it leaves to Open, along with the
// effective Source (refreshed if the initial playlist link had expired). The
// playlist is read with ctx; the pieces download with life until they finish,
// life is done, or the reader is closed.
func FetchHLS(ctx, life context.Context, client *http.Client, src Source) (io.ReadCloser, Source, error) {
	rc, eff, _, err := FetchHLSAt(ctx, life, client, src, 0)
	return rc, eff, err
}

// FetchHLSAt is FetchHLS starting at offset at within the playlist: when at > 0
// and #EXTINF durations are present, it skips whole segments ending before at
// (keeping the governing #EXT-X-MAP init segment) and returns the intra-segment
// remainder for ffmpeg to trim. If at lands at or past the playlist's total
// duration, it returns ErrPastEnd.
func FetchHLSAt(ctx, life context.Context, client *http.Client, src Source, at time.Duration) (io.ReadCloser, Source, time.Duration, error) {
	if at < 0 {
		at = 0
	}
	refreshes := 0
	pl, err := hlsPieces(ctx, client, src, variantKey{})
	if err != nil && expired(err) && src.Refresh != nil {
		refreshes++
		fresh, rerr := src.Refresh(ctx)
		if rerr != nil {
			return nil, src, 0, fmt.Errorf("refresh link: %w", rerr)
		}
		if !fresh.Playlist && fresh.URL != "" {
			// Before any bytes have been delivered, a refresh to progressive
			// audio can be downloaded directly with Fetch (from byte 0, so
			// ffmpeg trims the full at offset).
			fresh.Refresh = src.Refresh
			fresh.Ahead = src.Ahead
			return fetchWithBudget(life, client, fresh, refreshes), fresh, at, nil
		}
		if fresh.Playlist && fresh.URL != "" && (fresh.URL != src.URL || !equalHeader(fresh.Header, src.Header)) {
			fresh.Refresh = src.Refresh
			fresh.Ahead = src.Ahead
			src = fresh
			pl, err = hlsPieces(ctx, client, src, variantKey{})
		}
	}
	if err != nil {
		return nil, src, 0, err
	}
	initIdx, startIdx, rem := -1, 0, at
	if at > 0 {
		var pastEnd bool
		initIdx, startIdx, rem, pastEnd = skipHLS(pl, at)
		if pastEnd {
			return nil, src, 0, ErrPastEnd
		}
	}
	f, life := newFetcher(life, src.Ahead)
	go func() {
		f.end(getPieces(life, client, src, pl, initIdx, startIdx, refreshes, func(s []byte) error { return f.writeSlab(s, nil) }))
	}()
	return f, src, rem, nil
}

// skipHLS locates the piece in pl containing offset at using #EXTINF durations.
// If durations are absent, incomplete, or malformed, it falls back to starting
// at piece 0 with the full offset as remainder.
func skipHLS(pl playlistInfo, at time.Duration) (initIdx, startIdx int, rem time.Duration, pastEnd bool) {
	if pl.incompleteDur || len(pl.durations) == 0 || len(pl.durations) != len(pl.pieces)-len(pl.maps) {
		return -1, 0, at, false
	}
	m, d := 0, 0
	lastMap := -1
	var elapsed time.Duration
	for i := range pl.pieces {
		if m < len(pl.maps) && pl.maps[m].index == i {
			lastMap = i
			m++
			continue
		}
		sec, err := strconv.ParseFloat(pl.durations[d], 64)
		if err != nil || sec < 0 || math.IsNaN(sec) || math.IsInf(sec, 0) {
			return -1, 0, at, false
		}
		segDur := time.Duration(sec * float64(time.Second))
		d++
		if elapsed+segDur > at {
			return lastMap, i, at - elapsed, false
		}
		elapsed += segDur
	}
	return -1, 0, 0, true
}

// variantKey identifies a chosen master-playlist rendition across refreshes
// without depending on rotating signature query parameters.
type variantKey struct {
	path      string
	bandwidth string
	codecs    string
	itag      string
}

func (k variantKey) set() bool {
	return k != (variantKey{})
}

func makeVariantKey(link, streamInf string) variantKey {
	u, err := url.Parse(link)
	var p, itag string
	if err == nil {
		p = u.Path
		itag = u.Query().Get("itag")
	}
	return variantKey{
		path:      p,
		bandwidth: streamAttr(streamInf, "BANDWIDTH"),
		codecs:    streamAttr(streamInf, "CODECS"),
		itag:      itag,
	}
}

// mapRef pins an #EXT-X-MAP initialization segment to both its piece index and
// URL path so a refresh can't move or swap initialization boundaries.
type mapRef struct {
	index int
	path  string
}

// playlistInfo holds a parsed media playlist and continuity metadata checked
// if the playlist has to be refreshed mid-song.
type playlistInfo struct {
	pieces         []string
	mediaSeq       int64
	hasMap         bool
	maps           []mapRef
	variant        variantKey
	targetDuration string
	durations      []string
	incompleteDur  bool // true if any media segment lacked a preceding #EXTINF
}

// hlsPieces reads the playlist at src, following a playlist of playlists to
// its first (or to the variant matching wantVariant on refresh), and returns
// its pieces in playing order: the header piece first, if it has one.
func hlsPieces(ctx context.Context, client *http.Client, src Source, wantVariant variantKey) (playlistInfo, error) {
	link := src.URL
	var chosen variantKey
	for range 2 {
		if len(link) > maxLink {
			return playlistInfo{}, fmt.Errorf("hls: %w: a link of %d bytes", ErrTooBig, len(link))
		}
		// Its links are relative to where it was found in the end, after
		// redirects, as ffmpeg has them.
		body, base, err := getWhole(ctx, client, src.URL, src.Header, link, maxPlaylist)
		if err != nil {
			return playlistInfo{}, err
		}
		pl, variant, vk, err := parsePlaylist(string(body), base, wantVariant)
		if err != nil {
			return playlistInfo{}, err
		}
		if variant == "" {
			pl.variant = chosen
			return pl, nil
		}
		chosen = vk
		link = variant
	}
	return playlistInfo{}, fmt.Errorf("hls: %w: playlists of playlists of playlists", ErrNotSimple)
}

// parsePlaylist returns a media playlist's pieces, or the selected variant of
// a master playlist (matching wantVariant when set, or the first), with
// relative links made whole.
func parsePlaylist(text string, base *url.URL, wantVariant variantKey) (pl playlistInfo, variant string, chosen variantKey, err error) {
	// Every resolved URI (media pieces, init maps, and master variants) counts
	// against the link count and byte budgets.
	size, count := 0, 0
	resolve := func(ref string) (string, error) {
		u, err := base.Parse(strings.TrimSpace(ref))
		if err != nil {
			return "", fmt.Errorf("hls: %w", err)
		}
		link := u.String()
		if len(link) > maxLink {
			return "", fmt.Errorf("hls: %w: a link of %d bytes", ErrTooBig, len(link))
		}
		if size += len(link); size > maxLinks {
			return "", fmt.Errorf("hls: %w: over %d MB of links", ErrTooBig, maxLinks>>20)
		}
		if count++; count > maxPieces {
			return "", fmt.Errorf("hls: %w: over %d pieces", ErrTooBig, maxPieces)
		}
		return link, nil
	}
	add := func(ref string) (string, error) {
		link, err := resolve(ref)
		if err != nil {
			return "", err
		}
		pl.pieces = append(pl.pieces, link)
		return link, nil
	}
	if !strings.HasPrefix(strings.TrimSpace(text), "#EXTM3U") {
		return playlistInfo{}, "", variantKey{}, errors.New("hls: not a playlist")
	}

	// A playlist left to ffmpeg is still read to the end, so the limits hold
	// for it too.
	var notSimple error
	finished, isMaster, expectVariant, sawExtinf := false, false, false, false
	var curStreamInf string
	var firstVariant, matchedVariant string
	var firstKey, matchedKey variantKey
	matches := 0
	for rest := text; rest != ""; {
		var rawLine string
		rawLine, rest, _ = strings.Cut(rest, "\n")
		line := strings.TrimSpace(rawLine)
		switch {
		case line == "":
		case strings.HasPrefix(line, "#EXT-X-STREAM-INF"):
			isMaster, expectVariant, curStreamInf = true, true, line
		case strings.HasPrefix(line, "#EXT-X-ENDLIST"):
			finished = true
		case strings.HasPrefix(line, "#EXT-X-MEDIA-SEQUENCE:"):
			if n, err := strconv.ParseInt(strings.TrimSpace(strings.TrimPrefix(line, "#EXT-X-MEDIA-SEQUENCE:")), 10, 64); err == nil {
				pl.mediaSeq = n
			}
		case strings.HasPrefix(line, "#EXT-X-TARGETDURATION:"):
			pl.targetDuration = strings.TrimSpace(strings.TrimPrefix(line, "#EXT-X-TARGETDURATION:"))
		case strings.HasPrefix(line, "#EXTINF:"):
			dur, _, _ := strings.Cut(strings.TrimPrefix(line, "#EXTINF:"), ",")
			pl.durations = append(pl.durations, strings.TrimSpace(dur))
			sawExtinf = true
		case strings.HasPrefix(line, "#EXT-X-BYTERANGE"):
			notSimple = cmp.Or(notSimple, fmt.Errorf("hls: %w: byte ranges", ErrNotSimple))
		case strings.HasPrefix(line, "#EXT-X-KEY") && !strings.Contains(line, "METHOD=NONE"):
			notSimple = cmp.Or(notSimple, fmt.Errorf("hls: %w: encrypted", ErrNotSimple))
		case strings.HasPrefix(line, "#EXT-X-MAP:"):
			pl.hasMap = true
			ref, ok := attribute(line, "URI")
			if !ok || strings.Contains(line, "BYTERANGE=") {
				notSimple = cmp.Or(notSimple, fmt.Errorf("hls: %w: header piece %q", ErrNotSimple, line))
			}
			if !ok {
				continue
			}
			// Counted even when it's left to ffmpeg, so the limits hold.
			idx := len(pl.pieces)
			link, err := add(ref)
			if err != nil {
				return playlistInfo{}, "", variantKey{}, err
			}
			pl.maps = append(pl.maps, mapRef{index: idx, path: urlPath(link)})
		case strings.HasPrefix(line, "#"):
		case expectVariant:
			expectVariant = false
			link, err := resolve(line)
			if err != nil {
				return playlistInfo{}, "", variantKey{}, err
			}
			vk := makeVariantKey(link, curStreamInf)
			if firstVariant == "" {
				firstVariant, firstKey = link, vk
			}
			if wantVariant.set() && vk == wantVariant {
				matches++
				if matchedVariant == "" {
					matchedVariant, matchedKey = link, vk
				}
			}
		default:
			if !sawExtinf {
				pl.incompleteDur = true
			}
			sawExtinf = false
			if _, err := add(line); err != nil {
				return playlistInfo{}, "", variantKey{}, err
			}
		}
	}
	if isMaster {
		if wantVariant.set() {
			if matches != 1 {
				return playlistInfo{}, "", variantKey{}, fmt.Errorf("hls: %w: variant %q matched %d entries after refresh", errChanged, wantVariant.path, matches)
			}
			return playlistInfo{}, matchedVariant, matchedKey, nil
		}
		if firstVariant != "" {
			return playlistInfo{}, firstVariant, firstKey, nil
		}
	}
	switch {
	case !finished:
		return playlistInfo{}, "", variantKey{}, fmt.Errorf("hls: %w", ErrLive)
	case notSimple != nil:
		return playlistInfo{}, "", variantKey{}, notSimple
	case len(pl.pieces) == 0:
		return playlistInfo{}, "", variantKey{}, errors.New("hls: an empty playlist")
	}
	return pl, "", variantKey{}, nil
}

// samePlaylist checks that a refreshed playlist represents the same rendition
// and segment alignment before resuming from piece i.
func samePlaylist(old, fresh playlistInfo) bool {
	if len(fresh.pieces) != len(old.pieces) ||
		fresh.mediaSeq != old.mediaSeq ||
		fresh.hasMap != old.hasMap ||
		!slices.Equal(fresh.maps, old.maps) ||
		fresh.variant != old.variant ||
		fresh.targetDuration != old.targetDuration ||
		!slices.Equal(fresh.durations, old.durations) {
		return false
	}
	for k := range old.pieces {
		e1, e2 := pieceExt(old.pieces[k]), pieceExt(fresh.pieces[k])
		if e1 != "" && e2 != "" && e1 != e2 {
			return false
		}
	}
	return true
}

func urlPath(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Path
}

func pieceExt(raw string) string {
	return strings.ToLower(path.Ext(urlPath(raw)))
}

// streamAttr reads a named attribute from an HLS tag's attribute list,
// supporting both quoted values (CODECS="...") and unquoted ones (BANDWIDTH=...).
func streamAttr(line, name string) string {
	_, rest, ok := strings.Cut(line, ":")
	if !ok {
		return ""
	}
	for rest != "" {
		k, after, ok := strings.Cut(rest, "=")
		if !ok {
			return ""
		}
		var v string
		if strings.HasPrefix(after, `"`) {
			after = after[1:]
			var closed bool
			v, rest, closed = strings.Cut(after, `"`)
			if !closed {
				return ""
			}
			rest = strings.TrimPrefix(rest, ",")
		} else {
			v, rest, _ = strings.Cut(after, ",")
		}
		if strings.TrimSpace(k) == name {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// attribute reads a quoted attribute like URI="..." from a playlist tag.
func attribute(line, name string) (string, bool) {
	_, after, ok := strings.Cut(line, name+`="`)
	if !ok {
		return "", false
	}
	value, _, ok := strings.Cut(after, `"`)
	return value, ok
}

// getPieces downloads pl's pieces from startIdx (preceded by initIdx when
// >= 0), piecesAhead at a time, directly into pooled slabs and moves them to
// writeSlab in order without copying. When a piece fails because its signed
// link expired and src.Refresh is set, it fetches a fresh playlist and
// continues from the same piece.
func getPieces(ctx context.Context, client *http.Client, src Source, pl playlistInfo, initIdx, startIdx, refreshes int, writeSlab func([]byte) error) error {
	type got struct {
		parts [][]byte
		err   error
	}
	releaseParts := func(parts [][]byte) {
		for _, p := range parts {
			slabs.Put((*[chunk]byte)(p[:chunk]))
		}
	}
	hasInit := startIdx > 0 && initIdx >= 0
	total := len(pl.pieces) - startIdx
	if hasInit {
		total++
	}
	pieceAt := func(k int) int {
		if hasInit {
			if k == 0 {
				return initIdx
			}
			return startIdx + k - 1
		}
		return startIdx + k
	}
	var batchCtx context.Context
	var cancelBatch context.CancelFunc
	orig := parseOrigin(src.URL)
	safeHeader := stripSensitiveHeaders(src.Header)
	// Step k's answer comes in results[k%piecesAhead], which is free again
	// once step k-piecesAhead is written.
	results := make([]chan got, piecesAhead)
	// drainAbandoned releases slabs from any unconsumed lookahead results before
	// replacing or tearing down a batch so pooled 64 KiB slabs aren't abandoned to GC.
	drainAbandoned := func() {
		for idx, ch := range results {
			if ch == nil {
				continue
			}
			select {
			case r := <-ch:
				releaseParts(r.parts)
			default:
			}
			results[idx] = nil
		}
	}
	start := func(k int) {
		// Unbuffered handoff so a worker blocked on send observes bctx.Done()
		// and releases its slabs immediately instead of parking them in a
		// discarded buffered channel.
		answer := make(chan got)
		results[k%piecesAhead] = answer
		link, header, safe, o, bctx := pl.pieces[pieceAt(k)], src.Header, safeHeader, orig, batchCtx
		go func() {
			parts, err := getWholeSlabs(bctx, client, o, header, safe, link, maxPiece)
			if err == nil && bctx.Err() != nil {
				releaseParts(parts)
				return
			}
			select {
			case answer <- got{parts, err}:
			case <-bctx.Done():
				releaseParts(parts)
			}
		}()
	}
	startBatch := func(from int) {
		if cancelBatch != nil {
			cancelBatch()
			drainAbandoned()
		}
		batchCtx, cancelBatch = context.WithCancel(ctx)
		for j := from; j < min(from+piecesAhead, total); j++ {
			start(j)
		}
	}
	defer func() {
		if cancelBatch != nil {
			cancelBatch()
			drainAbandoned()
		}
	}()

	startBatch(0)
	refreshedAt := -1
	for k := 0; k < total; {
		var r got
		select {
		case r = <-results[k%piecesAhead]:
			results[k%piecesAhead] = nil
		case <-ctx.Done():
			return ctx.Err()
		}
		if r.err != nil {
			releaseParts(r.parts)
			if expired(r.err) && src.Refresh != nil && refreshes < maxRefreshes && refreshedAt != k {
				refreshedAt = k
				refreshes++
				cancelBatch()
				fresh, err := src.Refresh(ctx)
				if err != nil {
					return fmt.Errorf("refresh link: %w", err)
				}
				if !fresh.Playlist || fresh.URL == "" {
					return r.err
				}
				freshPL, err := hlsPieces(ctx, client, fresh, pl.variant)
				if err != nil {
					return fmt.Errorf("refresh playlist: %w", err)
				}
				if !samePlaylist(pl, freshPL) {
					return fmt.Errorf("hls: %w: refreshed playlist changed", errChanged)
				}
				pi := pieceAt(k)
				if freshPL.pieces[pi] == pl.pieces[pi] && equalHeader(fresh.Header, src.Header) {
					return r.err
				}
				fresh.Refresh = src.Refresh
				src, pl = fresh, freshPL
				orig = parseOrigin(src.URL)
				safeHeader = stripSensitiveHeaders(src.Header)
				startBatch(k)
				continue
			}
			return r.err
		}
		for j, part := range r.parts {
			if err := writeSlab(part); err != nil {
				releaseParts(r.parts[j+1:])
				return err
			}
		}
		if next := k + piecesAhead; next < total {
			start(next)
		}
		k++
	}
	return nil
}

// getWholeSlabs downloads one HLS segment of at most limit bytes directly into
// pooled 64 KiB slabs so getPieces can move them into fetcher without copying.
func getWholeSlabs(ctx context.Context, client *http.Client, orig urlOrigin, header, safeHeader http.Header, link string, limit int64) ([][]byte, error) {
	var parts [][]byte
	release := func() {
		for _, p := range parts {
			slabs.Put((*[chunk]byte)(p[:chunk]))
		}
		parts = nil
	}
	err := retry(ctx, func() error {
		release()
		ctx, cancel := context.WithTimeout(ctx, pieceTimeout)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, link, nil)
		if err != nil {
			return err
		}
		if header != nil {
			req.Header = selectHeaders(orig, link, header, safeHeader)
		}
		resp, err := client.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return &statusError{resp.StatusCode}
		}
		if resp.ContentLength > limit {
			return fmt.Errorf("hls: %w: %d bytes", ErrTooBig, resp.ContentLength)
		}
		var total int64
		for {
			rem := limit + 1 - total
			want := chunk
			if rem < int64(want) {
				want = int(rem)
			}
			buf := slabs.Get().(*[chunk]byte)
			n, rerr := io.ReadFull(resp.Body, buf[:want])
			if n > 0 {
				total += int64(n)
				if total > limit {
					slabs.Put(buf)
					release()
					return fmt.Errorf("hls: %w: over %d bytes", ErrTooBig, limit)
				}
				parts = append(parts, buf[:n])
			} else {
				slabs.Put(buf)
			}
			if rerr == io.EOF || rerr == io.ErrUnexpectedEOF {
				return nil
			}
			if rerr != nil {
				release()
				return rerr
			}
		}
	})
	if err != nil {
		release()
		return nil, err
	}
	return parts, nil
}

// getWhole downloads one piece or playlist of at most limit bytes, trying
// again a few times. Sensitive headers (Authorization, Cookie, API keys) are
// sent only when link matches origin's scheme and host. It also returns where
// the answer came from, after any redirects.
func getWhole(ctx context.Context, client *http.Client, origin string, header http.Header, link string, limit int64) ([]byte, *url.URL, error) {
	orig := parseOrigin(origin)
	safeHeader := stripSensitiveHeaders(header)
	var data []byte
	var from *url.URL
	err := retry(ctx, func() error {
		ctx, cancel := context.WithTimeout(ctx, pieceTimeout)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, link, nil)
		if err != nil {
			return err
		}
		if header != nil {
			req.Header = selectHeaders(orig, link, header, safeHeader)
		}
		resp, err := client.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return &statusError{resp.StatusCode}
		}
		// net/http's transport says which request it answered; others may not.
		from = req.URL
		if resp.Request != nil {
			from = resp.Request.URL
		}
		switch n := resp.ContentLength; {
		case n > limit:
			return fmt.Errorf("hls: %w: %d bytes", ErrTooBig, n)
		case n >= 0:
			// In one go, instead of growing to fit.
			data = make([]byte, n)
			_, err = io.ReadFull(resp.Body, data)
			return err
		}
		data, err = io.ReadAll(io.LimitReader(resp.Body, limit+1))
		if err == nil && int64(len(data)) > limit {
			return fmt.Errorf("hls: %w: over %d bytes", ErrTooBig, limit)
		}
		return err
	})
	return data, from, err
}

type urlOrigin struct {
	scheme string
	host   string
}

func parseOrigin(raw string) urlOrigin {
	if raw == "" {
		return urlOrigin{}
	}
	u, err := url.Parse(raw)
	if err != nil {
		return urlOrigin{}
	}
	return urlOrigin{scheme: strings.ToLower(u.Scheme), host: normHost(u)}
}

func stripSensitiveHeaders(header http.Header) http.Header {
	if len(header) == 0 {
		return nil
	}
	hasSensitive := false
	for k := range header {
		if isSensitiveHeader(k) {
			hasSensitive = true
			break
		}
	}
	if !hasSensitive {
		return header
	}
	safe := make(http.Header, len(header))
	for k, vs := range header {
		if !isSensitiveHeader(k) {
			safe[k] = vs
		}
	}
	return safe
}

func isSensitiveHeader(k string) bool {
	switch strings.ToLower(k) {
	case "authorization", "cookie", "proxy-authorization", "x-api-key", "api-key", "x-auth-token":
		return true
	}
	return false
}

func selectHeaders(orig urlOrigin, target string, header, safeHeader http.Header) http.Header {
	if len(safeHeader) == len(header) || (orig.host != "" && parseOrigin(target) == orig) {
		return header.Clone()
	}
	return safeHeader.Clone()
}

func normHost(u *url.URL) string {
	h := strings.ToLower(u.Hostname())
	p := u.Port()
	if (strings.EqualFold(u.Scheme, "http") && p == "80") || (strings.EqualFold(u.Scheme, "https") && p == "443") {
		p = ""
	}
	if p == "" {
		return h
	}
	return h + ":" + p
}
