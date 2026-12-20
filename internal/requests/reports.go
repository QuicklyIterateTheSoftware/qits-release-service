package requests

import (
	"context"
	"encoding/json"
	"errors"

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
}

// RepositoryParity is one repository's parity at its newest release: the
// operations it makes that its counterpart does not (Entries, whose
// MadeBy is this repository).
type RepositoryParity struct {
	RepoID        string         `json:"repoId"`
	RepoName      *string        `json:"repoName"`
	Version       string         `json:"version"`
	Sha           string         `json:"sha"`
	Counterpart   string         `json:"counterpart"`
	CounterpartAt string         `json:"counterpartAt"`
	Unmatched     int            `json:"unmatched"`
	Ignored       int            `json:"ignored"`
	Entries       []parity.Entry `json:"entries"`
}

// ProjectParity answers each repository's parity at its newest release,
// by repository name.
func (s *Service) ProjectParity(ctx context.Context, project string) (ProjectParityView, error) {
	rows, err := s.queries().ListProjectReleasedReports(ctx, store.ListProjectReleasedReportsParams{Project: project, Kind: parity.ReportKind})
	if err != nil {
		return ProjectParityView{}, err
	}
	out := ProjectParityView{Repositories: []RepositoryParity{}}
	for _, row := range rows {
		var report parity.Report
		if err := json.Unmarshal(row.Payload, &report); err != nil {
			return out, err
		}
		rp := RepositoryParity{RepoID: row.RepoID, RepoName: row.RepoName, Version: row.Version, Sha: row.Sha,
			Counterpart: report.Counterpart, CounterpartAt: report.CounterpartAt, Entries: []parity.Entry{}}
		for _, e := range report.Entries {
			if e.MadeBy != report.Repository {
				continue
			}
			rp.Entries = append(rp.Entries, e)
			if e.Status == parity.Unmatched {
				rp.Unmatched++
			} else {
				rp.Ignored++
			}
		}
		out.Repositories = append(out.Repositories, rp)
	}
	return out, nil
}
