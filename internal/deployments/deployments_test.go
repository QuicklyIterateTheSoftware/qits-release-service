package deployments

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/requests"
)

// Every field has a value of its own, so that one that is left out or read
// from another is noticed (qits-5617). The second request holds its id only:
// what qits-deployments leaves out stays unset, and the order stays.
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
					"deploymentStatus": "ACTIVE",
					"createdAt": "2026-01-01T00:00:01Z",
					"qualityGate": "UNMET",
					"gateSettledAt": "2026-01-01T00:00:02Z",
					"gateDetail": "declined by an-operator: the change is wrong",
					"deployHold": true,
					"declinedBy": "an-operator",
					"declinedAt": "2026-01-01T00:00:03Z",
					"variants": ["private", " ", "public"]
				},
				{"id": "00000000-0000-4000-8000-000000000002", "deploymentStatus": null, "declinedAt": null}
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
	str := func(s string) *string { return &s }
	hold := true
	full := requests.DeploymentRequestView{
		ID:               "00000000-0000-4000-8000-000000000001",
		DeploymentStatus: str("ACTIVE"),
		CreatedAt:        str("2026-01-01T00:00:01Z"),
		QualityGate:      str("UNMET"),
		GateSettledAt:    str("2026-01-01T00:00:02Z"),
		GateDetail:       str("declined by an-operator: the change is wrong"),
		DeployHold:       &hold,
		DeclinedBy:       str("an-operator"),
		DeclinedAt:       str("2026-01-01T00:00:03Z"),
		Variants:         []string{"private", "public"},
	}
	// A field added to the view belongs into the answer above and into full.
	for i, v := 0, reflect.ValueOf(full); i < v.NumField(); i++ {
		if v.Field(i).IsZero() {
			t.Errorf("the test gives %s no value", v.Type().Field(i).Name)
		}
	}
	want := []requests.DeploymentRequestView{full, {ID: "00000000-0000-4000-8000-000000000002"}}
	if !reflect.DeepEqual(rows, want) {
		got, _ := json.Marshal(rows)
		wanted, _ := json.Marshal(want)
		t.Fatalf("unexpected rows:\n got %s\nwant %s", got, wanted)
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

func TestDeployAsksForTheReleasedVersion(t *testing.T) {
	var got map[string]any
	status := http.StatusAccepted
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/deployments/api/events/software-released" {
			t.Errorf("%s %s", r.Method, r.URL.Path)
		}
		got = nil
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Error(err)
		}
		w.WriteHeader(status)
		if status != http.StatusAccepted {
			_, _ = w.Write([]byte("Invalid application name"))
		}
	}))
	c := &Client{BaseURL: srv.URL, HTTP: srv.Client()}
	d := requests.Redeployment{RepoID: "r1", ProjectID: "p1", RepoName: "qits-x-service", Application: "qits-x", Version: "2026.101.1",
		Priority: "HIGH", RequestQualifiedID: "qits-x-service-rr-1", DeployHold: true, IdempotencyKey: "qits-x-service-rr-1/DEPLOY/7"}
	if err := c.Deploy(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	for k, want := range map[string]any{"repoId": "r1", "projectId": "p1", "repoName": "qits-x-service", "application": "qits-x",
		"version": "2026.101.1", "priority": "HIGH", "releaseRequestQualifiedId": "qits-x-service-rr-1", "deployHold": true,
		"idempotencyKey": "qits-x-service-rr-1/DEPLOY/7"} {
		if got[k] != want {
			t.Errorf("%s is %v, want %v", k, got[k], want)
		}
	}
	keyless := d
	keyless.IdempotencyKey = ""
	if err := c.Deploy(context.Background(), keyless); err != nil {
		t.Fatal(err)
	}
	if key, sent := got["idempotencyKey"]; sent || got["version"] != "2026.101.1" {
		t.Errorf("without a key the ask carries %v: %v", key, got)
	}
	status = http.StatusBadRequest
	if err := c.Deploy(context.Background(), d); !errors.Is(err, requests.ErrDeployRefused) || !strings.Contains(err.Error(), "Invalid application name") {
		t.Fatal(err)
	}
	for _, status = range []int{http.StatusForbidden, http.StatusServiceUnavailable} {
		if err := c.Deploy(context.Background(), d); !errors.Is(err, ErrUnavailable) || errors.Is(err, requests.ErrDeployRefused) {
			t.Fatal(status, err)
		}
	}
	srv.Close()
	if err := c.Deploy(context.Background(), d); !errors.Is(err, ErrUnavailable) {
		t.Fatal(err)
	}
}
