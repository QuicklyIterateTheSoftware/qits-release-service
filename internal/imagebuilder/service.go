// Package imagebuilder keeps one shared image builder (BuildKit) on each node that
// is switched on for it, requested from nodes-control (qits-5760).
//
// The setting is a row of release_image_builder: `qits release-request
// image-builders set` makes it, `... off` switches it off. Without a row nothing
// here calls anybody, and an image build gets the builder of qits-system's runner as
// before (Service.Runner).
//
// Converge brings a node's builder to what is wanted, one process at a time. The
// container's id is stored before nodes-control is asked for it, and the same request
// with the same id changes nothing there, so a lost answer or a crash is repaired by
// asking again. builds.go gives builds the builder, clean.go cleans its store,
// warm.go fills it ahead of time.
package imagebuilder

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-release-service/internal/nodescontrol"
	"qits.wohlben.eu/qits-release-service/internal/pglock"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/target"
)

const (
	// DefaultMemoryMB is a builder's memory where the setting names none.
	DefaultMemoryMB = 6144
	// Interval is how often every builder is looked at.
	Interval = 15 * time.Second
	// settleTime is how long another request has to be wanted before the container is
	// exchanged for it: in a deploy two versions of this service may want two.
	settleTime = 2 * time.Minute
	// exchangePatience is how long an exchange waits for a moment without builds;
	// then no new build starts in the builder, and it is exchanged after the last.
	exchangePatience = time.Hour
	// exchangeWait is how long image builds wait for a builder that is requested anew.
	// Then they build without it: it may not come back.
	exchangeWait = 5 * time.Minute
	// refusedWait is the wait after a refusal or a start.
	refusedWait = time.Minute
	// requestedWait is how long a container that nodes-control does not know may
	// still be asked for by a call under way.
	requestedWait = time.Minute
	// strayAfter is how old a build has to be before it can count as one nobody ends.
	strayAfter = 10 * time.Minute
)

// Nodes is the part of nodes-control the service calls (nodescontrol.Client).
type Nodes interface {
	Put(ctx context.Context, id string, r nodescontrol.Request) (nodescontrol.Container, error)
	Container(ctx context.Context, id string) (c nodescontrol.Container, found bool, err error)
	Start(ctx context.Context, id string) (nodescontrol.Container, error)
	SetMemory(ctx context.Context, id string, mb int) (nodescontrol.Container, error)
	Stop(ctx context.Context, id string) error
	RemoveVolume(ctx context.Context, id, name string) error
	GiveUp(ctx context.Context, id string) (found bool, err error)
	ImageCache(ctx context.Context, node string) (string, error)
	Resources(ctx context.Context) ([]nodescontrol.Resources, error)
}

// Daemon runs commands in a builder, through its step daemon (daemontarget.Target).
type Daemon interface {
	BuilderEnv(ctx context.Context, containerID string) (env, secrets map[string]string, err error)
	DaemonConnected(containerID string) bool
	Run(ctx context.Context, containerID string, e target.Exec) (target.ExecState, error)
	State(ctx context.Context, containerID, execID string) (target.ExecState, error)
	Log(ctx context.Context, containerID, execID, after string) (target.LogPage, error)
	Cancel(ctx context.Context, containerID, execID string) error
	ForgetCommand(ctx context.Context, containerID, key string)
	ForgetBuilder(ctx context.Context, containerID string) error
}

