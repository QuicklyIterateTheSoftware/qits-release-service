package automations

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-release-service/internal/events"
	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/pglock"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/testkit/testdb"
)

var ctx = context.Background()

// fakeGithost answers from maps, per commit.
type fakeGithost struct {
	files   map[string]map[string]string
	changes map[string][]string
	links   map[string]map[string]string
	repos   []githost.Repository
	tags    map[string][]githost.Tag
	log     []string
	err     error
	tagErr  error
	// heads are the branches the publish steps pushed; truncated cuts the
	// listing of a commit's changes, as a githost that cannot page does
	// (its ChangesFrom answers the first page again). page, when set, is
	// the githost's page size: Changes and ChangesFrom answer that many
	// files at a time (qits-4002).
	heads     map[string]githost.Branch
	headErr   error
	truncated bool
	page      int
}

func (g *fakeGithost) Branch(_ context.Context, _, name string) (githost.Branch, error) {
	if g.headErr != nil {
		return githost.Branch{}, g.headErr
	}
	b, ok := g.heads[name]
	if !ok {
		return b, githost.ErrNotFound
	}
	return b, nil
}

func (g *fakeGithost) File(_ context.Context, _, rev, p string) (string, error) {
	if g.err != nil {
		return "", g.err
	}
	c, ok := g.files[rev][p]
	if !ok {
		return "", githost.ErrNotFound
	}
	return c, nil
}

func (g *fakeGithost) Tree(_ context.Context, _, rev string) ([]string, error) {
	if g.err != nil {
		return nil, g.err
	}
	var out []string
	for p := range g.files[rev] {
		out = append(out, p)
	}
	return out, nil
}

func (g *fakeGithost) Changes(_ context.Context, _, commit, base string) (githost.Changes, error) {
	var c githost.Changes
	if base == githost.EmptyTree {
		for p, sha := range g.links[commit] {
			c.Files = append(c.Files, githost.FileChange{Path: p, NewMode: ptr("160000"), NewSha: ptr(sha)})
		}
		return c, nil
	}
	for _, p := range g.changes[commit] {
		if sha, ok := strings.CutPrefix(p, "gitlink:"); ok {
			p, sha, _ = strings.Cut(sha, "=")
			c.Files = append(c.Files, githost.FileChange{Path: p, OldMode: ptr("160000"), NewMode: ptr("160000"), NewSha: ptr(sha)})
			continue
		}
		c.Files = append(c.Files, githost.FileChange{Path: p})
	}
	c.Truncated = g.truncated
	c.Total = len(c.Files)
	if g.page > 0 && len(c.Files) > g.page {
		c.Files, c.Truncated = c.Files[:g.page], true
	}
	return c, nil
}

func (g *fakeGithost) ChangesFrom(ctx context.Context, repoID, commit, base string, offset int) (githost.Changes, error) {
	if g.truncated || g.page == 0 {
		return g.Changes(ctx, repoID, commit, base)
	}
	page, size := g.page, g.page
	g.page = 0
	all, err := g.Changes(ctx, repoID, commit, base)
	g.page = page
	if err != nil {
		return all, err
	}
	end := min(offset+size, len(all.Files))
	all.Files, all.Truncated = all.Files[min(offset, end):end], end < len(all.Files)
	return all, nil
}

func (g *fakeGithost) Log(context.Context, string, string, string) (githost.Log, error) {
	var l githost.Log
	for _, m := range g.log {
		l.Commits = append(l.Commits, githost.Commit{Message: m})
	}
	return l, nil
}

func (g *fakeGithost) ProjectRepositories(context.Context, string) ([]githost.Repository, error) {
	return g.repos, nil
}

func (g *fakeGithost) TagList(_ context.Context, id string) ([]githost.Tag, error) {
	return g.tags[id], g.tagErr
}

// fakeRunner records runs and answers outcomes.
type fakeRunner struct {
	runs     map[string]int64
	outcomes map[string]Outcome
	stopped  []string
	checked  []string
	runErr   error
}

func (f *fakeRunner) RunAutomation(_ context.Context, _, kind, _ string) (int64, error) {
	if f.runErr != nil {
		return 0, f.runErr
	}
	f.runs[kind]++
	return f.runs[kind], nil
}

func (f *fakeRunner) Outcome(_ context.Context, _, kind string, _ int64) (Outcome, error) {
	return f.outcomes[kind], nil
}

func (f *fakeRunner) Stop(_ context.Context, _, kind string) error {
	f.stopped = append(f.stopped, kind)
	return nil
}

func (f *fakeRunner) CheckedOutputs(context.Context, store.ReleaseRequest, string) ([]string, error) {
	return f.checked, nil
}

type folder struct{ owed []string }

func (f *folder) OweFold(_ context.Context, id string) error {
	f.owed = append(f.owed, id)
	return nil
}

type world struct {
	t   *testing.T
	s   *Service
	gh  *fakeGithost
	run *fakeRunner
	f   *folder
	q   *store.Queries
}

func ptr[T any](v T) *T { return &v }

// clock moves a second at each reading: the folds' order is their time.
var clock = time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)

