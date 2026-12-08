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
func deployed(t *testing.T, s *requests.Service, name string, payload map[string]any) {
	t.Helper()
	raw, _ := json.Marshal(payload)
	if err := s.DeploymentsListener().Handle(ctx, nil, eventstream.Frame{ID: "d1", Name: name, Payload: string(raw)}); err != nil {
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
	if _, err := s.DB.Exec(ctx, `update release_release set deploy_state = 'PENDING' where request_id = $1`, v.ID); err != nil {
		t.Fatal(err)
	}
	deployed(t, s, requests.NameDeploymentActive, map[string]any{"applicationName": "qits-ci", "version": version})
	if got = get(t, s, v.ID); got.State != requests.Finalized || got.MergedToMainAt == nil {
		t.Fatalf("%s %s %+v", got.State, text(got.Detail), got.Release)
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
