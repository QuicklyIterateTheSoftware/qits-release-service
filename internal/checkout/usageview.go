package checkout

import (
	"context"
	"encoding/json"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/daemonproto"
	"qits.wohlben.eu/qits-release-service/internal/enum"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/usage"
)

// Usage is what the request used over time, by container, and by step in the
// order they started (qits-5539).
func (s *Service) Usage(ctx context.Context, requestID string) (apigen.ReleaseRequestUsageDto, error) {
	out := apigen.ReleaseRequestUsageDto{Totals: (&usage.Total{}).View(), Containers: []apigen.ReleaseUsageContainerDto{}, Steps: []apigen.ReleaseUsageStepDto{}}
	q := s.queries()
	rows, err := q.ListUsage(ctx, requestID)
	if err != nil {
		return out, err
	}
	names := s.targetNames(ctx)
	var total usage.Total
	for _, row := range rows {
		var samples []daemonproto.UsageSample
		if err := json.Unmarshal(row.Points, &samples); err != nil {
			return out, err
		}
		if len(samples) == 0 {
			continue
		}
		first, last := samples[0], samples[len(samples)-1]
		c := apigen.ReleaseUsageContainerDto{LeaseID: row.LeaseID, TargetName: targetNamed(names, row.TargetID), Cores: int32(last.Cores),
			NodeMemoryBytes: known(last.MemoryBytes), DiskEstimated: last.DiskEstimated, Others: []string{}, Points: usage.Points(samples)}
		if row.TargetID != nil {
			others, err := q.ListNeighbours(ctx, store.ListNeighboursParams{RequestID: requestID, TargetID: *row.TargetID, Since: first.At, Until: last.At})
			if err != nil {
				return out, err
			}
			c.Others = append(c.Others, others...)
		}
		total.Add(samples)
		out.Containers = append(out.Containers, c)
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