func newWorld(t *testing.T) *world {
	pool := testdb.Database(t)
	w := &world{t: t, gh: &fakeGithost{files: map[string]map[string]string{}, changes: map[string][]string{}, links: map[string]map[string]string{},
		tags: map[string][]githost.Tag{}, heads: map[string]githost.Branch{}},
		run: &fakeRunner{runs: map[string]int64{}, outcomes: map[string]Outcome{}}, f: &folder{}, q: store.New(pool)}
	w.s = &Service{DB: pool, Githost: w.gh, Runner: w.run, Folder: w.f, States: []string{"FOLDED"},
		Now: func() time.Time { clock = clock.Add(time.Second); return clock }}
	if err := w.q.InsertRequest(ctx, store.InsertRequestParams{ID: "r", RepoID: "repo", ProjectID: "p", ProjectSlug: ptr("qits"),
		RepoName: ptr("qits-x"), ShortSlug: "x", Number: 1, QualifiedID: "x-rr-1", FoldBranch: "rel/x-rr-1/fold", MainBranch: "main",
		State: "FOLDED", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	return w
}

// fold moves the request to sha, whose tree is files.
func (w *world) fold(sha string, files map[string]string, changed ...string) {
	w.t.Helper()
	w.gh.files[sha] = files
	w.gh.changes[sha] = changed
	if err := w.q.UpdateRequest(ctx, updateTo(sha)); err != nil {
		w.t.Fatal(err)
	}
	w.pass()
}

func updateTo(sha string) store.UpdateRequestParams {
	return store.UpdateRequestParams{ID: "r", State: "FOLDED", MergedSha: &sha, UpdatedAt: time.Now()}
}

// pushed says the kind's branch stands at commit, one commit on parent that
// changes paths, as the githost answers it.
func (w *world) pushed(kind, commit, parent string, paths ...string) {
	w.gh.heads[Branch("rel/x-rr-1/fold", kind)] = githost.Branch{SHA: commit, Parents: []string{parent}}
	w.gh.changes[commit] = paths
}

func (w *world) pass() {
	w.t.Helper()
	if err := w.s.Pass(ctx); err != nil {
		w.t.Fatal(err)
	}
}

// states are each kind's state at sha.
func (w *world) states(sha string) map[string]string {
	w.t.Helper()
	rows, err := w.q.ListAutomationsAt(ctx, store.ListAutomationsAtParams{RequestID: "r", Sha: sha})
	if err != nil {
		w.t.Fatal(err)
	}
	out := map[string]string{}
	for _, r := range rows {
		out[r.Kind] = r.State
	}
	return out
}

func (w *world) row(sha, kind string) store.ReleaseAutomation {
	w.t.Helper()
	a, err := w.q.GetAutomation(ctx, store.GetAutomationParams{RequestID: "r", Sha: sha, Kind: kind})
	if err != nil {
		w.t.Fatal(err)
	}
	return a
}

const (
	pom      = "<project><dependency><artifactId>quarkus-hibernate-orm</artifactId></dependency></project>"
	release  = "archetype: java-service\ncontracts:\n  entities: docs/entities.json\n  pacts:\n    qits-x-service: {}\n"
	browser  = `{"scripts":{"test:browser":"vitest"}}`
	sha1Fold = "1111111111111111111111111111111111111111"
	sha2Fold = "2222222222222222222222222222222222222222"
)

// Each kind's applicability is read from the fold's files: Java's rules.
func TestEachKindAppliesByTheFoldsFiles(t *testing.T) {
	w := newWorld(t)
	w.fold(sha1Fold, map[string]string{"pom.xml": pom, ".config/qits/release.yml": release, "tapes/prepare.sh": "", "docs/database/a.md": diagramMarker + " -->"})
	got := w.states(sha1Fold)
	want := map[string]string{
		"estate-pins": NotApplicable, "dependency-bump": NotApplicable, "screenshot-baselines": NotApplicable,
		"cli-tapes": Running, "entity-diagram": NotApplicable, "entity-exposure": Running,
		"golden-recordings-maven": Running, "golden-recordings-npm": NotApplicable, "pacts-go": NotApplicable,
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: %s, want %s", k, got[k], v)
		}
	}
	if d := w.row(sha1Fold, "screenshot-baselines").Detail; !strings.Contains(*d, "test:browser") {
		t.Fatal(*d)
	}
	// The runs started on the pass that decided them, once each.
	w.pass()
	if w.run.runs["cli-tapes"] != 1 || w.row(sha1Fold, "cli-tapes").State != Running {
		t.Fatalf("%v %+v", w.run.runs, w.row(sha1Fold, "cli-tapes"))
	}
}

// A Go consumer's pacts are pacts-go's (qits-3737): a root go.mod, no root
// pom.xml or package.json, and pinned golden masters. QA checks the kind,
// yet it is not deferred: its run is what commits a bump's re-recording.
func TestPactsGoAppliesToAGoConsumer(t *testing.T) {
	goRelease := "archetype: go-service\ncontracts:\n  pacts:\n    qits-x-service: {}\n"
	for name, c := range map[string]struct {
		files map[string]string
		want  string
	}{
		"go consumer":    {map[string]string{"go.mod": "module x\n", ".config/qits/release.yml": goRelease}, Running},
		"go daemon":      {map[string]string{"go.mod": "module x\n", ".config/qits/release.yml": strings.Replace(goRelease, "go-service", "daemon", 1)}, Running},
		"no pacts":       {map[string]string{"go.mod": "module x\n", ".config/qits/release.yml": "archetype: go-service\n"}, NotApplicable},
		"no go.mod":      {map[string]string{".config/qits/release.yml": goRelease}, NotApplicable},
		"nested go.mod":  {map[string]string{"tools/go.mod": "module x\n", ".config/qits/release.yml": goRelease}, NotApplicable},
		"with a pom":     {map[string]string{"go.mod": "module x\n", "pom.xml": "<project/>", ".config/qits/release.yml": goRelease}, NotApplicable},
		"with a package": {map[string]string{"go.mod": "module x\n", "package.json": "{}", ".config/qits/release.yml": goRelease}, NotApplicable},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.run.checked = []string{"pacts-go"}
			w.fold(sha1Fold, c.files)
			got := w.states(sha1Fold)
			if got["pacts-go"] != c.want {
				t.Fatalf("pacts-go: %s, want %s (%v)", got["pacts-go"], c.want, got)
			}
			if c.want == Running && (got["golden-recordings-maven"] != NotApplicable || got["golden-recordings-npm"] != NotApplicable) {
				t.Fatalf("%v", got)
			}
			if c.want == NotApplicable {
				if d := w.row(sha1Fold, "pacts-go").Detail; d == nil || !strings.Contains(*d, "go.mod") {
					t.Fatalf("%v", d)
				}
			}
		})
	}
}

// The generated API is a Go repository's with internal/apigen (qits-4859). Any
// other repository gets no run of it.
func TestOpenapigenAppliesToGeneratedCode(t *testing.T) {
	const generated = "internal/apigen/openapi.gen.go"
	for name, c := range map[string]struct {
		files map[string]string
		want  string
	}{
		"generated":             {map[string]string{"go.mod": "module x\n", generated: "", "docs/openapi.yml": ""}, Running},
		"not converted":         {map[string]string{"go.mod": "module x\n", "docs/openapi.yml": "", "internal/api/api.go": ""}, NotApplicable},
		"no document":           {map[string]string{"go.mod": "module x\n", "main.go": ""}, NotApplicable},
		"no go.mod":             {map[string]string{"pom.xml": "<project/>", generated: "", "docs/openapi.yml": ""}, NotApplicable},
		"in a nested module":    {map[string]string{"go.mod": "module x\n", "tools/" + generated: ""}, NotApplicable},
		"a name that starts so": {map[string]string{"go.mod": "module x\n", "internal/apigenerator/x.go": ""}, NotApplicable},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.fold(sha1Fold, c.files)
			if got := w.states(sha1Fold)["openapigen"]; got != c.want {
				t.Fatalf("%s, want %s", got, c.want)
			}
			if c.want == NotApplicable && (w.run.runs["openapigen"] != 0 || !strings.Contains(*w.row(sha1Fold, "openapigen").Detail, "internal/apigen")) {
				t.Fatalf("%d runs: %s", w.run.runs["openapigen"], *w.row(sha1Fold, "openapigen").Detail)
			}
		})
	}
}

// A QA-checked kind the build checks is deferred; the derived kinds wait
// for the source kinds; a generated diagram marks a Go repository's.
func TestDeferredAndWaiting(t *testing.T) {
	w := newWorld(t)
	w.run.checked = []string{"entity-diagram"}
	w.gh.repos = []githost.Repository{{ID: "repo", Archetype: ptr("PROJECT")}}
	w.fold(sha1Fold, map[string]string{".gitmodules": "", "go.mod": "", "docs/database/a.md": diagramMarker + " -->", "package.json": browser,
		"src/testing/browser/renderer.txt": "x"})
	got := w.states(sha1Fold)
	// Nothing to pin: the estate pins are fresh at once, and the kind that
	// waited for them is owed its run, which the next pass starts.
	if got["entity-diagram"] != Deferred || got["estate-pins"] != Fresh || got["screenshot-baselines"] != Requested {
		t.Fatalf("%v", got)
	}
	w.pass()
	if got := w.states(sha1Fold); got["estate-pins"] != Fresh || got["screenshot-baselines"] != Running {
		t.Fatalf("%v", got)
	}
}

