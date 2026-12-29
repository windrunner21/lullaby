package audio

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/windrunner21/lullaby/internal/netguard"
)

const (
	liveHLSMinPoll = time.Second
	liveHLSMaxPoll = 5 * time.Second
	// liveHLSStartTail is how many trailing segments of a live playlist to
	// start from so playback joins close to the live edge.
	liveHLSStartTail = 2
	// liveHLSSeenCap bounds the ring of recently played segment URLs when a
	// server does not advance #EXT-X-MEDIA-SEQUENCE reliably.
	liveHLSSeenCap = 64
)

type liveHLSSegment struct {
	seq    int64
	uri    string
	mapURI string
}

type liveHLSPlaylist struct {
	mediaURL   string
	targetDur  time.Duration
	mediaSeq   int64
	hasSeq     bool
	finished   bool
	segments   []liveHLSSegment
	notSimple  error
	variantKey variantKey
}

// FetchLiveHLS streams a live HLS playlist in Go through client (preserving
// netguard SSRF protection and origin-scoped sensitive headers on every
// playlist refresh and segment download), piping segments into a capped
// live fetcher for ffmpeg.
//
// Encrypted or byte-range live playlists return ErrNotSimple along with a
// header-sanitized Source for ffmpeg fallback. Brief playlist/segment outages
// retry with backoff up to liveReconnectBudget instead of ending with silent EOF.
func FetchLiveHLS(wait, life context.Context, client *http.Client, src Source) (io.ReadCloser, Source, error) {
	return fetchLiveHLS(wait, life, liveHTTPClient(client, src.URL, false), src, "")
}

func fetchLiveHLS(wait, life context.Context, liveClient *http.Client, src Source, initialBody string) (io.ReadCloser, Source, error) {
	if err := wait.Err(); err != nil {
		return nil, src, err
	}
	origOrigin := parseOrigin(src.URL)
	safeHeader := stripSensitiveHeaders(src.Header)

	var (
		pl  liveHLSPlaylist
		err error
	)
	if initialBody != "" {
		pl, err = parseOrFollowLiveHLS(wait, liveClient, src.URL, src.Header, initialBody)
	} else {
		pl, err = fetchLiveHLSPlaylist(wait, liveClient, src.URL, src.URL, src.Header, variantKey{})
	}
	if err != nil {
		safeEff := src
		safeEff.Playlist = true
		safeEff.Live = true
		safeEff.Header = selectHeaders(origOrigin, src.URL, src.Header, safeHeader)
		if pl.mediaURL != "" {
			safeEff.URL = pl.mediaURL
			safeEff.Header = selectHeaders(origOrigin, pl.mediaURL, src.Header, safeHeader)
		}
		return nil, safeEff, err
	}

	eff := src
	eff.URL = pl.mediaURL
	eff.Playlist = true
	eff.Live = true
	eff.Header = selectHeaders(origOrigin, pl.mediaURL, src.Header, safeHeader)

	limit := src.Ahead
	if limit <= 0 || limit > liveAhead {
		limit = liveAhead
	}
	f, streamCtx := newCappedFetcher(life, limit)
	go func() {
		p := &liveHLSPump{
			client:     liveClient,
			masterURL:  src.URL,
			mediaURL:   pl.mediaURL,
			variantKey: pl.variantKey,
			origOrigin: origOrigin,
			header:     src.Header,
			safeHeader: safeHeader,
			writeSlab:  func(s []byte) error { return f.writeSlab(s, nil) },
		}
		f.end(p.run(streamCtx, pl))
	}()
	return f, eff, nil
}

