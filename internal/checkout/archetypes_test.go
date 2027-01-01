package checkout_test

import (
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/archetypes"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/system"
)

// archetypeOutcome is what a fold of an archetype reaches when every step
// that runs passes, with the service as it is deployed: no BuildKit
// builder (qits-3379).
type archetypeOutcome struct {
	verdict, reason, step string
}

var archetypeOutcomes = map[string]archetypeOutcome{
	"maven-library": {requests.VerdictGreen, "", ""},
	"go-library":    {requests.VerdictGreen, "", ""},
	"npm-library":   {requests.VerdictGreen, "", ""},
	"spa-frontend":  {requests.VerdictGreen, "", ""},
	"app":           {requests.VerdictGreen, "", ""},
	"go-service":    {requests.VerdictGreen, "", ""},
	"java-service":  {requests.VerdictGreen, "", ""},
	"daemon":        {requests.VerdictGreen, "", ""},
	"cli":           {requests.VerdictGreen, "", ""},
	"oci":           {requests.VerdictGreen, "", ""},
	// qits-4185: its QA build needs no builder.
	"android-library": {requests.VerdictGreen, "", ""},
	// qits-6157: its QA build needs no builder.
	"kotlin-android-library": {requests.VerdictGreen, "", ""},
	// qits-4186: its QA build needs no builder either.
	"android-app": {requests.VerdictGreen, "", ""},
}

// archetypeFold is a fixture whose repository declares only its
// archetype, folded once, with the service as deployed.
func archetypeFold(t *testing.T, name string) (*fixture, string, string) {
	t.Helper()
	return archetypeFoldWith(newFixture(t), name)
}

func archetypeFoldWith(f *fixture, name string) (*fixture, string, string) {
	f.t.Helper()
	f.repo.Commit("main", ".config/qits/release.yml", "archetype: "+name+"\nartifacts: []\n")
	f.repo.Commit("main", ".config/qits/release-steps.yml", "memory: {}\n")
	r, sha := f.folded()
	return f, r.ID, sha
}

// drive runs the fold's steps to the end: each one that holds a lease
// exits 0, but failing exits 1; the report step prints its summary, and the
// fetch of the deployed pacts that there is none. It
// answers the steps that held a lease, in order.
func (f *fixture) drive(id, failing string) []string {
	f.t.Helper()
	var ran []string
	seen := map[string]bool{}
	for range 200 {
		f.pass()
		moved := false
		w := f.worktree(id, apigen.ReleaseWorktreeKindFold.String())
		for _, s := range f.steps(id) {
			if s.WorktreeID != w.ID || s.Generation != w.Generation || s.LeaseID == nil || seen[*s.LeaseID] {
				continue
			}
			if s.State.String() != apigen.ReleaseStepStateLeased.String() && s.State.String() != apigen.ReleaseStepStateStarting.String() && s.State.String() != apigen.ReleaseStepStateRunning.String() {
				continue
			}
			seen[*s.LeaseID], moved = true, true
			name := s.Phase + "/" + s.Step
			ran = append(ran, name)
			c := 0
			if name == failing {
				c = 1
			}
			if s.Step == dsl.ReportsStep {
				f.sys.mu.Lock()
				f.sys.logs[*s.LeaseID] = f.sys.bind(*s.LeaseID, reportLog)
				f.sys.mu.Unlock()
			}
			if s.Step == dsl.DeployedPactsStep {
				f.sys.mu.Lock()
				f.sys.logs[*s.LeaseID] = f.sys.bind(*s.LeaseID, noPacts)
				f.sys.mu.Unlock()
			}
			f.sys.set(*s.LeaseID, system.Exited, code(c), false)
		}
		if !moved && f.settled(id) {
			return ran
		}
	}
	f.t.Fatalf("the fold of %s never settled:%s", id, f.describe())
	return nil
}

// settled says no step of the fold waits for a lease or a pass.
func (f *fixture) settled(id string) bool {
	w := f.worktree(id, apigen.ReleaseWorktreeKindFold.String())
	for _, s := range f.steps(id) {
		if s.WorktreeID == w.ID && s.Generation == w.Generation {
			switch s.State.String() {
			case apigen.ReleaseStepStateQueued.String(), apigen.ReleaseStepStateStarting.String(), apigen.ReleaseStepStateLeased.String(), apigen.ReleaseStepStateRunning.String(), apigen.ReleaseStepStateEnding.String():
				return false
			}
		}
	}
	return true
}

// Every archetype's fold, end to end with fake step results: every step
// that runs passing reaches the outcome above (GREEN, or BLOCKED naming
// the first step nothing here runs, and why); any one of them failing is
// RED naming that step.
func TestEveryArchetypeEndToEnd(t *testing.T) {
	parallel(t)
	if got, want := len(archetypes.Names()), len(archetypeOutcomes); got != want {
		t.Fatalf("%d archetypes, %d outcomes", got, want)
	}
	for _, name := range archetypes.Names() {
		t.Run(name, func(t *testing.T) {
			parallel(t)
			want, ok := archetypeOutcomes[name]
			if !ok {
				t.Fatalf("no outcome for %s", name)
			}
			var ran []string
			t.Run("passing", func(t *testing.T) {
				f, id, sha := archetypeFoldWith(serialFixtureOf(t, "qits-x"), name)
				ran = f.drive(id, "")
				v := f.verdictOf(id, sha)
				if v.State != want.verdict || text(v.Reason) != want.reason || !strings.HasPrefix(text(v.Detail), want.step) {
					t.Fatalf("%s: %s %s %s\n%s", name, v.State, text(v.Reason), text(v.Detail), f.describe())
				}
				if want.reason == checkout.FailBuildkit && !strings.Contains(text(v.Detail), "qits-3379") {
					t.Fatalf("the BUILDKIT detail does not say what is missing: %s", text(v.Detail))
				}
			})
			for _, step := range ran {
				t.Run("failing "+step, func(t *testing.T) {
					f, id, sha := archetypeFold(t, name)
					f.drive(id, step)
					v := f.verdictOf(id, sha)
					if v.State != requests.VerdictRed || !strings.HasPrefix(text(v.Detail), step+" failed: ") {
						t.Fatalf("%s %s %s", v.State, text(v.Reason), text(v.Detail))
					}
				})
			}
		})
	}
	t.Run("cli with tapes/prepare.sh stays blocked on build/check tapes", func(t *testing.T) {
		f := newFixture(t)
		f.repo.Commit("main", ".config/qits/release.yml", "archetype: cli\nartifacts: []\n")
		f.repo.Commit("main", ".config/qits/release-steps.yml", "memory: {}\n")
		f.repo.Commit("main", "tapes/prepare.sh", "#!/bin/sh\n")
		r, sha := f.folded()
		f.drive(r.ID, "")
		v := f.verdictOf(r.ID, sha)
		if v.State != requests.VerdictBlocked || text(v.Reason) != checkout.FailBuildkit || !strings.HasPrefix(text(v.Detail), "build/check tapes") {
			t.Fatalf("cli with tapes: %s %s %s\n%s", v.State, text(v.Reason), text(v.Detail), f.describe())
		}
	})
}