// A run's outcome moves its row: a failure (named, the memory kill too),
// nothing changed, a commit (owing a fold), no summary.
func TestOutcomes(t *testing.T) {
	w := newWorld(t)
	w.fold(sha1Fold, map[string]string{"pom.xml": pom, ".config/qits/release.yml": release, "tapes/prepare.sh": "", "go.mod": "", "docs/database/a.md": diagramMarker + " -->"})
	w.pass()
	code := int32(137)
	commit := strings.Repeat("c", 40)
	w.run.outcomes = map[string]Outcome{
		"cli-tapes":               {Done: true, Failure: &Failure{Step: "automation/run cli-tapes", ExitCode: &code, Reason: "MEMORY"}},
		"entity-diagram":          {Done: true, Summary: &Summary{Kind: "entity-diagram", Paths: []string{}}},
		"entity-exposure":         {Done: true, Summary: &Summary{Kind: "entity-exposure", Commit: &commit, Paths: []string{"docs/entities.json"}}},
		"golden-recordings-maven": {Done: true},
	}
	w.pushed("entity-exposure", commit, sha1Fold, "docs/entities.json")
	w.pass()
	got := w.states(sha1Fold)
	if got["cli-tapes"] != Failed || got["entity-diagram"] != Fresh || got["entity-exposure"] != Committed || got["golden-recordings-maven"] != Failed {
		t.Fatalf("%v", got)
	}
	tapes := w.row(sha1Fold, "cli-tapes")
	var f Failure
	if json.Unmarshal(tapes.Failure, &f) != nil || f.Reason != "MEMORY" || !strings.Contains(*tapes.Detail, "killed it for its memory") {
		t.Fatalf("%+v", tapes)
	}
	if d := *w.row(sha1Fold, "entity-diagram").Detail; !strings.HasPrefix(d, "unchanged at fold 111111111111: the entity-diagram regeneration changed nothing") {
		t.Fatal(d)
	}
	if e := w.row(sha1Fold, "entity-exposure"); *e.ResultSha != commit || e.Paths[0] != "docs/entities.json" || len(w.f.owed) != 1 {
		t.Fatalf("%+v %v", e, w.f.owed)
	}
	// The next fold takes in only the automation's output: the kinds that
	// read none of it carry over, the one it changed is decided again.
	w.foldOutput(sha1Fold, "entity-exposure", sha2Fold, map[string]string{"pom.xml": pom, ".config/qits/release.yml": release, "tapes/prepare.sh": "", "go.mod": "", "docs/database/a.md": diagramMarker + " -->"}, "docs/entities.json")
	got = w.states(sha2Fold)
	if got["entity-diagram"] != Fresh || got["entity-exposure"] != Fresh || got["cli-tapes"] != Running {
		t.Fatalf("%v", got)
	}
	if d := *w.row(sha2Fold, "entity-exposure").Detail; !strings.Contains(d, "carried from fold 111111111111, where it was COMMITTED") {
		t.Fatal(d)
	}
}

// A newer fold supersedes the older fold's kinds under way and stops their
// steps.
func TestANewerFoldSupersedes(t *testing.T) {
	w := newWorld(t)
	w.fold(sha1Fold, map[string]string{"tapes/prepare.sh": ""})
	w.pass()
	w.fold(sha2Fold, map[string]string{"tapes/prepare.sh": ""}, "src/main.go")
	if w.row(sha1Fold, "cli-tapes").State != Superseded || len(w.run.stopped) != 1 || w.states(sha2Fold)["cli-tapes"] != Running {
		t.Fatalf("%+v %v", w.row(sha1Fold, "cli-tapes"), w.run.stopped)
	}
}

// foldOutput moves the request to sha as a fold that took in the kind's
// output committed at the fold before it, prev. A row no run committed gets
// the commit's result, as every row a fold takes in has one, and keeps its
// state, so the kind does not carry over.
func (w *world) foldOutput(prev, kind, sha string, files map[string]string, changed ...string) {
	w.t.Helper()
	row := w.row(prev, kind)
	if row.ResultSha == nil {
		if _, err := w.q.UpdateAutomation(ctx, store.UpdateAutomationParams{ID: row.ID, State: row.State, Detail: row.Detail, Generation: row.Generation,
			ResultSha: &sha, Paths: append([]string{}, changed...), Failure: row.Failure, Changes: row.Changes, UpdatedAt: time.Now()}); err != nil {
			w.t.Fatal(err)
		}
	}
	if err := w.q.SetAutomationFolded(ctx, store.SetAutomationFoldedParams{ID: row.ID, FoldedSha: &sha, UpdatedAt: time.Now()}); err != nil {
		w.t.Fatal(err)
	}
	w.fold(sha, files, changed...)
}

// Three automation-only folds in a row: the kinds do not converge.
func TestTheBreaker(t *testing.T) {
	w := newWorld(t)
	files := map[string]string{"tapes/prepare.sh": ""}
	w.fold(sha1Fold, files)
	prev := sha1Fold
	for i, sha := range []string{sha2Fold, strings.Repeat("3", 40), strings.Repeat("4", 40)} {
		w.foldOutput(prev, "cli-tapes", sha, files, "tapes/golden/a.txt")
		prev = sha
		want := Running
		if i == 2 {
			want = Failed
		}
		if got := w.states(sha)["cli-tapes"]; got != want {
			t.Fatalf("fold %d: %s", i+2, got)
		}
	}
	// The message names what changed, not only the kind that is owed a run.
	if d := *w.row(prev, "cli-tapes").Detail; d != "not converging after 3 commits from the same inputs: CLI tapes changed tapes/golden/a.txt (3 times)" {
		t.Fatal(d)
	}
}

// A fold that took in no automation's output moved by its sources, even
// when every file it changed is an output: it is no automation-only fold and
// ends the streak. qsyss-rr-37 (qits-3836): bump, main moved on under a
// release commit that changed only pom versions, bump again, and the
// breaker failed the kinds at the second bump.
func TestASourceMoveEndsTheStreak(t *testing.T) {
	w := newWorld(t)
	files := map[string]string{"tapes/prepare.sh": ""}
	w.fold(sha1Fold, files)
	w.foldOutput(sha1Fold, "cli-tapes", sha2Fold, files, "tapes/golden/a.txt")
	moved := strings.Repeat("3", 40)
	w.fold(moved, files, "tapes/golden/a.txt")
	if f, err := w.q.GetAutomationFold(ctx, store.GetAutomationFoldParams{RequestID: "r", Sha: moved}); err != nil || f.AutomationOnly {
		t.Fatalf("%+v %v", f, err)
	}
	prev := moved
	for i, sha := range []string{strings.Repeat("4", 40), strings.Repeat("5", 40), strings.Repeat("6", 40)} {
		w.foldOutput(prev, "cli-tapes", sha, files, "tapes/golden/a.txt")
		prev = sha
		want := Running
		if i == 2 {
			want = Failed
		}
		if got := w.states(sha)["cli-tapes"]; got != want {
			t.Fatalf("output fold %d after the move: %s", i+1, got)
		}
	}
}

// The estate pins move each gitlink to its sibling's newest release, with
// a bump message the service composes.
func TestEstatePins(t *testing.T) {
	w := newWorld(t)
	w.gh.repos = []githost.Repository{{ID: "repo", Name: ptr("qits"), Archetype: ptr("PROJECT")}, {ID: "s1", Name: ptr("qits-a")}, {ID: "s2", Name: ptr("qits-b")}}
	old, newest := strings.Repeat("a", 40), strings.Repeat("b", 40)
	w.gh.tags = map[string][]githost.Tag{
		"s1": {{Name: "2026.1201.1", CommitSha: old}, {Name: "2026.1207.1", CommitSha: newest}},
		"s2": {{Name: "2026.1201.1", CommitSha: old}},
	}
	w.gh.links[sha1Fold] = map[string]string{"components/a": old, "components/b": old}
	w.gh.log = []string{"fix: x", "feat(qits-9): y"}
	w.fold(sha1Fold, map[string]string{".gitmodules": "[submodule \"qits-a\"]\n\tpath = components/a\n\turl = ../qits-a.git\n" +
		"[submodule \"qits-b\"]\n\tpath = components/b\n\turl = ../qits-b.git\n"})
	w.pass()
	a := w.row(sha1Fold, "estate-pins")
	if a.State != Running {
		t.Fatalf("%+v", a)
	}
	r, _ := w.q.GetRequest(ctx, "r")
	rules, err := w.s.Rules(ctx, r, a)
	if err != nil {
		t.Fatal(err)
	}
	if rules.Gitlinks["components/a"] != newest || len(rules.Gitlinks) != 1 || rules.Item != "qits-9" ||
		rules.Message != "bump(qits-9): 1 dependencies\n\n- gitlink qits-a aaaaaaaaaaaa -> 2026.1207.1 (components/a)\n" {
		t.Fatalf("%+v", rules)
	}
	if _, err := rulesFrom(func(k string) string { return rules.Env()[k] }); err != nil {
		t.Fatal(err)
	}
}

