package requests_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// patched is a githost with the changes and the patches of one commit.
type patched struct {
	requests.Githost
	changes githost.Changes
	patches map[string]githost.FileDiff
	// errs fails the patch of a path; stuck answers none before its reader
	// gives up. delay is what every call takes.
	errs  map[string]error
	stuck map[string]bool
	delay time.Duration

	mu           sync.Mutex
	base         string
	asked        []string
	running, top int
}

func (p *patched) Changes(_ context.Context, _, _, base string) (githost.Changes, error) {
	time.Sleep(p.delay)
	p.base = base
	return p.changes, p.errs[""]
}

func (p *patched) ChangesFrom(ctx context.Context, repoID, commit, base string, _ int) (githost.Changes, error) {
	return p.Changes(ctx, repoID, commit, base)
}

func (p *patched) DiffFrom(ctx context.Context, _, _, _, path, oldPath string) (githost.FileDiff, error) {
	p.mu.Lock()
	p.asked = append(p.asked, strings.TrimPrefix(oldPath+">"+path, ">"))
	p.running++
	p.top = max(p.top, p.running)
	p.mu.Unlock()
	defer func() { p.mu.Lock(); p.running--; p.mu.Unlock() }()
	if p.stuck[path] {
		<-ctx.Done()
		return githost.FileDiff{}, ctx.Err()
	}
	time.Sleep(p.delay)
	return p.patches[path], p.errs[path]
}

func covered(path string, uncovered ...[]int64) apigen.StepReportCoveredFile {
	return apigen.StepReportCoveredFile{Path: path, Lines: 50, Covered: 40, Uncovered: uncovered}
}

func modified(paths ...string) (out []githost.FileChange) {
	for _, p := range paths {
		out = append(out, githost.FileChange{Path: p, ChangeType: "MODIFIED"})
	}
	return out
}

// storeReport stores a report of v made from sha, with the coverage of files.
func storeReport(t testing.TB, env *testkit.Env, v requests.View, sha string, files ...apigen.StepReportCoveredFile) {
	t.Helper()
	payload, _ := json.Marshal(map[string]any{"warnings": 0, "coverage": apigen.StepReportCoverage{Unmeasured: []string{}, Files: files}})
	if _, err := env.Deps.DB.Exec(ctx, `insert into release_report (request_id, step_run_id, sha, stored_at, tests, failed, skipped, duration_ms, payload, bytes)
		values ($1, 1, $2, now(), 1, 0, 0, 1, $3, 0) on conflict (request_id) do update set sha = excluded.sha, payload = excluded.payload`, v.ID, sha, payload); err != nil {
		t.Fatal(err)
	}
}

// told is an answer in one line.
func told(c apigen.ReleaseRequestChangedCoverageDto) string {
	out := fmt.Sprintf("%s %d/%d %d", c.State, c.MeasuredFiles, c.ChangedFiles, c.UncoveredLines)
	for _, f := range c.Files {
		out += fmt.Sprintf(" %s%v", f.Path, f.Uncovered)
	}
	for _, l := range c.LeftOut {
		out += fmt.Sprintf(" -%s:%s", l.Path, l.Reason)
	}
	return out
}

const adds3to6 = "@@ -2,2 +2,6 @@\n a\n+b\n+c\n+d\n+e\n f\n"

