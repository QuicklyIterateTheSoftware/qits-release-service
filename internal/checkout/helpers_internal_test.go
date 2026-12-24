package checkout

import (
	"context"
	"log/slog"
	"strconv"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/automations"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/publish"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-release-service/internal/tool"
)

func TestHelpers(t *testing.T) {
	if (&Service{}).log() != slog.Default() {
		t.Fatal("no logger is not the default")
	}
	long := strings.Repeat("a", 1200) + " qits_tok_abc"
	if got := clip(long); len(got) != 1000+len("…") || strings.Contains(clip("x qits_tok_abc"), "qits_tok_") {
		t.Fatalf("%q", got)
	}
	if got := lastLines("1\n2\n3\n", 2); got != "2\n3" {
		t.Fatalf("%q", got)
	}
	if short("abc") != "abc" || short(strings.Repeat("f", 40)) != strings.Repeat("f", 12) {
		t.Fatal("short")
	}
}

// lease refuses every value its patterns do not take.
func TestLeaseRefusesHostileValues(t *testing.T) {
	s := &Service{Platform: NewPlatform("example.test")}
	slug, name := "qits", "qits-release-service"
	r := store.ReleaseRequest{ProjectID: "p-1", ProjectSlug: &slug, RepoName: &name}
	v := store.ReleaseVolume{WorkKey: "rel-qrels-rr-1"}
	w := store.ReleaseWorktree{Branch: "main", Path: "/workspace/fold"}
	run := store.ReleaseStepRun{Sha: strings.Repeat("a", 40)}
	step := dsl.PlanStep{Image: dsl.ImagePrefix + "go"}
	l, err := s.lease(r, v, w, run, step, "o", apigen.ReleaseStepPlaceContainer.String())
	if err != nil {
		t.Fatal(err)
	}
	// Only a UUID names the node git mirror's directory of the project (qits-3545).
	if _, ok := l.Env["QITS_CI_PROJECT_ID"]; ok || l.Repository != name {
		t.Fatalf("a project id that is no UUID reached the step: %v %q", l.Env, l.Repository)
	}
	uuid := store.ReleaseRequest{ProjectID: "0b6c1f2e-4d3a-4b5c-8d9e-0f1a2b3c4d5e", ProjectSlug: &slug, RepoName: &name}
	if l, err := s.lease(uuid, v, w, run, step, "o", apigen.ReleaseStepPlaceContainer.String()); err != nil || l.Env["QITS_CI_PROJECT_ID"] != uuid.ProjectID {
		t.Fatalf("%v %v", err, l.Env)
	}
	bad := "$(touch x)"
	for what, change := range map[string]func(*store.ReleaseRequest, *store.ReleaseVolume, *store.ReleaseWorktree, *store.ReleaseStepRun, *dsl.PlanStep){
		"repository": func(r *store.ReleaseRequest, _ *store.ReleaseVolume, _ *store.ReleaseWorktree, _ *store.ReleaseStepRun, _ *dsl.PlanStep) {
			r.RepoName = &bad
		},
		"no repository": func(r *store.ReleaseRequest, _ *store.ReleaseVolume, _ *store.ReleaseWorktree, _ *store.ReleaseStepRun, _ *dsl.PlanStep) {
			r.RepoName, r.ProjectSlug = nil, nil
		},
		"branch": func(_ *store.ReleaseRequest, _ *store.ReleaseVolume, w *store.ReleaseWorktree, _ *store.ReleaseStepRun, _ *dsl.PlanStep) {
			w.Branch = "-x"
		},
		"sha": func(_ *store.ReleaseRequest, _ *store.ReleaseVolume, _ *store.ReleaseWorktree, run *store.ReleaseStepRun, _ *dsl.PlanStep) {
			run.Sha = bad
		},
		"path": func(_ *store.ReleaseRequest, _ *store.ReleaseVolume, w *store.ReleaseWorktree, _ *store.ReleaseStepRun, _ *dsl.PlanStep) {
			w.Path = "/workspace/../etc"
		},
		"work key": func(_ *store.ReleaseRequest, v *store.ReleaseVolume, _ *store.ReleaseWorktree, _ *store.ReleaseStepRun, _ *dsl.PlanStep) {
			v.WorkKey = "build-1"
		},
		"image": func(_ *store.ReleaseRequest, _ *store.ReleaseVolume, _ *store.ReleaseWorktree, _ *store.ReleaseStepRun, step *dsl.PlanStep) {
			step.Image = "docker.io/evil"
		},
	} {
		r2, v2, w2, run2, step2 := r, v, w, run, step
		change(&r2, &v2, &w2, &run2, &step2)
		if _, err := s.lease(r2, v2, w2, run2, step2, "o", apigen.ReleaseStepPlaceContainer.String()); err == nil {
			t.Errorf("%s: a hostile value was taken", what)
		}
	}
}