// parseOrFollowLiveHLS parses an already-downloaded playlist body at rawURL,
// following a master playlist's variant if needed without re-fetching rawURL.
func parseOrFollowLiveHLS(ctx context.Context, client *http.Client, rawURL string, header http.Header, body string) (liveHLSPlaylist, error) {
	base, err := url.Parse(rawURL)
	if err != nil {
		return liveHLSPlaylist{}, err
	}
	pl, variant, vk, err := parseLiveHLS(body, base, variantKey{})
	if err != nil {
		return pl, err
	}
	if variant == "" {
		pl.mediaURL = base.String()
		return pl, nil
	}
	// Master playlist: fetch the selected media variant once.
	nextBody, nextBase, err := getWhole(ctx, client, rawURL, header, variant, maxPlaylist)
	if err != nil {
		return liveHLSPlaylist{}, err
	}
	pl, nested, _, err := parseLiveHLS(string(nextBody), nextBase, vk)
	if err != nil {
		return pl, err
	}
	if nested != "" {
		return liveHLSPlaylist{}, fmt.Errorf("live hls: %w: nested master playlists", ErrNotSimple)
	}
	pl.mediaURL = nextBase.String()
	pl.variantKey = vk
	return pl, nil
}

// fetchLiveHLSPlaylist fetches rawURL, resolving a master playlist to its
// media variant if needed, and parses it for live streaming. originURL is the
// original source URL used to scope sensitive headers on cross-origin hosts.
func fetchLiveHLSPlaylist(ctx context.Context, client *http.Client, originURL, rawURL string, header http.Header, wantVariant variantKey) (liveHLSPlaylist, error) {
	link := rawURL
	var chosen variantKey
	for range 2 {
		if len(link) > maxLink {
			return liveHLSPlaylist{}, fmt.Errorf("live hls: %w: a link of %d bytes", ErrTooBig, len(link))
		}
		body, base, err := getWhole(ctx, client, originURL, header, link, maxPlaylist)
		if err != nil {
			return liveHLSPlaylist{}, err
		}
		pl, variant, vk, err := parseLiveHLS(string(body), base, wantVariant)
		if err != nil {
			return pl, err
		}
		if variant == "" {
			pl.mediaURL = base.String()
			pl.variantKey = chosen
			return pl, nil
		}
		chosen = vk
		link = variant
	}
	return liveHLSPlaylist{}, fmt.Errorf("live hls: %w: nested master playlists", ErrNotSimple)
}

