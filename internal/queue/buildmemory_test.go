package queue_test

import (
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/queue"
	"qits.wohlben.eu/qits-release-service/internal/room"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

func TestReadBuildMemory(t *testing.T) {
	f := &fixture{t: t, pool: testkit.Database(t)}
	now := at(0)
	r := &queue.Reader{DB: f.pool, Now: func() time.Time { return now }}

	// Empty database: typical fallback is UnknownMB, repositories is non-nil empty.
	empty, err := r.ReadBuildMemory(ctx)
	if err != nil {
		t.Fatalf("empty ReadBuildMemory: %v", err)
	}
	if empty.TypicalMb != room.UnknownMB || empty.Repositories == nil || len(empty.Repositories) != 0 {
		t.Fatalf("empty = %+v, want TypicalMb=%d Repositories=[]", empty, room.UnknownMB)
	}

	nextStepID := int64(100)
	nextJobID := 100
	addReq := func(reqID, repoID string, num int, createdOffset int, state string) int {
		w := f.request(reqID, "p", repoID, repoID+"-name", num, state)
		f.exec(`update release_request set created_at = $2, updated_at = $2 where id = $1`, reqID, at(createdOffset))
		return w
	}
	addStep := func(reqID string, wt int, place, phase, step, owner, state string, mem, declared int) int64 {
		nextJobID++
		nextStepID++
		f.job(nextJobID, reqID, wt, place)
		f.exec(`insert into release_step_run (id, request_id, worktree_id, generation, position, phase, step, owner, sha, digest,
			state, attempt, created_at, updated_at, memory_mb, memory_declared_mb, job_id)
			values ($1, $2, $3, 1, $4, $5, $6, $7, 'sha', 'digest', $8, 1, $9, $9, $10, $11, $12)`,
			nextStepID, reqID, wt, int(nextStepID), phase, step, owner, state, at(0), mem, declared, nextJobID)
		return nextStepID
	}
	addPeak := func(repoID, phase, step, owner string, peak, limit int, oom, raise bool) {
		f.exec(`insert into release_step_memory (repo_id, phase, step, owner, peak_mb, limit_mb, oom_killed, raise, recorded_at)
			values ($1, $2, $3, $4, $5, $6, $7, $8, $9)`, repoID, phase, step, owner, peak, limit, oom, raise, at(0))
	}

	// repo-a: two active build steps ("compile" peak 1000 -> 1280, "test" peak 2400 -> 3008),
	// plus an old removed step "legacy-heavy" from 6 requests ago (peak 7000 -> must be dropped),
	// plus a publish-phase step (9000 MB -> ignored), plus a PREPARER step (8000 MB -> ignored),
	// plus a newer FAILED request that must not evict the 5 newest succeeded requests.
	wOld := addReq("ra-0", "repo-a", 1, 10, "FINALIZED")
	addStep("ra-0", wOld, "CONTAINER", "build", "legacy-heavy", "archetype", "SUCCEEDED", 7000, 8000)
	addPeak("repo-a", "build", "legacy-heavy", "archetype", 7000, 8000, false, false)

	for i := 1; i <= 5; i++ {
		w := addReq(fmt.Sprintf("ra-%d", i), "repo-a", i+1, 10+i*10, "FINALIZED")
		addStep(fmt.Sprintf("ra-%d", i), w, "CONTAINER", "build", "compile", "archetype", "SUCCEEDED", 1280, 4000)
		addStep(fmt.Sprintf("ra-%d", i), w, "CONTAINER", "build", "test", "archetype", "SUCCEEDED", 3008, 6000)
		addStep(fmt.Sprintf("ra-%d", i), w, "CONTAINER", "publish", "docker-push", "platform", "SUCCEEDED", 9000, 9000)
		addStep(fmt.Sprintf("ra-%d", i), w, "PREPARER", "build", "prep", "platform", "SUCCEEDED", 8000, 8000)
	}
	wFail := addReq("ra-fail", "repo-a", 7, 100, "WITHDRAWN")
	addStep("ra-fail", wFail, "CONTAINER", "build", "test", "archetype", "FAILED", 6000, 6000)

	addPeak("repo-a", "build", "compile", "archetype", 1000, 4000, false, false)
	addPeak("repo-a", "build", "test", "archetype", 2400, 6000, false, false) // 2400 + 600 = 3000 -> roundUp(64) = 3008

	// repo-b: OOM kill in newest LearnRaiseRuns raises learned estimate:
	// clean peak 1000 (1280), then OOM at limit 2000 -> floor = withMargin(withMargin(2000)) = withMargin(2500) = 3125 -> roundUp = 3136.
	wb := addReq("rb-1", "repo-b", 1, 20, "FINALIZED")
	addStep("rb-1", wb, "CONTAINER", "build", "mvn", "archetype", "SUCCEEDED", 6000, 6000)
	addPeak("repo-b", "build", "mvn", "archetype", 1000, 6000, false, false)
	addPeak("repo-b", "build", "mvn", "archetype", 2000, 2000, true, false)

	// repo-c: shared-builder build with no release_step_memory rows -> falls back to release_step_run.memory_mb (1536).
	wc := addReq("rc-1", "repo-c", 1, 30, "FINALIZED")
	addStep("rc-1", wc, "CONTAINER", "build", "image", "archetype", "SUCCEEDED", 1536, 4000)

	// repo-d: only idle step (128 MB) -> omitted so callers fall back to typicalMb.
	wd := addReq("rd-1", "repo-d", 1, 40, "FINALIZED")
	addStep("rd-1", wd, "CONTAINER", "build", "noop", "archetype", "SUCCEEDED", room.IdleMB, room.IdleMB)

	// Cache is still hot from empty read (< 2 min).
	now = now.Add(time.Minute)
	cached, err := r.ReadBuildMemory(ctx)
	if err != nil || len(cached.Repositories) != 0 {
		t.Fatalf("within TTL: got %+v, %v; want cached empty", cached, err)
	}

	// Past TTL (2 min): recomputes from DB.
	now = now.Add(time.Minute)
	got, err := r.ReadBuildMemory(ctx)
	if err != nil {
		t.Fatalf("ReadBuildMemory after TTL: %v", err)
	}
	want := []apigen.RepositoryBuildMemoryDto{
		{RepoID: "repo-a", MemoryMb: 3008},
		{RepoID: "repo-b", MemoryMb: 3136},
		{RepoID: "repo-c", MemoryMb: 1536},
	}
	if !slices.Equal(got.Repositories, want) {
		t.Errorf("repositories = %+v, want %+v", got.Repositories, want)
	}
	if got.TypicalMb <= 0 {
		t.Errorf("typicalMb = %d, want > 0", got.TypicalMb)
	}

	// Nil DB returns ErrNoBuildMemory.
	if _, err := (&queue.Reader{}).ReadBuildMemory(ctx); !errors.Is(err, queue.ErrNoBuildMemory) {
		t.Errorf("nil DB: got %v, want ErrNoBuildMemory", err)
	}
}
