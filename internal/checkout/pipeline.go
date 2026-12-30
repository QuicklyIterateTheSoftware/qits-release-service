package checkout

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-release-service/internal/target"
)

// pipeline runs each request's steps (qits-3601) behind
// the lease calls the step pass already makes, so ordering, limits,
// retries, tokens, logs and verdicts stay one code. A step's "lease" is a
// command:
//   - in the target's standing preparer, for the preparation (its stored
//     job says so, places): no lease is asked for it, and at most Execs
//     commands run in one preparer at a time;
//   - in the request's one container, for every step after it. The
//     container lives from its first step until an approval not given, a
//     new fold, a step of another image, the request's end or the idle cap
//     (barriers, idleEnd, qits-4250); in between it idles at the floor.
//
// Both hold release memory only while a command runs in them (qits-3950):
// before a command starts, its container (the preparer too) is grown to
// what runs in it plus the command's memory (its memory:, else
// dsl.FixedLimitMB), and the command waits until the runner applied that
// limit; when it ends, the container is given back all but what still runs.
// A command that does not fit waits in qits-system's queue, oldest first.
// While no other ask for release memory waits on its target, a container
// keeps what it holds instead (qits-4219, keep): its next command that fits
// under it starts at once, with no growth to wait for.
// A request's container is made as soon as its first preparer command
// asks, so it is placed and started while the checkout runs.
//
// The lease id is the step's owner ref, which is also the exec id, so a
// command whose answer was lost is found, not run twice. A command that
// waits (for a preparer slot, its container's start or memory) waits in
// this process; after a restart the pass finds no lease and asks for the
// step again under the same attempt, as it never ran (follow). A running command is found again through
// the store: its job's place, its target, the request's live container.
type pipeline struct {
	system.System
	s     *Service
	t     target.Target
	execs int

	mu sync.Mutex
	// pending are the commands not started yet, by owner ref; started the
	// container each started command runs in.
	pending map[string]system.StepLease
	started map[string]string
	// exited is the container each command that ended ran in, until its
	// step ends it (qits-3969): its verdict reads its log there after the
	// command left started. Found through the store instead, a preparer
	// command's container was asked of the preparer's current answer,
	// which can name no lease while the one the command ran in still
	// runs, and its log read as gone.
	exited map[string]string
	// need is the memory each command running in a request's container
	// declared.
	need map[string]map[string]int
	// synced says the preparers' spec was put, or found put, while nothing
	// ran in them; starting counts the preparer commands on their way to a
	// start; wait is the update that waits (syncPreparer, preparerwait.go).
	synced   bool
	starting int
	wait     updateWait
	exchange exchange
	// prepping is the command each request runs in a preparer: one at a
	// time per request, as the runner runs them. The commands a preparer
	// runs are counted from it (preparing).
	//
	// All of this is what this process saw, and another process may see a
	// command end: during a rolling deploy two replicas pass in turns, and
	// the one that reads a command's exit is not always the one that
	// started it. prune forgets, on every pass, each command whose step the
	// store no longer holds under that ref (qits-3876).
	prepping map[string]string
	// recovered are the request containers whose running commands' memory
	// this process read back (recover).
	recovered map[string]bool
	// ranks is the priority each request container was last asked at
	// (qits-3950); the barrier pass asks again when its request's moves.
	ranks map[string]int

	// Image builds run in the request's container (qits-3959, qits-4015,
	// ownbuilds.go). builds are the IMAGE_BUILD leases of the own builds
	// this process started, by command id, for the shared builder to take
	// when their container has no builder; shared the shared builder's
	// lease each own build went to; unbuilt the containers found to have
	// no builder of their own.
	builds  map[string]system.StepLease
	shared  map[string]string
	unbuilt map[string]bool

	// asks are the asks for release memory that wait on each target
	// (qits-4219), by target id (anyTarget: one that may land on any) and
	// then container id ("" or a work key for a request that waits for a
	// node). The barrier pass reads them anew; try adds the ones it meets
	// in between. asked is the container each waiting command asked to
	// grow, by owner ref.
	asks  map[string]map[string]bool
	asked map[string]string
	// refused are the commands their preparer refused for their request's
	// volume (refusedLately, qits-4724), by owner ref.
	refused map[string]refusal

	// noDaemon is the container whose step daemon each waiting command waits
	// for, by owner ref; away the containers whose daemon is away, awayTold
	// those the log named; failed why an image's command failed for it; preps
	// the preparers the last barrier pass read (daemonwait.go, qits-5338).
	noDaemon map[string]string
	away     map[string]*daemonWait
	awayTold map[string]bool
	failed   map[string]string
	preps    []target.Container

	// states are the commands' states this pass read (states.go,
	// qits-4220), by container and command; nil outside a pass.
	states map[string]stateRead
	// waits are the commands that wait, by owner ref (longwait.go).
	waits map[string]commandWait
}

func newPipeline(s *Service, base system.System, t target.Target, execs int) *pipeline {
	return &pipeline{System: base, s: s, t: t, execs: max(execs, 1), pending: map[string]system.StepLease{},
		started: map[string]string{}, exited: map[string]string{}, need: map[string]map[string]int{}, prepping: map[string]string{},
		recovered: map[string]bool{}, ranks: map[string]int{},
		builds: map[string]system.StepLease{}, shared: map[string]string{}, unbuilt: map[string]bool{},
		asks: map[string]map[string]bool{}, asked: map[string]string{}, refused: map[string]refusal{},
		noDaemon: map[string]string{}, away: map[string]*daemonWait{}, awayTold: map[string]bool{}, failed: map[string]string{}}
}

// commandMB is the release memory a command holds while it runs: its
// memory:, else the fixed limit of a step that declares none (qits-3950).
func commandMB(mb int) int {
	if mb > 0 {
		return mb
	}
	return dsl.FixedLimitMB
}

// provision makes l's request's container now, when it has none: the
// first preparer command of a request places and starts it, idle, while
// the checkout runs (qits-3950). A failure is only logged: the first
// container step makes it again.
//
// It answers errWaitMove while the request moves, and errWaitPlace while it
// waits for a place (qits-4037, qits-4373): a request that resumes onto a
// node that is full again runs nothing there, not its checkout either.
func (p *pipeline) provision(ctx context.Context, l system.StepLease) error {
	if l.WorkKey == "" {
		return nil
	}
	q := p.s.queries()
	v, err := q.GetVolumeByWorkKey(ctx, l.WorkKey)
	if err != nil {
		return nil
	}
	if _, err := q.LiveContainer(ctx, v.RequestID); !errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	var waits *target.WaitsError
	_, err = p.container(ctx, l)
	switch {
	case errors.Is(err, errWaitMove), errors.Is(err, errWaitPlace):
		return err
	case errors.As(err, &waits):
	case err != nil && !errors.Is(err, errWaitContainer):
		p.s.log().Warn("a request's container could not be made ahead of its steps", "work key", l.WorkKey, "error", err)
	}
	return nil
}

// StartStep starts a step's command, or holds it until it can start.
// An IMAGE_BUILD lease runs in the request's container with BuildKit of its
// own (qits-3959), and on the node's shared builder, a platform-owned lease
// on qits-system (qits-3379), only where the container has none. A
// preparer command that names no target (a release image's push,
// qits-4259) runs in the preparer of the target that holds its request's
// volume.
func (p *pipeline) StartStep(ctx context.Context, l system.StepLease) (system.Lease, error) {
	if l.ImageBuild != nil {
		return p.startOwn(ctx, l)
	}
	if err := credentialInContainer(l); err != nil {
		return system.Lease{}, err
	}
	if l.Place == apigen.ReleaseStepPlacePreparer.String() && l.TargetID == "" && l.WorkKey != "" {
		v, err := p.s.queries().GetVolumeByWorkKey(ctx, l.WorkKey)
		if err != nil {
			return system.Lease{}, err
		}
		if v.TargetID == nil {
			return system.Lease{}, fmt.Errorf("the volume %s is on no target yet", l.WorkKey)
		}
		l.TargetID = *v.TargetID
	}
	p.mu.Lock()
	p.pending[l.OwnerRef] = l
	delete(p.failed, l.OwnerRef)
	p.mu.Unlock()
	return p.try(ctx, l)
}

// credentialEnv are the variables that carry a platform credential: the
// step's token and its subject, the sign step's keystore and password
// (secretEnv), and an image build's registry auth and git token. No
// command in a request's container carries one, an image build neither
// (qits-4259): an own build is given none (ownBuildLease), and the preparer
// pushes a release image (ImagePushScript).
var credentialEnv = append([]string{"QITS_TOKEN", "QITS_TOKEN_SUBJECT", RegistryAuthEnv, GitTokenEnv}, secretEnv...)

// credentialInContainer refuses, CREDENTIAL_IN_CONTAINER, a command bound
// for a request's container (any place but the preparer) that carries a
// platform credential (qits-4249, owner decision (a) on qits-3601): one of
// credentialEnv in its environment, or secret files the step daemon would
// write.
func credentialInContainer(l system.StepLease) error {
	if l.Place == apigen.ReleaseStepPlacePreparer.String() {
		return nil
	}
	refused := l.SecretFiles
	for _, k := range credentialEnv {
		if _, has := l.Env[k]; has {
			refused = true
		}
	}
	if refused {
		return system.Refusal("runInContainer", 400, "CREDENTIAL_IN_CONTAINER")
	}
	return nil
}

// container answers the request's live container for l, made when there
// is none. One with another image waits for that one to end.
func (p *pipeline) container(ctx context.Context, l system.StepLease) (target.Container, error) {
	return p.containerFor(ctx, l, false)
}