func parseLiveHLS(text string, base *url.URL, wantVariant variantKey) (pl liveHLSPlaylist, variant string, chosen variantKey, err error) {
	if !strings.HasPrefix(strings.TrimSpace(text), "#EXTM3U") {
		return pl, "", variantKey{}, fmt.Errorf("live hls: %w: not an HLS playlist", ErrNotAudio)
	}
	size, count := 0, 0
	resolve := func(ref string) (string, error) {
		u, err := base.Parse(strings.TrimSpace(ref))
		if err != nil {
			return "", fmt.Errorf("live hls: %w", err)
		}
		if !strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https") {
			return "", fmt.Errorf("live hls: %w: unsupported scheme %q", ErrNotAudio, u.Scheme)
		}
		link := u.String()
		if len(link) > maxLink {
			return "", fmt.Errorf("live hls: %w: a link of %d bytes", ErrTooBig, len(link))
		}
		if size += len(link); size > maxLinks {
			return "", fmt.Errorf("live hls: %w: over %d MB of links", ErrTooBig, maxLinks>>20)
		}
		if count++; count > maxPieces {
			return "", fmt.Errorf("live hls: %w: over %d pieces", ErrTooBig, maxPieces)
		}
		return link, nil
	}

	var (
		isMaster, expectVariant    bool
		curStreamInf               string
		firstVariant, matchVariant string
		firstKey, matchKey         variantKey
		curMap                     string
		seqOffset                  int64
	)
	for rest := text; rest != ""; {
		var rawLine string
		rawLine, rest, _ = strings.Cut(rest, "\n")
		line := strings.TrimSpace(rawLine)
		switch {
		case line == "":
		case strings.HasPrefix(line, "#EXT-X-STREAM-INF"):
			isMaster, expectVariant, curStreamInf = true, true, line
		case strings.HasPrefix(line, "#EXT-X-ENDLIST"):
			pl.finished = true
		case strings.HasPrefix(line, "#EXT-X-MEDIA-SEQUENCE:"):
			if n, err := strconv.ParseInt(strings.TrimSpace(strings.TrimPrefix(line, "#EXT-X-MEDIA-SEQUENCE:")), 10, 64); err == nil {
				pl.mediaSeq = n
				pl.hasSeq = true
			}
		case strings.HasPrefix(line, "#EXT-X-TARGETDURATION:"):
			if sec, err := strconv.ParseFloat(strings.TrimSpace(strings.TrimPrefix(line, "#EXT-X-TARGETDURATION:")), 64); err == nil && sec > 0 {
				pl.targetDur = time.Duration(sec * float64(time.Second))
			}
		case strings.HasPrefix(line, "#EXT-X-BYTERANGE"):
			if pl.notSimple == nil {
				pl.notSimple = fmt.Errorf("live hls: %w: byte ranges", ErrNotSimple)
			}
		case strings.HasPrefix(line, "#EXT-X-KEY") && !strings.Contains(line, "METHOD=NONE"):
			if pl.notSimple == nil {
				pl.notSimple = fmt.Errorf("live hls: %w: encrypted", ErrNotSimple)
			}
		case strings.HasPrefix(line, "#EXT-X-MAP:"):
			ref, ok := attribute(line, "URI")
			if !ok || strings.Contains(line, "BYTERANGE=") {
				if pl.notSimple == nil {
					pl.notSimple = fmt.Errorf("live hls: %w: map byte range", ErrNotSimple)
				}
				continue
			}
			link, err := resolve(ref)
			if err != nil {
				return pl, "", variantKey{}, err
			}
			curMap = link
		case strings.HasPrefix(line, "#"):
		case expectVariant:
			expectVariant = false
			link, err := resolve(line)
			if err != nil {
				return pl, "", variantKey{}, err
			}
			vk := makeVariantKey(link, curStreamInf)
			if firstVariant == "" {
				firstVariant, firstKey = link, vk
			}
			if wantVariant.set() && vk == wantVariant && matchVariant == "" {
				matchVariant, matchKey = link, vk
			}
		default:
			link, err := resolve(line)
			if err != nil {
				return pl, "", variantKey{}, err
			}
			pl.segments = append(pl.segments, liveHLSSegment{
				seq:    pl.mediaSeq + seqOffset,
				uri:    link,
				mapURI: curMap,
			})
			seqOffset++
		}
	}
	if isMaster {
		if matchVariant != "" {
			return pl, matchVariant, matchKey, nil
		}
		if firstVariant != "" {
			return pl, firstVariant, firstKey, nil
		}
		return pl, "", variantKey{}, fmt.Errorf("live hls: %w: empty master playlist", ErrNotAudio)
	}
	if pl.notSimple != nil {
		pl.mediaURL = base.String()
		return pl, "", variantKey{}, pl.notSimple
	}
	if len(pl.segments) == 0 {
		return pl, "", variantKey{}, fmt.Errorf("live hls: %w: empty playlist", ErrNotAudio)
	}
	return pl, "", variantKey{}, nil
}

type liveHLSPump struct {
	client     *http.Client
	masterURL  string
	mediaURL   string
	variantKey variantKey
	origOrigin urlOrigin
	header     http.Header
	safeHeader http.Header
	writeSlab  func([]byte) error
}

