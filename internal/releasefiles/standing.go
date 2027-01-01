package releasefiles

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-release-service/internal/daemonproto"
	"qits.wohlben.eu/qits-release-service/internal/nodehome"
	"qits.wohlben.eu/qits-release-service/internal/nodescontrol"
	"qits.wohlben.eu/qits-release-service/internal/pglock"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/target"
	"qits.wohlben.eu/qits-release-service/internal/target/daemontarget"
)

// The kinds of standing containers.
const (
	PreparerKind = "PREPARER"
	Keeper       = "KEEPER"
)

const (
	// settleTime is how long another request has to be wanted before a container is
	// exchanged for it: in a deploy two versions of this service may want two.
	settleTime = 2 * time.Minute
	// refusedWait is the wait after a refusal, or after one that ended was started again.
	refusedWait = time.Minute
	// failedWait is the wait before an image that did not run is tried again.
	failedWait = 10 * time.Minute
	// requestedWait is how long a container that nodes-control does not know may still be
	// asked for by a call under way.
	requestedWait = time.Minute
)

func called(kind string) string {
	if kind == Keeper {
		return "keeper"
	}
	return "preparer"
}

// away is why a standing container takes no command now; "" when it does.
//
// The preparer's daemon has to be the one of the last request (qits-5451): the container
// from before runs on while the new one is made, and a command in it is cut off. The
// keeper's commands can be cut off anywhere, so it works on during its exchange.
func (s *Service) away(r store.ReleaseNodeStanding, found bool) string {
	what := "the " + called(r.Kind) + " of the node "
	switch {
	case !found || r.RequestHash == "":
		if r.Problem != "" {
			return what + "is not there yet: " + r.Problem
		}
		return "the node has no preparer yet"
	case r.Kind == PreparerKind && r.Exchanging:
		return target.ReplacingDetail
	}
	mark, connected := s.Daemon.DaemonSpec(r.ContainerID)
	switch {
	case !connected && r.Problem != "":
		return what + "does not run: " + r.Problem
	case !connected:
		return what + "is not connected; nodes-control says " + r.State
	case r.Kind == PreparerKind && mark != r.RequestHash:
		return target.ReplacingDetail
	}
	return ""
}

// Ready says whether the node can take a request: nil, or NotReady.
func (s *Service) Ready(ctx context.Context, nodeID string) error {
	if _, err := s.mirrorOf(ctx, nodeID); err != nil {
		return err
	}
	for _, kind := range []string{Keeper, PreparerKind} {
		if _, err := s.standing(ctx, nodeID, kind); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) preparer(r store.ReleaseNodeStanding, found bool) Preparer {
	p := Preparer{NodeID: r.NodeID, Why: s.away(r, found)}
	if r.RequestHash != "" {
		p.ContainerID = r.ContainerID
	}
	p.Replacing = p.Why == target.ReplacingDetail
	return p
}

// Preparer is the preparer of a node.
func (s *Service) Preparer(ctx context.Context, nodeID string) (Preparer, error) {
	r, err := s.q().GetNodeStanding(ctx, store.GetNodeStandingParams{NodeID: nodeID, Kind: PreparerKind})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return Preparer{}, err
	}
	r.NodeID = nodeID
	return s.preparer(r, err == nil), nil
}

// Preparers are the preparers that were asked for.
func (s *Service) Preparers(ctx context.Context) ([]Preparer, error) {
	rows, err := s.q().ListNodeStandings(ctx)
	if err != nil {
		return nil, err
	}
	var out []Preparer
	for _, r := range rows {
		if r.Kind == PreparerKind && r.RequestHash != "" {
			out = append(out, s.preparer(r, true))
		}
	}
	return out, nil
}

// Pending says that the preparer of the node is about to be exchanged, so no command
// starts there.
func (s *Service) Pending(ctx context.Context, nodeID string) bool {
	r, err := s.q().GetNodeStanding(ctx, store.GetNodeStandingParams{NodeID: nodeID, Kind: PreparerKind})
	return err == nil && r.Exchanging
}

// Sync exchanges the preparers that wait for it and in which nothing runs, at once.
func (s *Service) Sync(ctx context.Context) error {
	rows, err := s.q().ListNodeStandings(ctx)
	if err != nil || !slices.ContainsFunc(rows, func(r store.ReleaseNodeStanding) bool { return r.Kind == PreparerKind && r.Exchanging }) {
		return err
	}
	return s.Converge(ctx)
}

