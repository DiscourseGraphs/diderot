package roam

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"github.com/bluesky-social/diderot/internal/ratelimit"
	"github.com/bluesky-social/diderot/internal/safehttp"
)

const (
	// apiBase is Roam's backend API. It may answer a request with a
	// redirect to one of its peers, which later requests go to directly.
	apiBase = "https://api.roamresearch.com"
	// defaultRate is the sustained requests a second. Roam limits each
	// graph per minute and answers 429 past it; 45 a minute stays under
	// the limit its clients are known to meet.
	defaultRate  = 0.75
	defaultBurst = 3
	// defaultMaxRetries bounds the retries of one call on 429, 503, 5xx,
	// and network errors.
	defaultMaxRetries = 5
	// httpTimeout bounds one attempt, the response body included: a pull
	// of a batch of large pages can take a while.
	httpTimeout = 2 * time.Minute
	// maxResponseBytes caps one response.
	maxResponseBytes = 64 << 20
	// rateLimitPause is how long every caller waits after a 429: Roam
	// asks clients to try again in a minute.
	rateLimitPause = time.Minute
	// notReadyWait is the wait after a 503, which Roam sends while it
	// loads the graph.
	notReadyWait = 5 * time.Second
	// maxRedirects bounds the redirects one request follows.
	maxRedirects = 3
)

// Client runs Datalog queries against one graph through Roam's backend
// API. Goroutine-safe: concurrent calls share one rate limiter and one
// peer.
type Client struct {
	base       *url.URL
	graph      string
	token      string
	limiter    *ratelimit.Bucket
	httpClient *http.Client
	maxRetries int
	// rateLimitPause and notReadyWait are the waits after a 429 and a 503.
	rateLimitPause, notReadyWait time.Duration

	mu sync.Mutex
	// peer is the origin Roam last redirected the graph's requests to, or
	// nil for base.
	peer *url.URL
}

// Config configures a Client. Graph and Token are required.
type Config struct {
	Graph string
	Token string
	// BaseURL is the API root; empty is Roam's. Tests point it at a fake.
	BaseURL string
	// Rate and Burst pace requests; zero is the default.
	Rate  float64
	Burst int
	// MaxRetries bounds retries; zero is the default.
	MaxRetries int
	// HTTPClient makes the requests; nil builds one that follows a
	// redirect only within Roam's API host.
	HTTPClient *http.Client
	// RateLimitPause and NotReadyWait override the waits after a 429 and a
	// 503; zero is the default. Tests shorten them.
	RateLimitPause, NotReadyWait time.Duration
}

// NewClient builds a client for cfg.
func NewClient(cfg Config) (*Client, error) {
	if cfg.Graph == "" {
		return nil, errors.New("roam: empty graph")
	}
	if cfg.Token == "" {
		return nil, errors.New("roam: empty token")
	}
	if cfg.BaseURL == "" {
		cfg.BaseURL = apiBase
	}
	base, err := url.Parse(strings.TrimRight(cfg.BaseURL, "/"))
	if err != nil || base.Host == "" {
		return nil, fmt.Errorf("roam: bad base URL %q", cfg.BaseURL)
	}
	if cfg.Rate == 0 {
		cfg.Rate = defaultRate
	}
	if cfg.Burst == 0 {
		cfg.Burst = defaultBurst
	}
	if cfg.MaxRetries == 0 {
		cfg.MaxRetries = defaultMaxRetries
	}
	if cfg.RateLimitPause == 0 {
		cfg.RateLimitPause = rateLimitPause
	}
	if cfg.NotReadyWait == 0 {
		cfg.NotReadyWait = notReadyWait
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = safehttp.NewClient(safehttp.Options{Timeout: httpTimeout, CheckRedirect: withinHost(base.Hostname())})
	}
	return &Client{
		base: base, graph: cfg.Graph, token: cfg.Token,
		limiter:    ratelimit.New(rate.Limit(cfg.Rate), cfg.Burst),
		httpClient: cfg.HTTPClient, maxRetries: cfg.MaxRetries,
		rateLimitPause: cfg.RateLimitPause, notReadyWait: cfg.NotReadyWait,
	}, nil
}

// withinHost is a CheckRedirect that follows at most maxRedirects
// redirects, each to https on host or one of its subdomains, where Roam's
// peers are: the token goes with every request, so a redirect anywhere
// else is refused. A test's plain-http fake keeps its own scheme.
func withinHost(host string) func(*http.Request, []*http.Request) error {
	return func(req *http.Request, via []*http.Request) error {
		if len(via) >= maxRedirects {
			return fmt.Errorf("roam: stopped after %d redirects", maxRedirects)
		}
		target := req.URL.Hostname()
		if target != host && !strings.HasSuffix(target, "."+host) {
			return fmt.Errorf("roam: refused a redirect to %s", target)
		}
		if req.URL.Scheme != via[0].URL.Scheme {
			return fmt.Errorf("roam: refused a redirect from %s to %s", via[0].URL.Scheme, req.URL.Scheme)
		}
		// net/http keeps Authorization only within the original host's
		// domain, which the check above already holds to; set both
		// headers again so a peer always gets them.
		req.Header.Set("Authorization", via[0].Header.Get("Authorization"))
		req.Header.Set("X-Authorization", via[0].Header.Get("X-Authorization"))
		return nil
	}
}

