package contracts_test

import (
	"context"
	"encoding/json"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/parity"
	"qits.wohlben.eu/qits-release-service/internal/projects"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// The provider states of the parity report and the parity view
// (qits-3721), as qits-landing-app's release request page and Feature
// parity route and the qits CLI read and act on them. The project's two
// mirrored apps are contract-suite-app (the repository of states_test.go)
// and contract-suite-cli, each released with its parity report; the app
// has an open request whose fold adds one unmatched entry and closes
// another. Every entry carries every field: the reason (empty while
// unmatched) and the commit and ticket that introduced it, so a consumer
// kit binds each field of every element.
//
// The rows are what the service stores, written straight into its tables
// at fixed ids. The actions' outside calls are stubbed as the other states
// stub their peers: qits-projects' ticket filing in process
// (parityWork), the githost on the wire (testkit.Githost), and the ignore's
// release request opens through the service's own Open.

// The states, by name.
const (
	// getProjectParity, getReleaseRequestReports, a new ticket (201) and a
	// new ignore (201).
	stateParity = "a project whose mirrored apps released parity reports"
	// The add ticket of an entry asked again: the one filed (200).
	stateParityTicketed = "a parity entry whose add ticket is filed"
	// An ignore of an entry the lacking app's release already excludes,
	// with no ignore of the parity view's own (409).
	stateParityIgnored = "a parity entry its lacking app already ignores"
	// An ignore asked by an ordinary agent, which only an admin may ask (403).
	stateParityAgent = "a parity entry an agent asks to ignore"
	// A request whose fold ran before reports existed: parity null.
	stateNoParity = "a release request whose fold has no parity report"
)

const (
	cliRepoID    = "00000000-0000-4000-8000-000000000005"
	cliRepoName  = "contract-suite-cli"
	cliShortSlug = "csc"

	// The two apps' released requests and the app's open one.
	appReleasedID = "00000000-0000-4000-8000-000000000041"
	cliReleasedID = "00000000-0000-4000-8000-000000000042"
	appOpenID     = "00000000-0000-4000-8000-000000000043"

	appReleasedSHA = "c0ffee00c0ffee00c0ffee00c0ffee00c0ffee01"
	cliReleasedSHA = "c0ffee00c0ffee00c0ffee00c0ffee00c0ffee02"

	appVersion = "2026.1209.104500"
	cliVersion = "2026.1208.170000"
	// The app's release the CLI's report read, before appVersion.
	appEarlierVersion = "2026.1208.120000"

	// The ticket the stub files, and the one filed before.
	filedTicket = "qits-900"
	newTicket   = "qits-901"
)

// The entries the states' reports hold.
var (
	// The app makes it, the CLI does not: unmatched everywhere.
	entryMemory = parityEntry("qits-observability-goservice", "getMemoryReport", repoName, cliRepoName, "",
		"4539b547c1d2e3f40516273849a0b1c2d3e4f501", "feat(qits-3830): Observability › Memory: the memory report page", "qits-3830")
	// The app makes it, the CLI excludes it.
	entryDaemons = parityEntry("qits-artifacts-goservice", "listDaemonVersions", repoName, cliRepoName,
		"the qits CLI has no command for the daemon versions yet",
		"c7310f16d1d2e3f40516273849a0b1c2d3e4f502", "chore(qits-3560): the artifacts page lists the daemon versions", "qits-3560")
	// The CLI makes it, the app excludes it.
	entryApk = parityEntry("qits-artifacts-goservice", "getApk", cliRepoName, repoName,
		"the landing offers no APK download",
		"d13fe522a1d2e3f40516273849a0b1c2d3e4f503", "feat(qits-2397): qits artifacts apk download", "qits-2397")
	// The CLI makes it, the app does not.
	entryDossier = parityEntry("qits-projects-goservice", "getWorkDossierPage", cliRepoName, repoName, "",
		"e24a0b11c1d2e3f40516273849a0b1c2d3e4f504", "feat(qits-3700): qits work dossier get", "qits-3700")
	// Unmatched at the app's release, gone at the open fold: closed.
	entryThreads = parityEntry("qits-release-service", "listReleaseRequestThreads", repoName, cliRepoName, "",
		"f35b1c22d1d2e3f40516273849a0b1c2d3e4f505", "feat(qits-3639): the release request page lists its review threads", "qits-3639")
	// New at the open fold: added.
	entryReports = parityEntry("qits-release-service", "getReleaseRequestReports", repoName, cliRepoName, "",
		"a46c2d33e1d2e3f40516273849a0b1c2d3e4f506", "feat(qits-3721): the release request page shows its parity report", "qits-3721")
)

// parityEntry is an entry with its introduction; an empty reason leaves it
// unmatched.
func parityEntry(provider, operation, madeBy, lackedBy, reason, sha, subject, ticket string) parity.Entry {
	e := parity.Entry{Provider: provider, OperationID: operation, MadeBy: madeBy, LackedBy: lackedBy, Status: apigen.ParityStatusUnmatched.String(),
		Reason: reason, Pact: parity.PactPath(madeBy, provider),
		Introduction: &parity.Introduction{Sha: sha, ShortSha: sha[:9], Subject: subject, Author: "A Person",
			Date: "2026-12-01T10:00:00Z", Tickets: []string{ticket}}}
	if reason != "" {
		e.Status = apigen.ParityStatusIgnored.String()
	}
	return e
}

// cliRelease is the CLI's release.yml: its mirror of the app, excluding
// entryDaemons.
const cliRelease = "archetype: cli\n" +
	"contracts:\n" +
	"  mirror:\n" +
	"    repository: " + repoName + "\n" +
	"    excluded:\n" +
	"      qits-artifacts-goservice:\n" +
	"        listDaemonVersions: \"the qits CLI has no command for the daemon versions yet\"\n"

// parityWork is qits-projects' ticket filing: every ticket is newTicket.
type parityWork struct{}

func (parityWork) CreateTicket(context.Context, projects.Ticket) (string, error) {
	return newTicket, nil
}
func (parityWork) Comment(context.Context, string, string) error { return nil }

func (s *states) parityStates() map[string]func() params {
	p := params{"projectId": projectID, "repoId": repoID, "requestId": appOpenID, "cliRepoId": cliRepoID}
	return map[string]func() params{
		stateParity: func() params {
			s.parityProject()
			return p
		},
		stateParityTicketed: func() params {
			s.parityProject()
			return p
		},
		stateParityIgnored: func() params {
			s.parityProject()
			return p
		},
		stateParityAgent: func() params {
			s.parityProject()
			s.caller = "Bearer " + s.env.Idp.MintWith(s.t, map[string]any{"preferred_username": "an-agent", "project": projectID}, "qits:agent")
			return p
		},
		stateNoParity: func() params {
			s.insertRequest(folded(requests.Folded, ptr("Building "+foldSHA[:10]+".")))
			return params{"projectId": projectID, "repoId": repoID, "requestId": requestID}
		},
	}
}

// parityProject is the project with both apps released, each with its
// report, the app's open request with the report of its fold, and the add
// ticket of entryMemory filed from the parity view. The githost holds both
// repositories, the CLI's release.yml among its files, so an ignore
// commits there and opens the CLI's request.
func (s *states) parityProject() {
	s.repository(shortSlug)
	s.env.Githost.AddRepository(testkit.Repo{ID: cliRepoID, ProjectID: projectID, ProjectSlug: projectSlug, Name: cliRepoName,
		ShortSlug: cliShortSlug, Archetype: "CLI"})
	s.env.Githost.SetFile(cliRepoID, parity.ReleasePath, cliRelease)
	s.env.Deps.Requests.Work = parityWork{}
	s.env.Deps.Requests.Releases = githost.New(s.env.Githost.URL, testkit.Tokens("service-bearer"))

	day := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	minutes := func(n int) time.Time { return day.Add(time.Duration(n) * time.Minute) }
	app := repoRow{id: repoID, name: repoName, slug: shortSlug}
	cli := repoRow{id: cliRepoID, name: cliRepoName, slug: cliShortSlug}

	s.insertRequestOf(cli, request{id: cliReleasedID, qualifiedID: cliShortSlug + "-rr-1", number: 1, state: requests.Finalized,
		mergedSHA: ptr(cliReleasedSHA), version: ptr(cliVersion), created: minutes(-120), updated: minutes(-60)})
	s.releasedAt(cliReleasedID, cliReleasedSHA, cliVersion, cliRepoName, minutes(-90))
	s.report(cliReleasedID, cliReleasedSHA, cliRepoID, parity.Report{Repository: cliRepoName, Counterpart: repoName,
		CounterpartAt: "release " + appEarlierVersion,
		Entries:       []parity.Entry{entryApk, entryDaemons, entryMemory, entryDossier, entryThreads}}, minutes(-100))

	s.insertRequestOf(app, request{id: appReleasedID, qualifiedID: shortSlug + "-rr-1", number: 1, state: requests.Finalized,
		mergedSHA: ptr(appReleasedSHA), version: ptr(appVersion), created: minutes(-30), updated: minutes(20)})
	s.releasedAt(appReleasedID, appReleasedSHA, appVersion, repoName, minutes(0))
	s.report(appReleasedID, appReleasedSHA, repoID, parity.Report{Repository: repoName, Counterpart: cliRepoName,
		CounterpartAt: "release " + cliVersion,
		Entries:       []parity.Entry{entryApk, entryDaemons, entryMemory, entryDossier, entryThreads}}, minutes(-10))

	s.insertRequestOf(app, request{id: appOpenID, qualifiedID: shortSlug + "-rr-2", number: 2, state: requests.Folded,
		mergedSHA: ptr(foldSHA), detail: ptr("Building " + foldSHA[:10] + "."), created: minutes(60), updated: minutes(65)})
	s.report(appOpenID, foldSHA, repoID, parity.Report{Repository: repoName, Counterpart: cliRepoName,
		CounterpartAt: "release " + cliVersion,
		Entries:       []parity.Entry{entryApk, entryDaemons, entryMemory, entryDossier, entryReports}}, minutes(70))

	s.exec(`insert into release_parity_action (project_id, provider, operation_id, made_by, kind, state, ticket, actor, created_at, updated_at)
		values ($1, $2, $3, $4, $5, 'done', $6, $7, $8, $8)`,
		projectID, entryMemory.Provider, entryMemory.OperationID, entryMemory.MadeBy, apigen.ParityActionDtoKindAdd.String(), filedTicket, person, minutes(30))
}

// releasedAt stores the real release of a request, tagged at tagged and
// finalized ten minutes later.
func (s *states) releasedAt(requestID, sha, version, application string, tagged time.Time) {
	s.exec(`insert into release_release (request_id, fold_sha, mode, stage, version, tag, plan, attempts, release_sha, tagged_at,
		publish_state, deploy_state, merged_sha, merged_at, application, created_at, updated_at)
		values ($1, $2, $3, $4, $5, $5, '{}', 1, $6, $7, $8, $8, $6, $9, $10, $11, $9)`,
		requestID, sha, requests.ModeReal, requests.StageFinalized, version, mainSHA, tagged, requests.PhasePassed,
		tagged.Add(10*time.Minute), application, tagged.Add(-5*time.Minute))
}

// report stores a fold's parity report, as the checkout stores it.
func (s *states) report(requestID, sha, repo string, r parity.Report, at time.Time) {
	b, err := json.Marshal(r)
	if err != nil {
		s.t.Fatal(err)
	}
	s.exec(`insert into release_request_report (request_id, sha, kind, repo_id, payload, created_at) values ($1, $2, $3, $4, $5, $6)`,
		requestID, sha, parity.ReportKind, repo, b, at)
}
