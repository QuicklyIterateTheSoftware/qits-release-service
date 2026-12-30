package checkout

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/daemonproto"
	"qits.wohlben.eu/qits-release-service/internal/nodescontrol"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/testkit/testdb"
	"qits.wohlben.eu/qits-release-service/internal/usage"
)

type fakeContainerUsage struct {
	fn    func(ctx context.Context, id string, from, to *time.Time) (nodescontrol.ContainerUsageSeries, bool, error)
	calls atomic.Int32
}

func (f *fakeContainerUsage) ContainerUsage(ctx context.Context, id string, from, to *time.Time) (nodescontrol.ContainerUsageSeries, bool, error) {
	f.calls.Add(1)
	return f.fn(ctx, id, from, to)
}

func seedRequestAndContainer(t *testing.T, svc *Service, reqID, containerID, state string) {
	t.Helper()
	ctx := t.Context()
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	_, err := svc.DB.Exec(ctx, `
		insert into release_request (id, repo_id, project_id, project_slug, repo_name, short_slug, number,
		                             qualified_id, fold_branch, main_branch, state, created_at, updated_at, attempt_started_at)
		values ($1, 'repo-1', 'proj-1', 'qits', 'repo', 'qits', 1, 'qits-rr-1', 'rel/qits-rr-1', 'main', 'FOLDED', $2, $2, $2)
		on conflict (id) do nothing`, reqID, now)
	if err != nil {
		t.Fatal(err)
	}
	_, err = svc.DB.Exec(ctx, `
		insert into release_container (request_id, owner_ref, container_id, image, fold_generation, state, created_at, updated_at)
		values ($1, $2, $3, 'img:1', 1, $4, $5, $5)`, reqID, "ref-"+containerID, containerID, state, now)
	if err != nil {
		t.Fatal(err)
	}
}

func int64Ptr(v int64) *int64 { return &v }
func int32Ptr(v int32) *int32 { return &v }

func TestUsageReadsLiveContainerFromNodesControlAndFallsBack(t *testing.T) {
	db := testdb.Database(t)
	t0 := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	cid := "00000000-0000-4000-8000-000000000011"
	reqID := "req-live-1"

	var down atomic.Bool
	nc := &fakeContainerUsage{fn: func(_ context.Context, id string, _, _ *time.Time) (nodescontrol.ContainerUsageSeries, bool, error) {
		if down.Load() {
			return nodescontrol.ContainerUsageSeries{}, false, errors.New("nodes-control unreachable")
		}
		return nodescontrol.ContainerUsageSeries{
			ContainerID:     id,
			Node:            "laptop",
			Cores:           int32Ptr(4),
			NodeMemoryBytes: int64Ptr(16 << 30),
			DiskMeasured:    true,
			EverySeconds:    5,
			Points: []nodescontrol.ContainerUsagePoint{
				{At: t0, CPUMs: int64Ptr(0), MemoryBytes: int64Ptr(100 << 20), ReadBytes: int64Ptr(0), WriteBytes: int64Ptr(0), NodeCPUMs: int64Ptr(0), NodeMemoryBytes: int64Ptr(4 << 30)},
				{At: t0.Add(5 * time.Second), CPUMs: int64Ptr(5000), MemoryBytes: int64Ptr(200 << 20), ReadBytes: int64Ptr(1024), WriteBytes: int64Ptr(2048), NodeCPUMs: int64Ptr(10000), NodeMemoryBytes: int64Ptr(5 << 30)},
			},
		}, true, nil
	}}

	svc := &Service{DB: db, ContainerUsage: nc}
	seedRequestAndContainer(t, svc, reqID, cid, "LIVE")

	// Live container with no stored release_usage row reads from nodes-control.
	got, err := svc.Usage(t.Context(), reqID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Containers) != 1 || got.Containers[0].LeaseID != cid || got.Containers[0].TargetName == nil || *got.Containers[0].TargetName != "laptop" ||
		got.Containers[0].Cores != 4 || got.Containers[0].DiskEstimated || got.Containers[0].NodeMemoryBytes == nil ||
		len(got.Containers[0].Points) != 1 || got.Containers[0].Points[0].Cores != 1 || *got.Containers[0].Points[0].WrittenBytes != 2048 {
		t.Fatalf("live usage = %+v", got.Containers)
	}
	if got.Totals.PeakMemoryBytes != 200<<20 || got.Totals.Seconds != 5 {
		t.Fatalf("totals = %+v", got.Totals)
	}

	// Store a fallback row and take nodes-control down: Usage falls back to stored release_usage.
	fallback := []daemonproto.UsageSample{
		{At: t0, Cores: 2, MemoryBytes: 8 << 30, Own: daemonproto.Counters{CPUMs: 0, MemoryBytes: 50 << 20}},
		{At: t0.Add(5 * time.Second), Cores: 2, MemoryBytes: 8 << 30, Own: daemonproto.Counters{CPUMs: 2500, MemoryBytes: 60 << 20}},
	}
	if err := usage.Store(t.Context(), store.Open(db), cid, fallback); err != nil {
		t.Fatal(err)
	}
	down.Store(true)
	got, err = svc.Usage(t.Context(), reqID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Containers) != 1 || got.Containers[0].Cores != 2 || got.Totals.PeakMemoryBytes != 60<<20 {
		t.Fatalf("fallback usage = %+v, totals = %+v", got.Containers, got.Totals)
	}
}

