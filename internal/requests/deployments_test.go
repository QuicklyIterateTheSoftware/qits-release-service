package requests_test

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-release-service/internal/requests"
)

// deployed hands the deployment listener one verdict.
// and runs the release pass that acts on it.
func deployed(t *testing.T, s *requests.Service, name string, payload map[string]any) {
	t.Helper()
	raw, _ := json.Marshal(payload)
	// The eventstream hands a tx of its own database, where none of this
	// service's tables are: a tx that sees none stands for it.
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "set local search_path to pg_catalog"); err != nil {
		t.Fatal(err)
	}
	if err := s.DeploymentsListener().Handle(ctx, tx, eventstream.Frame{ID: "d1", Name: name, Payload: string(raw)}); err != nil {
		t.Fatal(err)
	}
	if err := s.ReleasePass(ctx); err != nil {
		t.Fatal(err)
	}
}

// A tag that deploys waits for qits-deployments' verdict on its application
// (deployments.yml's application:) at its version. A failed deployment
// keeps the request RELEASED and retryable; an active one, even after a
// failure, merges the tag into main and finalizes the request; nothing
// counts after it. A variant's verdict, another
// version and a payload that does not decode change nothing.
func TestTheDeploymentVerdictFinalizes(t *testing.T) {
	l := (&requests.Service{}).DeploymentsListener()
	if l.ConsumerID != "release-deployments" || !slices.Equal(l.Names, []string{"DeploymentActive", "DeploymentFailed"}) {
		t.Fatalf("%+v", l)
	}
	_, s, gh := releasing(t, false)
	gh.SetFile(repo, ".config/qits/deployments.yml", "application: qits-ci\n")
	v := toReady(t, s, gh)
	got := get(t, s, v.ID)
	if got.Version == nil {
		t.Fatalf("%s %s %+v", got.State, text(got.Detail), got.Release)
	}
	version := *got.Version
	if got.State != requests.Released || got.Release.Stage != requests.StageDeploying || !strings.Contains(text(got.Release.DeployDetail), "qits-ci "+version) {
		t.Fatalf("%s %+v", got.State, got.Release)
	}
	deployed(t, s, requests.NameDeploymentActive, map[string]any{"applicationName": "qits-ci", "version": version, "variant": "blue"})
	deployed(t, s, requests.NameDeploymentActive, map[string]any{"applicationName": "qits-ci", "version": "1.1.1"})
	deployed(t, s, requests.NameDeploymentActive, map[string]any{"applicationName": "other", "version": version})
	deployed(t, s, requests.NameDeploymentActive, map[string]any{"version": version})
	if err := s.DeploymentsListener().Handle(ctx, nil, eventstream.Frame{ID: "d2", Name: requests.NameDeploymentActive, Payload: "{"}); err != nil {
		t.Fatal(err)
	}
	if got = get(t, s, v.ID); got.Release.Stage != requests.StageDeploying || got.Release.DeployState == nil || *got.Release.DeployState != requests.PhasePending {
		t.Fatalf("%+v", got.Release)
	}
	deployed(t, s, requests.NameDeploymentFailed, map[string]any{"applicationName": "qits-ci", "version": version, "status": "ROLLED_BACK", "detail": "health check failed\nmore"})
	if got = get(t, s, v.ID); got.State != requests.Released || !got.Retryable || text(got.Release.DeployDetail) != "ROLLED_BACK: health check failed" {
		t.Fatalf("%s %v %+v", got.State, got.Retryable, got.Release)
	}
	// Java's rule (ReleaseFinalization.java:474-481): a failure counts
	// while nothing went live, so a second one replaces the first.
	deployed(t, s, requests.NameDeploymentFailed, map[string]any{"applicationName": "qits-ci", "version": version, "status": "FAILED", "detail": "again"})
	if got = get(t, s, v.ID); got.State != requests.Released || text(got.Release.DeployDetail) != "FAILED: again" {
		t.Fatalf("%s %+v", got.State, got.Release)
	}
	// Java's rule (ReleaseFinalization.java:378-393, qits-1690): a redeploy
	// that went live after a failure clears it, and the tag merges. Any
	// environment counts (ReleaseFinalization.java:205-208): the event's
	// environment is not read.
	deployed(t, s, requests.NameDeploymentActive, map[string]any{"applicationName": "qits-ci", "version": version, "environmentName": "prod"})
	if got = get(t, s, v.ID); got.State != requests.Finalized || got.MergedToMainAt == nil {
		t.Fatalf("%s %s %+v", got.State, text(got.Detail), got.Release)
	}
	merges := len(gh.Merges())
	deployed(t, s, requests.NameDeploymentActive, map[string]any{"applicationName": "qits-ci", "version": version})
	deployed(t, s, requests.NameDeploymentFailed, map[string]any{"applicationName": "qits-ci", "version": version})
	if got = get(t, s, v.ID); got.State != requests.Finalized || *got.Release.DeployState != requests.PhasePassed || len(gh.Merges()) != merges {
		t.Fatalf("a replayed verdict counted: %s %+v", got.State, got.Release)
	}
}

// Without application: in deployments.yml, the repository's name is it.
func TestTheApplicationIsTheRepositoryByDefault(t *testing.T) {
	_, s, gh := releasing(t, false)
	gh.SetFile(repo, ".config/qits/deployments.yml", "host: ci\n")
	v := toReady(t, s, gh)
	deployed(t, s, requests.NameDeploymentActive, map[string]any{"applicationName": "qits-ci-service", "version": *get(t, s, v.ID).Version})
	if got := get(t, s, v.ID); got.State != requests.Finalized {
		t.Fatalf("%s %+v", got.State, got.Release)
	}
}
