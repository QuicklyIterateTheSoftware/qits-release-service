package imagebuilder

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-release-service/internal/nodescontrol"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/target"
)

// minFree is what must be free on the disk of a builder's store for a build to start.
const minFree = 20 << 30

// freeAge is how long one answer about the free space of the nodes is used.
const freeAge = 30 * time.Second

type freeSpace struct {
	at    time.Time
	bytes int64
	known bool
}

var _ target.SharedBuilder = (*Service)(nil)

func usable(r store.ReleaseImageBuilder) bool {
	return r.Enabled && !r.Ending && r.RequestHash != nil && !r.Exchanging && r.Address != ""
}

// comesBack says whether the builder takes no builds only because its container is being
// requested anew, and not for too long.
func (s *Service) comesBack(r store.ReleaseImageBuilder) bool {
	return r.Enabled && !r.Ending && r.ExchangingSince != nil && s.now().Sub(*r.ExchangingSince) < exchangeWait
}

// Ready says whether image builds on the node get its builder now.
func (s *Service) Ready(ctx context.Context, node string) bool {
	r, err := s.q().GetImageBuilder(ctx, node)
	return err == nil && usable(r)
}

// HasSocket says whether a container that is requested now is to mount the socket of the
// node's builder. It keeps what it gets then for as long as it lives, so also while the
// builder is exchanged: while that one waits for its last builds, when it still has its
// address, and while it comes back. The mount is the directory of a volume, not the file
// in it: a container starts without the socket being there.
func (s *Service) HasSocket(ctx context.Context, node string) bool {
	r, err := s.q().GetImageBuilder(ctx, node)
	return err == nil && r.Enabled && !r.Ending && r.RequestHash != nil && r.Socket && (r.Address != "" || s.comesBack(r))
}

// SocketReady says whether builds that come through the socket get the node's builder now.
func (s *Service) SocketReady(ctx context.Context, node string) bool {
	r, err := s.q().GetImageBuilder(ctx, node)
	return err == nil && usable(r) && r.Socket
}

// Wanted says whether the node is switched on: its builder, when it takes no builds now,
// comes back. Also while that cannot be read.
func (s *Service) Wanted(ctx context.Context, node string) bool {
	r, err := s.q().GetImageBuilder(ctx, node)
	return err == nil && r.Enabled || err != nil && !errors.Is(err, pgx.ErrNoRows)
}

// place is where a release container is: with qits-system's runner, or with nodes-control.
type place struct{ ofNodes, socket bool }

func (s *Service) placeOf(ctx context.Context, lease string) (p place, err error) {
	if s.InRelease != nil {
		p.ofNodes, p.socket, err = s.InRelease(ctx, lease)
	}
	return p, err
}

// elsewhere is a build that gets no builder of this service: the runner's, which a
// container of nodes-control cannot reach. That one builds by itself.
func (s *Service) elsewhere(ctx context.Context, p place, lease, build, image string) (string, string, error) {
	if p.ofNodes {
		return "", "", fmt.Errorf("%w: the container has no image builder of its node", target.ErrNoSharedBuilder)
	}
	return s.Runner.BeginImageBuild(ctx, lease, build, image)
}

