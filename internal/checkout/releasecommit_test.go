package checkout_test

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/automations"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/release"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/testkit/gitserver"
)

const packageJSON = "{\n  \"name\": \"x\",\n  \"version\": \"0.0.0\"\n}\n"

// cutting makes r's release row at the fold sha, CUTTING, its plan the
// edits of the fold's package.json; edits overrides them.
func (f *fixture) cutting(r store.ReleaseRequest, sha string, edits []release.Edit) store.ReleaseRelease {
	f.t.Helper()
	if edits == nil {
		content, err := release.Bump([]string{"package.json"}, func(string) ([]byte, error) { return []byte(packageJSON), nil }, relVersion)
		if err != nil {
			f.t.Fatal(err)
		}
		edits = release.Edits(content)
	}
	plan, _ := json.Marshal(release.Plan{Version: relVersion, Tag: relVersion, Edits: edits})
	gv := relGo
	rel, err := f.q.InsertRelease(f.ctx, store.InsertReleaseParams{RequestID: r.ID, FoldSha: sha, Mode: "LIVE", Stage: requests.StageCutting,
		Version: relVersion, GoVersion: &gv, Tag: relVersion, Plan: plan, CreatedAt: time.Now().UTC()})
	if err != nil {
		f.t.Fatal(err)
	}
	return rel
}

// commitUntil asks for the release commit until it is no longer pending.
func (f *fixture) commitUntil(r store.ReleaseRequest, rel store.ReleaseRelease) requests.CommitOutcome {
	f.t.Helper()
	var out requests.CommitOutcome
	f.until("the release commit step ends", func() bool {
		var err error
		if out, err = f.s.CommitRelease(f.ctx, r, rel); err != nil {
			f.t.Fatal(err)
		}
		return out.State != requests.PhasePending
	})
	return out
}

// The release commit is made by a step of its own worktree at the fold,
// in the request's store, and pushed to the fold branch; its token may
// push the fold branch alone, and the volume holds no token afterwards.
func TestTheReleaseCommitIsAStep(t *testing.T) {
	f := newFixture(t)
	f.sys.run = true
	gitserver.Git(t, f.repo.Bare(), "config", "http.receivepack", "true")
	r := f.open(requests.Pending)
	sha := f.fold(r, requests.Released, map[string]string{"package.json": packageJSON})
	rel := f.cutting(r, sha, nil)
	if out, _ := f.s.CommitRelease(f.ctx, r, rel); out.State != requests.PhasePending || !strings.Contains(out.Detail, "planned at the fold") {
		t.Fatalf("%+v", out)
	}
	out := f.commitUntil(r, rel)
	if out.State != requests.PhasePassed {
		t.Fatalf("%+v\n%s", out, f.describe())
	}
	head := f.repo.Head(r.FoldBranch)
	if gitserver.Git(t, f.repo.Bare(), "rev-parse", head+"^") != sha ||
		gitserver.Git(t, f.repo.Bare(), "log", "-1", "--format=%s", head) != release.Message(relVersion, r.QualifiedID) {
		t.Fatalf("the fold branch stands at %s", head)
	}
	w := f.worktree(r.ID, apigen.ReleaseWorktreeKindReleaseCommit.String())
	if w.Path != "/workspace/rel/"+relVersion+"-commit" {
		t.Fatalf("%+v", w)
	}
	var refs []any
	for _, a := range f.creds.asked {
		if g, _ := a["gitRefs"].([]string); len(g) > 0 {
			// A push: only ever a ci-run token, never a repo-read one.
			if a["kind"] != checkout.CredentialKind {
				t.Fatalf("a %v token may push %v", a["kind"], g)
			}
			refs = append(refs, g)
		}
	}
	if len(refs) == 0 || !slices.ContainsFunc(refs, func(g any) bool { return slices.Equal(g.([]string), []string{"refs/heads/" + r.FoldBranch}) }) {
		t.Fatalf("the step's token may push %v", refs)
	}
	for _, l := range f.sys.leaseList() {
		if l.Env["QITS_WORKTREE"] == w.Path && (l.Env["QITS_VERSION"] != relVersion || l.Env[automations.EnvReleaseRequest] != r.QualifiedID ||
			!strings.Contains(l.Env[automations.EnvReleaseEdits], "package.json")) {
			t.Fatalf("the step was told %v", l.Env)
		}
	}
	if f.creds.liveCount() != 0 {
		t.Fatal("a token lives on")
	}
	noToken(t, f.sys.volume)
	// Asked again, it answers the same without running anything again.
	n := len(f.sys.leaseList())
	if again, _ := f.s.CommitRelease(f.ctx, r, rel); again.State != requests.PhasePassed || len(f.sys.leaseList()) != n {
		t.Fatalf("%+v", again)
	}
}