func (p *liveHLSPump) run(ctx context.Context, pl liveHLSPlaylist) error {
	var (
		lastSeq     int64 = -1
		hasLastSeq  bool
		lastMapURI  string
		seenOrder   []string
		seenSet     = make(map[string]bool)
		outageStart time.Time
		attempt     int
	)
	rememberURI := func(u string) {
		if seenSet[u] {
			return
		}
		if len(seenOrder) >= liveHLSSeenCap {
			delete(seenSet, seenOrder[0])
			seenOrder = seenOrder[1:]
		}
		seenOrder = append(seenOrder, u)
		seenSet[u] = true
	}

	// Join near the live edge on the initial playlist.
	start := max(len(pl.segments)-liveHLSStartTail, 0)
	firstPass := true

	for {
		var toPlay []liveHLSSegment
		if firstPass {
			toPlay = pl.segments[start:]
			firstPass = false
		} else {
			for _, seg := range pl.segments {
				if pl.hasSeq && hasLastSeq {
					if seg.seq <= lastSeq {
						continue
					}
				} else if seenSet[seg.uri] {
					continue
				}
				toPlay = append(toPlay, seg)
			}
		}

		delivered := false
		for _, seg := range toPlay {
			if seg.mapURI != "" && seg.mapURI != lastMapURI {
				if err := p.fetchAndWrite(ctx, seg.mapURI); err != nil {
					if ctx.Err() != nil {
						return ctx.Err()
					}
					if errors.Is(err, netguard.ErrPrivate) || errors.Is(err, ErrTooBig) {
						return err
					}
					// Treat transient map fetch failure as part of the outage budget.
					break
				}
				lastMapURI = seg.mapURI
			}
			if err := p.fetchAndWrite(ctx, seg.uri); err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if errors.Is(err, netguard.ErrPrivate) || errors.Is(err, ErrTooBig) {
					return err
				}
				if outageStart.IsZero() {
					outageStart = time.Now()
				}
				break
			}
			delivered = true
			outageStart = time.Time{}
			attempt = 0
			if pl.hasSeq {
				lastSeq = seg.seq
				hasLastSeq = true
			}
			rememberURI(seg.uri)
		}

		if pl.finished && (delivered || len(toPlay) == 0) {
			return nil
		}

		// Determine wait before next playlist poll.
		var waitFor time.Duration
		if delivered {
			waitFor = clampPoll(pl.targetDur / 2)
		} else {
			if outageStart.IsZero() {
				outageStart = time.Now()
			}
			if time.Since(outageStart) >= liveReconnectBudget {
				return fmt.Errorf("live hls: %w", io.ErrUnexpectedEOF)
			}
			base := liveBackoffs[min(attempt, len(liveBackoffs)-1)]
			attempt++
			waitFor = jitterDuration(base)
			if rem := liveReconnectBudget - time.Since(outageStart); rem < waitFor {
				waitFor = max(rem, 0)
			}
		}

		timer := time.NewTimer(waitFor)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		}

		// Refresh media playlist; if that fails, try re-resolving from masterURL
		// (in case a rotating CDN token expired on the media variant).
		nextPL, err := fetchLiveHLSPlaylist(ctx, p.client, p.masterURL, p.mediaURL, p.header, p.variantKey)
		if err != nil && p.masterURL != p.mediaURL && ctx.Err() == nil && !errors.Is(err, netguard.ErrPrivate) {
			if fromMaster, merr := fetchLiveHLSPlaylist(ctx, p.client, p.masterURL, p.masterURL, p.header, p.variantKey); merr == nil {
				nextPL, err = fromMaster, nil
				p.mediaURL = fromMaster.mediaURL
			}
		}
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if errors.Is(err, netguard.ErrPrivate) || errors.Is(err, ErrTooBig) {
				return err
			}
			if outageStart.IsZero() {
				outageStart = time.Now()
			}
			if time.Since(outageStart) >= liveReconnectBudget {
				return err
			}
			continue
		}
		pl = nextPL
	}
}

func (p *liveHLSPump) fetchAndWrite(ctx context.Context, link string) error {
	parts, err := getWholeSlabs(ctx, p.client, p.origOrigin, p.header, p.safeHeader, link, maxPiece)
	if err != nil {
		return err
	}
	for i, part := range parts {
		if err := p.writeSlab(part); err != nil {
			for _, rem := range parts[i+1:] {
				slabs.Put((*[chunk]byte)(rem[:chunk]))
			}
			return err
		}
	}
	return nil
}

func clampPoll(d time.Duration) time.Duration {
	if d <= 0 {
		return 2 * time.Second
	}
	return min(max(d, liveHLSMinPoll), liveHLSMaxPoll)
}
