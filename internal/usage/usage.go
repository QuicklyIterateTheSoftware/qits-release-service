// Package usage keeps what a release request's containers and their nodes
// used over time, and says what a step used (qits-5539). The step daemon
// measures (internal/stepdaemon); this package stores, thins out and reads.
package usage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"qits.wohlben.eu/qits-release-service/internal/daemonproto"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

const (
	// MaxPoints is the most points kept of one container.
	MaxPoints = 200
	// Batch is how many samples are stored at once: half a minute's.
	Batch = 6
)

// Series is a container's points, oldest first and at least Every seconds
// apart, but for the last one, which is always the newest sample. When there
// are too many, Every doubles. The points are running totals, so fewer of
// them lose detail and no amount.
type Series struct {
	Every  int
	Points []daemonproto.UsageSample
}

// Add takes the next sample; an older one than the last is left out.
func (s *Series) Add(p daemonproto.UsageSample) {
	if s.Every < 1 {
		s.Every = int(daemonproto.SampleEvery / time.Second)
	}
	if n := len(s.Points); n > 0 && !p.At.After(s.Points[n-1].At) {
		return
	}
	s.put(p)
	for len(s.Points) > MaxPoints {
		s.Every *= 2
		all := s.Points
		s.Points = make([]daemonproto.UsageSample, 0, MaxPoints)
		for _, q := range all {
			s.put(q)
		}
	}
}

// put appends p, over the last point where that one is too close to the one
// before it. The highest memory use of the two stays. Half a second is
// allowed, as the samples do not come exactly on time.
func (s *Series) put(p daemonproto.UsageSample) {
	if n := len(s.Points); n > 1 && s.Points[n-1].At.Sub(s.Points[n-2].At) < time.Duration(s.Every)*time.Second-500*time.Millisecond {
		last := s.Points[n-1]
		p.Own.MemoryBytes = max(p.Own.MemoryBytes, last.Own.MemoryBytes)
		p.Node.MemoryBytes = max(p.Node.MemoryBytes, last.Node.MemoryBytes)
		s.Points[n-1] = p
		return
	}
	s.Points = append(s.Points, p)
}

// HasFullSeries says whether samples holds a full usage series (with CPU/cores)
// rather than ZFS disk-only samples from the step daemon.
func HasFullSeries(samples []daemonproto.UsageSample) bool {
	for _, p := range samples {
		if p.Cores > 0 {
			return true
		}
	}
	return false
}

// MergeDisk merges the step daemon's ZFS disk-only samples (Own.ReadBytes /
// Own.WriteBytes) into a nodes-control series by nearest timestamp (qits-5973).
func MergeDisk(base, disk []daemonproto.UsageSample) []daemonproto.UsageSample {
	if len(base) == 0 || len(disk) == 0 {
		return base
	}
	withDisk := make([]daemonproto.UsageSample, 0, len(disk))
	for _, d := range disk {
		if d.Own.ReadBytes != nil || d.Own.WriteBytes != nil {
			withDisk = append(withDisk, d)
		}
	}
	if len(withDisk) == 0 {
		return base
	}
	out := make([]daemonproto.UsageSample, len(base))
	copy(out, base)
	abs := func(d time.Duration) time.Duration {
		if d < 0 {
			return -d
		}
		return d
	}
	clone := func(p *int64) *int64 {
		if p == nil {
			return nil
		}
		v := *p
		return &v
	}
	j := 0
	for i := range out {
		if out[i].Own.ReadBytes != nil || out[i].Own.WriteBytes != nil {
			continue
		}
		for j+1 < len(withDisk) && abs(withDisk[j+1].At.Sub(out[i].At)) <= abs(withDisk[j].At.Sub(out[i].At)) {
			j++
		}
		out[i].Own.ReadBytes = clone(withDisk[j].Own.ReadBytes)
		out[i].Own.WriteBytes = clone(withDisk[j].Own.WriteBytes)
		out[i].DiskEstimated = true
	}
	return out
}

