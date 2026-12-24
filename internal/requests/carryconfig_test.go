package requests_test

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// A REQUEST approval satisfies config-directory at a later fold only while
// the changes under .config/qits/ are the ones it approved (qits-5125).

const (
	configBranch = "ticket/qits-1"
	releaseYml   = ".config/qits/release.yml"
	endpointsYml = ".config/qits/endpoints.yml"
)

// requestApproved opens a request that needs manual-review, with push made
// on its branch first, and approves its first fold for the whole request.
func requestApproved(t *testing.T, push func(gh *testkit.Githost)) (*testkit.Env, *requests.Service, *testkit.Githost, requests.View) {
	t.Helper()
	env, s, gh, _ := gated(t)
	gh.SetFile(repo, ".config/qits/release-requests.yml", "manual-review: true\n")
	push(gh)
	v := open(t, s, configBranch).Request
	return env, s, gh, approveRequest(t, s, green(t, s, v))
}

// green builds the request's fold and reads its gates.
func green(t *testing.T, s *requests.Service, v requests.View) requests.View {
	t.Helper()
	verdict(t, s, v, requests.VerdictGreen, "")
	return evaluate(t, s, v)
}

func approveRequest(t *testing.T, s *requests.Service, v requests.View) requests.View {
	t.Helper()
	v, err := s.DecideKind(ctx, repo, v.ID, requests.DecisionApproved, apigen.ApprovalKindRequest.String(), *v.MergedSha, nil, alice)
	if err != nil || v.State != requests.Ready {
		t.Fatalf("%v %s %q", err, v.State, text(v.Detail))
	}
	return v
}

// asksAgain proves v waits for config-directory alone, and for the others
// named, in the view, the gate and the events the desk is told by, and that a
// new approval is taken.
func asksAgain(t *testing.T, env *testkit.Env, s *requests.Service, v requests.View, others ...string) requests.View {
	t.Helper()
	open := append(others, "config-directory")
	if v.State != requests.Folded || *v.ApprovalState != requests.ApprovalWaiting ||
		gateOf(v, requests.KindApproval).State != requests.GatePending || !strings.Contains(text(v.Detail), "config-directory") {
		t.Fatalf("the earlier approval covers the change: %s %s %q", v.State, *v.ApprovalState, text(v.Detail))
	}
	want := []string{}
	for _, r := range v.ApprovalRequirements {
		if r.Satisfied == slices.Contains(open, r.ID) {
			t.Fatalf("%s satisfied: %v", r.ID, r.Satisfied)
		}
		if r.Satisfied {
			want = append(want, r.ID+"=SATISFIED")
		} else {
			want = append(want, r.ID+"=OPEN")
		}
	}
	if got := notices(env, *v.MergedSha); !slices.Equal(got, want) {
		t.Fatalf("announced %v, not %v", got, want)
	}
	if waits, err := s.AwaitsApproval(ctx, v.ID, *v.MergedSha); err != nil || !waits {
		t.Fatalf("awaits approval: %v %v", waits, err)
	}
	return approveRequest(t, s, v)
}

// holds proves the approval given at first still satisfies v.
func holds(t *testing.T, env *testkit.Env, v requests.View, first string) {
	t.Helper()
	if v.State != requests.Ready || *v.ApprovalState != requests.ApprovalApproved || gateOf(v, requests.KindApproval).State != requests.GatePassed {
		t.Fatalf("asked again: %s %s %q", v.State, *v.ApprovalState, text(v.Detail))
	}
	for _, r := range v.ApprovalRequirements {
		if r.SatisfiedBy == nil || r.SatisfiedBy.MergedSha != first {
			t.Fatalf("%s is satisfied by %+v", r.ID, r.SatisfiedBy)
		}
	}
	if got := notices(env, *v.MergedSha); slices.ContainsFunc(got, func(n string) bool { return strings.HasSuffix(n, "=OPEN") }) {
		t.Fatalf("announced %v", got)
	}
}

