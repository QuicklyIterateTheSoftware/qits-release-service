// Package maintenance is this service's client of qits-maintenance's
// downstream dependency closure API (GET /maintenance/api/repositories/{repoId}/downstream),
// cached for 5 minutes per repository (matching Java's HttpDownstreamPins),
// of its memory-limit decisions, and of its released artifacts
// (GET /maintenance/api/artifacts, qits-5177).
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
	"qits.wohlben.eu/qits-release-service/internal/automations"
	"qits.wohlben.eu/qits-release-service/internal/requests"
)

// DefaultTTL is how long a successful downstream closure is cached.
const DefaultTTL = 5 * time.Minute

// entry is one repository of a closure and its depth: 1 pins the
// repository itself, 2 pins one that does, and so on.
type entry struct {
	name  string
	depth int
}

type cached struct {
	entries   []entry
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
	// pins are the packages each repository pins, owners the repository that
	// releases each package; both only for OnlyPactStates, cached as long as
	// a closure.
	pins   map[string]cachedPins
	owners cachedOwners
}

// Package names a package within its ecosystem (go, npm, maven, docker, ...).
type Package struct {
	Ecosystem string `json:"ecosystem"`
	Name      string `json:"name"`
}

type cachedPins struct {
	pins      []Package
	expiresAt time.Time
}

type cachedOwners struct {
	of        map[Package]string
	expiresAt time.Time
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

// Of returns every downstream repository name of repoID, direct or not
// (nearest first). Any network, auth, or decode error wraps
// requests.ErrClosureUnknown so an unreachable maintenance service makes the
// gate UNKNOWN rather than blocking.
func (c *Client) Of(ctx context.Context, repoID string) ([]string, error) {
	return c.names(ctx, repoID, func(entry) bool { return true })
}

// Direct returns only the repositories that pin repoID themselves (depth
// 1). An entry with no depth (an older maintenance answer) counts as
// direct, so the gate holds rather than skips. Errors are as for Of.
func (c *Client) Direct(ctx context.Context, repoID string) ([]string, error) {
	return c.names(ctx, repoID, func(e entry) bool { return e.depth <= 1 })
}

func (c *Client) names(ctx context.Context, repoID string, keep func(entry) bool) ([]string, error) {
	entries, err := c.closure(ctx, repoID)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if keep(e) {
			names = append(names, e.name)
		}
	}
	return names, nil
}

