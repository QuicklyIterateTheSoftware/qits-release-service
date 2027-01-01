package queue

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/room"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// Per-repository learned historical build-stage memory (qits-6127):
// qits-maintenance uses it to pack dependency bumps by each repository's
// expected build memory against free node memory.

// ErrNoBuildMemory says that the repository build memory could not be read.
var ErrNoBuildMemory = errors.New("queue: the repository build memory could not be read")

const (
	// buildMemoryFor is how long a build-memory reading is kept.
	buildMemoryFor = 2 * time.Minute
	// buildMemoryRequests is how many of each repository's newest requests with a
	// succeeded build container step define its active build steps.
	buildMemoryRequests = 5
)

type buildStepKey struct {
	repoID, step, owner string
}

// ReadBuildMemory returns the learned build-stage memory in MiB for every
// repository that has recent container build history, sorted by repoId, along
// with TypicalMb for callers to use as a fallback when a repository is absent.
// Cached for buildMemoryFor; a failed read never falls back to a stale cache.
func (r *Reader) ReadBuildMemory(ctx context.Context) (apigen.RepositoryBuildMemoryListDto, error) {
	r.buildMemoryMu.Lock()
	defer r.buildMemoryMu.Unlock()
	if r.buildMemoryRead != nil && r.now().Sub(r.buildMemoryAt) < buildMemoryFor {
		return *r.buildMemoryRead, nil
	}
	var none apigen.RepositoryBuildMemoryListDto
	if r.DB == nil {
		return none, ErrNoBuildMemory
	}
	typical, err := r.TypicalMB(ctx)
	if err != nil {
		return none, fmt.Errorf("%w: %w", ErrNoBuildMemory, err)
	}
	q := store.Open(r.DB)
	steps, err := q.ListRepoBuildSteps(ctx, store.ListRepoBuildStepsParams{
		IdleMb:   room.IdleMB,
		Requests: buildMemoryRequests,
	})
	if err != nil {
		return none, fmt.Errorf("%w: %w", ErrNoBuildMemory, err)
	}
	repos := make([]apigen.RepositoryBuildMemoryDto, 0)
	if len(steps) > 0 {
		repoIDs := make([]string, len(steps))
		stepNames := make([]string, len(steps))
		owners := make([]string, len(steps))
		for i, s := range steps {
			repoIDs[i], stepNames[i], owners[i] = s.RepoID, s.Step, s.Owner
		}
		batch, err := q.ListBuildStepMemoryBatch(ctx, store.ListBuildStepMemoryBatchParams{
			RepoIds: repoIDs,
			Steps:   stepNames,
			Owners:  owners,
			PerStep: room.LearnWindow,
		})
		if err != nil {
			return none, fmt.Errorf("%w: %w", ErrNoBuildMemory, err)
		}
		historyByStep := make(map[buildStepKey][]store.ListStepMemoryRow, len(steps))
		for _, m := range batch {
			k := buildStepKey{repoID: m.RepoID, step: m.Step, owner: m.Owner}
			historyByStep[k] = append(historyByStep[k], store.ListStepMemoryRow{
				PeakMb:    m.PeakMb,
				LimitMb:   m.LimitMb,
				OomKilled: m.OomKilled,
				Raise:     m.Raise,
				Probe:     m.Probe,
			})
		}
		byRepo := make(map[string]int)
		for _, s := range steps {
			k := buildStepKey{repoID: s.RepoID, step: s.Step, owner: s.Owner}
			hist := historyByStep[k]
			var est int
			if room.HasCleanMemorySample(hist) {
				declared := int(s.DeclaredMb)
				if declared <= 0 {
					declared = int(s.MemoryMb)
				}
				est = room.Learned(declared, hist)
			} else {
				est = int(s.MemoryMb)
			}
			if est <= 0 {
				est = int(s.MemoryMb)
			}
			if est > byRepo[s.RepoID] {
				byRepo[s.RepoID] = est
			}
		}
		repos = make([]apigen.RepositoryBuildMemoryDto, 0, len(byRepo))
		for repoID, mb := range byRepo {
			repos = append(repos, apigen.RepositoryBuildMemoryDto{
				RepoID:   repoID,
				MemoryMb: int32(mb),
			})
		}
		slices.SortFunc(repos, func(a, b apigen.RepositoryBuildMemoryDto) int {
			return cmp.Compare(a.RepoID, b.RepoID)
		})
	}
	out := apigen.RepositoryBuildMemoryListDto{
		TypicalMb:    int32(typical),
		Repositories: repos,
	}
	r.buildMemoryRead, r.buildMemoryAt = &out, r.now()
	return out, nil
}
