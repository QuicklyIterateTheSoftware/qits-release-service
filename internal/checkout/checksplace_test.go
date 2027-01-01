package checkout_test

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/release"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/target"
	"qits.wohlben.eu/qits-release-service/internal/target/targettest"
)

// checkedSteps are a repository's steps around the build's checks: a
// dependency step of its own, and a build step.
const checkedSteps = `dependencies:
  - name: fetch
    key: [deps.txt]
    script: 'true'
build:
  - name: build
    memory: 100
    script: 'true'
`

// mirrored makes the fixture's repository the mirror of qits-other, whose
// newest release does not make its operation getRun: its parity check runs
// for real and reports that one entry.
func mirrored(f *fixture) {
	f.t.Helper()
	contracts := func(mirror string) string {
		return "artifacts: []\ncontracts:\n  pacts:\n    qits-ci-service: { packages: [maven] }\n  mirror: { repository: " + mirror + ", framework: pact-go }\n"
	}
	other := f.sibling("repo-other", "qits-other")
	other.Commit("main", ".config/qits/release.yml", contracts("qits-x"))
	other.Commit("main", "pacts/qits-other_qits-ci-service.json", `{"provider":{"name":"qits-ci-service"},"interactions":[]}`)
	other.Tag("2026.101.1")
	f.repo.Commit("main", ".config/qits/release-steps.yml", checkedSteps)
	f.repo.Commit("main", ".config/qits/release.yml", contracts("qits-other"))
	f.repo.Commit("main", "pacts/qits-x_qits-ci-service.json", `{"provider":{"name":"qits-ci-service"},"interactions":[`+
		`{"comments":{"references":{"qits-call":{"operationId":"getRun"}}}}]}`)
}

// heldChecks makes the pact parity check wait, wherever it runs, until
// release is called; call it before usePipeline.
func (f *fixture) heldChecks() (release func()) {
	f.t.Helper()
	open := filepath.Join(f.t.TempDir(), "open")
	f.sys.shim = f.t.TempDir()
	shim := "#!/bin/sh\nif [ \"$1\" = check-pact-parity ]; then\n  while [ ! -f '" + open + "' ]; do sleep 0.05; done\nfi\n" +
		"exec " + filepath.Join(binDir(f.t), "qits-release-service") + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(f.sys.shim, "qits-release-service"), []byte(shim), 0o755); err != nil {
		f.t.Fatal(err)
	}
	return func() {
		if err := os.WriteFile(open, nil, 0o600); err != nil {
			f.t.Fatal(err)
		}
	}
}

// foldPlaces are the places of the jobs of the fold worktree's move, in order,
// each with its steps.
func (f *fixture) foldPlaces(id string) (places []string, steps [][]string) {
	f.t.Helper()
	for _, j := range f.pipelines(id)[0].Jobs {
		if j.Kind.String() != apigen.ReleaseWorktreeKindFold.String() {
			continue
		}
		var names []string
		for _, s := range j.Steps {
			names = append(names, s.Step)
		}
		places, steps = append(places, j.Place.String()), append(steps, names)
	}
	return places, steps
}

// runsOf are the commands of a step of the fold.
func (f *fixture) runsOf(id, name string) []targettest.Ran {
	f.t.Helper()
	ref := fmt.Sprintf("step-%d-", f.step(id, apigen.ReleaseWorktreeKindFold.String(), name).ID)
	var out []targettest.Ran
	for _, r := range f.tgt.Ran() {
		if strings.HasPrefix(r.ExecID, ref) {
			out = append(out, r)
		}
	}
	return out
}