// QITS_RELEASE_CONFINE_GIT=false reaches the platform's checkout steps, a
// submodule's too, and no other step; without it no step is told anything.
func TestTheConfinementSettingReachesTheCheckoutSteps(t *testing.T) {
	slug, name := "qits", "qits-release-service"
	r := store.ReleaseRequest{ProjectID: "p-1", ProjectSlug: &slug, RepoName: &name}
	v := store.ReleaseVolume{WorkKey: "rel-qrels-rr-1"}
	w := store.ReleaseWorktree{Branch: "main", Path: "/workspace/fold"}
	run := store.ReleaseStepRun{Sha: strings.Repeat("a", 40)}
	for _, c := range []struct {
		off  bool
		step dsl.PlanStep
		want string
	}{
		{true, dsl.PlanStep{Phase: dsl.Checkout, Owner: dsl.OwnerPlatform, Name: dsl.CheckoutStepName}, "false"},
		{true, dsl.SubmoduleStep("webui", "webui", "id", run.Sha), "false"},
		{true, dsl.PlanStep{Phase: dsl.Build, Owner: dsl.OwnerRepository, Name: "x"}, ""},
		{false, dsl.PlanStep{Phase: dsl.Checkout, Owner: dsl.OwnerPlatform, Name: dsl.CheckoutStepName}, ""},
	} {
		c.step.Image = dsl.ImagePrefix + "go"
		s := &Service{Platform: NewPlatform("example.test"), GitUnconfined: c.off}
		l, err := s.lease(r, v, w, run, c.step, "o", apigen.ReleaseStepPlacePreparer.String())
		if err != nil {
			t.Fatal(err)
		}
		if got := l.Env[dsl.ConfineGitEnv]; got != c.want {
			t.Errorf("%v %s: %q, not %q", c.off, c.step.Name, got, c.want)
		}
	}
}

type countingPinner struct{ n int }

func (c *countingPinner) Pin(_ context.Context, ref string) (string, error) {
	c.n++
	return ref + "-" + strconv.Itoa(c.n), nil
}

// Each request keeps its own digests until its volume is gone; then the
// next ask of that request asks the registry again.
func TestPinsAreKeptPerRequestAndForgotten(t *testing.T) {
	p := &countingPinner{}
	s := &Service{Images: p}
	a, b := store.ReleaseRequest{ID: "a"}, store.ReleaseRequest{ID: "b"}
	ctx := context.Background()
	first, _ := s.pin(ctx, a, "img:1")
	again, _ := s.pin(ctx, a, "img:1")
	other, _ := s.pin(ctx, b, "img:1")
	if first != "img:1-1" || again != first || other != "img:1-2" {
		t.Fatalf("%s %s %s", first, again, other)
	}
	s.forgetPins("a")
	if got, _ := s.pin(ctx, a, "img:1"); got != "img:1-3" {
		t.Fatalf("%s", got)
	}
	if got, _ := s.pin(ctx, b, "img:1"); got != "img:1-2" {
		t.Fatalf("%s", got)
	}
	none := &Service{}
	if got, err := none.pin(ctx, a, "img:1"); got != "img:1" || err != nil {
		t.Fatalf("%s %v", got, err)
	}
}

