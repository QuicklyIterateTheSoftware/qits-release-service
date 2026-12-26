package requests

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// The changed lines of a request that no test ran (qits-5227). It is worked
// out at each read, from the report's coverage and the patches of the
// report's own commit, stored nowhere, and no gate reads it.

// The patches are read patchReaders at a time, of at most maxPatches files,
// for at most patchTime. What that leaves out is named in the answer.
const (
	patchReaders = 6
	maxPatches   = 300
)

var patchTime = 10 * time.Second

// ChangedCoverage answers the uncovered lines of the request's report that
// its commit changed against its base.
func (s *Service) ChangedCoverage(ctx context.Context, repoID, ref string) (out apigen.ReleaseRequestChangedCoverageDto, _ error) {
	var r store.ReleaseRequest
	var coverage *apigen.StepReportCoverage
	err := s.readReport(ctx, repoID, ref, func(q *store.Queries, of store.ReleaseRequest, report *apigen.TestReportDto) error {
		r = of
		out = notCompared(report, apigen.ChangedCoverageStateNoReport)
		if report == nil {
			return nil
		}
		if report.PrunedAt != nil {
			out.State = apigen.ChangedCoverageStatePruned
			return nil
		}
		payload, err := reportPayload(ctx, q, r.ID)
		coverage = payload.Coverage
		return err
	})
	if err != nil || out.Report == nil || out.Report.PrunedAt != nil {
		return out, err
	}
	if coverage == nil || len(coverage.Files) == 0 {
		out.State = apigen.ChangedCoverageStateNoCoverage
		return out, nil
	}
	sha := out.Report.Sha
	base, err := s.baseOfReport(ctx, r, sha)
	var changes githost.Changes
	if err == nil {
		out.Base, out.BaseTag = &base.SHA, base.Tag
		changes, err = githost.AllChanges(ctx, s.Githost, r.RepoID, sha, base.SHA)
	}
	if err == nil {
		out.ChangedFiles = int32(max(changes.Total, len(changes.Files)))
		err = s.uncoveredOf(ctx, r, sha, base.SHA, coverage.Files, changes, &out)
	}
	switch {
	case errors.Is(err, githost.ErrNoSuchRev):
		return notCompared(out.Report, apigen.ChangedCoverageStateCommitGone), nil
	case err != nil:
		return out, failed(r, err)
	case len(out.LeftOut) > 0:
		out.State = apigen.ChangedCoverageStateIncomplete
	case len(out.Files) > 0:
		out.State = apigen.ChangedCoverageStateUncovered
	default:
		out.State = apigen.ChangedCoverageStateNothingUncovered
	}
	return out, nil
}

// notCompared is the answer of a report nothing was compared with.
func notCompared(report *apigen.TestReportDto, state apigen.ChangedCoverageState) apigen.ReleaseRequestChangedCoverageDto {
	return apigen.ReleaseRequestChangedCoverageDto{Report: report, State: state, Base: nil, BaseTag: nil, ChangedFiles: 0, MeasuredFiles: 0,
		UncoveredLines: 0, Files: []apigen.ChangedCoverageFileDto{}, LeftOut: []apigen.ChangedCoverageLeftOutDto{}}
}

// baseOfReport is the base of the request's fold sha, which its report was
// made from: baseOf, and for an earlier fold main as that fold took it. Where
// that one names no commit for main, main stood on the last release merged
// before it began.
func (s *Service) baseOfReport(ctx context.Context, r store.ReleaseRequest, sha string) (Base, error) {
	landed, err := s.queries().LandedFold(ctx, store.LandedFoldParams{RequestID: r.ID, Sha: &sha})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return Base{}, err
	}
	var heads []head
	_ = json.Unmarshal(landed.Heads, &heads)
	if r.MergedSha != nil && *r.MergedSha == sha {
		return s.namedBase(ctx, r, heads)
	}
	r.MergedSha = &sha
	for _, h := range heads {
		if h.Branch == r.MainBranch && h.SHA != nil {
			return s.namedBase(ctx, r, heads)
		}
	}
	at, err := s.queries().MainAt(ctx, store.MainAtParams{RepoID: r.RepoID, At: landed.StartedAt})
	if errors.Is(err, pgx.ErrNoRows) {
		return s.namedBase(ctx, r, heads)
	}
	if err != nil {
		return Base{}, err
	}
	return s.name(ctx, r, Base{SHA: at})
}

