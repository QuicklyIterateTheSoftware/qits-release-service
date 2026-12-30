package queue

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/enum"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/system"
)

// The targets' standing release preparers and what each of them runs
// (qits-4253): the preparer's lease is qits-system's, which step each of its
// commands is only this service knows. The lease's spec, environment and
// command lines stay out of the answer.

// PreparerView is one target's preparer as GET /preparers answers it.
type PreparerView = apigen.ReleasePreparerDto

// PreparerCommand is one step in a preparer.
type PreparerCommand = apigen.ReleasePreparerCommandDto

// PreparersAnswer is the read of every preparer.
type PreparersAnswer = apigen.ReleasePreparersDto

// Preparers reads the release preparers at qits-system.
type Preparers interface {
	Preparers(ctx context.Context) ([]system.Preparer, error)
}

// ErrNoPreparers says that qits-system could not be read: what the preparers
// are is not known, which is not the same as none.
var ErrNoPreparers = errors.New("queue: the release preparers could not be read from qits-system")

// preparersFor is how long the preparers read once are kept, as the leases
// are (usesFor).
const preparersFor = 5 * time.Second

// lastCommandAmong is how many of the newest step runs the last finished
// commands are looked for in.
const lastCommandAmong = 2000

// preparers are the preparers at qits-system, kept for preparersFor. An older
// reading never stands in for a failed one.
func (r *Reader) preparers(ctx context.Context) ([]system.Preparer, error) {
	if r.Preparers == nil {
		return nil, ErrNoPreparers
	}
	r.preparersMu.Lock()
	defer r.preparersMu.Unlock()
	if r.preparersRead != nil && r.now().Sub(r.preparersAt) < preparersFor {
		return r.preparersRead, nil
	}
	got, err := r.Preparers.Preparers(ctx)
	if system.IsPartial(err) {
		r.log().Warn("the preparers could not be read from qits-system; only those of nodes-control are answered", "error", err)
	} else if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrNoPreparers, err)
	}
	if got == nil {
		got = []system.Preparer{}
	}
	r.preparersRead, r.preparersAt = got, r.now()
	return got, nil
}

// ReadPreparers answers every target's preparer with what runs, waits and
// last finished there, by target name; ErrNoPreparers when qits-system does
// not answer.
func (r *Reader) ReadPreparers(ctx context.Context) (PreparersAnswer, error) {
	got, err := r.preparers(ctx)
	if err != nil {
		return PreparersAnswer{}, err
	}
	out := PreparersAnswer{Preparers: make([]PreparerView, 0, len(got))}
	if len(got) == 0 {
		return out, nil
	}
	q := store.Open(r.DB)
	live, err := q.ListPreparerLiveCommands(ctx)
	if err != nil {
		return PreparersAnswer{}, err
	}
	last, err := q.ListPreparerLastCommands(ctx, lastCommandAmong)
	if err != nil {
		return PreparersAnswer{}, err
	}
	commands := map[string][]PreparerCommand{}
	for _, c := range live {
		if c.TargetID != nil {
			commands[*c.TargetID] = append(commands[*c.TargetID], liveCommand(c))
		}
	}
	lasts := map[string]*PreparerCommand{}
	for _, c := range last {
		lasts[*c.TargetID] = &PreparerCommand{StepID: c.ID, RequestQualifiedID: c.QualifiedID, ProjectSlug: c.ProjectSlug, Repository: c.RepoName,
			Phase: c.Phase, Step: c.Step, State: enum.Of(apigen.ParseReleasePreparerCommandDtoState, c.State), Detail: c.Detail, StartedAt: c.StartedAt, FinishedAt: c.FinishedAt, MemoryMb: c.MemoryMb}
	}
	names := r.targetNames(ctx)
	// By target, so that those without a name keep their order below; a copy,
	// as got is kept for the next read.
	got = slices.Clone(got)
	slices.SortStableFunc(got, func(a, b system.Preparer) int { return cmp.Compare(a.TargetID, b.TargetID) })
	for _, p := range got {
		v := PreparerView{LeaseID: p.LeaseID, State: p.State, Detail: text0(p.Detail),
			MemoryHeldMb: int32(p.HeldMB), MemoryAskedMb: int32(p.AskedMB), MemoryLimitMb: limitOf(p.LimitMB), StartedAt: p.StartedAt,
			Commands:   []PreparerCommand{},
			TargetName: nil, LastCommand: nil}
		if n := names[p.TargetID]; n != "" {
			v.TargetName = &n
		}
		// While a preparer is replaced a target may have two: the commands
		// are shown once, at the first, which the steps are sent to
		// (systemtarget.Target.Preparer).
		if cs, ok := commands[p.TargetID]; ok {
			slices.SortStableFunc(cs, byTurn)
			v.Commands = cs
			delete(commands, p.TargetID)
		}
		if l, ok := lasts[p.TargetID]; ok {
			v.LastCommand = l
			delete(lasts, p.TargetID)
		}
		out.Preparers = append(out.Preparers, v)
	}
	slices.SortStableFunc(out.Preparers, func(a, b PreparerView) int {
		// Those whose target has no name last.
		return cmp.Or(cmp.Compare(unnamed(a), unnamed(b)), cmp.Compare(text(a.TargetName), text(b.TargetName)))
	})
	return out, nil
}

func limitOf(mb *int) *int32 {
	if mb == nil {
		return nil
	}
	return ptr(int32(*mb))
}

func unnamed(v PreparerView) int {
	if v.TargetName == nil {
		return 1
	}
	return 0
}

// liveCommand is the view of a live step in a preparer, RUNNING as the step
// reads group it (GroupOf).
func liveCommand(c store.ListPreparerLiveCommandsRow) PreparerCommand {
	v := PreparerCommand{StepID: c.ID, RequestQualifiedID: c.QualifiedID, ProjectSlug: c.ProjectSlug, Repository: c.RepoName,
		Phase: c.Phase, Step: c.Step, State: apigen.ReleasePreparerCommandDtoStateWaiting, Detail: c.Detail, MemoryMb: c.MemoryMb,
		StartedAt: nil, FinishedAt: nil}
	if GroupOf(store.ReleaseStepRun{State: c.State, GrantedAt: c.GrantedAt, StartedAt: c.StartedAt}) == Running {
		v.State, v.StartedAt = apigen.ReleasePreparerCommandDtoStateRunning, c.StartedAt
		if v.StartedAt == nil {
			v.StartedAt = c.GrantedAt
		}
	}
	return v
}

// byTurn orders a preparer's commands: the running ones by start, then the
// waiting ones as they were planned, which is the query's order.
func byTurn(a, b PreparerCommand) int {
	switch {
	case a.State != b.State:
		return cmp.Compare(a.State.String(), b.State.String()) // RUNNING before WAITING
	case a.StartedAt != nil && b.StartedAt != nil:
		return a.StartedAt.Compare(*b.StartedAt)
	}
	return 0
}