// Where each kind of step runs (qits-3510): checkout steps, the platform's
// dependency steps, an automation's publish (which writes the git
// store) and the publish steps holding a credential (qits-4249) in the
// preparer, and the build's checks of what the fold declares (qits-4252);
// the archetype's and the repository's dependency
// steps, which run repository code, and everything else in the container.
func TestPlaceOf(t *testing.T) {
	for _, c := range []struct {
		step dsl.PlanStep
		want string
	}{
		{dsl.PlanStep{Phase: dsl.Checkout, Name: "checkout", Owner: dsl.OwnerPlatform}, apigen.ReleaseStepPlacePreparer.String()},
		{dsl.PlanStep{Phase: dsl.Automation, Name: "publish openapi", Owner: dsl.OwnerPlatform}, apigen.ReleaseStepPlacePreparer.String()},
		{dsl.PlanStep{Phase: dsl.Automation, Name: "publish openapi", Owner: dsl.OwnerRepository}, apigen.ReleaseStepPlaceContainer.String()},
		{dsl.PlanStep{Phase: dsl.Dependencies, Name: dsl.DeployedPactsStep, Owner: dsl.OwnerPlatform}, apigen.ReleaseStepPlacePreparer.String()},
		{dsl.PlanStep{Phase: dsl.Automation, Name: "run openapi", Owner: dsl.OwnerPlatform}, apigen.ReleaseStepPlaceContainer.String()},
		{dsl.PlanStep{Phase: dsl.Dependencies, Name: "go modules", Owner: dsl.OwnerArchetype}, apigen.ReleaseStepPlaceContainer.String()},
		{dsl.PlanStep{Phase: dsl.Dependencies, Name: "npm packages", Owner: dsl.OwnerArchetype}, apigen.ReleaseStepPlaceContainer.String()},
		{dsl.PlanStep{Phase: dsl.Dependencies, Name: "d", Owner: dsl.OwnerRepository}, apigen.ReleaseStepPlaceContainer.String()},
		{dsl.PlanStep{Phase: dsl.Checkout, Name: "c", Owner: dsl.OwnerRepository}, apigen.ReleaseStepPlacePreparer.String()},
		{dsl.PlanStep{Phase: dsl.Build, Name: "b", Owner: dsl.OwnerArchetype}, apigen.ReleaseStepPlaceContainer.String()},
		{dsl.PlanStep{Phase: dsl.Publish, Name: "p", Owner: dsl.OwnerRepository}, apigen.ReleaseStepPlaceContainer.String()},
		{dsl.PlanStep{Phase: dsl.Publish, Name: "stage artifacts", Owner: dsl.OwnerPlatform}, apigen.ReleaseStepPlaceContainer.String()},
		// qits-4249: the publish steps that hold a credential.
		{dsl.PlanStep{Phase: dsl.Publish, Name: dsl.PublishArtifactsStep, Owner: dsl.OwnerPlatform}, apigen.ReleaseStepPlacePreparer.String()},
		{dsl.PlanStep{Phase: dsl.Publish, Name: dsl.FetchBaselinesStep, Owner: dsl.OwnerPlatform}, apigen.ReleaseStepPlacePreparer.String()},
		{dsl.PlanStep{Phase: dsl.Publish, Name: dsl.SignApkStep, Owner: dsl.OwnerPlatform}, apigen.ReleaseStepPlacePreparer.String()},
		{dsl.PlanStep{Phase: dsl.Publish, Name: dsl.PublishArtifactsStep, Owner: dsl.OwnerRepository}, apigen.ReleaseStepPlaceContainer.String()},
		{dsl.PlanStep{Phase: dsl.Build, Name: dsl.FetchBaselinesStep, Owner: dsl.OwnerPlatform}, apigen.ReleaseStepPlaceContainer.String()},
		// qits-4252: the build's checks, by phase, name and owner alone;
		// the reports stay (qits-4365).
		{dsl.PlanStep{Phase: dsl.Build, Name: "check application consistency", Owner: dsl.OwnerPlatform}, apigen.ReleaseStepPlacePreparer.String()},
		{dsl.PlanStep{Phase: dsl.Build, Name: "check pact parity", Owner: dsl.OwnerPlatform}, apigen.ReleaseStepPlacePreparer.String()},
		{dsl.PlanStep{Phase: dsl.Build, Name: "check application consistency", Owner: dsl.OwnerRepository}, apigen.ReleaseStepPlaceContainer.String()},
		{dsl.PlanStep{Phase: dsl.Build, Name: "check pact parity", Owner: dsl.OwnerArchetype}, apigen.ReleaseStepPlaceContainer.String()},
		{dsl.PlanStep{Phase: dsl.Dependencies, Name: "check pact parity", Owner: dsl.OwnerRepository}, apigen.ReleaseStepPlaceContainer.String()},
		{dsl.PlanStep{Phase: dsl.Automation, Name: "check pact parity", Owner: dsl.OwnerPlatform}, apigen.ReleaseStepPlaceContainer.String()},
		{dsl.PlanStep{Phase: dsl.Build, Name: "check openapi", Owner: dsl.OwnerPlatform}, apigen.ReleaseStepPlaceContainer.String()},
		{dsl.PlanStep{Phase: dsl.Build, Name: "check golden-master coverage", Owner: dsl.OwnerPlatform}, apigen.ReleaseStepPlaceContainer.String()},
		{dsl.PlanStep{Phase: dsl.Build, Name: "submit reports", Owner: dsl.OwnerPlatform}, apigen.ReleaseStepPlaceContainer.String()},
	} {
		if got := placeOf(c.step); got != c.want {
			t.Errorf("%s/%s by %s: %s, want %s", c.step.Phase, c.step.Name, c.step.Owner, got, c.want)
		}
		// A credentialed step is never planned anywhere else (places.of).
		if credentialed(c.step) && c.want != apigen.ReleaseStepPlacePreparer.String() {
			t.Errorf("%s/%s holds a credential and is planned in the %s", c.step.Phase, c.step.Name, c.want)
		}
	}
}

