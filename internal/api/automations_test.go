package api_test

import (
	"context"
	"net/http"
	"strings"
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

// A QA rerun asks the fold's failed automations again (qits-4060): a
// request the automations gate REJECTED before its build started (the bump
// refused, no step ran, no fold worktree to move) is not a 409; the bump is
// REQUESTED again and the request waits for it. A kind owed a BuildKit
// builder stays FAILED. With nothing failed, a fold not checked out is
// still a 409.
func TestAQARerunAsksFailedAutomationsAgain(t *testing.T) {
	env := testkit.Start(t)
	env.Deps.Requests.Automations = requests.StoredAutomations{Service: env.Deps.Requests}
	env.Githost.AddRepository(testkit.Repo{ID: "r1", ProjectID: "p1", ProjectSlug: "qits", Name: "qits-ci-service", ShortSlug: "ci"})
	env.Githost.Push("r1", "maintenance/bump")
	sys := client{t, env, env.Idp.Mint(t, "qits:system")}
	person := client{t, env, env.Idp.MintWith(t, map[string]any{"preferred_username": "alice", "credential_type": "cli"}, "qits:admin")}
	code, body := sys.do("POST", base, `{"branch":"maintenance/bump","changes":[{"ecosystem":"npm","manifestPath":"package.json","name":"@qits/a","from":"1","to":"2"}]}`)
	if code != http.StatusOK {
		t.Fatalf("the bump ask: %d %v", code, body)
	}
	id, sha := field(body, "request", "id").(string), field(body, "request", "mergedSha").(string)
	ctx, q := context.Background(), store.New(env.Deps.DB)
	if _, err := q.InsertAutomationFold(ctx, store.InsertAutomationFoldParams{RequestID: id, Sha: sha, DecidedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	const why = "refusing to bump ${x}: it is defined in pom.xml, not in a/pom.xml"
	for kind, failure := range map[string][]byte{"dependency-bump": nil, "cli-tapes": []byte(`{"step":"automation/run cli-tapes","reason":"BUILDKIT"}`)} {
		a, err := q.InsertAutomation(ctx, store.InsertAutomationParams{ID: kind, RequestID: id, Sha: sha, Kind: kind, State: "REQUESTED",
			Trigger: "FOLD", CreatedAt: time.Now()})
		if err != nil {
			t.Fatal(err)
		}
		detail := why
		if failure != nil {
			detail = "owed"
		}
		if _, err := q.UpdateAutomation(ctx, store.UpdateAutomationParams{ID: a.ID, State: "FAILED", Detail: &detail, Paths: []string{},
			Failure: failure, UpdatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	if err := env.Deps.Requests.Evaluate(ctx, id); err != nil {
		t.Fatal(err)
	}
	if code, body := sys.do("GET", base+"/"+id, ""); code != http.StatusOK || field(body, "request", "state") != "REJECTED" ||
		!strings.Contains(field(body, "request", "detail").(string), "Dependency bump ("+why+")") {
		t.Fatalf("rejected: %d %v", code, body)
	}
	if code, body := person.do("POST", base+"/"+id+"/pipeline/QA/rerun", ""); code != http.StatusOK || field(body, "request", "state") != "FOLDED" {
		t.Fatalf("rerun: %d %v", code, body)
	}
	bump, _ := q.GetAutomation(ctx, store.GetAutomationParams{RequestID: id, Sha: sha, Kind: "dependency-bump"})
	if bump.State != "REQUESTED" || bump.Detail == nil || *bump.Detail != "asked again by alice" {
		t.Fatalf("%+v", bump)
	}
	if tapes, _ := q.GetAutomation(ctx, store.GetAutomationParams{RequestID: id, Sha: sha, Kind: "cli-tapes"}); tapes.State != "FAILED" {
		t.Fatalf("%+v", tapes)
	}
	// Nothing failed now: the fold not checked out refuses as before.
	if code, body := person.do("POST", base+"/"+id+"/pipeline/QA/rerun", ""); code != http.StatusConflict {
		t.Fatalf("again: %d %v", code, body)
	}
}