// uncoveredOf fills out with the uncovered lines of files that changes
// changed, by the patches of sha against base.
func (s *Service) uncoveredOf(ctx context.Context, r store.ReleaseRequest, sha, base string, files []apigen.StepReportCoveredFile, changes githost.Changes, out *apigen.ReleaseRequestChangedCoverageDto) error {
	changed := make(map[string]githost.FileChange, len(changes.Files))
	var links []string
	for _, c := range changes.Files {
		changed[c.Path] = c
		if c.Gitlink() {
			links = append(links, c.Path+"/")
		}
	}
	leave := func(path string, why apigen.ChangedCoverageLeftOutReason) {
		out.LeftOut = append(out.LeftOut, apigen.ChangedCoverageLeftOutDto{Path: path, Reason: why})
	}
	var asked []githost.FileChange
	var of []apigen.StepReportCoveredFile
	for _, f := range files {
		c, ok := changed[f.Path]
		if ok {
			out.MeasuredFiles++
		}
		switch {
		case len(f.Uncovered) == 0:
		case ok && len(asked) == maxPatches:
			leave(f.Path, apigen.ChangedCoverageLeftOutReasonTooManyFiles)
		case ok:
			asked, of = append(asked, c), append(of, f)
		case slices.ContainsFunc(links, func(link string) bool { return strings.HasPrefix(f.Path, link) }):
			leave(f.Path, apigen.ChangedCoverageLeftOutReasonSubmodule)
		case changes.Truncated:
			leave(f.Path, apigen.ChangedCoverageLeftOutReasonChangesCut)
		}
	}
	patches, err := s.patches(ctx, r.RepoID, sha, base, asked)
	if err != nil {
		return err
	}
	for i, p := range patches {
		f := of[i]
		switch {
		case p == nil:
			leave(f.Path, apigen.ChangedCoverageLeftOutReasonTime)
		case p.Truncated:
			leave(f.Path, apigen.ChangedCoverageLeftOutReasonPatchTooLarge)
		default:
			lines := overlap(f.Uncovered, addedLines(p.Diff))
			if len(lines) == 0 {
				continue
			}
			out.Files = append(out.Files, apigen.ChangedCoverageFileDto{Path: f.Path, Lines: f.Lines, Covered: f.Covered, Uncovered: lines})
			for _, l := range lines {
				out.UncoveredLines += l[1] - l[0] + 1
			}
		}
	}
	return nil
}

// patches reads the patch of each file, nil for one patchTime left no time
// for.
func (s *Service) patches(ctx context.Context, repoID, sha, base string, files []githost.FileChange) ([]*githost.FileDiff, error) {
	out := make([]*githost.FileDiff, len(files))
	return out, within(ctx, patchTime, patchReaders, len(files), func(ctx context.Context, i int) error {
		d, err := s.Githost.DiffFrom(ctx, repoID, sha, base, files[i].Path, text(files[i].OldPath))
		if err == nil {
			out[i] = &d
		}
		return err
	})
}

// within calls read for each of the first n numbers, a few at a time, for at
// most limit; the numbers it leaves no time for are no error. The first read
// that fails ends them all.
func within(ctx context.Context, limit time.Duration, readers, n int, read func(ctx context.Context, i int) error) error {
	limited, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	var next atomic.Int64
	var once sync.Once
	var failure error
	var running sync.WaitGroup
	for range min(readers, n) {
		running.Go(func() {
			for limited.Err() == nil {
				i := int(next.Add(1)) - 1
				if i >= n {
					return
				}
				if err := read(limited, i); err != nil && limited.Err() == nil {
					once.Do(func() { failure = err; cancel() })
				}
			}
		})
	}
	running.Wait()
	if failure == nil {
		failure = ctx.Err()
	}
	return failure
}

// addedLines are the lines a unified diff adds or changes, in the new file's
// numbers, as ranges [first, last] in order.
func addedLines(diff string) [][]int64 {
	var out [][]int64
	var at, before, after int
	for line := range strings.SplitSeq(diff, "\n") {
		if before <= 0 && after <= 0 {
			// Outside a hunk: its header says how many lines it has, so that a
			// line that reads like a header is none.
			if h := parseHunks(line); len(h) == 1 {
				at, before, after = h[0].NewStart, h[0].OldLines, h[0].NewLines
			}
			continue
		}
		switch {
		case strings.HasPrefix(line, "+"):
			n := int64(at)
			if last := len(out) - 1; last >= 0 && out[last][1] == n-1 {
				out[last][1] = n
			} else {
				out = append(out, []int64{n, n})
			}
			at, after = at+1, after-1
		case strings.HasPrefix(line, "-"):
			before--
		case strings.HasPrefix(line, `\`):
		default:
			at, before, after = at+1, before-1, after-1
		}
	}
	return out
}

// overlap is what two lists of ranges share; each is in order, without
// overlaps of its own. A range of the report, a, that is no pair counts as
// none: the repository's code may have written it.
func overlap(a, b [][]int64) [][]int64 {
	out := [][]int64{}
	a = slices.DeleteFunc(slices.Clone(a), func(r []int64) bool { return len(r) != 2 })
	for i, j := 0, 0; i < len(a) && j < len(b); {
		if first, last := max(a[i][0], b[j][0]), min(a[i][1], b[j][1]); first <= last {
			out = append(out, []int64{first, last})
		}
		if a[i][1] < b[j][1] {
			i++
		} else {
			j++
		}
	}
	return out
}