// BeginImageBuild implements target.SharedBuilder: the builder of a node that is
// switched on and has one, else the runner's as if there were none here.
//
// A build is stored before it gets the address, in one transaction with a look at the
// builder's row. So an exchange or a clean-up sees it, or it sees the exchange.
func (s *Service) BeginImageBuild(ctx context.Context, lease, build, image string) (string, string, error) {
	in, err := s.placeOf(ctx, lease)
	if err != nil {
		return "", "", err
	}
	if in.ofNodes && !in.socket {
		return s.elsewhere(ctx, in, lease, build, image)
	}
	fits := func(r store.ReleaseImageBuilder) bool { return usable(r) && (!in.ofNodes || r.Socket) }
	place, err := s.q().SharedBuildPlace(ctx, lease)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", "", err
	}
	if err != nil || place.TargetID == nil {
		return s.elsewhere(ctx, in, lease, build, image)
	}
	r, err := s.q().GetImageBuilder(ctx, *place.TargetID)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && !r.Enabled {
		return s.elsewhere(ctx, in, lease, build, image)
	}
	if err != nil {
		return "", "", err
	}
	if fits(r) {
		if why := s.short(ctx, r); why != "" {
			if err := s.askClean(ctx, r.NodeID); err != nil {
				return "", "", err
			}
			return "", "", fmt.Errorf("%w: %s", target.ErrNotReady, why)
		}
	}
	address, ended, fresh, comes := "", false, false, false
	err = s.tx(ctx, func(q *store.Queries) error {
		r, err := q.LockImageBuilder(ctx, *place.TargetID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		b, err := q.GetSharedBuild(ctx, store.GetSharedBuildParams{LeaseID: lease, BuildID: build})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		began := err == nil
		if ended = began && b.EndedAt != nil; ended {
			return nil
		}
		if began && b.ContainerID == r.ContainerID && r.Address != "" {
			// Asked again: the one it was given, also when no new build gets it.
			address = r.Address
			return nil
		}
		if began || !fits(r) {
			comes = in.ofNodes && in.socket && s.comesBack(r)
			return nil
		}
		address, fresh = r.Address, true
		return q.BeginSharedBuild(ctx, store.BeginSharedBuildParams{LeaseID: lease, BuildID: build, ContainerID: r.ContainerID,
			RequestID: place.RequestID, Image: image, StartedAt: s.now()})
	})
	if err != nil {
		return "", "", err
	}
	if ended {
		return "", "it has ended already", nil
	}
	if comes {
		// Its own builder has an empty store, and takes minutes for what is seconds here.
		return "", "", fmt.Errorf("%w: the image builder of %s is being exchanged", target.ErrNotReady, r.NodeName)
	}
	if address == "" {
		if s.OnRunner != nil && !s.OnRunner(r.NodeName) {
			return "", "", fmt.Errorf("%w: the image builder of %s is not there now", target.ErrNoSharedBuilder, r.NodeName)
		}
		return s.elsewhere(ctx, in, lease, build, image)
	}
	if in.ofNodes {
		return Shared, "", nil
	}
	// The runner joins a lease to the network of both builders.
	joined, why, err := s.Runner.BeginImageBuild(ctx, lease, build, image)
	if err != nil && !errors.Is(err, target.ErrNoSharedBuilder) {
		// It may have been joined. The build is asked for again, or ended.
		return "", "", err
	}
	if err != nil || joined == "" {
		if fresh {
			if ferr := s.q().ForgetSharedBuild(ctx, store.ForgetSharedBuildParams{LeaseID: lease, BuildID: build}); ferr != nil {
				return "", "", ferr
			}
		}
		return "", why, err
	}
	return address, "", nil
}

// EndImageBuild implements target.SharedBuilder. The clean-up it asks for runs by
// itself: nothing waits for it.
func (s *Service) EndImageBuild(ctx context.Context, lease, build string) error {
	nodes, err := s.q().EndSharedBuild(ctx, store.EndSharedBuildParams{LeaseID: lease, BuildID: build, EndedAt: s.now()})
	if err != nil {
		return err
	}
	if len(nodes) > 0 {
		s.init()
		poke(s.cleanKick)
	}
	if in, err := s.placeOf(ctx, lease); err != nil || in.ofNodes {
		return err
	}
	return s.Runner.EndImageBuild(ctx, lease, build)
}

func (s *Service) askClean(ctx context.Context, node string) error {
	if err := s.q().AskImageClean(ctx, store.AskImageCleanParams{AskedAt: s.now(), NodeID: &node}); err != nil {
		return err
	}
	s.init()
	poke(s.cleanKick)
	return nil
}

// short is why no build may start in r: its disk is short. nodes-control names a
// node's file systems by where they are mounted, and the store is a volume somewhere on
// one of them: it is the one of the store's own size (clean.go read that). "" also
// while that is not known: the runner looks at the same disk.
func (s *Service) short(ctx context.Context, r store.ReleaseImageBuilder) string {
	s.mu.Lock()
	f := s.free[r.NodeID]
	s.mu.Unlock()
	if now := s.now(); now.Sub(f.at) >= freeAge {
		f = freeSpace{at: now}
		all, err := s.Nodes.Resources(ctx)
		if err != nil {
			s.log().Warn("the free space of a node could not be read; an image build starts without that check", "node", r.NodeName, "error", err)
		}
		for _, n := range all {
			if n.NodeID == r.NodeID && n.State == nodescontrol.StateCurrent {
				f.bytes, f.known = freeOf(n.FileSystems, r.DiskBytes)
			}
		}
		s.mu.Lock()
		if s.free == nil {
			s.free = map[string]freeSpace{}
		}
		s.free[r.NodeID] = f
		s.mu.Unlock()
	}
	if !f.known || f.bytes >= minFree {
		return ""
	}
	return fmt.Sprintf("the disk of the image builder on %s has %.1f GiB free, and an image build starts only with %d GiB; what nothing needs is being deleted there",
		r.NodeName, float64(f.bytes)/(1<<30), minFree>>30)
}

// freeOf is the free space of the file system that has size bytes; of several, the
// least. known is false when none has.
func freeOf(systems []nodescontrol.FileSystem, size int64) (free int64, known bool) {
	free = math.MaxInt64
	for _, f := range systems {
		if size > 0 && math.Abs(float64(f.SizeBytes-size)) <= 0.02*float64(size) {
			free, known = min(free, f.AvailableBytes), true
		}
	}
	return free, known
}
