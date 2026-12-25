package checkout

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/maintenance"
	"qits.wohlben.eu/qits-release-service/internal/origins"
	"qits.wohlben.eu/qits-release-service/internal/projects"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// fakeArtifacts answers the artifacts, or fails, and counts its reads.
type fakeArtifacts struct {
	artifacts []maintenance.Artifact
	err       error
	reads     int
}

func (f *fakeArtifacts) Artifacts(context.Context) ([]maintenance.Artifact, error) {
	f.reads++
	return f.artifacts, f.err
}

type fakeProjects struct {
	projects []projects.Project
	err      error
}

func (f fakeProjects) Projects(context.Context) ([]projects.Project, error) { return f.projects, f.err }

// rowsGithost answers each project's repository rows.
type rowsGithost struct {
	Githost
	rows map[string][]githost.Repository
	err  error
}

func (g rowsGithost) ProjectRepositories(_ context.Context, project string) ([]githost.Repository, error) {
	return g.rows[project], g.err
}

func row(name string, former ...string) githost.Repository {
	return githost.Repository{Name: &name, Names: append([]string{name}, former...)}
}

// The estate of 2026-12-25 in small: nodes-control-goservice of the project
// nodes releases a go module and an npm package; qits-ci-service is a
// deleted repository nobody's row knows; nodes-old-frontend is known only
// by a former name of a nodes row.
func foreignService() (*Service, *fakeArtifacts) {
	art := &fakeArtifacts{artifacts: []maintenance.Artifact{
		{Ecosystem: "go", Name: "qits.example.org/nodes-control-golden-masters", Repository: "nodes-control-goservice"},
		{Ecosystem: "npm", Name: "@qits/nodes-control-golden-masters", Repository: "nodes-control-goservice"},
		{Ecosystem: "docker", Name: "qits/nodes-control", Repository: "nodes-control-goservice"},
		{Ecosystem: "npm", Name: "@qits/nodes-ui", Repository: "nodes-old-frontend"},
		{Ecosystem: "go", Name: "qits.example.org/qits-integrations-golib", Repository: "qits-integrations-golib"},
		{Ecosystem: "maven", Name: "eu.wohlben.qits:qits-ci", Repository: "qits-ci-service"},
		{Ecosystem: "npm", Name: "@qits/ci-ui", Repository: "qits-ci-frontend"},
		// A name both a qits row and a nodes row know is not refused.
		{Ecosystem: "go", Name: "qits.example.org/shared-golib", Repository: "shared-golib"},
	}}
	s := &Service{
		Artifacts: art,
		Projects: fakeProjects{projects: []projects.Project{
			{ID: "00000000-0000-4000-8000-000000000001", Slug: "qits"},
			{ID: "00000000-0000-4000-8000-000000000002", Slug: "nodes"},
		}},
		Githost: rowsGithost{rows: map[string][]githost.Repository{
			"qits":  {row("qits-integrations-golib"), row("shared-golib")},
			"nodes": {row("nodes-control-goservice"), row("nodes-frontend", "nodes-old-frontend"), row("nodes-shared", "shared-golib")},
		}},
	}
	return s, art
}

func lockfileStep() dsl.PlanStep {
	return dsl.PlanStep{Phase: dsl.Checkout, Name: "check lockfile origins", Builtin: dsl.BuiltinLockfileOrigins, Owner: dsl.OwnerPlatform}
}

func requestOf(slug string) store.ReleaseRequest {
	return store.ReleaseRequest{QualifiedID: "x-rr-1", ProjectID: "00000000-0000-4000-8000-000000000001", ProjectSlug: &slug}
}

// A qits request's lockfile-origin step is told the go and npm artifacts
// of other projects, sorted: a repository matched by a former name counts,
// an artifact of a repository no row knows does not.
func TestForeignEnvTellsAQitsRequest(t *testing.T) {
	s, _ := foreignService()
	env, err := s.foreignEnv(context.Background(), requestOf("qits"), store.ReleaseStepRun{}, lockfileStep())
	if err != nil {
		t.Fatal(err)
	}
	want := `[{"ecosystem":"go","name":"qits.example.org/nodes-control-golden-masters","repository":"nodes-control-goservice","project":"nodes"},` +
		`{"ecosystem":"npm","name":"@qits/nodes-control-golden-masters","repository":"nodes-control-goservice","project":"nodes"},` +
		`{"ecosystem":"npm","name":"@qits/nodes-ui","repository":"nodes-old-frontend","project":"nodes"}]`
	if len(env) != 1 || env[dsl.ForeignPackagesEnv] != want {
		t.Errorf("env = %v\nwant %s", env, want)
	}
	if _, err := origins.ParsePackages(env[dsl.ForeignPackagesEnv]); err != nil {
		t.Errorf("the step cannot read it: %v", err)
	}
}