// Where a stored step runs is what its job says, whatever the rule says
// today (qits-4252), but for a step that is handed a platform credential,
// which runs in the preparer, and one of no job, in the container.
func TestAStoredStepRunsWhereItsJobSays(t *testing.T) {
	at := places{1: apigen.ReleaseStepPlacePreparer.String(), 2: apigen.ReleaseStepPlaceContainer.String()}
	in, out := ptr(int64(1)), ptr(int64(2))
	for _, c := range []struct {
		phase dsl.Phase
		name  string
		owner dsl.Owner
		job   *int64
		want  string
	}{
		{dsl.Build, dsl.PactParityStep, dsl.OwnerPlatform, in, apigen.ReleaseStepPlacePreparer.String()},
		{dsl.Build, dsl.PactParityStep, dsl.OwnerPlatform, out, apigen.ReleaseStepPlaceContainer.String()},
		{dsl.Checkout, migrationCheck, dsl.OwnerPlatform, out, apigen.ReleaseStepPlaceContainer.String()},
		{dsl.Dependencies, "go modules", dsl.OwnerArchetype, in, apigen.ReleaseStepPlacePreparer.String()},
		{dsl.Build, "b", dsl.OwnerRepository, nil, apigen.ReleaseStepPlaceContainer.String()},
		{dsl.Checkout, migrationCheck, dsl.OwnerPlatform, nil, apigen.ReleaseStepPlaceContainer.String()},
		// With a token or the key.
		{dsl.Checkout, dsl.CheckoutStepName, dsl.OwnerPlatform, out, apigen.ReleaseStepPlacePreparer.String()},
		{dsl.Checkout, dsl.ReleaseMoveStepName, dsl.OwnerPlatform, out, apigen.ReleaseStepPlacePreparer.String()},
		{dsl.Checkout, dsl.CheckoutStepName, dsl.OwnerPlatform, nil, apigen.ReleaseStepPlacePreparer.String()},
		{dsl.Checkout, dsl.SubmoduleStepPrefix + "web", dsl.OwnerPlatform, out, apigen.ReleaseStepPlacePreparer.String()},
		{dsl.Checkout, automations.ReleaseCommitStepName, dsl.OwnerPlatform, out, apigen.ReleaseStepPlacePreparer.String()},
		{dsl.Dependencies, dsl.DeployedPactsStep, dsl.OwnerPlatform, out, apigen.ReleaseStepPlacePreparer.String()},
		{dsl.Automation, "publish openapi", dsl.OwnerPlatform, out, apigen.ReleaseStepPlacePreparer.String()},
		{dsl.Publish, dsl.PublishArtifactsStep, dsl.OwnerPlatform, out, apigen.ReleaseStepPlacePreparer.String()},
		{dsl.Publish, dsl.FetchBaselinesStep, dsl.OwnerPlatform, out, apigen.ReleaseStepPlacePreparer.String()},
		{dsl.Publish, dsl.SignApkStep, dsl.OwnerPlatform, out, apigen.ReleaseStepPlacePreparer.String()},
		// A repository's step of the same name is handed none.
		{dsl.Publish, dsl.SignApkStep, dsl.OwnerRepository, out, apigen.ReleaseStepPlaceContainer.String()},
		{dsl.Publish, dsl.PublishArtifactsStep, dsl.OwnerRepository, out, apigen.ReleaseStepPlaceContainer.String()},
	} {
		run := store.ReleaseStepRun{Phase: string(c.phase), Step: c.name, Owner: string(c.owner), JobID: c.job}
		if got := at.of(run); got != c.want {
			t.Errorf("%s/%s by %s of job %v: %s, want %s", c.phase, c.name, c.owner, text64(c.job), got, c.want)
		}
	}
}

