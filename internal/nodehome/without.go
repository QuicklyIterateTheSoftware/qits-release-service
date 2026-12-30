package nodehome

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-system-golib/leases"
)

// The listed nodes work while qits-system is down (qits-5960). It is still asked, for the nodes
// that are not listed, for the leases that are left, and for what only it knows of a listed node:
// its quarantine and its own maintenance windows. But when it does not answer, everything that
// is of nodes-control goes on, and what is of qits-system waits as before.

const (
	// answersIn is how long qits-system gets for an answer that something here can do without.
	answersIn = 10 * time.Second
	// silentFor is how long it is not asked again after it gave none: a pass asks many times.
	silentFor = 10 * time.Second
)

// silent says whether qits-system gave no answer of its own.
func silent(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	r, ok := errors.AsType[*leases.Refused](err)
	return !ok || r.Status == 0 || r.Status >= http.StatusInternalServerError
}

// ofFirst asks qits-system for something that is not needed for the listed nodes.
func (s *Service) ofFirst(ctx context.Context, ask func(ctx context.Context) error) error {
	s.mu.Lock()
	err, at := s.silentErr, s.silentAt
	s.mu.Unlock()
	if err != nil && s.now().Sub(at) < silentFor {
		return err
	}
	within, stop := context.WithTimeout(ctx, answersIn)
	defer stop()
	err = ask(within)
	if ctx.Err() != nil {
		return err
	}
	s.mu.Lock()
	was := s.silentErr
	if s.silentErr = nil; err != nil && silent(err) {
		s.silentErr, s.silentAt = err, s.now()
	}
	is := s.silentErr
	s.mu.Unlock()
	switch {
	case was == nil && is != nil:
		s.log().Warn("qits-system does not answer: the listed nodes go on without it, by the quarantines and maintenance windows that it named last; releases on other nodes wait", "error", err)
	case was != nil && is == nil:
		s.log().Info("qits-system answers again")
	}
	return err
}

// Targets are the nodes as qits-system has them (queue.ReleaseTargets).
func (s *Service) Targets() interface {
	ReleaseTargets(ctx context.Context) ([]system.ReleaseTarget, error)
	TargetNames(ctx context.Context) (map[string]string, error)
} {
	return targets{s}
}

type targets struct{ s *Service }

// ReleaseTargets answers a system.Partial with the listed nodes when qits-system is silent.
func (t targets) ReleaseTargets(ctx context.Context) ([]system.ReleaseTarget, error) {
	listed, err := t.s.Listed(ctx)
	if err != nil {
		return nil, err
	}
	return t.s.targets(ctx, listed)
}

// targets are the nodes as qits-system has them. When it does not answer they are nodes, with
// the quarantine and the window that it named last: nodes-control has no quarantine yet
// (nodes-145), so nobody else would keep a release off a node that failed its health check.
func (s *Service) targets(ctx context.Context, nodes []Node) ([]system.ReleaseTarget, error) {
	if len(nodes) == 0 {
		return s.QitsSystem.ReleaseTargets(ctx)
	}
	var got []system.ReleaseTarget
	err := s.ofFirst(ctx, func(ctx context.Context) (err error) {
		got, err = s.QitsSystem.ReleaseTargets(ctx)
		return err
	})
	if err == nil {
		s.mu.Lock()
		s.lastTargets = slices.Clone(got)
		s.mu.Unlock()
		return got, nil
	}
	leased, lerr := s.q().CountLeaseHomeRequests(ctx)
	if lerr != nil {
		return nil, lerr
	}
	s.mu.Lock()
	last := s.lastTargets
	s.mu.Unlock()
	out := make([]system.ReleaseTarget, 0, len(nodes))
	for _, n := range nodes {
		one := system.ReleaseTarget{ID: n.ID, Name: n.Name}
		if at := slices.IndexFunc(last, func(t system.ReleaseTarget) bool { return t.ID == n.ID }); at >= 0 {
			one.Quarantined, one.Maintenance = last[at].Quarantined, last[at].Maintenance
			if m := one.Maintenance; m != nil && m.Until != nil && !m.Until.After(s.now()) {
				one.Maintenance = nil
			}
		}
		for _, l := range leased {
			if l.TargetID == n.ID {
				one.Provisioned = int(l.Requests)
			}
		}
		out = append(out, one)
	}
	return out, &system.Partial{Err: err}
}

// TargetNames are the names of the nodes by id: qits-system's, and without it the ones that it
// said last, with the nodes of this home.
func (t targets) TargetNames(ctx context.Context) (map[string]string, error) {
	s := t.s
	names, ok := s.QitsSystem.(interface {
		TargetNames(ctx context.Context) (map[string]string, error)
	})
	nodes, err := s.nodes(ctx)
	if err != nil {
		return nil, err
	}
	if len(nodes) == 0 && ok {
		return names.TargetNames(ctx)
	}
	var got map[string]string
	if ok {
		if err := s.ofFirst(ctx, func(ctx context.Context) (err error) {
			got, err = names.TargetNames(ctx)
			return err
		}); err == nil {
			s.mu.Lock()
			s.lastNames = got
			s.mu.Unlock()
		}
	}
	s.mu.Lock()
	out := maps.Clone(s.lastNames)
	s.mu.Unlock()
	if out == nil {
		out = map[string]string{}
	}
	for _, n := range nodes {
		if out[n.ID] == "" {
			out[n.ID] = n.Name
		}
	}
	return out, nil
}
