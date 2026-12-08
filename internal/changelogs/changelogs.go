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
	"net/http"
	"net/url"
	"strings"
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
}

// New is a client of the store at origin that sends the bearer of tokens.
func New(origin string, tokens httpx.TokenSource) *Client {
	origin = strings.TrimRight(origin, "/")
	t := &httpx.Transport{Tokens: tokens, AllowedHosts: []string{origin}}
	return &Client{Origin: origin, HTTP: &http.Client{Transport: t, Timeout: 30 * time.Second}}
}

// Changelog is the CHANGELOG.md of repository at version
// (@changelog/<repository>/-/<version>/CHANGELOG.md). ErrNotFound when it
// is not published; any other error means no answer.
func (c *Client) Changelog(ctx context.Context, repository, version string) (string, error) {
	p := c.Origin + DocsPath + "/@changelog/" + url.PathEscape(repository) + "/-/" + url.PathEscape(version) + "/CHANGELOG.md"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p, nil)
	if err != nil {
		return "", err
	}
	res, err := c.HTTP.Do(req)
	if err != nil {
		return "", fmt.Errorf("changelogs: GET %s: %w", p, err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxBytes+1))
	switch {
	case err != nil:
		return "", fmt.Errorf("changelogs: GET %s: %w", p, err)
	case res.StatusCode == http.StatusNotFound:
		return "", ErrNotFound
	case res.StatusCode != http.StatusOK:
		return "", fmt.Errorf("changelogs: GET %s answered %d", p, res.StatusCode)
	case len(raw) > maxBytes:
		return "", fmt.Errorf("changelogs: the changelog of %s %s is over %d bytes", repository, version, maxBytes)
	}
	return string(raw), nil
}
