package deployments

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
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

func TestCheckHostClaimsSendsTheFileAndReadsTheProblems(t *testing.T) {
	var gotMethod, gotPath, gotType string
	var got map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath, gotType = r.Method, r.URL.Path, r.Header.Get("Content-Type")
		_ = json.NewDecoder(r.Body).Decode(&got)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"application":"qits-projects","problems":["the dev host ` + "`projects`" + ` is claimed by both qits-projects and qits-projects-goservice"]}`))
	}))
	defer srv.Close()

	c := &Client{BaseURL: srv.URL, HTTP: srv.Client()}
	if _, err := c.CheckHostClaims(context.Background(), "qits-x", "", ""); err != nil {
		t.Fatal(err)
	}
	if _, told := got["project"]; told {
		t.Fatalf("no project is told as one: %+v", got)
	}
	problems, err := c.CheckHostClaims(context.Background(), "qits-projects-service", " qits ", "host: projects\n")
	if err != nil {
		t.Fatalf("CheckHostClaims: %v", err)
	}
	if gotMethod != http.MethodPost || gotPath != "/deployments/api/host-claims/check" || gotType != "application/json" {
		t.Fatalf("unexpected request: %s %s (%s)", gotMethod, gotPath, gotType)
	}
	if got["repository"] != "qits-projects-service" || got["declaration"] != "host: projects\n" || got["project"] != "qits" {
		t.Fatalf("unexpected body: %+v", got)
	}
	if len(problems) != 1 || !strings.Contains(problems[0], "claimed by both qits-projects and qits-projects-goservice") {
		t.Fatalf("unexpected problems: %+v", problems)
	}
}

func TestCheckHostClaimsNoProblemsIsEmpty(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"application":"qits-x","problems":[]}`))
	}))
	defer srv.Close()

	problems, err := (&Client{BaseURL: srv.URL, HTTP: srv.Client()}).CheckHostClaims(context.Background(), "qits-x", "", "")
	if err != nil || len(problems) != 0 {
		t.Fatalf("want no problems, got %+v, %v", problems, err)
	}
}

func TestCheckHostClaimsFailsClosed(t *testing.T) {
	for name, answer := range map[string]struct {
		status int
		body   string
	}{
		"unreadable runtime": {http.StatusServiceUnavailable, `{"error":"nothing was checked"}`},
		"not yet deployed":   {http.StatusNotFound, ``},
		"no problems array":  {http.StatusOK, `{"application":"qits-x"}`},
		"not json":           {http.StatusOK, `<html>`},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(answer.status)
				_, _ = w.Write([]byte(answer.body))
			}))
			defer srv.Close()
			_, err := (&Client{BaseURL: srv.URL, HTTP: srv.Client()}).CheckHostClaims(context.Background(), "qits-x", "qits", "host: x\n")
			if !errors.Is(err, ErrUnavailable) {
				t.Fatalf("want ErrUnavailable, got %v", err)
			}
		})
	}
	if _, err := (*Client)(nil).CheckHostClaims(context.Background(), "qits-x", "", ""); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("a nil client: want ErrUnavailable, got %v", err)
	}
}
