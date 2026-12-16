package checkout

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-release-service/internal/target"
	"qits.wohlben.eu/qits-system-golib/leases"
)

func ownLease() system.StepLease {
	return system.StepLease{
		OwnerRef: "img-0123456789abcdef", WorkKey: "rel-qx-rr-1", MemoryMB: 4000, TimeoutSeconds: 1800,
		Env: map[string]string{RegistryAuthEnv: `{"auths":{"registry.qits.example.org":{"auth":"dG9rZW46c2VjcmV0"}}}`},
		ImageBuild: &leases.ImageBuild{Worktree: "fold", Context: ".", DockerfileDir: "docker", Dockerfile: "Dockerfile",
			Image: "registry.qits.example.org/qits/x:1.2.3", Push: true, Tags: []string{"registry.qits.example.org/qits/x:latest"},
			CacheFrom: "registry.qits.example.org/qits/x:1.2.2", CacheInline: true,
			BuildArgs: map[string]string{"QITS_DOMAIN": "example.org", "A": "x y"}},
	}
}

// qits-3959: an IMAGE_BUILD lease becomes the same build as a command: its
// id carries its memory, every value is its own variable, and the token is
// in the registry auth alone.
func TestAnImageBuildLeaseBecomesACommandOfTheSameBuild(t *testing.T) {
	e, err := ownBuildLease(ownLease(), "registry.qits.example.org")
	if err != nil {
		t.Fatal(err)
	}
	if e.OwnerRef != "imgr-0123456789abcdef-4000" || e.ImageBuild != nil || e.Place != PlaceContainer || e.MemoryMB != 4000 {
		t.Fatalf("%+v", e)
	}
	if owner, mb, ok := imageRunOf(e.OwnerRef); !ok || owner != "img-0123456789abcdef" || mb != 4000 {
		t.Fatalf("%s %d %v", owner, mb, ok)
	}
	want := map[string]string{
		ownWorktree: "fold", ownDockerDir: "docker", ownDockerfile: "Dockerfile", ownCacheInline: "1",
		ownNames:     "registry.qits.example.org/qits/x:1.2.3,registry.qits.example.org/qits/x:latest",
		ownCacheFrom: "registry.qits.example.org/qits/x:1.2.2", ownArgCount: "2",
		ownArgPrefix + "0": "A=x y", ownArgPrefix + "1": "QITS_DOMAIN=example.org", ownTimeout: "1800",
		"QITS_RELEASE_STEP": OwnBuildScript,
	}
	for k, v := range want {
		if e.Env[k] != v {
			t.Fatalf("%s = %q, want %q", k, e.Env[k], v)
		}
	}
	for k, v := range e.Env {
		if strings.Contains(v, "dG9rZW46c2VjcmV0") && k != RegistryAuthEnv {
			t.Fatalf("the token is in %s", k)
		}
	}
	if _, ok := e.Env[ownOutputDir]; ok {
		t.Fatal("a push exports nothing")
	}
}

// qits-3959: the build's credential for the platform registry also reads
// the platform's image mirror, so a FROM mirror.qits.<d>/… the node's cache
// does not serve is not refused for want of a token.
func TestAnOwnBuildsRegistryAuthAlsoReadsTheImageMirror(t *testing.T) {
	for name, l := range map[string]system.StepLease{
		"image": ownLease(),
		"step": func() system.StepLease {
			l := ownLease()
			l.OwnerRef, l.Env = "step-12-1", map[string]string{"QITS_TOKEN": "secret"}
			return l
		}(),
	} {
		e, err := ownBuildLease(l, "registry.qits.example.org")
		if err != nil {
			t.Fatal(err)
		}
		var cfg struct {
			Auths map[string]struct{ Auth string } `json:"auths"`
		}
		if err := json.Unmarshal([]byte(e.Env[RegistryAuthEnv]), &cfg); err != nil {
			t.Fatal(err)
		}
		reg, mirror := cfg.Auths["registry.qits.example.org"], cfg.Auths["mirror.qits.example.org"]
		if reg.Auth != "dG9rZW46c2VjcmV0" || mirror.Auth != reg.Auth || len(cfg.Auths) != 2 {
			t.Fatalf("%s: %s", name, e.Env[RegistryAuthEnv])
		}
	}
	own := `{"auths":{"registry.qits.example.org":{"auth":"YQ=="},"mirror.qits.example.org":{"auth":"Yg=="}}}`
	if got := withMirrorAuth(own, "registry.qits.example.org"); got != own {
		t.Fatalf("the mirror's own entry was replaced: %s", got)
	}
	other := `{"auths":{"elsewhere.example":{"auth":"YQ=="}}}`
	if got := withMirrorAuth(other, "registry.qits.example.org"); got != other {
		t.Fatalf("an auth without the registry changed: %s", got)
	}
}

