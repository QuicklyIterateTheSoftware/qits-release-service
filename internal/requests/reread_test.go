package requests_test

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// The requirements are read again when the fold's base moves under it, and an
// approval answers only what it was given on (qits-5220).

const screenshots = "automation:screenshot-baselines"

// shot is the reference of a screenshot.
func shot(name string) string { return ".baselines/__screenshots__/" + name + ".png.ref" }

// built decides the automations of v's fold with none owed, builds it green
// and reads its gates.
func built(t *testing.T, s *requests.Service, v requests.View) requests.View {
	t.Helper()
	decided(t, store.New(s.DB), v, nil)
	return green(t, s, v)
}

func decide(t *testing.T, s *requests.Service, v requests.View, kind apigen.ApprovalKind) requests.View {
	t.Helper()
	v, err := s.DecideKind(ctx, repo, v.ID, requests.DecisionApproved, kind.String(), *v.MergedSha, nil, alice)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// need is v's requirement id; nil when it has none.
func need(v requests.View, id string) *requests.RequirementView {
	for i := range v.ApprovalRequirements {
		if v.ApprovalRequirements[i].ID == id {
			return &v.ApprovalRequirements[i]
		}
	}
	return nil
}

// waitsFor proves v waits for an approval of the screenshots.
func waitsFor(t *testing.T, v requests.View) {
	t.Helper()
	if n := need(v, screenshots); v.State != requests.Folded || *v.ApprovalState != requests.ApprovalWaiting || n == nil || n.Satisfied {
		t.Fatalf("not asked: %s %s %q %+v", v.State, *v.ApprovalState, text(v.Detail), v.ApprovalRequirements)
	}
}

// second releases a request that changes a screenshot as far as RELEASED, its
// tag not on main, and opens a second request that changes files.
func second(t *testing.T, files ...string) (env *testkit.Env, s *requests.Service, gh *testkit.Githost, first, next requests.View) {
	t.Helper()
	env, s, gh = releasing(t)
	gh.SkipContained(true)
	gh.SetFile(repo, ".config/qits/release.yml", "artifacts:\n  - { type: maven, name: eu.wohlben.qits:a }\n")
	s.Automations = requests.StoredAutomations{Service: s}
	s.Committer = &committer{s: s, state: requests.PhasePassed, write: true}
	s.Publish = publishing{state: requests.PhasePending}
	gh.PushFiles(repo, "ticket/qits-1", shot("a"))
	first = decide(t, s, built(t, s, open(t, s, "ticket/qits-1").Request), apigen.ApprovalKindSha)
	if first = get(t, s, first.ID); first.State != requests.Released {
		t.Fatalf("%s %q", first.State, text(first.Detail))
	}
	s.Releaser = &releaser{}
	gh.PushFiles(repo, "ticket/qits-2", files...)
	next = built(t, s, open(t, s, "ticket/qits-2").Request)
	if next.ID == first.ID {
		t.Fatal("one request")
	}
	return env, s, gh, first, next
}

// finalize puts the first request on main, and folds and reads the other again:
// its fold is the same commit.
func finalize(t *testing.T, s *requests.Service, first, next requests.View) requests.View {
	t.Helper()
	s.Publish = publishing{state: requests.PhasePassed, detail: "published"}
	forceDue(t, s, first.ID)
	pass(t, s)
	if got := get(t, s, first.ID); got.State != requests.Finalized {
		t.Fatalf("%s %q", got.State, text(got.Detail))
	}
	if err := s.BranchMoved(ctx, repo, "main"); err != nil {
		t.Fatal(err)
	}
	s.FoldOwed(ctx)
	got := evaluate(t, s, next)
	if *got.MergedSha != *next.MergedSha {
		t.Fatalf("the fold moved from %s to %s", *next.MergedSha, *got.MergedSha)
	}
	return got
}

// The files of a release that finalizes leave the next request's box, as they
// leave its Changes view, though its fold stays: a requirement that was only
// about them goes, and goes out as VOID.
func TestAFinalizedReleaseLeavesTheNextRequestsBox(t *testing.T) {
	env, s, _, first, next := second(t, "code.go")
	if n := need(next, screenshots); n == nil || !slices.Equal(n.Detail, []string{shot("a")}) {
		t.Fatalf("%+v", next.ApprovalRequirements)
	}
	waitsFor(t, next)
	next = finalize(t, s, first, next)
	if len(next.ApprovalRequirements) != 0 || *next.ApprovalState != requests.ApprovalNotRequired || next.State != requests.Ready {
		t.Fatalf("%s %+v", next.State, next.ApprovalRequirements)
	}
	if got := notices(env, *next.MergedSha); !slices.Equal(got, []string{screenshots + "=OPEN", screenshots + "=VOID"}) {
		t.Fatalf("announced %v", got)
	}
	changes, err := s.ChangesOf(ctx, repo, next.ID, 0)
	if err != nil || slices.ContainsFunc(changes.Files, func(f requests.FileChange) bool { return f.Path == shot("a") }) {
		t.Fatalf("%v %+v", err, changes.Files)
	}
}

// An approval of the longer list stays, SHA or REQUEST, when what is left of
// it was in there. It covers no screenshot a later fold adds.
func TestAnApprovalStaysWhenTheListNarrows(t *testing.T) {
	for _, kind := range []apigen.ApprovalKind{apigen.ApprovalKindSha, apigen.ApprovalKindRequest} {
		t.Run(kind.String(), func(t *testing.T) {
			env, s, gh, first, next := second(t, shot("b"))
			next = decide(t, s, next, kind)
			if n := need(next, screenshots); next.State != requests.Ready || !slices.Equal(n.Detail, []string{shot("a"), shot("b")}) {
				t.Fatalf("%s %+v", next.State, n)
			}
			next = finalize(t, s, first, next)
			if n := need(next, screenshots); next.State != requests.Ready || !slices.Equal(n.Detail, []string{shot("b")}) || !n.Satisfied {
				t.Fatalf("%s %q %+v", next.State, text(next.Detail), n)
			}
			if got := notices(env, *next.MergedSha); !slices.Equal(got, []string{screenshots + "=OPEN", screenshots + "=SATISFIED"}) {
				t.Fatalf("announced %v", got)
			}
			next = built(t, s, refold(t, s, gh, next, "ticket/qits-2", shot("never-shown")))
			waitsFor(t, next)
			if got := notices(env, *next.MergedSha); !slices.Equal(got, []string{screenshots + "=OPEN"}) {
				t.Fatalf("announced %v", got)
			}
		})
	}
}

// A REQUEST approval holds at later folds for the paths it was given on. A new
// one asks again, past the 20 the box lists too, and the new approval holds
// for all of them.
func TestARequestApprovalCoversThePathsItWasGivenOn(t *testing.T) {
	_, s, gh := setup(t)
	s.Releaser = &releaser{}
	s.Automations = requests.StoredAutomations{Service: s}
	var files []string
	for i := range 25 {
		files = append(files, shot(fmt.Sprintf("a%02d", i)))
	}
	gh.PushFiles(repo, "ticket/qits-1", files...)
	v := decide(t, s, built(t, s, open(t, s, "ticket/qits-1").Request), apigen.ApprovalKindRequest)
	approved := *v.MergedSha
	// The same paths once more, all of them.
	v = built(t, s, refold(t, s, gh, v, "ticket/qits-1", files...))
	if n := need(v, screenshots); v.State != requests.Ready || n.SatisfiedBy == nil || n.SatisfiedBy.MergedSha != approved {
		t.Fatalf("%s %+v", v.State, n)
	}
	v = built(t, s, refold(t, s, gh, v, "ticket/qits-1", shot("z")))
	waitsFor(t, v)
	if n := need(v, screenshots); len(n.Detail) != 20 || slices.Contains(n.Detail, shot("z")) {
		t.Fatalf("%v", n.Detail)
	}
	v = decide(t, s, v, apigen.ApprovalKindRequest)
	approved = *v.MergedSha
	v = built(t, s, refold(t, s, gh, v, "ticket/qits-1", "code.go"))
	if n := need(v, screenshots); v.State != requests.Ready || n.SatisfiedBy == nil || n.SatisfiedBy.MergedSha != approved {
		t.Fatalf("%s %+v", v.State, n)
	}
}

// changing is a fixed list of changes, each file with a blob of its own; "path=x" gives it
// the blob x.
func changing(files ...string) githost.Changes {
	c := githost.Changes{Total: len(files)}
	for _, f := range files {
		path, blob, _ := strings.Cut(f, "=")
		c.Files = append(c.Files, githost.FileChange{Path: path, ChangeType: "ADDED", NewSha: ptr("blob" + blob)})
	}
	return c
}

// onItsBase opens a request whose fold names no commit for main, its changes
// against main's head those listed.
func onItsBase(t *testing.T, changes githost.Changes) (*testkit.Env, *requests.Service, *testkit.Githost, requests.View) {
	t.Helper()
	env, s, gh := setup(t)
	s.Releaser = &releaser{}
	s.Automations = requests.StoredAutomations{Service: s}
	gh.SkipContained(true)
	gh.Answer(testkit.ReadChanges, http.StatusOK, changes)
	return env, s, gh, built(t, s, open(t, s, branch(gh, "ticket/qits-1")).Request)
}

// mainMoves moves main under the fold, whose changes are then those listed.
func mainMoves(gh *testkit.Githost, changes githost.Changes) {
	gh.Push(repo, "main")
	gh.Answer(testkit.ReadChanges, http.StatusOK, changes)
}

// A requirement that holds a new path once it is read again opens again on the
// same fold, for either kind, and is announced again; a new requirement too.
func TestAWiderListAsksAgainOnTheSameFold(t *testing.T) {
	for _, kind := range []apigen.ApprovalKind{apigen.ApprovalKindSha, apigen.ApprovalKindRequest} {
		t.Run(kind.String(), func(t *testing.T) {
			env, s, gh, v := onItsBase(t, changing(shot("a")))
			if v = decide(t, s, v, kind); v.State != requests.Ready {
				t.Fatalf("%s %q", v.State, text(v.Detail))
			}
			mainMoves(gh, changing(shot("a"), shot("b"), releaseYml))
			v = evaluate(t, s, v)
			waitsFor(t, v)
			if n := need(v, "config-directory"); n == nil || n.Satisfied {
				t.Fatalf("%+v", v.ApprovalRequirements)
			}
			want := []string{screenshots + "=OPEN", screenshots + "=SATISFIED", "config-directory=OPEN", screenshots + "=OPEN"}
			if got := notices(env, *v.MergedSha); !slices.Equal(got, want) {
				t.Fatalf("announced %v", got)
			}
			// Announced once: the next passes say nothing.
			evaluate(t, s, v)
			if v = decide(t, s, v, kind); v.State != requests.Ready {
				t.Fatalf("%s %q", v.State, text(v.Detail))
			}
			want = append(want, "config-directory=SATISFIED", screenshots+"=SATISFIED")
			if got := notices(env, *v.MergedSha); !slices.Equal(got, want) {
				t.Fatalf("announced %v", got)
			}
		})
	}
}

// A requirement that went out as VOID and is back is announced again, and is
// void again once the fold moves on. One that stays open says nothing.
func TestARequirementThatIsBackIsAnnouncedAgain(t *testing.T) {
	env, s, gh, v := onItsBase(t, changing(shot("a"), shot("b")))
	sha := *v.MergedSha
	want := []string{screenshots + "=OPEN"}
	step := func(name string, files []string, more ...string) {
		t.Helper()
		mainMoves(gh, changing(files...))
		v = evaluate(t, s, v)
		want = append(want, more...)
		if got := notices(env, sha); !slices.Equal(got, want) {
			t.Fatalf("%s: announced %v, not %v", name, got, want)
		}
	}
	step("narrower", []string{shot("a")})
	step("gone", []string{"code.go"}, screenshots+"=VOID")
	step("back", []string{shot("a")}, screenshots+"=OPEN")
	want = append(want, screenshots+"=VOID")
	built(t, s, refold(t, s, gh, v, "ticket/qits-1"))
	if got := notices(env, sha); !slices.Equal(got, want) {
		t.Fatalf("announced %v, not %v", got, want)
	}
}

// Under .config/qits/ a file is approved with its change: one that leaves the
// list asks nothing, one that reads differently against the new base asks.
func TestAConfigFileReadAgain(t *testing.T) {
	_, s, gh, v := onItsBase(t, changing(releaseYml+"=1", endpointsYml+"=1"))
	v = decide(t, s, v, apigen.ApprovalKindRequest)
	mainMoves(gh, changing(endpointsYml+"=1"))
	if v = evaluate(t, s, v); v.State != requests.Ready || !slices.Equal(need(v, "config-directory").Detail, []string{endpointsYml}) {
		t.Fatalf("%s %+v", v.State, v.ApprovalRequirements)
	}
	mainMoves(gh, changing(endpointsYml+"=2"))
	if v = evaluate(t, s, v); v.State != requests.Folded || need(v, "config-directory").Satisfied {
		t.Fatalf("%s %+v", v.State, v.ApprovalRequirements)
	}
}

// An approval of a cut-off list holds on that very reading, and on no other of
// the same fold, cut off again or whole.
func TestAnApprovalOfACutOffListHoldsOnItsReading(t *testing.T) {
	cut := changing(shot("a"))
	cut.Truncated, cut.Total = true, 5
	for name, now := range map[string]githost.Changes{"cut off again": cut, "whole": changing(shot("a"))} {
		t.Run(name, func(t *testing.T) {
			_, s, gh, v := onItsBase(t, cut)
			v = decide(t, s, v, apigen.ApprovalKindRequest)
			if v = evaluate(t, s, v); v.State != requests.Ready || len(v.ApprovalRequirements) != 3 {
				t.Fatalf("%s %+v", v.State, v.ApprovalRequirements)
			}
			mainMoves(gh, now)
			v = evaluate(t, s, v)
			waitsFor(t, v)
			for _, n := range v.ApprovalRequirements {
				if n.Satisfied {
					t.Fatalf("%s is satisfied", n.ID)
				}
			}
		})
	}
}

// What is stored is kept, and the githost not asked for the changes, while the
// base is the same and while the request owes a fold. A reading of the previous
// binary, which names no base, is made again once.
func TestWhenTheRequirementsAreReadAgain(t *testing.T) {
	_, s, gh, v := onItsBase(t, changing(shot("a")))
	unread := func() {
		gh.Answer(testkit.ReadChanges, http.StatusServiceUnavailable, map[string]string{"error": "unavailable"})
	}
	keeps := func(why string) {
		t.Helper()
		unread()
		v = evaluate(t, s, v)
		if n := need(v, screenshots); n == nil || !slices.Equal(n.Detail, []string{shot("a")}) {
			t.Fatalf("%s: %+v", why, v.ApprovalRequirements)
		}
	}
	keeps("the same base")
	gh.Push(repo, "main")
	if err := s.Evaluate(ctx, v.ID); !errors.Is(err, requests.ErrGithost) {
		t.Fatalf("another base: %v", err)
	}
	if got := get(t, s, v.ID); got.State != requests.Folded || gateOf(got, requests.KindApproval).State != requests.GatePending {
		t.Fatalf("%s %+v", got.State, got.QualityGates)
	}
	if err := store.New(s.DB).OweFold(ctx, v.ID); err != nil {
		t.Fatal(err)
	}
	keeps("a fold owed")

	_, s, gh, v = onItsBase(t, changing(shot("a")))
	if _, err := s.DB.Exec(ctx, "update release_approval_reading set base = null"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(ctx, "update release_approval_requirement set items = null"); err != nil {
		t.Fatal(err)
	}
	evaluate(t, s, v)
	rows, err := store.New(s.DB).ListRequirements(ctx, store.ListRequirementsParams{RequestID: v.ID, Sha: *v.MergedSha})
	if err != nil || len(rows) != 1 || !slices.Equal(rows[0].Items, []string{shot("a")}) {
		t.Fatalf("%v %+v", err, rows)
	}
	keeps("read once more")
}

// An approval that arrives when main moved is judged on the list as it is now.
// One that holds more than the caller could read is refused, so nothing is
// approved that was not shown.
func TestAnApprovalOfAListReadAgainMeanwhile(t *testing.T) {
	_, s, gh, v := onItsBase(t, changing(shot("a"), shot("b")))
	approve := func() (requests.View, error) {
		return s.DecideKind(ctx, repo, v.ID, requests.DecisionApproved, "REQUEST", *v.MergedSha, nil, alice)
	}
	mainMoves(gh, changing(shot("a"), shot("c")))
	_, err := approve()
	refusal(t, err, http.StatusConflict, "hold more than before")
	if all, _ := s.Approvals(ctx, repo, v.ID); len(all) != 0 {
		t.Fatalf("%+v", all)
	}
	// Less than was shown is no reason to refuse.
	mainMoves(gh, changing(shot("a")))
	if v, err = approve(); err != nil || v.State != requests.Ready {
		t.Fatalf("%v %s", err, v.State)
	}
	// It counts for the list it was judged on, not for the longer one shown.
	mainMoves(gh, changing(shot("a"), shot("c")))
	waitsFor(t, evaluate(t, s, v))
}

// A reading that another replica replaces while an approval waits for the
// repository's lock is the one the approval is judged on.
func TestAnApprovalRacesANewReading(t *testing.T) {
	_, s, _, v := onItsBase(t, changing(shot("a")))
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := store.New(tx)
	if _, err := q.LockRepository(ctx, repo); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := s.Decide(ctx, repo, v.ID, requests.DecisionApproved, *v.MergedSha, nil, alice)
		done <- err
	}()
	for waiting := 0; waiting == 0; time.Sleep(5 * time.Millisecond) {
		if err := s.DB.QueryRow(ctx, `select count(*) from pg_stat_activity where datname = current_database() and wait_event_type = 'Lock'`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-done:
			t.Fatalf("decided without the lock: %v", err)
		default:
		}
	}
	if _, err := tx.Exec(ctx, `update release_approval_requirement set items = items || $1::text[]`, []string{shot("b")}); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `update release_approval_reading set base = 'another'`); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	refusal(t, <-done, http.StatusConflict, "hold more than before")
	if all, _ := s.Approvals(ctx, repo, v.ID); len(all) != 0 {
		t.Fatalf("%+v", all)
	}
}