// containerFor is container. replaces says that the request's container was
// ended just now for this one: the request keeps its place.
func (p *pipeline) containerFor(ctx context.Context, l system.StepLease, replaces bool) (target.Container, error) {
	q := p.s.queries()
	v, err := q.GetVolumeByWorkKey(ctx, l.WorkKey)
	if err != nil {
		return target.Container{}, err
	}
	gen := int64(0)
	if fold, err := q.GetFoldWorktree(ctx, v.RequestID); err == nil {
		gen = fold.Generation
	}
	row, err := q.LiveContainer(ctx, v.RequestID)
	switch {
	case errors.Is(err, pgx.ErrNoRows) && v.MoveAskedAt != nil:
		// It moves: no new container on the node it leaves (qits-4037).
		return target.Container{}, errWaitMove
	case errors.Is(err, pgx.ErrNoRows):
		insert := func() (store.ReleaseContainer, error) {
			n, err := q.CountContainers(ctx, v.RequestID)
			if err != nil {
				return store.ReleaseContainer{}, err
			}
			return q.InsertContainer(ctx, store.InsertContainerParams{RequestID: v.RequestID,
				OwnerRef: fmt.Sprintf("%s-c%d", l.WorkKey, n+1), Image: l.Image, FoldGeneration: gen, CreatedAt: p.s.now()})
		}
		if !replaces {
			// It asks for one only when a place is free for it (qits-4373).
			if err := p.placeAgain(ctx, v, insert); err != nil {
				return target.Container{}, err
			}
		}
		if row, err = insert(); err != nil {
			return target.Container{}, err
		}
	case err != nil:
		return target.Container{}, err
	}
	if row.Image != l.Image || row.FoldGeneration < gen {
		// A step that names an image of its own (the DSL's image:; every
		// other step runs in the tools image) needs a container of its
		// own, which costs a container start; so does a new fold (a
		// barrier). The old one goes once nothing runs in it — and, for
		// another image on the same fold, once no pending step of this
		// request still waits to run in row.Image (otherwise concurrent
		// steps of two images kill each other's STARTING container every
		// pass before either runs).
		p.mu.Lock()
		busy := row.ContainerID != nil && len(p.need[*row.ContainerID]) > 0
		if !busy && row.FoldGeneration >= gen {
			for _, other := range p.pending {
				if other.Place != apigen.ReleaseStepPlacePreparer.String() && other.WorkKey == l.WorkKey && other.Image == row.Image {
					busy = true
					break
				}
			}
		}
		p.mu.Unlock()
		if busy {
			return target.Container{}, errWaitContainer
		}
		why := "a step of another image is next"
		if row.Image == l.Image {
			why = "a newer fold replaced the one it built"
		}
		if row.ContainerID != nil {
			err = p.endContainer(ctx, *row.ContainerID, why)
		} else {
			err = q.EndContainer(ctx, store.EndContainerParams{ID: row.ID, Detail: &why, UpdatedAt: p.s.now()})
		}
		if err != nil {
			return target.Container{}, err
		}
		return p.containerFor(ctx, l, true)
	}
	if row.ContainerID == nil {
		// A new container waits while the preparer of its target waits to
		// start: the preparer comes first (preparerWaits).
		waits, err := p.preparerWaits(ctx, l.TargetID, l.WorkKey)
		if err != nil {
			return target.Container{}, err
		}
		if waits {
			return target.Container{}, errWaitPreparer
		}
	}
	// The registries' addresses go in the container's spec, where the
	// runner puts its node's in their place (Platform.Registries).
	//
	// A new container asks for no release memory: it starts at the checkout
	// limit, and each step grows it through the resize below, waiting for
	// the limit its runner applied. Never ask for the steps waiting behind:
	// on 2026-12-15 qrels-rr-109's checkout (step 65709, 0 MB) made a
	// container asking 6g for its worktree's later steps, no target had it,
	// and the checkout, holding the object-store lock, stalled every
	// request from 11:16Z (qits-3945).
	//
	// Its git store is read-only (qits-3510): every step in it is the
	// repository's code or reads the store only; the steps that write it
	// run in the preparer (places).
	//
	// A container of the build user asks for an image builder of its own
	// (qits-3959): it runs as that user by number, which the runner needs
	// before it lets the container make user namespaces.
	env, user := p.s.Platform.Registries(), l.User
	if user == "" || user == dsl.DefaultUser || user == BuilderUID {
		env[ImageBuilderEnv], user = ImageBuilderRootless, BuilderUID
	}
	c, err := p.t.Start(ctx, target.Spec{OwnerRef: row.OwnerRef, WorkKey: l.WorkKey, Image: l.Image, User: user,
		Env: env, LimitMB: dsl.FixedLimitMB, ProjectID: l.ProjectID, Repository: l.Repository,
		Priority: l.Priority, GitReadOnly: true, Requires: l.Requires})
	if errors.Is(err, target.ErrTargetFull) {
		return target.Container{}, p.resumeElsewhere(ctx, v, row)
	}
	if err != nil {
		return target.Container{}, err
	}
	p.mu.Lock()
	p.ranks[c.ID] = l.Priority
	p.mu.Unlock()
	if row.ContainerID == nil || *row.ContainerID != c.ID {
		if err := q.SetContainerID(ctx, store.SetContainerIDParams{ID: row.ID, ContainerID: &c.ID, UpdatedAt: p.s.now()}); err != nil {
			return target.Container{}, err
		}
	}
	return c, nil
}

// preparerSyncer is implemented by targets that pin and periodically refresh
// the standing release preparer's image digest (systemtarget.Target).
type preparerSyncer interface {
	SyncPreparer(ctx context.Context, busy bool) error
	PreparerPendingUpdate() bool
}

// errWaitContainer: the request's container runs another image.
var errWaitContainer = errors.New("the request's container runs another image; this step waits until it ends")

// errWaitMove: the request moves to another node, or waits in the queue
// for a free place (qits-4037).
var errWaitMove = errors.New("its node holds as many requests as it builds at once; the request moves to a node with a free place, or waits in the queue for one")

// errWaitPlace: no node has a free place for the request that resumed on a
// full one (qits-4373). It keeps its volume, and what is prepared there, and
// waits in the queue at its place (placeLeft) until its own node or another
// one has a place.
var errWaitPlace = errors.New("its node holds as many requests as it builds at once, and no other node has a free place; the request keeps its volume and waits in the queue for the first place")

// nodeFull is the detail of a container qits-system refused because its
// node is full.
const nodeFull = "its node holds as many requests as it builds at once"

// resumeElsewhere answers a request that resumed (its container ended for
// an approval or the idle cap, so it counted on no node) onto a node that is full again
// (qits-4037): qits-system refused its container there. It never runs over
// the node's bound: it moves to a node with a free place, by the rule
// every move keeps (qits-4022, the moves on their way counted). With none it
// does not begin to move (qits-4373): it counts on no node, so it keeps its
// volume and waits for the first place, its own node's too (errWaitPlace).
// Before, its volume was purged with nowhere to go, and the request came
// back to the same node to prepare everything again (qrels-rr-250,
// 2026-12-21 23:59Z; 15 of 35 such moves in the five days before).
func (p *pipeline) resumeElsewhere(ctx context.Context, v store.ReleaseVolume, row store.ReleaseContainer) error {
	q := p.s.queries()
	if err := q.EndContainer(ctx, store.EndContainerParams{ID: row.ID, Detail: ptr(nodeFull), UpdatedAt: p.s.now()}); err != nil {
		return err
	}
	ahead, err := p.s.waitAhead(ctx, v)
	if err != nil {
		return err
	}
	rooms, free, err := p.s.placesFor(ctx, v, ahead)
	if err != nil {
		return err
	}
	return p.moveOrWait(ctx, v, rooms, free)
}

// moveOrWait asks the request to move to a node with a free place, and
// answers errWaitMove; with none it answers errWaitPlace.
func (p *pipeline) moveOrWait(ctx context.Context, v store.ReleaseVolume, rooms []system.Room, free map[string]int) error {
	to := p.freePlace(ctx, v, rooms, free)
	if to == nil {
		return errWaitPlace
	}
	if err := p.askMove(ctx, v, to); err != nil {
		return err
	}
	return errWaitMove
}

// placeAgain is nil when the request may ask for a container on its node:
// it counts there still, or a place there is free for it (placesFor); else
// it moves or waits (moveOrWait). qits-system keeps the node's bound itself,
// and may count a container that still ends, so one never refused asks it
// when the node is full. What qits-system cannot know is that a free place is
// kept for another: then the request is refused here, with a container that
// ends at once (insert), as it is when qits-system refuses it, so the store
// says that it waits (ListPlaceWaiters).
func (p *pipeline) placeAgain(ctx context.Context, v store.ReleaseVolume, insert func() (store.ReleaseContainer, error)) error {
	if p.s.System == nil || v.TargetID == nil {
		return nil
	}
	if counts, err := p.s.countsOnNode(ctx, v, false); err != nil || counts {
		return err
	}
	refused, err := p.s.refusedFull(ctx, v)
	if err != nil {
		return err
	}
	ahead, err := p.s.waitAhead(ctx, v)
	if err != nil {
		return err
	}
	rooms, free, err := p.s.placesFor(ctx, v, ahead)
	if err != nil {
		return err
	}
	own := *v.TargetID
	open := slices.ContainsFunc(rooms, func(r system.Room) bool { return r.TargetID == own && r.RequestsFree > 0 })
	switch {
	case free[own] > 0, !refused && !open:
		return nil
	case !refused:
		row, err := insert()
		if err != nil {
			return err
		}
		return p.resumeElsewhere(ctx, v, row)
	}
	return p.moveOrWait(ctx, v, rooms, free)
}

// refusedFull says whether the request's newest container was refused
// because the node that holds v is full. One refused before v was held was
// refused on another node: the request moved since.
func (s *Service) refusedFull(ctx context.Context, v store.ReleaseVolume) (bool, error) {
	cs, err := s.queries().ListContainersOfRequest(ctx, v.RequestID)
	if err != nil || len(cs) == 0 {
		return false, err
	}
	return text(cs[0].Detail) == nodeFull && (v.HeldAt == nil || cs[0].CreatedAt.After(*v.HeldAt)), nil
}

// moveOff asks the request to move off its node: to a node with a
// free place, by the rule every move keeps (qits-4022, the moves on their
// way counted), or with none to no node named, so its volume is purged
// and held again without one and it waits in the queue at its place.
func (p *pipeline) moveOff(ctx context.Context, v store.ReleaseVolume) error {
	if p.s.System == nil || v.TargetID == nil {
		return p.askMove(ctx, v, nil)
	}
	rooms, free, err := p.s.roomsAndPlaces(ctx, v.RequestID, *v.TargetID)
	if err != nil {
		return err
	}
	return p.askMove(ctx, v, p.freePlace(ctx, v, rooms, free))
}

// freePlace is the node other than v's own with a free place and the most
// room; nil when none has one.
func (p *pipeline) freePlace(ctx context.Context, v store.ReleaseVolume, rooms []system.Room, free map[string]int) *string {
	// qits-4173: only a node that reports what release.yml requires; a
	// plan not read names none, and qits-system places it by its
	// requires when it is held again.
	requires, err := p.s.requiresOf(ctx, v.RequestID)
	if err != nil {
		return nil
	}
	best, ok := mostRoomFor(p.s.largeEnough(ctx, v.WorkKey, rooms, requires), *v.TargetID, 0, requires, func(id string) bool { return free[id] > 0 })
	if !ok {
		return nil
	}
	return &best.TargetID
}

