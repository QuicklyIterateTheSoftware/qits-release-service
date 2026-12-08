package requests_test

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// deployed hands the deployment listener one verdict.
// and runs the release pass that acts on it.
func deployed(t *testing.T, s *requests.Service, name string, payload map[string]any) {
	t.Helper()
	raw, _ := json.Marshal(payload)
	if err := s.DeploymentsListener().Handle(ctx, nil, eventstream.Frame{ID: "d1", Name: name, Payload: string(raw)}); err != nil {
		t.Fatal(err)
	}
	if err := s.ReleasePass(ctx); err != nil {
		t.Fatal(err)
	}
}

// A tag that deploys waits for qits-deployments' verdict on its application
// (deployments.yml's application:) at its version. A failed deployment
// keeps the request RELEASED and retryable; an active one merges the tag
// into main and finalizes the request. A variant's verdict, another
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
	// A late or replayed verdict after FAILED never counts: only the
	// DEPLOY rerun re-arms it.
	deployed(t, s, requests.NameDeploymentActive, map[string]any{"applicationName": "qits-ci", "version": version})
	if got = get(t, s, v.ID); got.State != requests.Released || *got.Release.DeployState != requests.PhaseFailed {
		t.Fatalf("a verdict after FAILED counted: %s %+v", got.State, got.Release)
	}
	rel, err := store.New(s.DB).GetLatestRelease(ctx, v.ID)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := store.New(s.DB).RearmReleaseDeploy(ctx, store.RearmReleaseDeployParams{ID: rel.ID, UpdatedAt: time.Now()}); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	deployed(t, s, requests.NameDeploymentActive, map[string]any{"applicationName": "qits-ci", "version": version})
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