func TestUsageMergesZFSDiskSamplesLiveAndSnapshotted(t *testing.T) {
	db := testdb.Database(t)
	t0 := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	cid := "00000000-0000-4000-8000-000000000022"
	reqID := "req-zfs-1"
	endedAt := t0.Add(10 * time.Second)

	nc := &fakeContainerUsage{fn: func(_ context.Context, id string, _, _ *time.Time) (nodescontrol.ContainerUsageSeries, bool, error) {
		return nodescontrol.ContainerUsageSeries{
			ContainerID:     id,
			Node:            "ws-proof",
			Cores:           int32Ptr(8),
			NodeMemoryBytes: int64Ptr(32 << 30),
			DiskMeasured:    false,
			EndedAt:         &endedAt,
			EverySeconds:    5,
			Points: []nodescontrol.ContainerUsagePoint{
				{At: t0, CPUMs: int64Ptr(0), MemoryBytes: int64Ptr(100 << 20), NodeCPUMs: int64Ptr(0), NodeMemoryBytes: int64Ptr(10 << 30)},
				{At: t0.Add(5 * time.Second), CPUMs: int64Ptr(5000), MemoryBytes: int64Ptr(150 << 20), NodeCPUMs: int64Ptr(10000), NodeMemoryBytes: int64Ptr(11 << 30)},
				{At: t0.Add(10 * time.Second), CPUMs: int64Ptr(10000), MemoryBytes: int64Ptr(120 << 20), NodeCPUMs: int64Ptr(20000), NodeMemoryBytes: int64Ptr(12 << 30)},
			},
		}, true, nil
	}}

	svc := &Service{DB: db, ContainerUsage: nc, UsageSnapshotWait: time.Millisecond}
	seedRequestAndContainer(t, svc, reqID, cid, "LIVE")

	// Step daemon sends ZFS disk-only samples to release_usage while container is LIVE.
	diskSamples := []daemonproto.UsageSample{
		{At: t0.Add(1 * time.Second), DiskEstimated: true, Own: daemonproto.Counters{ReadBytes: int64Ptr(100), WriteBytes: int64Ptr(200)}},
		{At: t0.Add(6 * time.Second), DiskEstimated: true, Own: daemonproto.Counters{ReadBytes: int64Ptr(500), WriteBytes: int64Ptr(1200)}},
		{At: t0.Add(11 * time.Second), DiskEstimated: true, Own: daemonproto.Counters{ReadBytes: int64Ptr(900), WriteBytes: int64Ptr(2200)}},
	}
	if err := usage.Store(t.Context(), store.Open(db), cid, diskSamples); err != nil {
		t.Fatal(err)
	}

	// LIVE read merges ZFS disk samples and keeps nodeMemoryBytes nil.
	got, err := svc.Usage(t.Context(), reqID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Containers) != 1 {
		t.Fatalf("containers = %+v", got.Containers)
	}
	c := got.Containers[0]
	if !c.DiskEstimated || c.NodeMemoryBytes != nil || len(c.Points) != 2 ||
		c.Points[0].NodeMemoryBytes != nil || c.Points[1].NodeMemoryBytes != nil ||
		*c.Points[1].ReadBytes != 800 || *c.Points[1].WrittenBytes != 2000 {
		t.Fatalf("ZFS live container = %+v", c)
	}

	// End container and snapshot: merged series is persisted in release_usage.
	if err := store.Open(db).EndContainerByID(t.Context(), store.EndContainerByIDParams{ContainerID: &cid, UpdatedAt: endedAt}); err != nil {
		t.Fatal(err)
	}
	svc.snapshotContainerUsage(t.Context(), cid)

	// A late disk-only frame from daemonhost after snapshot must not corrupt the snapshot.
	late := []daemonproto.UsageSample{
		{At: t0.Add(15 * time.Second), DiskEstimated: true, Own: daemonproto.Counters{ReadBytes: int64Ptr(999), WriteBytes: int64Ptr(2500)}},
	}
	if err := usage.Store(t.Context(), store.Open(db), cid, late); err != nil {
		t.Fatal(err)
	}

	// Ended snapshotted container reads directly from release_usage without calling nodes-control.
	callsBefore := nc.calls.Load()
	got, err = svc.Usage(t.Context(), reqID)
	if err != nil {
		t.Fatal(err)
	}
	if nc.calls.Load() != callsBefore {
		t.Fatalf("expected 0 nodes-control calls for snapshotted container, got %d", nc.calls.Load()-callsBefore)
	}
	if len(got.Containers) != 1 || len(got.Containers[0].Points) != 2 ||
		!got.Containers[0].DiskEstimated || got.Containers[0].NodeMemoryBytes != nil ||
		*got.Containers[0].Points[1].WrittenBytes != 2000 {
		t.Fatalf("snapshotted ZFS container = %+v", got.Containers)
	}
}