// askMove stores that the request is asked to move to to; volumesMove
// makes the move.
func (p *pipeline) askMove(ctx context.Context, v store.ReleaseVolume, to *string) error {
	if err := p.s.queries().AskVolumeMove(ctx, store.AskVolumeMoveParams{RequestID: v.RequestID, MoveAskedAt: ptr(p.s.now()), MoveTo: to}); err != nil {
		return err
	}
	p.s.log().Info("a request moves off its node", "workKey", v.WorkKey, "from", text(v.TargetID), "to", text(to))
	p.s.Kick()
	return nil
}

// errWaitPreparer: the preparer of the request's target waits to start.
var errWaitPreparer = errors.New("the preparer of the target waits to start; the request's container starts after it")

// preparerWaits says whether the preparer of targetID waits for a place
// on its target (QUEUED; qits-system queues it while the target has no
// memory for it, also while it is replaced with a newer image).
//
// The preparer comes first, and request containers yield to it
// (qits-3951). Every request's checkout and dependency steps run in that
// one preparer, so a container whose request waits for the preparer holds
// memory the preparer needs: on workstation on 2026-12-15 a dependency-bump
// wave left 22 request containers RUNNING, idle, with 44 GB, the preparer
// QUEUED for its 6 GB, and every request's next step a checkout waiting
// for it; nothing moved for hours. So while the preparer waits, no new
// request container is started (container). One that runs is not ended
// for it (qits-4250): the preparer's ask waits on its target (survey), so
// every idle container gives back all but what runs in it, down to the
// floor, and the preparer gets that memory.
func (p *pipeline) preparerWaits(ctx context.Context, targetID, workKey string) (bool, error) {
	if targetID == "" {
		return false, nil
	}
	c, err := p.preparerOf(ctx, targetID, workKey)
	if err != nil {
		return false, err
	}
	return c.State == target.Queued, nil
}

// holdsContainer says whether a live step of the request holds its
// container or waits for it: one past QUEUED that runs in the container,
// not the preparer (at, its stored place). Read from the store, so a step
// another replica started counts too.
func holdsContainer(live []store.ReleaseStepRun, at places) bool {
	for _, st := range live {
		if st.State != apigen.ReleaseStepStateQueued.String() && at.of(st) == apigen.ReleaseStepPlaceContainer.String() {
			return true
		}
	}
	return false
}

// downloads is what a step waits for while its container's node downloads the
// image, from the runner's "pulling <image> since <instant>"; "" for any other
// detail (qits-4735).
func downloads(detail string) string {
	image, ok := strings.CutPrefix(detail, "pulling ")
	if !ok {
		return ""
	}
	image, since, _ := strings.Cut(image, " since ")
	image, _, _ = strings.Cut(image, "@")
	out := "its node downloads the image " + image[strings.LastIndex(image, "/")+1:]
	if since != "" {
		out += " since " + since
	}
	return out
}

// try starts a held command when it can start now, and answers its lease. One that waits for
// long is told of in the log (longwait.go).
func (p *pipeline) try(ctx context.Context, l system.StepLease) (system.Lease, error) {
	out, err := p.tryNow(ctx, l)
	p.longWait(ctx, l, out, err)
	return out, err
}

func (p *pipeline) tryNow(ctx context.Context, l system.StepLease) (system.Lease, error) {
	out := system.Lease{ID: l.OwnerRef, OwnerRef: l.OwnerRef, WorkKey: l.WorkKey, SlotType: "RELEASE", State: system.Queued}
	var c target.Container
	var err error
	if l.Place == apigen.ReleaseStepPlacePreparer.String() {
		// Counted before it asks whether an update waits, so that
		// syncPreparer, which looks the other way round, never replaces the
		// preparer under a command it did not see.
		p.mu.Lock()
		p.starting++
		p.mu.Unlock()
		defer func() {
			p.mu.Lock()
			p.starting--
			p.mu.Unlock()
		}()
		if syncer, ok := p.t.(preparerSyncer); ok && syncer.PreparerPendingUpdate() {
			// The pass puts it once nothing runs in a preparer.
			out.Detail = p.updateDetail()
			return out, nil
		}
		if err := p.provision(ctx, l); err != nil {
			out.Detail = err.Error()
			return out, nil
		}
		c, err = p.preparerOf(ctx, l.TargetID, l.WorkKey)
	} else {
		c, err = p.container(ctx, l)
	}
	if errors.Is(err, errWaitContainer) || errors.Is(err, errWaitPreparer) || errors.Is(err, errWaitMove) || errors.Is(err, errWaitPlace) {
		out.Detail = err.Error()
		return out, nil
	}
	var waits *target.WaitsError
	if errors.As(err, &waits) {
		out.Detail = clip(waits.Detail)
		return out, nil
	}
	var refused *target.RefusedError
	if errors.As(err, &refused) {
		return p.never(out, refused.Detail), nil
	}
	if err != nil {
		return out, err
	}
	out.TargetID = c.TargetID
	switch c.State {
	case target.Queued, target.Ended:
		// An ended one: the barrier pass ends its row, and the next ask
		// starts a new one.
		out.Detail = "its container waits for a target"
		if c.Detail != "" {
			out.Detail = c.Detail
		}
		if c.State == target.Queued && c.Detail != target.ReplacingDetail {
			p.markAsk(c.TargetID, c.ID, true)
			out.RoomMB = c.RoomMB
		}
		return out, nil
	case target.Starting:
		out.State, out.Detail = system.Granted, downloads(c.Detail)
		return out, nil
	}
	if l.Place != apigen.ReleaseStepPlacePreparer.String() {
		if err := p.recover(ctx, c.ID, l.WorkKey, false); err != nil {
			return out, err
		}
	} else if err := p.recoverPreparer(ctx, c, false); err != nil {
		return out, err
	}
	p.mu.Lock()
	if again, wait := p.refusedLately(l.OwnerRef, c.ID); wait {
		p.mu.Unlock()
		return again, nil
	}
	if l.Place == apigen.ReleaseStepPlacePreparer.String() && p.preparing(c.ID) >= p.execs {
		p.mu.Unlock()
		out.Detail = fmt.Sprintf("the preparer runs %d commands; this one waits for its turn", p.execs)
		return out, nil
	}
	if ref := p.prepping[l.WorkKey]; l.Place == apigen.ReleaseStepPlacePreparer.String() && ref != "" && ref != l.OwnerRef {
		p.mu.Unlock()
		out.Detail = "the preparer runs another command of this request; this one waits for its turn"
		return out, nil
	}
	want := commandMB(l.MemoryMB)
	for ref, mb := range p.need[c.ID] {
		if ref != l.OwnerRef {
			want += mb
		}
	}
	p.mu.Unlock()
	// Grow the container to what runs in it plus this command, and wait
	// until its runner applied the limit (qits-3945). Never shrink here: a
	// command that ended gives its memory back (done), and another pending
	// command on the same container or preparer may already have asked for
	// more (qits-4151). Two commands that waited in one container each set
	// its ask to their own figure on every pass, so no limit was applied
	// long enough for either to start, and each resize woke the next pass
	// at once (qits-4153: from 2026-12-18 04:00Z no release step ran).
	if c.GrantedMB < want {
		fixed := false
		// It waits holding idle kept memory while another ask waits on the
		// target: the container gives back all but what runs first, so two
		// containers never wait for each other's kept memory for good
		// (qits-4219). The growth is then asked from what runs, as before.
		runs := want - commandMB(l.MemoryMB)
		if held := max(c.HeldMB, c.GrantedMB); held > runs && want > held && p.othersWait(c.TargetID, c.ID) {
			shrunk, err := p.resize(ctx, c, runs)
			switch {
			case errors.Is(err, target.ErrFixed):
			case err != nil:
				return out, err
			default:
				c = shrunk
			}
		}
		if c.RequestedMB < want || c.NeverFits && c.RequestedMB == want {
			// The same again is asked only to hear why it never fits.
			grown, err := p.t.Resize(ctx, c.ID, want)
			var never *target.NeverFitsError
			if errors.As(err, &never) && runs == 0 {
				most, waits := p.besideBuilder(ctx, &l, c, never.MostMB)
				if waits {
					// The words let the request move when this takes long (waitsForRoom),
					// but not at the price of work that passed.
					out.Detail = "it needs its node's image builder, which takes no builds now"
					return out, nil
				}
				if most > 0 {
					if has := c.GrantedMB; has == c.RequestedMB && has <= most && most-has < builderSlackMB {
						// The figures of the node move a little all the time.
						most = has
					}
					want, l.MemoryMB = most, most
					grown, err = p.resize(ctx, c, want)
				}
			}
			switch {
			case errors.Is(err, target.ErrFixed):
				// An older qits-system's preparer: its fixed limit holds
				// every command it runs.
				fixed = true
			case errors.As(err, &never) && never.Nowhere && runs == 0:
				return p.never(out, never.Detail), nil
			case errors.As(err, &never) && never.MostMB > 0 && runs > 0:
				// Alone it may fit: only then is it decided whether it goes elsewhere. So this
				// is no wait for the room of the node (WaitRoomMb).
				out.Detail = p.together(ctx, c.ID, l.OwnerRef, want, never)
				p.giveBack(ctx, c)
				return out, nil
			case errors.As(err, &never):
				out.Detail = clip(fmt.Sprintf("it needs %d MB of release memory, which never fits: %s", want, never.Detail))
				if never.Others {
					out.Detail = clip(fmt.Sprintf("waits for %d MB of release memory, or for another node with room: %s", want, never.Detail))
				}
				if never.MostMB > 0 {
					// The words name the node's image builder, which is not what it waits for.
					out.RoomMB = commandMB(l.MemoryMB)
				}
				if l.Place != apigen.ReleaseStepPlacePreparer.String() {
					// It never runs here: its request keeps nothing past what
					// runs (keep, qits-4219).
					p.giveBack(ctx, c)
				}
				return out, nil
			case err != nil:
				return out, err
			default:
				c = grown
			}
		}
		if !fixed && c.GrantedMB < want {
			p.mu.Lock()
			p.asked[l.OwnerRef] = c.ID
			p.mu.Unlock()
			if asksMore(c) {
				p.markAsk(c.TargetID, c.ID, true)
			}
			if c.RoomMB > 0 {
				out.RoomMB = want
			}
			out.Detail = fmt.Sprintf("its container waits for %d MB of release memory", want)
			if d := downloads(c.Detail); d != "" && c.GrantedMB == 0 {
				// It has no container to give the memory to until its image is there.
				out.Detail = d
			} else if c.Detail != "" {
				out.Detail = clip(out.Detail + ": " + c.Detail)
			}
			return out, nil
		}
	}
	root := c.Root
	// Both containers show the request's directory at <root>/<work key>.
	if root != "" && l.WorkKey != "" {
		root = path.Join(root, l.WorkKey)
	}
	if !path.IsAbs(root) {
		return out, fmt.Errorf("the target names no root of the volume in its container %s", c.ID)
	}
	// The registries' addresses are the container's own (its spec's), never
	// the command's: on a target whose node mirror routes them, the runner
	// put the node's addresses there, which add the node's bearer; the
	// public ones a command would override them with answer 401, as a step
	// has no token for them (Platform.Registries).
	registries := p.s.Platform.Registries()
	env := map[string]string{}
	for k, v := range l.Env {
		if _, own := registries[k]; k != "QITS_RELEASE_STEP" && !own {
			env[k] = v
		}
	}
	// The request's volume as this command sees it: the one variable every
	// script reads (dsl.RootEnv), and the worktree under it.
	env[dsl.RootEnv] = root
	if wt, ok := env["QITS_WORKTREE"]; ok {
		env["QITS_WORKTREE"] = dsl.AtRoot(root, wt)
	}
	script := l.Env["QITS_RELEASE_STEP"]
	if script != "" {
		// qits-3958: the command reports the most memory it used.
		script = Measured(script)
	}
	// A command with a token takes it as a file the step daemon writes, which
	// every platform script reads ($QITS_TOKEN_FILE): never in a process's
	// environment (qits-3510).
	e := target.Exec{ID: l.OwnerRef, Script: script, Env: env,
		Workdir: root, User: l.User, WorkKey: l.WorkKey, SecretFiles: l.SecretFiles}
	if l.Place == apigen.ReleaseStepPlacePreparer.String() {
		e.MemoryMB = l.MemoryMB
	}
	if err := p.holdsToken(ctx, l); err != nil {
		return out, err
	}
	state, err := p.t.Run(ctx, c.ID, e)
	p.unread(c.ID, l.OwnerRef)
	var away *target.DaemonAwayError
	if errors.As(err, &away) {
		out.Detail, out.OnNode = clip(notReadyWait+p.waitsForDaemon(l, c.ID)), true
		return out, nil
	}
	p.mu.Lock()
	delete(p.noDaemon, l.OwnerRef)
	p.mu.Unlock()
	if errors.Is(err, target.ErrBusy) {
		// The target runs as many commands as it may: this one waits.
		out.Detail = "the target runs as many commands as it may; this one waits for its turn"
		return out, nil
	}
	if errors.Is(err, target.ErrReplacing) {
		// Its container began to be exchanged since it was asked for above.
		out.Detail = target.ReplacingDetail
		return out, nil
	}
	if errors.Is(err, target.ErrNotReady) {
		// Its container's step daemon is not connected, has not taken it
		// yet, or refused it, as in the preparer while the request's
		// directory is not there: this one waits, and is not counted as lost.
		out.Detail, out.OnNode = clip(notReadyWait+err.Error()), true
		if l.Place == apigen.ReleaseStepPlacePreparer.String() && volumeRefusal(out.Detail) {
			p.refuse(c.ID, out)
		}
		return out, nil
	}
	if system.Lost(err) || system.Permanent(err) || ctx.Err() != nil {
		// qits-system's, asked for the node's shared builder (qits-5338).
		return out, err
	}
	if err != nil {
		// Any other failure is asked again too, and said on the step: as an
		// error it was only logged, and the step kept saying what it waited
		// for before (qits-4386: release memory it had been given). One the
		// target never answered may run; the next ask finds it (Target.Run).
		p.s.logTransient(transientCommandStart+l.OwnerRef,
			"a command did not start; it is asked again",
			"a command has not started after retries; check the target step daemon and qits-system",
			"command", l.OwnerRef, "container", c.ID, "error", err)
		out.Detail, out.OnNode = clip(startFailedWait+err.Error()), true
		return out, nil
	}
	p.s.transient.ok(transientCommandStart + l.OwnerRef)
	if !asksMore(c) {
		p.markAsk(c.TargetID, c.ID, false)
	}
	p.mu.Lock()
	delete(p.pending, l.OwnerRef)
	delete(p.asked, l.OwnerRef)
	delete(p.refused, l.OwnerRef)
	p.started[l.OwnerRef] = c.ID
	if l.Place == apigen.ReleaseStepPlacePreparer.String() {
		p.prepping[l.WorkKey] = l.OwnerRef
	}
	if p.need[c.ID] == nil {
		p.need[c.ID] = map[string]int{}
	}
	p.need[c.ID][l.OwnerRef] = commandMB(l.MemoryMB)
	p.mu.Unlock()
	return leaseOf(l.OwnerRef, c.TargetID, state), nil
}