func text64(n *int64) string {
	if n == nil {
		return "none"
	}
	return strconv.FormatInt(*n, 10)
}

// A summary step's stored log keeps its output and its summary; a long
// output gives way to the summary, never the other way (qits-3939).
func TestSummaryTailKeepsTheOutputAndTheSummary(t *testing.T) {
	nonce := strings.Repeat("ab", 16)
	sum := `{"artifacts":[{"id":"a1","type":"go","name":"qits-x","version":"v1","outcome":"present"}]}`
	stored := nonce + ` qits-release-stored: {"type":"go","name":"qits-x","version":"v1","digest":"sha256:` + strings.Repeat("5", 64) + `"}`
	log := "2026-12-14T10:00:00Z qits-release: warning: image SBOM not submitted\n" + stored + "\n" +
		"qits-release-publish: {\"artifacts\":[]}\n" + nonce + " qits-release-publish: " + sum + "\n"
	got := summaryTail(log, "qits-release-publish: ", sum, false)
	if !strings.Contains(got, "image SBOM not submitted") || strings.Count(got, "qits-release-publish: ") != 1 ||
		!strings.HasSuffix(got, "\nqits-release-publish: "+sum) {
		t.Fatalf("%q", got)
	}
	if s, ok := publish.ParseSummary(got); !ok || len(s.Artifacts) != 1 || s.Artifacts[0].Outcome != "present" {
		t.Fatalf("%+v %v", s, ok)
	}
	if st := publish.ParseStored(tool.BoundLines(got, nonce)); len(st) != 1 || st[0].Name != "qits-x" {
		t.Fatalf("%+v", st)
	}
	long := strings.Repeat(strings.Repeat("x", 99)+"\n", 3*maxLogTail/100) + log
	got = summaryTail(long, "qits-release-publish: ", sum, false)
	if len(got) > maxLogTail || !strings.HasSuffix(got, "\nqits-release-publish: "+sum) || !strings.Contains(got, "image SBOM not submitted") {
		t.Fatalf("%d %q", len(got), got[len(got)-200:])
	}
	if s, ok := publish.ParseSummary(got); !ok || len(s.Artifacts) != 1 {
		t.Fatalf("%+v %v", s, ok)
	}
	// The output it cut is marked so (qits-3944).
	if !strings.HasPrefix(got, earlierCut+"\n") || !logCut(got) {
		t.Fatalf("%q", got[:200])
	}
	// A summary larger than the bound is kept whole, after the mark of the
	// output it left out.
	big := `{"artifacts":[` + strings.Repeat(" ", maxLogTail) + `]}`
	if got := summaryTail(long, "qits-release-publish: ", big, false); got != earlierCut+"\nqits-release-publish: "+big {
		t.Fatalf("%d", len(got))
	}
	if got := summaryTail("", "qits-release-staged: ", "{}", false); got != "qits-release-staged: {}" {
		t.Fatalf("%q", got)
	}
}