// Converge brings the standing containers of every node closer to what is wanted, side
// by side: a node that does not answer holds up no other.
func (s *Service) Converge(ctx context.Context) error {
	wanted := map[string]Node{}
	for _, list := range []func(context.Context) ([]Node, error){s.Nodes.Listed, s.Nodes.Kept} {
		nodes, err := list(ctx)
		if err != nil {
			return err // who is wanted is not known: nothing is given up
		}
		for _, n := range nodes {
			wanted[n.ID] = n
		}
	}
	rows, err := s.q().ListNodeStandings(ctx)
	if err != nil {
		return err
	}
	owed, err := s.q().ListDirectoryNodes(ctx)
	if err != nil {
		return err
	}
	nodes := maps.Clone(wanted)
	for _, r := range rows {
		if _, has := nodes[r.NodeID]; !has {
			nodes[r.NodeID] = Node{ID: r.NodeID, Name: r.NodeName}
		}
	}
	for _, id := range owed {
		if _, has := nodes[id]; !has {
			nodes[id] = Node{ID: id, Name: id}
		}
	}
	if len(nodes) == 0 {
		return nil
	}
	image, err := s.Image(ctx)
	if err != nil {
		s.log().Warn("the digest of the tools image could not be had; the nodes keep the one they have", "error", err)
	}
	var wg sync.WaitGroup
	for _, n := range nodes {
		_, used := wanted[n.ID]
		wg.Go(func() {
			if err := s.converge(ctx, n, image, used, slices.Contains(owed, n.ID)); err != nil && ctx.Err() == nil {
				s.log().Warn("the standing containers of a node could not be brought to what is wanted; it is tried again", "node", n.Name, "error", err)
			}
		})
	}
	wg.Wait()
	return nil
}

// converge: the preparer is there while requests use the node, and the keeper also while
// a directory has to be deleted there.
func (s *Service) converge(ctx context.Context, n Node, image string, used, owed bool) error {
	release, ok, err := pglock.For(s.DB).Try(ctx, "release-node:"+n.ID)
	if err != nil || !ok {
		return err
	}
	defer release()
	keeper, err := s.row(ctx, n, Keeper, used || owed)
	if err != nil {
		return err
	}
	if keeper != nil && (used || owed) {
		if err := s.keep(ctx, *keeper, image); err != nil {
			return err
		}
		if keeper, err = s.row(ctx, n, Keeper, true); err != nil {
			return err
		}
	}
	preparer, err := s.row(ctx, n, PreparerKind, used)
	if err != nil {
		return err
	}
	switch {
	case preparer != nil && used:
		// The image that the keeper runs is on the node. Another one is a pull of minutes,
		// and one that fails ends the container before it too (contract, 14).
		if keeper.ProvenImage == "" && preparer.Image == "" {
			return nil
		}
		return s.keep(ctx, *preparer, keeper.ProvenImage)
	case preparer != nil:
		return s.end(ctx, *preparer)
	case keeper != nil && !used && !owed:
		return s.end(ctx, *keeper)
	}
	return nil
}