// A step's build carries its step token as the registry auth, never as
// QITS_TOKEN.
func TestAStepsBuildReadsTheRegistryWithItsStepToken(t *testing.T) {
	l := ownLease()
	l.OwnerRef, l.Env = "step-12-1", map[string]string{"QITS_TOKEN": "step-secret"}
	l.ImageBuild.Push, l.ImageBuild.OutputDir = false, "out"
	e, err := ownBuildLease(l, "registry.qits.example.org")
	if err != nil {
		t.Fatal(err)
	}
	if e.OwnerRef != "step-12-1" || e.Env[ownOutputDir] != "out" || e.Env[ownNames] != "" {
		t.Fatalf("%+v", e.Env)
	}
	if _, ok := e.Env["QITS_TOKEN"]; ok {
		t.Fatal("QITS_TOKEN reached the build")
	}
	if !strings.Contains(e.Env[RegistryAuthEnv], "dG9rZW46c3RlcC1zZWNyZXQ=") {
		t.Fatalf("%s", e.Env[RegistryAuthEnv])
	}
}

// A build from git keeps its address, commit and token, and names no
// worktree.
func TestABuildFromGitFetchesItsCommit(t *testing.T) {
	l := ownLease()
	l.ImageBuild.Worktree = ""
	l.Env[GitURLEnv], l.Env[GitShaEnv], l.Env[GitTokenEnv] = "https://githost.example.org/git/qits/x", strings.Repeat("a", 40), "git-secret"
	e, err := ownBuildLease(l, "registry.qits.example.org")
	if err != nil {
		t.Fatal(err)
	}
	if e.Env[GitURLEnv] == "" || e.Env[GitShaEnv] == "" || e.Env[GitTokenEnv] != "git-secret" || e.Env[ownWorktree] != "" {
		t.Fatalf("%+v", e.Env)
	}
}

// A value a command cannot be given safely sends the build to the shared
// builder: each refusal names why.
func TestAnImageBuildTheCommandCannotTakeIsRefused(t *testing.T) {
	cases := map[string]func(*system.StepLease){
		"no request":     func(l *system.StepLease) { l.WorkKey = "" },
		"preparer":       func(l *system.StepLease) { l.Place = PlacePreparer },
		"owner":          func(l *system.StepLease) { l.OwnerRef = "x-1" },
		"context":        func(l *system.StepLease) { l.ImageBuild.Context = "sub" },
		"worktree up":    func(l *system.StepLease) { l.ImageBuild.Worktree = "../other" },
		"worktree abs":   func(l *system.StepLease) { l.ImageBuild.Worktree = "/etc" },
		"dockerfile dir": func(l *system.StepLease) { l.ImageBuild.DockerfileDir = "a/../../b" },
		"dockerfile":     func(l *system.StepLease) { l.ImageBuild.Dockerfile = "x/Dockerfile" },
		"target":         func(l *system.StepLease) { l.ImageBuild.Target = "a;b" },
		"image":          func(l *system.StepLease) { l.ImageBuild.Image = "Registry/X:$(id)" },
		"tag":            func(l *system.StepLease) { l.ImageBuild.Tags = []string{"x y"} },
		"cache":          func(l *system.StepLease) { l.ImageBuild.CacheFrom = "a,push=true" },
		"arg":            func(l *system.StepLease) { l.ImageBuild.BuildArgs["A=B"] = "x" },
		"output":         func(l *system.StepLease) { l.ImageBuild.Push, l.ImageBuild.OutputDir = false, "../out" },
		"auth":           func(l *system.StepLease) { l.Env[RegistryAuthEnv] = "not json" },
		"git url": func(l *system.StepLease) {
			l.Env[GitURLEnv], l.Env[GitShaEnv], l.Env[GitTokenEnv] = "file:///etc", strings.Repeat("a", 40), "t"
		},
		"git sha": func(l *system.StepLease) {
			l.Env[GitURLEnv], l.Env[GitShaEnv], l.Env[GitTokenEnv] = "https://h/git/a/b", "main", "t"
		},
	}
	for name, change := range cases {
		l := ownLease()
		ib := *l.ImageBuild
		ib.BuildArgs = map[string]string{"QITS_DOMAIN": "example.org"}
		l.ImageBuild = &ib
		change(&l)
		if _, err := ownBuildLease(l, "registry.qits.example.org"); err == nil {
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

// An own build's reason is the script's line, wherever in the log it is.
func TestUnavailableWhyReadsTheScriptsLine(t *testing.T) {
	const why = "qits-release: no user namespaces; this image builds on the node's shared builder"
	p := &pipeline{t: logTarget{pages: map[string]target.LogPage{
		"":   {Text: "starting\nqits-release: looking for buildkit\n", Next: "p2"},
		"p2": {Text: "noise\n  " + why + "  \n"},
	}}}
	if got := p.unavailableWhy(context.Background(), "c", "r"); got != why {
		t.Fatalf("why = %q, want %q", got, why)
	}
	p = &pipeline{t: logTarget{pages: map[string]target.LogPage{"": {Text: "starting\nqits-release: looking for buildkit\n"}}}}
	if got := p.unavailableWhy(context.Background(), "c", "r"); got != "" {
		t.Fatalf("why = %q, want none", got)
	}
}
