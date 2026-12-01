package update

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// Network errors callers can test with errors.Is.
var (
	ErrRateLimited   = errors.New("GitHub rate limit exceeded")
	ErrUnavailable   = errors.New("GitHub is unavailable")
	ErrStalled       = errors.New("download stalled")
	ErrURLNotAllowed = errors.New("refusing to download from an unexpected location")
)

// urlPolicy maps an allowed host (lower case, with ":port" only when it is
// not 443) to the path prefix URLs on it must have ("" = any path).
type urlPolicy map[string]string

// githubPolicy allows the GitHub API for this repository, release
// downloads of this repository, and the hosts GitHub redirects release
// downloads to (their paths are opaque, signed URLs).
var githubPolicy = urlPolicy{
	"api.github.com":                       "/repos/" + Repo + "/",
	"github.com":                           "/" + Repo + "/",
	"objects.githubusercontent.com":        "",
	"release-assets.githubusercontent.com": "",
}

// check accepts only HTTPS URLs on an allowed host and path.
func (p urlPolicy) check(u *url.URL) error {
	if u.Scheme != "https" {
		return fmt.Errorf("refusing non-HTTPS URL %q", truncate(u.Redacted(), maxURLInMessage))
	}
	host := strings.ToLower(u.Hostname())
	if port := u.Port(); port != "" && port != "443" {
		host = net.JoinHostPort(host, port)
	}
	prefix, ok := p[host]
	if !ok || u.User != nil {
		return fmt.Errorf("%w: %s", ErrURLNotAllowed, truncate(u.Redacted(), maxURLInMessage))
	}
	if prefix == "" {
		return nil
	}
	// Clean so "/repos/<repo>/../other" cannot pass the prefix test; the
	// owner and repository names are case-insensitive on GitHub.
	clean := path.Clean(u.EscapedPath())
	if clean != u.EscapedPath() || !strings.HasPrefix(strings.ToLower(clean), strings.ToLower(prefix)) {
		return fmt.Errorf("%w: %s", ErrURLNotAllowed, truncate(u.Redacted(), maxURLInMessage))
	}
	return nil
}

// checkRedirect applies the URL policy to every redirect hop.
func (u *Client) checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= maxRedirects {
		return errors.New("too many redirects")
	}
	return u.policy.check(req.URL)
}

// newTransport is http.DefaultTransport with bounded handshake and
// response-header waits.
func newTransport() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.TLSHandshakeTimeout = tlsHandshakeTimeout
	t.ResponseHeaderTimeout = responseHeaderTimeout
	return t
}

// get fetches an allowed HTTPS URL with a size cap. The request fails if
// no data arrives for u.stallTimeout, besides the deadline of ctx.
func (u *Client) get(ctx context.Context, rawURL, accept string, limit int64) ([]byte, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("malformed URL %q", truncate(rawURL, maxURLInMessage))
	}
	if err := u.policy.check(parsed); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var stalled atomic.Bool
	timer := time.AfterFunc(u.stallTimeout, func() {
		stalled.Store(true)
		cancel()
	})
	defer timer.Stop()
	stallErr := func(err error) error {
		if stalled.Load() {
			return fmt.Errorf("%w: no data received for %s; check your connection and try again", ErrStalled, u.stallTimeout)
		}
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, parsed.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", accept)
	req.Header.Set("User-Agent", "oc-profiles/"+u.current)
	if accept == githubJSON {
		req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	}
	resp, err := u.client.Do(req)
	if err != nil {
		return nil, stallErr(err)
	}
	defer resp.Body.Close()
	if err := statusError(resp); err != nil {
		return nil, err
	}
	if resp.ContentLength > limit {
		return nil, fmt.Errorf("response too large (%d bytes, limit %d)", resp.ContentLength, limit)
	}
	body := &progressReader{r: resp.Body, timer: timer, timeout: u.stallTimeout}
	data, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil {
		return nil, stallErr(err)
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("response too large (limit %d bytes)", limit)
	}
	return data, nil
}

// statusError turns a non-200 response into an error with a clear message.
func statusError(resp *http.Response) error {
	switch code := resp.StatusCode; {
	case code == http.StatusOK:
		return nil
	case code == http.StatusNotFound:
		return ErrNotFound
	case code == http.StatusTooManyRequests,
		code == http.StatusForbidden && (resp.Header.Get("X-RateLimit-Remaining") == "0" || resp.Header.Get("Retry-After") != ""):
		return &refusal{ErrRateLimited, fmt.Sprintf("%s (HTTP %d); %s", ErrRateLimited, code, retryHint(resp.Header))}
	case code == http.StatusForbidden:
		// GitHub does not always send rate-limit headers with a 403.
		return fmt.Errorf("GitHub refused the request (HTTP 403); this can be a rate limit, try again later")
	case code >= http.StatusInternalServerError:
		return &refusal{ErrUnavailable, fmt.Sprintf("%s (HTTP %s); try again later", ErrUnavailable, resp.Status)}
	default:
		return fmt.Errorf("unexpected HTTP status %s", resp.Status)
	}
}

// retryHint says when a rate-limited request may be retried, from
// Retry-After (seconds) or X-RateLimit-Reset (Unix time).
func retryHint(h http.Header) string {
	if s, err := strconv.Atoi(h.Get("Retry-After")); err == nil && s >= 0 {
		return fmt.Sprintf("try again in %s", time.Duration(s)*time.Second)
	}
	if s, err := strconv.ParseInt(h.Get("X-RateLimit-Reset"), 10, 64); err == nil && s > 0 {
		return "try again after " + resetTime(s)
	}
	return "try again later"
}

// resetTime formats a rate-limit reset Unix time for messages.
func resetTime(unix int64) string {
	return time.Unix(unix, 0).Local().Format("15:04 MST")
}

// resetter is the part of *time.Timer progressReader uses.
type resetter interface {
	Reset(d time.Duration) bool
}

// progressReader pushes the stall timer back whenever data arrives.
type progressReader struct {
	r       io.Reader
	timer   resetter
	timeout time.Duration
}

func (p *progressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	if n > 0 {
		p.timer.Reset(p.timeout)
	}
	return n, err
}