// qits-4252: the two checks the build phase starts with run in the
// preparer, with no token, between two jobs in the request's one container,
// which stays; `submit reports` runs there. The parity report is stored as
// it is from a check that ran in the container.
func TestTheBuildsChecksRunInThePreparerAndItsReportsInTheContainer(t *testing.T) {
	parallel(t)
	report := map[string]string{}
	for _, place := range []string{apigen.ReleaseStepPlacePreparer.String(), apigen.ReleaseStepPlaceContainer.String()} {
		t.Run(place, func(t *testing.T) {
			f := serialFixtureOf(t, "qits-x")
			tgt := f.usePipeline(2)
			mirrored(f)
			r, sha := f.folded()
			if place == apigen.ReleaseStepPlaceContainer.String() {
				// As the binary before the rule planned them.
				f.until("the fold is planned", func() bool { return len(f.pipelines(r.ID)) > 0 })
				f.sqlExec("update release_job set place = $1 where name = 'build in the preparer'", place)
			}
			f.until("the request is ready", f.all(r.ID, checkout.Ready))

			for _, name := range buildChecks {
				if got := f.ranIn(r.ID, name); got != place {
					t.Errorf("%s ran in the %s, want the %s", name, got, place)
				}
				for _, ran := range f.runsOf(r.ID, name) {
					if ran.SecretFiles || ran.Env["QITS_TOKEN"] != "" || ran.Env["QITS_TOKEN_SUBJECT"] != "" {
						t.Errorf("%s was handed a credential", name)
					}
				}
				if s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), name); s.MemoryMb == nil || *s.MemoryMb != 0 {
					t.Errorf("%s asks %v MB", name, s.MemoryMb)
				}
			}
			for _, name := range []string{"fetch", "build", dsl.ReportsStep} {
				if got := f.ranIn(r.ID, name); got != apigen.ReleaseStepPlaceContainer.String() {
					t.Errorf("%s ran in the %s", name, got)
				}
			}
			if cs := requestContainers(tgt); len(cs) != 1 || cs[0].State == target.Ended {
				t.Errorf("the request's containers: %+v", cs)
			}
			row, err := f.q.GetReport(f.ctx, store.GetReportParams{RequestID: r.ID, Sha: sha, Kind: checkout.ReportParity})
			if err != nil || !strings.Contains(string(row.Payload), "getRun") || !strings.Contains(string(row.Payload), apigen.ParityStatusUnmatched.String()) {
				t.Fatalf("the report: %s %v", row.Payload, err)
			}
			report[place] = string(row.Payload)

			if place == apigen.ReleaseStepPlaceContainer.String() {
				return
			}
			places, steps := f.foldPlaces(r.ID)
			if !slices.Equal(places, []string{"PREPARER", "CONTAINER", "PREPARER", "CONTAINER"}) {
				t.Fatalf("jobs: %v %v", places, steps)
			}
			if !slices.Equal(steps[1], []string{"fetch"}) || !slices.Equal(steps[2], buildChecks) ||
				!slices.Equal(steps[3], []string{"build", dsl.ReportsStep}) {
				t.Fatalf("jobs: %v", steps)
			}
		})
	}
	if report[apigen.ReleaseStepPlacePreparer.String()] != report[apigen.ReleaseStepPlaceContainer.String()] {
		t.Fatalf("the report differs:\n%s\n%s", report[apigen.ReleaseStepPlacePreparer.String()], report[apigen.ReleaseStepPlaceContainer.String()])
	}
}

