package checkout

import (
	"context"
	"encoding/json"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/daemonproto"
	"qits.wohlben.eu/qits-release-service/internal/enum"
	"qits.wohlben.eu/qits-release-service/internal/nodescontrol"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/usage"
)

// ContainerUsage reads the 5 s usage series of a container from nodes-control
// (qits-5973). *nodescontrol.Client implements it.
type ContainerUsage interface {
	ContainerUsage(ctx context.Context, id string, from, to *time.Time) (nodescontrol.ContainerUsageSeries, bool, error)
}

const (
	defaultUsageSnapshotWait    = 2 * time.Second
	defaultUsageSnapshotRetries = 5
	usageSnapshotTimeout        = 20 * time.Second
)

// snapshotUsage fetches an ended container's series from nodes-control and
// stores a snapshot in release_usage in the background so ending a container
// never blocks the release pipeline (qits-5973).
func (s *Service) snapshotUsage(containerID string) {
	if s.ContainerUsage == nil || containerID == "" {
		return
	}
	base := s.Lifetime
	if base == nil {
		base = context.Background()
	}
	go func() {
		ctx, cancel := context.WithTimeout(base, usageSnapshotTimeout)
		defer cancel()
		s.snapshotContainerUsage(ctx, containerID)
	}()
}

// snapshotContainerUsage fetches containerID's series from nodes-control,
// retrying briefly while the agent's closing record (endedAt != nil) is in
// flight, then snapshots it into release_usage.
func (s *Service) snapshotContainerUsage(ctx context.Context, containerID string) {
	if s.ContainerUsage == nil || containerID == "" {
		return
	}
	wait := s.UsageSnapshotWait
	if wait <= 0 {
		wait = defaultUsageSnapshotWait
	}
	var last nodescontrol.ContainerUsageSeries
	have := false
	for attempt := range defaultUsageSnapshotRetries {
		series, found, err := s.ContainerUsage.ContainerUsage(ctx, containerID, nil, nil)
		if err == nil && found {
			last = series
			have = true
			if series.EndedAt != nil {
				break
			}
		} else if err != nil && ctx.Err() == nil && attempt == defaultUsageSnapshotRetries-1 {
			s.log().Warn("container usage could not be read from nodes-control for snapshot", "container", containerID, "error", err)
		}
		if attempt == defaultUsageSnapshotRetries-1 {
			break
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
	if !have || len(last.Points) == 0 {
		return
	}
	if err := usage.Snapshot(ctx, s.queries(), containerID, last.Samples(), int(last.EverySeconds), !last.DiskMeasured); err != nil {
		s.log().Warn("container usage snapshot could not be stored", "container", containerID, "error", err)
	}
}

// Usage is what the request used over time, by container, and by step in the
// order they started (qits-5539, qits-5973).
func (s *Service) Usage(ctx context.Context, requestID string) (apigen.ReleaseRequestUsageDto, error) {
	out := apigen.ReleaseRequestUsageDto{Totals: (&usage.Total{}).View(), Containers: []apigen.ReleaseUsageContainerDto{}, Steps: []apigen.ReleaseUsageStepDto{}}
	q := s.queries()
	rows, err := q.ListUsage(ctx, requestID)
	if err != nil {
		return out, err
	}
	containers, err := q.ListContainersOfRequest(ctx, requestID)
	if err != nil {
		return out, err
	}
	names := s.targetNames(ctx)
	idByName := make(map[string]string, len(names))
	for id, name := range names {
		idByName[name] = id
	}

	type storedRow struct {
		row     store.ListUsageRow
		samples []daemonproto.UsageSample
	}
	storedByLease := make(map[string]storedRow, len(rows))
	for _, row := range rows {
		var samples []daemonproto.UsageSample
		if err := json.Unmarshal(row.Points, &samples); err != nil {
			return out, err
		}
		storedByLease[row.LeaseID] = storedRow{row: row, samples: samples}
	}

	seenContainer := make(map[string]bool, len(containers))
	for _, c := range containers {
		if c.ContainerID != nil {
			seenContainer[*c.ContainerID] = true
		}
	}

	var total usage.Total
	appendContainer := func(leaseID string, targetID *string, fallbackTargetName string, samples []daemonproto.UsageSample) error {
		if len(samples) == 0 {
			return nil
		}
		first, last := samples[0], samples[len(samples)-1]
		tName := targetNamed(names, targetID)
		if tName == nil && fallbackTargetName != "" {
			tName = &fallbackTargetName
		}
		resolvedTargetID := targetID
		if resolvedTargetID == nil && fallbackTargetName != "" {
			if id, ok := idByName[fallbackTargetName]; ok {
				resolvedTargetID = &id
			}
		}
		c := apigen.ReleaseUsageContainerDto{LeaseID: leaseID, TargetName: tName, Cores: int32(last.Cores),
			NodeMemoryBytes: known(last.MemoryBytes), DiskEstimated: last.DiskEstimated, Others: []string{}, Points: usage.Points(samples)}
		if resolvedTargetID != nil {
			others, err := q.ListNeighbours(ctx, store.ListNeighboursParams{RequestID: requestID, TargetID: *resolvedTargetID, Since: first.At, Until: last.At})
			if err != nil {
				return err
			}
			c.Others = append(c.Others, others...)
		}
		total.Add(samples)
		out.Containers = append(out.Containers, c)
		return nil
	}

	// Legacy or fixture rows without a release_container entry.
	for _, row := range rows {
		if seenContainer[row.LeaseID] {
			continue
		}
		if err := appendContainer(row.LeaseID, row.TargetID, "", storedByLease[row.LeaseID].samples); err != nil {
			return out, err
		}
	}

	// Request containers, oldest first (ListContainersOfRequest returns newest first).
	for i := len(containers) - 1; i >= 0; i-- {
		rc := containers[i]
		if rc.ContainerID == nil {
			continue
		}
		cid := *rc.ContainerID
		stored, hasStored := storedByLease[cid]
		samples := stored.samples
		var targetID *string
		if hasStored {
			targetID = stored.row.TargetID
		}
		fallbackTargetName := ""

		needLive := s.ContainerUsage != nil && (rc.State == "LIVE" || !hasStored || !usage.HasFullSeries(stored.samples))
		if needLive {
			series, found, err := s.ContainerUsage.ContainerUsage(ctx, cid, nil, nil)
			if err == nil && found && len(series.Points) > 0 {
				ncSamples := series.Samples()
				if !series.DiskMeasured && hasStored {
					ncSamples = usage.MergeDisk(ncSamples, stored.samples)
				}
				samples = ncSamples
				fallbackTargetName = series.Node
				if rc.State == "ENDED" && series.EndedAt != nil {
					_ = usage.Snapshot(ctx, q, cid, series.Samples(), int(series.EverySeconds), !series.DiskMeasured)
				}
			}
		}
		if err := appendContainer(cid, targetID, fallbackTargetName, samples); err != nil {
			return out, err
		}
	}
	out.Totals = total.View()

	runs, err := q.ListStepRuns(ctx, requestID)
	if err != nil {
		return out, err
	}
	trees, err := q.ListWorktrees(ctx, requestID)
	if err != nil {
		return out, err
	}
	branch := make(map[int64]string, len(trees))
	for _, w := range trees {
		branch[w.ID] = w.Branch
	}
	for i := len(runs) - 1; i >= 0; i-- { // they come newest first
		r := runs[i]
		u := usage.StepOf(r.Usage)
		if u == nil {
			continue
		}
		n := usage.Between(u.Start, u.End)
		v := apigen.ReleaseUsageStepDto{StepRunID: r.ID, Phase: r.Phase, Step: r.Step, Worktree: branch[r.WorktreeID],
			State: enum.Of(apigen.ParseReleaseStepState, r.State), Attempt: r.Attempt, StartedAt: u.Start.At, FinishedAt: u.End.At,
			Seconds: usage.Round(n.Seconds), Cores: usage.Round(n.OwnCores), OtherCores: usage.Round(n.NodeCores - n.OwnCores),
			ReadBytes: n.Read, WrittenBytes: n.Written, WaitCpu: usage.Round(n.WaitCPU), WaitDisk: usage.Round(n.WaitDisk),
			WaitMemory: usage.Round(n.WaitMemory), Shared: u.Shared, Shortage: nil}
		if short := usage.Shortage(u); short != "" {
			v.Shortage = &short
		}
		out.Steps = append(out.Steps, v)
	}
	return out, nil
}

func known(n int64) *int64 {
	if n <= 0 {
		return nil
	}
	return &n
}
