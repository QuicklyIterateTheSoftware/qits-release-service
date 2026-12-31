// Package projects is this service's client of qits-projects: the list of
// the projects, which finds one by its name, and the work API, for the
// MAINTENANCE ticket of a review thread nobody could be told about and the
// comments later ones add to it (qits-3639), and for the BUG ticket of a
// flaky test (qits-4741). Every call
// carries the service's own bearer (qits:system).
package projects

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
)

// Ticket is a ticket to file (WorkCreate): archetype TICKET.
type Ticket struct {
	Archetype   string `json:"archetype"`
	Project     string `json:"project"`
	TicketType  string `json:"ticketType"`
	Title       string `json:"title"`
	Impetus     string `json:"impetus"`
	Description string `json:"description"`
}

// Project is a project, as far as a name needs it.
type Project struct {
	// ID is the project's UUID: a request names its project by it where
	// it names no slug.
	ID   string `json:"id"`
	Slug string `json:"slug"`
	Name string `json:"name"`
}

// WorkItem is a work item's identity and title, as release notes read it.
type WorkItem struct {
	QualifiedID string `json:"qualifiedId"`
	Title       string `json:"title"`
}

// ErrNotFound is a work item, or a project, the work API does not have.
var ErrNotFound = errors.New("projects: not found")

// Client calls qits-projects.
type Client struct {
	// BaseURL is qits-projects' origin, e.g. https://projects.qits.<domain>.
	BaseURL string
	// HTTP makes the calls; it adds the bearer.
	HTTP *http.Client
}

// New returns a client for qits-projects at base, sending the bearer of tokens.
func New(base string, tokens httpx.TokenSource) *Client {
	base = strings.TrimRight(base, "/")
	t := &httpx.Transport{Tokens: tokens, AllowedHosts: []string{base}}
	return &Client{BaseURL: base, HTTP: &http.Client{Transport: t, Timeout: 30 * time.Second}}
}

// Projects reads every project.
func (c *Client) Projects(ctx context.Context) ([]Project, error) {
	return listProjects[Project](ctx, c)
}

// ProjectID is the id of the project with this slug; ErrNotFound when no
// project has it. It is the one place that reads a project's id: a caller's
// token, a step's token and its lease name a project by it, and the githost names a
// repository's project by its slug only (qits-4962).
func (c *Client) ProjectID(ctx context.Context, slug string) (string, error) {
	all, err := listProjects[struct{ ID, Slug string }](ctx, c)
	if err != nil {
		return "", err
	}
	for _, p := range all {
		if p.Slug != slug {
			continue
		}
		if p.ID == "" {
			return "", fmt.Errorf("projects: the project %s is listed without its id", slug)
		}
		return p.ID, nil
	}
	return "", ErrNotFound
}

func listProjects[T any](ctx context.Context, c *Client) ([]T, error) {
	status, raw, err := c.do(ctx, http.MethodGet, "/projects/api/projects", nil)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, answered(status, raw)
	}
	var out struct {
		Entries []struct {
			Project T `json:"project"`
		} `json:"entries"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("projects: a project list that is no JSON: %w", err)
	}
	all := make([]T, 0, len(out.Entries))
	for _, e := range out.Entries {
		all = append(all, e.Project)
	}
	return all, nil
}

// CreateTicket files t and answers its qualified id.
func (c *Client) CreateTicket(ctx context.Context, t Ticket) (string, error) {
	body, _ := json.Marshal(t)
	status, raw, err := c.do(ctx, http.MethodPost, "/projects/api/work", body)
	if err != nil {
		return "", err
	}
	if status != http.StatusCreated && status != http.StatusOK {
		return "", answered(status, raw)
	}
	var out struct {
		QualifiedID string `json:"qualifiedId"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.QualifiedID == "" {
		return "", fmt.Errorf("projects: a created work item without its qualified id: %s", clip(raw))
	}
	return out.QualifiedID, nil
}

// Comment adds a comment to a work item; ErrNotFound when it is not there.
func (c *Client) Comment(ctx context.Context, qualifiedID, body string) error {
	raw, _ := json.Marshal(map[string]string{"body": body})
	status, answer, err := c.do(ctx, http.MethodPost, "/projects/api/work/"+url.PathEscape(qualifiedID)+"/comments", raw)
	switch {
	case err != nil:
		return err
	case status == http.StatusNotFound:
		return ErrNotFound
	case status != http.StatusOK && status != http.StatusCreated:
		return answered(status, answer)
	}
	return nil
}

// Status is a work item's status, such as IMPLEMENTING or DONE; ErrNotFound
// when it is not there.
func (c *Client) Status(ctx context.Context, qualifiedID string) (string, error) {
	status, raw, err := c.do(ctx, http.MethodGet, "/projects/api/work/"+url.PathEscape(qualifiedID), nil)
	switch {
	case err != nil:
		return "", err
	case status == http.StatusNotFound:
		return "", ErrNotFound
	case status != http.StatusOK:
		return "", answered(status, raw)
	}
	var out struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.Status == "" {
		return "", fmt.Errorf("projects: a work item without its status: %s", clip(raw))
	}
	return out.Status, nil
}

// WorkItem reads a work item's qualified id and title; ErrNotFound when it is
// not there.
func (c *Client) WorkItem(ctx context.Context, qualifiedID string) (WorkItem, error) {
	status, raw, err := c.do(ctx, http.MethodGet, "/projects/api/work/"+url.PathEscape(qualifiedID), nil)
	switch {
	case err != nil:
		return WorkItem{}, err
	case status == http.StatusNotFound:
		return WorkItem{}, ErrNotFound
	case status != http.StatusOK:
		return WorkItem{}, answered(status, raw)
	}
	var out WorkItem
	if err := json.Unmarshal(raw, &out); err != nil || out.QualifiedID == "" {
		return WorkItem{}, fmt.Errorf("projects: a work item without its qualified id: %s", clip(raw))
	}
	return out, nil
}

func (c *Client) do(ctx context.Context, method, path string, body []byte) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.HTTP.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("projects: %s %s: %w", method, path, err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return 0, nil, fmt.Errorf("projects: %s %s: %w", method, path, err)
	}
	return res.StatusCode, raw, nil
}

func answered(status int, body []byte) error {
	return fmt.Errorf("projects answered %d: %s", status, clip(body))
}

func clip(body []byte) string {
	text := strings.TrimSpace(string(body))
	if len(text) > 300 {
		text = text[:300] + "…"
	}
	return text
}