// A step that fails fails the commit with its log's last lines and leaves
// its worktree: asked again, the step runs anew. A release the step cannot
// commit, or no tools image, fails before anything runs.
func TestAReleaseCommitStepThatFails(t *testing.T) {
	f := newFixture(t)
	f.sys.run = true
	gitserver.Git(t, f.repo.Bare(), "config", "http.receivepack", "true")
	r := f.open(requests.Pending)
	sha := f.fold(r, requests.Released, map[string]string{"package.json": packageJSON})
	rel := f.cutting(r, sha, []release.Edit{{Path: "package.json", Bytes: 1, SHA256: "00"}})
	out := f.commitUntil(r, rel)
	if out.State != requests.PhaseFailed || !strings.Contains(out.Detail, "checkout/release commit failed") ||
		!strings.Contains(out.Detail, "read differently than the plan") || f.repo.Head(r.FoldBranch) != sha {
		t.Fatalf("%+v\n%s", out, f.describe())
	}
	if again, _ := f.s.CommitRelease(f.ctx, r, rel); again.State != requests.PhasePending {
		t.Fatalf("%+v", again)
	}
	// A newer attempt's release took its place: the step is told nothing.
	if _, err := f.s.DB.Exec(f.ctx, "update release_release set version = '2026.1208.2' where id = $1", rel.ID); err != nil {
		t.Fatal(err)
	}
	if out := f.commitUntil(r, rel); out.State != requests.PhaseFailed || !strings.Contains(out.Detail, "is not the request's release 2026.1208.2") {
		t.Fatalf("%+v\n%s", out, f.describe())
	}

	bad := rel
	bad.Version = "x"
	if out, _ := f.s.CommitRelease(f.ctx, r, bad); out.State != requests.PhaseFailed || !strings.Contains(out.Detail, "is no release a step commits") {
		t.Fatalf("%+v", out)
	}
	f.s.ToolsImage = ""
	if out, _ := f.s.CommitRelease(f.ctx, r, rel); out.State != requests.PhaseFailed || !strings.Contains(out.Detail, "no image carries it") {
		t.Fatalf("%+v", out)
	}
}

// A FAILED request whose release is tried again runs its release commit
// step (qits-3966: qlana-rr-49's retry stamped a new version while the
// request stayed FAILED, and its worktree was never planned, so the
// release waited on "The release commit step is planned." for hours). A
// FAILED request that is not retryable plans nothing.
func TestAFailedRetryableRequestRunsItsReleaseCommit(t *testing.T) {
	f := newFixture(t)
	f.sys.run = true
	gitserver.Git(t, f.repo.Bare(), "config", "http.receivepack", "true")

	stuck := f.open(requests.Pending)
	stuckSha := f.fold(stuck, requests.Failed, map[string]string{"package.json": packageJSON})
	stuckRel := f.cutting(stuck, stuckSha, nil)
	for range 20 {
		if out, err := f.s.CommitRelease(f.ctx, stuck, stuckRel); err != nil || out.State != requests.PhasePending {
			t.Fatalf("%+v %v", out, err)
		}
		f.pass()
	}
	if steps, _ := f.s.Steps(f.ctx, stuck.ID); len(steps) != 0 {
		t.Fatalf("a FAILED request that is not retryable planned %d steps\n%s", len(steps), f.describe())
	}

	r := f.open(requests.Pending)
	sha := f.fold(r, requests.Failed, map[string]string{"package.json": packageJSON})
	if _, err := f.s.DB.Exec(f.ctx, "update release_request set retryable = true where id = $1", r.ID); err != nil {
		t.Fatal(err)
	}
	r = f.request(r.ID)
	rel := f.cutting(r, sha, nil)
	if out := f.commitUntil(r, rel); out.State != requests.PhasePassed {
		t.Fatalf("%+v\n%s", out, f.describe())
	}
	if head := f.repo.Head(r.FoldBranch); gitserver.Git(t, f.repo.Bare(), "rev-parse", head+"^") != sha {
		t.Fatalf("the fold branch stands at %s", head)
	}
}
