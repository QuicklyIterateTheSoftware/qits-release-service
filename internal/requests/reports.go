package requests

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/enum"
	"qits.wohlben.eu/qits-release-service/internal/parity"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// The reports a request's fold submitted (qits-3721), as the API answers
// them. The first and only kind is the pact parity report. A report is
// information: it never gates the request.

// ReportsView is a request's reports at its current fold.
type ReportsView = apigen.ReleaseRequestReportsDto

// Reports answers the reports of the request's current fold.
func (s *Service) Reports(ctx context.Context, repoID, ref string) (ReportsView, error) {
	q := s.queries()
	r, err := resolve(ctx, q, repoID, ref)
	if err != nil {
		return ReportsView{}, err
	}
	out := ReportsView{Sha: r.MergedSha, Parity: nil}
	if r.MergedSha == nil {
		return out, nil
	}
	row, err := q.GetReport(ctx, store.GetReportParams{RequestID: r.ID, Sha: *r.MergedSha, Kind: parity.ReportKind})
	if errors.Is(err, pgx.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	var report parity.Report
	if err := json.Unmarshal(row.Payload, &report); err != nil {
		return out, err
	}
	view := apigen.ParityReportDto{Repository: report.Repository, Counterpart: report.Counterpart, CounterpartAt: report.CounterpartAt,
		Entries: []apigen.ParityEntryDto{}, Failures: report.Failures, Added: []apigen.ParityEntryDto{}, Closed: []apigen.ParityClosedEntryDto{},
		Unmatched: 0, Ignored: 0, Main: nil}
	for _, e := range report.Entries {
		view.Entries = append(view.Entries, parityEntryDto(e))
	}
	view.Unmatched, view.Ignored = parityCounts(report)
	main, err := q.GetReleasedReport(ctx, store.GetReleasedReportParams{RepoID: r.RepoID, Kind: parity.ReportKind, NotRequest: r.ID})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return out, err
	default:
		var base parity.Report
		if err := json.Unmarshal(main.Payload, &base); err != nil {
			return out, err
		}
		n, _ := parityCounts(base)
		view.Main = &apigen.ParityBaselineDto{Version: main.Version, Sha: main.Sha, Unmatched: n}
		view.Added, view.Closed = delta(base, report)
	}
	out.Parity = &view
	return out, nil
}

// parityCounts are a report's unmatched and ignored entries.
func parityCounts(r parity.Report) (unmatched, ignored int32) {
	for _, e := range r.Entries {
		if e.Status == apigen.ParityStatusUnmatched.String() {
			unmatched++
		} else {
			ignored++
		}
	}
	return unmatched, ignored
}

// delta is what now adds to base's unmatched entries, and which of them it
// closes, each in now's and base's order.
func delta(base, now parity.Report) (added []apigen.ParityEntryDto, closed []apigen.ParityClosedEntryDto) {
	added, closed = []apigen.ParityEntryDto{}, []apigen.ParityClosedEntryDto{}
	was, is := map[string]parity.Entry{}, map[string]parity.Entry{}
	for _, e := range base.Entries {
		was[e.Key()] = e
	}
	for _, e := range now.Entries {
		is[e.Key()] = e
		if b, ok := was[e.Key()]; e.Status == apigen.ParityStatusUnmatched.String() && (!ok || b.Status != apigen.ParityStatusUnmatched.String()) {
			added = append(added, parityEntryDto(e))
		}
	}
	for _, e := range base.Entries {
		if e.Status != apigen.ParityStatusUnmatched.String() {
			continue
		}
		switch n, ok := is[e.Key()]; {
		case !ok:
			closed = append(closed, closedEntry(e, apigen.ParityClosedEntryDtoNowMatched))
		case n.Status == apigen.ParityStatusIgnored.String():
			closed = append(closed, closedEntry(e, apigen.ParityClosedEntryDtoNowIgnored))
		}
	}
	return added, closed
}

// parityEntryDto is an entry as the API answers it.
func parityEntryDto(e parity.Entry) apigen.ParityEntryDto {
	return apigen.ParityEntryDto{Provider: e.Provider, OperationID: e.OperationID, MadeBy: e.MadeBy, LackedBy: e.LackedBy,
		Status: enum.Of(apigen.ParseParityStatus, e.Status), Reason: e.Reason, Pact: e.Pact, Introduction: introductionOf(e)}
}

func introductionOf(e parity.Entry) *apigen.ParityIntroductionDto {
	if e.Introduction == nil {
		return nil
	}
	in := apigen.ParityIntroductionDto(*e.Introduction)
	return &in
}

// closedEntry is an entry of main's report that the fold closes: matched (the
// other side makes it now, or this side no longer does) or ignored (it is
// excluded now).
func closedEntry(e parity.Entry, now apigen.ParityClosedEntryDtoNow) apigen.ParityClosedEntryDto {
	d := parityEntryDto(e)
	return apigen.ParityClosedEntryDto{Provider: d.Provider, OperationID: d.OperationID, MadeBy: d.MadeBy, LackedBy: d.LackedBy,
		Status: d.Status, Reason: d.Reason, Pact: d.Pact, Introduction: d.Introduction, Now: now}
}

// repositoryParity is one repository's parity at its newest release: the
// operations it makes that its counterpart does not (entries, whose
// MadeBy is this repository), each with what was done about it from the
// parity view (qits-3721 actions).
type repositoryParity struct {
	apigen.RepositoryParityDto
	repoID  string // for this service only: the answer has the name
	entries []parityEntryView
}

// parityEntryView is one entry of the project's parity with its actions.
type parityEntryView struct {
	parity.Entry
	actions apigen.ParityActionsDto
}