// A githost that does not answer leaves the fold undecided.
func TestAnUnansweredGithostWaits(t *testing.T) {
	w := newWorld(t)
	w.gh.err = errors.New("down")
	w.fold(sha1Fold, map[string]string{})
	if len(w.states(sha1Fold)) != 0 {
		t.Fatal("decided without the githost")
	}
	w.gh.err = nil
	w.pass()
	if len(w.states(sha1Fold)) != len(Kinds) {
		t.Fatal("not decided")
	}
}

// A kind whose inputs a fold changes runs again; one that failed on the
// last fold is not carried; the estate pins wait for a githost that does
// not answer and the row of an older fold is left to its supersession.
func TestCarryOverAndWaits(t *testing.T) {
	w := newWorld(t)
	files := map[string]string{"pom.xml": pom, ".config/qits/release.yml": release, "tapes/prepare.sh": "", "go.mod": "", "docs/database/a.md": diagramMarker + " -->"}
	w.fold(sha1Fold, files)
	w.run.outcomes = map[string]Outcome{
		"entity-diagram": {Done: true, Summary: &Summary{Kind: "entity-diagram", Paths: []string{}}},
		"cli-tapes":      {Done: true, Failure: &Failure{Step: "automation/run cli-tapes"}},
	}
	w.pass()
	w.fold(sha2Fold, files, "src/main/java/A.java")
	got := w.states(sha2Fold)
	if got["entity-diagram"] != Running || got["cli-tapes"] != Running {
		t.Fatalf("%v", got)
	}

	// The estate pins: the sibling list does not answer.
	e := newWorld(t)
	e.gh.repos = []githost.Repository{{ID: "repo", Archetype: ptr("PROJECT")}, {ID: "s1", Name: ptr("qits-a")}}
	e.gh.links[sha1Fold] = map[string]string{"components/a": strings.Repeat("a", 40)}
	e.gh.files[sha1Fold] = map[string]string{".gitmodules": "[submodule \"qits-a\"]\n\tpath = components/a\n\turl = ../qits-a.git\n"}
	if err := e.q.UpdateRequest(ctx, updateTo(sha1Fold)); err != nil {
		t.Fatal(err)
	}
	e.gh.tagErr = errors.New("down")
	e.pass()
	if got := e.states(sha1Fold)["estate-pins"]; got != Requested {
		t.Fatalf("estate-pins: %s", got)
	}
}

// A bump the service refuses to plan fails before any step runs, naming
// why: the gate stays closed.
func TestARefusedBumpFailsBeforeItRuns(t *testing.T) {
	w := newWorld(t)
	if _, err := w.q.UpsertDependencyBump(ctx, store.UpsertDependencyBumpParams{RequestID: "r", Changes: []byte(`[]`), AskedBy: "m",
		AskedAt: time.Now(), Opened: true}); err != nil {
		t.Fatal(err)
	}
	w.fold(sha1Fold, map[string]string{"go.mod": "module x\n"})
	a := w.row(sha1Fold, "dependency-bump")
	if a.State != Failed || !strings.Contains(*a.Detail, "asked for no change") || w.run.runs["dependency-bump"] != 0 {
		t.Fatalf("%+v", a)
	}
}

// A row of an older fold waits for the next decision, which supersedes it.
func TestAnOlderFoldsRowWaitsForItsSupersession(t *testing.T) {
	w := newWorld(t)
	w.s.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	w.fold(sha1Fold, map[string]string{"tapes/prepare.sh": ""})
	w.gh.err = errors.New("down")
	w.run.outcomes = map[string]Outcome{"cli-tapes": {Done: true, Summary: &Summary{Kind: "cli-tapes", Paths: []string{}}}}
	w.fold(sha2Fold, nil)
	if got := w.row(sha1Fold, "cli-tapes").State; got != Running {
		t.Fatal(got)
	}
}

// qits-4002: a commit's changes past the githost's page are read page by
// page; a githost that ignores the offset leaves the list truncated.
func TestAllChangesReadsEveryPage(t *testing.T) {
	ctx := context.Background()
	paths := []string{"a", "b", "c", "d", "e"}
	gh := &fakeGithost{changes: map[string][]string{"tip": paths}, page: 2}
	got, err := githost.AllChanges(ctx, gh, "r", "tip", "fold")
	if err != nil || got.Truncated || len(got.Files) != len(paths) {
		t.Fatalf("paged: %v truncated %v files %d", err, got.Truncated, len(got.Files))
	}
	for i, f := range got.Files {
		if f.Path != paths[i] {
			t.Fatalf("file %d is %s", i, f.Path)
		}
	}
	gh.truncated = true
	if got, err := githost.AllChanges(ctx, gh, "r", "tip", "fold"); err != nil || !got.Truncated || len(got.Files) != 2 {
		t.Fatalf("offset ignored: %v truncated %v files %d", err, got.Truncated, len(got.Files))
	}
}

// A publish step's printed commit is not proof: the service reads the
// kind's branch and the commit's changes from the githost, and refuses a
// commit the step did not push, one not on the fold, or one that changes
// what the kind may not.
func TestTheCommitIsProvenFromTheGithost(t *testing.T) {
	commit, other := strings.Repeat("c", 40), strings.Repeat("d", 40)
	files := map[string]string{"pom.xml": pom, ".config/qits/release.yml": release}
	for _, c := range []struct {
		name  string
		setup func(w *world)
		state string
		why   string
	}{
		{"proven", func(w *world) { w.pushed("entity-exposure", commit, sha1Fold, "docs/entities.json") }, Committed, "committed cccccccccccc"},
		{"the branch moved", func(w *world) { w.pushed("entity-exposure", other, sha1Fold, "docs/entities.json") }, Failed,
			"reported cccccccccccc, but its branch stands at dddddddddddd"},
		{"no branch", func(*world) {}, Failed, "its branch is not in the githost"},
		{"not on the fold", func(w *world) { w.pushed("entity-exposure", commit, sha2Fold, "docs/entities.json") }, Failed,
			"is not one commit on the fold"},
		{"outside the allowlist", func(w *world) { w.pushed("entity-exposure", commit, sha1Fold, "docs/entities.json", "pom.xml") }, Failed,
			"changes pom.xml, which is outside"},
		{"a gitlink", func(w *world) { w.pushed("entity-exposure", commit, sha1Fold, "gitlink:components/a="+other) }, Failed,
			"moves the gitlink components/a"},
		{"cut off", func(w *world) {
			w.pushed("entity-exposure", commit, sha1Fold, "docs/entities.json")
			w.gh.truncated = true
		}, Failed, "changes more paths than the githost lists"},
		// qits-4002: a commit past the githost's page is read page by page,
		// and every page's paths are checked.
		{"outside the allowlist on a later page", func(w *world) {
			w.pushed("entity-exposure", commit, sha1Fold, "docs/entities.json", "pom.xml")
			w.gh.page = 1
		}, Failed, "changes pom.xml, which is outside"},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newWorld(t)
			w.fold(sha1Fold, files)
			w.pass()
			w.run.outcomes = map[string]Outcome{"entity-exposure": {Done: true, Summary: &Summary{Kind: "entity-exposure", Commit: &commit}}}
			c.setup(w)
			w.pass()
			a := w.row(sha1Fold, "entity-exposure")
			if a.State != c.state || !strings.Contains(*a.Detail, c.why) {
				t.Fatalf("%s: %s", a.State, *a.Detail)
			}
			if c.state == Committed && (*a.ResultSha != commit || len(a.Paths) != 1 || len(w.f.owed) != 1) {
				t.Fatalf("%+v %v", a, w.f.owed)
			}
			if c.state == Failed && (a.ResultSha != nil || len(w.f.owed) != 0) {
				t.Fatalf("%+v %v", a, w.f.owed)
			}
		})
	}
	// A githost that cannot be read leaves the kind running for a later pass.
	w := newWorld(t)
	w.fold(sha1Fold, files)
	w.pass()
	w.run.outcomes = map[string]Outcome{"entity-exposure": {Done: true, Summary: &Summary{Kind: "entity-exposure", Commit: &commit}}}
	w.gh.headErr = errors.New("down")
	w.pass()
	if a := w.row(sha1Fold, "entity-exposure"); a.State != Running {
		t.Fatalf("%+v", a)
	}
	w.gh.headErr = nil
	w.pushed("entity-exposure", commit, sha1Fold, "docs/entities.json")
	w.gh.err = errors.New("down")
	w.pass()
	if a := w.row(sha1Fold, "entity-exposure"); a.State != Running {
		t.Fatalf("%+v", a)
	}
}