// Only the lockfile-origin step of a qits request is told: another step,
// or a request of the project nodes, gets nothing.
func TestForeignEnvOnlyThere(t *testing.T) {
	s, art := foreignService()
	ctx := context.Background()
	other := lockfileStep()
	other.Builtin = dsl.BuiltinConsistency
	if env, err := s.foreignEnv(ctx, requestOf("qits"), store.ReleaseStepRun{}, other); env != nil || err != nil {
		t.Errorf("another step: %v %v", env, err)
	}
	if env, err := s.foreignEnv(ctx, requestOf("nodes"), store.ReleaseStepRun{}, lockfileStep()); env != nil || err != nil {
		t.Errorf("a nodes request: %v %v", env, err)
	}
	if art.reads != 0 {
		t.Errorf("read the artifacts %d times for nothing", art.reads)
	}
	// A request that names no slug is matched by the id of qits.
	bare := store.ReleaseRequest{ProjectID: "00000000-0000-4000-8000-000000000002"}
	if env, err := s.foreignEnv(ctx, bare, store.ReleaseStepRun{}, lockfileStep()); env != nil || err != nil {
		t.Errorf("a nodes request by its id: %v %v", env, err)
	}
	bare.ProjectID = "00000000-0000-4000-8000-000000000001"
	if env, err := s.foreignEnv(ctx, bare, store.ReleaseStepRun{}, lockfileStep()); err != nil || env[dsl.ForeignPackagesEnv] == "" {
		t.Errorf("a qits request by its id: %v %v", env, err)
	}
}

// When qits-maintenance answers 500, or another read fails, the step is
// told why and nothing fails or waits.
func TestForeignEnvUnknown(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/maintenance/api/artifacts" {
			t.Errorf("asked %s", r.URL.Path)
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	s, _ := foreignService()
	s.Artifacts = &maintenance.Client{BaseURL: srv.URL, HTTP: srv.Client()}
	env, err := s.foreignEnv(context.Background(), requestOf("qits"), store.ReleaseStepRun{}, lockfileStep())
	if err != nil || len(env) != 1 || !strings.Contains(env[dsl.ForeignPackagesUnknownEnv], "answered 500") {
		t.Errorf("maintenance 500: %v %v", env, err)
	}
	for name, broken := range map[string]func(*Service){
		"no client":       func(s *Service) { s.Artifacts = nil },
		"projects fail":   func(s *Service) { s.Projects = fakeProjects{err: errors.New("projects: 503")} },
		"githost fails":   func(s *Service) { s.Githost = rowsGithost{err: errors.New("githost: 502")} },
		"no project qits": func(s *Service) { s.Projects = fakeProjects{projects: []projects.Project{{Slug: "nodes"}}} },
	} {
		s, _ := foreignService()
		broken(s)
		env, err := s.foreignEnv(context.Background(), requestOf("qits"), store.ReleaseStepRun{}, lockfileStep())
		if err != nil || len(env) != 1 || env[dsl.ForeignPackagesUnknownEnv] == "" {
			t.Errorf("%s: %v %v", name, env, err)
		}
	}
}

// A set that was read is used for 5 minutes; a failure is not kept.
func TestForeignEnvCaches(t *testing.T) {
	s, art := foreignService()
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	s.Now = func() time.Time { return now }
	ask := func() map[string]string {
		env, err := s.foreignEnv(context.Background(), requestOf("qits"), store.ReleaseStepRun{}, lockfileStep())
		if err != nil {
			t.Fatal(err)
		}
		return env
	}
	ask()
	now = now.Add(4 * time.Minute)
	ask()
	if art.reads != 1 {
		t.Errorf("reads within 5 minutes: %d", art.reads)
	}
	now = now.Add(2 * time.Minute)
	art.err = errors.New("down")
	if env := ask(); env[dsl.ForeignPackagesUnknownEnv] == "" {
		t.Errorf("expired, then down: %v", env)
	}
	art.err = nil
	if env := ask(); env[dsl.ForeignPackagesEnv] == "" || art.reads != 3 {
		t.Errorf("up again: %v after %d reads", env, art.reads)
	}
}
