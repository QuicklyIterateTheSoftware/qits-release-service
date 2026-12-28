package requests_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/parity"
	"qits.wohlben.eu/qits-release-service/internal/projects"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// fakeWork files tickets as qits-900, qits-901, …; fail makes the next
// call fail.
type fakeWork struct {
	mu      sync.Mutex
	tickets []projects.Ticket
	fail    bool
}

func (w *fakeWork) CreateTicket(_ context.Context, t projects.Ticket) (string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.fail {
		w.fail = false
		return "", errors.New("projects: 503")
	}
	w.tickets = append(w.tickets, t)
	return fmt.Sprintf("qits-%d", 899+len(w.tickets)), nil
}

func (w *fakeWork) Comment(context.Context, string, string) error { return nil }

const (
	cliRepo      = "r2"
	cliRelease   = "archetype: cli\ncontracts:\n  mirror:\n    repository: qits-ci-service\n    excluded:\n      qits-x-service:\n        getA: \"a reason\"\n"
	parityPerson = "the-owner"
)

var person = requests.Caller{Principal: parityPerson, Roles: []string{"qits:admin"}}

// released stores a report for the request's fold and releases it as
// version, tagged ago before now.
func released(t *testing.T, env *testkit.Env, r requests.View, version string, ago time.Duration, report parity.Report) {
	t.Helper()
	q := store.Open(env.Deps.DB)
	b, _ := json.Marshal(report)
	if err := q.PutReport(ctx, store.PutReportParams{RequestID: r.ID, Sha: *r.MergedSha, Kind: parity.ReportKind, RepoID: r.RepoID, Payload: b, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	rel, err := q.InsertRelease(ctx, store.InsertReleaseParams{RequestID: r.ID, FoldSha: *r.MergedSha, Mode: requests.ModeReal, Stage: "FINALIZED",
		Version: version, Tag: version, Plan: []byte(`{}`), CreatedAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.Deps.DB.Exec(ctx, `update release_release set tagged_at = $2 where id = $1`, rel.ID, time.Now().Add(-ago)); err != nil {
		t.Fatal(err)
	}
	if _, err := env.Deps.DB.Exec(ctx, `update release_request set state = 'FINALIZED', version = $2 where id = $1`, r.ID, version); err != nil {
		t.Fatal(err)
	}
}

// paritySetup is the project with qits-ci-service (r1), whose newest
// release makes getRun and listRuns, which qits-platform-access-monorepo
// (r2, its mirror) does not make.
func paritySetup(t *testing.T) (*testkit.Env, *requests.Service, *testkit.Githost, *fakeWork) {
	env, s, gh := setup(t)
	gh.AddRepository(testkit.Repo{ID: cliRepo, ProjectID: "p1", ProjectSlug: "qits", Name: "qits-platform-access-monorepo", ShortSlug: "plam", Archetype: "CLI"})
	gh.SetFile(cliRepo, parity.ReleasePath, cliRelease)
	work := &fakeWork{}
	s.Work = work
	s.Releases = githost.New(gh.URL, testkit.Tokens("service-bearer"))
	getRun := entry("getRun", apigen.ParityStatusUnmatched.String())
	getRun.Introduction = &parity.Introduction{Sha: strings.Repeat("a", 40), ShortSha: "aaaaaaa", Subject: "feat(qits-77): runs", Tickets: []string{"qits-77"}}
	r := open(t, s, branch(gh, "ticket/qits-1")).Request
	released(t, env, r, "1.0.0", time.Minute, parity.Report{Repository: "qits-ci-service", Counterpart: "qits-platform-access-monorepo",
		CounterpartAt: "release 9", Entries: []parity.Entry{getRun, entry("listRuns", apigen.ParityStatusUnmatched.String())}})
	return env, s, gh, work
}

func ref(op string) requests.ParityEntryRef {
	return requests.ParityEntryRef{Provider: "qits-ci-service", OperationID: op, MadeBy: "qits-ci-service"}
}

func entryOf(t *testing.T, s *requests.Service, op string) apigen.ParityEntryViewDto {
	t.Helper()
	v, err := s.ProjectParity(ctx, "qits", "", false)
	if err != nil {
		t.Fatal(err)
	}
	for _, rp := range v.Repositories {
		for _, e := range rp.Entries {
			if e.OperationID == op {
				return e
			}
		}
	}
	t.Fatalf("no entry %s in %+v", op, v)
	return apigen.ParityEntryViewDto{}
}

// Add and remove each file one ticket per entry, linked to the commit and
// ticket that introduced the operation; asking again answers the ticket
// filed, and a failed filing leaves nothing behind (qits-3721).
func TestParityTickets(t *testing.T) {
	_, s, _, work := paritySetup(t)
	if e := entryOf(t, s, "getRun"); e.Actions.Add != nil || e.Actions.Remove != nil || e.Actions.Ignore != nil {
		t.Fatalf("actions before any: %+v", e.Actions)
	}
	a, err := s.FileParityTicket(ctx, "qits", ref("getRun"), apigen.ParityActionDtoKindAdd.String(), person)
	if err != nil || !a.Created || a.Ticket == nil || *a.Ticket != "qits-900" || a.State.String() != "done" || a.Actor != parityPerson {
		t.Fatalf("%+v %v", a, err)
	}
	tk := work.tickets[0]
	if tk.Project != "p1" || tk.TicketType != "IMPROVEMENT" || tk.Archetype != "TICKET" ||
		tk.Title != "Make qits-ci-service getRun in qits-platform-access-monorepo (feature parity)" ||
		!strings.Contains(tk.Description, "aaaaaaa") || !strings.Contains(tk.Description, "qits-77") || !strings.Contains(tk.Description, "1.0.0") {
		t.Fatalf("%+v", tk)
	}
	again, err := s.FileParityTicket(ctx, "qits", ref("getRun"), apigen.ParityActionDtoKindAdd.String(), person)
	if err != nil || again.Created || *again.Ticket != "qits-900" || len(work.tickets) != 1 {
		t.Fatalf("again: %+v %v (%d tickets)", again, err, len(work.tickets))
	}
	rm, err := s.FileParityTicket(ctx, "qits", ref("getRun"), apigen.ParityActionDtoKindRemove.String(), person)
	if err != nil || !rm.Created || *rm.Ticket != "qits-901" || work.tickets[1].Title != "Stop making qits-ci-service getRun in qits-ci-service (feature parity)" {
		t.Fatalf("%+v %v", rm, err)
	}
	e := entryOf(t, s, "getRun")
	if e.Actions.Add == nil || *e.Actions.Add.Ticket != "qits-900" || e.Actions.Remove == nil || *e.Actions.Remove.Ticket != "qits-901" || e.Actions.Ignore != nil {
		t.Fatalf("%+v", e.Actions)
	}

	// qits-projects fails: 502, and the entry is free for the next try.
	work.fail = true
	_, err = s.FileParityTicket(ctx, "qits", ref("listRuns"), apigen.ParityActionDtoKindAdd.String(), person)
	refusal(t, err, http.StatusBadGateway, "did not file")
	if e := entryOf(t, s, "listRuns"); e.Actions.Add != nil {
		t.Fatalf("a failed filing left %+v", e.Actions.Add)
	}
	if a, err := s.FileParityTicket(ctx, "qits", ref("listRuns"), apigen.ParityActionDtoKindAdd.String(), person); err != nil || !a.Created || *a.Ticket != "qits-902" {
		t.Fatalf("%+v %v", a, err)
	}

	_, err = s.FileParityTicket(ctx, "qits", ref("watchRun"), apigen.ParityActionDtoKindAdd.String(), person)
	refusal(t, err, http.StatusNotFound, "no entry")
	_, err = s.FileParityTicket(ctx, "qits", ref("getRun"), "ignore", person)
	refusal(t, err, http.StatusBadRequest, "kind")
	_, err = s.FileParityTicket(ctx, "another", ref("getRun"), apigen.ParityActionDtoKindAdd.String(), person)
	refusal(t, err, http.StatusNotFound, "no entry")
}

// A pending action holds its entry for ParityClaimTTL; a stale one is
// taken over.
func TestParityClaims(t *testing.T) {
	env, s, _, work := paritySetup(t)
	if _, err := env.Deps.DB.Exec(ctx, `insert into release_parity_action (project_id, provider, operation_id, made_by, kind, state, actor, created_at, updated_at)
		values ('p1', 'qits-ci-service', 'getRun', 'qits-ci-service', 'add', 'pending', 'someone', now(), now())`); err != nil {
		t.Fatal(err)
	}
	_, err := s.FileParityTicket(ctx, "qits", ref("getRun"), apigen.ParityActionDtoKindAdd.String(), person)
	refusal(t, err, http.StatusConflict, "someone is doing")
	if _, err := env.Deps.DB.Exec(ctx, `update release_parity_action set created_at = now() - interval '10 minutes'`); err != nil {
		t.Fatal(err)
	}
	if a, err := s.FileParityTicket(ctx, "qits", ref("getRun"), apigen.ParityActionDtoKindAdd.String(), person); err != nil || !a.Created || a.Actor != parityPerson || len(work.tickets) != 1 {
		t.Fatalf("%+v %v", a, err)
	}
}

// An ignore commits the exclusion into the release.yml of the app that
// lacks the operation, on a maintenance branch off its main, and puts the
// branch on that repository's request; asking again answers the same. The
// entry reads ignored once the lacking app's release reports it so.
func TestParityIgnore(t *testing.T) {
	env, s, gh, _ := paritySetup(t)
	mainBefore := gh.Head(cliRepo, "main")
	_, err := s.IgnoreParityEntry(ctx, "qits", ref("getRun"), " ", person)
	refusal(t, err, http.StatusBadRequest, "reason")

	a, err := s.IgnoreParityEntry(ctx, "qits", ref("getRun"), "the CLI has no runs view", person)
	if err != nil || !a.Created || a.State.String() != "done" {
		t.Fatalf("%+v %v", a, err)
	}
	const br = "maintenance/automations/parity-ignore/qits-ci-service/getRun"
	if *a.Branch != br || a.RepoName == nil || *a.RepoName != "qits-platform-access-monorepo" || a.Request == nil || *a.Request != "plam-rr-1" || *a.Reason != "the CLI has no runs view" {
		t.Fatalf("%+v", a)
	}
	if gh.Head(cliRepo, br) != *a.Commit || gh.Head(cliRepo, "main") != mainBefore {
		t.Fatalf("branch at %s, main at %s", gh.Head(cliRepo, br), gh.Head(cliRepo, "main"))
	}
	if p := gh.Parents(cliRepo, *a.Commit); len(p) != 1 || p[0] != mainBefore {
		t.Fatalf("parents %v", p)
	}
	written := gh.Committed(*a.Commit)[parity.ReleasePath]
	want := strings.Replace(cliRelease, "  mirror:\n    repository: qits-ci-service\n    excluded:\n",
		"  mirror:\n    repository: qits-ci-service\n    excluded:\n      qits-ci-service:\n        getRun: \"the CLI has no runs view\"\n", 1)
	if written != want {
		t.Fatalf("wrote\n%s\nwant\n%s", written, want)
	}
	reqs, err := s.List(ctx, cliRepo, "")
	if err != nil || len(reqs) != 1 || reqs[0].QualifiedID != "plam-rr-1" || !strings.Contains(strings.Join(sources(reqs[0]), ","), br) {
		t.Fatalf("%+v %v", reqs, err)
	}
	again, err := s.IgnoreParityEntry(ctx, "qits", ref("getRun"), "another reason", person)
	if err != nil || again.Created || *again.Commit != *a.Commit || again.RepoName == nil || *again.RepoName != *a.RepoName {
		t.Fatalf("again: %+v %v", again, err)
	}
	if e := entryOf(t, s, "getRun"); e.Status.String() != apigen.ParityStatusUnmatched.String() || e.Actions.Ignore == nil || *e.Actions.Ignore.Request != "plam-rr-1" ||
		e.Actions.Ignore.RepoName == nil || *e.Actions.Ignore.RepoName != *a.RepoName {
		t.Fatalf("before the release: %+v", e)
	}

	// The CLI releases the exclusion: its own report names the entry
	// ignored, and the project's parity reads it so.
	cliReq, err := s.Get(ctx, cliRepo, "plam-rr-1")
	if err != nil {
		t.Fatal(err)
	}
	if cliReq.MergedSha == nil {
		if _, err := env.Deps.DB.Exec(ctx, `update release_request set merged_sha = $2 where id = $1`, cliReq.ID, *a.Commit); err != nil {
			t.Fatal(err)
		}
		cliReq.MergedSha = a.Commit
	}
	ign := entry("getRun", apigen.ParityStatusIgnored.String())
	ign.Reason = "the CLI has no runs view"
	released(t, env, cliReq, "2.0.0", 0, parity.Report{Repository: "qits-platform-access-monorepo", Counterpart: "qits-ci-service", Entries: []parity.Entry{ign}})
	v, err := s.ProjectParity(ctx, "qits", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if i := slices.IndexFunc(v.Repositories, func(rp apigen.RepositoryParityDto) bool { return text(rp.RepoName) == "qits-ci-service" }); i < 0 ||
		v.Repositories[i].Unmatched != 1 || v.Repositories[i].Ignored != 1 {
		t.Fatalf("%+v", v.Repositories)
	}
	if e := entryOf(t, s, "getRun"); e.Status.String() != apigen.ParityStatusIgnored.String() || e.Reason != "the CLI has no runs view" {
		t.Fatalf("after the release: %+v", e)
	}
	// An ignored entry answers its ignore.
	if got, err := s.IgnoreParityEntry(ctx, "qits", ref("getRun"), "x", person); err != nil || got.Created || got.Commit == nil || *got.Commit != *a.Commit || got.RepoName == nil || *got.RepoName != *a.RepoName {
		t.Fatalf("%+v %v", got, err)
	}
}

// An admin agent ignores an entry of any project, and is named (qits-5558).
func TestAnAdminAgentIgnoresAParityEntry(t *testing.T) {
	_, s, _, _ := paritySetup(t)
	a, err := s.IgnoreParityEntry(ctx, "qits", ref("getRun"), "the CLI has no runs view", fox)
	if err != nil || !a.Created || a.Actor != fox.Principal {
		t.Fatalf("%+v %v", a, err)
	}
}

// An ignore the lacking app's release.yml cannot take writes nothing and
// leaves the entry free.
func TestParityIgnoreRefusals(t *testing.T) {
	_, s, gh, _ := paritySetup(t)
	gh.SetFile(cliRepo, parity.ReleasePath, "archetype: cli\n")
	_, err := s.IgnoreParityEntry(ctx, "qits", ref("getRun"), "r", person)
	refusal(t, err, http.StatusConflict, "no contracts.mirror")
	gh.SetFile(cliRepo, parity.ReleasePath, cliRelease+"      qits-ci-service:\n        getRun: \"by hand\"\n")
	_, err = s.IgnoreParityEntry(ctx, "qits", ref("getRun"), "r", person)
	refusal(t, err, http.StatusConflict, "already excludes")
	if e := entryOf(t, s, "getRun"); e.Actions.Ignore != nil {
		t.Fatalf("%+v", e.Actions.Ignore)
	}
	if gh.Head(cliRepo, "maintenance/automations/parity-ignore/qits-ci-service/getRun") != "" {
		t.Fatal("a refused ignore made its branch")
	}
	_, err = s.IgnoreParityEntry(ctx, "qits", ref("nothing"), "r", person)
	refusal(t, err, http.StatusNotFound, "no entry")
}

// openCLI opens a request of qits-platform-access-monorepo for a branch.
func openCLI(t *testing.T, s *requests.Service, gh *testkit.Githost, name string) requests.View {
	t.Helper()
	gh.Push(cliRepo, name)
	a, err := s.Open(ctx, cliRepo, name, "", system)
	if err != nil {
		t.Fatalf("open %s: %v", name, err)
	}
	return a.Request
}

// cliEntry is an operation the CLI makes and qits-ci-service does not.
func cliEntry(op string) parity.Entry {
	return parity.Entry{Provider: "qits-ci-service", OperationID: op, MadeBy: "qits-platform-access-monorepo", LackedBy: "qits-ci-service",
		Status: apigen.ParityStatusUnmatched.String(), Pact: "pacts/qits-platform-access-monorepo_qits-ci-service.json"}
}

func unmatchedOf(t *testing.T, s *requests.Service, repository string) []string {
	t.Helper()
	v, err := s.ProjectParity(ctx, "qits", "", false)
	if err != nil {
		t.Fatal(err)
	}
	for _, rp := range v.Repositories {
		if text(rp.RepoName) != repository {
			continue
		}
		var ops []string
		for _, e := range rp.Entries {
			if e.Status.String() == apigen.ParityStatusUnmatched.String() {
				ops = append(ops, e.OperationID)
			}
		}
		if len(ops) != int(rp.Unmatched) || len(rp.Entries) != int(rp.Unmatched+rp.Ignored) {
			t.Fatalf("counts %+v", rp)
		}
		return ops
	}
	t.Fatalf("no repository %s in %+v", repository, v)
	return nil
}

// Two apps that release the same new operation minutes apart each report
// it against the other's previous release; the project's parity matches
// it from the other's newest report, while a one-sided operation stays
// unmatched (qits-3721).
func TestProjectParityMatchesWhatBothNewestReleasesMake(t *testing.T) {
	env, s, gh, _ := paritySetup(t)
	ignored := entry("listRuns", apigen.ParityStatusIgnored.String())
	ignored.Reason = "the CLI lists no runs"

	// The app releases newOp against the CLI's 1.9.0; the CLI releases
	// newOp against the app's 1.0.0, a minute later.
	r := open(t, s, branch(gh, "ticket/qits-2")).Request
	released(t, env, r, "1.1.0", 30*time.Second, parity.Report{Repository: "qits-ci-service", Counterpart: "qits-platform-access-monorepo",
		CounterpartAt: "release 1.9.0", Entries: []parity.Entry{entry("getRun", apigen.ParityStatusUnmatched.String()), ignored, entry("newOp", apigen.ParityStatusUnmatched.String()),
			entry("watchRun", apigen.ParityStatusUnmatched.String())}})
	c := openCLI(t, s, gh, "ticket/qits-3")
	released(t, env, c, "2.0.0", 20*time.Second, parity.Report{Repository: "qits-platform-access-monorepo", Counterpart: "qits-ci-service",
		CounterpartAt: "release 1.0.0", Entries: []parity.Entry{entry("getRun", apigen.ParityStatusUnmatched.String()), ignored, cliEntry("newOp"), cliEntry("cliOnly")}})

	if got := unmatchedOf(t, s, "qits-ci-service"); strings.Join(got, ",") != "getRun,watchRun" {
		t.Fatalf("the app's unmatched: %v", got)
	}
	if got := unmatchedOf(t, s, "qits-platform-access-monorepo"); strings.Join(got, ",") != "cliOnly" {
		t.Fatalf("the CLI's unmatched: %v", got)
	}
	// An ignored entry stays as it is.
	if e := entryOf(t, s, "listRuns"); e.Status.String() != apigen.ParityStatusIgnored.String() || e.Reason != "the CLI lists no runs" {
		t.Fatalf("%+v", e)
	}
	// A matched entry offers no action.
	_, err := s.FileParityTicket(ctx, "qits", ref("newOp"), apigen.ParityActionDtoKindAdd.String(), person)
	refusal(t, err, http.StatusNotFound, "no entry")

	// The CLI releases watchRun against the app's newest release: its
	// report finds it matching and no longer names it, so the app's older
	// report is overruled; getRun, which it still names, stays.
	c2 := openCLI(t, s, gh, "ticket/qits-4")
	released(t, env, c2, "2.1.0", 10*time.Second, parity.Report{Repository: "qits-platform-access-monorepo", Counterpart: "qits-ci-service",
		CounterpartAt: "release 1.1.0", Entries: []parity.Entry{entry("getRun", apigen.ParityStatusUnmatched.String()), ignored, cliEntry("cliOnly")}})
	if got := unmatchedOf(t, s, "qits-ci-service"); strings.Join(got, ",") != "getRun" {
		t.Fatalf("the app's unmatched after the CLI's 2.1.0: %v", got)
	}
	if got := unmatchedOf(t, s, "qits-platform-access-monorepo"); strings.Join(got, ",") != "cliOnly" {
		t.Fatalf("the CLI's unmatched after its 2.1.0: %v", got)
	}
}