// Criterion 1: a change under .config/qits/ that came after the approval
// waits for an approval again, a second change of an approved file too.
func TestAConfigChangeAfterARequestApprovalAsksAgain(t *testing.T) {
	plain := func(gh *testkit.Githost) { gh.Push(repo, configBranch) }
	one := func(gh *testkit.Githost) { gh.PushContent(repo, configBranch, releaseYml, "one") }
	joined := func(t *testing.T, s *requests.Service, gh *testkit.Githost, v requests.View) requests.View {
		gh.PushContent(repo, "ticket/qits-2", releaseYml, "one")
		return byJoin("ticket/qits-2")(t, s, gh, v)
	}
	pushed := func(path, content string) refoldBy {
		return func(t *testing.T, s *requests.Service, gh *testkit.Githost, v requests.View) requests.View {
			gh.PushContent(repo, configBranch, path, content)
			return refold(t, s, gh, v, "main")
		}
	}
	for name, c := range map[string]struct {
		before func(gh *testkit.Githost)
		after  refoldBy
	}{
		"the first change":        {plain, pushed(releaseYml, "one")},
		"another file":            {one, pushed(endpointsYml, "one")},
		"the same file once more": {one, pushed(releaseYml, "two")},
		"a branch that joins":     {plain, joined},
	} {
		t.Run(name, func(t *testing.T) {
			env, s, gh, v := requestApproved(t, c.before)
			v = green(t, s, c.after(t, s, gh, v))
			v = asksAgain(t, env, s, v)
			// The new approval holds in turn.
			second := *v.MergedSha
			v = green(t, s, refold(t, s, gh, v, "main"))
			if v.State != requests.Ready || v.ApprovalRequirements[1].SatisfiedBy.MergedSha != second {
				t.Fatalf("%s %+v", v.State, v.ApprovalRequirements)
			}
		})
	}
}

// Criterion 2: the same changes under .config/qits/ keep the approval, when
// main moved, there too, when the branch changed something else, and when a
// branch joined.
func TestTheSameConfigChangesKeepTheRequestApproval(t *testing.T) {
	env, s, gh, v := requestApproved(t, func(gh *testkit.Githost) { gh.PushContent(repo, configBranch, releaseYml, "one") })
	first := *v.MergedSha
	for name, by := range map[string]refoldBy{
		"main moved": func(t *testing.T, s *requests.Service, gh *testkit.Githost, v requests.View) requests.View {
			return refold(t, s, gh, v, "main", "other.txt")
		},
		"main moved under .config/qits/": func(t *testing.T, s *requests.Service, gh *testkit.Githost, v requests.View) requests.View {
			return refold(t, s, gh, v, "main", endpointsYml)
		},
		"the branch moved": func(t *testing.T, s *requests.Service, gh *testkit.Githost, v requests.View) requests.View {
			return refold(t, s, gh, v, configBranch, "code.go")
		},
		"a branch joined": byJoin("ticket/qits-2"),
		"a bump":          byCommit("dependency-bump"),
		"the same once more": func(t *testing.T, s *requests.Service, gh *testkit.Githost, v requests.View) requests.View {
			gh.PushContent(repo, configBranch, releaseYml, "one")
			return refold(t, s, gh, v, "main")
		},
	} {
		old := *v.MergedSha
		if v = green(t, s, by(t, s, gh, v)); *v.MergedSha == old {
			t.Fatalf("%s: no new fold", name)
		}
		if len(v.ApprovalRequirements) != 2 {
			t.Fatalf("%s: %+v", name, v.ApprovalRequirements)
		}
		holds(t, env, v, first)
	}
}

// Criterion 3: every other requirement carries while it holds the same paths,
// though what is in them changed again (qits-5220 asks for a new path).
func TestOtherRequirementsCarryWhileTheirPathsAreApproved(t *testing.T) {
	env, s, gh, v := requestApproved(t, func(gh *testkit.Githost) {
		gh.PushContent(repo, configBranch, "golden-masters/index.json", "one")
	})
	first := *v.MergedSha
	gh.PushContent(repo, configBranch, "golden-masters/index.json", "two")
	v = green(t, s, refold(t, s, gh, v, "main"))
	if len(v.ApprovalRequirements) != 2 || v.ApprovalRequirements[1].ID != "contract:qits-ci-service" {
		t.Fatalf("%+v", v.ApprovalRequirements)
	}
	holds(t, env, v, first)
	// A change under .config/qits/ asks for that one alone (asksAgain).
	gh.PushContent(repo, configBranch, releaseYml, "one")
	v = green(t, s, refold(t, s, gh, v, "main"))
	if len(v.ApprovalRequirements) != 3 {
		t.Fatalf("%+v", v.ApprovalRequirements)
	}
	asksAgain(t, env, s, v)
}