func (e parityEntryView) answer() apigen.ParityEntryViewDto {
	d := parityEntryDto(e.Entry)
	return apigen.ParityEntryViewDto{Provider: d.Provider, OperationID: d.OperationID, MadeBy: d.MadeBy, LackedBy: d.LackedBy,
		Status: d.Status, Reason: d.Reason, Pact: d.Pact, Introduction: d.Introduction, Actions: e.actions}
}

// ProjectParity answers each repository's parity at its newest release,
// by repository name.
//
// Whether an entry is ignored is the lacking side's to say: its exclusion
// is in its own release.yml. So when the repository that lacks the
// operation has a released report of its own that names the entry, its
// status and reason are taken from there: an ignore reads ignored as soon
// as the lacking app releases the exclusion, not only after the app that
// makes the operation releases again.
//
// Each report was computed against the counterpart's release at the time,
// which need not be the counterpart's newest: two apps that release the
// same new operation minutes apart each read the other's previous release
// and each report it as lacking. So an unmatched entry is checked against
// the lacking app's newest report too: it is matched, and left out, when
// that report lists the operation as made by the lacking app itself, or
// when that report was computed against this app's newest release and
// does not name the entry at all (it found the two sides matching).
// Ignored entries stay as they are.
//
// repository (an id, or a name in any case) keeps one repository; unmatched
// leaves the ignored entries out, and the counts as they are.
func (s *Service) ProjectParity(ctx context.Context, project, repository string, unmatched bool) (apigen.ProjectParityDto, error) {
	repositories, _, err := s.projectParity(ctx, project)
	if err != nil {
		return apigen.ProjectParityDto{}, err
	}
	out := apigen.ProjectParityDto{Repositories: []apigen.RepositoryParityDto{}, Entries: []apigen.ParityEntryViewDto{}}
	for _, r := range repositories {
		if repository != "" && r.repoID != repository && !strings.EqualFold(text(r.RepoName), repository) {
			continue
		}
		r.Entries = []apigen.ParityEntryViewDto{}
		for _, e := range r.entries {
			if !unmatched || e.Status == apigen.ParityStatusUnmatched.String() {
				r.Entries = append(r.Entries, e.answer())
			}
		}
		out.Repositories = append(out.Repositories, r.RepositoryParityDto)
		out.Entries = append(out.Entries, r.Entries...)
	}
	return out, nil
}

// projectParity is ProjectParity, and the project's id ("" when no
// repository of it has a report).
func (s *Service) projectParity(ctx context.Context, project string) ([]repositoryParity, string, error) {
	q := s.queries()
	rows, err := q.ListProjectReleasedReports(ctx, store.ListProjectReleasedReportsParams{Project: project, Kind: parity.ReportKind})
	if err != nil {
		return nil, "", err
	}
	var out []repositoryParity
	reports := make([]parity.Report, len(rows))
	// lacking holds each entry as the report of the side that lacks it
	// reads it.
	lacking := map[string]parity.Entry{}
	// made holds each operation a report lists as made by its own
	// repository, by refKey; version and against are each repository's
	// newest release and the counterpart release its report read
	// ("<counterpart> <version>").
	made := map[string]bool{}
	version, against := map[string]string{}, map[string]string{}
	projectID := ""
	for i, row := range rows {
		if err := json.Unmarshal(row.Payload, &reports[i]); err != nil {
			return out, "", err
		}
		projectID = row.ProjectID
		name := reports[i].Repository
		version[name] = row.Version
		if v, ok := strings.CutPrefix(reports[i].CounterpartAt, "release "); ok && v != "" {
			against[name] = reports[i].Counterpart + " " + v
		}
		for _, e := range reports[i].Entries {
			if e.LackedBy == name {
				lacking[e.Key()] = e
			}
			if e.MadeBy == name {
				made[e.Key()] = true
			}
		}
	}
	// matched is whether the lacking side's newest report says it makes
	// e after all, or compared itself with e's maker's newest release and
	// found nothing lacking.
	matched := func(e parity.Entry) bool {
		if made[refKey(e.Provider, e.OperationID, e.LackedBy)] {
			return true
		}
		_, named := lacking[e.Key()]
		return !named && version[e.MadeBy] != "" && against[e.LackedBy] == e.MadeBy+" "+version[e.MadeBy]
	}
	actions := map[string]*apigen.ParityActionsDto{}
	if projectID != "" {
		done, err := q.ListParityActions(ctx, projectID)
		if err != nil {
			return out, "", err
		}
		for _, d := range done {
			a := d.ReleaseParityAction
			k := refKey(a.Provider, a.OperationID, a.MadeBy)
			if actions[k] == nil {
				actions[k] = &apigen.ParityActionsDto{Add: nil, Remove: nil, Ignore: nil}
			}
			setAction(actions[k], a, d.RepoName)
		}
	}
	for i, row := range rows {
		report := reports[i]
		var rp repositoryParity
		rp.repoID, rp.RepoName, rp.Version, rp.Sha = row.RepoID, row.RepoName, row.Version, row.Sha
		rp.Counterpart, rp.CounterpartAt = report.Counterpart, report.CounterpartAt
		for _, e := range report.Entries {
			if e.MadeBy != report.Repository {
				continue
			}
			if l, ok := lacking[e.Key()]; ok {
				e.Status, e.Reason = l.Status, l.Reason
			}
			if e.Status == apigen.ParityStatusUnmatched.String() && matched(e) {
				continue
			}
			ev := parityEntryView{Entry: e}
			if a := actions[refKey(e.Provider, e.OperationID, e.MadeBy)]; a != nil {
				ev.actions = *a
			}
			rp.entries = append(rp.entries, ev)
			if e.Status == apigen.ParityStatusUnmatched.String() {
				rp.Unmatched++
			} else {
				rp.Ignored++
			}
		}
		out = append(out, rp)
	}
	return out, projectID, nil
}