// ReleaseRequestAutomationChanged tells an automation that ended (qits-5566):
// thin, its detail redacted. A decision tells nothing of the kinds that do
// not concern the repository, are owed a run, carry over or are superseded,
// and a run that starts tells nothing either.
func TestOnlyAnEndedAutomationIsPublished(t *testing.T) {
	w := newWorld(t)
	bus := &captured{}
	w.s.Events = &events.Publisher{Bus: bus}
	w.fold(sha1Fold, map[string]string{"tapes/prepare.sh": ""})
	a := w.row(sha1Fold, "cli-tapes")
	if a.State != Running || w.row(sha1Fold, "estate-pins").State != NotApplicable {
		t.Fatalf("%+v", a)
	}
	// A new fold supersedes the rows of the old one.
	w.fold(sha2Fold, map[string]string{"tapes/prepare.sh": ""}, "src/main.go")
	if old := w.row(sha1Fold, "cli-tapes"); old.State != Superseded {
		t.Fatalf("%+v", old)
	}
	if len(bus.Events) != 0 {
		t.Fatalf("published before an automation ended: %+v", bus.Events)
	}
	a = w.row(sha2Fold, "cli-tapes")
	sha := sha1Fold
	for i, end := range []struct {
		state, detail, told string
		result              *string
	}{
		{Failed, "the run printed Basic dXNlcjpzZWNyZXQ= at the end", "the run printed <redacted> at the end", nil},
		{Fresh, "unchanged", "unchanged", nil},
		{Committed, "committed", "committed", &sha},
	} {
		if err := w.s.update(ctx, a, end.state, end.detail, a.Generation, end.result, nil); err != nil {
			t.Fatal(err)
		}
		if len(bus.Events) != i+1 || bus.Events[i].Name != events.NameAutomationChanged {
			t.Fatalf("%s: %+v", end.state, bus.Events)
		}
		p := bus.Events[i].Payload.(events.AutomationChanged)
		if p.State != end.state || *p.Detail != end.told || p.AutomationID != a.ID || p.Kind != "cli-tapes" || p.FoldSha != sha2Fold ||
			p.ReleaseRequestID != "r" || p.ReleaseRequestQualifiedID != "x-rr-1" {
			t.Fatalf("%+v", p)
		}
		// The end told once: another detail of it is no end.
		if err := w.s.update(ctx, w.row(sha2Fold, "cli-tapes"), end.state, "again", a.Generation, end.result, nil); err != nil || len(bus.Events) != i+1 {
			t.Fatalf("%s was told twice: %v", end.state, err)
		}
	}
	for _, state := range []string{Requested, Running, Waiting, Superseded} {
		if err := w.s.update(ctx, a, state, "between", a.Generation, nil, nil); err != nil || len(bus.Events) != 3 {
			t.Fatalf("%s was published: %v", state, err)
		}
	}
}