// builderSlackMB is how much less than what it could have an image build beside its node's
// builder keeps, rather than ask again.
const builderSlackMB = 256

// together says that a command waits for the others of its own container, with which it needs
// more than its node has (qits-5342).
func (p *pipeline) together(ctx context.Context, containerID, ref string, wantMB int, never *target.NeverFitsError) string {
	p.mu.Lock()
	refs := slices.DeleteFunc(slices.Sorted(maps.Keys(p.need[containerID])), func(r string) bool { return r == ref })
	p.mu.Unlock()
	var names []string
	for _, r := range refs {
		name := "the build of its image"
		if id, is := stepRunID(r); is {
			name = "another step"
			if run, err := p.s.queries().GetStepRun(ctx, id); err == nil {
				name = run.Step
			}
		}
		names = append(names, name)
	}
	has, both := "has", "both"
	if len(names) > 1 {
		has, both = "have", "all"
	}
	return clip(fmt.Sprintf("waits until %s %s ended: %s together need %d MB, and %s has at most %d MB", strings.Join(names, " and "), has, both, wantMB, never.Node, never.MostMB))
}

// besideBuilder is what an image build gets that has the image builder of its node: that one
// has the memory of the build, so a command that is too large for the node beside it takes
// what one can have there, mostMB. 0 is every other command. waits says that the builder is
// not there just now, as while it is exchanged: a build without it would need all it asks.
func (p *pipeline) besideBuilder(ctx context.Context, l *system.StepLease, c target.Container, mostMB int) (mb int, waits bool) {
	p.mu.Lock()
	build, is := p.builds[l.OwnerRef]
	p.mu.Unlock()
	if !is || mostMB < dsl.FixedLimitMB || p.s.ContainerBuilder == nil {
		return 0, false
	}
	mounts, ready := p.s.ContainerBuilder(ctx, c.ID, c.TargetID)
	if !mounts || !ready {
		return 0, mounts
	}
	if l.Env[ownShared] == "" {
		// It was not there when the build was asked for.
		l.Env = maps.Clone(l.Env)
		l.Env[ownShared] = sharedImage(build)
	}
	return mostMB, false
}

// never answers a command that no node can run (qits-5342): its step fails, and an image's
// build is told when it asks (Step).
func (p *pipeline) never(out system.Lease, why string) system.Lease {
	out.State, out.Detail, out.Never = system.Failed, clip(why), true
	if _, step := stepRunID(out.OwnerRef); !step {
		p.mu.Lock()
		delete(p.pending, out.OwnerRef)
		delete(p.builds, out.OwnerRef)
		delete(p.asked, out.OwnerRef)
		p.failed[out.OwnerRef] = out.Detail
		p.mu.Unlock()
	}
	return out
}

// errReplaced: the step, or the image build, was asked for anew, with another
// token, since this process held its command.
var errReplaced = errors.New("it was asked for anew with another token; this ask of it is dropped")

