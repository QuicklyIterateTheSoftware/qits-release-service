package requests_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	auto "qits.wohlben.eu/qits-release-service/internal/automations"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"qits.wohlben.eu/qits-release-service/internal/events"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// stored opens a request on one branch with the stored automations as its
// gate, and answers it with its fold.
func stored(t *testing.T) (*requests.Service, *store.Queries, requests.View, *testkit.Githost) {
	t.Helper()
	_, s, gh := setup(t)
	s.Automations = requests.StoredAutomations{Service: s}
	v := open(t, s, branch(gh, "ticket/qits-1")).Request
	if v.MergedSha == nil {
		t.Fatal("no fold")
	}
	return s, store.New(s.DB), v, gh
}

// decided stores the fold's decision and one row per kind and state.
func decided(t *testing.T, q *store.Queries, v requests.View, kinds map[string]string) {
	t.Helper()
	if _, err := q.InsertAutomationFold(ctx, store.InsertAutomationFoldParams{RequestID: v.ID, Sha: *v.MergedSha, DecidedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	for kind, state := range kinds {
		a, err := q.InsertAutomation(ctx, store.InsertAutomationParams{ID: kind, RequestID: v.ID, Sha: *v.MergedSha, Kind: kind,
			State: "REQUESTED", Trigger: "FOLD", CreatedAt: time.Now()})
		if err != nil {
			t.Fatal(err)
		}
		setState(t, q, a, state, nil)
	}
}

func setState(t *testing.T, q *store.Queries, a store.ReleaseAutomation, state string, result *string) {
	t.Helper()
	detail := "set by the test"
	var failure []byte
	switch state {
	case "FAILED":
		failure = []byte(`{"step":"automation/run x","reason":"MEMORY","excerpt":"killed"}`)
	case "OWED": // a FAILED row whose run step was owed a BuildKit builder (qits-3750)
		state, failure = "FAILED", []byte(`{"step":"automation/run cli-tapes","reason":"BUILDKIT","excerpt":"Owed"}`)
	}
	gen := int64(1)
	if _, err := q.UpdateAutomation(ctx, store.UpdateAutomationParams{ID: a.ID, State: state, Detail: &detail, Generation: &gen,
		ResultSha: result, Paths: []string{}, Failure: failure, UpdatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
}

func gate(t *testing.T, s *requests.Service, v requests.View) requests.Gate {
	t.Helper()
	r, err := store.New(s.DB).GetRequest(ctx, v.ID)
	if err != nil {
		t.Fatal(err)
	}
	g, err := requests.StoredAutomations{Service: s}.Gate(ctx, r, *v.MergedSha)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

// The gate is pending until the fold is decided and while a kind runs,
// failed when one failed, passed otherwise; a waiver passes it.
func TestTheStoredAutomationsGate(t *testing.T) {
	for _, c := range []struct {
		kinds  map[string]string
		state  string
		detail string
	}{
		{nil, requests.GatePassed, "No automation is owed"},
		{map[string]string{"cli-tapes": "RUNNING", "entity-diagram": "FRESH"}, requests.GatePending, "Waiting for: CLI tapes."},
		{map[string]string{"cli-tapes": "FAILED", "entity-diagram": "WAITING"}, requests.GateFailed, "Failed: CLI tapes (set by the test)."},
		{map[string]string{"entity-diagram": "DEFERRED", "cli-tapes": "NOT_APPLICABLE"}, requests.GatePassed, "QA checks: entity-diagram."},
		{map[string]string{"cli-tapes": "OWED", "entity-diagram": "FRESH"}, requests.GatePending, "Owed to the platform: CLI tapes"},
		{map[string]string{"cli-tapes": "OWED", "entity-diagram": "FAILED"}, requests.GateFailed, "Failed: Entity diagram (set by the test)."},
	} {
		s, q, v, _ := stored(t)
		if g := gate(t, s, v); g.State != requests.GatePending || !strings.Contains(g.Detail, "not decided") {
			t.Fatalf("undecided: %+v", g)
		}
		decided(t, q, v, c.kinds)
		if g := gate(t, s, v); g.State != c.state || !strings.Contains(g.Detail, c.detail) {
			t.Errorf("%v: %+v", c.kinds, g)
		}
	}
}

// failedWith fails the fold's kind before any step ran, as the drive does on
// a refusal: the reason in its detail, no generation and no failure.
func failedWith(t *testing.T, q *store.Queries, v requests.View, kind, detail string) {
	t.Helper()
	a, err := q.GetAutomation(ctx, store.GetAutomationParams{RequestID: v.ID, Sha: *v.MergedSha, Kind: kind})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.UpdateAutomation(ctx, store.UpdateAutomationParams{ID: a.ID, State: "FAILED", Detail: &detail, Paths: []string{},
		UpdatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
}

// A failed kind's gate quotes why it failed (qits-4060): a bump refused
// before any step ran has no step log to read it from, so the REJECTED
// request's detail carries the reason. Several failed kinds are joined
// with "; ", a kind with no detail keeps its label, and a long reason is
// clipped on a rune boundary so the request's detail still stores.
func TestAFailedKindQuotesItsReason(t *testing.T) {
	const why = "refusing to bump ${qits.x-golden-masters.version}: it is defined in pom.xml, not in a/pom.xml"
	s, q, v, _ := stored(t)
	decided(t, q, v, map[string]string{"dependency-bump": "REQUESTED", "cli-tapes": "FRESH"})
	failedWith(t, q, v, "dependency-bump", why)
	if g := gate(t, s, v); g.State != requests.GateFailed || g.Detail != "Failed: Dependency bump ("+why+")." {
		t.Fatalf("%+v", g)
	}
	if err := s.Evaluate(ctx, v.ID); err != nil {
		t.Fatal(err)
	}
	r, err := q.GetRequest(ctx, v.ID)
	if err != nil || r.State != requests.Rejected || !strings.Contains(text(r.Detail), "An automation failed on ") ||
		!strings.Contains(text(r.Detail), "Dependency bump ("+why+")") {
		t.Fatalf("%+v %v", r, err)
	}
	if g, _ := q.GetGate(ctx, store.GetGateParams{RequestID: v.ID, Sha: *v.MergedSha, Kind: requests.KindAutomations}); !strings.Contains(text(g.Detail), why) {
		t.Fatalf("%+v", g)
	}

	// Two failed kinds, one with no detail; and a reason as long as its row holds.
	failedWith(t, q, v, "cli-tapes", "")
	if g := gate(t, s, v); g.Detail != "Failed: CLI tapes; Dependency bump ("+why+")." {
		t.Fatalf("%+v", g)
	}
	failedWith(t, q, v, "dependency-bump", strings.Repeat("ä", 1990))
	g := gate(t, s, v)
	if g.State != requests.GateFailed || len(g.Detail) > 1003 || !utf8.ValidString(g.Detail) || !strings.Contains(g.Detail, "Dependency bump (ää") {
		t.Fatalf("%d %q", len(g.Detail), g.Detail)
	}
	if err := s.Evaluate(ctx, v.ID); err != nil {
		t.Fatal(err)
	}
	if r, _ := q.GetRequest(ctx, v.ID); r.State != requests.Rejected || !strings.Contains(text(r.Detail), "Dependency bump (ää") {
		t.Fatalf("%+v", r)
	}
}

// A QA rerun asks every failed kind of the fold again (qits-4060), as
// Regenerate asks one: a REJECTED request whose bump was refused before
// any step ran waits for its automations again. A kind owed a BuildKit
// builder stays FAILED; with nothing failed, nothing changes.
func TestRerunAutomations(t *testing.T) {
	s, q, v, _ := stored(t)
	kicks := 0
	s.KickAutomations = func() { kicks++ }
	if n, err := s.RerunAutomations(ctx, repo, v.ID, agent); err != nil || n != 0 {
		t.Fatalf("undecided: %d %v", n, err)
	}
	decided(t, q, v, map[string]string{"dependency-bump": "REQUESTED", "cli-tapes": "OWED", "entity-diagram": "FRESH"})
	failedWith(t, q, v, "dependency-bump", "refusing to bump ${x}: it is defined in pom.xml, not in a/pom.xml")
	if err := s.Evaluate(ctx, v.ID); err != nil {
		t.Fatal(err)
	}
	if r, _ := q.GetRequest(ctx, v.ID); r.State != requests.Rejected {
		t.Fatalf("%+v", r)
	}
	other := requests.Caller{Principal: "a2", Subject: "a2", Roles: []string{"qits:agent"}, Project: "p2", ContextKind: "workspace"}
	refusal(t, ignore(s.RerunAutomations(ctx, repo, v.ID, other)), http.StatusForbidden, "")
	n, err := s.RerunAutomations(ctx, repo, v.ID, agent)
	if err != nil || n != 1 || kicks != 1 {
		t.Fatalf("%d %v %d", n, err, kicks)
	}
	bump, _ := q.GetAutomation(ctx, store.GetAutomationParams{RequestID: v.ID, Sha: *v.MergedSha, Kind: "dependency-bump"})
	if bump.State != "REQUESTED" || text(bump.Detail) != "asked again by agent-1" || bump.Trigger != "MANUAL" || bump.Attempt != 2 {
		t.Fatalf("%+v", bump)
	}
	if tapes, _ := q.GetAutomation(ctx, store.GetAutomationParams{RequestID: v.ID, Sha: *v.MergedSha, Kind: "cli-tapes"}); tapes.State != "FAILED" {
		t.Fatalf("%+v", tapes)
	}
	// The gates were read again: the request waits for the bump.
	if r, _ := q.GetRequest(ctx, v.ID); r.State != requests.Folded || !strings.Contains(text(r.Detail), "Waiting for: Dependency bump") {
		t.Fatalf("%+v", r)
	}
	// Nothing failed (but the owed kind): nothing is asked, nothing kicked.
	if n, err := s.RerunAutomations(ctx, repo, v.ID, agent); err != nil || n != 0 || kicks != 1 {
		t.Fatalf("%d %v %d", n, err, kicks)
	}
	// A waived fold is left as it is.
	failedWith(t, q, v, "dependency-bump", "again")
	if _, err := s.Waive(ctx, repo, v.ID, *v.MergedSha, "known", alice); err != nil {
		t.Fatal(err)
	}
	if n, err := s.RerunAutomations(ctx, repo, v.ID, agent); err != nil || n != 0 {
		t.Fatalf("waived: %d %v", n, err)
	}
	if _, err := s.RerunAutomations(ctx, repo, "nope", agent); err == nil {
		t.Fatal("an unknown request")
	}
}

// Output that needs an approval names the kind and at most 20 paths; the
// entity map's path is release.yml's.
func TestTheStoredAutomationsRequirements(t *testing.T) {
	s, _, v, gh := stored(t)
	r, _ := store.New(s.DB).GetRequest(ctx, v.ID)
	a := requests.StoredAutomations{Service: s}
	changed := []string{"src/a.go", "tapes/golden/x.txt", "docs/entities.json"}
	for i := 0; i < 25; i++ {
		changed = append(changed, fmt.Sprintf("docs/database/t%d.md", i))
	}
	reqs, err := a.Requirements(ctx, r, *v.MergedSha, changed)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, q := range reqs {
		ids = append(ids, q.ID)
		if q.ID == "automation:entity-diagram" && (len(q.Detail) != 20 || len(q.Items) != 25 || !strings.Contains(q.Reason, "20 of 25")) {
			t.Fatalf("%+v", q)
		}
	}
	if !slices.Equal(ids, []string{"automation:cli-tapes", "automation:entity-diagram", "automation:entity-exposure"}) {
		t.Fatalf("%v", ids)
	}
	gh.SetFile(repo, ".config/qits/release.yml", "contracts:\n  entities: api/entities.json\n")
	reqs, err = a.Requirements(ctx, r, *v.MergedSha, []string{"docs/entities.json", "api/entities.json"})
	if err != nil || len(reqs) != 1 || reqs[0].Detail[0] != "api/entities.json" {
		t.Fatalf("%+v %v", reqs, err)
	}
}

// The list answers the fold's kinds; a waived failure reads WAIVED.
func TestTheAutomationsList(t *testing.T) {
	s, q, v, _ := stored(t)
	empty, err := s.AutomationList(ctx, repo, v.ID)
	if err != nil || len(empty.Automations) != 0 {
		t.Fatalf("%+v %v", empty, err)
	}
	decided(t, q, v, map[string]string{"cli-tapes": "FAILED"})
	row, err := q.InsertAutomation(ctx, store.InsertAutomationParams{ID: "ed", RequestID: v.ID, Sha: *v.MergedSha, Kind: "entity-diagram",
		State: "REQUESTED", Trigger: "FOLD", CreatedAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	setState(t, q, row, "COMMITTED", ptr(strings.Repeat("c", 40)))
	w, err := q.InsertWorktree(ctx, store.InsertWorktreeParams{RequestID: v.ID, Kind: "AUTO", Name: "auto", Path: "/workspace/auto/x",
		Branch: "rel/x/auto", UpdatedAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, st := range []struct{ phase, step, sha string }{{"automation", "run entity-diagram", *v.MergedSha},
		{"automation", "publish entity-diagram", *v.MergedSha}, {"automation", "run entity-diagram", strings.Repeat("e", 40)},
		{"build", "run entity-diagram", *v.MergedSha}} {
		run, err := q.InsertStepRun(ctx, store.InsertStepRunParams{RequestID: v.ID, WorktreeID: w.ID, Generation: 1, Phase: st.phase,
			Step: st.step, Owner: "platform", Sha: st.sha, Digest: "d", State: "SUCCEEDED", CreatedAt: time.Now()})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, strconv.FormatInt(run.ID, 10))
	}
	list, err := s.AutomationList(ctx, repo, v.ID)
	if err != nil || len(list.Automations) != 2 {
		t.Fatalf("%+v %v", list, err)
	}
	tapes, diagram := list.Automations[0], list.Automations[1]
	if tapes.State != "FAILED" || tapes.Failure == nil || tapes.Reason == nil || *tapes.Reason != "MEMORY" {
		t.Fatalf("%+v", tapes)
	}
	// The kind's step runs at the fold, oldest first; no bump job is named.
	if strings.Join(diagram.RunIds, " ") != ids[0]+" "+ids[1] || len(tapes.RunIds) != 0 || diagram.BumpID != nil {
		t.Fatalf("%+v", diagram)
	}
	if diagram.Branch == nil || *diagram.Branch != "rel/"+v.QualifiedID+"/auto/entity-diagram" {
		t.Fatalf("%+v", diagram)
	}
	if _, err := s.Waive(ctx, repo, v.ID, *v.MergedSha, "known flake", alice); err != nil {
		t.Fatal(err)
	}
	list, _ = s.AutomationList(ctx, repo, v.ID)
	if list.Automations[0].State != "WAIVED" || *list.Automations[0].Reason != "known flake" {
		t.Fatalf("%+v", list.Automations[0])
	}
	if _, err := s.AutomationList(ctx, repo, "nope"); err == nil {
		t.Fatal("an unknown request")
	}
}

// Regenerate owes a kind a run again, and refuses what Java refuses.
func TestRegenerate(t *testing.T) {
	s, q, v, _ := stored(t)
	refusal(t, ignore(s.Regenerate(ctx, repo, v.ID, "nope", system)), http.StatusNotFound, "No automation kind")
	refusal(t, ignore(s.Regenerate(ctx, repo, v.ID, "cli-tapes", system)), http.StatusConflict, "not decided yet")
	decided(t, q, v, map[string]string{"cli-tapes": "RUNNING", "entity-diagram": "NOT_APPLICABLE", "entity-exposure": "FAILED"})
	refusal(t, ignore(s.Regenerate(ctx, repo, v.ID, "cli-tapes", system)), http.StatusConflict, "already runs")
	refusal(t, ignore(s.Regenerate(ctx, repo, v.ID, "entity-diagram", system)), http.StatusConflict, "does not apply")
	other := requests.Caller{Principal: "a2", Subject: "a2", Roles: []string{"qits:agent"}, Project: "p2", ContextKind: "workspace"}
	refusal(t, ignore(s.Regenerate(ctx, repo, v.ID, "entity-exposure", other)), http.StatusForbidden, "")
	id, err := s.Regenerate(ctx, repo, v.ID, "entity-exposure", agent)
	if err != nil || id == "" {
		t.Fatal(err)
	}
	if a, _ := q.GetAutomation(ctx, store.GetAutomationParams{RequestID: v.ID, Sha: *v.MergedSha, Kind: "entity-exposure"}); a.State != "REQUESTED" ||
		!strings.Contains(*a.Detail, "agent-1") || a.Trigger != "MANUAL" {
		t.Fatalf("%+v", a)
	}
	if _, err := s.Withdraw(ctx, repo, v.ID, "done", system); err != nil {
		t.Fatal(err)
	}
	refusal(t, ignore(s.Regenerate(ctx, repo, v.ID, "entity-exposure", system)), http.StatusConflict, "WITHDRAWN")
	if _, err := s.Regenerate(ctx, repo, "nope", "cli-tapes", system); err == nil {
		t.Fatal("an unknown request")
	}
}

// Regenerate is the memory limit's ask (qits-3831): on a fold that deploys
// it stores the ask and owes the kind a run; a fold that deploys nothing is
// refused as any kind that does not apply.
func TestRegenerateAsksForAMemoryLimit(t *testing.T) {
	s, q, v, _ := stored(t)
	decided(t, q, v, map[string]string{auto.MemoryLimitKind: "NOT_APPLICABLE"})
	refusal(t, ignore(s.Regenerate(ctx, repo, v.ID, auto.MemoryLimitKind, agent)), http.StatusConflict, "does not apply")
	if asks, _ := q.ListAutomationAsks(ctx, v.ID); len(asks) != 0 {
		t.Fatalf("asked: %v", asks)
	}
	row, _ := q.GetAutomation(ctx, store.GetAutomationParams{RequestID: v.ID, Sha: *v.MergedSha, Kind: auto.MemoryLimitKind})
	if _, err := q.UpdateAutomation(ctx, store.UpdateAutomationParams{ID: row.ID, State: "NOT_APPLICABLE", Detail: ptr(auto.MemoryLimitUnasked),
		Paths: []string{}, UpdatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Regenerate(ctx, repo, v.ID, auto.MemoryLimitKind, by(agentOne, "tok-a")); err != nil {
		t.Fatal(err)
	}
	a, _ := q.GetAutomation(ctx, store.GetAutomationParams{RequestID: v.ID, Sha: *v.MergedSha, Kind: auto.MemoryLimitKind})
	if a.State != "REQUESTED" || a.Trigger != "MANUAL" || !strings.Contains(*a.Detail, "asked for a memory limit") {
		t.Fatalf("%+v", a)
	}
	if asks, _ := q.ListAutomationAsks(ctx, v.ID); len(asks) != 1 || asks[0] != auto.MemoryLimitKind {
		t.Fatalf("asks: %v", asks)
	}
	var asker string
	if err := s.DB.QueryRow(ctx, "select asked_by_agent_id from release_automation_ask where asked_by = 'tok-a'").Scan(&asker); err != nil || asker != agentOne {
		t.Fatalf("asked by %q: %v", asker, err)
	}
}

// A person or the platform's desk waives a failed or pending gate at the
// fold it names.
func TestWaive(t *testing.T) {
	s, q, v, _ := stored(t)
	sha := *v.MergedSha
	refusal(t, ignore(s.Waive(ctx, repo, v.ID, sha, "r", agent)), http.StatusForbidden, "an admin agent or the platform's delivery desk")
	refusal(t, ignore(s.Waive(ctx, repo, v.ID, "", "r", alice)), http.StatusBadRequest, "foldSha")
	refusal(t, ignore(s.Waive(ctx, repo, v.ID, strings.Repeat("a", 40), "r", alice)), http.StatusConflict, "re-read it")
	decided(t, q, v, map[string]string{"cli-tapes": "FRESH"})
	refusal(t, ignore(s.Waive(ctx, repo, v.ID, sha, "r", alice)), http.StatusConflict, "has passed")
	a, _ := q.GetAutomation(ctx, store.GetAutomationParams{RequestID: v.ID, Sha: sha, Kind: "cli-tapes"})
	setState(t, q, a, "FAILED", nil)
	waiver := desk
	waiver.Principal, waiver.Subject = "tok-desk-delivery-p1-x", "tok-desk-delivery-p1-x"
	waiver.AgentID = agentOne
	got, err := s.Waive(ctx, repo, v.ID, sha, "a known flake", waiver)
	if err != nil || got.ID != v.ID {
		t.Fatal(err)
	}
	if g := gate(t, s, v); g.State != requests.GatePassed || g.Detail != "The delivery desk waived the automations for this fold." {
		t.Fatalf("%+v", g)
	}
	if w, err := q.WaiverAt(ctx, store.WaiverAtParams{RequestID: v.ID, MergedSha: sha}); err != nil || text(w.ActorAgentID) != agentOne {
		t.Fatalf("%+v %v", w, err)
	}
	if _, err := s.Waive(ctx, repo, "nope", sha, "r", alice); err == nil {
		t.Fatal("an unknown request")
	}
	if _, err := s.Withdraw(ctx, repo, v.ID, "done", system); err != nil {
		t.Fatal(err)
	}
	refusal(t, ignore(s.Waive(ctx, repo, v.ID, sha, "r", alice)), http.StatusConflict, "no automations gate left")
}

// qits-maintenance asks for a request carrying a bump; only the platform
// may, with a list of changes; the changes are read back with the
// bump's commit.
func TestAskBumpAndItsChanges(t *testing.T) {
	_, s, gh := setup(t)
	b := branch(gh, "maintenance/bump")
	changes := json.RawMessage(`[{"ecosystem":"go","manifestPath":"go.mod","name":"qits.wohlben.eu/x","from":"v0.1","to":"v0.20261204.2","versions":["v0.2"]},` +
		`{"ecosystem":"maven","manifestPath":"pom.xml","name":"eu.wohlben.qits:y","to":"2","location":"property:y.version","changelog":{"repository":"qits-y","versions":["2"]}}]`)
	refusal(t, ignore(s.AskBump(ctx, repo, b, "", changes, agent)), http.StatusForbidden, "qits:system")
	for _, bad := range []string{`{}`, `[]`, `[{"ecosystem":"go"}]`, `[{"ecosystem":"go","manifestPath":"../x","name":"n","to":"1"}]`,
		`[{"ecosystem":"go","manifestPath":"go.mod","name":"n","to":"1","extra":1}]`,
		// A third-party coordinate: a bump moves the platform's own only.
		`[{"ecosystem":"npm","manifestPath":"package.json","name":"react","to":"19.0.0"}]`,
		`[{"ecosystem":"go","manifestPath":"go.mod","name":"github.com/x/y","to":"v0.20261204.2"}]`} {
		refusal(t, ignore(s.AskBump(ctx, repo, b, "", json.RawMessage(bad), system)), http.StatusBadRequest, "")
	}
	a, err := s.AskBump(ctx, repo, b, "", changes, system)
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.DependencyChanges(ctx, repo, a.Request.ID)
	if err != nil {
		t.Fatal(err)
	}
	out, _ := json.Marshal(got)
	if !strings.Contains(string(out), `"name":"qits.wohlben.eu/x"`) || !strings.Contains(string(out), `"commitSha":null`) ||
		!strings.Contains(string(out), `"upstreamRepository":"qits-y","versions":["2"]`) {
		t.Fatal(string(out))
	}
	bump, _ := store.New(s.DB).GetDependencyBump(ctx, a.Request.ID)
	if !bump.Opened || bump.AskedBy != "tester" {
		t.Fatalf("%+v", bump)
	}
	// A request no bump was asked for says so.
	s2, _, v, _ := stored(t)
	got, _ = s2.DependencyChanges(ctx, repo, v.ID)
	if out, _ := json.Marshal(got); !strings.Contains(string(out), "asked for no dependency bump") {
		t.Fatal(string(out))
	}
	if _, err := s.DependencyChanges(ctx, repo, "nope"); err == nil {
		t.Fatal("an unknown request")
	}
}

// A committed automation's branch folds in with the sources in one round;
// a branch that does not fold fails the automation and the sources fold
// again without it.
func TestAutomationOutputFoldsIn(t *testing.T) {
	for _, c := range []struct {
		name   string
		spoil  func(gh *testkit.Githost, branch, head string)
		folded bool
	}{
		{"folds", func(*testkit.Githost, string, string) {}, true},
		// The fold takes the commit the service recorded, never the branch: a
		// push to the branch after the publish step is not folded.
		{"the branch moved", func(gh *testkit.Githost, b, _ string) { gh.Push(repo, b) }, true},
		{"the branch is gone", func(gh *testkit.Githost, b, _ string) { gh.Delete(repo, b) }, true},
		{"conflicts", func(gh *testkit.Githost, _, head string) { gh.Conflict(repo, head, true) }, false},
		{"missing", func(gh *testkit.Githost, _, head string) { gh.Forget(repo, head) }, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			env, s, gh := setup(t)
			s.Automations = requests.StoredAutomations{Service: s}
			v := open(t, s, branch(gh, "ticket/qits-1")).Request
			q := store.New(s.DB)
			auto := "rel/" + v.QualifiedID + "/auto/entity-diagram"
			head := gh.Push(repo, auto)
			decided(t, q, v, map[string]string{})
			row, err := q.InsertAutomation(ctx, store.InsertAutomationParams{ID: "ed", RequestID: v.ID, Sha: *v.MergedSha, Kind: "entity-diagram",
				State: "REQUESTED", Trigger: "FOLD", CreatedAt: time.Now()})
			if err != nil {
				t.Fatal(err)
			}
			setState(t, q, row, "COMMITTED", &head)
			c.spoil(gh, auto, head)
			if err := s.OweFold(ctx, v.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Fold(ctx, v.ID); err != nil {
				t.Fatal(err)
			}
			merges := env.Githost.Merges()
			last := merges[len(merges)-1]
			if !slices.Contains(last.Sources, head) || slices.Contains(last.Sources, "refs/heads/"+auto) {
				t.Fatalf("%+v", last)
			}
			a, _ := q.GetAutomation(ctx, store.GetAutomationParams{RequestID: v.ID, Sha: *v.MergedSha, Kind: "entity-diagram"})
			got, _ := s.Get(ctx, repo, v.ID)
			if c.folded {
				if a.FoldedSha == nil || *a.FoldedSha != *got.MergedSha || slices.Contains(sources(got), auto) {
					t.Fatalf("%+v %+v", a, sources(got))
				}
				if b := env.Githost.Parents(repo, *got.MergedSha); !slices.Contains(b, head) {
					t.Fatalf("the fold %s does not take %s in: %v", *got.MergedSha, head, b)
				}
				return
			}
			if a.State != "FAILED" || !strings.Contains(*a.Detail, "does not fold") {
				t.Fatalf("%+v", a)
			}
			// The failure goes out, after the fold's write.
			sent := env.Bus.Of(events.NameAutomationChanged)
			if len(sent) != 1 || sent[0].Payload.(events.AutomationChanged).State != "FAILED" || sent[0].Payload.(events.AutomationChanged).AutomationID != a.ID ||
				sent[0].Payload.(events.AutomationChanged).ReleaseRequestQualifiedID != got.QualifiedID {
				t.Fatalf("%+v", sent)
			}
			// The sources fold again without it.
			if _, err := s.Fold(ctx, v.ID); err != nil {
				t.Fatal(err)
			}
			merges = env.Githost.Merges()
			if last := merges[len(merges)-1]; slices.Contains(last.Sources, head) {
				t.Fatalf("%+v", last)
			}
		})
	}
}

func ignore[T any](_ T, err error) error { return err }

// A newer ask of qits-maintenance (qits-3933) replaces the request's list
// and owes the fold's bump a run with it; the same list changes nothing. A
// running bump is left to end, and a bump that ran again for three newer
// asks keeps its list: its detail says the newer versions wait.
func TestANewerAskRunsTheBumpAgain(t *testing.T) {
	_, s, gh := setup(t)
	kicks := 0
	s.KickAutomations = func() { kicks++ }
	b := branch(gh, "maintenance/bump")
	q := store.New(s.DB)
	ask := func(version string) requests.Asked {
		t.Helper()
		a, err := s.AskBump(ctx, repo, b, "", json.RawMessage(`[{"ecosystem":"docker","manifestPath":"Dockerfile","name":"qits/qits-release",`+
			`"to":"`+version+`","location":"arg:QITS_RELEASE_IMAGE"}]`), system)
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	v := ask("2026.1214.132217").Request
	if v.MergedSha == nil {
		t.Fatal("no fold")
	}
	decided(t, q, v, map[string]string{"dependency-bump": "FRESH"})
	bump := func() (store.ReleaseAutomation, store.ReleaseDependencyBump) {
		t.Helper()
		a, err := q.GetAutomation(ctx, store.GetAutomationParams{RequestID: v.ID, Sha: *v.MergedSha, Kind: "dependency-bump"})
		if err != nil {
			t.Fatal(err)
		}
		d, err := q.GetDependencyBump(ctx, v.ID)
		if err != nil {
			t.Fatal(err)
		}
		return a, d
	}

	// The same list: nothing moves.
	ask("2026.1214.132217")
	if a, d := bump(); a.State != "FRESH" || d.Restarts != 0 || kicks != 0 {
		t.Fatalf("%+v %+v %d", a, d, kicks)
	}
	// A running bump ends with its list; the next fold runs the newer one.
	a, _ := bump()
	setState(t, q, a, "RUNNING", nil)
	ask("2026.1214.144512")
	if a, d := bump(); a.State != "RUNNING" || d.Restarts != 1 || !strings.Contains(string(d.Changes), "2026.1214.144512") {
		t.Fatalf("%+v %+v", a, d)
	}
	// A bump that ran is owed a run with the newer list, and the service is
	// kicked, up to the cap.
	for i, version := range []string{"2026.1214.150000", "2026.1214.160000"} {
		a, _ := bump()
		setState(t, q, a, "FRESH", nil)
		ask(version)
		a, d := bump()
		if a.State != "REQUESTED" || !strings.Contains(string(a.Changes), version) || !strings.Contains(string(d.Changes), version) ||
			d.Restarts != int32(i+2) || kicks != i+1 || !strings.Contains(*a.Detail, "asked for newer versions") {
			t.Fatalf("%d: %+v %+v %d", i, a, d, kicks)
		}
	}
	// The fourth newer ask restarts nothing: the list stays, and the detail
	// says why, once.
	a, _ = bump()
	setState(t, q, a, "COMMITTED", ptr("c"))
	for range 2 {
		ask("2026.1214.170000")
	}
	a, d := bump()
	if a.State != "COMMITTED" || d.Restarts != 3 || strings.Contains(string(d.Changes), "170000") || !strings.Contains(string(d.Changes), "160000") ||
		strings.Count(*a.Detail, "they wait for the next request") != 1 || !strings.HasPrefix(*a.Detail, "set by the test; ") {
		t.Fatalf("%+v %+v %s", a, d, *a.Detail)
	}
}
