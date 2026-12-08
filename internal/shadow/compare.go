package shadow

import (
	"context"
	"slices"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/events"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// Side is one flow's request in a pair: its fold, its verdict on that fold
// and how long the verdict took. Every field is null while unknown.
type Side struct {
	ID          *string `json:"id"`
	QualifiedID *string `json:"qualifiedId"`
	State       *string `json:"state"`
	FoldSha     *string `json:"foldSha"`
	// Verdict is GREEN or RED on FoldSha.
	Verdict   *string `json:"verdict"`
	VerdictAt *string `json:"verdictAt"`
	// SecondsToVerdict is the verdict's time minus the fold's time.
	SecondsToVerdict *float64 `json:"secondsToVerdict"`

	verdictAt *time.Time
}

// ReleaseSide is this service's request: a Side, and the raw state of its
// build verdict (WAITING, RUNNING, GREEN, RED, BLOCKED, SUPERSEDED), which
// says why there is no verdict yet.
type ReleaseSide struct {
	Side
	BuildState *string `json:"buildState"`
}

// Pair is one Java request and the request of this service that mirrors
// it. Same is null while either side has no verdict.
type Pair struct {
	RepoID    string      `json:"repoId"`
	RepoName  *string     `json:"repoName"`
	ProjectID string      `json:"projectId"`
	OpenedAt  string      `json:"openedAt"`
	Java      Side        `json:"java"`
	Release   ReleaseSide `json:"release"`
	Same      *bool       `json:"same"`
	Detail    *string     `json:"detail"`
}

// Times sums the times to verdict of one side; null with no pair to sum.
type Times struct {
	MedianSecondsToVerdict *float64 `json:"medianSecondsToVerdict"`
	MeanSecondsToVerdict   *float64 `json:"meanSecondsToVerdict"`
}

// Summary sums every pair. The times and ReleaseFirst count only the pairs
// with both verdicts; ReleaseFirst is how many of them this service
// decided at an earlier time than the Java flow.
type Summary struct {
	Pairs            int   `json:"pairs"`
	BothVerdicts     int   `json:"bothVerdicts"`
	SameVerdict      int   `json:"sameVerdict"`
	DifferentVerdict int   `json:"differentVerdict"`
	Java             Times `json:"java"`
	Release          Times `json:"release"`
	ReleaseFirst     int   `json:"releaseFirst"`
}

// The read limits.
const (
	DefaultLimit = 100
	MaxLimit     = 1000
)

// Pairs reads the pairs, newest Java request first: of one repository when
// repoID is not empty, at most limit.
func (s *Service) Pairs(ctx context.Context, repoID string, limit int) ([]Pair, error) {
	max := int64(limit)
	rows, err := s.queries().ListShadowComparisons(ctx, store.ListShadowComparisonsParams{RepoID: nonEmpty(repoID), MaxRows: &max})
	if err != nil {
		return nil, err
	}
	out := make([]Pair, 0, len(rows))
	for _, r := range rows {
		out = append(out, pairOf(r))
	}
	return out, nil
}

// Summarize sums every pair.
func (s *Service) Summarize(ctx context.Context) (Summary, error) {
	rows, err := s.queries().ListShadowComparisons(ctx, store.ListShadowComparisonsParams{})
	if err != nil {
		return Summary{}, err
	}
	sum := Summary{Pairs: len(rows)}
	var java, release []float64
	for _, r := range rows {
		p := pairOf(r)
		if p.Same == nil {
			continue
		}
		sum.BothVerdicts++
		if *p.Same {
			sum.SameVerdict++
		} else {
			sum.DifferentVerdict++
		}
		java = append(java, *p.Java.SecondsToVerdict)
		release = append(release, *p.Release.SecondsToVerdict)
		if p.Release.verdictAt.Before(*p.Java.verdictAt) {
			sum.ReleaseFirst++
		}
	}
	sum.Java, sum.Release = timesOf(java), timesOf(release)
	return sum, nil
}

func pairOf(r store.ListShadowComparisonsRow) Pair {
	p := Pair{
		RepoID: r.RepoID, RepoName: r.RepoName, ProjectID: r.ProjectID, OpenedAt: events.Instant(r.JavaOpenedAt), Detail: r.Detail,
		Java: Side{ID: &r.JavaRequestID, QualifiedID: r.JavaQualifiedID, State: r.JavaState, FoldSha: r.JavaFoldSha},
		Release: ReleaseSide{
			Side:       Side{ID: r.ReleaseRequestID, QualifiedID: r.ReleaseQualifiedID, State: r.ReleaseState, FoldSha: r.ReleaseFoldSha},
			BuildState: r.ReleaseBuildState,
		},
	}
	if r.JavaEndedState != nil {
		p.Java.State = r.JavaEndedState
	}
	if r.JavaVerdict != nil && r.JavaVerdictAt != nil {
		folded := r.JavaOpenedAt
		if r.JavaVerdictFoldAt != nil {
			folded = *r.JavaVerdictFoldAt
		}
		p.Java.verdict(*r.JavaVerdict, *r.JavaVerdictAt, folded)
	}
	if b := r.ReleaseBuildState; b != nil && (*b == Green || *b == Red) && r.ReleaseVerdictAt != nil {
		folded := *r.ReleaseCreatedAt
		if r.ReleaseFoldAt != nil {
			folded = *r.ReleaseFoldAt
		}
		p.Release.verdict(*b, *r.ReleaseVerdictAt, folded)
	}
	if p.Java.Verdict != nil && p.Release.Verdict != nil {
		same := *p.Java.Verdict == *p.Release.Verdict
		p.Same = &same
	}
	return p
}

// verdict sets the side's verdict at its time, folded at folded.
func (s *Side) verdict(v string, at, folded time.Time) {
	seconds := at.Sub(folded).Seconds()
	text := events.Instant(at)
	s.Verdict, s.VerdictAt, s.SecondsToVerdict, s.verdictAt = &v, &text, &seconds, &at
}

func timesOf(seconds []float64) Times {
	if len(seconds) == 0 {
		return Times{}
	}
	slices.Sort(seconds)
	n := len(seconds)
	median := seconds[n/2]
	if n%2 == 0 {
		median = (seconds[n/2-1] + seconds[n/2]) / 2
	}
	var total float64
	for _, v := range seconds {
		total += v
	}
	mean := total / float64(n)
	return Times{MedianSecondsToVerdict: &median, MeanSecondsToVerdict: &mean}
}
