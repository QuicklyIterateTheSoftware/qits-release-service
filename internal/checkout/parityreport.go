package checkout

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/parity"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/tool"
)

// ReportParity is the kind of the pact parity check's report in
// release_request_report (qits-3721).
const ReportParity = parity.ReportKind

// Introducer names which commit added each operation of a pact file
// (the githost's findIntroductions). *githost.Client is one; a Githost
// that is not stores the parity report unattributed.
type Introducer interface {
	Introductions(ctx context.Context, repoID, rev, path string) (githost.Introductions, error)
}

// attributeBudget bounds the githost reads that cover one report, and those
// that attribute it: the report is stored when a step ends, and never waits
// longer for either.
const attributeBudget = 20 * time.Second

// keepParityReport stores the report the pact parity check printed in
// log, the step's whole log, at the step's fold commit, without what the
// CLI makes from a spec (coverParity) and each entry with the commit that
// added it (attributeParity). A step that printed none
// (it declares no mirror, it could not read the fold, or the release
// tools predate the report) stores nothing; a report that cannot be
// stored is logged and lost. Neither changes the step's verdict.
func (s *Service) keepParityReport(ctx context.Context, r store.ReleaseRequest, run store.ReleaseStepRun, log string) {
	if log == "" {
		return
	}
	report, ok := parity.ParseReport(tool.BoundLines(log, text(run.Nonce)))
	if !ok {
		return
	}
	s.coverParity(ctx, r, run.Sha, &report)
	s.attributeParity(ctx, r, run.Sha, &report)
	payload, err := json.Marshal(report)
	if err == nil {
		err = s.queries().PutReport(ctx, store.PutReportParams{RequestID: run.RequestID, Sha: run.Sha, Kind: ReportParity,
			RepoID: r.RepoID, Payload: payload, CreatedAt: s.now()})
	}
	if err != nil {
		s.log().Warn("a parity report was not stored", "request", r.QualifiedID, "step run", run.ID, "error", err)
	}
}

// coverParity applies the services' specs and the CLI's list of its
// hand-written commands to the entries the CLI lacks (parity.Cover). The
// CLI's list is read where the check read its pacts: at sha, the fold, when
// the request is the CLI's own, else at the release the check read. A spec is
// read at its service's newest release. What cannot be read leaves its entries
// as they are and is logged; the report is stored either way.
func (s *Service) coverParity(ctx context.Context, r store.ReleaseRequest, sha string, report *parity.Report) {
	providers := report.CLILacks()
	if len(providers) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, attributeBudget)
	defer cancel()
	warn := func(what string, err error) {
		s.log().Warn("a parity report's entries could not be held to "+what, "request", r.QualifiedID, "error", err)
	}
	rows, err := s.Githost.ProjectRepositories(ctx, r.ProjectID)
	if err != nil {
		warn("the specs", err)
		return
	}
	repositories := map[string]string{}
	for _, row := range rows {
		if !row.Archived && row.Name != nil {
			repositories[*row.Name] = row.ID
		}
	}
	src := paritySource{s}

	cli, rev := r.RepoID, sha
	if report.Repository != parity.CLI {
		version, _ := strings.CutPrefix(report.CounterpartAt, "release ")
		cli, rev = repositories[parity.CLI], "refs/tags/"+version
	}
	var handWritten map[string]bool
	if cli != "" {
		list, err := src.File(ctx, cli, rev, parity.CommandsPath)
		if err != nil {
			warn("the CLI's "+parity.CommandsPath, err)
		}
		handWritten = parity.ReadHandWritten(list)
	}

	specs := map[string]map[string]parity.SpecOperation{}
	for _, provider := range providers {
		spec, err := specOf(ctx, src, repositories, provider)
		if err != nil {
			warn("the spec of "+provider, err)
			continue
		}
		specs[provider] = spec
	}
	report.Cover(specs, handWritten)
}

// specOf reads the spec of the live repository that answers for provider, at
// its newest release; nil when there is none. A Go service may answer under
// the name of the Java one it replaced, which its release.yml then declares.
func specOf(ctx context.Context, src paritySource, repositories map[string]string, provider string) (map[string]parity.SpecOperation, error) {
	name := provider
	if repositories[name] == "" {
		at := strings.LastIndex(provider, "-") + 1
		name = provider[:at] + "go" + provider[at:]
	}
	repoID := repositories[name]
	if repoID == "" {
		return nil, nil
	}
	tags, err := src.Tags(ctx, repoID)
	if err != nil {
		return nil, err
	}
	version := parity.Newest(tags)
	if version == "" {
		return nil, nil
	}
	rev := "refs/tags/" + version
	if name != provider {
		release, err := src.File(ctx, repoID, rev, dsl.ReleasePath)
		if err != nil {
			return nil, err
		}
		facts, err := dsl.ReadRelease(release)
		if err != nil {
			return nil, err
		}
		if facts.Provider != provider && !slices.Contains(facts.FormerProviders, provider) {
			return nil, nil
		}
	}
	raw, err := src.File(ctx, repoID, rev, parity.SpecPath)
	if err != nil || raw == nil {
		return nil, err
	}
	return parity.ReadSpec(raw)
}

// attributeParity names, for each entry of report, the commit that added
// its interaction to its pact file, and that commit's tickets: one
// githost read per pact file, of the side that makes the operation where
// the check read it. The request's own repository is read at sha, the
// fold; the counterpart at the release the check read it at
// (CounterpartAt "release <v>"). A read that fails leaves its entries
// unattributed and is logged; the report is stored either way.
func (s *Service) attributeParity(ctx context.Context, r store.ReleaseRequest, sha string, report *parity.Report) {
	in, ok := s.Githost.(Introducer)
	if !ok || len(report.Entries) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, attributeBudget)
	defer cancel()
	var counterpartID string
	for _, pact := range report.Pacts() {
		var repoID, rev string
		switch pact.MadeBy {
		case report.Repository:
			repoID, rev = r.RepoID, sha
		case report.Counterpart:
			version, released := strings.CutPrefix(report.CounterpartAt, "release ")
			if !released || version == "" {
				continue
			}
			if counterpartID == "" {
				counterpartID = s.repositoryNamed(ctx, r, report.Counterpart)
			}
			repoID, rev = counterpartID, "refs/tags/"+version
		}
		if repoID == "" {
			continue
		}
		got, err := in.Introductions(ctx, repoID, rev, pact.Pact)
		if err != nil {
			s.log().Warn("a parity report's entries could not be attributed", "request", r.QualifiedID,
				"repository", pact.MadeBy, "pact", pact.Pact, "rev", rev, "error", err)
			continue
		}
		byOperation := make(map[string]parity.Introduction, len(got.Introductions))
		for _, i := range got.Introductions {
			byOperation[i.OperationID] = parity.Introduction{Sha: i.Hash, ShortSha: i.ShortHash, Subject: i.Subject,
				Author: i.AuthorName, Date: i.Date, Tickets: i.QualifiedIDs}
		}
		report.Attribute(pact, byOperation)
	}
}

// repositoryNamed is the githost id of the live repository of r's project
// named name; "" when there is none or the githost does not answer.
func (s *Service) repositoryNamed(ctx context.Context, r store.ReleaseRequest, name string) string {
	rows, err := s.Githost.ProjectRepositories(ctx, r.ProjectID)
	if err != nil {
		s.log().Warn("a parity report's counterpart could not be found", "request", r.QualifiedID, "counterpart", name, "error", err)
		return ""
	}
	for _, row := range rows {
		if !row.Archived && row.Name != nil && *row.Name == name {
			return row.ID
		}
	}
	return ""
}
