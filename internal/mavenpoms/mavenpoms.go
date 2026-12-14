// Package mavenpoms reads released Maven poms over the Maven repository
// wire protocol, with this service's own bearer: the platform's hosted
// repository first (qits' own parents and BOMs), then Maven Central through
// qits-mirror's pull-through cache. The publish phase reads the BOMs a
// library's dependencyManagement imports, so the pom it publishes carries
// the version of every dependency (qits-3888): what the qits CLI read from
// Maven's effective model inside Java's publish step.
package mavenpoms

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/httpx"
)

// MaxBytes caps one pom: quarkus-bom 3.40.1 is 417 KB.
const MaxBytes = 8 << 20

// maxCached bounds the poms kept in memory. A released pom never changes,
// so a cached one is never stale; the bound only keeps memory in check.
const maxCached = 256

// Backoff is the wait before each retry of a read that failed transiently,
// as changelogs': three attempts in all. A 4xx is an answer, never retried.
var Backoff = []time.Duration{2 * time.Second, 5 * time.Second}

// coordinate is what a groupId, artifactId or version may be here: nothing
// that could walk out of the repository layout.
var coordinate = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)

// Client reads poms from Repositories, in order.
type Client struct {
	// Repositories are the Maven repositories' bases, without a trailing
	// slash: https://registry.qits.<domain>/artifacts/maven/maven and
	// https://mirror.qits.<domain>/mirror/maven/central.
	Repositories []string
	HTTP         *http.Client
	// Sleep waits between attempts; nil waits on the clock.
	Sleep func(ctx context.Context, d time.Duration) error
	// Log says each retry; nil is slog.Default().
	Log *slog.Logger

	mu    sync.Mutex
	cache map[string][]byte
}

// New is a client of the platform's two Maven repositories under domain
// that sends the bearer of tokens.
func New(domain string, tokens httpx.TokenSource) *Client {
	registry, mirror := "https://registry.qits."+domain, "https://mirror.qits."+domain
	t := &httpx.Transport{Tokens: tokens, AllowedHosts: []string{registry, mirror}}
	return &Client{
		Repositories: []string{registry + "/artifacts/maven/maven", mirror + "/mirror/maven/central"},
		HTTP:         &http.Client{Transport: t, Timeout: time.Minute},
	}
}

// Pom is group:artifact:version's pom from the first repository that holds
// it; nil, nil when none does. Any other error means no answer.
func (c *Client) Pom(ctx context.Context, group, artifact, version string) ([]byte, error) {
	for _, s := range []string{group, artifact, version} {
		if !coordinate.MatchString(s) || strings.Contains(s, "..") {
			return nil, fmt.Errorf("mavenpoms: %s:%s:%s is no Maven coordinate", group, artifact, version)
		}
	}
	key := group + ":" + artifact + ":" + version
	c.mu.Lock()
	b, ok := c.cache[key]
	c.mu.Unlock()
	if ok {
		return b, nil
	}
	rel := "/" + strings.ReplaceAll(group, ".", "/") + "/" + artifact + "/" + version + "/" + artifact + "-" + version + ".pom"
	for _, repo := range c.Repositories {
		b, err := c.get(ctx, repo+rel)
		if err != nil {
			return nil, err
		}
		if b != nil {
			c.mu.Lock()
			if c.cache == nil || len(c.cache) >= maxCached {
				c.cache = map[string][]byte{}
			}
			c.cache[key] = b
			c.mu.Unlock()
			return b, nil
		}
	}
	return nil, nil
}

// get reads p, retrying a transient failure; nil, nil on a 404.
func (c *Client) get(ctx context.Context, p string) ([]byte, error) {
	for attempt := 1; ; attempt++ {
		b, retry, err := c.read(ctx, p)
		if !retry || attempt > len(Backoff) || ctx.Err() != nil {
			return b, err
		}
		c.log().Warn("a Maven repository read failed transiently; retrying", "url", p, "attempt", attempt, "of", len(Backoff)+1, "cause", err)
		if serr := c.sleep(ctx, Backoff[attempt-1]); serr != nil {
			return nil, err
		}
	}
}

// read is one attempt; retry says the failure is transient.
func (c *Client) read(ctx context.Context, p string) (b []byte, retry bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p, nil)
	if err != nil {
		return nil, false, err
	}
	res, err := c.HTTP.Do(req)
	if err != nil {
		return nil, transient(err), fmt.Errorf("mavenpoms: GET %s: %w", p, err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, MaxBytes+1))
	switch {
	case err != nil:
		return nil, transient(err), fmt.Errorf("mavenpoms: GET %s: %w", p, err)
	case res.StatusCode == http.StatusNotFound:
		return nil, false, nil
	case res.StatusCode >= 500:
		return nil, true, fmt.Errorf("mavenpoms: GET %s answered %d", p, res.StatusCode)
	case res.StatusCode != http.StatusOK:
		return nil, false, fmt.Errorf("mavenpoms: GET %s answered %d", p, res.StatusCode)
	case len(raw) > MaxBytes:
		return nil, false, fmt.Errorf("mavenpoms: %s is over %d bytes", p, MaxBytes)
	}
	return raw, false, nil
}

func (c *Client) log() *slog.Logger {
	if c.Log != nil {
		return c.Log
	}
	return slog.Default()
}

func (c *Client) sleep(ctx context.Context, d time.Duration) error {
	if c.Sleep != nil {
		return c.Sleep(ctx, d)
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

// transient says err is a timeout or a connection that failed or broke off.
func transient(err error) bool {
	var ue *url.Error
	if errors.As(err, &ue) {
		if ue.Timeout() {
			return true
		}
		err = ue.Err
	}
	var ne net.Error
	var op *net.OpError
	return errors.As(err, &op) || errors.As(err, &ne) && ne.Timeout() ||
		errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) ||
		errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ECONNRESET)
}
