package requests_test

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// The two kinds of approval (qits-4032): a SHA approval lapses when the
// request folds again, a REQUEST approval holds across every later fold,
// and only the decision carries: the build and the automations run again on
// every fold.

// carrying opens a request that needs a person's approval, with the stored
// automations as its gate, decided with none owed on its first fold.
func carrying(t *testing.T) (*testkit.Env, *requests.Service, *testkit.Githost, requests.View) {
	t.Helper()
	env, s, gh, _ := gated(t)
	s.Automations = requests.StoredAutomations{Service: s}
	gh.SetFile(repo, ".config/qits/release-requests.yml", "manual-review: true\n")
	v := open(t, s, branch(gh, "ticket/qits-1")).Request
	decided(t, store.New(s.DB), v, nil)
	return env, s, gh, v
}

// A refold is one of the three ways a request folds again on its own.
type refoldBy func(t *testing.T, s *requests.Service, gh *testkit.Githost, v requests.View) requests.View

// byJoin opens a second branch, which joins the request.
func byJoin(name string) refoldBy {
	return func(t *testing.T, s *requests.Service, gh *testkit.Githost, v requests.View) requests.View {
		t.Helper()
		a := open(t, s, branch(gh, name))
		if a.Request.ID != v.ID || a.Placement.Outcome != requests.Joined {
			t.Fatalf("%s did not join %s: %+v", name, v.QualifiedID, a.Placement)
		}
		return a.Request
	}
}