// Store adds samples to a container's points. One connection writes a
// container's, so its row needs no lock beyond its own statement.
func Store(ctx context.Context, q *store.Queries, lease string, samples []daemonproto.UsageSample) error {
	if len(samples) == 0 {
		return nil
	}
	var s Series
	row, err := q.ReadUsage(ctx, lease)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return err
	default:
		s.Every = int(row.EverySeconds)
		if err := json.Unmarshal(row.Points, &s.Points); err != nil {
			return fmt.Errorf("the points of %s: %w", lease, err)
		}
	}
	hasFull := HasFullSeries(s.Points)
	added := false
	for _, p := range samples {
		// Never append a late ZFS disk-only sample onto a snapshotted full series.
		if hasFull && p.Cores == 0 && p.DiskEstimated {
			continue
		}
		s.Add(p)
		added = true
	}
	if !added || len(s.Points) == 0 {
		return nil
	}
	b, err := json.Marshal(s.Points)
	if err != nil {
		return err
	}
	_, err = q.SaveUsage(ctx, store.SaveUsageParams{LeaseID: lease, EverySeconds: int32(s.Every), Points: b})
	return err
}

// Snapshot writes a container's series from nodes-control into release_usage.
// When diskEstimated is true (ZFS), any disk-only samples already stored by the
// step daemon are merged into the series by timestamp before replacing the row.
func Snapshot(ctx context.Context, q *store.Queries, lease string, samples []daemonproto.UsageSample, everySeconds int, diskEstimated bool) error {
	if len(samples) == 0 {
		return nil
	}
	if diskEstimated {
		row, err := q.ReadUsage(ctx, lease)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
		case err != nil:
			return err
		default:
			var existing []daemonproto.UsageSample
			if err := json.Unmarshal(row.Points, &existing); err != nil {
				return fmt.Errorf("the points of %s: %w", lease, err)
			}
			samples = MergeDisk(samples, existing)
		}
	}
	s := Series{Every: everySeconds}
	for _, p := range samples {
		s.Add(p)
	}
	if len(s.Points) == 0 {
		return nil
	}
	b, err := json.Marshal(s.Points)
	if err != nil {
		return err
	}
	_, err = q.SnapshotUsage(ctx, store.SnapshotUsageParams{
		LeaseID:      lease,
		EverySeconds: int32(s.Every),
		Points:       b,
		StartedAt:    s.Points[0].At,
		UpdatedAt:    s.Points[len(s.Points)-1].At,
	})
	return err
}

// StoreStep keeps what a step used on its run, which the step's key names
// (step-<run>-<attempt>), if it is of the request of lease's container; a step of
// another name, or not measured, has none.
func StoreStep(ctx context.Context, q *store.Queries, lease string, s daemonproto.Step) error {
	if s.Usage == nil {
		return nil
	}
	rest, ok := strings.CutPrefix(s.Key, "step-")
	run, attempt, ok2 := strings.Cut(rest, "-")
	id, err := strconv.ParseInt(run, 10, 64)
	n, err2 := strconv.ParseInt(attempt, 10, 32)
	if !ok || !ok2 || err != nil || err2 != nil {
		return nil
	}
	b, err := json.Marshal(s.Usage)
	if err != nil {
		return err
	}
	return q.SetStepUsage(ctx, store.SetStepUsageParams{Usage: b, ID: id, Attempt: int32(n), LeaseID: lease})
}

// Interval is what happened between two samples.
type Interval struct {
	Seconds float64
	// OwnCores and NodeCores are the average cores used, OwnCores of them by
	// the container.
	OwnCores, NodeCores float64
	Cores               int
	// The bytes read and written; nil where they cannot be measured.
	Read, Written, NodeRead, NodeWritten *int64
	// The shares of the time, 0 to 1, in which the container waited.
	WaitCPU, WaitDisk, WaitMemory float64
	NodeWaitDisk                  float64
}

