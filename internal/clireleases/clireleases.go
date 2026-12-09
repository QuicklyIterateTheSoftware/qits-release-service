// Package clireleases reads the newest released version of the qits CLI
// from qits-artifacts' daemon store (GET
// /artifacts/api/repositories/daemons/daemons, operation listDaemons), as
// the qits CLI's own update and the CI release prelude resolve it. A
// fold's plan records the version it read, so a rerun of its steps uses
// the same CLI (qits-3601).
package clireleases

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/httpx"
)

// ErrNotPublished means the store names no released version of the
// package.
var ErrNotPublished = errors.New("clireleases: no released version")

// ListPath lists the daemons of the platform's daemon store.
const ListPath = "/artifacts/api/repositories/daemons/daemons"

// maxBytes caps the listing.
const maxBytes = 1 << 20

// release is a release version, YYYY.MMDD.HHMMSS (QitsVersion.isRelease).
var release = regexp.MustCompile(`^[0-9]{4}\.[0-9]{1,4}\.[0-9]{1,6}$`)

// Client reads the daemon store.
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

// Latest is the newest released version of the daemon pkg (the qits CLI's
// package, qits-platform-access-cli). ErrNotPublished when the store names
// none, or none that is a release version; any other error means no
// answer.
func (c *Client) Latest(ctx context.Context, pkg string) (string, error) {
	p := c.Origin + ListPath
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/json")
	res, err := c.HTTP.Do(req)
	if err != nil {
		return "", fmt.Errorf("clireleases: GET %s: %w", p, err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxBytes+1))
	switch {
	case err != nil:
		return "", fmt.Errorf("clireleases: GET %s: %w", p, err)
	case res.StatusCode != http.StatusOK:
		return "", fmt.Errorf("clireleases: GET %s answered %d", p, res.StatusCode)
	case len(raw) > maxBytes:
		return "", fmt.Errorf("clireleases: the listing at %s is over %d bytes", p, maxBytes)
	}
	var body struct {
		Daemons []struct {
			Name          string `json:"name"`
			LatestVersion string `json:"latestVersion"`
		} `json:"daemons"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return "", fmt.Errorf("clireleases: the listing at %s: %w", p, err)
	}
	for _, d := range body.Daemons {
		if d.Name != pkg {
			continue
		}
		if !release.MatchString(d.LatestVersion) {
			return "", fmt.Errorf("%w: the newest version of %s, %q, is not a release version", ErrNotPublished, pkg, d.LatestVersion)
		}
		return d.LatestVersion, nil
	}
	return "", fmt.Errorf("%w: the store names no %s", ErrNotPublished, pkg)
}
