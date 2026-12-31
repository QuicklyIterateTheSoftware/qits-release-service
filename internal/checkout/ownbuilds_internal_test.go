package checkout

import (
	"context"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-release-service/internal/target"
)

// ownLease is a release image's push build as SystemImageBuilds asks it:
// with the registry auth it carries for the shared builder.
func ownLease() system.StepLease {
	return system.StepLease{
		OwnerRef: "img-0123456789abcdef", WorkKey: "rel-qx-rr-1", MemoryMB: 4000, TimeoutSeconds: 1800,
		Env: map[string]string{RegistryAuthEnv: `{"auths":{"registry.qits.example.org":{"auth":"dG9rZW46c2VjcmV0"}}}`},
		ImageBuild: &system.ImageBuild{Worktree: "fold", Context: ".", DockerfileDir: "docker", Dockerfile: "Dockerfile",
			Image: "registry.qits.example.org/qits/x:1.2.3", Push: true, Tags: []string{"registry.qits.example.org/qits/x:latest"},
			CacheFrom: "registry.qits.example.org/qits/x:1.2.2", CacheInline: true,
			BuildArgs: map[string]string{"QITS_DOMAIN": "example.org", "A": "x y"}},
	}
}

// qits-3959, qits-4259: a release image's IMAGE_BUILD lease becomes the
// same build as a command: its id carries its memory, every value is its
// own variable, and it exports the image to its layout on the volume, for
// the preparer to push, instead of pushing it.
func TestAnImageBuildLeaseBecomesACommandOfTheSameBuild(t *testing.T) {
	e, err := ownBuildLease(ownLease())
	if err != nil {
		t.Fatal(err)
	}
	if e.OwnerRef != "imgr-0123456789abcdef-4000" || e.ImageBuild != nil || e.Place != apigen.ReleaseStepPlaceContainer.String() || e.MemoryMB != 4000 || e.SecretFiles {
		t.Fatalf("%+v", e)
	}
	if owner, mb, ok := imageRunOf(e.OwnerRef); !ok || owner != "img-0123456789abcdef" || mb != 4000 {
		t.Fatalf("%s %d %v", owner, mb, ok)
	}
	want := map[string]string{
		ownWorktree: "fold", ownDockerDir: "docker", ownDockerfile: "Dockerfile", ownCacheInline: "1",
		ownLayout:    ".qits-images/img-0123456789abcdef",
		ownCacheFrom: "registry.qits.example.org/qits/x:1.2.2", ownArgCount: "2",
		ownArgPrefix + "0": "A=x y", ownArgPrefix + "1": "QITS_DOMAIN=example.org", ownTimeout: "1800",
		"QITS_RELEASE_STEP": OwnBuildScript,
	}
	for k, v := range want {
		if e.Env[k] != v {
			t.Fatalf("%s = %q, want %q", k, e.Env[k], v)
		}
	}
	if _, ok := e.Env[ownOutputDir]; ok {
		t.Fatal("a push exports no output directory")
	}
}