// A check in flight while a version with the other rule rolls out keeps the
// place it was planned in and its attempt (qits-4252): the replica of the
// new version, and a restarted one, find it where its job says.
func TestACheckInFlightKeepsItsPlaceThroughADeploy(t *testing.T) {
	parallel(t)
	for _, place := range []string{apigen.ReleaseStepPlaceContainer.String(), apigen.ReleaseStepPlacePreparer.String()} {
		for _, back := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s-back-%v", place, back), func(t *testing.T) {
				f := newFixture(t)
				release := f.heldChecks()
				f.usePipeline(4)
				f.repo.Commit("main", ".config/qits/release-steps.yml", checkedSteps)
				r, _ := f.folded()
				f.until("the fold is planned", func() bool { return len(f.pipelines(r.ID)) > 0 })
				f.sqlExec("update release_job set place = $1 where name = 'build in the preparer'", place)
				f.until("the check runs", f.stepIs(r.ID, dsl.PactParityStep, apigen.ReleaseStepStateRunning.String()))
				old := f.s
				f.restart()
				f.pass()
				f.pass()
				release()
				if back {
					f.until("the new replica reads the check to its end", f.stepIs(r.ID, dsl.PactParityStep, apigen.ReleaseStepStateSucceeded.String()))
					f.s = old
				}
				f.until("the request is ready", f.all(r.ID, checkout.Ready))
				for name, want := range map[string]string{dsl.ConsistencyStep: place, dsl.PactParityStep: place,
					"fetch": apigen.ReleaseStepPlaceContainer.String(), "build": apigen.ReleaseStepPlaceContainer.String(), dsl.ReportsStep: apigen.ReleaseStepPlaceContainer.String()} {
					if got := f.ranIn(r.ID, name); got != want {
						t.Errorf("%s ran in the %s, want the %s", name, got, want)
					}
				}
			})
		}
	}
}

// A preparer lost, or replaced, while a check runs in it costs that check an
// attempt and nothing else (qits-4252): what ran before it in the
// request's container is not run again, the container stays, and the build
// runs once.
func TestAPreparerLostUnderACheckRunsOnlyTheCheckAgain(t *testing.T) {
	f := newFixture(t)
	release := f.heldChecks()
	tgt := f.usePipeline(2)
	f.repo.Commit("main", ".config/qits/release-steps.yml", checkedSteps)
	r, _ := f.folded()
	f.until("the check runs", f.stepIs(r.ID, dsl.PactParityStep, apigen.ReleaseStepStateRunning.String()))
	lost := f.runsOf(r.ID, dsl.PactParityStep)[0].ContainerID
	tgt.Lose(lost)
	release()
	f.until("the request is ready", f.all(r.ID, checkout.Ready))
	ran := f.runsOf(r.ID, dsl.PactParityStep)
	if s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), dsl.PactParityStep); s.Attempt != 2 || s.State.String() != apigen.ReleaseStepStateSucceeded.String() || len(ran) != 2 ||
		!ran[1].Preparer || ran[1].ContainerID == lost {
		t.Fatalf("the check: %+v %+v", s, ran)
	}
	for _, name := range []string{dsl.CheckoutStepName, "fetch", dsl.ConsistencyStep, "build", dsl.ReportsStep} {
		if f.ranIn(r.ID, name); len(f.runsOf(r.ID, name)) != 1 {
			t.Errorf("%s ran %d times", name, len(f.runsOf(r.ID, name)))
		}
	}
	if cs := requestContainers(tgt); len(cs) != 1 || cs[0].State == target.Ended {
		t.Errorf("the request's containers: %+v", cs)
	}
}

