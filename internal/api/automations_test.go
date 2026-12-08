package api_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// The automations APIs (qits-3378): the bump ask, the list, regenerate,
// waive and the dependency changes, in the Java envelopes.
func TestTheAutomationsAPIs(t *testing.T) {
	env := testkit.Start(t)
	env.Deps.Requests.Automations = requests.StoredAutomations{Service: env.Deps.Requests}
	env.Githost.AddRepository(testkit.Repo{ID: "r1", ProjectID: "p1", ProjectSlug: "qits", Name: "qits-ci-service", ShortSlug: "ci"})
	env.Githost.Push("r1", "maintenance/bump")
	sys := client{t, env, env.Idp.Mint(t, "qits:system")}
	person := client{t, env, env.Idp.MintWith(t, map[string]any{"preferred_username": "alice", "credential_type": "cli"}, "qits:admin")}

	code, body := sys.do("POST", base, `{"branch":"maintenance/bump","changes":[{"ecosystem":"npm","manifestPath":"package.json","name":"@qits/a","from":"1","to":"2"}]}`)
	if code != http.StatusOK || field(body, "placement", "outcome") != requests.Created {
		t.Fatalf("the bump ask: %d %v", code, body)
	}
	id, sha := field(body, "request", "id").(string), field(body, "request", "mergedSha").(string)
	if code, body := sys.do("POST", base, `{"branch":"maintenance/bump","changes":{}}`); code != http.StatusBadRequest {
		t.Fatalf("bad changes: %d %v", code, body)
	}
	if code, body := sys.do("GET", base+"/"+id+"/dependency-changes", ""); code != http.StatusOK || len(field(body, "dependencies").([]any)) != 1 {
		t.Fatalf("changes: %d %v", code, body)
	}
	if code, body := sys.do("GET", base+"/"+id+"/automations", ""); code != http.StatusOK || field(body, "foldSha") != sha {
		t.Fatalf("list: %d %v", code, body)
	}
	if code, body := sys.do("POST", base+"/"+id+"/automations/nope/runs", ""); code != http.StatusNotFound {
		t.Fatalf("an unknown kind: %d %v", code, body)
	}
	q := store.New(env.Deps.DB)
	if _, err := q.InsertAutomationFold(context.Background(), store.InsertAutomationFoldParams{RequestID: id, Sha: sha, DecidedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	a, err := q.InsertAutomation(context.Background(), store.InsertAutomationParams{ID: "a1", RequestID: id, Sha: sha, Kind: "cli-tapes",
		State: "FAILED", Trigger: "FOLD", CreatedAt: time.Now()})
	if err != nil || a.ID != "a1" {
		t.Fatal(err)
	}
	if code, body := sys.do("POST", base+"/"+id+"/automations/cli-tapes/runs", ""); code != http.StatusAccepted || body["id"] != "a1" {
		t.Fatalf("regenerate: %d %v", code, body)
	}
	if code, body := person.do("POST", base+"/"+id+"/automations/waivers", `{"foldSha":"`+sha+`","reason":"flake"}`); code != http.StatusOK ||
		field(body, "request", "id") != id {
		t.Fatalf("waive: %d %v", code, body)
	}
	if code, body := person.do("POST", base+"/"+id+"/automations/waivers", `[`); code != http.StatusBadRequest {
		t.Fatalf("a bad body: %d %v", code, body)
	}
}
