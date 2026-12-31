package requests_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/events"
	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// The callers that prove an approval role (Java ApproverCheck).
var (
	alice = requests.Caller{Principal: "alice", Subject: "alice", Roles: []string{"qits:admin"}, CredentialType: "cli"}
	// fox is an admin agent of another project, hen an ordinary agent of p1.
	fox = requests.Caller{Principal: "tok-agent-fox", Subject: "tok-agent-fox", AgentID: agentOne, ContextKind: "workspace-admin", Project: "p2",
		Roles: []string{"qits:agent", "qits:admin-agent", "clients/tok-agent-fox"}}
	hen   = requests.Caller{Principal: "tok-agent-hen", Subject: "tok-agent-hen", ContextKind: "workspace", Project: "p1", Roles: []string{"qits:agent"}}
	bob   = requests.Caller{Principal: "bob", Subject: "bob", Roles: []string{"qits:admin-agent"}, CredentialType: "cli"}
	agent = requests.Caller{Principal: "agent-1", Subject: "agent-1", Roles: []string{"qits:agent", "clients/agent-1"},
		Project: "p1", ContextKind: "workspace"}
	desk = requests.Caller{Principal: "desk-p1", Subject: "desk-p1", Roles: []string{"qits:agent", "qits:desk"},
		Project: "p1", PlatformProject: "p1", ContextKind: "desk-delivery"}
	// claimless is the platform's desk whose token has no project claim.
	claimless = requests.Caller{Principal: "desk-p1", Subject: "desk-p1", Roles: []string{"qits:agent", "qits:desk"},
		NoProject: true, ContextKind: "desk-delivery"}
)

// releaser records the requests handed over at READY.
type releaser struct {
	mu    sync.Mutex
	ready []requests.View
}

func (r *releaser) Ready(_ context.Context, v requests.View) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ready = append(r.ready, v)
}

func (r *releaser) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.ready)
}

// gated runs the service with a recording releaser, and opens a request
// on one branch.
func gated(t *testing.T) (*testkit.Env, *requests.Service, *testkit.Githost, *releaser) {
	t.Helper()
	env, s, gh := setup(t)
	rel := &releaser{}
	s.Releaser = rel
	return env, s, gh, rel
}