// A publish step lost with its preparer runs again, and what it published before
// is adopted, never overwritten (internal/publish tests the adoption): the step
// is told the same files, which are not staged anew.
func TestAPublishLostWithItsPreparerRunsAgainWithTheSameFiles(t *testing.T) {
	f := newFixture(t)
	f.s.Releases = tagReads{gitGithost: f.gh}
	f.sys.shim = t.TempDir()
	first := filepath.Join(f.sys.shim, "first")
	seen := filepath.Join(f.sys.shim, "seen")
	shim := "#!/bin/sh\nif [ \"$1\" = publish-artifacts ]; then\n" +
		"  echo \"$QITS_PUBLISH_STAGED\" >> " + seen + "\n" +
		"  if [ ! -f " + first + " ]; then touch " + first + "; sleep 60; fi\n" +
		"  echo \"$QITS_STEP_NONCE \"'qits-release-publish: {\"artifacts\":[{\"id\":\"a1\",\"type\":\"go\",\"name\":\"qits-x\",\"version\":\"" + relGo + "\",\"outcome\":\"present\"}]}'\n" +
		"  exit 0\nfi\nexec " + filepath.Join(binDir(t), "qits-release-service") + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(f.sys.shim, "qits-release-service"), []byte(shim), 0o755); err != nil {
		t.Fatal(err)
	}
	tgt := f.usePipeline(2)
	r := f.open(requests.Pending)
	rel := f.released(r, goFold(f, r), true)
	f.until("the publish runs", func() bool {
		if _, err := f.s.Publish(f.ctx, r, rel, release.Plan{}); err != nil {
			t.Fatal(err)
		}
		_, err := os.Stat(first)
		return err == nil
	})
	ran := func(name string) (runs []targettest.Ran) {
		for _, x := range tgt.Ran() {
			if strings.Contains(x.Script, name) {
				runs = append(runs, x)
			}
		}
		return runs
	}
	tgt.Lose(ran("publish-artifacts")[0].ContainerID)
	if out := f.publishUntil(r, rel); out.State != requests.PhasePassed {
		t.Fatalf("%+v\n%s", out, f.describe())
	}
	if st := f.publishStep(r); st.Attempt != 2 || len(ran("publish-artifacts")) != 2 || len(ran("stage-artifacts")) != 1 {
		t.Fatalf("%+v\n%s", st, f.describe())
	}
	b, _ := os.ReadFile(seen)
	if told := strings.Fields(string(b)); len(told) != 2 || told[0] != told[1] || !strings.Contains(told[0], "a1.zip") {
		t.Fatalf("%q", b)
	}
}

// A check in the preparer that refuses its fold ends it before the build
// (qits-4252): names that do not agree, and a release.yml the repository's
// dependency step put a named pipe or a link out of the request in place
// of, which costs seconds, not the step's time limit.
func TestACheckInThePreparerRefusesItsFoldBeforeTheBuild(t *testing.T) {
	parallel(t)
	secret := filepath.Join(t.TempDir(), "another-request")
	if err := os.WriteFile(secret, []byte("artifacts: []\n# not yours\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct{ release, fetch, says string }{
		"names": {"artifacts:\n  - { type: docker, name: qits/another }\n", "true", "this fold is refused"},
		"pipe":  {"artifacts: [] # a pipe\n", "rm .config/qits/release.yml && mkfifo .config/qits/release.yml", ".config/qits/release.yml"},
		"link":  {"artifacts: [] # a link\n", "ln -sf " + secret + " .config/qits/release.yml", ".config/qits/release.yml"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.usePipeline(2)
			f.repo.Commit("main", ".config/qits/release.yml", c.release)
			f.repo.Commit("main", ".config/qits/deployments.yml", "application: qits-x\n")
			f.repo.Commit("main", ".config/qits/release-steps.yml", strings.Replace(checkedSteps, "script: 'true'", "script: '"+c.fetch+"'", 1))
			r, _ := f.folded()
			begun := time.Now()
			f.until("the fold fails", f.foldIs(r.ID, checkout.Failed))
			if took := time.Since(begun); took > 40*time.Second {
				t.Errorf("it took %s", took)
			}
			s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), dsl.ConsistencyStep)
			if s.State.String() != apigen.ReleaseStepStateFailed.String() || s.Attempt != 1 || !strings.Contains(detail(s.Detail), c.says) || strings.Contains(detail(s.Detail), "not yours") {
				t.Fatalf("%+v: %s", s, detail(s.Detail))
			}
			if ran := f.runsOf(r.ID, dsl.ConsistencyStep); len(ran) != 1 || !ran[0].Preparer {
				t.Errorf("the check ran: %+v", ran)
			}
			if b := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build"); b.State.String() != apigen.ReleaseStepStateSkipped.String() || len(f.runsOf(r.ID, "build")) != 0 {
				t.Errorf("the build: %+v", b)
			}
		})
	}
}
