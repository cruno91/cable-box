// Package plex is a read-only client for the Plex Media Server HTTP API.
//
// Rules:
//   - Only GET requests. The token goes in the X-Plex-Token header, never in
//     a URL, and Token values print and log as [REDACTED].
//   - Redirects are not followed, so the token is never sent to another host.
//   - Every attempt has its own deadline. Transport errors, 429 and 5xx are
//     retried with exponential backoff and full jitter; other errors are not.
//   - Responses must be JSON and are size-limited.
//   - Library scans check completeness against PMS's totalSize and dedupe by
//     ratingKey. A scan that can't prove completeness returns ErrIncomplete;
//     callers must never tombstone items from such a scan.
package plex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

var (
	ErrUnauthorized = errors.New("plex: unauthorized")
	ErrNotFound     = errors.New("plex: not found")
	ErrBadResponse  = errors.New("plex: bad response")
	ErrIncomplete   = errors.New("plex: incomplete scan")
)

// StatusError is a non-2xx response.
type StatusError struct {
	Code       int
	Path       string
	retryAfter time.Duration
}

func (e *StatusError) Error() string { return fmt.Sprintf("plex: GET %s: HTTP %d", e.Path, e.Code) }

func (e *StatusError) Unwrap() error {
	switch e.Code {
	case http.StatusUnauthorized, http.StatusForbidden:
		return ErrUnauthorized
	case http.StatusNotFound:
		return ErrNotFound
	}
	return nil
}

func (e *StatusError) retryable() bool {
	switch e.Code {
	case http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusBadGateway,
		http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

type transportError struct {
	path string
	err  error
}

func (e *transportError) Error() string { return fmt.Sprintf("plex: GET %s: %v", e.path, e.err) }
func (e *transportError) Unwrap() error { return e.err }

// Client is safe for concurrent use.
type Client struct {
	base        url.URL
	token       Token
	hc          *http.Client
	pageSize    int
	concurrency int
	attempts    int
	reqTimeout  time.Duration
	backoffBase time.Duration
	backoffMax  time.Duration
	maxBody     int64
}

type Option func(*Client)

// WithHTTPClient sets the HTTP client. Its CheckRedirect is replaced.
func WithHTTPClient(h *http.Client) Option { return func(c *Client) { cp := *h; c.hc = &cp } }

// WithPageSize sets the library page size (default 200).
func WithPageSize(n int) Option { return func(c *Client) { c.pageSize = n } }

// WithConcurrency bounds parallel detail requests (default 4).
func WithConcurrency(n int) Option { return func(c *Client) { c.concurrency = n } }

// WithRequestTimeout sets the per-attempt deadline (default 30s).
func WithRequestTimeout(d time.Duration) Option { return func(c *Client) { c.reqTimeout = d } }

// WithRetry sets total attempts per request and the backoff bounds
// (default 4 attempts, 500ms base, 8s max).
func WithRetry(attempts int, base, max time.Duration) Option {
	return func(c *Client) { c.attempts, c.backoffBase, c.backoffMax = attempts, base, max }
}

// WithMaxBody sets the response size limit in bytes (default 64 MiB).
func WithMaxBody(n int64) Option { return func(c *Client) { c.maxBody = n } }

// New returns a client for baseURL, e.g. "http://plex.lan:32400".
func New(baseURL string, token Token, opts ...Option) (*Client, error) {
	u, err := url.Parse(baseURL)
	if err != nil {
		return nil, fmt.Errorf("plex: base URL: %w", err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil ||
		u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return nil, errors.New("plex: base URL must be http(s)://host[:port] with no path, query or credentials")
	}
	u.Path = ""
	if token.IsZero() {
		return nil, ErrInvalidToken
	}
	c := &Client{
		base: *u, token: token, hc: &http.Client{},
		pageSize: 200, concurrency: 4, attempts: 4,
		reqTimeout: 30 * time.Second, backoffBase: 500 * time.Millisecond, backoffMax: 8 * time.Second,
		maxBody: 64 << 20,
	}
	for _, o := range opts {
		o(c)
	}
	if c.pageSize < 1 || c.concurrency < 1 || c.attempts < 1 || c.reqTimeout <= 0 || c.maxBody < 1 ||
		c.backoffBase < 0 || c.backoffMax < c.backoffBase {
		return nil, errors.New("plex: invalid option value")
	}
	c.hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return c, nil
}

// get fetches path with query q and decodes the JSON body into out.
func (c *Client) get(ctx context.Context, path string, q url.Values, out any) error {
	u := c.base
	u.Path = path
	u.RawQuery = q.Encode()
	for attempt := 1; ; attempt++ {
		err := c.once(ctx, u.String(), path, out)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var wait time.Duration
		var se *StatusError
		var te *transportError
		switch {
		case errors.As(err, &se) && se.retryable():
			wait = se.retryAfter
		case errors.As(err, &te):
		default:
			return err
		}
		if attempt >= c.attempts {
			return err
		}
		d := c.backoff(attempt)
		if wait > d {
			d = min(wait, c.backoffMax)
		}
		t := time.NewTimer(d)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
	}
}

func (c *Client) backoff(attempt int) time.Duration {
	d := c.backoffBase << min(attempt-1, 20)
	if d <= 0 || d > c.backoffMax {
		d = c.backoffMax
	}
	return time.Duration(rand.Int64N(int64(d) + 1))
}

func (c *Client) once(ctx context.Context, rawURL, path string, out any) error {
	rctx, cancel := context.WithTimeout(ctx, c.reqTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(rctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return fmt.Errorf("plex: build request %s: %w", path, err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Plex-Token", c.token.value())
	req.Header.Set("X-Plex-Product", "cablebox")
	req.Header.Set("X-Plex-Client-Identifier", "cablebox")
	req.Header.Set("User-Agent", "cablebox-plex")
	resp, err := c.hc.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // drop the URL from the message
		}
		return &transportError{path: path, err: err}
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		return &StatusError{Code: resp.StatusCode, Path: path, retryAfter: retryAfter(resp.Header.Get("Retry-After"))}
	}
	if mt, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type")); mt != "application/json" {
		return fmt.Errorf("%w: GET %s: content type %.60q, want application/json", ErrBadResponse, path, mt)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, c.maxBody+1))
	if err != nil {
		return &transportError{path: path, err: err}
	}
	if int64(len(b)) > c.maxBody {
		return fmt.Errorf("%w: GET %s: body over %d bytes", ErrBadResponse, path, c.maxBody)
	}
	if err := json.Unmarshal(b, out); err != nil {
		return fmt.Errorf("%w: GET %s: %v", ErrBadResponse, path, err)
	}
	return nil
}

func retryAfter(v string) time.Duration {
	if n, err := strconv.Atoi(v); err == nil && n > 0 {
		return time.Duration(n) * time.Second
	}
	return 0
}