// verdict stores the build verdict of the request's fold.
func verdict(t *testing.T, s *requests.Service, v requests.View, state, reason string) {
	t.Helper()
	var why *string
	if reason != "" {
		why = &reason
	}
	if _, err := store.New(s.DB).UpsertVerdict(ctx, store.UpsertVerdictParams{RequestID: v.ID, Sha: *v.MergedSha, State: state,
		Reason: why, Detail: why, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
}

// evaluate reads the request's gates and answers it.
func evaluate(t *testing.T, s *requests.Service, v requests.View) requests.View {
	t.Helper()
	if err := s.Evaluate(ctx, v.ID); err != nil {
		t.Fatal(err)
	}
	got, err := s.Get(ctx, repo, v.ID)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// refold pushes to branch and folds the request again.
func refold(t *testing.T, s *requests.Service, gh *testkit.Githost, v requests.View, branch string, files ...string) requests.View {
	t.Helper()
	if len(files) > 0 {
		gh.PushFiles(repo, branch, files...)
	} else {
		gh.Push(repo, branch)
	}
	if err := store.New(s.DB).OweFold(ctx, v.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Fold(ctx, v.ID); err != nil {
		t.Fatal(err)
	}
	got, err := s.Get(ctx, repo, v.ID)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func gateOf(v requests.View, kind string) requests.QualityGateView {
	for _, g := range v.QualityGates {
		if g.Kind == kind {
			return g
		}
	}
	return requests.QualityGateView{}
}

func notices(env *testkit.Env, sha string) []string {
	var out []string
	for _, e := range env.Bus.Of(events.NameApprovalRequirementChanged) {
		p := e.Payload.(events.ApprovalRequirementChanged)
		if p.ReleaseRequestQualifiedID == "" {
			out = append(out, "no request named: "+p.RequirementID)
		}
		if sha == "" || p.MergedSha == sha {
			out = append(out, p.RequirementID+"="+p.State)
		}
	}
	return out
}

// A fold with no approval requirement waits for its build and is READY
// once it is green: the releaser gets it once.
func TestAGreenFoldIsReady(t *testing.T) {
	env, s, gh, rel := gated(t)
	v := open(t, s, branch(gh, "ticket/qits-1")).Request
	v = evaluate(t, s, v)
	if v.State != requests.Folded || !strings.Contains(text(v.Detail), "build") {
		t.Fatalf("%s %s", v.State, text(v.Detail))
	}
	if ok, why, err := s.MayBuild(ctx, v.ID, *v.MergedSha); !ok || why != "" || err != nil {
		t.Fatalf("may build: %v %q %v", ok, why, err)
	}
	if ok, why, _ := s.MayBuild(ctx, v.ID, "other"); ok || !strings.Contains(why, "not read yet") {
		t.Fatalf("another fold may build: %q", why)
	}
	pre := 0
	for _, e := range env.Bus.Of(events.NameChanged) {
		if e.Payload.(events.Changed).PreRun == "DONE" {
			pre++
		}
	}
	if pre != 1 {
		t.Fatalf("preRun DONE %d times", pre)
	}
	verdict(t, s, v, requests.VerdictRunning, "")
	if v = evaluate(t, s, v); v.State != requests.Folded || !strings.Contains(text(v.Detail), "Building") {
		t.Fatalf("%s %s", v.State, text(v.Detail))
	}
	verdict(t, s, v, requests.VerdictBlocked, "BUILDKIT")
	if v = evaluate(t, s, v); v.State != requests.Folded || !strings.Contains(text(v.Detail), "blocked") {
		t.Fatalf("%s %s", v.State, text(v.Detail))
	}
	verdict(t, s, v, requests.VerdictGreen, "")
	v = evaluate(t, s, v)
	if v.State != requests.Ready || v.Detail != nil || rel.count() != 1 || rel.ready[0].ID != v.ID {
		t.Fatalf("%s %s %d", v.State, text(v.Detail), rel.count())
	}
	// No approval is required: nothing ends its container (qits-4250).
	if waits, err := s.AwaitsApproval(ctx, v.ID, *v.MergedSha); waits || err != nil {
		t.Fatalf("awaits approval: %v %v", waits, err)
	}
	if len(v.QualityGates) != 4 || gateOf(v, requests.KindBuild).State != requests.GatePassed ||
		gateOf(v, requests.KindApproval).State != requests.GatePassed || v.BuildVerdict == nil || v.BuildVerdict.State != requests.VerdictGreen ||
		v.ApprovalRequired || *v.ApprovalState != requests.ApprovalNotRequired {
		t.Fatalf("%+v %+v", v.QualityGates, v.BuildVerdict)
	}
	if evaluate(t, s, v); rel.count() != 1 {
		t.Fatal("handed over twice")
	}
	// The whole list too.
	if err := s.EvaluateAll(ctx); err != nil {
		t.Fatal(err)
	}
}

// A red build rejects the fold with its reason; the old fold's verdict does
// not count for a new one.
func TestAVerdictCountsForItsFoldOnly(t *testing.T) {
	_, s, gh, _ := gated(t)
	v := open(t, s, branch(gh, "ticket/qits-1")).Request
	verdict(t, s, v, requests.VerdictRed, "MEMORY")
	v = evaluate(t, s, v)
	if v.State != requests.Rejected || !strings.Contains(text(v.Detail), "MEMORY") {
		t.Fatalf("%s %s", v.State, text(v.Detail))
	}
	old := *v.MergedSha
	v = refold(t, s, gh, v, "ticket/qits-1")
	if *v.MergedSha == old {
		t.Fatal("no new fold")
	}
	if v = evaluate(t, s, v); v.State != requests.Folded || v.BuildVerdict != nil {
		t.Fatalf("the old verdict counted: %s %+v", v.State, v.BuildVerdict)
	}
}

// Approval with today's rules: who may, the stale fold, re-approval after a
// new fold, and the announcements.
func TestApproval(t *testing.T) {
	env, s, gh, rel := gated(t)
	gh.SetFile(repo, ".config/qits/release-requests.yml", "manual-review: true\n")
	v := open(t, s, branch(gh, "ticket/qits-1")).Request
	sha := *v.MergedSha
	verdict(t, s, v, requests.VerdictGreen, "")
	v = evaluate(t, s, v)
	if v.State != requests.Folded || !v.ApprovalRequired || *v.ApprovalState != requests.ApprovalWaiting ||
		len(v.ApprovalRequirements) != 1 || v.ApprovalRequirements[0].ID != "manual-review" || v.ApprovalRequirements[0].Satisfied {
		t.Fatalf("%s %+v", v.State, v.ApprovalRequirements)
	}
	if n := notices(env, sha); !slices.Equal(n, []string{"manual-review=OPEN"}) {
		t.Fatalf("%v", n)
	}
	// A green fold waits for its approval: its container ends (qits-4250).
	if waits, err := s.AwaitsApproval(ctx, v.ID, sha); !waits || err != nil {
		t.Fatalf("awaits approval: %v %v", waits, err)
	}
	if waits, _ := s.AwaitsApproval(ctx, v.ID, "other"); waits {
		t.Fatal("another fold awaits approval")
	}
	// Eligibility: a person may, an agent may not.
	e, err := s.EligibilityOf(ctx, repo, v.ID, alice)
	if err != nil || *e.Viewer != "alice" || !slices.Equal(e.HeldRoles, []string{"person"}) || !slices.Equal(e.EligibleRequirementIds, []string{"manual-review"}) {
		t.Fatalf("%+v %v", e, err)
	}
	if e, _ := s.EligibilityOf(ctx, repo, v.ID, agent); !slices.Equal(e.HeldRoles, []string{"agent"}) || len(e.EligibleRequirementIds) != 0 {
		t.Fatalf("%+v", e)
	}
	if e, _ := s.EligibilityOf(ctx, repo, v.ID, system); e.Viewer == nil || len(e.HeldRoles) != 0 {
		t.Fatalf("%+v", e)
	}
	// The refusals, in Java's order.
	_, err = s.Decide(ctx, repo, v.ID, requests.DecisionApproved, sha, nil, system)
	refusal(t, err, http.StatusForbidden, "verified approver")
	_, err = s.Decide(ctx, repo, v.ID, requests.DecisionApproved, " ", nil, alice)
	refusal(t, err, http.StatusBadRequest, "mergedSha")
	_, err = s.Decide(ctx, repo, "ci-rr-9", requests.DecisionApproved, sha, nil, alice)
	refusal(t, err, http.StatusNotFound, "ci-rr-9")
	_, err = s.Decide(ctx, repo, v.ID, requests.DecisionApproved, "0123456789abcdef", nil, alice)
	refusal(t, err, http.StatusConflict, "re-read it")
	_, err = s.Decide(ctx, repo, v.ID, requests.DecisionApproved, sha, nil, agent)
	refusal(t, err, http.StatusForbidden, "manual-review")
	_, err = s.Decide(ctx, repo, v.ID, requests.DecisionApproved, sha, nil, desk)
	refusal(t, err, http.StatusForbidden, "desk")
	_, err = s.Decide(ctx, repo, v.ID, requests.DecisionDeclined, sha, nil, desk)
	refusal(t, err, http.StatusForbidden, "does not decline")
	other := desk
	other.Project = "p2"
	_, err = s.Decide(ctx, repo, v.ID, requests.DecisionApproved, sha, nil, other)
	refusal(t, err, http.StatusForbidden, "verified approver")

	// A decline rejects; the same person's approval lifts it.
	note := "not yet"
	v, err = s.Decide(ctx, repo, v.ID, requests.DecisionDeclined, sha, &note, bob)
	if err != nil || v.State != requests.Rejected || text(v.Detail) != "Declined by bob: not yet" || *v.ApprovalState != requests.ApprovalDeclined {
		t.Fatalf("%v %s %s", err, v.State, text(v.Detail))
	}
	if n := notices(env, sha); !slices.Equal(n, []string{"manual-review=OPEN", "manual-review=DECLINED"}) {
		t.Fatalf("%v", n)
	}
	v, err = s.Decide(ctx, repo, v.ID, requests.DecisionApproved, sha, nil, bob)
	if err != nil || v.State != requests.Ready || rel.count() != 1 || text(v.ApprovedBy) != "bob" || !v.ApprovalRequirements[0].Satisfied {
		t.Fatalf("%v %s %s", err, v.State, text(v.Detail))
	}
	if waits, err := s.AwaitsApproval(ctx, v.ID, sha); waits || err != nil {
		t.Fatalf("an approved fold awaits approval: %v %v", waits, err)
	}
	_, err = s.Decide(ctx, repo, v.ID, requests.DecisionApproved, sha, nil, alice)
	refusal(t, err, http.StatusConflict, "satisfied already")
	_, err = s.Decide(ctx, repo, v.ID, requests.DecisionDeclined, sha, nil, alice)
	refusal(t, err, http.StatusConflict, "being released")

	// A new fold needs a new approval; the old requirement is void.
	v = refold(t, s, gh, v, "ticket/qits-1")
	sha2 := *v.MergedSha
	verdict(t, s, v, requests.VerdictGreen, "")
	if v = evaluate(t, s, v); v.State != requests.Folded || *v.ApprovalState != requests.ApprovalWaiting {
		t.Fatalf("an approval of the old fold counted: %s", v.State)
	}
	if n := notices(env, sha); !slices.Contains(n, "manual-review=VOID") {
		t.Fatalf("%v", n)
	}
	_, err = s.Decide(ctx, repo, v.ID, requests.DecisionApproved, sha, nil, alice)
	refusal(t, err, http.StatusConflict, "is on "+sha2)
	if v, err = s.Decide(ctx, repo, v.ID, requests.DecisionApproved, sha2, nil, alice); err != nil || v.State != requests.Ready {
		t.Fatalf("%v %s", err, v.State)
	}
	a, err := s.Approvals(ctx, repo, v.ID)
	if err != nil || len(a) != 3 || a[0].Actor != "alice" || a[0].MergedSha != sha2 || a[2].Decision != requests.DecisionDeclined ||
		!slices.Equal(a[0].Roles, []string{"person"}) {
		t.Fatalf("%+v %v", a, err)
	}
	if _, err := s.Approvals(ctx, repo, "ci-rr-9"); err == nil {
		t.Fatal("approvals of no request")
	}
	if _, err := s.EligibilityOf(ctx, repo, "ci-rr-9", alice); err == nil {
		t.Fatal("eligibility of no request")
	}
}

// An approval may be recorded before the build finishes (matching Java):
// it satisfies the fold's approval requirements while the request waits
// for the build, and once the build turns green the fold advances to
// READY automatically. A second approval finds nothing to approve; a fold
// with no requirement has nothing to decide.
func TestApprovalBeforeTheBuild(t *testing.T) {
	_, s, gh, _ := gated(t)
	gh.SetFile(repo, ".config/qits/release-requests.yml", "manual-review: true\n")
	v := open(t, s, branch(gh, "ticket/qits-1")).Request
	sha := *v.MergedSha
	// Approved while the build is still running: stays FOLDED, approval recorded.
	verdict(t, s, v, requests.VerdictRunning, "")
	v, err := s.Decide(ctx, repo, v.ID, requests.DecisionApproved, sha, nil, alice)
	if err != nil || v.State != requests.Folded || *v.ApprovalState != requests.ApprovalApproved {
		t.Fatalf("pre-build approve: %v %s %v", err, v.State, v.ApprovalState)
	}
	_, err = s.Decide(ctx, repo, v.ID, requests.DecisionApproved, sha, nil, bob)
	refusal(t, err, http.StatusConflict, "satisfied already")
	// Green, with a fold owed: stays FOLDED waiting for the fold.
	verdict(t, s, v, requests.VerdictGreen, "")
	if err := store.New(s.DB).OweFold(ctx, v.ID); err != nil {
		t.Fatal(err)
	}
	v = evaluate(t, s, v)
	if v.State != requests.Folded || *v.ApprovalState != requests.ApprovalApproved {
		t.Fatalf("green with fold owed: %s %v", v.State, v.ApprovalState)
	}
	if _, err := s.Withdraw(ctx, repo, v.ID, "done", system); err != nil {
		t.Fatal(err)
	}
	_, err = s.Decide(ctx, repo, v.ID, requests.DecisionApproved, sha, nil, bob)
	refusal(t, err, http.StatusConflict, "concluded")

	// Approving before any verdict row exists works too, and once the build turns green it moves to READY.
	w0 := open(t, s, branch(gh, "ticket/qits-3")).Request
	w0, err = s.Decide(ctx, repo, w0.ID, requests.DecisionApproved, *w0.MergedSha, nil, alice)
	if err != nil || w0.State != requests.Folded || *w0.ApprovalState != requests.ApprovalApproved {
		t.Fatalf("pre-verdict approve: %v %s %v", err, w0.State, w0.ApprovalState)
	}
	verdict(t, s, w0, requests.VerdictGreen, "")
	w0 = evaluate(t, s, w0)
	if w0.State != requests.Ready || *w0.ApprovalState != requests.ApprovalApproved {
		t.Fatalf("green after pre-verdict approve: %s %v", w0.State, w0.ApprovalState)
	}
	if _, err := s.Withdraw(ctx, repo, w0.ID, "done", system); err != nil {
		t.Fatal(err)
	}

	gh.SetFile(repo, ".config/qits/release-requests.yml", "manual-review: false\n")
	w := open(t, s, branch(gh, "ticket/qits-2")).Request
	_, err = s.Decide(ctx, repo, w.ID, requests.DecisionDeclined, *w.MergedSha, nil, alice)
	refusal(t, err, http.StatusConflict, "needs no approval")
}

// The requirements a fold's changes make: the config directory and the
// golden masters, which exclude non-person authors (agents) but never
// exclude a human approver; a settings file that does not parse asks
// for a review.
func TestRequirementsOfTheChanges(t *testing.T) {
	env, s, gh, _ := gated(t)
	gh.SetFile(repo, ".config/qits/release-requests.yml", "manual-review: [\n")
	gh.PushFiles(repo, "ticket/qits-1", ".config/qits/release.yml", "golden-masters/index.json")
	v := open(t, s, "ticket/qits-1").Request
	verdict(t, s, v, requests.VerdictGreen, "")
	v = evaluate(t, s, v)
	var ids []string
	for _, r := range v.ApprovalRequirements {
		ids = append(ids, r.ID)
	}
	if !slices.Equal(ids, []string{"manual-review", "config-directory", "contract:qits-ci-service"}) ||
		!slices.Equal(v.ApprovalRequirements[1].Detail, []string{".config/qits/release.yml"}) || !v.ApprovalRequirements[2].ExcludesAuthors {
		t.Fatalf("%+v", v.ApprovalRequirements)
	}
	if n := notices(env, ""); len(n) != 3 {
		t.Fatalf("%v", n)
	}
	// tester added the branch, but a person (human) is never excluded by authorship.
	tester := alice
	tester.Principal, tester.Subject = "tester", "tester"
	if v, err := s.Decide(ctx, repo, v.ID, requests.DecisionApproved, *v.MergedSha, nil, tester); err != nil || v.State != requests.Ready {
		t.Fatalf("%v %s %s", err, v.State, text(v.Detail))
	}
}

// A fold past the githost's page is judged by every path (qits-4002,
// qlana-rr-52): no .config/qits/ or golden-masters/ path, no requirement
// for either, and the automations read every changed path. A githost that
// cannot page still fails closed.
func TestRequirementsOfAFoldPastOnePage(t *testing.T) {
	_, s, gh, _ := gated(t)
	seen := &changedPaths{}
	s.Automations = seen
	gh.ChangesPage(2)
	files := []string{"a.png", "b.png", "c.png", "d.png", "e.png"}
	gh.PushFiles(repo, "ticket/qits-1", files...)
	v := open(t, s, "ticket/qits-1").Request
	verdict(t, s, v, requests.VerdictGreen, "")
	v = evaluate(t, s, v)
	if len(v.ApprovalRequirements) != 0 {
		t.Fatalf("%+v", v.ApprovalRequirements)
	}
	if !slices.Equal(seen.paths, files) {
		t.Fatalf("the automations read %v", seen.paths)
	}

	// A githost older than qits-4002 answers the first page again.
	gh.ChangesPage(0)
	gh.Answer(testkit.ReadChanges, http.StatusOK, map[string]any{
		"files": []githost.FileChange{{Path: "a.png", ChangeType: "ADDED"}}, "truncated": true, "total": 5,
	})
	gh.SetFile(repo, "x", "")
	w := refold(t, s, gh, v, "ticket/qits-1")
	verdict(t, s, w, requests.VerdictGreen, "")
	w = evaluate(t, s, w)
	if len(w.ApprovalRequirements) != 2 || w.ApprovalRequirements[0].ID != "config-directory" ||
		!slices.Equal(w.ApprovalRequirements[0].Detail, []string{"(the list of changes is cut off)"}) ||
		w.ApprovalRequirements[1].ID != "contract:qits-ci-service" {
		t.Fatalf("%+v", w.ApprovalRequirements)
	}
}

// changedPaths records the paths the automations are asked about.
type changedPaths struct{ paths []string }

func (c *changedPaths) Gate(context.Context, store.ReleaseRequest, string) (requests.Gate, error) {
	return requests.Gate{State: requests.GatePassed}, nil
}

func (c *changedPaths) Requirements(_ context.Context, _ store.ReleaseRequest, _ string, changed []string) ([]requests.Requirement, error) {
	c.paths = slices.Clone(changed)
	return nil, nil
}

// ExcludesAuthors stops an agent from approving its own branch while
// still letting another agent (or any human, author or not) approve it.
func TestAuthorExclusionStopsAgentNotPerson(t *testing.T) {
	_, s, gh, _ := gated(t)
	s.Automations = automations{gate: requests.Gate{State: requests.GatePassed},
		reqs: []requests.Requirement{{ID: "review:peer", Reason: "needs peer", Admits: []string{"person", "agent"}, ExcludesAuthors: true, Position: 600}}}
	gh.PushFiles(repo, "ticket/qits-1", "a.txt")
	authorAgent := agent
	authorAgent.GitRefs = []string{"refs/heads/ticket/qits-1"}
	v, err := s.Open(ctx, repo, "ticket/qits-1", "", authorAgent)
	if err != nil {
		t.Fatal(err)
	}
	verdict(t, s, v.Request, requests.VerdictGreen, "")
	got := evaluate(t, s, v.Request)
	// The authoring agent cannot self-approve.
	_, err = s.Decide(ctx, repo, got.ID, requests.DecisionApproved, *got.MergedSha, nil, authorAgent)
	refusal(t, err, http.StatusForbidden, "one of the request's authors")
	// A different agent of the same project can approve it.
	peer := agent
	peer.Principal, peer.Subject = "agent-2", "agent-2"
	peer.Roles = []string{"qits:agent", "clients/agent-2"}
	if got, err = s.Decide(ctx, repo, got.ID, requests.DecisionApproved, *got.MergedSha, nil, peer); err != nil || got.State != requests.Ready {
		t.Fatalf("peer agent: %v %s %s", err, got.State, text(got.Detail))
	}
}

// A fold that adds nothing to main needs a person.
func TestAFoldOfNothing(t *testing.T) {
	_, s, _, _ := gated(t)
	v, err := s.Open(ctx, repo, "main", "", system)
	if err != nil {
		t.Fatal(err)
	}
	verdict(t, s, v.Request, requests.VerdictGreen, "")
	got := evaluate(t, s, v.Request)
	if len(got.ApprovalRequirements) != 1 || got.ApprovalRequirements[0].ID != "no-changes" {
		t.Fatalf("%+v", got.ApprovalRequirements)
	}
}

// automations is qits-3378's stand-in in a test.
type automations struct {
	gate requests.Gate
	err  error
	reqs []requests.Requirement
}

func (a automations) Gate(context.Context, store.ReleaseRequest, string) (requests.Gate, error) {
	return a.gate, a.err
}

func (a automations) Requirements(context.Context, store.ReleaseRequest, string, []string) ([]requests.Requirement, error) {
	return a.reqs, nil
}

// The automations gate comes first: pending holds the build, failed
// rejects, an error reads as pending; its requirements join the fold's.
func TestTheAutomationsGate(t *testing.T) {
	_, s, gh, _ := gated(t)
	s.Automations = automations{gate: requests.Gate{State: requests.GatePending, Detail: "lint runs"}}
	v := open(t, s, branch(gh, "ticket/qits-1")).Request
	if v = evaluate(t, s, v); v.State != requests.Folded || !strings.Contains(text(v.Detail), "lint runs") {
		t.Fatalf("%s %s", v.State, text(v.Detail))
	}
	if ok, why, _ := s.MayBuild(ctx, v.ID, *v.MergedSha); ok || !strings.Contains(why, "lint runs") {
		t.Fatalf("%v %q", ok, why)
	}
	s.Automations = automations{err: errors.New("down")}
	if v = evaluate(t, s, v); !strings.Contains(text(v.Detail), "cannot be read now") {
		t.Fatal(text(v.Detail))
	}
	s.Automations = automations{gate: requests.Gate{State: requests.GateFailed, Detail: "lint failed"}}
	if v = evaluate(t, s, v); v.State != requests.Rejected || !strings.Contains(text(v.Detail), "lint failed") {
		t.Fatalf("%s %s", v.State, text(v.Detail))
	}
	// The default stand-in owes nothing.
	if g, err := (requests.NoAutomations{}).Gate(ctx, store.ReleaseRequest{}, ""); err != nil || g.State != requests.GatePassed {
		t.Fatal(g, err)
	}
	s.Automations = automations{gate: requests.Gate{State: requests.GatePassed},
		reqs: []requests.Requirement{{ID: "automation:lint", Reason: "lint asks", Admits: []string{"person", "agent"}, Position: 600}}}
	gh.SetFile(repo, "x", "")
	w := refold(t, s, gh, v, "ticket/qits-1")
	verdict(t, s, w, requests.VerdictGreen, "")
	w = evaluate(t, s, w)
	if len(w.ApprovalRequirements) != 1 || w.ApprovalRequirements[0].ID != "automation:lint" {
		t.Fatalf("%+v", w.ApprovalRequirements)
	}
	if w, err := s.Decide(ctx, repo, w.ID, requests.DecisionApproved, *w.MergedSha, nil, agent); err != nil || w.State != requests.Ready {
		t.Fatalf("an agent of the project: %v", err)
	}
}

// A fold whose plan does not compose runs no automation, so its
// automations never decide: the plan's failure rejects it rather than
// leaving it folded (qits-3994, qqitq-rr-33). Any other red build waits
// for the automations, whose output may fix it.
func TestAPlanFailureRejectsBeforeTheAutomationsDecide(t *testing.T) {
	_, s, gh, _ := gated(t)
	s.Automations = automations{gate: requests.Gate{State: requests.GatePending, Detail: "The automations of this fold are not decided yet."}}
	v := open(t, s, branch(gh, "ticket/qits-1")).Request
	verdict(t, s, v, requests.VerdictRed, requests.VerdictPlan)
	if v = evaluate(t, s, v); v.State != requests.Rejected || !strings.Contains(text(v.Detail), "failed (PLAN)") {
		t.Fatalf("%s %s", v.State, text(v.Detail))
	}
	if g := gateOf(v, requests.KindBuild); g.State != requests.GateFailed {
		t.Fatalf("%+v", g)
	}

	gh.SetFile(repo, "x", "")
	w := refold(t, s, gh, v, "ticket/qits-1")
	verdict(t, s, w, requests.VerdictRed, "STEP_FAILED")
	if w = evaluate(t, s, w); w.State != requests.Folded || !strings.Contains(text(w.Detail), "not decided yet") {
		t.Fatalf("%s %s", w.State, text(w.Detail))
	}
}

// A githost that cannot say what changed leaves the fold waiting; the list
// pass goes on.
func TestRequirementsWhileTheGithostIsDown(t *testing.T) {
	_, s, gh, _ := gated(t)
	v := open(t, s, branch(gh, "ticket/qits-1")).Request
	verdict(t, s, v, requests.VerdictGreen, "")
	gh.Answer(testkit.ReadChanges, http.StatusServiceUnavailable, map[string]string{"message": "down"})
	if err := s.Evaluate(ctx, v.ID); !errors.Is(err, requests.ErrGithost) {
		t.Fatal(err)
	}
	if err := s.EvaluateAll(ctx); err != nil {
		t.Fatal(err)
	}
	got, _ := s.Get(ctx, repo, v.ID)
	if got.State != requests.Folded || !strings.Contains(text(got.Detail), "githost") {
		t.Fatalf("%s %s", got.State, text(got.Detail))
	}
	_, err := s.Decide(ctx, repo, v.ID, requests.DecisionApproved, *v.MergedSha, nil, alice)
	if !errors.Is(err, requests.ErrGithost) {
		t.Fatal(err)
	}
	gh.Answer(testkit.ReadChanges, 0, nil)
	gh.Answer(testkit.ReadFile, http.StatusServiceUnavailable, map[string]string{"message": "down"})
	w := refold(t, s, gh, v, "ticket/qits-1")
	if err := s.Evaluate(ctx, w.ID); !errors.Is(err, requests.ErrGithost) {
		t.Fatal(err)
	}
}

// downstream answers each repository's downstream closure, all of it at
// depth 1.
type downstream map[string][]string

func (d downstream) Of(_ context.Context, repoID string) ([]string, error) {
	names, ok := d[repoID]
	if !ok {
		return nil, requests.ErrClosureUnknown
	}
	return names, nil
}

func (d downstream) Direct(ctx context.Context, repoID string) ([]string, error) {
	return d.Of(ctx, repoID)
}

// layered answers each repository's downstream closure by depth: layer i
// holds the repositories at depth i+1.
type layered map[string][][]string

func (d layered) Of(_ context.Context, repoID string) ([]string, error) {
	layers, ok := d[repoID]
	if !ok {
		return nil, requests.ErrClosureUnknown
	}
	return slices.Concat(layers...), nil
}

func (d layered) Direct(_ context.Context, repoID string) ([]string, error) {
	layers, ok := d[repoID]
	if !ok {
		return nil, requests.ErrClosureUnknown
	}
	if len(layers) == 0 {
		return []string{}, nil
	}
	return layers[0], nil
}

// The upstream gate counts only a direct downstream (qits-4222): a request
// of a repository deeper in the closure does not wait, one at depth 1
// does, and a cycle counts only at depth 1.
func TestTheUpstreamGateHoldsOnlyDirectDownstream(t *testing.T) {
	env, s, gh, _ := gated(t)
	env.Githost.AddRepository(testkit.Repo{ID: "r2", ProjectID: "p1", ProjectSlug: "qits", Name: "qits-lib", ShortSlug: "lib"})
	gh.Push("r2", "ticket/qits-2")
	up, err := s.Open(ctx, "r2", "ticket/qits-2", "", system)
	if err != nil {
		t.Fatal(err)
	}
	verdict(t, s, up.Request, requests.VerdictRunning, "")
	// qits-ci-service at depth 2 and deeper: not held.
	s.Downstream = layered{"r2": {{"qits-mid"}, {"qits-ci-service"}, {"qits-far"}}, repo: {}}
	v := evaluate(t, s, open(t, s, branch(gh, "ticket/qits-1")).Request)
	if g := gateOf(v, requests.KindUpstream); g.State != requests.GatePassed || *g.Detail != "No upstream release is in flight." {
		t.Fatalf("an indirect downstream was held: %+v %q", g, text(g.Detail))
	}
	_, err = s.Override(ctx, repo, v.ID, up.Request.ID, nil, alice)
	refusal(t, err, http.StatusConflict, "moot")
	// qits-ci-service at depth 1: held.
	s.Downstream = layered{"r2": {{"qits-ci-service"}, {"qits-far"}}, repo: {}}
	if g := gateOf(evaluate(t, s, v), requests.KindUpstream); g.State != requests.GatePending || !slices.Equal(g.Checks, []string{"lib-rr-1"}) {
		t.Fatalf("a direct downstream was not held: %+v", g)
	}
	// A way back only at depth 2 is no cycle: still held.
	s.Downstream = layered{"r2": {{"qits-ci-service"}}, repo: {{"qits-mid"}, {"qits-lib"}}}
	if g := gateOf(evaluate(t, s, v), requests.KindUpstream); g.State != requests.GatePending {
		t.Fatalf("a depth-2 way back counted as a cycle: %+v", g)
	}
	// Each directly upstream of the other: neither holds.
	s.Downstream = layered{"r2": {{"qits-ci-service"}}, repo: {{"qits-lib"}}}
	if g := gateOf(evaluate(t, s, v), requests.KindUpstream); g.State != requests.GatePassed {
		t.Fatalf("a depth-1 cycle held: %+v", g)
	}
	if _, err := (requests.UnknownDownstream{}).Direct(ctx, "r"); !errors.Is(err, requests.ErrClosureUnknown) {
		t.Fatal(err)
	}
}

// The contract review still reads the whole closure: a consumer outside
// the project at depth 2 asks for it (qits-4222 narrows only the gate).
func TestTheContractReviewSeesTheWholeClosure(t *testing.T) {
	_, s, gh, _ := gated(t)
	gh.AddRepository(testkit.Repo{ID: "r2", ProjectID: "p1", Name: "qits-consumer-service", Archetype: "SERVICE"})
	s.Downstream = layered{repo: {{"qits-consumer-service"}, {"other-project-consumer"}}}
	gh.PushFiles(repo, "ticket/qits-1", "golden-masters/index.json")
	v := open(t, s, "ticket/qits-1").Request
	verdict(t, s, v, requests.VerdictGreen, "")
	v = evaluate(t, s, v)
	if v.State == requests.Ready || !slices.ContainsFunc(v.ApprovalRequirements, func(r requests.RequirementView) bool {
		return strings.HasPrefix(r.ID, "contract:")
	}) {
		t.Fatalf("a depth-2 consumer outside the project asked no contract review: state=%s reqs=%+v", v.State, v.ApprovalRequirements)
	}
}

// pactStates is a downstream that also answers what a consumer uses.
type pactStates struct {
	downstream
	only bool
	err  error
}

func (p pactStates) OnlyPactStates(_ context.Context, consumer, upstream string) (bool, error) {
	if consumer != "qits-ci-service" || upstream != "qits-lib" {
		return false, errors.New("asked for " + consumer + " and " + upstream)
	}
	return p.only, p.err
}

// A repository that uses only the pact states of the one in flight does not
// wait for it (qits-5532). One that uses more does, and so does one whose
// dependencies cannot be read.
func TestTheUpstreamGateDoesNotWaitForPactStates(t *testing.T) {
	env, s, gh, _ := gated(t)
	env.Githost.AddRepository(testkit.Repo{ID: "r2", ProjectID: "p1", ProjectSlug: "qits", Name: "qits-lib", ShortSlug: "lib"})
	gh.Push("r2", "ticket/qits-2")
	up, err := s.Open(ctx, "r2", "ticket/qits-2", "", system)
	if err != nil {
		t.Fatal(err)
	}
	verdict(t, s, up.Request, requests.VerdictRunning, "")
	d := downstream{"r2": {"qits-ci-service"}, repo: {}}
	s.Downstream = pactStates{d, false, nil}
	v := evaluate(t, s, open(t, s, branch(gh, "ticket/qits-1")).Request)
	for _, w := range []struct {
		d     pactStates
		state string
	}{
		{pactStates{d, false, nil}, requests.GatePending},
		{pactStates{d, false, errors.New("maintenance is away")}, requests.GatePending},
		{pactStates{d, true, nil}, requests.GatePassed},
	} {
		s.Downstream = w.d
		v = evaluate(t, s, v)
		if g := gateOf(v, requests.KindUpstream); g.State != w.state {
			t.Fatalf("only=%v err=%v: %+v %q", w.d.only, w.d.err, g, text(g.Detail))
		}
	}
}

// The upstream-in-flight gate holds the build while an upstream request is
// in flight, unless the closure is unknown, the two hold each other, or a
// person overrides it.
func TestTheUpstreamGate(t *testing.T) {
	env, s, gh, _ := gated(t)
	env.Githost.AddRepository(testkit.Repo{ID: "r2", ProjectID: "p1", ProjectSlug: "qits", Name: "qits-lib", ShortSlug: "lib"})
	gh.Push("r2", "ticket/qits-2")
	up, err := s.Open(ctx, "r2", "ticket/qits-2", "", system)
	if err != nil {
		t.Fatal(err)
	}
	s.Downstream = downstream{"r2": {"qits-ci-service"}, repo: {}}
	verdict(t, s, up.Request, requests.VerdictRunning, "")
	v := open(t, s, branch(gh, "ticket/qits-1")).Request
	v = evaluate(t, s, v)
	if v.State != requests.Folded || !strings.Contains(text(v.Detail), "lib-rr-1") || gateOf(v, requests.KindUpstream).State != requests.GatePending {
		t.Fatalf("%s %s", v.State, text(v.Detail))
	}
	if ok, why, _ := s.MayBuild(ctx, v.ID, *v.MergedSha); ok || !strings.Contains(why, "upstream") {
		t.Fatalf("%v %q", ok, why)
	}
	// Who may override, and when.
	_, err = s.Override(ctx, repo, v.ID, up.Request.ID, nil, agent)
	refusal(t, err, http.StatusForbidden, "an admin agent or the platform's delivery desk")
	other := desk
	other.Project = "p2"
	_, err = s.Override(ctx, repo, v.ID, up.Request.ID, nil, other)
	refusal(t, err, http.StatusForbidden, "platform's delivery desk")
	_, err = s.Override(ctx, repo, v.ID, " ", nil, alice)
	refusal(t, err, http.StatusBadRequest, "upstreamRequestId")
	_, err = s.Override(ctx, repo, v.ID, "nope", nil, alice)
	refusal(t, err, http.StatusNotFound, "nope")
	_, err = s.Override(ctx, repo, v.ID, v.ID, nil, alice)
	refusal(t, err, http.StatusConflict, "moot")
	_, err = s.Override(ctx, repo, "ci-rr-9", up.Request.ID, nil, alice)
	refusal(t, err, http.StatusNotFound, "ci-rr-9")
	// The closure unknown: it does not hold.
	s.Downstream = downstream{}
	if v = evaluate(t, s, v); gateOf(v, requests.KindUpstream).State != requests.GateUnknown {
		t.Fatalf("%+v", gateOf(v, requests.KindUpstream))
	}
	if ok, _, _ := s.MayBuild(ctx, v.ID, *v.MergedSha); !ok {
		t.Fatal("an unknown closure held the build")
	}
	// Upstream of each other: neither holds.
	s.Downstream = downstream{"r2": {"qits-ci-service"}, repo: {"qits-lib"}}
	if v = evaluate(t, s, v); gateOf(v, requests.KindUpstream).State != requests.GatePassed {
		t.Fatalf("%+v", gateOf(v, requests.KindUpstream))
	}
	// The platform's desk overrides it.
	s.Downstream = downstream{"r2": {"qits-ci-service"}, repo: {}}
	v, err = s.Override(ctx, repo, v.ID, "lib-rr-1", nil, desk)
	if err != nil || gateOf(v, requests.KindUpstream).State != requests.GatePassed || !strings.Contains(*gateOf(v, requests.KindUpstream).Detail, "desk-p1") {
		t.Fatalf("%v %+v", err, gateOf(v, requests.KindUpstream))
	}
	// Once its build started the gate no longer applies, and no override.
	verdict(t, s, v, requests.VerdictRunning, "")
	if v = evaluate(t, s, v); !strings.Contains(*gateOf(v, requests.KindUpstream).Detail, "build started") {
		t.Fatalf("%+v", gateOf(v, requests.KindUpstream))
	}
	_, err = s.Override(ctx, repo, v.ID, up.Request.ID, nil, alice)
	refusal(t, err, http.StatusConflict, "not waiting")
	// A READY upstream request is in flight as well.
	if err := store.New(s.DB).SetRequestState(ctx, store.SetRequestStateParams{ID: up.Request.ID, State: requests.Ready, UpdatedAt: time.Now(), AttemptStartedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	w := refold(t, s, gh, v, "ticket/qits-1")
	if w = evaluate(t, s, w); gateOf(w, requests.KindUpstream).State != requests.GatePassed {
		t.Fatalf("the override is per request, it stays: %+v", gateOf(w, requests.KindUpstream))
	}
	if _, err := (requests.UnknownDownstream{}).Of(ctx, "r"); !errors.Is(err, requests.ErrClosureUnknown) {
		t.Fatal(err)
	}
}

// A request waits for an earlier READY request of its repository and for
// a fold owed.
func TestTheLastHolds(t *testing.T) {
	_, s, gh, _ := gated(t)
	v := open(t, s, branch(gh, "ticket/qits-1")).Request
	q := store.New(s.DB)
	if _, err := s.Withdraw(ctx, repo, v.ID, "done", system); err != nil {
		t.Fatal(err)
	}
	w := open(t, s, branch(gh, "ticket/qits-2")).Request
	if err := q.SetRequestState(ctx, store.SetRequestStateParams{ID: v.ID, State: requests.Ready, UpdatedAt: time.Now(), AttemptStartedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	verdict(t, s, w, requests.VerdictGreen, "")
	if w = evaluate(t, s, w); w.State != requests.Folded || !strings.Contains(text(w.Detail), "ci-rr-1") {
		t.Fatalf("%s %s", w.State, text(w.Detail))
	}
	if err := q.SetRequestState(ctx, store.SetRequestStateParams{ID: v.ID, State: requests.Withdrawn, UpdatedAt: time.Now(), AttemptStartedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := q.OweFold(ctx, w.ID); err != nil {
		t.Fatal(err)
	}
	if w = evaluate(t, s, w); w.State != requests.Folded || !strings.Contains(text(w.Detail), "made again") {
		t.Fatalf("%s %s", w.State, text(w.Detail))
	}
	// A request with no fold, or in no gate state, is not read.
	if err := s.Evaluate(ctx, v.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.Evaluate(ctx, "nope"); err == nil {
		t.Fatal("no error for no request")
	}
}

// The default releaser only logs.
func TestHoldAtReady(t *testing.T) {
	env, s, _ := setup(t)
	requests.HoldAtReady{Log: env.Deps.Log}.Ready(ctx, requests.View{QualifiedID: "ci-rr-1"})
	if s.Releaser != nil {
		t.Fatal("a releaser is set by default")
	}
}

func text(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// The delivery desk states why it holds a deploy (qits-5515); everybody else,
// and a lift, need no reason.
func TestTheDeskHoldsADeployWithAReason(t *testing.T) {
	_, s, gh, _ := gated(t)
	id := open(t, s, branch(gh, "ticket/qits-1")).Request.ID
	yes, no := true, false
	refused := func() {
		t.Helper()
		for _, by := range []requests.Caller{desk, claimless} {
			for _, reason := range []string{"", "  "} {
				_, err := s.SetDeployHold(ctx, repo, id, &yes, reason, by)
				refusal(t, err, http.StatusBadRequest, "send a reason")
			}
		}
	}
	refused()
	if v, err := s.Get(ctx, repo, id); err != nil || v.DeployHold || v.DeployHoldBy != nil || v.DeployHoldAt != nil || v.DeployHoldReason != nil {
		t.Fatalf("a refused hold was written: %v %+v", err, v)
	}
	v, err := s.SetDeployHold(ctx, repo, id, &yes, "qits-5515", desk)
	if err != nil || !v.DeployHold || text(v.DeployHoldBy) != desk.Principal || text(v.DeployHoldReason) != "qits-5515" {
		t.Fatalf("%v %+v", err, v)
	}
	// Held already: the desk still states why, and the hold stays as it is.
	refused()
	if v, err = s.Get(ctx, repo, id); err != nil || !v.DeployHold || text(v.DeployHoldReason) != "qits-5515" {
		t.Fatalf("a refused hold was written: %v %+v", err, v)
	}
	if v, err = s.SetDeployHold(ctx, repo, id, &no, "", desk); err != nil || v.DeployHold {
		t.Fatalf("lift: %v %+v", err, v)
	}
	for _, by := range []requests.Caller{agent, alice} {
		if v, err = s.SetDeployHold(ctx, repo, id, &yes, "", by); err != nil || !v.DeployHold || v.DeployHoldReason != nil {
			t.Fatalf("%s: %v %+v", by.Principal, err, v)
		}
		if _, err = s.SetDeployHold(ctx, repo, id, &no, "", by); err != nil {
			t.Fatal(err)
		}
	}
}

// A rerun and a decision refuse an agent of another project, which has no
// branch on the request.
func TestRerunAndDecisionsAreBoundToTheProject(t *testing.T) {
	_, s, gh, _ := gated(t)
	v := open(t, s, branch(gh, "ticket/qits-1")).Request
	if got, err := s.MayRerun(ctx, repo, v.QualifiedID, agent); err != nil || got.ID != v.ID {
		t.Fatalf("%v", err)
	}
	stranger := agent
	stranger.Project = "p2"
	_, err := s.MayRerun(ctx, repo, v.ID, stranger)
	refusal(t, err, http.StatusForbidden, "own project")
	_, err = s.MayRerun(ctx, repo, "ci-rr-9", agent)
	refusal(t, err, http.StatusNotFound, "ci-rr-9")
	_, err = s.Decide(ctx, repo, v.ID, requests.DecisionApproved, *v.MergedSha, nil, stranger)
	refusal(t, err, http.StatusForbidden, "own project")
}

// An agent whose work item needs a release in a second project asks for it
// itself (qits-5047): it opens, joins, reruns and withdraws there for its
// own branch. It never withdraws a request that carries another's work, and
// approving, declining and holding the deploy stay in its own project.
func TestAnAgentReleasesItsBranchInAnotherProject(t *testing.T) {
	_, s, gh, _ := gated(t)
	guest := agent
	guest.Project, guest.GitRefs = "p2", []string{"refs/heads/epic/names-1", "refs/heads/epic/names-1-*"}
	_, err := s.Open(ctx, repo, branch(gh, "ticket/qits-1"), "", guest)
	refusal(t, err, http.StatusForbidden, "git_refs")
	_, err = s.Open(ctx, repo, "main", "", guest)
	refusal(t, err, http.StatusForbidden, "git_refs")

	a, err := s.Open(ctx, repo, branch(gh, "epic/names-1"), "", guest)
	if err != nil || a.Placement.Outcome != requests.Created {
		t.Fatalf("open: %v %+v", err, a.Placement)
	}
	v := a.Request
	if a, err = s.Join(ctx, repo, v.ID, branch(gh, "epic/names-1-docs"), "", guest); err != nil || a.Placement.Outcome != requests.Joined {
		t.Fatalf("join: %v %+v", err, a.Placement)
	}
	v = a.Request
	_, err = s.Join(ctx, repo, v.ID, "ticket/qits-1", "", guest)
	refusal(t, err, http.StatusForbidden, "git_refs")
	if _, err = s.MayRerun(ctx, repo, v.ID, guest); err != nil {
		t.Fatalf("rerun: %v", err)
	}
	if _, err = s.RerunAutomations(ctx, repo, v.ID, guest); err != nil {
		t.Fatalf("rerun of the automations: %v", err)
	}
	hold := true
	for op, call := range map[string]func() error{
		"approve": func() error {
			_, err := s.Decide(ctx, repo, v.ID, requests.DecisionApproved, *v.MergedSha, nil, guest)
			return err
		},
		"decline": func() error {
			_, err := s.Decide(ctx, repo, v.ID, requests.DecisionDeclined, *v.MergedSha, nil, guest)
			return err
		},
		"hold":     func() error { _, err := s.SetDeployHold(ctx, repo, v.ID, &hold, "", guest); return err },
		"priority": func() error { _, err := s.SetPriority(ctx, repo, v.ID, "epic/names-1", "HIGH", guest); return err },
		"move":     func() error { _, err := s.Move(ctx, repo, v.ID, "epic/names-1", "x", guest); return err },
		"steer":    func() error { _, err := s.MaySteer(ctx, repo, v.ID, guest); return err },
		"override": func() error { _, err := s.Override(ctx, repo, v.ID, v.ID, nil, guest); return err },
		"waive":    func() error { _, err := s.Waive(ctx, repo, v.ID, *v.MergedSha, "x", guest); return err },
	} {
		t.Run(op, func(t *testing.T) { refusal(t, call(), http.StatusForbidden, "") })
	}

	// Another's branch joins: the agent still reruns, and no longer withdraws.
	if _, err = s.Join(ctx, repo, v.ID, "ticket/qits-1", "", system); err != nil {
		t.Fatal(err)
	}
	if _, err = s.MayRerun(ctx, repo, v.ID, guest); err != nil {
		t.Fatalf("rerun of a shared request: %v", err)
	}
	_, err = s.Withdraw(ctx, repo, v.ID, "", guest)
	refusal(t, err, http.StatusForbidden, "others' work")
	if got, err := s.Get(ctx, repo, v.ID); err != nil || got.State == requests.Withdrawn {
		t.Fatalf("a refused withdrawal ended the request: %v %s", err, got.State)
	}

	// A request of its own branches only is its to withdraw.
	if _, err = s.Withdraw(ctx, repo, v.ID, "", system); err != nil {
		t.Fatal(err)
	}
	if a, err = s.Open(ctx, repo, "epic/names-1", "", guest); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Withdraw(ctx, repo, a.Request.ID, "", guest); err != nil || got.State != requests.Withdrawn {
		t.Fatalf("withdraw: %v %s", err, got.State)
	}
}

// ofItems is agent under another name, without a project claim, whose item has
// the branch.
func ofItems(name, kind, branch string) requests.Caller {
	return requests.Caller{Principal: name, Subject: name, Roles: []string{"qits:agent", "clients/" + name},
		NoProject: true, ContextKind: kind, GitRefs: []string{"refs/heads/" + branch, "refs/heads/" + branch + "-*"}}
}

// An agent without a project claim acts on a request that carries a branch of
// its items as an agent with one does in its own project, and on no other
// (qits-5427). Every write gets the request's branches.
func TestAnAgentWithoutAProjectActsByItsItems(t *testing.T) {
	_, s, gh, _ := gated(t)
	owner, stranger := ofItems("agent-9", "project-agent", "ticket/qits-1"), ofItems("agent-8", "workspace", "ticket/qits-8")
	a, err := s.Open(ctx, repo, branch(gh, "ticket/qits-1"), "", owner)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Join(ctx, repo, a.Request.ID, branch(gh, "ticket/qits-2"), "", system); err != nil {
		t.Fatal(err)
	}
	_, err = s.Join(ctx, repo, a.Request.ID, "ticket/qits-2", "", owner)
	refusal(t, err, http.StatusForbidden, "git_refs")
	id, hold := a.Request.ID, true
	th, err := s.StartThread(ctx, repo, id, "Why?", nil, owner)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range []struct {
		op   string
		call func(requests.Caller) error
	}{
		{"priority", func(c requests.Caller) error { return ignore(s.SetPriority(ctx, repo, id, "ticket/qits-2", "HIGH", c)) }},
		{"hold", func(c requests.Caller) error { return ignore(s.SetDeployHold(ctx, repo, id, &hold, "", c)) }},
		{"steer", func(c requests.Caller) error { return ignore(s.MaySteer(ctx, repo, id, c)) }},
		{"rerun", func(c requests.Caller) error { return ignore(s.MayRerun(ctx, repo, id, c)) }},
		{"rerun of the automations", func(c requests.Caller) error { return ignore(s.RerunAutomations(ctx, repo, id, c)) }},
		{"thread", func(c requests.Caller) error { return ignore(s.StartThread(ctx, repo, id, "And?", nil, c)) }},
		{"reply", func(c requests.Caller) error { return ignore(s.Reply(ctx, repo, id, th.ID, "So.", c)) }},
		{"resolve", func(c requests.Caller) error { return ignore(s.SetResolved(ctx, repo, id, th.ID, &hold, c)) }},
		{"move", func(c requests.Caller) error { return ignore(s.Move(ctx, repo, id, "ticket/qits-1", "later", c)) }},
	} {
		refusal(t, w.call(stranger), http.StatusForbidden, "without a project")
		if err := w.call(owner); err != nil {
			t.Fatalf("%s: %v", w.op, err)
		}
	}
	// Its branch left with the move, and the request is no longer its to act on.
	_, err = s.Withdraw(ctx, repo, id, "", owner)
	refusal(t, err, http.StatusForbidden, "without a project")
	if _, err = s.Join(ctx, repo, id, branch(gh, "ticket/qits-1-more"), "", owner); err != nil {
		t.Fatal(err)
	}
	// It carries another's branch too, and is withdrawn all the same.
	if v, err := s.Withdraw(ctx, repo, id, "", owner); err != nil || v.State != requests.Withdrawn {
		t.Fatalf("withdraw: %v %s", err, v.State)
	}
	refusal(t, s.AdmitParity(ctx, "p1", owner), http.StatusForbidden, "without a project")
}

// A workspace agent without a project claim holds the approval role agent on a
// request that carries a branch of its items, and no role elsewhere; what may
// be decided is what the eligibility says. An author stays excluded.
func TestApprovalWithoutAProject(t *testing.T) {
	_, s, gh, _ := gated(t)
	s.Automations = automations{gate: requests.Gate{State: requests.GatePassed},
		reqs: []requests.Requirement{{ID: "review:peer", Reason: "needs peer", Admits: []string{"person", "agent"}, ExcludesAuthors: true, Position: 600}}}
	author := ofItems("agent-9", "workspace", "ticket/qits-1")
	a, err := s.Open(ctx, repo, branch(gh, "ticket/qits-1"), "", author)
	if err != nil {
		t.Fatal(err)
	}
	verdict(t, s, a.Request, requests.VerdictGreen, "")
	v := evaluate(t, s, a.Request)
	admin := ofItems("agent-7", "workspace-admin", "ticket/qits-8")
	admin.Roles = append(admin.Roles, "qits:admin-agent")
	two := ofItems("agent-6", "workspace", "ticket/qits-1")
	two.TwoAgents = true
	everywhere := ofItems("agent-5", "workspace", "ticket/qits-8")
	everywhere.GitRefs = []string{"refs/heads/*"}
	for name, c := range map[string]struct {
		caller requests.Caller
		held   []string
		words  string
	}{
		"the author":           {author, []string{"agent"}, "one of the request's authors"},
		"no branch of its own": {ofItems("agent-8", "workspace", "ticket/qits-8"), nil, "without a project"},
		"a pattern for all":    {everywhere, nil, "without a project"},
		"a project-agent":      {ofItems("agent-4", "project-agent", "ticket/qits-1"), nil, "verified approver"},
		"another kind":         {ofItems("agent-3", "agent-container", "ticket/qits-1"), nil, "verified approver"},
		"two agents":           {two, nil, "verified approver"},
	} {
		e, err := s.EligibilityOf(ctx, repo, v.ID, c.caller)
		if err != nil || e.HeldRoles == nil || !slices.Equal(e.HeldRoles, c.held) || len(e.EligibleRequirementIds) != 0 {
			t.Errorf("%s: %+v %v", name, e, err)
		}
		_, err = s.Decide(ctx, repo, v.ID, requests.DecisionApproved, *v.MergedSha, nil, c.caller)
		refusal(t, err, http.StatusForbidden, c.words)
	}
	// An admin agent may decide on every request, and holds the agent's role
	// too where the request carries its branch (qits-5558).
	own := admin
	own.GitRefs = []string{"refs/heads/ticket/qits-1"}
	asAuthor := ofItems("agent-9", "workspace-admin", "ticket/qits-1")
	asAuthor.Roles = append(asAuthor.Roles, "qits:admin-agent")
	for _, peer := range []struct {
		requests.Caller
		held []string
	}{
		{admin, []string{"admin-agent"}}, {own, []string{"admin-agent", "agent"}}, {asAuthor, []string{"admin-agent", "agent"}},
		{fox, []string{"admin-agent", "agent@p2"}}, {ofItems("agent-2", "workspace", "ticket/qits-1"), []string{"agent"}},
	} {
		if e, err := s.EligibilityOf(ctx, repo, v.ID, peer.Caller); err != nil || !slices.Equal(e.HeldRoles, peer.held) ||
			!slices.Equal(e.EligibleRequirementIds, []string{"review:peer"}) {
			t.Fatalf("%s: %+v %v", peer.Principal, e, err)
		}
	}
	if v, err = s.Decide(ctx, repo, v.ID, requests.DecisionDeclined, *v.MergedSha, nil, admin); err != nil || v.State != requests.Rejected {
		t.Fatalf("decline: %v %s", err, v.State)
	}
	if v, err = s.Decide(ctx, repo, v.ID, requests.DecisionApproved, *v.MergedSha, nil, admin); err != nil || v.State != requests.Ready {
		t.Fatalf("approve: %v %s", err, v.State)
	}
}

// When the platform's own wrapper's .config/qits/project.yml enables front_desk.delivery
// and lists requirements in approves, its delivery desk is admitted to
// satisfy them once the build is green, while still refused on decline.
func TestDeskApprovalPolicy(t *testing.T) {
	_, s, gh, rel := gated(t)
	gh.AddRepository(testkit.Repo{ID: "w", ProjectID: "p1", ProjectSlug: "qits", Name: "qits-qits", Archetype: "PROJECT"})
	gh.SetFile("w", ".config/qits/project.yml", "front_desk:\n  delivery:\n    enabled: true\n    approves: [manual-review, config-directory, contract, automation, no-changes]\n")
	gh.SetFile(repo, ".config/qits/release-requests.yml", "manual-review: true\n")
	s.Automations = &automations{
		gate: requests.Gate{State: requests.GatePassed},
		reqs: []requests.Requirement{{ID: "automation:entity-diagram", Reason: "Entity diagram changed", Admits: []string{"person", "agent"}, Position: 600}},
	}
	s.Downstream = downstream{repo: {"other-project-consumer"}}
	gh.PushFiles(repo, "ticket/qits-1", ".config/qits/release.yml", "golden-masters/index.json")

	v := open(t, s, "ticket/qits-1").Request
	verdict(t, s, v, requests.VerdictGreen, "")
	v = evaluate(t, s, v)
	if len(v.ApprovalRequirements) != 4 {
		t.Fatalf("got %d requirements, want 4: %+v", len(v.ApprovalRequirements), v.ApprovalRequirements)
	}
	for _, r := range v.ApprovalRequirements {
		if !slices.Contains(r.Admits, "desk") {
			t.Fatalf("requirement %s does not admit desk: %+v", r.ID, r.Admits)
		}
	}
	// Desk still cannot decline.
	_, err := s.Decide(ctx, repo, v.ID, requests.DecisionDeclined, *v.MergedSha, nil, desk)
	refusal(t, err, http.StatusForbidden, "does not decline")
	// Desk approves every requirement on the green fold.
	v, err = s.Decide(ctx, repo, v.ID, requests.DecisionApproved, *v.MergedSha, nil, desk)
	if err != nil || v.State != requests.Ready || rel.count() != 1 {
		t.Fatalf("desk approve failed: err=%v state=%s releases=%d", err, v.State, rel.count())
	}
}

// The one delivery desk decides on every project's requests (qits-5058), with
// the approvals the platform's own project.yml lists. What the request's own
// project says of a desk counts for nothing, and its desk decides nothing.
func TestThePlatformsDeskDecidesInEveryProject(t *testing.T) {
	for name, by := range map[string]requests.Caller{"with the claim": desk, "without the claim": claimless} {
		t.Run(name, func(t *testing.T) { decidesInEveryProject(t, by) })
	}
}

func decidesInEveryProject(t *testing.T, by requests.Caller) {
	_, s, gh, rel := gated(t)
	gh.AddRepository(testkit.Repo{ID: "w", ProjectID: "p1", ProjectSlug: "qits", Name: "qits-qits", Archetype: "PROJECT"})
	gh.AddRepository(testkit.Repo{ID: "nw", ProjectID: "p2", ProjectSlug: "names", Name: "names-names", Archetype: "PROJECT"})
	gh.AddRepository(testkit.Repo{ID: "n1", ProjectID: "p2", ProjectSlug: "names", Name: "names-service", ShortSlug: "svc"})
	gh.SetFile("nw", ".config/qits/project.yml", "front_desk:\n  delivery:\n    enabled: true\n    approves: [manual-review, config-directory]\n")
	gh.SetFile("n1", ".config/qits/release-requests.yml", "manual-review: true\n")
	s.Downstream = downstream{}
	ask := func(branch string) requests.View {
		t.Helper()
		gh.PushFiles("n1", branch, ".config/qits/release.yml")
		o, err := s.Open(ctx, "n1", branch, "", system)
		if err != nil {
			t.Fatal(err)
		}
		verdict(t, s, o.Request, requests.VerdictGreen, "")
		if err := s.Evaluate(ctx, o.Request.ID); err != nil {
			t.Fatal(err)
		}
		v, err := s.Get(ctx, "n1", o.Request.ID)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	admitsDesk := func(v requests.View) (out []string) {
		for _, r := range v.ApprovalRequirements {
			if slices.Contains(r.Admits, "desk") {
				out = append(out, r.ID)
			}
		}
		return out
	}
	// The platform's list missing, or its delivery off: the desk approves nothing.
	for n, settings := range []string{"", "front_desk:\n  delivery:\n    approves: [manual-review]\n", "front_desk: ["} {
		if settings != "" {
			gh.SetFile("w", ".config/qits/project.yml", settings)
		}
		v := ask(fmt.Sprintf("ticket/names-%d", n+1))
		if len(v.ApprovalRequirements) != 2 || len(admitsDesk(v)) != 0 {
			t.Fatalf("%q: %+v", settings, v.ApprovalRequirements)
		}
		_, err := s.Decide(ctx, "n1", v.ID, requests.DecisionApproved, *v.MergedSha, nil, by)
		refusal(t, err, http.StatusForbidden, "manual-review")
		if _, err := s.Withdraw(ctx, "n1", v.ID, "", system); err != nil {
			t.Fatal(err)
		}
	}

	gh.SetFile("w", ".config/qits/project.yml", "front_desk:\n  delivery:\n    enabled: true\n    approves: [manual-review]\n")
	v := ask("ticket/names-9")
	if got := admitsDesk(v); !slices.Equal(got, []string{"manual-review"}) {
		t.Fatalf("the desk is admitted to %v", got)
	}
	own := desk
	own.Principal, own.Subject, own.Project = "desk-p2", "desk-p2", "p2"
	unknown := desk
	unknown.PlatformProject = ""
	session := desk
	session.ContextKind = "desk-session"
	plain := desk
	plain.Roles = []string{"qits:agent"}
	list, kindless, admin, every := claimless, claimless, claimless, desk
	list.NoProject = false
	kindless.ContextKind = ""
	admin.Roles = []string{"qits:agent", "qits:desk-admin"}
	every.Project = "*"
	for name, c := range map[string]requests.Caller{"the project's own desk": own, "a desk of an unread platform project": unknown,
		"a desk session": session, "no desk role": plain, "a claim that is no string": list, "no claim and no kind": kindless,
		"a desk-admin without a claim": admin, "a desk of every project": every} {
		_, err := s.Decide(ctx, "n1", v.ID, requests.DecisionApproved, *v.MergedSha, nil, c)
		refusal(t, err, http.StatusForbidden, "verified approver")
		if e, err := s.EligibilityOf(ctx, "n1", v.ID, c); err != nil || len(e.HeldRoles)+len(e.EligibleRequirementIds) != 0 {
			t.Fatalf("%s: %+v %v", name, e, err)
		}
	}
	for _, c := range []requests.Caller{desk, claimless} {
		if e, err := s.EligibilityOf(ctx, "n1", v.ID, c); err != nil || !slices.Equal(e.HeldRoles, []string{"desk"}) ||
			!slices.Equal(e.EligibleRequirementIds, []string{"manual-review"}) {
			t.Fatalf("%+v %v", e, err)
		}
	}
	v, err := s.Decide(ctx, "n1", v.ID, requests.DecisionApproved, *v.MergedSha, nil, by)
	if err != nil || rel.count() != 0 {
		t.Fatalf("%v, %d releases", err, rel.count())
	}
	// The rest stays a person's.
	_, err = s.Decide(ctx, "n1", v.ID, requests.DecisionApproved, *v.MergedSha, nil, by)
	refusal(t, err, http.StatusForbidden, "config-directory")
	if v, err = s.Decide(ctx, "n1", v.ID, requests.DecisionApproved, *v.MergedSha, nil, alice); err != nil || v.State != requests.Ready {
		t.Fatalf("%v %s", err, v.State)
	}
}

// Same-project golden-masters changes (where every downstream consumer belongs
// to the request's own project, or there are none) emit no contract:*
// requirement, matching Java ContractChangeSource.
func TestSameProjectGoldenMastersNeedsNoContractApproval(t *testing.T) {
	_, s, gh, _ := gated(t)
	gh.AddRepository(testkit.Repo{ID: "r2", ProjectID: "p1", Name: "qits-consumer-service", Archetype: "SERVICE"})
	s.Downstream = downstream{repo: {"qits-consumer-service"}}
	gh.PushFiles(repo, "ticket/qits-1", "golden-masters/index.json")

	v := open(t, s, "ticket/qits-1").Request
	verdict(t, s, v, requests.VerdictGreen, "")
	v = evaluate(t, s, v)
	if len(v.ApprovalRequirements) != 0 || v.State != requests.Ready {
		t.Fatalf("expected no contract requirement for same-project consumer: state=%s reqs=%+v", v.State, v.ApprovalRequirements)
	}
}

// Attempt timing tracks $start -> $finish: a rejection sets AttemptFinishedAt,
// and a subsequent commit moves AttemptStartedAt forward and clears AttemptFinishedAt.
func TestAttemptTimingLifecycle(t *testing.T) {
	_, s, gh, _ := gated(t)
	v := open(t, s, branch(gh, "ticket/qits-1")).Request
	if v.AttemptStartedAt.String() == "" || v.AttemptFinishedAt != nil {
		t.Fatalf("initial attempt timing: start=%q finish=%v", v.AttemptStartedAt, v.AttemptFinishedAt)
	}
	firstStart, err := time.Parse(time.RFC3339Nano, written(v.AttemptStartedAt))
	if err != nil {
		t.Fatalf("parse initial start: %v", err)
	}
	verdict(t, s, v, requests.VerdictRed, "STEP_FAILED")
	v = evaluate(t, s, v)
	if v.State != requests.Rejected || v.AttemptFinishedAt == nil {
		t.Fatalf("after rejection: state=%s finish=%v", v.State, v.AttemptFinishedAt)
	}
	rejectedAt, err := time.Parse(time.RFC3339Nano, written(v.AttemptFinishedAt))
	if err != nil || rejectedAt.Before(firstStart) {
		t.Fatalf("rejectedAt=%v firstStart=%v err=%v", rejectedAt, firstStart, err)
	}
	time.Sleep(10 * time.Millisecond)
	// A new commit on the branch owes a fold, moving $start to the new event point.
	gh.PushFiles(repo, "ticket/qits-1", "fix.txt")
	if err := s.BranchMoved(ctx, repo, "ticket/qits-1"); err != nil {
		t.Fatal(err)
	}
	v2, err := s.Get(ctx, repo, v.ID)
	if err != nil {
		t.Fatal(err)
	}
	if v2.AttemptFinishedAt != nil {
		t.Fatalf("expected attemptFinishedAt cleared after new commit, got %s", v2.AttemptFinishedAt)
	}
	secondStart, err := time.Parse(time.RFC3339Nano, written(v2.AttemptStartedAt))
	if err != nil || !secondStart.After(rejectedAt) {
		t.Fatalf("secondStart=%v want > rejectedAt=%v (err=%v)", secondStart, rejectedAt, err)
	}
}

// heldByTwo opens a request of repo held by two building upstream
// requests, lib-rr-1 and then lib2-rr-1, and evaluates it.
func heldByTwo(t *testing.T) (*requests.Service, requests.View) {
	t.Helper()
	env, s, gh, _ := gated(t)
	for _, r := range []testkit.Repo{
		{ID: "r2", ProjectID: "p1", ProjectSlug: "qits", Name: "qits-lib", ShortSlug: "lib"},
		{ID: "r3", ProjectID: "p1", ProjectSlug: "qits", Name: "qits-lib2", ShortSlug: "lib2"},
	} {
		env.Githost.AddRepository(r)
		gh.Push(r.ID, "ticket/qits-2")
		up, err := s.Open(ctx, r.ID, "ticket/qits-2", "", system)
		if err != nil {
			t.Fatal(err)
		}
		verdict(t, s, up.Request, requests.VerdictRunning, "")
	}
	s.Downstream = downstream{"r2": {"qits-ci-service"}, "r3": {"qits-ci-service"}, repo: {}}
	return s, evaluate(t, s, open(t, s, branch(gh, "ticket/qits-1")).Request)
}

// The upstream gate lists the upstream requests holding it as its checks,
// by qualified id in the order the detail names them; the other gates list
// none (qits-3942).
func TestTheUpstreamGateChecksWhilePending(t *testing.T) {
	_, v := heldByTwo(t)
	g := gateOf(v, requests.KindUpstream)
	if g.State != requests.GatePending || !slices.Equal(g.Checks, []string{"lib-rr-1", "lib2-rr-1"}) ||
		*g.Detail != "Waiting for upstream releases: lib-rr-1, lib2-rr-1." {
		t.Fatalf("%+v %q", g, text(g.Detail))
	}
	for _, o := range v.QualityGates {
		if o.Kind != requests.KindUpstream && (o.Checks == nil || len(o.Checks) != 0) {
			t.Fatalf("%s checks %#v", o.Kind, o.Checks)
		}
	}
}

// A check is what Override takes: overriding one leaves the other holding;
// once all are overridden the PASSED gate keeps listing them.
func TestTheUpstreamGateChecksOnceOverridden(t *testing.T) {
	s, v := heldByTwo(t)
	v, err := s.Override(ctx, repo, v.ID, gateOf(v, requests.KindUpstream).Checks[0], nil, alice)
	if g := gateOf(v, requests.KindUpstream); err != nil || g.State != requests.GatePending || !slices.Equal(g.Checks, []string{"lib2-rr-1"}) {
		t.Fatalf("%v %+v", err, g)
	}
	v, err = s.Override(ctx, repo, v.ID, gateOf(v, requests.KindUpstream).Checks[0], nil, desk)
	g := gateOf(v, requests.KindUpstream)
	if err != nil || g.State != requests.GatePassed || !slices.Equal(g.Checks, []string{"lib-rr-1", "lib2-rr-1"}) ||
		*g.Detail != "Overridden: lib-rr-1 (alice), lib2-rr-1 (desk-p1)." {
		t.Fatalf("%v %+v %q", err, g, text(g.Detail))
	}
	// Once its build started the gate no longer applies, and lists none.
	verdict(t, s, v, requests.VerdictRunning, "")
	if g := gateOf(evaluate(t, s, v), requests.KindUpstream); g.Checks == nil || len(g.Checks) != 0 {
		t.Fatalf("%+v", g)
	}
}

// With no upstream in flight the gate passes and lists no check.
func TestTheUpstreamGateChecksWithNoUpstream(t *testing.T) {
	_, s, gh, _ := gated(t)
	s.Downstream = downstream{repo: {}}
	v := evaluate(t, s, open(t, s, branch(gh, "ticket/qits-1")).Request)
	if g := gateOf(v, requests.KindUpstream); g.State != requests.GatePassed || g.Checks == nil || len(g.Checks) != 0 {
		t.Fatalf("%+v", g)
	}
}
