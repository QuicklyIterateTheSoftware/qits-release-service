package deployments

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestForReleaseReadsDeploymentRequests(t *testing.T) {
	var gotPath, gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"deploymentRequests": [
				{
					"id": "00000000-0000-4000-8000-000000000001",
					"applicationName": "contract-app-00000001",
					"variant": null,
					"variants": ["private"],
					"version": "2026.101.120000",
					"qualityGate": "MET",
					"gateDetail": null,
					"createdAt": "2026-01-01T00:00:00Z",
					"gateSettledAt": "2026-01-01T00:00:00Z",
					"deploymentStatus": "ACTIVE",
					"deployHold": false
				}
			]
		}`))
	}))
	defer srv.Close()

	c := &Client{BaseURL: srv.URL, HTTP: srv.Client()}
	rows, err := c.ForRelease(context.Background(), "repo-1", "2026.101.120000")
	if err != nil {
		t.Fatalf("ForRelease: %v", err)
	}
	if gotPath != "/deployments/api/deployment-requests" || gotQuery != "repoId=repo-1&version=2026.101.120000" {
		t.Fatalf("unexpected request: %s?%s", gotPath, gotQuery)
	}
	if len(rows) != 1 || rows[0].ID != "00000000-0000-4000-8000-000000000001" {
		t.Fatalf("unexpected rows: %+v", rows)
	}
	if rows[0].DeploymentStatus == nil || *rows[0].DeploymentStatus != "ACTIVE" {
		t.Fatalf("unexpected status: %+v", rows[0].DeploymentStatus)
	}
	if len(rows[0].Variants) != 1 || rows[0].Variants[0] != "private" {
		t.Fatalf("unexpected variants: %+v", rows[0].Variants)
	}
}

func TestForReleaseEmptyArrayIsNotAnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"deploymentRequests": []}`))
	}))
	defer srv.Close()

	c := &Client{BaseURL: srv.URL, HTTP: srv.Client()}
	rows, err := c.ForRelease(context.Background(), "repo-1", "2026.101.120000")
	if err != nil || len(rows) != 0 {
		t.Fatalf("expected empty slice with nil error, got %+v, %v", rows, err)
	}
}

func TestForReleaseFailsClosedOnErrors(t *testing.T) {
	for name, body := range map[string]struct {
		status int
		body   string
	}{
		"non-200":       {http.StatusServiceUnavailable, `{}`},
		"missing array": {http.StatusOK, `{}`},
		"invalid json":  {http.StatusOK, `not-json`},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(body.status)
				_, _ = w.Write([]byte(body.body))
			}))
			defer srv.Close()
			c := &Client{BaseURL: srv.URL, HTTP: srv.Client()}
			if _, err := c.ForRelease(context.Background(), "repo-1", "2026.101.120000"); !errors.Is(err, ErrUnavailable) {
				t.Fatalf("expected ErrUnavailable, got %v", err)
			}
		})
	}
	var nilClient *Client
	if _, err := nilClient.ForRelease(context.Background(), "repo-1", "2026.101.120000"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("expected ErrUnavailable on nil client, got %v", err)
	}
}