// qits-4259 (criterion 1): an own build carries no credential into the
// request's container: not the registry auth or the git token a release
// image's build carries for the shared builder, not a step's token. The
// guard takes each of them.
func TestAnOwnBuildCarriesNoCredential(t *testing.T) {
	check := ownLease()
	check.ImageBuild.Push, check.ImageBuild.Target = false, "check"
	export := ownLease()
	export.ImageBuild.Push, export.ImageBuild.Target, export.ImageBuild.OutputDir = false, "sbom", "out"
	git := ownLease()
	git.ImageBuild.Worktree = ""
	git.Env[GitURLEnv], git.Env[GitShaEnv], git.Env[GitTokenEnv] = "https://githost.example.org/git/qits/x", strings.Repeat("a", 40), "git-secret"
	git.Env[ReleaseWorktreeEnv] = "rel/1.2.3"
	step := ownLease()
	step.OwnerRef, step.Env = "step-12-1", map[string]string{"QITS_TOKEN": "step-secret", "QITS_TOKEN_SUBJECT": "s"}
	step.ImageBuild.Push, step.SecretFiles = false, true
	for name, l := range map[string]system.StepLease{"push": ownLease(), "check": check, "export": export, "git": git, "step": step} {
		e, err := ownBuildLease(l)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for k, v := range e.Env {
			if strings.Contains(v, "dG9rZW46c2VjcmV0") || strings.Contains(v, "secret") {
				t.Fatalf("%s: a credential is in %s", name, k)
			}
		}
		if err := credentialInContainer(e); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
}

// qits-4259: a release image built from the git host (qits-3952) builds
// from its worktree in the request's container, which holds no token to
// fetch the commit with. One that names no worktree takes the shared
// builder.
func TestABuildFromGitBuildsFromItsWorktreeInTheContainer(t *testing.T) {
	l := ownLease()
	l.ImageBuild.Worktree = ""
	l.Env[GitURLEnv], l.Env[GitShaEnv], l.Env[GitTokenEnv] = "https://githost.example.org/git/qits/x", strings.Repeat("a", 40), "git-secret"
	l.Env[ReleaseWorktreeEnv] = "rel/1.2.3"
	e, err := ownBuildLease(l)
	if err != nil {
		t.Fatal(err)
	}
	if e.Env[ownWorktree] != "rel/1.2.3" || e.Env[GitURLEnv] != "" || e.Env[GitShaEnv] != "" || e.Env[GitTokenEnv] != "" {
		t.Fatalf("%+v", e.Env)
	}
	delete(l.Env, ReleaseWorktreeEnv)
	if _, err := ownBuildLease(l); err == nil {
		t.Fatal("a build from git with no worktree was taken")
	}
}

// A value a command cannot be given safely sends the build to the shared
// builder: each refusal names why.
func TestAnImageBuildTheCommandCannotTakeIsRefused(t *testing.T) {
	cases := map[string]func(*system.StepLease){
		"no request":     func(l *system.StepLease) { l.WorkKey = "" },
		"preparer":       func(l *system.StepLease) { l.Place = apigen.ReleaseStepPlacePreparer.String() },
		"owner":          func(l *system.StepLease) { l.OwnerRef = "x-1" },
		"step push":      func(l *system.StepLease) { l.OwnerRef = "step-12-1" },
		"context":        func(l *system.StepLease) { l.ImageBuild.Context = "sub" },
		"worktree up":    func(l *system.StepLease) { l.ImageBuild.Worktree = "../other" },
		"worktree abs":   func(l *system.StepLease) { l.ImageBuild.Worktree = "/etc" },
		"dockerfile dir": func(l *system.StepLease) { l.ImageBuild.DockerfileDir = "a/../../b" },
		"dockerfile":     func(l *system.StepLease) { l.ImageBuild.Dockerfile = "x/Dockerfile" },
		"target":         func(l *system.StepLease) { l.ImageBuild.Target = "a;b" },
		"cache":          func(l *system.StepLease) { l.ImageBuild.CacheFrom = "a,push=true" },
		"arg":            func(l *system.StepLease) { l.ImageBuild.BuildArgs["A=B"] = "x" },
		"output":         func(l *system.StepLease) { l.ImageBuild.Push, l.ImageBuild.OutputDir = false, "../out" },
		"git worktree": func(l *system.StepLease) {
			l.Env[GitURLEnv], l.Env[GitShaEnv], l.Env[ReleaseWorktreeEnv] = "https://h/git/a/b", strings.Repeat("a", 40), "../rel"
		},
	}
	for name, change := range cases {
		l := ownLease()
		ib := *l.ImageBuild
		ib.BuildArgs = map[string]string{"QITS_DOMAIN": "example.org"}
		l.ImageBuild = &ib
		change(&l)
		if _, err := ownBuildLease(l); err == nil {
			t.Errorf("%s: taken", name)
		}
	}
}

// logTarget answers the pages of a command's log, by the cursor asked for.
type logTarget struct {
	target.Target
	pages map[string]target.LogPage
}

func (l logTarget) Log(_ context.Context, _, _, after string) (target.LogPage, error) {
	return l.pages[after], nil
}

// A command's page keeps the target's word where it ends, which its text with
// a masked secret does not tell: the live log goes on there (qits-5606).
func TestALivePageEndsWhereTheTargetSays(t *testing.T) {
	const ref = "imgr-00000000000000aa-6000"
	p := &pipeline{started: map[string]string{ref: "c"}, t: logTarget{pages: map[string]target.LogPage{"": {Text: "***\nend qits_t", End: "50"}}}}
	s := &Service{System: p}
	for ended, want := range map[bool]system.LogPage{
		false: {Text: "***\nend ", Next: "44", End: "50"},
		true:  {Text: "***\nend qits_t", Next: "50", End: "50"},
	} {
		if got, err := s.livePage(context.Background(), ref, "", ended); err != nil || got != want {
			t.Errorf("ended %t: %+v %v, want %+v", ended, got, err, want)
		}
	}
}

// qits-6065: an export-only plan (OutputDir set, e.g. "export daemon") names a
// local export step rather than a pushed Docker image, so imagePlanAsks omits
// CacheFrom, CacheInline, KeepTimestamps, Tags, and GitURL even when a prior
// release version and registry domain exist, and ownBuildLease accepts the
// resulting lease with no "is no plain image reference" error.
func TestExportOnlyPlanOmitsCacheFromAndCacheInline(t *testing.T) {
	repoName := "public-ingress-goservice"
	r := store.ReleaseRequest{ID: "req-1", ProjectID: "proj-1", RepoID: "repo-1", RepoName: &repoName}
	sha := strings.Repeat("a", 40)
	for _, latest := range []bool{false, true} {
		plans := []imagePlan{{
			ib: ImageBuild{
				Version:       "2026.1231.113449",
				Name:          dsl.ExportDaemonStep,
				DockerfileDir: "docker",
				Dockerfile:    "Dockerfile",
				Target:        "binary",
				OutputDir:     "out",
			},
			latest:         latest,
			keepTimestamps: true,
		}}
		asks := imagePlanAsks(r, 1, sha, "rel/2026.1231.113449", "registry.qits.example.org", "2026.1231.82446", "https://githost.example.org/git/public/public-ingress-goservice", plans)
		if len(asks) != 1 {
			t.Fatalf("latest=%v: got %d asks, want 1", latest, len(asks))
		}
		got := asks[0]
		if got.CacheFrom != "" || got.CacheInline || len(got.Tags) != 0 || got.KeepTimestamps || got.OutputDir != "out" || got.GitURL != "" || got.pushes() || !got.exports() {
			t.Fatalf("latest=%v: unexpected export ask %+v", latest, got)
		}
		lease := system.StepLease{
			OwnerRef:       imageBuildOwnerRef(got),
			WorkKey:        "rel-pings-rr-63",
			MemoryMB:       4000,
			TimeoutSeconds: 3600,
			KeepTimestamps: got.KeepTimestamps,
			ImageBuild: &system.ImageBuild{
				Worktree:      got.Worktree,
				Context:       ".",
				DockerfileDir: got.DockerfileDir,
				Dockerfile:    got.Dockerfile,
				Target:        got.Target,
				OutputDir:     got.OutputDir,
				CacheFrom:     got.CacheFrom,
				CacheInline:   got.CacheInline,
				Tags:          got.Tags,
			},
		}
		cmd, err := ownBuildLease(lease)
		if err != nil {
			t.Fatalf("latest=%v: ownBuildLease rejected export lease: %v", latest, err)
		}
		if cmd.Env[ownOutputDir] != "out" || cmd.Env[ownCacheFrom] != "" || cmd.Env[ownCacheInline] != "" {
			t.Fatalf("latest=%v: unexpected ownBuildLease env %+v", latest, cmd.Env)
		}
	}
}