// The lines a request changed and no test ran, file by file, and what was not
// compared, by name.
func TestTheChangedLinesNoTestRan(t *testing.T) {
	env, _, gh := setup(t)
	s, _ := withFaults(env)
	v := open(t, s, branch(gh, "ticket/qits-1")).Request
	link := githost.FileChange{Path: "webui", ChangeType: "MODIFIED", OldMode: ptr("160000"), NewMode: ptr("160000")}
	moved := githost.FileChange{Path: "new.go", OldPath: ptr("old.go"), ChangeType: "RENAMED"}
	for name, c := range map[string]struct {
		files   []apigen.StepReportCoveredFile
		changes []githost.FileChange
		cut     bool
		patches map[string]githost.FileDiff
		want    string
		asked   string
	}{
		"uncovered": {[]apigen.StepReportCoveredFile{covered("a.go", []int64{1, 3}, []int64{6, 9}), covered("b.go", []int64{1, 9}), covered("full.go")},
			modified("README.md", "a.go", "full.go"), false, map[string]githost.FileDiff{"a.go": {Diff: adds3to6}},
			"UNCOVERED 2/3 2 a.go[[3 3] [6 6]]", "a.go"},
		"changed lines that ran": {[]apigen.StepReportCoveredFile{covered("a.go", []int64{8, 9})}, modified("a.go"), false,
			map[string]githost.FileDiff{"a.go": {Diff: adds3to6}}, "NOTHING_UNCOVERED 1/1 0", "a.go"},
		"no measured file": {[]apigen.StepReportCoveredFile{covered("a.go", []int64{8, 9})}, modified("README.md"), false, nil, "NOTHING_UNCOVERED 0/1 0", ""},
		"a renamed file": {[]apigen.StepReportCoveredFile{covered("new.go", []int64{4, 4})}, []githost.FileChange{moved}, false,
			map[string]githost.FileDiff{"new.go": {Diff: adds3to6}}, "UNCOVERED 1/1 1 new.go[[4 4]]", "old.go>new.go"},
		"a patch too large": {[]apigen.StepReportCoveredFile{covered("a.go", []int64{4, 4}), covered("b.go", []int64{4, 4})}, modified("a.go", "b.go"), false,
			map[string]githost.FileDiff{"a.go": {Diff: adds3to6}, "b.go": {Truncated: true}}, "INCOMPLETE 2/2 1 a.go[[4 4]] -b.go:PATCH_TOO_LARGE", "a.go b.go"},
		"a submodule": {[]apigen.StepReportCoveredFile{covered("webui/a.ts", []int64{4, 4}), covered("webui2/b.ts", []int64{4, 4})}, []githost.FileChange{link}, false, nil,
			"INCOMPLETE 0/1 0 -webui/a.ts:SUBMODULE", ""},
		"a list cut off": {[]apigen.StepReportCoveredFile{covered("a.go", []int64{4, 4}), covered("z.go", []int64{4, 4})}, modified("a.go"), true,
			map[string]githost.FileDiff{"a.go": {Diff: adds3to6}}, "INCOMPLETE 1/1 1 a.go[[4 4]] -z.go:CHANGES_CUT", "a.go"},
	} {
		t.Run(name, func(t *testing.T) {
			storeReport(t, env, v, *v.MergedSha, c.files...)
			gh := &patched{Githost: env.Deps.Requests.Githost, changes: githost.Changes{Files: c.changes, Truncated: c.cut, Total: len(c.changes)}, patches: c.patches}
			s.Githost = gh
			got, err := s.ChangedCoverage(ctx, repo, v.QualifiedID)
			slices.Sort(gh.asked)
			if err != nil || told(got) != c.want || strings.Join(gh.asked, " ") != c.asked || got.Report.Sha != *v.MergedSha || *got.Base != gh.base {
				t.Fatalf("%v\n%s\nwant\n%s\nasked %v", err, told(got), c.want, gh.asked)
			}
		})
	}
}

// Of very many files the first ones are compared, a few at a time, and the
// others named; so are those whose patches take too long.
func TestTheChangedCoverageIsBounded(t *testing.T) {
	env, _, gh := setup(t)
	s, _ := withFaults(env)
	v := open(t, s, branch(gh, "ticket/qits-1")).Request
	files, changes := []apigen.StepReportCoveredFile{}, githost.Changes{Total: 302}
	host := &patched{Githost: env.Deps.Requests.Githost, patches: map[string]githost.FileDiff{}}
	for i := range 302 {
		p := fmt.Sprintf("f%03d.go", i)
		files, changes.Files = append(files, covered(p, []int64{3, 3})), append(changes.Files, modified(p)...)
		host.patches[p] = githost.FileDiff{Diff: adds3to6}
	}
	host.changes, s.Githost = changes, host
	storeReport(t, env, v, *v.MergedSha, files...)
	got, err := s.ChangedCoverage(ctx, repo, v.ID)
	if err != nil || got.State != apigen.ChangedCoverageStateIncomplete || len(got.Files) != 300 || got.UncoveredLines != 300 || got.MeasuredFiles != 302 ||
		fmt.Sprint(got.LeftOut) != "[{f300.go TOO_MANY_FILES} {f301.go TOO_MANY_FILES}]" || host.top > 6 {
		t.Fatalf("%v %s %d files, %v left out, %d at a time", err, got.State, len(got.Files), got.LeftOut, host.top)
	}

	t.Cleanup(func(old time.Duration) func() { return func() { requests.SetPatchTime(old) } }(requests.SetPatchTime(time.Second)))
	host = &patched{Githost: env.Deps.Requests.Githost, changes: githost.Changes{Files: modified("a.go", "b.go"), Total: 2},
		patches: map[string]githost.FileDiff{"a.go": {Diff: adds3to6}}, stuck: map[string]bool{"b.go": true}}
	s.Githost = host
	storeReport(t, env, v, *v.MergedSha, covered("a.go", []int64{4, 4}), covered("b.go", []int64{4, 4}))
	if got, err := s.ChangedCoverage(ctx, repo, v.ID); err != nil || told(got) != "INCOMPLETE 2/2 1 a.go[[4 4]] -b.go:TIME" {
		t.Fatalf("%v %s", err, told(got))
	}
}