// Between is the interval from a to b. A total that fell (a restart) counts
// as nothing used.
func Between(a, b daemonproto.UsageSample) Interval {
	sec := b.At.Sub(a.At).Seconds()
	i := Interval{Seconds: max(sec, 0), Cores: b.Cores}
	i.Read, i.Written = grown(a.Own.ReadBytes, b.Own.ReadBytes), grown(a.Own.WriteBytes, b.Own.WriteBytes)
	i.NodeRead, i.NodeWritten = grown(a.Node.ReadBytes, b.Node.ReadBytes), grown(a.Node.WriteBytes, b.Node.WriteBytes)
	if sec <= 0 {
		return i
	}
	rate := func(from, to int64) float64 { return float64(max(to-from, 0)) / 1000 / sec }
	i.OwnCores = rate(a.Own.CPUMs, b.Own.CPUMs)
	// Two counters read a moment apart: the node never uses less than its part.
	i.NodeCores = max(rate(a.Node.CPUMs, b.Node.CPUMs), i.OwnCores)
	i.WaitCPU = min(rate(a.Own.WaitCPUMs, b.Own.WaitCPUMs), 1)
	i.WaitDisk = min(rate(a.Own.WaitDiskMs, b.Own.WaitDiskMs), 1)
	i.WaitMemory = min(rate(a.Own.WaitMemoryMs, b.Own.WaitMemoryMs), 1)
	i.NodeWaitDisk = min(rate(a.Node.WaitDiskMs, b.Node.WaitDiskMs), 1)
	return i
}

func grown(a, b *int64) *int64 {
	if a == nil || b == nil {
		return nil
	}
	n := max(*b-*a, 0)
	return &n
}

// When a step counts as short of something: it waited for a good part of its
// time, and the node was full, by a good part with other work.
const (
	shortSeconds = 5
	shortWait    = 0.25
	shortBusy    = 0.85
	shortOthers  = 0.25
	shortMemory  = 0.10
)

// Shortage says what a step was short of, "" for nothing. CPU and disk count
// only where other work took them. A step that only competes with itself is not short: a build
// that starts more threads than there are cores waits too.
func Shortage(u *daemonproto.StepUsage) string {
	if u == nil {
		return ""
	}
	i := Between(u.Start, u.End)
	if i.Seconds < shortSeconds {
		return ""
	}
	pct := func(f float64) int { return int(math.Round(f * 100)) }
	var out []string
	cores := float64(i.Cores)
	if others := i.NodeCores - i.OwnCores; i.WaitCPU >= shortWait && i.NodeCores >= shortBusy*cores && others >= shortOthers*cores {
		out = append(out, fmt.Sprintf("the node was short of CPU: the step waited for it %d%% of the time, and other work used %.0f of %d cores",
			pct(i.WaitCPU), others, i.Cores))
	}
	if i.WaitDisk >= shortWait && i.NodeWaitDisk >= shortWait && !mostlyOwn(i) {
		out = append(out, fmt.Sprintf("the node's disk was busy: the step waited for it %d%% of the time", pct(i.WaitDisk)))
	}
	if i.WaitMemory >= shortMemory {
		out = append(out, fmt.Sprintf("memory was short, in the container or on the node: the step waited for it %d%% of the time", pct(i.WaitMemory)))
	}
	return strings.Join(out, "; ")
}

// mostlyOwn: at least half of what the node's disks did was the step's.
func mostlyOwn(i Interval) bool {
	if i.Read == nil || i.Written == nil || i.NodeRead == nil || i.NodeWritten == nil {
		return false
	}
	return 2*(*i.Read+*i.Written) >= *i.NodeRead+*i.NodeWritten
}

// StepOf reads a step run's usage; nil when it has none.
func StepOf(raw []byte) *daemonproto.StepUsage {
	if len(raw) == 0 {
		return nil
	}
	var u daemonproto.StepUsage
	if json.Unmarshal(raw, &u) != nil {
		return nil
	}
	return &u
}

// Detail is the detail of a step run as it is shown: a failed step on a node
// that was short of something says so. It is a hint, never the verdict.
func Detail(run store.ReleaseStepRun) *string {
	if run.State != "FAILED" {
		return run.Detail
	}
	short := Shortage(StepOf(run.Usage))
	if short == "" {
		return run.Detail
	}
	d := strings.ToUpper(short[:1]) + short[1:] + "."
	if run.Detail != nil && *run.Detail != "" {
		d = *run.Detail + " " + d
	}
	return &d
}
