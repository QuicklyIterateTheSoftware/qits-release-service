// Package deployments is this service's client of qits-deployments'
// deployment-request listing (GET /deployments/api/deployment-requests?repoId=...&version=...),
// matching Java's HttpDeploymentRequests. Every call carries the service's
// own bearer (qits:system).
package deployments

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/httpx"
	"qits.wohlben.eu/qits-release-service/internal/requests"
)

// ErrUnavailable indicates qits-deployments could not be asked or answered
// something unreadable (never collapsed onto an empty list).
var ErrUnavailable = errors.New("deployments: unavailable")

// Client calls qits-deployments for a released version's deployment requests.
type Client struct {
	BaseURL string
	HTTP    *http.Client
}

// New returns a client for qits-deployments at base, sending the bearer of tokens.
func New(base string, tokens httpx.TokenSource) *Client {
	base = strings.TrimRight(base, "/")
	t := &httpx.Transport{Tokens: tokens, AllowedHosts: []string{base}}
	return &Client{
		BaseURL: base,
		HTTP:    &http.Client{Transport: t, Timeout: 3 * time.Second},
	}
}

// ForRelease returns the deployment requests qits-deployments holds for
// (repoID, version), newest first (the far side's own order). Any transport,
// status, or decode failure returns an error wrapping ErrUnavailable rather
// than an empty slice.
func (c *Client) ForRelease(ctx context.Context, repoID, version string) ([]requests.DeploymentRequestView, error) {
	if c == nil || c.BaseURL == "" || strings.TrimSpace(repoID) == "" || strings.TrimSpace(version) == "" {
		return nil, ErrUnavailable
	}
	path := "/deployments/api/deployment-requests?repoId=" + url.QueryEscape(repoID) + "&version=" + url.QueryEscape(version)
	status, raw, err := c.do(ctx, http.MethodGet, path)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("%w: deployments answered %d", ErrUnavailable, status)
	}
	var payload struct {
		DeploymentRequests []struct {
			ID               string   `json:"id"`
			DeploymentStatus *string  `json:"deploymentStatus"`
			CreatedAt        *string  `json:"createdAt"`
			QualityGate      *string  `json:"qualityGate"`
			GateSettledAt    *string  `json:"gateSettledAt"`
			GateDetail       *string  `json:"gateDetail"`
			DeployHold       *bool    `json:"deployHold"`
			DeclinedBy       *string  `json:"declinedBy"`
			DeclinedAt       *string  `json:"declinedAt"`
			Variants         []string `json:"variants"`
		} `json:"deploymentRequests"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil || payload.DeploymentRequests == nil {
		return nil, fmt.Errorf("%w: deployments answer carried no deploymentRequests array", ErrUnavailable)
	}
	out := make([]requests.DeploymentRequestView, 0, len(payload.DeploymentRequests))
	for _, row := range payload.DeploymentRequests {
		var variants []string
		for _, v := range row.Variants {
			if strings.TrimSpace(v) != "" {
				variants = append(variants, v)
			}
		}
		out = append(out, requests.DeploymentRequestView{
			ID:               row.ID,
			DeploymentStatus: row.DeploymentStatus,
			CreatedAt:        row.CreatedAt,
			QualityGate:      row.QualityGate,
			GateSettledAt:    row.GateSettledAt,
			GateDetail:       row.GateDetail,
			DeployHold:       row.DeployHold,
			DeclinedBy:       row.DeclinedBy,
			DeclinedAt:       row.DeclinedAt,
			Variants:         variants,
		})
	}
	return out, nil
}

func (c *Client) do(ctx context.Context, method, path string) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, nil)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Accept", "application/json")
	res, err := c.HTTP.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("deployments: %s %s: %w", method, path, err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return 0, nil, fmt.Errorf("deployments: %s %s: %w", method, path, err)
	}
	return res.StatusCode, raw, nil
}