// A githost that does not answer is an error, whichever read it fails, and
// never an empty answer; a commit it no longer holds is a state of its own.
func TestTheChangedCoverageWithoutTheGithost(t *testing.T) {
	env, _, gh := setup(t)
	s, _ := withFaults(env)
	v := open(t, s, branch(gh, "ticket/qits-1")).Request
	storeReport(t, env, v, *v.MergedSha, covered("a.go", []int64{4, 4}), covered("b.go", []int64{4, 4}))
	for _, at := range []string{"", "a.go"} {
		host := &patched{Githost: env.Deps.Requests.Githost, changes: githost.Changes{Files: modified("a.go", "b.go"), Total: 2}, errs: map[string]error{at: errDown}}
		s.Githost = host
		if _, err := s.ChangedCoverage(ctx, repo, v.ID); !errors.Is(err, requests.ErrGithost) {
			t.Errorf("%q: %v", at, err)
		}
		host.errs[at] = githost.ErrNoSuchRev
		if got, err := s.ChangedCoverage(ctx, repo, v.ID); err != nil || told(got) != "COMMIT_GONE 0/0 0" || got.Base != nil || got.Report == nil {
			t.Errorf("%q: %v %s", at, err, told(got))
		}
	}
	storeReport(t, env, v, *v.MergedSha)
	if got, err := s.ChangedCoverage(ctx, repo, v.ID); err != nil || told(got) != "NO_COVERAGE 0/0 0" {
		t.Errorf("%v %s", err, told(got))
	}
}

// An outdated report is compared with the main its own fold took, which the
// fold does not name when another source contains it.
func TestTheChangedCoverageOfAnOutdatedReport(t *testing.T) {
	env, s, gh := merging(t)
	one, _ := ship(t, s, open(t, s, branch(gh, "ticket/qits-1")).Request)
	v := open(t, s, branch(gh, "ticket/qits-2")).Request
	storeReport(t, env, v, *v.MergedSha, covered("a.go", []int64{4, 4}))
	then := *one.Release.ReleaseSha
	if gh.Head(repo, "main") != then {
		t.Fatal("main is not the release")
	}
	check := func(outdated bool, base, tag string) {
		t.Helper()
		got, err := s.ChangedCoverage(ctx, repo, v.ID)
		if err != nil || got.Report.Outdated != outdated || *got.Base != base || text(got.BaseTag) != tag || got.State != apigen.ChangedCoverageStateNothingUncovered {
			t.Fatalf("%v %+v, want the base %s", err, got, base)
		}
	}
	check(false, then, *one.Version)
	now := gh.PushFiles(repo, "main", "elsewhere.txt")
	if err := s.BranchMoved(ctx, repo, "main"); err != nil {
		t.Fatal(err)
	}
	s.FoldOwed(ctx)
	if w := get(t, s, v.ID); *w.MergedSha == *v.MergedSha {
		t.Fatal("it did not fold again")
	}
	check(true, then, *one.Version)
	storeReport(t, env, v, *get(t, s, v.ID).MergedSha, covered("a.go", []int64{4, 4}))
	check(false, now, "")
}
