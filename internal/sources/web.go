package sources

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
)

// maxPage is far more than any page or answer the sites send about one song.
const maxPage = 4 << 20

// host is a link's host in lower case, without "www.", or empty if it isn't
// a link. Fast-paths lowercase ASCII URLs with zero allocations.
func host(link string) string {
	link = strings.TrimSpace(link)
	i := strings.Index(link, "://")
	if i < 1 {
		return ""
	}
	for j := range i {
		b := link[j]
		letter := (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
		if j == 0 && !letter {
			return ""
		}
		if !letter && !(b >= '0' && b <= '9') && b != '+' && b != '-' && b != '.' {
			return ""
		}
	}
	rest := link[i+3:]
	if end := strings.IndexAny(rest, "/?#"); end >= 0 {
		rest = rest[:end]
	}
	for j := range len(rest) {
		if rest[j] <= ' ' || rest[j] == 0x7f {
			return ""
		}
	}
	if at := strings.LastIndexByte(rest, '@'); at >= 0 {
		rest = rest[at+1:]
	}
	if strings.HasPrefix(rest, "[") {
		end := strings.IndexByte(rest, ']')
		if end <= 0 {
			return ""
		}
		rest = rest[1:end]
	} else if col := strings.IndexByte(rest, ':'); col >= 0 {
		rest = rest[:col]
	}
	hasUpper := false
	for j := range len(rest) {
		if rest[j] >= 'A' && rest[j] <= 'Z' {
			hasUpper = true
			break
		}
	}
	if hasUpper {
		rest = strings.ToLower(rest)
	}
	return strings.TrimPrefix(rest, "www.")
}

// followShort turns a short share link into the link it stands for, by
// reading where it redirects to without following it: the page it leads to
// isn't needed.
func followShort(ctx context.Context, client *http.Client, link string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSpace(link), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", browserAgent)
	only := *client
	only.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := only.Do(req)
	if err != nil {
		return "", fmt.Errorf("short link: %w", err)
	}
	resp.Body.Close()
	to, err := resp.Location()
	if err != nil {
		return "", fmt.Errorf("short link: %s", resp.Status)
	}
	return to.String(), nil
}

// getPage asks for target as a browser would, and returns the answer and its
// status.
func getPage(ctx context.Context, client *http.Client, target string) ([]byte, int, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("User-Agent", browserAgent)
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxPage))
	return body, resp.StatusCode, err
}

// logger is l, or slog's default logger when l is nil.
func logger(l *slog.Logger) *slog.Logger {
	if l == nil {
		return slog.Default()
	}
	return l
}