// byCommit has an automation of kind commit on the fold, which the next
// fold takes in: dependency-bump is a dependency bump, any other kind an
// automation.
func byCommit(kind string) refoldBy {
	return func(t *testing.T, s *requests.Service, gh *testkit.Githost, v requests.View) requests.View {
		t.Helper()
		q := store.New(s.DB)
		head := gh.Push(repo, "rel/"+v.QualifiedID+"/auto/"+kind)
		row, err := q.InsertAutomation(ctx, store.InsertAutomationParams{ID: kind + "-" + (*v.MergedSha)[:8], RequestID: v.ID,
			Sha: *v.MergedSha, Kind: kind, State: "REQUESTED", Trigger: "FOLD", CreatedAt: time.Now()})
		if err != nil {
			t.Fatal(err)
		}
		setState(t, q, row, "COMMITTED", &head)
		if err := s.OweFold(ctx, v.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Fold(ctx, v.ID); err != nil {
			t.Fatal(err)
		}
		got, err := s.Get(ctx, repo, v.ID)
		if err != nil {
			t.Fatal(err)
		}
		if parents := gh.Parents(repo, *got.MergedSha); !slices.Contains(parents, head) {
			t.Fatalf("the %s commit %s is not in the fold %s: %v", kind, head, *got.MergedSha, parents)
		}
		return got
	}
}

var refolds = []struct {
	name string
	by   refoldBy
}{
	{"join", byJoin("ticket/qits-2")},
	{"bump", byCommit("dependency-bump")},
	{"automation", byCommit("entity-diagram")},
}

// refoldOnce folds v again and proves every gate but the approval starts
// over on the new fold: no build verdict, the automations undecided.
func refoldOnce(t *testing.T, s *requests.Service, gh *testkit.Githost, v requests.View, by refoldBy) requests.View {
	t.Helper()
	old := *v.MergedSha
	v = by(t, s, gh, v)
	if v.MergedSha == nil || *v.MergedSha == old {
		t.Fatalf("no new fold after %s", old)
	}
	v = evaluate(t, s, v)
	if v.BuildVerdict != nil || gateOf(v, requests.KindAutomations).State != requests.GatePending ||
		v.State != requests.Folded || !strings.Contains(text(v.Detail), "automations") {
		t.Fatalf("a gate of %s counted for %s: %s %q %+v %+v", old, *v.MergedSha, v.State, text(v.Detail), v.BuildVerdict, v.QualityGates)
	}
	decided(t, store.New(s.DB), v, nil)
	if v = evaluate(t, s, v); v.State != requests.Folded || !strings.Contains(text(v.Detail), "build") {
		t.Fatalf("the build of %s counted for %s: %s %q", old, *v.MergedSha, v.State, text(v.Detail))
	}
	verdict(t, s, v, requests.VerdictGreen, "")
	return evaluate(t, s, v)
}

// A SHA approval lapses on each refold: a join, a bump and an automation
// commit each read WAITING again until it is approved anew.
func TestASHAApprovalLapsesOnEveryRefold(t *testing.T) {
	_, s, gh, v := carrying(t)
	// The kind left out, named, and named in lower case are one.
	kinds := []string{"", apigen.ApprovalKindSha.String(), "sha"}
	verdict(t, s, v, requests.VerdictGreen, "")
	for i, r := range refolds {
		got, err := s.DecideKind(ctx, repo, v.ID, requests.DecisionApproved, kinds[i], *v.MergedSha, nil, alice)
		if err != nil || got.State != requests.Ready || got.ApprovalRequirements[0].SatisfiedBy.Kind.String() != apigen.ApprovalKindSha.String() {
			t.Fatalf("%s: %v %s %+v", r.name, err, got.State, got.ApprovalRequirements)
		}
		approvedAt := *got.MergedSha
		v = refoldOnce(t, s, gh, got, r.by)
		if v.State != requests.Folded || *v.ApprovalState != requests.ApprovalWaiting || v.ApprovalRequirements[0].Satisfied ||
			!strings.Contains(text(v.Detail), "Waiting for approval") {
			t.Fatalf("after a %s the SHA approval of %s counted at %s: %s %q", r.name, approvedAt, *v.MergedSha, v.State, text(v.Detail))
		}
	}
	all, err := s.Approvals(ctx, repo, v.ID)
	if err != nil || len(all) != 3 {
		t.Fatalf("%+v %v", all, err)
	}
	for _, a := range all {
		if a.Kind.String() != apigen.ApprovalKindSha.String() {
			t.Fatalf("%+v", a)
		}
	}
}

// A REQUEST approval holds across every later fold: a join, a bump and an
// automation commit, one after the other. Each fold still waits for its own
// automations and its own build before it is READY.
func TestARequestApprovalHoldsAcrossEveryRefold(t *testing.T) {
	_, s, gh, v := carrying(t)
	first := *v.MergedSha
	verdict(t, s, v, requests.VerdictGreen, "")
	v, err := s.DecideKind(ctx, repo, v.ID, requests.DecisionApproved, "request", first, nil, alice)
	if err != nil || v.State != requests.Ready {
		t.Fatalf("%v %s %q", err, v.State, text(v.Detail))
	}
	for _, r := range refolds {
		v = refoldOnce(t, s, gh, v, r.by)
		sb := v.ApprovalRequirements[0].SatisfiedBy
		if v.State != requests.Ready || *v.ApprovalState != requests.ApprovalApproved || sb == nil ||
			sb.Kind.String() != apigen.ApprovalKindRequest.String() || sb.MergedSha != first || sb.Approver != "alice" || text(v.ApprovedBy) != "alice" {
			t.Fatalf("after a %s the REQUEST approval of %s did not hold at %s: %s %q %+v", r.name, first, *v.MergedSha, v.State, text(v.Detail), sb)
		}
	}
	all, err := s.Approvals(ctx, repo, v.ID)
	if err != nil || len(all) != 1 || all[0].Kind.String() != apigen.ApprovalKindRequest.String() || all[0].MergedSha != first {
		t.Fatalf("%+v %v", all, err)
	}
}

// Both kinds, each refold on its own: the SHA approval lapses, the REQUEST
// one holds, and the build and the automations run again either way.
func TestBothKindsAcrossEachRefold(t *testing.T) {
	for _, r := range refolds {
		for _, kind := range []string{apigen.ApprovalKindSha.String(), apigen.ApprovalKindRequest.String()} {
			t.Run(r.name+"/"+kind, func(t *testing.T) {
				_, s, gh, v := carrying(t)
				// Approved while the build runs: the decision does not wait for it.
				verdict(t, s, v, requests.VerdictRunning, "")
				v, err := s.DecideKind(ctx, repo, v.ID, requests.DecisionApproved, kind, *v.MergedSha, nil, alice)
				if err != nil || v.State != requests.Folded || *v.ApprovalState != requests.ApprovalApproved {
					t.Fatalf("%v %s", err, v.State)
				}
				v = refoldOnce(t, s, gh, v, r.by)
				want := map[string]string{apigen.ApprovalKindSha.String(): requests.ApprovalWaiting, apigen.ApprovalKindRequest.String(): requests.ApprovalApproved}[kind]
				wantState := map[string]string{apigen.ApprovalKindSha.String(): requests.Folded, apigen.ApprovalKindRequest.String(): requests.Ready}[kind]
				if *v.ApprovalState != want || v.State != wantState {
					t.Fatalf("%s %s %q", *v.ApprovalState, v.State, text(v.Detail))
				}
			})
		}
	}
}

// policy is a carry policy the test switches, recording what it was asked.
type policy struct {
	mu    sync.Mutex
	holds bool
	asked []string
}

func (p *policy) Holds(_ context.Context, r store.ReleaseRequest, a store.ReleaseApproval, sha string) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.asked = append(p.asked, a.Kind+" "+a.MergedSha+"->"+sha)
	return p.holds, nil
}

func (p *policy) set(holds bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.holds, p.asked = holds, nil
}

func (p *policy) questions() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.asked...)
}