// closure reads repoID's closure, from the cache while it is fresh.
func (c *Client) closure(ctx context.Context, repoID string) ([]entry, error) {
	if c == nil || c.BaseURL == "" || strings.TrimSpace(repoID) == "" {
		return nil, requests.ErrClosureUnknown
	}
	now := c.now()
	c.mu.Lock()
	if hit, ok := c.cache[repoID]; ok && now.Before(hit.expiresAt) {
		c.mu.Unlock()
		return hit.entries, nil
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
			Depth      int    `json:"depth"`
		} `json:"downstream"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil || payload.Downstream == nil {
		return nil, fmt.Errorf("%w: maintenance answer carried no downstream array", requests.ErrClosureUnknown)
	}
	entries := make([]entry, 0, len(payload.Downstream))
	for _, e := range payload.Downstream {
		if strings.TrimSpace(e.Repository) == "" {
			return nil, fmt.Errorf("%w: maintenance closure entry named no repository", requests.ErrClosureUnknown)
		}
		entries = append(entries, entry{name: e.Repository, depth: e.Depth})
	}
	c.mu.Lock()
	if c.cache == nil {
		c.cache = map[string]cached{}
	}
	c.cache[repoID] = cached{entries: entries, expiresAt: c.now().Add(c.ttl())}
	c.mu.Unlock()
	return entries, nil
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
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxAnswer+1))
	if err != nil {
		return 0, nil, fmt.Errorf("maintenance: %s %s: %w", method, path, err)
	}
	if len(raw) > maxAnswer {
		return 0, nil, fmt.Errorf("maintenance: %s %s: an answer larger than %d MB", method, path, maxAnswer>>20)
	}
	return res.StatusCode, raw, nil
}

// maxAnswer is the largest answer read: the artifact list is about 300 kB
// (739 artifacts on 2026-12-25).
const maxAnswer = 8 << 20

// Artifact is one released artifact, as far as the foreign-package check
// needs it (qits-5177): its ecosystem (go, npm, maven, docker, ...), its
// name and the repository that releases it, by the name it was released
// under.
type Artifact struct {
	Ecosystem  string `json:"ecosystem"`
	Name       string `json:"name"`
	Repository string `json:"repository"`
}

// Artifacts reads every released artifact (GET /maintenance/api/artifacts,
// listArtifacts), never cached here: the checkout caches what it makes of
// them.
func (c *Client) Artifacts(ctx context.Context) ([]Artifact, error) {
	if c == nil || c.BaseURL == "" {
		return nil, fmt.Errorf("maintenance: no client to read the artifacts with")
	}
	status, raw, err := c.do(ctx, http.MethodGet, "/maintenance/api/artifacts")
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("maintenance: the artifacts answered %d", status)
	}
	var artifacts []Artifact
	if err := json.Unmarshal(raw, &artifacts); err != nil || artifacts == nil {
		return nil, fmt.Errorf("maintenance: the artifacts answer is no JSON array")
	}
	return artifacts, nil
}

// OnlyPactStates says whether the repository consumer pins at least one
// package of the repository upstream, and only ones that carry its pact
// states (named …golden-masters). Both are repository names.
func (c *Client) OnlyPactStates(ctx context.Context, consumer, upstream string) (bool, error) {
	owners, err := c.packageOwners(ctx)
	if err != nil {
		return false, err
	}
	pins, err := c.Pins(ctx, consumer)
	if err != nil {
		return false, err
	}
	found := false
	for _, p := range pins {
		if owners[p] != upstream {
			continue
		}
		if !strings.HasSuffix(p.Name, "golden-masters") {
			return false, nil
		}
		found = true
	}
	return found, nil
}

func (c *Client) packageOwners(ctx context.Context) (map[Package]string, error) {
	if c == nil {
		return nil, fmt.Errorf("maintenance: no client to read the artifacts with")
	}
	now := c.now()
	c.mu.Lock()
	hit := c.owners
	c.mu.Unlock()
	if hit.of != nil && now.Before(hit.expiresAt) {
		return hit.of, nil
	}
	artifacts, err := c.Artifacts(ctx)
	if err != nil {
		return nil, err
	}
	of := make(map[Package]string, len(artifacts))
	for _, a := range artifacts {
		of[Package{Ecosystem: a.Ecosystem, Name: a.Name}] = a.Repository
	}
	c.mu.Lock()
	c.owners = cachedOwners{of: of, expiresAt: now.Add(c.ttl())}
	c.mu.Unlock()
	return of, nil
}

// Pins reads the packages a repository pins
// (GET /maintenance/api/repositories/{name}, getRepository).
func (c *Client) Pins(ctx context.Context, repository string) ([]Package, error) {
	now := c.now()
	c.mu.Lock()
	hit, ok := c.pins[repository]
	c.mu.Unlock()
	if ok && now.Before(hit.expiresAt) {
		return hit.pins, nil
	}
	status, raw, err := c.do(ctx, http.MethodGet, "/maintenance/api/repositories/"+url.PathEscape(repository))
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("maintenance: the pins of %s answered %d", repository, status)
	}
	var payload struct {
		Pins []Package `json:"pins"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil || payload.Pins == nil {
		return nil, fmt.Errorf("maintenance: the answer on %s carried no pins array", repository)
	}
	c.mu.Lock()
	if c.pins == nil {
		c.pins = map[string]cachedPins{}
	}
	c.pins[repository] = cachedPins{pins: payload.Pins, expiresAt: now.Add(c.ttl())}
	c.mu.Unlock()
	return payload.Pins, nil
}

// MemoryLimits reads qits-maintenance's memory-limit decisions of one
// repository (GET /maintenance/api/memory-limits?repository=, qits-3831),
// never cached: the memory-limit automation commits what it answers now.
func (c *Client) MemoryLimits(ctx context.Context, repository string) ([]automations.MemoryDecision, error) {
	if c == nil || c.BaseURL == "" || strings.TrimSpace(repository) == "" {
		return nil, fmt.Errorf("maintenance: no client, or no repository to read the memory limits of")
	}
	status, raw, err := c.do(ctx, http.MethodGet, "/maintenance/api/memory-limits?repository="+url.QueryEscape(repository))
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("maintenance: the memory limits of %s answered %d", repository, status)
	}
	var payload struct {
		Decisions []automations.MemoryDecision `json:"decisions"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil || payload.Decisions == nil {
		return nil, fmt.Errorf("maintenance: the memory-limit answer of %s carried no decisions array", repository)
	}
	return payload.Decisions, nil
}