// Service keeps the builders. The zero value of each optional field is said there.
type Service struct {
	DB     *db.Pool
	Nodes  Nodes
	Daemon Daemon
	// Runner is qits-system's runner: the builder of every node without one here, and
	// what joins a release container to the network of the builder for a build.
	Runner target.SharedBuilder
	// OnRunner says whether the node named so builds on its runner's builder when it is
	// not switched on here (QITS_RELEASE_SHARED_BUILDERS); nil: every one does.
	OnRunner func(node string) bool
	// WithSocket says whether the builder of a node also makes its socket, for containers
	// that nodes-control has (qits-5342); nil: none does.
	WithSocket func(ctx context.Context, nodeID string) bool
	// InRelease says whether nodes-control has a release container, which the runner then
	// cannot join to a network, and whether it mounts the socket; nil: it has none.
	InRelease func(ctx context.Context, containerID string) (ofNodes, socket bool, err error)
	// Pins are the images that qits-maintenance found named; nil: nothing is deleted.
	Pins Pins
	// Image is the tools image by its digest, and Login one for its pull, nil when the
	// pull needs none or it cannot be had.
	Image func(ctx context.Context) (string, error)
	Login func(ctx context.Context, containerID string) (*nodescontrol.RegistryLogin, error)
	// Registry is the platform's registry host.
	Registry string
	// Names are the nodes qits-system has, by id.
	Names  func(ctx context.Context) map[string]string
	Logger *slog.Logger
	Now    func() time.Time
	// Poll is how often a command in a builder is looked at; a second when 0.
	Poll time.Duration

	once      sync.Once
	kick      chan struct{}
	cleanKick chan struct{}
	warmKick  chan struct{}

	mu       sync.Mutex
	pinsRead time.Time
	free     map[string]freeSpace
	// warm is the images that were unpacked ahead of time, by container (warmed).
	warm map[string]map[string]time.Time
}