// HTTPError is a response Roam answered with an error status. Its body is
// kept out of Error: it can quote the query.
type HTTPError struct {
	StatusCode int
	Body       string
}

func (e *HTTPError) Error() string { return fmt.Sprintf("roam: http %d", e.StatusCode) }

// Query runs a Datalog query against the graph and decodes its result
// into out.
func (c *Client) Query(ctx context.Context, query string, out any) error {
	body, err := json.Marshal(map[string]any{"query": query})
	if err != nil {
		return fmt.Errorf("roam: marshal query: %w", err)
	}
	raw, err := c.post(ctx, "q", body)
	if err != nil {
		return err
	}
	var envelope struct {
		Result json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return fmt.Errorf("roam: decode answer: %w", err)
	}
	if len(envelope.Result) == 0 {
		return errors.New("roam: answer has no result")
	}
	return decodeEDNJSON(envelope.Result, out)
}

// origin is where the next request goes: the peer Roam last redirected
// to, or the base.
func (c *Client) origin() *url.URL {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.peer != nil {
		return c.peer
	}
	return c.base
}

func (c *Client) setPeer(peer *url.URL) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.peer = peer
}

func (c *Client) post(ctx context.Context, op string, body []byte) ([]byte, error) {
	for attempt := 0; ; attempt++ {
		if err := c.limiter.Wait(ctx); err != nil {
			return nil, err
		}
		origin := c.origin()
		endpoint := origin.JoinPath("api", "graph", c.graph, op)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint.String(), bytes.NewReader(body))
		if err != nil {
			return nil, fmt.Errorf("roam: build request: %w", err)
		}
		req.Header.Set("Authorization", "Bearer "+c.token)
		req.Header.Set("X-Authorization", "Bearer "+c.token)
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
		req.Header.Set("Accept", "application/json")

		resp, err := c.httpClient.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			// A peer that stopped answering may be gone: start from the
			// base again.
			c.setPeer(nil)
			if attempt >= c.maxRetries {
				return nil, fmt.Errorf("roam: %w", err)
			}
			if err := sleep(ctx, backoff(attempt)); err != nil {
				return nil, err
			}
			continue
		}
		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
		_ = resp.Body.Close()
		if final := resp.Request.URL; final.Host != origin.Host || final.Scheme != origin.Scheme {
			c.setPeer(&url.URL{Scheme: final.Scheme, Host: final.Host})
		}
		var wait time.Duration
		switch {
		case resp.StatusCode == http.StatusTooManyRequests:
			c.limiter.PauseUntil(time.Now().Add(c.rateLimitPause))
		case resp.StatusCode == http.StatusServiceUnavailable:
			wait = c.notReadyWait
		case resp.StatusCode >= 500:
			wait = backoff(attempt)
		case resp.StatusCode >= 300:
			return nil, &HTTPError{StatusCode: resp.StatusCode, Body: string(raw)}
		case readErr != nil:
			wait = backoff(attempt)
		case len(raw) > maxResponseBytes:
			return nil, fmt.Errorf("roam: answer is over %d bytes", maxResponseBytes)
		default:
			return raw, nil
		}
		if attempt >= c.maxRetries {
			if readErr != nil && resp.StatusCode < 300 {
				return nil, fmt.Errorf("roam: read answer: %w", readErr)
			}
			return nil, &HTTPError{StatusCode: resp.StatusCode, Body: string(raw)}
		}
		if err := sleep(ctx, wait); err != nil {
			return nil, err
		}
	}
}

// backoff is 1s, 2s, 4s, ... up to 30s.
func backoff(attempt int) time.Duration {
	return min(time.Second<<min(attempt, 5), 30*time.Second)
}

func sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// decodeEDNJSON decodes Roam's JSON rendering of a Datalog result into out.
// Roam writes an attribute key as its keyword, ":block/uid"; the leading
// colon is dropped, so out's fields are tagged "block/uid".
func decodeEDNJSON(raw json.RawMessage, out any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return fmt.Errorf("roam: decode result: %w", err)
	}
	normal, err := json.Marshal(stripKeywordColons(v))
	if err != nil {
		return fmt.Errorf("roam: decode result: %w", err)
	}
	if err := json.Unmarshal(normal, out); err != nil {
		return fmt.Errorf("roam: decode result: %w", err)
	}
	return nil
}

func stripKeywordColons(v any) any {
	switch v := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, child := range v {
			out[strings.TrimPrefix(k, ":")] = stripKeywordColons(child)
		}
		return out
	case []any:
		for i, child := range v {
			v[i] = stripKeywordColons(child)
		}
		return v
	}
	return v
}