// No command in a request's container carries an image build's registry
// auth or git token (qits-4259), an own image build neither: the exemption
// qits-4249 left for it is gone. The preparer takes a token; a container
// command with none passes.
func TestCredentialInContainerRefusesARegistryOrGitToken(t *testing.T) {
	for _, c := range []struct {
		l    system.StepLease
		want bool
	}{
		{system.StepLease{Place: apigen.ReleaseStepPlaceContainer.String(), Env: map[string]string{"QITS_RELEASE_STEP": OwnBuildScript, RegistryAuthEnv: "{}"}}, true},
		{system.StepLease{Place: apigen.ReleaseStepPlaceContainer.String(), Env: map[string]string{"QITS_RELEASE_STEP": OwnBuildScript, GitTokenEnv: "t"}}, true},
		{system.StepLease{Place: apigen.ReleaseStepPlaceContainer.String(), Env: map[string]string{"QITS_RELEASE_STEP": OwnBuildScript, "QITS_TOKEN": "t"}}, true},
		{system.StepLease{Place: apigen.ReleaseStepPlaceContainer.String(), Env: map[string]string{"QITS_RELEASE_STEP": "echo", RegistryAuthEnv: "{}"}}, true},
		{system.StepLease{Place: apigen.ReleaseStepPlaceContainer.String(), Env: map[string]string{"QITS_RELEASE_STEP": "echo", GitTokenEnv: ""}}, true},
		{system.StepLease{Place: apigen.ReleaseStepPlaceContainer.String(), Env: map[string]string{"QITS_RELEASE_STEP": OwnBuildScript, ownWorktree: "fold"}}, false},
		{system.StepLease{Place: apigen.ReleaseStepPlacePreparer.String(), Env: map[string]string{"QITS_TOKEN": "t", "QITS_TOKEN_SUBJECT": "s"}, SecretFiles: true}, false},
		{system.StepLease{Place: apigen.ReleaseStepPlaceContainer.String(), Env: map[string]string{"QITS_RELEASE_STEP": "echo", "QITS_WORKTREE": "/workspace/fold"}}, false},
	} {
		err := credentialInContainer(c.l)
		if (err != nil) != c.want || err != nil && !strings.Contains(err.Error(), "CREDENTIAL_IN_CONTAINER") {
			t.Errorf("%+v: %v, want refused %v", c.l, err, c.want)
		}
	}
}

// The events take a target's name from what a pass last read (qits-4876):
// a pass asks at most once per namesEvery, a failed read keeps the names,
// and an event asks nothing.
func TestTheEventsTargetNames(t *testing.T) {
	asked := 0
	names := map[string]string{"t-1": "workstation"}
	s := &Service{TargetNames: func(context.Context) map[string]string { asked++; return names }}
	id, other := "t-1", "t-2"
	if got := s.knownTarget(&id); got != "" || asked != 0 {
		t.Fatalf("before a pass: %q, asked %d times", got, asked)
	}
	s.refreshTargetNames(t.Context())
	s.refreshTargetNames(t.Context())
	if got := s.knownTarget(&id); got != "workstation" || asked != 1 {
		t.Fatalf("after a pass: %q, asked %d times", got, asked)
	}
	if got := s.knownTarget(&other) + s.knownTarget(nil); got != "" {
		t.Fatalf("an unknown target is %q", got)
	}
	names, s.known.askedAt = nil, s.known.askedAt.Add(-namesEvery)
	s.refreshTargetNames(t.Context())
	if got := s.knownTarget(&id); got != "workstation" || asked != 2 {
		t.Fatalf("after a failed read: %q, asked %d times", got, asked)
	}
	names, s.known.askedAt = map[string]string{"t-1": "lab"}, s.known.askedAt.Add(-namesEvery)
	s.refreshTargetNames(t.Context())
	if got := s.knownTarget(&id); got != "lab" {
		t.Fatalf("after a rename: %q", got)
	}
}