// The carry policy alone decides whether a REQUEST approval of an earlier
// fold holds: refused, the fold waits; allowed, the same stored decision
// satisfies it with nothing written. It is asked about carried REQUEST
// decisions only, never about a decision on the fold itself.
func TestTheCarryPolicyAloneDecides(t *testing.T) {
	_, s, gh, v := carrying(t)
	p := &policy{}
	s.ApprovalCarry = p
	first := *v.MergedSha
	verdict(t, s, v, requests.VerdictGreen, "")
	v, err := s.DecideKind(ctx, repo, v.ID, requests.DecisionApproved, apigen.ApprovalKindRequest.String(), first, nil, alice)
	if err != nil || v.State != requests.Ready || len(p.questions()) != 0 {
		t.Fatalf("%v %s, asked %v", err, v.State, p.questions())
	}
	v = refoldOnce(t, s, gh, v, byJoin("ticket/qits-2"))
	second := *v.MergedSha
	if v.State != requests.Folded || *v.ApprovalState != requests.ApprovalWaiting {
		t.Fatalf("a refused carry held: %s %s", v.State, *v.ApprovalState)
	}
	asked := p.questions()
	if len(asked) == 0 || asked[0] != "REQUEST "+first+"->"+second {
		t.Fatalf("asked %v", asked)
	}
	// The policy turns: the stored approval holds, nothing new is decided.
	p.set(true)
	if v = evaluate(t, s, v); v.State != requests.Ready || *v.ApprovalState != requests.ApprovalApproved {
		t.Fatalf("an allowed carry did not hold: %s %s", v.State, *v.ApprovalState)
	}
	// A SHA approval at the fold itself never asks the policy.
	_, s2, gh2, w := carrying(t)
	p2 := &policy{}
	s2.ApprovalCarry = p2
	verdict(t, s2, w, requests.VerdictGreen, "")
	if _, err := s2.DecideKind(ctx, repo, w.ID, requests.DecisionApproved, apigen.ApprovalKindSha.String(), *w.MergedSha, nil, alice); err != nil {
		t.Fatal(err)
	}
	refoldOnce(t, s2, gh2, w, byJoin("ticket/qits-2"))
	if asked := p2.questions(); len(asked) != 0 {
		t.Fatalf("a SHA decision reached the policy: %v", asked)
	}
}

// A decline is per fold: it takes no REQUEST kind, and a SHA decline after
// a REQUEST approval rejects that fold only; the next fold reads the
// carried approval again.
func TestADeclineIsPerFold(t *testing.T) {
	_, s, gh, v := carrying(t)
	sha := *v.MergedSha
	_, err := s.DecideKind(ctx, repo, v.ID, requests.DecisionDeclined, apigen.ApprovalKindRequest.String(), sha, nil, alice)
	refusal(t, err, http.StatusBadRequest, "decline")
	_, err = s.DecideKind(ctx, repo, v.ID, requests.DecisionApproved, "FOLD", sha, nil, alice)
	refusal(t, err, http.StatusBadRequest, "SHA")
	verdict(t, s, v, requests.VerdictRunning, "")
	if _, err := s.DecideKind(ctx, repo, v.ID, requests.DecisionApproved, apigen.ApprovalKindRequest.String(), sha, nil, alice); err != nil {
		t.Fatal(err)
	}
	v = refoldOnce(t, s, gh, v, byCommit("dependency-bump"))
	if v.State != requests.Ready {
		t.Fatalf("%s %q", v.State, text(v.Detail))
	}
	// A decline after a REQUEST approval, on a fold not built yet.
	_, s, gh, v = carrying(t)
	verdict(t, s, v, requests.VerdictRunning, "")
	if _, err := s.DecideKind(ctx, repo, v.ID, requests.DecisionApproved, apigen.ApprovalKindRequest.String(), *v.MergedSha, nil, alice); err != nil {
		t.Fatal(err)
	}
	v = byJoin("ticket/qits-2")(t, s, gh, v)
	note := "not this one"
	v, err = s.Decide(ctx, repo, v.ID, requests.DecisionDeclined, *v.MergedSha, &note, bob)
	// The fold has not passed its automations yet, so it is not REJECTED
	// yet either; its approval reads DECLINED.
	if err != nil || *v.ApprovalState != requests.ApprovalDeclined {
		t.Fatalf("%v %s %s", err, v.State, *v.ApprovalState)
	}
	declined := *v.MergedSha
	v = refoldOnce(t, s, gh, v, byCommit("entity-diagram"))
	if v.State != requests.Ready || *v.ApprovalState != requests.ApprovalApproved {
		t.Fatalf("the decline of %s held at %s: %s %q", declined, *v.MergedSha, v.State, text(v.Detail))
	}
	all, _ := s.Approvals(ctx, repo, v.ID)
	if len(all) != 2 || all[0].Kind.String() != apigen.ApprovalKindSha.String() || all[0].Decision != requests.DecisionDeclined || all[1].Kind.String() != apigen.ApprovalKindRequest.String() {
		t.Fatalf("%+v", all)
	}
}