// The one state in between that is told: a kind that waited, or was
// superseded with its request's fold, is owed a run now. No other event of
// the request follows, and the open request page would say "waiting" or
// "superseded" for as long as the run takes.
func TestAKindOwedARunAfterItsWaitIsPublished(t *testing.T) {
	w := newWorld(t)
	bus := &captured{}
	w.s.Events = &events.Publisher{Bus: bus}
	w.fold(sha1Fold, map[string]string{"tapes/prepare.sh": ""})
	a := w.row(sha1Fold, "cli-tapes")
	a.State = Waiting
	if err := w.s.update(ctx, a, Requested, "the source automations are fresh", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if len(bus.Events) != 1 || bus.Events[0].Payload.(events.AutomationChanged).State != Requested {
		t.Fatalf("%+v", bus.Events)
	}
	if err := w.s.update(ctx, w.row(sha1Fold, "estate-pins"), Superseded, "its request is PENDING", nil, nil, nil); err != nil || len(bus.Events) != 1 {
		t.Fatalf("%v %+v", err, bus.Events)
	}
	if err := w.s.resume(ctx); err != nil {
		t.Fatal(err)
	}
	if len(bus.Events) != 2 || bus.Events[1].Payload.(events.AutomationChanged).State != Requested {
		t.Fatalf("%+v", bus.Events)
	}
}

// captured records what is published.
type captured struct{ Events []eventstream.Event }

func (c *captured) Publish(_ context.Context, e eventstream.Event) (string, error) {
	c.Events = append(c.Events, e)
	return "id", nil
}

// The rows one decision wrote share their time, and the database orders
// them any way it likes: the source kinds are driven first whatever order
// they come in, so a derived kind is freed in the same pass.
func TestTheSourceKindsAreDrivenFirst(t *testing.T) {
	at := time.Now()
	row := func(kind, id string, created time.Time) store.ListLiveAutomationsRow {
		return store.ListLiveAutomationsRow{ReleaseAutomation: store.ReleaseAutomation{ID: id, Kind: kind, CreatedAt: created}}
	}
	live := []store.ListLiveAutomationsRow{row("screenshot-baselines", "a", at), row("unknown", "b", at), row("estate-pins", "c", at),
		row("cli-tapes", "d", at.Add(-time.Second)), row("estate-pins", "e", at), row("dependency-bump", "f", at)}
	driveOrder(live)
	var got []string
	for _, r := range live {
		got = append(got, r.ReleaseAutomation.Kind+"/"+r.ReleaseAutomation.ID)
	}
	if strings.Join(got, " ") != "cli-tapes/d estate-pins/c estate-pins/e dependency-bump/f screenshot-baselines/a unknown/b" {
		t.Fatal(got)
	}
}

// A repository that keeps its baselines in the blob store (.baselines/) runs
// normally: the platform publish step uploads rendered baselines to
// ci-baselines before pushing the .ref commit.
func TestBaselinesInTheBlobStoreAreStarted(t *testing.T) {
	w := newWorld(t)
	w.gh.repos = []githost.Repository{{ID: "repo", Archetype: ptr("PROJECT")}}
	w.fold(sha1Fold, map[string]string{".gitmodules": "", "package.json": browser, "src/testing/browser/renderer.txt": "x",
		".baselines/a.png.ref": "x"})
	w.pass()
	row := w.row(sha1Fold, "screenshot-baselines")
	if row.State != Running || w.run.runs["screenshot-baselines"] != 1 {
		t.Fatalf("%+v %v", row, w.run.runs)
	}
}

// A pass another replica holds is left to it.
func TestAHeldPassIsLeft(t *testing.T) {
	w := newWorld(t)
	unlock, ok, err := pglock.For(w.s.DB).Try(ctx, "automations-pass")
	if err != nil || !ok {
		t.Fatal(err)
	}
	w.fold(sha1Fold, map[string]string{})
	if len(w.states(sha1Fold)) != 0 {
		t.Fatal("decided under another's lock")
	}
	unlock()
	w.pass()
	if len(w.states(sha1Fold)) != len(Kinds) {
		t.Fatal("not decided")
	}
}

// An automation that cannot start fails no pass: the others go on. One
// owed on a request that was withdrawn is superseded, never started.
func TestAClosedRequestsAutomationIsSuperseded(t *testing.T) {
	w := newWorld(t)
	w.gh.repos = []githost.Repository{{ID: "repo", Archetype: ptr("PROJECT")}}
	w.fold(sha1Fold, map[string]string{".gitmodules": "", "package.json": browser, "src/testing/browser/renderer.txt": "x"})
	if got := w.states(sha1Fold)["screenshot-baselines"]; got != Requested {
		t.Fatal(got)
	}
	w.run.runErr = errors.New("x-rr-1 is FOLDED; the runner refused")
	w.pass()
	if got := w.states(sha1Fold)["screenshot-baselines"]; got != Requested {
		t.Fatal(got)
	}
	u := updateTo(sha1Fold)
	u.State = "WITHDRAWN"
	if err := w.q.UpdateRequest(ctx, u); err != nil {
		t.Fatal(err)
	}
	w.pass()
	a := w.row(sha1Fold, "screenshot-baselines")
	if a.State != Superseded || !strings.Contains(*a.Detail, "its request is WITHDRAWN") || w.run.runs["screenshot-baselines"] != 0 {
		t.Fatalf("%+v %v", a, w.run.runs)
	}
}

// qits-4020: a run whose worktree was left before its steps were planned
// never ends; the kind is owed a run again at the same fold, and the next
// pass asks for it.
func TestALeftRunIsAskedAgain(t *testing.T) {
	w := newWorld(t)
	w.fold(sha1Fold, map[string]string{"tapes/prepare.sh": ""})
	w.pass()
	if got := w.states(sha1Fold)["cli-tapes"]; got != Running || w.run.runs["cli-tapes"] != 1 {
		t.Fatalf("%s, %d runs", got, w.run.runs["cli-tapes"])
	}
	w.run.outcomes["cli-tapes"] = Outcome{Done: true, Left: true}
	w.pass()
	row := w.row(sha1Fold, "cli-tapes")
	if row.State != Requested || row.Generation != nil || !strings.Contains(*row.Detail, "left before its steps ran") {
		t.Fatalf("%+v", row)
	}
	w.run.outcomes["cli-tapes"] = Outcome{}
	w.pass()
	if got := w.states(sha1Fold)["cli-tapes"]; got != Running || w.run.runs["cli-tapes"] != 2 {
		t.Fatalf("%s, %d runs", got, w.run.runs["cli-tapes"])
	}
}

// qits-4045, the replay of qsyss-rr-65: the bump committed onto fold A and
// the request folded to B with it, which superseded A's derived kinds. A
// source move then folded the request back to A. A is decided again: the
// bump, whose output A no longer holds, runs again and the derived kinds
// wait for it. Kept as they were, A's rows (the bump COMMITTED and folded,
// the derived SUPERSEDED) held the gate for ever and no pass drove them.
func TestAFoldTheRequestComesBackToIsDecidedAgain(t *testing.T) {
	files := map[string]string{"Dockerfile": olderArg, "pom.xml": pom, ".config/qits/release.yml": release}
	w := bumpWorld(t, files, releaseArg("2026.1214.132217"))
	w.pass()
	w.pass()
	if got := w.states(sha1Fold); got["dependency-bump"] != Running || got["entity-exposure"] != Waiting || got["golden-recordings-maven"] != Waiting {
		t.Fatalf("A at first: %v", got)
	}
	commit := strings.Repeat("c", 40)
	w.pushed("dependency-bump", commit, sha1Fold, "Dockerfile")
	w.run.outcomes["dependency-bump"] = Outcome{Done: true, Summary: &Summary{Kind: "dependency-bump", Commit: &commit, Paths: []string{"Dockerfile"}}}
	w.pass()
	if a := w.row(sha1Fold, "dependency-bump"); a.State != Committed {
		t.Fatalf("%+v", a)
	}
	w.run.outcomes = map[string]Outcome{}
	bumped := map[string]string{"Dockerfile": strings.Replace(olderArg, "2026.1214.1", "2026.1214.132217", 1),
		"pom.xml": pom, ".config/qits/release.yml": release}
	w.foldOutput(sha1Fold, "dependency-bump", sha2Fold, bumped, "Dockerfile")
	if got := w.states(sha1Fold); got["entity-exposure"] != Superseded || got["golden-recordings-maven"] != Superseded {
		t.Fatalf("A after B: %v", got)
	}

	// The source move: the request is on A again.
	w.fold(sha1Fold, files)
	w.pass()
	got := w.states(sha1Fold)
	if got["dependency-bump"] != Running || got["entity-exposure"] != Waiting || got["golden-recordings-maven"] != Waiting {
		t.Fatalf("A again: %v", got)
	}
	if a := w.row(sha1Fold, "dependency-bump"); a.FoldedSha != nil || a.ResultSha != nil || a.Attempt != 2 || w.run.runs["dependency-bump"] < 2 {
		t.Fatalf("the bump is not owed anew: %+v, runs %d", a, w.run.runs["dependency-bump"])
	}
	for kind, state := range w.states(sha2Fold) {
		if state == Requested || state == Running || state == Waiting {
			t.Fatalf("B's %s is still %s", kind, state)
		}
	}
	// Decided once: the next pass decides nothing again.
	todo, err := w.q.ListFoldsToDecide(ctx, w.s.States)
	if err != nil || len(todo) != 0 {
		t.Fatalf("%d to decide, %v", len(todo), err)
	}

	// The bump commits again; the next fold takes it in.
	again := strings.Repeat("d", 40)
	w.pushed("dependency-bump", again, sha1Fold, "Dockerfile")
	w.run.outcomes["dependency-bump"] = Outcome{Done: true, Summary: &Summary{Kind: "dependency-bump", Commit: &again, Paths: []string{"Dockerfile"}}}
	owed := len(w.f.owed)
	w.pass()
	if a := w.row(sha1Fold, "dependency-bump"); a.State != Committed || *a.ResultSha != again || len(w.f.owed) != owed+1 {
		t.Fatalf("%+v %v", a, w.f.owed)
	}
}

// A kind FRESH at the fold the request comes back to stays FRESH there: its
// output is in that fold, so it does not run again.
func TestAFreshKindStaysFreshOnTheFoldComeBackTo(t *testing.T) {
	w := newWorld(t)
	files := map[string]string{"tapes/prepare.sh": ""}
	w.fold(sha1Fold, files)
	w.run.outcomes["cli-tapes"] = Outcome{Done: true, Summary: &Summary{Kind: "cli-tapes", Paths: []string{}}}
	w.pass()
	if got := w.states(sha1Fold)["cli-tapes"]; got != Fresh {
		t.Fatal(got)
	}
	w.run.outcomes = map[string]Outcome{}
	w.fold(sha2Fold, files, "src/main.go")
	if got := w.states(sha2Fold)["cli-tapes"]; got != Running {
		t.Fatal(got)
	}
	w.fold(sha1Fold, files)
	if got := w.states(sha1Fold)["cli-tapes"]; got != Fresh || w.run.runs["cli-tapes"] != 2 {
		t.Fatalf("%s, %d runs", got, w.run.runs["cli-tapes"])
	}
	if got := w.states(sha2Fold)["cli-tapes"]; got != Superseded {
		t.Fatal(got)
	}
	if todo, err := w.q.ListFoldsToDecide(ctx, w.s.States); err != nil || len(todo) != 0 {
		t.Fatalf("%d to decide, %v", len(todo), err)
	}
}

// regenerate asks for kind's run again at the fold at, as the API does.
func (w *world) regenerate(at, kind string) {
	w.t.Helper()
	if _, err := w.q.RequestAutomationAgain(ctx, store.RequestAutomationAgainParams{ID: w.row(at, kind).ID, Detail: "asked again by agent-1",
		At: time.Now()}); err != nil {
		w.t.Fatal(err)
	}
	w.pass()
}

// qlana-rr-141 (qits-5211): two pages changed and no dependency did, the
// kind was deferred to QA, and the old references shipped. QA's check defers
// it no more: a changed page owes it a run, the fold that takes in its commit
// carries it, and the next change of a page runs it again.
func TestQlanaRr141APageChangeOwesTheScreenshotBaselines(t *testing.T) {
	const kind, ref = "screenshot-baselines", ".baselines/src/app/__screenshots__/a.png.ref"
	w := newWorld(t)
	w.run.checked = []string{kind}
	files := map[string]string{"package.json": browser, "src/testing/browser/renderer.txt": "x", "src/app/page.ts": "", ref: "x"}
	w.fold(sha1Fold, files, "src/app/page.ts")
	if got := w.states(sha1Fold); got["dependency-bump"] != NotApplicable || got[kind] != Running {
		t.Fatalf("%v", got)
	}
	if a := w.row(sha1Fold, kind); a.Trigger != triggerFold || w.run.runs[kind] != 1 {
		t.Fatalf("%+v, %d runs", a, w.run.runs[kind])
	}
	w.commits(kind, sha1Fold, strings.Repeat("b", 40), ref)
	w.foldOutput(sha1Fold, kind, sha2Fold, files, ref)
	if got := w.states(sha2Fold)[kind]; got != Fresh || w.run.runs[kind] != 1 {
		t.Fatalf("%s, %d runs", got, w.run.runs[kind])
	}
	s3 := strings.Repeat("3", 40)
	w.fold(s3, files, "src/app/page.ts")
	if got := w.states(s3)[kind]; got != Running || w.run.runs[kind] != 2 {
		t.Fatalf("%s, %d runs", got, w.run.runs[kind])
	}
}

// qlana-rr-69 (qits-4155): a regenerate committed the screenshot baselines,
// a fold took them in, and then a source joined. The fold made again from
// the sources left the baselines out, the kind was deferred again, nothing
// ran, and QA rejected the request as stale. The ask holds for the request:
// the kind carries at the fold of its own commit and runs again at each
// fold that does not hold its output. The screenshots are no longer deferred
// (qits-5211); the CLI tapes, without inputs too, are.
func TestAnAskedDeferredKindRunsAgainWhenARefoldDropsItsOutput(t *testing.T) {
	w := newWorld(t)
	w.run.checked = []string{"cli-tapes"}
	files := map[string]string{"tapes/prepare.sh": ""}
	golden := "tapes/golden/a.txt"
	w.fold(sha1Fold, files)
	if got := w.states(sha1Fold)["cli-tapes"]; got != Deferred {
		t.Fatal(got)
	}
	w.regenerate(sha1Fold, "cli-tapes")
	b831 := strings.Repeat("b", 40)
	w.commits("cli-tapes", sha1Fold, b831, golden)
	runs := w.run.runs["cli-tapes"]

	// The fold that took in the tapes holds them: they carry, still asked.
	w.foldOutput(sha1Fold, "cli-tapes", sha2Fold, files, golden)
	a := w.row(sha2Fold, "cli-tapes")
	if a.State != Fresh || a.Trigger != triggerManual || w.run.runs["cli-tapes"] != runs {
		t.Fatalf("%+v %s", a, *a.Detail)
	}

	// ticket/qits-3973 joins: the fold is made from the sources alone, its
	// changes against the last fold undo the tapes.
	s488 := strings.Repeat("4", 40)
	w.fold(s488, files, "src/app.ts", golden)
	if a := w.row(s488, "cli-tapes"); a.State != Running || a.Trigger != triggerManual || w.run.runs["cli-tapes"] != runs+1 {
		t.Fatalf("%+v %s", a, *a.Detail)
	}
	g, err := w.q.ListAutomationsAt(ctx, store.ListAutomationsAtParams{RequestID: "r", Sha: s488})
	if err != nil || len(g) != len(Kinds) {
		t.Fatal(g, err)
	}

	// Its commit is taken in, and a fold that moves no input but drops the
	// output again (main moved on under a release commit) runs it again too.
	s5, s6 := strings.Repeat("5", 40), strings.Repeat("6", 40)
	w.commits("cli-tapes", s488, strings.Repeat("c", 40), golden)
	w.foldOutput(s488, "cli-tapes", s5, files, golden)
	if got := w.states(s5)["cli-tapes"]; got != Fresh {
		t.Fatal(got)
	}
	w.fold(s6, files, golden)
	if got := w.states(s6)["cli-tapes"]; got != Running {
		t.Fatal(got)
	}
}

// A deferred kind nobody asked for stays deferred at every fold, and an ask
// that failed ends: the kind is deferred again at the next fold.
func TestADeferredKindRunsOnlyWhileAsked(t *testing.T) {
	w := newWorld(t)
	w.run.checked = []string{"cli-tapes"}
	files := map[string]string{"tapes/prepare.sh": ""}
	w.fold(sha1Fold, files)
	w.fold(sha2Fold, files, "src/app.ts")
	if got := w.states(sha2Fold)["cli-tapes"]; got != Deferred || w.run.runs["cli-tapes"] != 0 {
		t.Fatal(got)
	}
	w.regenerate(sha2Fold, "cli-tapes")
	w.run.outcomes["cli-tapes"] = Outcome{Done: true, Failure: &Failure{Step: "automation/run cli-tapes"}}
	w.pass()
	if got := w.states(sha2Fold)["cli-tapes"]; got != Failed {
		t.Fatal(got)
	}
	s3 := strings.Repeat("3", 40)
	w.fold(s3, files, "src/app.ts")
	if a := w.row(s3, "cli-tapes"); a.State != Deferred || a.Trigger != triggerFold || w.run.runs["cli-tapes"] != 1 {
		t.Fatalf("%+v", a)
	}
}

// An ask the request left before it ran holds at the next fold: the kind is
// owed its run there.
func TestAnAskNotRunYetHoldsAtTheNextFold(t *testing.T) {
	w := newWorld(t)
	w.run.checked = []string{"cli-tapes"}
	files := map[string]string{"tapes/prepare.sh": ""}
	w.fold(sha1Fold, files)
	w.regenerate(sha1Fold, "cli-tapes")
	w.fold(sha2Fold, files, "src/main.go")
	if w.row(sha1Fold, "cli-tapes").State != Superseded || w.states(sha2Fold)["cli-tapes"] != Running {
		t.Fatalf("%+v %v", w.row(sha1Fold, "cli-tapes"), w.states(sha2Fold))
	}
}

// A kind whose inputs do not cover its own output did carry over a fold
// that no longer held it: entity-exposure's map was left out of a fold made
// again from the sources, and it stayed FRESH (qits-4155). It carries only
// while the fold holds what it committed.
func TestADroppedOutputIsNeverCarried(t *testing.T) {
	w := newWorld(t)
	files := map[string]string{"pom.xml": pom, ".config/qits/release.yml": release}
	w.fold(sha1Fold, files)
	w.pass()
	commit := strings.Repeat("c", 40)
	w.commits("entity-exposure", sha1Fold, commit, "docs/entities.json")
	w.foldOutput(sha1Fold, "entity-exposure", sha2Fold, files, "docs/entities.json")
	if got := w.states(sha2Fold)["entity-exposure"]; got != Fresh {
		t.Fatal(got)
	}
	// A source moved README.md alone: the map is still in the fold.
	s3, s4 := strings.Repeat("3", 40), strings.Repeat("4", 40)
	w.foldOutput(sha2Fold, "golden-recordings-maven", s3, files, "README.md")
	if got := w.states(s3)["entity-exposure"]; got != Fresh {
		t.Fatal(got)
	}
	// The next fold left the map out.
	w.fold(s4, files, "README.md", "docs/entities.json")
	if got := w.states(s4)["entity-exposure"]; got != Running {
		t.Fatal(got)
	}
}

// A large automation commit spanning multiple githost change pages must be
// read completely via AllChanges so carry-over stays intact instead of
// falling back to hasPrev = false and re-running every automation.
func TestLargeAutomationCommitCarriesAcrossPages(t *testing.T) {
	rel := chg(EcoNpm, "package.json", "@qits/release-golden-masters", "1.0.0", "1.1.0", "")
	w := bumpWorld(t, screenshotLanding("1.0.0"), rel)
	w.gh.page = 2
	w.run.checked = []string{"screenshot-baselines"}
	w.pass()
	bumpPaths := []string{"package-lock.json", "package.json"}
	bumped, baselines := strings.Repeat("a", 40), strings.Repeat("b", 40)
	w.commits("dependency-bump", sha1Fold, bumped, bumpPaths...)
	w.foldOutput(sha1Fold, "dependency-bump", bumped, screenshotLanding("1.1.0"), bumpPaths...)
	if got := w.states(bumped)["screenshot-baselines"]; got != Running {
		t.Fatalf("expected screenshot-baselines Running, got %s", got)
	}
	refs := []string{
		".baselines/src/app/__screenshots__/a.png.ref",
		".baselines/src/app/__screenshots__/b.png.ref",
		".baselines/src/app/__screenshots__/c.png.ref",
		".baselines/src/app/__screenshots__/d.png.ref",
		".baselines/src/app/__screenshots__/e.png.ref",
	}
	w.commits("screenshot-baselines", bumped, baselines, refs...)
	w.foldOutput(bumped, "screenshot-baselines", baselines, screenshotLanding("1.1.0"), refs...)
	got := w.states(baselines)
	if got["screenshot-baselines"] != Fresh || got["dependency-bump"] != Fresh {
		t.Fatalf("expected carried Fresh states across pages, got %v", got)
	}
}

// A new platform's store holds none of the baselines the release fetches
// (qits-4843): until a release of the repository was published here, the
// kind's publish step asks for every file. The kind runs either way
// (qits-5211).
func TestTheFirstReleaseOwesTheScreenshotBaselines(t *testing.T) {
	const routes = "archetype: app\ncontracts:\n  routes: { from: src/testing/browser/freezes }\n"
	files := func(release, ref string) map[string]string {
		return map[string]string{"package.json": browser, "src/testing/browser/renderer.txt": "chromium",
			".config/qits/release.yml": release, ref: "x"}
	}
	const ref = ".baselines/src/app/__screenshots__/a.png.ref"
	w := newWorld(t)
	w.run.checked = []string{"screenshot-baselines"}
	w.fold(sha1Fold, files(routes, ref))
	a := w.row(sha1Fold, "screenshot-baselines")
	if a.State != Running || a.Trigger != triggerFold || !strings.Contains(*a.Detail, "its steps run") {
		t.Fatalf("%+v %s", a, *a.Detail)
	}
	all := func(sha string) bool {
		t.Helper()
		r, err := w.q.GetRequest(ctx, "r")
		if err != nil {
			t.Fatal(err)
		}
		rules, err := w.s.Rules(ctx, r, w.row(sha, "screenshot-baselines"))
		if err != nil {
			t.Fatal(err)
		}
		back, err := rulesFrom(func(k string) string { return rules.Env()[k] })
		if err != nil || back.AllBaselines != rules.AllBaselines {
			t.Fatalf("%+v %v", back, err)
		}
		return rules.AllBaselines
	}
	if !all(sha1Fold) {
		t.Fatal("the publish step is not told")
	}
	// A release that fetches no baselines asks for the changed files alone.
	for i, f := range []map[string]string{files("archetype: app\n", ref), files(routes, "x/a")} {
		sha := strings.Repeat(string(rune('5'+i)), 40)
		w.fold(sha, f, "src/app.ts")
		if got := w.states(sha)["screenshot-baselines"]; got != Running || all(sha) {
			t.Fatalf("%d: %s", i, got)
		}
	}
	// A cut release whose publish has not passed fetched nothing yet.
	rel, err := w.q.InsertRelease(ctx, store.InsertReleaseParams{RequestID: "r", FoldSha: sha1Fold, Mode: "REAL", Stage: "PUBLISHING",
		Version: "2026.1223.1", GoVersion: ptr("v0.20261223.1"), Tag: "2026.1223.1", Plan: []byte("{}"), CreatedAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	w.fold(sha2Fold, files(routes, ref), "src/app.ts")
	if got := w.states(sha2Fold)["screenshot-baselines"]; got != Running || !all(sha2Fold) {
		t.Fatal(got)
	}
	if _, err := w.s.DB.Exec(ctx, "update release_release set publish_state = 'PASSED' where id = $1", rel.ID); err != nil {
		t.Fatal(err)
	}
	sha3 := strings.Repeat("3", 40)
	w.fold(sha3, files(routes, ref), "src/app.ts")
	if got := w.states(sha3)["screenshot-baselines"]; got != Running || all(sha3) {
		t.Fatal(got)
	}

	// Then a run writes the changed files alone (qits-5506), but not one
	// someone asked for, nor one that runs again.
	r, err := w.q.GetRequest(ctx, "r")
	if err != nil {
		t.Fatal(err)
	}
	row := w.row(sha3, "screenshot-baselines")
	for _, c := range []struct {
		trigger string
		attempt int32
		want    bool
	}{{triggerFold, 1, true}, {triggerManual, 1, false}, {triggerFold, 2, false}} {
		row.Trigger, row.Attempt = c.trigger, c.attempt
		rules, err := w.s.Rules(ctx, r, row)
		if err != nil {
			t.Fatal(err)
		}
		if told := rules.Run[EnvChangedOnly] == "true"; told != c.want || rules.ChangedOnly != c.want || (rules.Env()[EnvChangedOnly] == "true") != c.want {
			t.Errorf("%+v: %+v", c, rules)
		}
	}
}