// holdsToken is nil while l's step, or its image build (qits-4733), still
// holds the token l was given; else it forgets the command and answers
// errReplaced (qits-4732). During a
// rolling deploy two processes pass in turns, and each holds what it asked
// for in its own memory: the new one does not see a command the old one
// holds, asks for its step anew under the same ref and deletes the first
// token. The old one then started its command with the deleted token, and the
// release failed at its first fetch (qworo-rr-85, 2026-12-22 13:53:27Z).
func (p *pipeline) holdsToken(ctx context.Context, l system.StepLease) error {
	if l.CredentialID == "" {
		return nil
	}
	holds := ""
	var err error
	if owner, image := imageCommandOwner(l.OwnerRef); image || imageOwnerRefRule.MatchString(l.OwnerRef) {
		if !image {
			owner = l.OwnerRef // the shared builder's lease of it
		}
		var b store.ReleaseImageBuild
		if b, err = p.s.queries().GetImageBuild(ctx, owner); b.State == ImageBuilding {
			holds = text(b.CredentialID)
		}
	} else {
		id, ok := stepRunID(l.OwnerRef)
		if !ok {
			return nil
		}
		var run store.ReleaseStepRun
		run, err = p.s.queries().GetStepRun(ctx, id)
		holds = text(run.CredentialID)
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if holds == l.CredentialID {
		return nil
	}
	p.s.log().Info("a command this process held was asked for anew with another token; it is not started", "command", l.OwnerRef)
	p.mu.Lock()
	// A newer ask of this process may wait under the same ref.
	dropped := false
	if p.pending[l.OwnerRef].CredentialID == l.CredentialID {
		delete(p.pending, l.OwnerRef)
		delete(p.asked, l.OwnerRef)
		delete(p.refused, l.OwnerRef)
		dropped = true
	}
	p.mu.Unlock()
	if dropped {
		p.s.transient.ok(transientCommandStart + l.OwnerRef)
	}
	return errReplaced
}

// stepRunID is the step run a step command's ref names.
func stepRunID(ref string) (int64, bool) {
	m := stepOwnerRef.FindStringSubmatch(ref)
	if m == nil {
		return 0, false
	}
	id, err := strconv.ParseInt(m[1], 10, 64)
	return id, err == nil
}

// recover reads back, once per request container and process, the memory
// of the commands already running in it. need lives in this process only:
// without this, the first command asked for after a restart resized the
// container to its own memory under a command that still ran, the kernel
// killed that command for its memory, and the MB it still used were free
// for another lease (qits-3717: 13 OOM kills of golden-recordings-maven, 6000
// MB, on qits-laptop at 2026-12-10 18:56Z, right after this service was
// deployed). Only a command the target says still runs counts.
//
// force reads them back again, as the barrier pass does on every pass:
// another replica may have started a command since (a rolling deploy), and
// its memory must never be given back under it.
func (p *pipeline) recover(ctx context.Context, containerID, workKey string, force bool) error {
	p.mu.Lock()
	done := p.recovered[containerID]
	p.mu.Unlock()
	if done && !force {
		return nil
	}
	q := p.s.queries()
	v, err := q.GetVolumeByWorkKey(ctx, workKey)
	if err != nil {
		return err
	}
	runs, err := q.ListLiveStepsOfRequest(ctx, v.RequestID)
	if err != nil {
		return err
	}
	at, err := placesOf(ctx, q, runs...)
	if err != nil {
		return err
	}
	found := map[string]int{}
	for _, run := range runs {
		// A command's lease id is its owner ref; an IMAGE_BUILD lease's is
		// qits-system's, and runs in no request container.
		if run.LeaseID == nil || run.MemoryMb == nil || !stepOwnerRef.MatchString(*run.LeaseID) ||
			run.State != apigen.ReleaseStepStateLeased.String() && run.State != apigen.ReleaseStepStateRunning.String() && run.State != apigen.ReleaseStepStateEnding.String() ||
			at.of(run) != apigen.ReleaseStepPlaceContainer.String() {
			continue
		}
		ref := *run.LeaseID
		p.mu.Lock()
		_, known := p.need[containerID][ref]
		_, waits := p.pending[ref]
		p.mu.Unlock()
		if known || waits {
			continue
		}
		e, err := p.state(ctx, containerID, ref)
		if errors.Is(err, target.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if e.State == target.ExecRunning {
			found[ref] = commandMB(int(*run.MemoryMb))
		}
	}
	// And the release images' own builds (qits-3959).
	if err := p.ownRunning(ctx, containerID, v.RequestID, found); err != nil {
		return err
	}
	p.remember(containerID, found)
	return nil
}

// remember records the commands found running in containerID, and that
// it was read back.
func (p *pipeline) remember(containerID string, found map[string]int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.need[containerID] == nil {
		p.need[containerID] = map[string]int{}
	}
	for ref, mb := range found {
		if _, known := p.need[containerID][ref]; !known {
			p.need[containerID][ref] = mb
			p.started[ref] = containerID
		}
	}
	p.recovered[containerID] = true
}

// recoverPreparer is recover for a target's preparer: the commands of every
// request on its target that still run in it (qits-3950). Without it a
// restarted process gave the preparer's memory back under the checkouts
// it still ran.
func (p *pipeline) recoverPreparer(ctx context.Context, c target.Container, force bool) error {
	p.mu.Lock()
	done := p.recovered[c.ID]
	p.mu.Unlock()
	if done && !force {
		return nil
	}
	q := p.s.queries()
	runs, err := q.ListLiveSteps(ctx)
	if err != nil {
		return err
	}
	at, err := placesOf(ctx, q, runs...)
	if err != nil {
		return err
	}
	found := map[string]int{}
	for _, run := range runs {
		if run.LeaseID == nil || run.MemoryMb == nil || !stepOwnerRef.MatchString(*run.LeaseID) ||
			run.State != apigen.ReleaseStepStateLeased.String() && run.State != apigen.ReleaseStepStateRunning.String() && run.State != apigen.ReleaseStepStateEnding.String() ||
			at.of(run) != apigen.ReleaseStepPlacePreparer.String() || run.TargetID == nil || *run.TargetID != c.TargetID {
			continue
		}
		ref := *run.LeaseID
		p.mu.Lock()
		_, known := p.need[c.ID][ref]
		_, waits := p.pending[ref]
		p.mu.Unlock()
		if known || waits {
			continue
		}
		e, err := p.state(ctx, c.ID, ref)
		if errors.Is(err, target.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if e.State == target.ExecRunning {
			found[ref] = commandMB(int(*run.MemoryMb))
		}
	}
	p.remember(c.ID, found)
	return nil
}

// preparing counts the commands this process runs in the preparer
// containerID. The caller holds p.mu.
func (p *pipeline) preparing(containerID string) int {
	n := 0
	for _, ref := range p.prepping {
		if p.started[ref] == containerID {
			n++
		}
	}
	return n
}

// prune forgets every command this process holds (waiting, running in a
// preparer, or holding memory in a request's container) whose step the
// store no longer holds under that ref: it ended, was superseded, or was
// asked for again under a new attempt, and possibly read by another
// process. Its preparer turn and its memory are given back (done).
//
// Without it a process kept a request's preparer turn for a command
// another replica had read to its end, and every later preparer command
// of that request waited for that turn for good (qits-3876: qorcs-rr-15,
// qlana-rr-33 and qplam-rr-23 on workstation from 07:09:56Z on
// 2026-12-13, as qits-release 2026.1213.70639 rolled out, with their
// steps LEASED and never started for four hours; qorcs-rr-15's release
// commit, READY, waited behind one of them for the object store and was
// never tagged).
func (p *pipeline) prune(ctx context.Context) error {
	live, err := p.s.queries().ListLiveSteps(ctx)
	if err != nil {
		return err
	}
	held := make(map[string]bool, len(live))
	for _, run := range live {
		if run.OwnerRef != nil {
			held[*run.OwnerRef] = true
		}
		if run.LeaseID != nil {
			held[*run.LeaseID] = true
		}
	}
	type command struct{ container, ref string }
	var gone []command
	seen := map[string]bool{}
	// A release image's own build, and its push, is held while its build
	// is (ownHeld).
	p.mu.Lock()
	var images []string
	for ref := range p.pending {
		if _, image := imageCommandOwner(ref); image {
			images = append(images, ref)
		}
	}
	for ref := range p.started {
		if _, image := imageCommandOwner(ref); image {
			images = append(images, ref)
		}
	}
	p.mu.Unlock()
	for _, ref := range images {
		if p.ownHeld(ctx, ref) {
			held[ref] = true
		}
	}
	forget := func(container, ref string) {
		if !held[ref] && !seen[ref] && execRef(ref) {
			seen[ref] = true
			gone = append(gone, command{container, ref})
		}
	}
	var droppedPending []string
	p.mu.Lock()
	for ref := range p.pending {
		if !held[ref] && execRef(ref) {
			delete(p.pending, ref)
			delete(p.builds, ref)
			droppedPending = append(droppedPending, ref)
		}
	}
	for ref := range p.exited {
		if !held[ref] {
			delete(p.exited, ref)
		}
	}
	for ref := range p.asked {
		if _, waits := p.pending[ref]; !waits {
			delete(p.asked, ref)
		}
	}
	for ref := range p.refused {
		if _, waits := p.pending[ref]; !waits {
			delete(p.refused, ref)
		}
	}
	for ref, container := range p.started {
		forget(container, ref)
	}
	for _, ref := range p.prepping {
		forget(p.started[ref], ref)
	}
	for container, refs := range p.need {
		for ref := range refs {
			forget(container, ref)
		}
	}
	p.mu.Unlock()
	for _, ref := range droppedPending {
		p.s.transient.ok(transientCommandStart + ref)
	}
	for _, c := range gone {
		p.s.log().Info("a command this process held is no longer its step's; its turn and memory are given back", "command", c.ref)
		p.done(ctx, c.container, c.ref)
		p.forgetExited(c.ref)
	}
	return nil
}

// leaseOf maps a command's state onto a lease's.
func leaseOf(ref, targetID string, e target.ExecState) system.Lease {
	l := system.Lease{ID: ref, OwnerRef: ref, TargetID: targetID, SlotType: "RELEASE"}
	switch e.State {
	case target.ExecRunning:
		l.State = system.Running
	case target.ExecExited:
		l.State, l.ExitCode, l.OOMKilled, l.EndedAt = system.Exited, e.ExitCode, e.OOMKilled, e.EndedAt
	case target.ExecCancelled:
		l.State, l.Detail = system.Failed, "its command was cancelled"
	default:
		// The target's own reason: a command can be lost while its container runs on (qits-4727).
		l.State, l.Detail = system.Failed, "its command ended without a result"
		if e.Detail != "" {
			l.Detail += ": " + e.Detail
		}
	}
	return l
}

// done forgets what a finished command held: a preparer slot, or the
// memory it declared, which is given back at once while another ask for
// release memory waits on its target, and is kept otherwise (keep).
func (p *pipeline) done(ctx context.Context, containerID, ref string) {
	p.mu.Lock()
	if cid, ok := p.started[ref]; ok {
		p.exited[ref] = cid
	}
	delete(p.started, ref)
	for key, r := range p.prepping {
		if r == ref {
			delete(p.prepping, key)
		}
	}
	had, ok := p.need[containerID][ref]
	delete(p.need[containerID], ref)
	delete(p.states, stateKey(containerID, ref))
	left := 0
	for _, mb := range p.need[containerID] {
		left += mb
	}
	peak := left + p.waitingIn(containerID)
	p.mu.Unlock()
	// While another ask waits on the target, all but what still runs goes
	// back to the target's release memory at once, and a command that
	// waits to grow this container asks again, behind every older ask
	// (qits-3950). While none does, the container keeps what it holds
	// (keep), and only an ask of its own past that is cut to what its
	// waiting commands need now.
	if ok && had > 0 {
		c, err := p.t.Get(ctx, containerID)
		if err == nil {
			if p.othersWait(c.TargetID, c.ID) {
				_, err = p.resize(ctx, c, left)
			} else if mb := keptMB(c, peak, false); mb < c.RequestedMB {
				_, err = p.resize(ctx, c, mb)
			}
		}
		if err != nil && !errors.Is(err, target.ErrFixed) && !errors.Is(err, target.ErrNotFound) {
			p.s.log().Warn("a container's memory could not be given back; the barrier pass gives it back", "container", containerID, "error", err)
		}
	}
}

// giveBack gives c back all but what runs in it, now.
func (p *pipeline) giveBack(ctx context.Context, c target.Container) {
	p.mu.Lock()
	runs := 0
	for _, mb := range p.need[c.ID] {
		runs += mb
	}
	p.mu.Unlock()
	if c.RequestedMB <= runs {
		return
	}
	if _, err := p.resize(ctx, c, runs); err != nil && !errors.Is(err, target.ErrNotFound) {
		p.s.log().Warn("a container's memory could not be given back; the barrier pass gives it back", "container", c.ID, "error", err)
	}
}

// waitingIn is the most memory one command that asked to grow containerID
// and still waits needs (asked). The caller holds p.mu.
func (p *pipeline) waitingIn(containerID string) int {
	most := 0
	for ref, l := range p.pending {
		if p.asked[ref] == containerID {
			most = max(most, commandMB(l.MemoryMB))
		}
	}
	return most
}

// anyTarget keys the asks that may land on any target (asks).
const anyTarget = "*"

// asksMore says whether c's ask waits: it waits for a place, or asks for
// more release memory than qits-system holds for it (HeldMB, else
// GrantedMB). A grant its runner has not applied yet waits for no memory
// of the target, and does not count.
func asksMore(c target.Container) bool {
	return c.State == target.Queued || c.State != target.Ended && c.RequestedMB > max(c.HeldMB, c.GrantedMB)
}

// markAsk records that container id waits on targetID (asks), or that it
// no longer does.
func (p *pipeline) markAsk(targetID, id string, waits bool) {
	if targetID == "" {
		targetID = anyTarget
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !waits {
		delete(p.asks[targetID], id)
		return
	}
	if p.asks[targetID] == nil {
		p.asks[targetID] = map[string]bool{}
	}
	p.asks[targetID][id] = true
}

// othersWait says whether an ask for release memory waits on targetID,
// other than container except's own (qits-4219). A target not named counts
// every ask.
func (p *pipeline) othersWait(targetID, except string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for key, ids := range p.asks {
		if targetID != "" && key != targetID && key != anyTarget {
			continue
		}
		for id := range ids {
			if id != except {
				return true
			}
		}
	}
	return false
}

// idleWait says whether c waits for a growth while it holds more than
// runs, memory no command uses: it gives that back when another ask waits
// (qits-4219), dropping its growth, which its command asks for again from
// what runs. Held and waiting, two containers could each wait for the
// other's kept memory for good.
func idleWait(c target.Container, runs int) bool {
	return asksMore(c) && c.State == target.Running && max(c.HeldMB, c.GrantedMB) > runs
}

// keptMB is the release memory c keeps (qits-4219): peak (what runs in it,
// and the most one command waiting for it needs beside that) when it
// gives back, else what qits-system holds for it now, so its next command
// that fits under that starts at once. It never comes to less than peak,
// and the caller never grows c to it: only an ask above it is cut. A container that
// nodes-control has asks for no more than peak: its home keeps the rest (KeepsItself).
func keptMB(c target.Container, peak int, give bool) int {
	if give || c.KeepsItself {
		return peak
	}
	return max(peak, min(c.RequestedMB, max(c.HeldMB, c.GrantedMB)))
}

// resize asks for mb of release memory for c, unless c asks for mb
// already: a resize that changes nothing is never sent (qits-4153). Each
// one qits-system takes wakes every reader of its lease events, this
// service's next pass too.
func (p *pipeline) resize(ctx context.Context, c target.Container, mb int) (target.Container, error) {
	if c.RequestedMB == mb {
		return c, nil
	}
	return p.t.Resize(ctx, c.ID, mb)
}

// preparerOf is the preparer on targetID that the request of workKey uses: during the move
// to nodes-control a node may have two (qits-5342).
func (p *pipeline) preparerOf(ctx context.Context, targetID, workKey string) (target.Container, error) {
	if t, ok := p.t.(interface {
		PreparerOf(ctx context.Context, targetID, workKey string) (target.Container, error)
	}); ok {
		return t.PreparerOf(ctx, targetID, workKey)
	}
	return p.t.Preparer(ctx, targetID)
}

// preparerID is the preparer that runs on targetID, for the request of workKey. While one in a
// lease is exchanged Preparer may name none, and what ran in it is still read there. The other
// one that the node may have is never meant: it does not know the command, which would run a
// second time.
func (p *pipeline) preparerID(ctx context.Context, targetID, workKey string) (string, error) {
	c, err := p.preparerOf(ctx, targetID, workKey)
	if err != nil || c.ID != "" {
		return c.ID, err
	}
	cs, err := p.t.Preparers(ctx)
	for _, o := range cs {
		if o.TargetID == targetID && o.Home == c.Home {
			return o.ID, nil
		}
	}
	return "", err
}

// where finds the container a started command runs in: from memory, else
// through the store after a restart. "" when there is none.
func (p *pipeline) where(ctx context.Context, ref string) (string, error) {
	p.mu.Lock()
	cid, ok := p.started[ref]
	if !ok {
		cid, ok = p.exited[ref]
	}
	p.mu.Unlock()
	if ok {
		return cid, nil
	}
	if _, image := imageCommandOwner(ref); image {
		return p.ownWhere(ctx, ref)
	}
	m := stepOwnerRef.FindStringSubmatch(ref)
	if m == nil {
		return "", nil
	}
	var id int64
	_, _ = fmt.Sscan(m[1], &id)
	q := p.s.queries()
	run, err := q.GetStepRun(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	at, err := placesOf(ctx, q, run)
	if err != nil {
		return "", err
	}
	if at.of(run) == apigen.ReleaseStepPlacePreparer.String() {
		on := text(run.TargetID)
		v, err := q.GetVolume(ctx, run.RequestID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return "", err
		}
		if on == "" && run.LeaseID == nil {
			// Its ask was cut off before the answer was stored: the command
			// can only run where the request's volume is (qits-4732).
			on = text(v.TargetID)
		}
		if on == "" {
			return "", nil
		}
		return p.preparerID(ctx, on, v.WorkKey)
	}
	row, err := q.LiveContainer(ctx, run.RequestID)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && row.ContainerID == nil {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return *row.ContainerID, nil
}

// FindStep finds a held command by its owner ref, or a live IMAGE_BUILD lease.
// A step's command that neither started nor waits in this process is not
// found: Step answers one that may have been held before a restart as
// waiting while its container is not up.
func (p *pipeline) FindStep(ctx context.Context, ownerRef string) (system.Lease, bool, error) {
	l, found, err := p.Step(ctx, ownerRef)
	if found && err == nil && !commandRan(l) && stepOwnerRef.MatchString(ownerRef) {
		p.mu.Lock()
		_, found = p.pending[ownerRef]
		p.mu.Unlock()
		return l, found, nil
	}
	if found || err != nil {
		return l, found, err
	}
	return p.findLease(ctx, ownerRef)
}

// findLease is the live lease of ownerRef at qits-system. A request whose containers are at
// nodes-control has none there, so nobody is asked for it (qits-5960).
func (p *pipeline) findLease(ctx context.Context, ownerRef string) (system.Lease, bool, error) {
	if p.leaseless(ctx, ownerRef) {
		return system.Lease{}, false, nil
	}
	return p.System.FindStep(ctx, ownerRef)
}

// leaseless says whether ownerRef is of a step or an image of a request at nodes-control.
func (p *pipeline) leaseless(ctx context.Context, ownerRef string) bool {
	q, request := p.s.queries(), ""
	if m := stepOwnerRef.FindStringSubmatch(ownerRef); m != nil {
		id, _ := strconv.ParseInt(m[1], 10, 64)
		if run, err := q.GetStepRun(ctx, id); err == nil {
			request = run.RequestID
		}
	} else if b, err := q.GetImageBuild(ctx, ownerRef); err == nil {
		request = b.RequestID
	}
	if request == "" {
		return false
	}
	v, err := q.GetVolume(ctx, request)
	return err == nil && atNodes(v)
}

// atNodes says whether the request has its volume, and so all its containers, at nodes-control:
// there it is a directory.
func atNodes(v store.ReleaseVolume) bool { return strings.HasPrefix(text(v.VolumeName), "/") }

// OwnLeases lists only IMAGE_BUILD leases owned by this service: exec commands
// end with their step, and standing RELEASE containers are the barrier pass's.
func (p *pipeline) OwnLeases(ctx context.Context) ([]system.Lease, error) {
	all, err := p.System.OwnLeases(ctx)
	if err != nil {
		return nil, err
	}
	var out []system.Lease
	for _, l := range all {
		if l.SlotType == "IMAGE_BUILD" {
			out = append(out, l)
		}
	}
	return out, nil
}

// Step reads a step's command, starting a held one that can start now.
// Real qits-system lease IDs (IMAGE_BUILD) delegate to the underlying System.
func (p *pipeline) Step(ctx context.Context, ref string) (system.Lease, bool, error) {
	if !execRef(ref) {
		return p.System.Step(ctx, ref)
	}
	if id, ok := p.sharedOf(ref); ok {
		return p.sharedStep(ctx, ref, id)
	}
	p.mu.Lock()
	l, held := p.pending[ref]
	p.mu.Unlock()
	if held {
		out, err := p.try(ctx, l)
		if !errors.Is(err, errReplaced) {
			return out, true, err
		}
		// Its step's newer ask may have started it: it is looked for as
		// any command this process does not hold.
	}
	p.mu.Lock()
	why, failed := p.failed[ref]
	p.mu.Unlock()
	if failed {
		return system.Lease{ID: ref, OwnerRef: ref, SlotType: "RELEASE", State: system.Failed, Detail: why}, true, nil
	}
	cid, err := p.where(ctx, ref)
	if err != nil || cid == "" {
		return system.Lease{}, false, err
	}
	c, err := p.t.Get(ctx, cid)
	if errors.Is(err, target.ErrNotFound) {
		return system.Lease{}, false, nil
	}
	if err != nil {
		return system.Lease{}, false, err
	}
	e, err := p.state(ctx, cid, ref)
	if errors.Is(err, target.ErrNotFound) {
		if m := stepOwnerRef.FindStringSubmatch(ref); m != nil {
			var id int64
			_, _ = fmt.Sscan(m[1], &id)
			if run, rerr := p.s.queries().GetStepRun(ctx, id); rerr == nil && run.State == apigen.ReleaseStepStateEnding.String() {
				// A superseded/ending step whose command never started on the target
				// is already gone: do not keep reporting its queued container forever.
				return system.Lease{}, false, nil
			}
		}
		// A command held in a process that restarted: while its container
		// has not started, the step still waits for it, and the start
		// limit, judged from the store, still runs.
		switch c.State {
		case target.Starting:
			return system.Lease{ID: ref, OwnerRef: ref, TargetID: c.TargetID, SlotType: "RELEASE", State: system.Granted}, true, nil
		case target.Queued:
			return system.Lease{ID: ref, OwnerRef: ref, TargetID: c.TargetID, SlotType: "RELEASE", State: system.Queued}, true, nil
		}
		return system.Lease{}, false, nil
	}
	if err != nil {
		return system.Lease{}, false, err
	}
	// A command that ended keeps its memory until its step is ended
	// (EndStep), after its log is read: given back first, the limit fell
	// under what the processes it left behind used, the kernel killed the
	// container, and the failed step's log went with it (qits-4050,
	// qrels-rr-154).
	runs := leaseOf(ref, c.TargetID, e)
	if runs.State == system.Running {
		if since, away := p.runsWithoutDaemon(cid); away {
			runs.DaemonAway = &since
		}
	}
	return p.ownExited(ctx, cid, ref, runs)
}

// EndStep stops a step's command, or ends an IMAGE_BUILD lease.
func (p *pipeline) EndStep(ctx context.Context, ref, reason string) error {
	if !execRef(ref) {
		return p.System.EndStep(ctx, ref, reason)
	}
	if id, ok := p.sharedOf(ref); ok {
		if err := p.System.EndStep(ctx, id, reason); err != nil {
			return err
		}
		p.mu.Lock()
		delete(p.shared, ref)
		p.mu.Unlock()
		return nil
	}
	p.mu.Lock()
	l, held := p.pending[ref]
	delete(p.pending, ref)
	delete(p.builds, ref)
	delete(p.failed, ref)
	p.mu.Unlock()
	if held {
		p.s.transient.ok(transientCommandStart + ref)
		if err := p.withdraw(ctx, ref); err != nil {
			return err
		}
		if l.Place != apigen.ReleaseStepPlacePreparer.String() && strings.HasPrefix(reason, "its lease was granted and never started") {
			if c, err := p.container(ctx, l); err == nil && c.State == target.Starting {
				return p.endContainer(ctx, c.ID, reason)
			}
		}
		return nil
	}
	cid, err := p.where(ctx, ref)
	if err != nil || cid == "" {
		return err
	}
	if strings.HasPrefix(reason, "its lease was granted and never started") {
		if c, err := p.t.Get(ctx, cid); err == nil && c.State == target.Starting {
			return p.endContainer(ctx, cid, reason)
		}
	}
	err = p.t.Cancel(ctx, cid, ref)
	if err != nil && !errors.Is(err, target.ErrNotFound) {
		// Its memory stays asked for while the command may still run: the
		// end is asked again (ending), and a cancel that lands gives it back.
		return err
	}
	p.done(ctx, cid, ref)
	p.forgetExited(ref)
	return nil
}

// forgetExited forgets where an ended command ran: its step ended it.
func (p *pipeline) forgetExited(ref string) {
	p.mu.Lock()
	delete(p.exited, ref)
	p.mu.Unlock()
}

// Seekable says whether ref's log cursor is a byte offset: a command's, read
// in its container (target.Log), not a shared builder's lease.
func (p *pipeline) Seekable(ref string) bool {
	if !execRef(ref) {
		return false
	}
	_, shared := p.sharedOf(ref)
	return !shared
}

// LogPage reads a command's log, or an IMAGE_BUILD lease's log page.
func (p *pipeline) LogPage(ctx context.Context, ref, after string) (system.LogPage, error) {
	if !execRef(ref) {
		return p.System.LogPage(ctx, ref, after)
	}
	if id, ok := p.sharedOf(ref); ok {
		return p.System.LogPage(ctx, id, after)
	}
	cid, err := p.where(ctx, ref)
	if err != nil {
		return system.LogPage{}, err
	}
	if cid == "" {
		return system.LogPage{}, fmt.Errorf("%w: command %s runs in no container this service knows", system.ErrNoLog, ref)
	}
	pg, err := p.t.Log(ctx, cid, ref, after)
	if errors.Is(err, target.ErrNotFound) {
		// Which command, where, and the answer (qits-3969): a step whose
		// log is gone says so, never only that there is none.
		return system.LogPage{}, fmt.Errorf("%w: command %s in lease %s: %v", system.ErrNoLog, ref, cid, err)
	}
	if err != nil {
		return system.LogPage{}, err
	}
	return system.LogPage{Text: pg.Text, Truncated: pg.Next != "", Next: pg.Next, End: pg.End}, nil
}

// endContainer ends a request's container and its row.
func (p *pipeline) endContainer(ctx context.Context, containerID, why string) error {
	if err := p.t.End(ctx, containerID, why); err != nil && !errors.Is(err, target.ErrNotFound) {
		return err
	}
	p.mu.Lock()
	delete(p.need, containerID)
	p.mu.Unlock()
	return p.s.queries().EndContainerByID(ctx, store.EndContainerByIDParams{ContainerID: &containerID, Detail: &why, UpdatedAt: p.s.now()})
}

// end ends a container for the barrier pass; a failure is logged, and the
// next pass ends it.
func (p *pipeline) end(ctx context.Context, containerID, why string) {
	if err := p.endContainer(ctx, containerID, why); err != nil {
		p.s.log().Warn("a request's container could not be ended; a later pass ends it", "container", containerID, "error", err)
	}
}

// endRequest ends the request's live container, before its volume goes.
func (p *pipeline) endRequest(ctx context.Context, requestID string) error {
	return p.endLive(ctx, requestID, "the request ended")
}

// endLive ends the request's live container, if it has one, for why.
func (p *pipeline) endLive(ctx context.Context, requestID, why string) error {
	row, err := p.s.queries().LiveContainer(ctx, requestID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if row.ContainerID == nil {
		return p.s.queries().EndContainer(ctx, store.EndContainerParams{ID: row.ID, Detail: &why, UpdatedAt: p.s.now()})
	}
	if k, ok := p.s.Builds.(interface {
		KeepLogs(ctx context.Context, requestID, why string)
	}); ok {
		// An image build that runs in it is no step, and no step's end
		// keeps its log (qits-5234).
		k.KeepLogs(ctx, requestID, why)
	}
	return p.endContainer(ctx, *row.ContainerID, why)
}

// containerIdle is how long a request's container idles before it ends
// for an approval not given yet or a fold that is gone (idleEnd): a
// passing state, such as an approval gate read again, ends nothing. Every
// other idle wait is bounded by the idle cap instead (Service.IdleCap).
const containerIdle = 2 * time.Minute

// gated says nothing of a request can run now, so its container idles at
// the floor (barriers; idleEnd says when it ends): the
// next step of each worktree waits at a gate (gateWait; the steps after it
// wait for it), or no step is live (the approval of a release not given
// yet, the request done), or every queued step is one that cannot start
// (stuck: its request CONFLICTED or SOURCE_MISSING, its worktree left or
// moved on, its volume not held; the step pass starts none of them). A step
// that waits for memory, for its turn or for a preparer command keeps the
// container, and so does every step that is not queued: a running step is
// never cut.
func gated(live []store.ReleaseStepRun, stuck func(store.ReleaseStepRun) bool) bool {
	next := map[int64]store.ReleaseStepRun{}
	for _, st := range live {
		if st.State != apigen.ReleaseStepStateQueued.String() {
			return false
		}
		if stuck(st) {
			continue
		}
		if n, ok := next[st.WorktreeID]; !ok || st.Generation > n.Generation ||
			st.Generation == n.Generation && st.Position < n.Position {
			next[st.WorktreeID] = st
		}
	}
	for _, st := range next {
		if st.Detail == nil || !strings.HasPrefix(*st.Detail, gateWait) {
			return false
		}
	}
	return true
}

// stuck answers whether a queued step of the request can never start as
// things stand: advance starts no step while the volume is not held, of a
// worktree that left, of a move its worktree moved past, or of a worktree
// its request's state does not run (worktreeRunnable: a CONFLICTED request
// runs nothing of its fold until it folds again). Such a step holds no
// container (qits-3740: qplam-rr-12, CONFLICTED, kept rel-qplam-rr-12-c6
// for hours on qits-laptop with two automation publish steps queued, and
// every other request container there queued for its memory); a new fold
// asks for a new one.
func (p *pipeline) stuck(ctx context.Context, requestID string, v store.ReleaseVolume) (func(store.ReleaseStepRun) bool, error) {
	q := p.s.queries()
	r, err := q.GetRequest(ctx, requestID)
	if err != nil {
		return nil, err
	}
	worktrees, err := q.ListWorktrees(ctx, requestID)
	if err != nil {
		return nil, err
	}
	byID := make(map[int64]store.ReleaseWorktree, len(worktrees))
	for _, w := range worktrees {
		byID[w.ID] = w
	}
	return func(st store.ReleaseStepRun) bool {
		w, ok := byID[st.WorktreeID]
		return v.State != apigen.ReleaseVolumeStateHeld.String() || !ok || w.State == Left || st.Generation < w.Generation ||
			!worktreeRunnable(w.Kind, r)
	}, nil
}

// preparers gives every preparer back all but what runs in it and what
// waits for it (qits-3950): after a restart, or a give-back that failed,
// no preparer keeps memory nothing uses. A preparer that runs a command,
// or has one waiting, keeps what it holds while no other ask waits on its
// target (qits-4219): the requests' preparation steps follow one another
// there, and each would otherwise wait for a growth.
func (p *pipeline) preparers(ctx context.Context, cs []target.Container) {
	for _, c := range cs {
		if c.State != target.Running {
			continue
		}
		if err := p.recoverPreparer(ctx, c, true); err != nil {
			p.s.log().Warn("the memory of a preparer could not be read back; none is given back", "container", c.ID, "error", err)
			continue
		}
		p.mu.Lock()
		runs := 0
		for _, mb := range p.need[c.ID] {
			runs += mb
		}
		peak, busy := runs, runs > 0
		for _, l := range p.pending {
			if l.Place == apigen.ReleaseStepPlacePreparer.String() && (l.TargetID == "" || l.TargetID == c.TargetID) {
				busy = true
				if w := runs + commandMB(l.MemoryMB); w > peak {
					peak = w
				}
			}
		}
		p.mu.Unlock()
		give := !busy || p.othersWait(c.TargetID, c.ID)
		mb := keptMB(c, peak, give)
		if give && idleWait(c, runs) {
			mb = runs
		}
		if c.RequestedMB > mb {
			if _, err := p.resize(ctx, c, mb); err != nil && !errors.Is(err, target.ErrFixed) {
				p.s.log().Warn("a preparer's memory could not be given back", "container", c.ID, "error", err)
			}
		}
	}
}

// rerank moves the request's container, and with it every live lease of
// the request, to its request's priority, when that moved since it was
// last set (or is not known, after a restart): its queued work and its
// growths are re-ranked at once (qits-3950). It never makes a container:
// one that no longer waits or runs has nothing to re-rank.
func (p *pipeline) rerank(ctx context.Context, row store.ReleaseContainer, c target.Container) {
	r, ok := p.t.(target.Ranker)
	if !ok {
		return
	}
	rank, err := p.s.rank(ctx, row.RequestID)
	if err != nil {
		p.s.log().Warn("a request's priority could not be read", "request", row.RequestID, "error", err)
		return
	}
	p.mu.Lock()
	was, known := p.ranks[c.ID]
	p.mu.Unlock()
	if known && was == rank {
		return
	}
	if _, err := r.Rerank(ctx, c.ID, rank); err != nil && !errors.Is(err, target.ErrFixed) {
		p.s.log().Warn("a request's work could not be re-ranked; it is asked again", "request", row.RequestID, "error", err)
		return
	}
	p.mu.Lock()
	p.ranks[c.ID] = rank
	p.mu.Unlock()
}

// survey reads anew which asks for release memory wait on each target
// (asks, qits-4219): every container here (the preparers and the request
// containers) whose ask waits (asksMore), every container that could not
// be read, and every request that waits for a node, on each target that
// has a free place for it (or the one it moves to). Every RELEASE lease is
// this service's, so nothing else asks for release memory. What cannot be
// read counts as waiting everywhere: memory goes back rather than wait.
func (p *pipeline) survey(ctx context.Context, cs []target.Container, unread bool) {
	asks := map[string]map[string]bool{}
	add := func(targetID, id string) {
		if targetID == "" {
			targetID = anyTarget
		}
		if asks[targetID] == nil {
			asks[targetID] = map[string]bool{}
		}
		asks[targetID][id] = true
	}
	if unread {
		add(anyTarget, "")
	}
	for _, c := range cs {
		if asksMore(c) {
			add(c.TargetID, c.ID)
		}
	}
	volumes, err := p.s.queries().ListUnheldVolumes(ctx)
	switch {
	case err != nil:
		add(anyTarget, "")
	case len(volumes) > 0:
		var free map[string]int
		if p.System != nil {
			_, free, err = p.s.roomsAndPlaces(ctx, "", "")
		}
		if p.System == nil || err != nil {
			add(anyTarget, "")
		}
		for _, v := range volumes {
			if v.MoveTo != nil {
				add(*v.MoveTo, v.WorkKey)
				continue
			}
			for id, n := range free {
				if n > 0 {
					add(id, v.WorkKey)
				}
			}
		}
	}
	p.mu.Lock()
	p.asks = asks
	p.mu.Unlock()
}

// barriers keeps each request's container while nothing of its request
// can start (gated) at the memory floor, and ends it only for the reasons
// idleEnd names (qits-4250): an approval not given yet, a fold that is
// gone, or the idle cap. (A newer fold, or a step of another image, ends
// the container when its next step asks for one: container.)
// A container the target ended is marked ended. Memory no command needs is
// given back: at once while another ask waits on its target or nothing of
// its request can start now (gated), else it is kept (keep, qits-4219).
func (p *pipeline) barriers(ctx context.Context) error {
	q := p.s.queries()
	rows, err := q.ListLiveContainers(ctx)
	if err != nil {
		return err
	}
	// Every container is read first: which asks wait is known before any
	// memory is given back or kept.
	type read struct {
		row store.ReleaseContainer
		c   target.Container
		err error
	}
	var reads []read
	var all []target.Container
	unread := false
	for _, row := range rows {
		if row.ContainerID == nil {
			continue
		}
		c, err := p.t.Get(ctx, *row.ContainerID)
		reads = append(reads, read{row, c, err})
		if err == nil {
			all = append(all, c)
		} else if !errors.Is(err, target.ErrNotFound) {
			unread = true
		}
	}
	preps, err := p.t.Preparers(ctx)
	if err != nil {
		p.s.logTransient(transientPreparers,
			"the preparers could not be read; their memory is given back on a later pass",
			"the preparers have not been readable from qits-system; check qits-system health",
			"error", err)
		unread = true
	} else {
		p.s.transient.ok(transientPreparers)
	}
	p.preps = preps
	p.survey(ctx, append(all, preps...), unread)
	p.preparers(ctx, preps)
	for _, rd := range reads {
		row, c, err := rd.row, rd.c, rd.err
		if errors.Is(err, target.ErrNotFound) || err == nil && c.State == target.Ended {
			p.s.transient.ok(transientContainer + *row.ContainerID)
			p.s.transient.ok(transientContainerMem + *row.ContainerID)
			if err := q.EndContainer(ctx, store.EndContainerParams{ID: row.ID, Detail: ptr("the target ended it"), UpdatedAt: p.s.now()}); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			p.s.logTransient(transientContainer+*row.ContainerID,
				"a request's container could not be read",
				"a request's container has not been readable from qits-system; check qits-system and the target runner",
				"container", *row.ContainerID, "error", err)
			continue
		}
		p.s.transient.ok(transientContainer + *row.ContainerID)
		live, err := q.ListLiveStepsOfRequest(ctx, row.RequestID)
		if err != nil {
			return err
		}
		p.rerank(ctx, row, c)
		// Commands running in it, and those waiting to (for memory, say).
		v, err := q.GetVolume(ctx, row.RequestID)
		if err != nil {
			return err
		}
		// need lives in this process: after a restart it is read back
		// first, or the memory of a command that still runs looks unneeded
		// and is given back under it (qits-3738: on qits-laptop at
		// 2026-12-11 00:16Z, right after a deploy, rel-qcons-rr-20-c1 went
		// back to its 1 GiB under golden-recordings-maven, 6000 MB, and the
		// kernel killed it at a peak of 1.6 GB). Unread, nothing is given back.
		if err := p.recover(ctx, c.ID, v.WorkKey, true); err != nil {
			p.s.logTransient(transientContainerMem+c.ID,
				"the memory of a request's container could not be read back; none is given back",
				"the memory of a request's container has not been readable back from qits-system; check qits-system and the target runner",
				"container", c.ID, "error", err)
			continue
		}
		p.s.transient.ok(transientContainerMem + c.ID)
		p.mu.Lock()
		runs := 0
		for _, mb := range p.need[c.ID] {
			runs += mb
		}
		peak := runs
		for _, l := range p.pending {
			if l.Place != apigen.ReleaseStepPlacePreparer.String() && l.WorkKey == v.WorkKey {
				if w := runs + commandMB(l.MemoryMB); w > peak {
					peak = w
				}
			}
		}
		p.mu.Unlock()
		stuck, err := p.stuck(ctx, row.RequestID, v)
		if err != nil {
			return err
		}
		held := gated(live, stuck)
		// A request that idles (a gate, an upstream, an approval, or
		// nothing left to run) keeps nothing past what runs in it: its
		// container idles at the floor (qits-4250).
		give := held || p.othersWait(c.TargetID, c.ID)
		mb := keptMB(c, peak, give)
		if give && idleWait(c, runs) {
			mb = runs
		}
		if c.RequestedMB > mb {
			if _, err := p.resize(ctx, c, mb); err != nil {
				p.s.log().Warn("a container's memory could not be given back", "container", c.ID, "error", err)
			}
		}
		// A command running in it (a release image's own build, which is no
		// step) keeps it, as a step does (qits-3959).
		if runs > 0 || !held {
			if row.IdleSince != nil {
				if err := q.SetContainerIdle(ctx, store.SetContainerIdleParams{ID: row.ID, UpdatedAt: p.s.now()}); err != nil {
					return err
				}
			}
			continue
		}
		if row.IdleSince == nil {
			if err := q.SetContainerIdle(ctx, store.SetContainerIdleParams{ID: row.ID, IdleSince: ptr(p.s.now()), UpdatedAt: p.s.now()}); err != nil {
				return err
			}
			continue
		}
		why, after, err := p.idleEnd(ctx, row, v)
		if err != nil {
			return err
		}
		if p.s.now().Sub(*row.IdleSince) >= after {
			p.end(ctx, *row.ContainerID, why)
		}
	}
	return nil
}

// The details of a container that ended idle (idleEnd, qits-4250).
const (
	endApproval = "its fold waits for an approval not given yet"
	endFoldGone = "its fold can no longer be built"
	endNewFold  = "a newer fold replaced the one it built"
	endIdleCap  = "it idled at the memory floor for the idle cap"
)

// idleEnd says why an idle container of the request ends, and after how
// long idle (qits-4250, owner decision (c) on qits-3601). A container ends
// only when
//   - its fold waits for an approval not given yet: a green build, the
//     approval gate pending (Gates.AwaitsApproval);
//   - its fold is gone: a newer fold replaced it, or the request is
//     CONFLICTED or SOURCE_MISSING (qits-3740), or its volume is no
//     longer held (it is let go or moves);
//
// each after containerIdle, or when it idled for the idle cap
// (QITS_RELEASE_CONTAINER_IDLE_CAP) whatever it waits for: a gate, an
// upstream, the next automation step, the release after a build that
// needs no approval, the request's end. Before that it is kept at the
// memory floor, so its next step runs in it, with no new container. (A
// step of another image, a new fold that runs, the request's end and the
// target end it elsewhere: container, endRequest, barriers.)
func (p *pipeline) idleEnd(ctx context.Context, row store.ReleaseContainer, v store.ReleaseVolume) (string, time.Duration, error) {
	q := p.s.queries()
	if fold, err := q.GetFoldWorktree(ctx, row.RequestID); err == nil && fold.Generation > row.FoldGeneration {
		return endNewFold, containerIdle, nil
	} else if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", 0, err
	}
	r, err := q.GetRequest(ctx, row.RequestID)
	if err != nil {
		return "", 0, err
	}
	if r.State == requests.Conflicted || r.State == requests.SourceMissing || v.State != apigen.ReleaseVolumeStateHeld.String() {
		return endFoldGone, containerIdle, nil
	}
	if r.State == requests.Folded && r.MergedSha != nil && p.s.Gates != nil {
		waits, err := p.s.Gates.AwaitsApproval(ctx, r.ID, *r.MergedSha)
		if err != nil {
			p.s.log().Warn("whether a fold waits for its approval could not be read; its container is kept", "request", r.ID, "error", err)
		} else if waits {
			return endApproval, containerIdle, nil
		}
	}
	return endIdleCap, p.s.idleCap(), nil
}
