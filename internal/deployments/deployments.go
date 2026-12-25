// Package deployments is this service's client of qits-deployments: its
// deployment-request listing (GET /deployments/api/deployment-requests?repoId=...&version=...),
// matching Java's HttpDeploymentRequests, its host check of a fold's
// deployments.yml (POST /deployments/api/host-claims/check, qits-4001), and
// the door that deploys a released version again (Deploy, qits-5285).
// Every call carries the service's own bearer (qits:system).
package deployments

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

// hostCheckTimeout bounds the host check: qits-deployments reads the
// running services' labels for it, which takes longer than a table read.
const hostCheckTimeout = 30 * time.Second

// CheckHostClaims asks qits-deployments whether a deployment of declaration,
// the deployments.yml of repository, would be refused for its host or its
// grammar (qits-4001). project, by slug or id, is the one the host must be
// free in (qits-4995); without it the deployer takes the one the application
// was deployed for before, and compares a new application with those of every
// project. A deployer that does not know the field ignores it. It answers the
// refusals in the deploy's words, none when it would deploy. An answer that is
// not a 200 with a problems array, such as the 503 of a runtime whose labels
// cannot be read, is an error wrapping ErrUnavailable, never an empty list.
func (c *Client) CheckHostClaims(ctx context.Context, repository, project, declaration string) ([]string, error) {
	if c == nil || c.BaseURL == "" || strings.TrimSpace(repository) == "" {
		return nil, ErrUnavailable
	}
	ask := map[string]string{"repository": repository, "declaration": declaration}
	if project = strings.TrimSpace(project); project != "" {
		ask["project"] = project
	}
	body, err := json.Marshal(ask)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	status, raw, err := c.post(ctx, "/deployments/api/host-claims/check", body)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("%w: deployments answered %d", ErrUnavailable, status)
	}
	var payload struct {
		Problems []string `json:"problems"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil || payload.Problems == nil {
		return nil, fmt.Errorf("%w: deployments answer carried no problems array", ErrUnavailable)
	}
	var problems []string
	for _, p := range payload.Problems {
		if strings.TrimSpace(p) != "" {
			problems = append(problems, p)
		}
	}
	return problems, nil
}

// Deploy asks qits-deployments to deploy a released version, also one it was
// told of before (POST /deployments/api/events/software-released, qits-5285).
// A key it took before starts nothing (qits-5297).
func (c *Client) Deploy(ctx context.Context, d requests.Redeployment) error {
	if c == nil || c.BaseURL == "" {
		return ErrUnavailable
	}
	ask := map[string]any{"repoId": d.RepoID, "projectId": d.ProjectID, "application": d.Application, "version": d.Version,
		"priority": d.Priority, "deployHold": d.DeployHold, "releaseRequestQualifiedId": d.RequestQualifiedID}
	if d.RepoName != "" {
		ask["repoName"] = d.RepoName
	}
	if d.IdempotencyKey != "" {
		ask["idempotencyKey"] = d.IdempotencyKey
	}
	body, err := json.Marshal(ask)
	if err != nil {
		return err
	}
	status, raw, err := c.post(ctx, "/deployments/api/events/software-released", body)
	switch {
	case err != nil:
		return fmt.Errorf("%w: %v", ErrUnavailable, err)
	case status == http.StatusBadRequest:
		return fmt.Errorf("%w: %s", requests.ErrDeployRefused, strings.TrimSpace(string(raw)))
	case status != http.StatusAccepted:
		return fmt.Errorf("%w: deployments answered %d", ErrUnavailable, status)
	}
	return nil
}

// post sends a JSON body: the call site of the host check and of Deploy.
func (c *Client) post(ctx context.Context, path string, body []byte) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+path, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	client := *c.HTTP
	client.Timeout = hostCheckTimeout
	res, err := client.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("deployments: POST %s: %w", path, err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return 0, nil, fmt.Errorf("deployments: POST %s: %w", path, err)
	}
	return res.StatusCode, raw, nil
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