func TestSnapshotContainerUsageRetriesUntilEndedAt(t *testing.T) {
	db := testdb.Database(t)
	t0 := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	cid := "00000000-0000-4000-8000-000000000033"
	reqID := "req-retry-1"
	endedAt := t0.Add(10 * time.Second)

	var attempt atomic.Int32
	nc := &fakeContainerUsage{fn: func(_ context.Context, id string, _, _ *time.Time) (nodescontrol.ContainerUsageSeries, bool, error) {
		k := attempt.Add(1)
		pts := []nodescontrol.ContainerUsagePoint{
			{At: t0, CPUMs: int64Ptr(0), MemoryBytes: int64Ptr(100 << 20)},
			{At: t0.Add(5 * time.Second), CPUMs: int64Ptr(2000), MemoryBytes: int64Ptr(120 << 20)},
		}
		var end *time.Time
		if k >= 3 {
			end = &endedAt
			pts = append(pts, nodescontrol.ContainerUsagePoint{At: endedAt, CPUMs: int64Ptr(4000), MemoryBytes: int64Ptr(150 << 20)})
		}
		return nodescontrol.ContainerUsageSeries{
			ContainerID:  id,
			Node:         "laptop",
			Cores:        int32Ptr(4),
			DiskMeasured: true,
			EndedAt:      end,
			EverySeconds: 5,
			Points:       pts,
		}, true, nil
	}}

	svc := &Service{DB: db, ContainerUsage: nc, UsageSnapshotWait: 5 * time.Millisecond}
	seedRequestAndContainer(t, svc, reqID, cid, "ENDED")

	svc.snapshotContainerUsage(t.Context(), cid)

	if got := attempt.Load(); got != 3 {
		t.Fatalf("expected 3 attempts until endedAt != nil, got %d", got)
	}
	got, err := svc.Usage(t.Context(), reqID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Containers) != 1 || len(got.Containers[0].Points) != 2 || got.Totals.Seconds != 10 || got.Totals.PeakMemoryBytes != 150<<20 {
		t.Fatalf("retried snapshot usage = %+v, totals = %+v", got.Containers, got.Totals)
	}
}
