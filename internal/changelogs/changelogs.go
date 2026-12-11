// Package changelogs reads the changelogs qits-artifacts' docs store
// serves (`qits artifacts publish changelog`), with this service's own
// bearer: what `qits changelog bump-message` read inside Java's bump step
// with the step's token (feature qits-3378).
package changelogs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"syscall"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/httpx"
)

// ErrNotFound means the store holds no changelog for that version.
var ErrNotFound = errors.New("changelogs: not published")

// DocsPath is the docs store under the registry's origin (the CLI's
// Store.DOCS_PATH).
const DocsPath = "/artifacts/docs/docs"

// maxBytes caps one changelog.
const maxBytes = 1 << 20

// Client reads changelogs.
type Client struct {
	// Origin is the registry's origin, https://registry.qits.<domain>.
	Origin string
	HTTP   *http.Client
	// Sleep waits between attempts (qits-3757); nil waits on the clock,
	// returning early with ctx's error when ctx ends first.
	Sleep func(ctx context.Context, d time.Duration) error
	// Log says each retry; nil is slog.Default().
	Log *slog.Logger
}

// Backoff is the wait before each retry of a read that failed transiently:
// three attempts in all (qits-3757). The registry stalls now and then
// before its handler (the auth gate, TLS, accept), and a stall clears in
// seconds; a 4xx is an answer and is never retried.
var Backoff = []time.Duration{2 * time.Second, 5 * time.Second}

// New is a client of the store at origin that sends the bearer of tokens.
func New(origin string, tokens httpx.TokenSource) *Client {
	origin = strings.TrimRight(origin, "/")
	t := &httpx.Transport{Tokens: tokens, AllowedHosts: []string{origin}}
	return &Client{Origin: origin, HTTP: &http.Client{Transport: t, Timeout: 30 * time.Second}}
}

// Changelog is the CHANGELOG.md of repository at version
// (@changelog/<repository>/-/<version>/CHANGELOG.md). ErrNotFound when it
// is not published; any other error means no answer. A timeout, a failed
// connection or a 5xx is tried again after each Backoff wait; the last
// attempt's error is the answer.
func (c *Client) Changelog(ctx context.Context, repository, version string) (string, error) {
	p := c.Origin + DocsPath + "/@changelog/" + url.PathEscape(repository) + "/-/" + url.PathEscape(version) + "/CHANGELOG.md"
	for attempt := 1; ; attempt++ {
		content, retry, err := c.read(ctx, p, repository, version)
		if !retry || attempt > len(Backoff) || ctx.Err() != nil {
			return content, err
		}
		c.log().Warn("a registry read failed transiently; retrying", "url", p, "attempt", attempt, "of", len(Backoff)+1, "cause", err)
		if serr := c.sleep(ctx, Backoff[attempt-1]); serr != nil {
			return "", err
		}
	}
}

// read is one attempt; retry says the failure is transient.
func (c *Client) read(ctx context.Context, p, repository, version string) (content string, retry bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p, nil)
	if err != nil {
		return "", false, err
	}
	res, err := c.HTTP.Do(req)
	if err != nil {
		return "", transient(err), fmt.Errorf("changelogs: GET %s: %w", p, err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxBytes+1))
	switch {
	case err != nil:
		return "", transient(err), fmt.Errorf("changelogs: GET %s: %w", p, err)
	case res.StatusCode == http.StatusNotFound:
		return "", false, ErrNotFound
	case res.StatusCode >= 500:
		return "", true, fmt.Errorf("changelogs: GET %s answered %d", p, res.StatusCode)
	case res.StatusCode != http.StatusOK:
		return "", false, fmt.Errorf("changelogs: GET %s answered %d", p, res.StatusCode)
	case len(raw) > maxBytes:
		return "", false, fmt.Errorf("changelogs: the changelog of %s %s is over %d bytes", repository, version, maxBytes)
	}
	return string(raw), false, nil
}

// transient says err is a timeout or a connection that failed or broke
// off, not an error of the request itself (a bad URL, no token).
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

func (c *Client) log() *slog.Logger {
	if c.Log != nil {
		return c.Log
	}
	return slog.Default()
}