func (s *Service) log() *slog.Logger {
	if s.Logger != nil {
		return s.Logger
	}
	return slog.Default()
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

func (s *Service) q() *store.Queries { return store.Open(s.DB) }

func (s *Service) init() {
	s.once.Do(func() {
		s.kick, s.cleanKick, s.warmKick = make(chan struct{}, 1), make(chan struct{}, 1), make(chan struct{}, 1)
	})
}

func poke(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// Kick has every builder looked at now.
func (s *Service) Kick() { s.init(); poke(s.kick) }

// Run looks at every builder every Interval, and cleans and fills the stores beside
// it, until ctx ends. A clean-up may take minutes and holds up neither a build nor this.
func (s *Service) Run(ctx context.Context) {
	s.init()
	go s.loop(ctx, s.cleanKick, "the stores of the image builders could not be looked at", s.CleanOwed)
	go s.loop(ctx, s.warmKick, "the base images of the image builders could not be looked at", s.WarmUp)
	s.loop(ctx, s.kick, "the image builders could not be looked at", s.Converge)
}

func (s *Service) loop(ctx context.Context, kick chan struct{}, failed string, pass func(context.Context) error) {
	tick := time.NewTicker(Interval)
	defer tick.Stop()
	for {
		if err := pass(ctx); err != nil && ctx.Err() == nil {
			s.log().Warn(failed+"; it is tried again", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-kick:
		}
	}
}

// Converge brings every builder closer to what is wanted, side by side: a node that
// does not answer holds up no other.
func (s *Service) Converge(ctx context.Context) error {
	rows, err := s.q().ListImageBuilders(ctx)
	if err != nil || len(rows) == 0 {
		return err
	}
	s.refreshPins(ctx)
	var wg sync.WaitGroup
	for _, r := range rows {
		wg.Go(func() {
			if err := s.converge(ctx, r.NodeID); err != nil && ctx.Err() == nil {
				s.log().Warn("the image builder of a node could not be brought to what is wanted; it is tried again", "node", r.NodeName, "error", err)
			}
		})
	}
	wg.Wait()
	return nil
}

func (s *Service) converge(ctx context.Context, node string) error {
	release, ok, err := pglock.For(s.DB).Try(ctx, "image-builder:"+node)
	if err != nil || !ok {
		return err
	}
	defer release()
	q := s.q()
	// Read under the lock: what was listed before may be older.
	r, err := q.GetImageBuilder(ctx, node)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	now := s.now()
	stray, err := q.EndStraySharedBuilds(ctx, store.EndStraySharedBuildsParams{Now: now, ContainerID: r.ContainerID, Before: now.Add(-strayAfter)})
	if err != nil {
		return err
	}
	if stray > 0 {
		if err := q.AskImageClean(ctx, store.AskImageCleanParams{AskedAt: now, NodeID: &node}); err != nil {
			return err
		}
	}
	if !r.Enabled || r.Ending {
		return s.off(ctx, r)
	}
	return s.on(ctx, r)
}

func (s *Service) on(ctx context.Context, r store.ReleaseImageBuilder) error {
	q := s.q()
	c, found, err := s.Nodes.Container(ctx, r.ContainerID)
	if err != nil {
		// What runs there runs on: nothing is known to have changed.
		return q.RefuseImageBuilder(ctx, store.RefuseImageBuilderParams{NodeID: r.NodeID, ContainerID: r.ContainerID, Problem: clip(err.Error()), RetryAt: r.RetryAt})
	}
	if found {
		if c.State == nodescontrol.StateEnding {
			return s.renew(ctx, r)
		}
		if err := s.see(ctx, r, c); err != nil {
			return err
		}
		if c.State == nodescontrol.StateNodeAway || c.State == nodescontrol.StateStopped || c.Wanted == nodescontrol.StateStopped {
			// Nothing can be done on a node that is away, and who stopped it has a reason.
			return nil
		}
	}
	if r.RetryAt != nil && r.RetryAt.After(s.now()) {
		return nil
	}
	ended := found && slices.Contains([]string{nodescontrol.StateExited, nodescontrol.StateFailed, nodescontrol.StateGone}, c.State)
	// First, as all else may wait for the builds for long. What is requested below has
	// the new memory anyway.
	if found && !ended && r.RequestHash != nil && c.MemoryMB != int(r.MemoryMb) {
		c, err := s.Nodes.SetMemory(ctx, r.ContainerID, int(r.MemoryMb))
		if err != nil {
			return s.refused(ctx, r, "the memory could not be changed", err)
		}
		s.log().Info("the memory of a node's image builder was changed", "node", r.NodeName, "memory_mb", r.MemoryMb)
		if err := s.see(ctx, r, c); err != nil {
			return err
		}
	}
	req, err := s.request(ctx, &r)
	if err != nil {
		return q.RefuseImageBuilder(ctx, store.RefuseImageBuilderParams{NodeID: r.NodeID, ContainerID: r.ContainerID, Problem: clip(err.Error()), RetryAt: s.later()})
	}
	wanted := hash(req)
	r, err = q.WantImageBuilder(ctx, store.WantImageBuilderParams{WantedHash: wanted, Now: s.now(), NodeID: r.NodeID, ContainerID: r.ContainerID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	switch {
	case !found || r.RequestHash == nil:
		return s.put(ctx, r, req, false)
	case ended:
		// No build runs in it, so an exchange that waits for them is made at once too.
		s.log().Warn("the image builder of a node ended; it is started again", "node", r.NodeName, "state", c.State, "problem", deref(c.Problem))
		return s.put(ctx, r, req, true)
	case *r.RequestHash != wanted || r.Exchanging:
		// Exchanging with the same hash: the answer to the exchange was lost, and what
		// is wanted has changed back since.
		ready, err := s.mayExchange(ctx, r)
		if err != nil || !ready {
			return err
		}
		r.Exchanging = true // what mayExchange stored, for a refusal to take back
		return s.put(ctx, r, req, false)
	}
	return nil
}

func (s *Service) later() *time.Time { t := s.now().Add(refusedWait); return &t }

// see stores what nodes-control says of the container. The name is in the inspect
// document, which only Container's answer has, and not at once: without it one that runs
// keeps its address. A new generation begins without one (AcceptImageBuilder).
func (s *Service) see(ctx context.Context, r store.ReleaseImageBuilder, c nodescontrol.Container) error {
	address := new(string)
	if c.State == nodescontrol.StateRunning {
		if name := c.DockerName(); name != "" {
			*address = "tcp://" + name + ":" + Port
		} else {
			address = nil
		}
	}
	return s.q().SeeImageBuilder(ctx, store.SeeImageBuilderParams{NodeID: r.NodeID, ContainerID: r.ContainerID, State: c.State, Address: address,
		Problem: clip(deref(c.Problem)), Now: s.now()})
}

// request is the container as it should be now. It keeps the last known address of
// the node's image cache in r while the node's mirror says none: without it every
// base image comes from the registry.
func (s *Service) request(ctx context.Context, r *store.ReleaseImageBuilder) (nodescontrol.Request, error) {
	image, err := s.Image(ctx)
	if err != nil {
		return nodescontrol.Request{}, fmt.Errorf("the digest of the tools image could not be had: %w", err)
	}
	cache, err := s.Nodes.ImageCache(ctx, r.NodeID)
	if err != nil || cache == "" {
		s.log().Warn("the image cache of a node has no address; its image builder keeps the last one", "node", r.NodeName, "last", r.ImageCache, "error", err)
	} else if cache != r.ImageCache {
		if err := s.q().SetImageBuilderCache(ctx, store.SetImageBuilderCacheParams{NodeID: r.NodeID, ImageCache: cache}); err != nil {
			return nodescontrol.Request{}, err
		}
		r.ImageCache = cache
	}
	env, secrets, err := s.Daemon.BuilderEnv(ctx, r.ContainerID)
	if err != nil {
		return nodescontrol.Request{}, fmt.Errorf("the token of the builder's step daemon could not be had: %w", err)
	}
	keys, err := s.keyEnv(ctx, r.ContainerID)
	if err != nil {
		return nodescontrol.Request{}, fmt.Errorf("the keys of the builder could not be had: %w", err)
	}
	maps.Copy(secrets, keys)
	return Spec{Node: r.NodeID, MemoryMB: int(r.MemoryMb), Image: image, Registry: s.Registry, Cache: r.ImageCache,
		Network: LeaseNetwork(r.NodeID), Socket: s.WithSocket != nil && s.WithSocket(ctx, r.NodeID), Env: env, Secrets: secrets}.Request(), nil
}

// put requests the container. start: it ended, and has to be started as well when the
// request alone does not do it.
func (s *Service) put(ctx context.Context, r store.ReleaseImageBuilder, req nodescontrol.Request, start bool) error {
	q := s.q()
	if s.Login != nil {
		login, err := s.Login(ctx, r.ContainerID)
		if err != nil {
			s.log().Warn("no login for the pull of the image builder's image; it is requested without one", "node", r.NodeName, "error", err)
		}
		req.RegistryLogin = login
	}
	// The id is stored since the row is there. When this was asked at all is stored
	// before, for off.
	n, err := q.AskImageBuilder(ctx, store.AskImageBuilderParams{RequestedAt: s.now(), NodeID: r.NodeID, ContainerID: r.ContainerID})
	if err != nil || n == 0 {
		return err
	}
	c, err := s.Nodes.Put(ctx, r.ContainerID, req)
	if err == nil && start && (c.State == nodescontrol.StateExited || c.State == nodescontrol.StateFailed || c.State == nodescontrol.StateGone) {
		c, err = s.Nodes.Start(ctx, r.ContainerID)
	}
	if nodescontrol.Is(err, nodescontrol.CodeEnded) {
		return s.renew(ctx, r)
	}
	if err != nil {
		return s.refused(ctx, r, "the builder could not be requested", err)
	}
	s.log().Info("an image builder was requested", "node", r.NodeName, "container", r.ContainerID, "generation", c.Generation, "memory_mb", req.MemoryMB)
	if err := q.AcceptImageBuilder(ctx, store.AcceptImageBuilderParams{Now: s.now(), NodeID: r.NodeID, ContainerID: r.ContainerID, RequestHash: hash(req),
		Socket: len(req.SharedVolumes) > 0, State: c.State, Problem: clip(deref(c.Problem))}); err != nil {
		return err
	}
	if start {
		// One that ends again at once is not started again at once.
		return q.RefuseImageBuilder(ctx, store.RefuseImageBuilderParams{NodeID: r.NodeID, ContainerID: r.ContainerID, Problem: "it ended and was started again", RetryAt: s.later()})
	}
	return nil
}

// refused stores why nodes-control did not do what was asked. After a refusal the
// container is as it was before; without an answer nobody knows, and an exchange
// under way lets no build in until it is known.
func (s *Service) refused(ctx context.Context, r store.ReleaseImageBuilder, what string, err error) error {
	q := s.q()
	s.log().Warn("nodes-control did not do what an image builder needs; it is asked again", "node", r.NodeName, "what", what, "error", err)
	if nodescontrol.Refused(err) && r.Exchanging {
		if err := q.SetImageBuilderExchanging(ctx, store.SetImageBuilderExchangingParams{NodeID: r.NodeID, ContainerID: r.ContainerID, Exchanging: false, Now: s.now()}); err != nil {
			return err
		}
	}
	retry := s.later()
	if !nodescontrol.Refused(err) {
		retry = nil
	}
	return q.RefuseImageBuilder(ctx, store.RefuseImageBuilderParams{NodeID: r.NodeID, ContainerID: r.ContainerID, Problem: clip(what + ": " + err.Error()), RetryAt: retry})
}

// renew gives the node a new container: the one it had was given up for good, by a
// person or by a call of this service that was overtaken by the setting. The volume
// went with it.
func (s *Service) renew(ctx context.Context, r store.ReleaseImageBuilder) error {
	id := uuid.NewString()
	s.log().Warn("the image builder of a node was given up; a new one is requested", "node", r.NodeName, "container", r.ContainerID, "new", id)
	err := s.tx(ctx, func(q *store.Queries) error {
		n, err := q.RenewImageBuilder(ctx, store.RenewImageBuilderParams{NewID: id, NodeID: r.NodeID, ContainerID: r.ContainerID})
		if err != nil || n == 0 {
			return err
		}
		return forget(ctx, q, r.ContainerID)
	})
	if err != nil {
		return err
	}
	s.Kick()
	return s.Daemon.ForgetBuilder(ctx, r.ContainerID)
}

// mayExchange says whether the container may be exchanged now, and then lets no
// build in any more: an exchange ends what runs in it.
func (s *Service) mayExchange(ctx context.Context, r store.ReleaseImageBuilder) (bool, error) {
	if !r.Exchanging && (r.WantedSince == nil || s.now().Sub(*r.WantedSince) < settleTime) {
		return false, nil
	}
	ready := false
	err := s.tx(ctx, func(q *store.Queries) error {
		now, err := q.LockImageBuilder(ctx, r.NodeID)
		if errors.Is(err, pgx.ErrNoRows) || err == nil && (now.ContainerID != r.ContainerID || !now.Enabled) {
			return nil
		}
		if err != nil {
			return err
		}
		open, err := q.CountOpenSharedBuilds(ctx, r.ContainerID)
		if err != nil {
			return err
		}
		ready = open == 0
		if now.Exchanging || !ready && s.now().Sub(*r.WantedSince) < settleTime+exchangePatience {
			return nil
		}
		return q.SetImageBuilderExchanging(ctx, store.SetImageBuilderExchangingParams{NodeID: r.NodeID, ContainerID: r.ContainerID, Exchanging: true, Now: s.now()})
	})
	return ready && err == nil, err
}

// forget deletes what is stored of a container that was given up, but for its row.
func forget(ctx context.Context, q *store.Queries, containerID string) error {
	if err := q.DeleteImageBuilderKey(ctx, containerID); err != nil {
		return err
	}
	return q.DeleteSharedBuildsOf(ctx, containerID)
}

// mayEnd says whether the builder may be given up now, and then lets no build in any
// more: the node may be switched on again before nodes-control has answered.
func (s *Service) mayEnd(ctx context.Context, r store.ReleaseImageBuilder) (bool, error) {
	if r.Ending {
		return true, nil
	}
	may := false
	err := s.tx(ctx, func(q *store.Queries) error {
		now, err := q.LockImageBuilder(ctx, r.NodeID)
		if errors.Is(err, pgx.ErrNoRows) || err == nil && (now.ContainerID != r.ContainerID || now.Enabled) {
			return nil
		}
		if err != nil {
			return err
		}
		open, err := q.CountOpenSharedBuilds(ctx, r.ContainerID)
		if err != nil || open > 0 {
			return err
		}
		may = true
		return q.EndImageBuilder(ctx, store.EndImageBuilderParams{NodeID: r.NodeID, ContainerID: r.ContainerID})
	})
	return may && err == nil, err
}

// dropStore has the store of a builder that is given up next go with it. Nobody can use it
// again, and nodes-control would keep it for a week. It is only a cache and only a week:
// where this fails, the builder is given up all the same.
func (s *Service) dropStore(ctx context.Context, r store.ReleaseImageBuilder) {
	err := s.Nodes.Stop(ctx, r.ContainerID)
	if err == nil {
		err = s.Nodes.RemoveVolume(ctx, r.ContainerID, StoreName)
	}
	if err != nil && !nodescontrol.Is(err, nodescontrol.CodeUnknownContainer) && !nodescontrol.Is(err, nodescontrol.CodeEnded) {
		s.log().Warn("the store of a builder that is given up was not removed; nodes-control does it in a week", "node", r.NodeName,
			"container", r.ContainerID, "error", err)
	}
}

// off gives the builder of a node that was switched off up, once no build runs in it.
// New builds go to the runner's builder since the setting changed. Once it has begun it
// is done to the end: a node that was switched on again meanwhile gets a new builder.
func (s *Service) off(ctx context.Context, r store.ReleaseImageBuilder) error {
	may, err := s.mayEnd(ctx, r)
	if err != nil || !may {
		return err
	}
	if r.RequestedAt != nil {
		s.dropStore(ctx, r)
		found, err := s.Nodes.GiveUp(ctx, r.ContainerID)
		if err != nil && !nodescontrol.Is(err, nodescontrol.CodeEnded) {
			return s.refused(ctx, r, "the builder could not be given up", err)
		}
		if err == nil && !found && s.now().Sub(*r.RequestedAt) < requestedWait {
			// A request whose answer was lost may still be on its way.
			return nil
		}
	}
	if err := s.Daemon.ForgetBuilder(ctx, r.ContainerID); err != nil {
		return err
	}
	gone := false
	err = s.tx(ctx, func(q *store.Queries) error {
		n, err := q.DeleteImageBuilder(ctx, store.DeleteImageBuilderParams{NodeID: r.NodeID, ContainerID: r.ContainerID})
		if gone = n > 0; err != nil || !gone {
			return err
		}
		return forget(ctx, q, r.ContainerID)
	})
	if err != nil {
		return err
	}
	if !gone {
		// Switched on again meanwhile.
		return s.renew(ctx, r)
	}
	s.log().Info("the image builder of a node was given up", "node", r.NodeName, "container", r.ContainerID)
	return nil
}

func (s *Service) tx(ctx context.Context, f func(q *store.Queries) error) error {
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	if err := f(store.Open(tx)); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// clip is text as a column of 2000 characters takes it.
func clip(text string) string {
	text = strings.ToValidUTF8(strings.ReplaceAll(text, "\x00", ""), "?")
	if r := []rune(text); len(r) > 1900 {
		return string(r[:1900]) + "…"
	}
	return text
}