func (s *Service) row(ctx context.Context, n Node, kind string, add bool) (*store.ReleaseNodeStanding, error) {
	q, key := s.q(), store.GetNodeStandingParams{NodeID: n.ID, Kind: kind}
	r, err := q.GetNodeStanding(ctx, key)
	if errors.Is(err, pgx.ErrNoRows) {
		if !add {
			return nil, nil
		}
		if err := q.AddNodeStanding(ctx, store.AddNodeStandingParams{NodeID: n.ID, Kind: kind, NodeName: n.Name, ContainerID: uuid.NewString()}); err != nil {
			return nil, err
		}
		r, err = q.GetNodeStanding(ctx, key)
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// hash names a request without what changes nothing in the container: its memory, which
// has a call of its own, and the login for the pull.
func hash(r nodescontrol.Request) string {
	r.MemoryMB, r.RegistryLogin = 0, nil
	b, _ := json.Marshal(r)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func (s *Service) later() *time.Time { t := s.now().Add(refusedWait); return &t }

func (s *Service) problem(ctx context.Context, r store.ReleaseNodeStanding, why string, retry *time.Time) error {
	return s.q().RefuseNodeStanding(ctx, store.RefuseNodeStandingParams{ContainerID: r.ContainerID, Problem: clip(why), RetryAt: retry})
}

// keep brings a standing container to image and to the request of today.
func (s *Service) keep(ctx context.Context, r store.ReleaseNodeStanding, image string) error {
	q := s.q()
	c, found, err := s.Containers.Container(ctx, r.ContainerID)
	if err != nil {
		return s.problem(ctx, r, err.Error(), r.RetryAt) // what runs there runs on
	}
	if found {
		if c.State == nodescontrol.StateEnding {
			return s.renew(ctx, r)
		}
		if err := q.SeeNodeStanding(ctx, store.SeeNodeStandingParams{ContainerID: r.ContainerID, State: c.State, Problem: clip(deref(c.Problem)), Now: s.now()}); err != nil {
			return err
		}
		if c.State == nodescontrol.StateNodeAway || c.State == nodescontrol.StateStopped || c.Wanted == nodescontrol.StateStopped {
			// Nothing can be done on a node that is away, and who stopped it has a reason.
			return nil
		}
	}
	mark, connected := s.Daemon.DaemonSpec(r.ContainerID)
	if connected && mark == r.RequestHash && r.Image != "" {
		if err := q.ProveNodeImage(ctx, store.ProveNodeImageParams{ContainerID: r.ContainerID, RequestHash: r.RequestHash}); err != nil {
			return err
		}
	}
	if c.State == nodescontrol.StateFailed && r.Image != "" && r.Image != r.ProvenImage && r.FailedImage != r.Image {
		s.log().Warn("an image does not run on a node; its container gets the one from before", "node", r.NodeName, "kind", called(r.Kind), "image", r.Image, "problem", deref(c.Problem))
		now := s.now()
		if err := q.FailNodeImage(ctx, store.FailNodeImageParams{ContainerID: r.ContainerID, FailedAt: now}); err != nil {
			return err
		}
		r.FailedImage, r.FailedAt = r.Image, &now
	}
	if r.RetryAt != nil && r.RetryAt.After(s.now()) {
		return nil
	}
	if image == "" || image == r.FailedImage && r.ProvenImage != "" && r.FailedAt != nil && s.now().Sub(*r.FailedAt) < failedWait {
		image = r.ProvenImage
	}
	if image == "" {
		if image = r.Image; image == "" {
			return s.problem(ctx, r, "the digest of the tools image could not be had", s.later())
		}
	}
	req, err := s.request(ctx, r, image)
	if err != nil {
		return s.problem(ctx, r, err.Error(), nil)
	}
	wanted := hash(req)
	req.Environment[daemonproto.EnvPreparerSpec] = wanted
	if r, err = q.WantNodeStanding(ctx, store.WantNodeStandingParams{ContainerID: r.ContainerID, WantedHash: wanted, Now: s.now()}); err != nil {
		return err
	}
	ended := found && slices.Contains([]string{nodescontrol.StateExited, nodescontrol.StateFailed, nodescontrol.StateGone}, c.State)
	switch {
	case !found || r.RequestHash == "":
		return s.put(ctx, r, req, wanted, false)
	case ended:
		s.log().Warn("a standing container of the releases ended; it is started again", "node", r.NodeName, "kind", called(r.Kind), "state", c.State, "problem", deref(c.Problem))
		return s.put(ctx, r, req, wanted, true)
	case r.RequestHash != wanted || r.Exchanging:
		// Exchanging with the same hash: an answer was lost, or it was to be given up.
		if !r.Exchanging && (r.WantedSince == nil || s.now().Sub(*r.WantedSince) < settleTime) {
			return s.reconcileMemory(ctx, r, c, req)
		}
		if r.Kind == PreparerKind {
			idle, err := s.idle(ctx, r)
			if err != nil || !idle {
				return err
			}
			r.Exchanging = true
		}
		return s.put(ctx, r, req, wanted, false)
	default:
		return s.reconcileMemory(ctx, r, c, req)
	}
}

// reconcileMemory adjusts a running keeper's memory limit in place when it differs from
// what is wanted (qits-6160): hash omits MemoryMB so a memory-only change would otherwise
// never reach an existing keeper, and a pending exchange waits settleTime. Preparers are
// left to internal/nodehome, which resizes them per command.
func (s *Service) reconcileMemory(ctx context.Context, r store.ReleaseNodeStanding, c nodescontrol.Container, req nodescontrol.Request) error {
	if r.Kind != Keeper || c.MemoryMB == req.MemoryMB {
		return nil
	}
	c, err := s.Containers.SetMemory(ctx, r.ContainerID, req.MemoryMB)
	if nodescontrol.Is(err, nodescontrol.CodeEnded) {
		return s.renew(ctx, r)
	}
	if err != nil {
		return s.refused(ctx, r, "the memory could not be changed", err)
	}
	s.log().Info("the memory of a standing container of the releases was changed", "node", r.NodeName, "kind", called(r.Kind), "memory_mb", req.MemoryMB)
	return s.q().SeeNodeStanding(ctx, store.SeeNodeStandingParams{ContainerID: r.ContainerID, State: c.State, Problem: clip(deref(c.Problem)), Now: s.now()})
}

func (s *Service) request(ctx context.Context, r store.ReleaseNodeStanding, image string) (nodescontrol.Request, error) {
	var req nodescontrol.Request
	if r.Kind == Keeper {
		status, err := s.statusVolume(ctx, r.NodeID)
		if err != nil {
			return req, err // one that is there keeps what it has
		}
		req = KeeperOf(r.NodeID, image, status)
	} else {
		m, err := s.mirrorOf(ctx, r.NodeID)
		if err != nil {
			return req, err // one that is there keeps the addresses it has
		}
		req = PreparerOf(r.NodeID, r.ContainerID, image, s.Environment, m)
	}
	env, secrets, err := s.Daemon.BuilderEnv(ctx, r.ContainerID)
	if err != nil {
		return req, fmt.Errorf("the token of the step daemon could not be had: %w", err)
	}
	maps.Copy(req.Environment, env)
	req.Environment[daemontarget.StepEnv] = daemontarget.StepCommand
	req.Secrets = secrets
	return req, nil
}

// idle lets no command start in the container any more, and then says whether one runs.
// A command is stored before the mark is looked at (daemontarget), and here it is the
// other way round: so one of the two sees the other, whichever replica it is in.
func (s *Service) idle(ctx context.Context, r store.ReleaseNodeStanding) (bool, error) {
	q := s.q()
	if !r.Exchanging {
		if err := q.SetNodeStandingExchanging(ctx, store.SetNodeStandingExchangingParams{ContainerID: r.ContainerID, Exchanging: true}); err != nil {
			return false, err
		}
		s.log().Info("the preparer of a node is exchanged once nothing runs in it", "node", r.NodeName)
	}
	n, err := q.CountNodeCommands(ctx, store.CountNodeCommandsParams{ContainerID: r.ContainerID, LongestSeconds: int32(nodehome.LongestCommand / time.Second)})
	if err != nil || n > 0 {
		return false, err
	}
	return true, nil
}

// put requests the container. start: it ended, and has to be started as well when the
// request alone does not do it.
func (s *Service) put(ctx context.Context, r store.ReleaseNodeStanding, req nodescontrol.Request, mark string, start bool) error {
	q := s.q()
	if s.Login != nil {
		login, err := s.Login(ctx, r.ContainerID)
		if err != nil {
			s.log().Warn("no login for the pull of the tools image; it is requested without one", "node", r.NodeName, "error", err)
		}
		req.RegistryLogin = login
	}
	if err := q.AskNodeStanding(ctx, store.AskNodeStandingParams{ContainerID: r.ContainerID, RequestedAt: s.now()}); err != nil {
		return err
	}
	c, err := s.Containers.Put(ctx, r.ContainerID, req)
	if l := req.RegistryLogin; nodescontrol.Refused(err) && l != nil && l.TokenID != "" && s.DropLogin != nil {
		s.DropLogin(ctx, l.TokenID)
	}
	if err == nil && start && slices.Contains([]string{nodescontrol.StateExited, nodescontrol.StateFailed, nodescontrol.StateGone}, c.State) {
		c, err = s.Containers.Start(ctx, r.ContainerID)
	}
	if nodescontrol.Is(err, nodescontrol.CodeEnded) {
		return s.renew(ctx, r)
	}
	if err != nil {
		return s.refused(ctx, r, "it could not be requested", err)
	}
	s.log().Info("a standing container of the releases was requested", "node", r.NodeName, "kind", called(r.Kind), "container", r.ContainerID, "generation", c.Generation, "image", req.Image)
	a := store.AcceptNodeStandingParams{ContainerID: r.ContainerID, RequestHash: mark, Image: req.Image, State: c.State, Problem: clip(deref(c.Problem))}
	if start {
		a.RetryAt = s.later() // one that ends again at once is not started again at once
	}
	return q.AcceptNodeStanding(ctx, a)
}

// refused stores why nodes-control did not do what was asked. After a refusal the
// container is as it was before. Without an answer nobody knows, and no command starts
// until it is known.
func (s *Service) refused(ctx context.Context, r store.ReleaseNodeStanding, what string, err error) error {
	s.log().Warn("nodes-control did not do what a standing container of the releases needs; it is asked again", "node", r.NodeName, "kind", called(r.Kind), "what", what, "error", err)
	var retry *time.Time
	if nodescontrol.Refused(err) {
		retry = s.later()
		if r.Exchanging {
			if err := s.q().SetNodeStandingExchanging(ctx, store.SetNodeStandingExchangingParams{ContainerID: r.ContainerID, Exchanging: false}); err != nil {
				return err
			}
		}
	}
	return s.problem(ctx, r, what+": "+err.Error(), retry)
}

// renew gives the node a new container: the one it had was given up for good.
func (s *Service) renew(ctx context.Context, r store.ReleaseNodeStanding) error {
	id := uuid.NewString()
	s.log().Warn("a standing container of the releases was given up; a new one is requested", "node", r.NodeName, "kind", called(r.Kind), "container", r.ContainerID, "new", id)
	n, err := s.q().RenewNodeStanding(ctx, store.RenewNodeStandingParams{NewID: id, ContainerID: r.ContainerID})
	if err != nil || n == 0 {
		return err
	}
	s.Kick()
	return s.forgetContainer(ctx, r.ContainerID)
}

// forgetContainer deletes what is known of the commands of a container that was given up.
func (s *Service) forgetContainer(ctx context.Context, id string) error {
	if _, err := s.q().DropNodeCommands(ctx, store.DropNodeCommandsParams{ContainerID: id, Before: s.now().Add(time.Hour)}); err != nil {
		return err
	}
	return s.Daemon.ForgetBuilder(ctx, id)
}

// end gives a container up that nothing needs any more, once no command runs in it.
func (s *Service) end(ctx context.Context, r store.ReleaseNodeStanding) error {
	if r.Kind == PreparerKind {
		idle, err := s.idle(ctx, r)
		if err != nil || !idle {
			return err
		}
	}
	if r.RequestedAt != nil {
		found, err := s.Containers.GiveUp(ctx, r.ContainerID)
		if err != nil && !nodescontrol.Is(err, nodescontrol.CodeEnded) {
			return s.problem(ctx, r, "it could not be given up: "+err.Error(), nil)
		}
		if err == nil && !found && s.now().Sub(*r.RequestedAt) < requestedWait {
			return nil // a request whose answer was lost may still be on its way
		}
	}
	if err := s.forgetContainer(ctx, r.ContainerID); err != nil {
		return err
	}
	s.log().Info("a standing container of the releases was given up", "node", r.NodeName, "kind", called(r.Kind), "container", r.ContainerID)
	return s.q().DeleteNodeStanding(ctx, r.ContainerID)
}

// Socket says whether a release container mounts the
// socket of its node's image builder (imagebuilder.Service.InRelease).
func (s *Service) Socket(ctx context.Context, containerID string) (bool, error) {
	socket, err := s.q().NodeContainerSocket(ctx, containerID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return socket, err
}

// Used says whether releases run on a node (imagebuilder.Service.WithSocket).
func (s *Service) Used(ctx context.Context, nodeID string) bool {
	_, err := s.q().GetNodeStanding(ctx, store.GetNodeStandingParams{NodeID: nodeID, Kind: PreparerKind})
	return err == nil
}