// A comparison that cannot be made asks again: a list of changes cut off at
// the approved fold, at the new one, or at both. A cut-off list needs the
// contract approval too, and it holds no better.
func TestACutOffListAsksAgain(t *testing.T) {
	cutOff := func(gh *testkit.Githost, on bool) {
		if !on {
			gh.Answer(testkit.ReadChanges, 0, nil)
			return
		}
		blob := strings.Repeat("a", 40)
		gh.Answer(testkit.ReadChanges, http.StatusOK, githost.Changes{Truncated: true, Total: 5,
			Files: []githost.FileChange{{Path: releaseYml, ChangeType: "ADDED", NewSha: &blob}}})
	}
	for name, c := range map[string]struct{ approved, now bool }{
		"at the approved fold": {true, false}, "at the new fold": {false, true}, "at both": {true, true},
	} {
		t.Run(name, func(t *testing.T) {
			env, s, gh, v := requestApproved(t, func(gh *testkit.Githost) {
				gh.PushContent(repo, configBranch, releaseYml, "one")
				cutOff(gh, c.approved)
			})
			cutOff(gh, c.now)
			var others []string
			if c.now {
				others = []string{"contract:qits-ci-service"}
			}
			asksAgain(t, env, s, green(t, s, refold(t, s, gh, v, "main")), others...)
		})
	}
}

// A fold whose changes cannot be read is not READY on the approval of an
// earlier one; once it reads, it is judged by them.
func TestAnUnreadableFoldWaits(t *testing.T) {
	env, s, gh, v := requestApproved(t, func(gh *testkit.Githost) { gh.PushContent(repo, configBranch, releaseYml, "one") })
	gh.PushContent(repo, configBranch, releaseYml, "two")
	v = refold(t, s, gh, v, "main")
	verdict(t, s, v, requests.VerdictGreen, "")
	gh.Answer(testkit.ReadChanges, http.StatusServiceUnavailable, map[string]string{"error": "unavailable"})
	if err := s.Evaluate(ctx, v.ID); !errors.Is(err, requests.ErrGithost) {
		t.Fatal(err)
	}
	got, err := s.Get(ctx, repo, v.ID)
	if err != nil || got.State != requests.Folded || gateOf(got, requests.KindApproval).State != requests.GatePending {
		t.Fatalf("%v %s %+v", err, got.State, got.QualityGates)
	}
	gh.Answer(testkit.ReadChanges, 0, nil)
	asksAgain(t, env, s, evaluate(t, s, got))
}

// An approval recorded before what it was given on was stored (V0060) holds at
// its own fold and is asked for again at the next one. A request that is past
// its approval keeps showing it.
func TestAnApprovalWithoutACopyOfWhatItWasGivenOn(t *testing.T) {
	_, s, gh, v := requestApproved(t, func(gh *testkit.Githost) { gh.PushContent(repo, configBranch, releaseYml, "one") })
	if _, err := s.DB.Exec(ctx, "update release_approval set given = null"); err != nil {
		t.Fatal(err)
	}
	if v = evaluate(t, s, v); v.State != requests.Ready {
		t.Fatalf("%s %q", v.State, text(v.Detail))
	}
	v = green(t, s, refold(t, s, gh, v, "main"))
	for _, state := range []string{requests.Released, requests.Finalized} {
		if _, err := s.DB.Exec(ctx, "update release_request set state = $1", state); err != nil {
			t.Fatal(err)
		}
		if past := get(t, s, v.ID); *past.ApprovalState != requests.ApprovalApproved {
			t.Fatalf("a %s request reads %s", state, *past.ApprovalState)
		}
	}
	if _, err := s.DB.Exec(ctx, "update release_request set state = $1", v.State); err != nil {
		t.Fatal(err)
	}
	if v.State != requests.Folded || *v.ApprovalState != requests.ApprovalWaiting {
		t.Fatalf("%s %s", v.State, *v.ApprovalState)
	}
	for _, r := range v.ApprovalRequirements {
		if r.Satisfied {
			t.Fatalf("%s is satisfied by %+v", r.ID, r.SatisfiedBy)
		}
	}
	approveRequest(t, s, v)
}
