// Package maintenance is this service's client of qits-maintenance's
// downstream dependency closure API (GET /maintenance/api/repositories/{repoId}/downstream),
// cached for 5 minutes per repository (matching Java's HttpDownstreamPins).
// Every call carries the service's own bearer (qits:system).
package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/httpx"
	"qits.wohlben.eu/qits-release-service/internal/requests"
)

// DefaultTTL is how long a successful downstream closure is cached.
const DefaultTTL = 5 * time.Minute

type cached struct {
	names     []string
	expiresAt time.Time
}

// Client calls qits-maintenance for a repository's downstream closure.
type Client struct {
	BaseURL string
	HTTP    *http.Client
	TTL     time.Duration
	Now     func() time.Time

	mu    sync.Mutex
	cache map[string]cached
}

// New returns a client for qits-maintenance at base, sending the bearer of tokens.
func New(base string, tokens httpx.TokenSource) *Client {
	base = strings.TrimRight(base, "/")
	t := &httpx.Transport{Tokens: tokens, AllowedHosts: []string{base}}
	return &Client{
		BaseURL: base,
		HTTP:    &http.Client{Transport: t, Timeout: 5 * time.Second},
		TTL:     DefaultTTL,
	}
}

func (c *Client) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *Client) ttl() time.Duration {
	if c.TTL > 0 {
		return c.TTL
	}
	return DefaultTTL
}

// Of returns the downstream repository names of repoID (nearest first).
// Any network, auth, or decode error wraps requests.ErrClosureUnknown so an
// unreachable maintenance service makes the gate UNKNOWN rather than blocking.
func (c *Client) Of(ctx context.Context, repoID string) ([]string, error) {
	if c == nil || c.BaseURL == "" || strings.TrimSpace(repoID) == "" {
		return nil, requests.ErrClosureUnknown
	}
	now := c.now()
	c.mu.Lock()
	if entry, ok := c.cache[repoID]; ok && now.Before(entry.expiresAt) {
		out := append([]string(nil), entry.names...)
		c.mu.Unlock()
		return out, nil
	}
	c.mu.Unlock()

	status, raw, err := c.do(ctx, http.MethodGet, "/maintenance/api/repositories/"+url.PathEscape(repoID)+"/downstream")
	if err != nil {
		return nil, fmt.Errorf("%w: %v", requests.ErrClosureUnknown, err)
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("%w: maintenance answered %d", requests.ErrClosureUnknown, status)
	}
	var payload struct {
		Downstream []struct {
			Repository string `json:"repository"`
		} `json:"downstream"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil || payload.Downstream == nil {
		return nil, fmt.Errorf("%w: maintenance answer carried no downstream array", requests.ErrClosureUnknown)
	}
	names := make([]string, 0, len(payload.Downstream))
	for _, entry := range payload.Downstream {
		if strings.TrimSpace(entry.Repository) == "" {
			return nil, fmt.Errorf("%w: maintenance closure entry named no repository", requests.ErrClosureUnknown)
		}
		names = append(names, entry.Repository)
	}
	c.mu.Lock()
	if c.cache == nil {
		c.cache = map[string]cached{}
	}
	c.cache[repoID] = cached{names: append([]string(nil), names...), expiresAt: c.now().Add(c.ttl())}
	c.mu.Unlock()
	return names, nil
}

func (c *Client) do(ctx context.Context, method, path string) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, nil)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Accept", "application/json")
	res, err := c.HTTP.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("maintenance: %s %s: %w", method, path, err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return 0, nil, fmt.Errorf("maintenance: %s %s: %w", method, path, err)
	}
	return res.StatusCode, raw, nil
}
