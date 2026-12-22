package requests

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-release-service/internal/parity"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// The reports a request's fold submitted (qits-3721), as the API answers
// them. The first and only kind is the pact parity report. A report is
// information: it never gates the request.

// ReportsView is a request's reports at its current fold.
type ReportsView struct {
	// Sha is the fold commit the reports are of; null before a fold.
	Sha *string `json:"sha"`
	// Parity is the fold's pact parity report, null when its check printed
	// none (the repository declares no contracts.mirror, or the check did
	// not run at this fold yet).
	Parity *ParityView `json:"parity"`
}

// ParityView is one parity report with what it changes against main.
type ParityView struct {
	parity.Report
	Unmatched int `json:"unmatched"`
	Ignored   int `json:"ignored"`
	// Main is the report of the release the delta is against: the
	// repository's newest release for an open request, and for one that
	// released, the newest release before its own (the one its fold was
	// built on), so its history stays true. Null when no such release has
	// one, and then Added and Closed are empty.
	Main *ParityBaseline `json:"main"`
	// Added are the entries unmatched here and not unmatched at main.
	Added []parity.Entry `json:"added"`
	// Closed are the entries unmatched at main and not unmatched here.
	Closed []ClosedEntry `json:"closed"`
}

// ParityBaseline names the release a delta is against.
type ParityBaseline struct {
	Version   string `json:"version"`
	Sha       string `json:"sha"`
	Unmatched int    `json:"unmatched"`
}

// ClosedEntry is an entry of main's report that this fold closes, and how.
type ClosedEntry struct {
	parity.Entry
	// Now is "matched" (the other side makes it now, or this side no
	// longer does) or "ignored" (it is excluded now).
	Now string `json:"now"`
}

// Reports answers the reports of the request's current fold.
func (s *Service) Reports(ctx context.Context, repoID, ref string) (ReportsView, error) {
	q := s.queries()
	r, err := resolve(ctx, q, repoID, ref)
	if err != nil {
		return ReportsView{}, err
	}
	out := ReportsView{Sha: r.MergedSha}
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
	view := ParityView{Report: report, Added: []parity.Entry{}, Closed: []ClosedEntry{}}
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
		view.Main = &ParityBaseline{Version: main.Version, Sha: main.Sha, Unmatched: n}
		view.Added, view.Closed = delta(base, report)
	}
	out.Parity = &view
	return out, nil
}

// parityCounts are a report's unmatched and ignored entries.
func parityCounts(r parity.Report) (unmatched, ignored int) {
	for _, e := range r.Entries {
		if e.Status == parity.Unmatched {
			unmatched++
		} else {
			ignored++
		}
	}
	return unmatched, ignored
}

// delta is what now adds to base's unmatched entries, and which of them it
// closes, each in now's and base's order.
func delta(base, now parity.Report) (added []parity.Entry, closed []ClosedEntry) {
	added, closed = []parity.Entry{}, []ClosedEntry{}
	was, is := map[string]parity.Entry{}, map[string]parity.Entry{}
	for _, e := range base.Entries {
		was[e.Key()] = e
	}
	for _, e := range now.Entries {
		is[e.Key()] = e
		if b, ok := was[e.Key()]; e.Status == parity.Unmatched && (!ok || b.Status != parity.Unmatched) {
			added = append(added, e)
		}
	}
	for _, e := range base.Entries {
		if e.Status != parity.Unmatched {
			continue
		}
		switch n, ok := is[e.Key()]; {
		case !ok:
			closed = append(closed, ClosedEntry{Entry: e, Now: "matched"})
		case n.Status == parity.Ignored:
			closed = append(closed, ClosedEntry{Entry: e, Now: "ignored"})
		}
	}
	return added, closed
}

// ProjectParityView is the current parity of a project's mirrored
// consumers: each one's report at its newest release.
type ProjectParityView struct {
	Repositories []RepositoryParity `json:"repositories"`
	// Entries are the entries of every repository above in one list.
	Entries []ParityEntryView `json:"entries"`
}

// RepositoryParity is one repository's parity at its newest release: the
// operations it makes that its counterpart does not (Entries, whose
// MadeBy is this repository), each with what was done about it from the
// parity view (qits-3721 actions).
type RepositoryParity struct {
	RepoID        string            `json:"repoId"`
	RepoName      *string           `json:"repoName"`
	Version       string            `json:"version"`
	Sha           string            `json:"sha"`
	Counterpart   string            `json:"counterpart"`
	CounterpartAt string            `json:"counterpartAt"`
	Unmatched     int               `json:"unmatched"`
	Ignored       int               `json:"ignored"`
	Entries       []ParityEntryView `json:"entries"`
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
func (s *Service) ProjectParity(ctx context.Context, project, repository string, unmatched bool) (ProjectParityView, error) {
	v, _, err := s.projectParity(ctx, project)
	if err != nil {
		return v, err
	}
	if repository != "" {
		v.Repositories = slices.DeleteFunc(v.Repositories, func(r RepositoryParity) bool {
			return r.RepoID != repository && !strings.EqualFold(text(r.RepoName), repository)
		})
	}
	if unmatched {
		for i, r := range v.Repositories {
			v.Repositories[i].Entries = slices.DeleteFunc(r.Entries, func(e ParityEntryView) bool { return e.Status != parity.Unmatched })
		}
	}
	v.Entries = []ParityEntryView{}
	for _, r := range v.Repositories {
		v.Entries = append(v.Entries, r.Entries...)
	}
	return v, nil
}

// projectParity is ProjectParity, and the project's id ("" when no
// repository of it has a report).
func (s *Service) projectParity(ctx context.Context, project string) (ProjectParityView, string, error) {
	q := s.queries()
	rows, err := q.ListProjectReleasedReports(ctx, store.ListProjectReleasedReportsParams{Project: project, Kind: parity.ReportKind})
	if err != nil {
		return ProjectParityView{}, "", err
	}
	out := ProjectParityView{Repositories: []RepositoryParity{}}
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
	actions := map[string]*ParityActions{}
	if projectID != "" {
		done, err := q.ListParityActions(ctx, projectID)
		if err != nil {
			return out, "", err
		}
		for _, a := range done {
			k := refKey(a.Provider, a.OperationID, a.MadeBy)
			if actions[k] == nil {
				actions[k] = &ParityActions{}
			}
			actions[k].set(a)
		}
	}
	for i, row := range rows {
		report := reports[i]
		rp := RepositoryParity{RepoID: row.RepoID, RepoName: row.RepoName, Version: row.Version, Sha: row.Sha,
			Counterpart: report.Counterpart, CounterpartAt: report.CounterpartAt, Entries: []ParityEntryView{}}
		for _, e := range report.Entries {
			if e.MadeBy != report.Repository {
				continue
			}
			if l, ok := lacking[e.Key()]; ok {
				e.Status, e.Reason = l.Status, l.Reason
			}
			if e.Status == parity.Unmatched && matched(e) {
				continue
			}
			ev := ParityEntryView{Entry: e}
			if a := actions[refKey(e.Provider, e.OperationID, e.MadeBy)]; a != nil {
				ev.Actions = *a
			}
			rp.Entries = append(rp.Entries, ev)
			if e.Status == parity.Unmatched {
				rp.Unmatched++
			} else {
				rp.Ignored++
			}
		}
		out.Repositories = append(out.Repositories, rp)
	}
	return out, projectID, nil
}
