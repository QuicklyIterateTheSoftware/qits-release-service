package checkout

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/system"
)

// A request's work volume ties every step of it to one node. A request
// that waits there for memory or a builder, while another node has room
// for its next step now, moves to that node (qits-3964): the same move as
// a volume lost with its node (moveAnew, qits-3962), made on purpose. Its
// volume is purged and held anew on the node with room, its worktrees that
// are not done check out again there, and its steps run from the first one
// whose output the volume held. A publish that passed and an image pushed
// are not done again (published, imagebuilds).
//
// A request moves only while none of its steps runs, never in the middle
// of one. On command (Relocate) it moves at once, or once its running step
// ended. By itself (qits-3997) it moves only when the move throws no work
// away and the node it goes to can run its next step now:
//   - no step of the repository's (its own or its archetype's) in a
//     worktree that is not done passed at its commit. Such a step's output
//     is on the old volume, which the move purges, so the step would run
//     again: the request stays and finishes where it is. This is also what
//     keeps a request that passed its build, with only small steps left,
//     where it is. The platform's steps (the checkout, its checks and
//     fetches) are the move's own cost;
//   - its waiting step waited MoveWait, timed from when that step began to
//     wait, plus what the preparation the move runs again took: the
//     platform's steps, and what a done worktree checked out and fetched
//     on the volume, which the next one would find there (qits-4373);
//   - the node has room, by qits-system's own count (GET /targets/capacity,
//     which counts keeps and waiting growths since qits-3977), for the
//     waiting step and for the largest command the move runs again first;
//   - the node takes one more request (qits-4022): qits-system's
//     requestsFree, the check a new request is placed by, less the moves on
//     their way there. A node gets no more requests than it builds at once,
//     however much memory it has free;
//   - it moved no sooner than MoveEvery before, so it never goes back and
//     forth.
//
// A request whose next step waits because its node is in maintenance or
// quarantined moves by itself too (qits-5200), by the same rules but the
// first two: it waits for the node, not for its turn there, so passed work
// is weighed, not kept at any price. What the move costs is MoveWait, the
// preparation, and the time the passed steps took that it runs again. It
// moves at once when the window ends later than that. An end nobody knows (a
// window or a quarantine that a person ends) may come at any moment: then it
// moves once it waited as long as the move costs. A node that is offline is
// no such wait: its runner is back within seconds of every deploy of
// qits-system, and qits-system gives its volumes up after a grace
// (volumesLost).
//
// Who may take a node's free place, in this order (qits-4373). qits-system
// counts a request on its node only once its volume is held there, or while
// its container is alive, so this service, which asks for every volume and
// container, keeps the places of the first two:
//
//  1. a request on its way there (placesFree): its old volume is being
//     purged, or will be in the next pass. For at most placeHold after the
//     move began. A move that still waits for its step to end keeps none, nor
//     does one with force before it began: it goes past the bound;
//  2. a request that waits for a place on its own volume (errWaitPlace,
//     ListPlaceWaiters), by the queue's order: priority, then when it
//     opened. It is kept one place it can use: on its own node, else on one
//     that reports what its release.yml requires. For at most placeHold after
//     such a place was free and it did not take it (placeOffers);
//  3. a request that resumes on its node and counts there no longer
//     (placeAgain), and one that holds no volume yet (placeLeft), each
//     behind the requests of 2 that come before it in the queue. Those that
//     hold none are asked for in the queue's order (volumes): one that finds
//     no place keeps every node that reports what it requires from those
//     behind it, and no other node (qits-4378).
//
// A request that has a place and moves for memory, or on command, goes only
// behind 1: it gives a place back for the one it takes. So a place is kept
// from a request that could use it for at most placeHold by a move, and
// placeHold more by those that wait.
//
// A step whose node refused or failed to start its command (wait_on NODE,
// qits-4386) has its memory and waits for no room: its request does not move
// for it, so it enters none of this order.
//
// Every move goes only to a node with a free place, a move on command too.
// qits-system holds to that bound as well: a hold that names a node at its
// bound is refused, and the request is held without a node, so it waits
// unprovisioned in the one queue at its place (priority, then when it
// opened) and the next free place anywhere takes it. Only a person's move
// by name with force goes past the bound.

// MoveWait is how long a request's step waits for memory or a builder on
// its node, with no step running, before the request moves by itself; the
// time its preparation took is added (moveCost.redo).
//
// It is what a move itself costs, so a request waits as long as the move
// would take before it moves: from 2026-12-17 to 22, 40 moves of a request
// by itself that kept their node took a median of 61 s from the decision to
// the first step there (qits-4373).
const MoveWait = time.Minute

// placeHold is how long a place is kept for a request that does not take
// it: a move takes a minute (MoveWait), and past five something is stuck
// that must not hold up others (qits-4373).
const placeHold = 5 * time.Minute

// movePatience is how long a move asks a node that is full, or whose CPUs
// are busy, before qits-system places the request instead (qits-4373). A
// node's CPUs are busy for moments at a time, and the move already gave up
// its old volume for this node.
const movePatience = 90 * time.Second

// MoveEvery is the least time between two moves of a request by itself.
const MoveEvery = 5 * time.Minute

// moveNote starts the volume's detail while it moves to a node with room.
const moveNote = "The request moves to a node with room; its steps run there from the first one whose output the volume held: "

// The errors of Relocate.
var (
	// ErrNotMovable: the request has no volume held on a node, or ended.
	ErrNotMovable = errors.New("the request cannot move")
	// ErrStepRuns: a step of the request runs; force waits for it.
	ErrStepRuns = errors.New("a step of the request runs")
	// ErrNoRoom: no other node can take the request now.
	ErrNoRoom = errors.New("no other node has room or a free place for the request")
	// ErrTargetFull: the node named holds as many requests as it builds at
	// once (qits-4022); force moves the request there anyway.
	ErrTargetFull = errors.New("the node holds as many requests as it builds at once")
	// ErrNoTarget: no node of that name.
	ErrNoTarget = errors.New("no such node")
)

// Relocation is what Relocate did.
type Relocation struct {
	// From is the node that holds the request's volume now; To the node it
	// moves to, "" while qits-system chooses it.
	From, To string
	// Waits says the move waits for the step that runs to end.
	Waits bool
}

// Targets resolves a node's name (or its id) to its id at qits-system.
type Targets interface {
	TargetNames(ctx context.Context) (map[string]string, error)
}

// Relocate moves request requestID to node target (a name or an id; ""
// is the node with the most room and a free place) on command. A step that
// runs refuses it (ErrStepRuns) unless force, which makes the move once the
// step ended. A node named that takes no more requests refuses it
// (ErrTargetFull, qits-4022) unless force, which moves the request there
// past that bound. The move itself is made by the next pass (volumesMove).
func (s *Service) Relocate(ctx context.Context, requestID, target string, force bool, names Targets) (Relocation, error) {
	q := s.queries()
	v, err := q.GetVolume(ctx, requestID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Relocation{}, fmt.Errorf("%w: it holds no volume yet", ErrNotMovable)
	}
	if err != nil {
		return Relocation{}, err
	}
	if v.State != apigen.ReleaseVolumeStateHeld.String() || v.TargetID == nil {
		return Relocation{}, fmt.Errorf("%w: its volume is %s, not held on a node", ErrNotMovable, strings.ToLower(v.State))
	}
	byID := map[string]string{}
	if names != nil {
		if byID, err = names.TargetNames(ctx); err != nil {
			return Relocation{}, err
		}
	}
	out := Relocation{From: nameOf(byID, *v.TargetID)}
	to := ""
	if target != "" {
		for id, name := range byID {
			if id == target || name == target {
				to = id
			}
		}
		if to == "" {
			return Relocation{}, fmt.Errorf("%w: %s", ErrNoTarget, target)
		}
		if to == *v.TargetID {
			return Relocation{}, fmt.Errorf("%w: it is on %s already", ErrNotMovable, nameOf(byID, to))
		}
		// qits-4173: not even force puts it on a node its leases are
		// refused on.
		requires, err := s.requiresOf(ctx, requestID)
		if err != nil {
			return Relocation{}, err
		}
		if s.System != nil && (!force || len(requires) > 0) {
			rooms, free, err := s.roomsAndPlaces(ctx, requestID, to)
			if err != nil {
				return Relocation{}, err
			}
			for _, r := range rooms {
				if r.TargetID == to && r.Away != "" && !force {
					return Relocation{}, fmt.Errorf("%w: %s takes no request now: %s", ErrNotMovable, nameOf(byID, to), r.Away)
				}
				if r.TargetID == to && !r.Reports(requires) {
					return Relocation{}, fmt.Errorf("%w: %s does not report %s, which .config/qits/release.yml requires",
						ErrNotMovable, nameOf(byID, to), strings.Join(requires, ", "))
				}
			}
			if !force && free[to] <= 0 {
				return Relocation{}, fmt.Errorf("%w: %s", ErrTargetFull, nameOf(byID, to))
			}
		}
	} else {
		if s.System == nil {
			return Relocation{}, ErrNoRoom
		}
		rooms, free, err := s.roomsAndPlaces(ctx, requestID, *v.TargetID)
		if err != nil {
			return Relocation{}, err
		}
		requires, err := s.requiresOf(ctx, requestID)
		if err != nil {
			return Relocation{}, err
		}
		best, ok := mostRoomFor(s.largeEnough(ctx, v.WorkKey, rooms, requires), *v.TargetID, 0, requires, func(id string) bool { return free[id] > 0 })
		if !ok {
			return Relocation{}, ErrNoRoom
		}
		to = best.TargetID
	}
	out.To = nameOf(byID, to)
	live, err := q.ListLiveStepsOfRequest(ctx, requestID)
	if err != nil {
		return Relocation{}, err
	}
	if runs := runningStep(live); runs != nil {
		if !force {
			return Relocation{}, fmt.Errorf("%w: %s/%s", ErrStepRuns, runs.Phase, runs.Step)
		}
		out.Waits = true
	}
	// qits-4022: a node named with force takes it past its bound.
	forced := force && target != ""
	if err := q.AskVolumeMove(ctx, store.AskVolumeMoveParams{RequestID: requestID, MoveAskedAt: ptr(s.now()), MoveTo: &to, MoveForce: forced}); err != nil {
		return Relocation{}, err
	}
	s.log().Info("a request is moved on command", "request", requestID, "from", out.From, "to", out.To, "waits", out.Waits, "force", forced)
	s.Kick()
	return out, nil
}

func nameOf(names map[string]string, id string) string {
	if n := names[id]; n != "" {
		return n
	}
	return id
}

// runningStep is a live step that runs, or is placed to run, on the
// request's node: one past waiting for its lease or command. Nil when
// none does: every live step is queued or waits.
func runningStep(live []store.ReleaseStepRun) *store.ReleaseStepRun {
	for i, run := range live {
		switch {
		case run.State == apigen.ReleaseStepStateRunning.String(), run.State == apigen.ReleaseStepStateEnding.String(), run.StartedAt != nil,
			run.State == apigen.ReleaseStepStateLeased.String() && run.GrantedAt != nil:
			return &live[i]
		}
	}
	return nil
}

// roomWait is a request's step that waits for memory or a builder on its
// node: what it needs there, and on which kind of room. node: it waits for
// the node itself (nodeHeld).
type roomWait struct {
	run        store.ReleaseStepRun
	needMB     int
	imageBuild bool
	node       bool
}

// nodeHeld says whether a wait's detail says that the node takes nothing
// because it is in maintenance or quarantined: a lease has no field for it.
func nodeHeld(detail string) bool {
	return strings.Contains(detail, " is in maintenance ") || strings.HasSuffix(detail, " is quarantined")
}

// waitsForRoom is the step of live that waits for release memory or a
// builder on the request's node, else the one that waits for the node
// itself, when no step runs; false otherwise. A step
// that waits on its node to start its command (WaitOn) is never one, whatever
// the words of the failure name (qits-4386).
func waitsForRoom(live []store.ReleaseStepRun) (roomWait, bool) {
	if len(live) == 0 || runningStep(live) != nil {
		return roomWait{}, false
	}
	var held roomWait
	for _, run := range live {
		if run.State != apigen.ReleaseStepStateLeased.String() || run.WaitOn != nil || run.Detail == nil || !strings.HasPrefix(*run.Detail, "Waiting: ") {
			continue
		}
		need := dsl.FixedLimitMB
		if run.MemoryMb != nil && *run.MemoryMb > 0 {
			need = int(*run.MemoryMb)
		}
		// Before the words for room: a person writes the window's reason. A
		// preparer that is replaced cannot start on such a node either.
		if nodeHeld(*run.Detail) || strings.Contains(*run.Detail, errWaitPreparer.Error()) {
			if !held.node {
				held = roomWait{run: run, needMB: need, node: true}
			}
			continue
		}
		if run.WaitRoomMb != nil {
			// Its container says so itself, and its words may name anything: a service whose
			// turn it is, say (qits-5342).
			return roomWait{run: run, needMB: max(need, int(*run.WaitRoomMb))}, true
		}
		d := strings.ToLower(*run.Detail)
		builder := strings.Contains(d, "builder")
		if !builder && !strings.Contains(d, "memory") && !strings.Contains(d, "mb free") {
			continue
		}
		if strings.Contains(d, "preparer") {
			// The node's preparer, not its room, holds it.
			continue
		}
		return roomWait{run: run, needMB: need, imageBuild: builder}, true
	}
	return held, held.node
}

// roomsAndPlaces reads each node's room for a command, and how many more
// requests it takes now (placesFree). except is a request whose own move
// on its way is not counted. While qits-system is silent they are the listed nodes alone, and
// about node, when it is another one ("" for none), nothing is said on a guess.
func (s *Service) roomsAndPlaces(ctx context.Context, except, node string) ([]system.Room, map[string]int, error) {
	rooms, err := s.System.Room(ctx, false)
	if err != nil && !(system.IsPartial(err) && (node == "" || roomRead(rooms, node))) {
		return nil, nil, err
	}
	if err == nil {
		s.transient.ok(transientNodesRoom)
	}
	free, err := s.placesFree(ctx, rooms, except)
	return rooms, free, err
}

// roomRead says whether the answer rooms has the node.
func roomRead(rooms []system.Room, node string) bool {
	return slices.ContainsFunc(rooms, func(r system.Room) bool { return r.TargetID == node })
}

// placesFree is how many more requests each node takes now (qits-4022):
// qits-system's count (Room.RequestsFree, the check a new request is placed
// by) less the moves on their way to it, which qits-system counts only once
// they are held there. except is a request whose own move is not counted.
func (s *Service) placesFree(ctx context.Context, rooms []system.Room, except string) (map[string]int, error) {
	free := make(map[string]int, len(rooms))
	for _, r := range rooms {
		free[r.TargetID] = r.RequestsFree
	}
	moving, err := s.queries().ListMovingVolumes(ctx)
	if err != nil {
		return nil, err
	}
	for _, v := range moving {
		if v.MoveTo == nil || v.RequestID == except {
			continue
		}
		keeps, err := s.keepsPlace(ctx, v)
		if err != nil {
			return nil, err
		}
		if keeps {
			free[*v.MoveTo]--
		}
	}
	return free, nil
}

// keepsPlace says whether the place v moves to is kept for it: while its old
// volume goes, for placeHold; and before that only when the next pass
// begins the move.
func (s *Service) keepsPlace(ctx context.Context, v store.ReleaseVolume) (bool, error) {
	if v.State != apigen.ReleaseVolumeStateHeld.String() {
		began := moveBegan(v)
		return began != nil && s.now().Sub(*began) < placeHold, nil
	}
	if v.MoveForce {
		return false, nil
	}
	live, err := s.queries().ListLiveStepsOfRequest(ctx, v.RequestID)
	return runningStep(live) == nil, err
}

// moveBegan is when the move v is on began, nil when it is on none: held
// since its last move, its volume goes for another reason (holdAnew, lost).
func moveBegan(v store.ReleaseVolume) *time.Time {
	if v.State != apigen.ReleaseVolumeStateCommissioning.String() || v.MovedAt == nil || v.HeldAt != nil && v.MovedAt.Before(*v.HeldAt) {
		return nil
	}
	return v.MovedAt
}

// placesFor is what each node has free for v (qits-4373): placesFree, less
// one place for each request that waits ahead of v (waitAhead).
func (s *Service) placesFor(ctx context.Context, v store.ReleaseVolume, ahead []store.ReleaseVolume) ([]system.Room, map[string]int, error) {
	rooms, free, err := s.roomsAndPlaces(ctx, v.RequestID, text(v.TargetID))
	if err != nil {
		return nil, nil, err
	}
	for _, w := range ahead {
		if on := s.placeOf(ctx, w, rooms, free); on != "" {
			free[on]--
		}
	}
	return rooms, free, nil
}

// placeOf is the node whose free place the waiting request w takes: its own,
// else the one it would move to; "" when it can use none. While what it
// requires cannot be read, only its own node is sure to do.
func (s *Service) placeOf(ctx context.Context, w store.ReleaseVolume, rooms []system.Room, free map[string]int) string {
	own := text(w.TargetID)
	requires, err := s.requiresOf(ctx, w.RequestID)
	if free[own] > 0 && (err != nil || slices.ContainsFunc(rooms, func(r system.Room) bool { return r.TargetID == own && r.Reports(requires) })) {
		return own
	}
	if err != nil {
		return ""
	}
	best, _ := mostRoomFor(s.largeEnough(ctx, w.WorkKey, rooms, requires), own, 0, requires, func(id string) bool { return free[id] > 0 })
	return best.TargetID
}

// placeLeft says where v, which names no node, may be held (qits-4373), so
// that it takes no place kept for another request, nor one on a node that a
// request ahead waits for without a volume (waits, what each requires;
// qits-4378). to is "" when qits-system's own choice cannot take one; full
// says no other place is left.
func (s *Service) placeLeft(ctx context.Context, v store.ReleaseVolume, requires []string, waits [][]string) (to string, full bool, err error) {
	if waitsBehind(waits, requires) {
		return "", true, nil
	}
	moving, err := s.queries().ListMovingVolumes(ctx)
	if err != nil {
		return "", false, err
	}
	ahead, err := s.waitAhead(ctx, v)
	if err != nil {
		return "", false, err
	}
	if len(moving) == 0 && len(ahead) == 0 && len(waits) == 0 {
		return "", false, nil
	}
	rooms, free, err := s.placesFor(ctx, v, ahead)
	if err != nil {
		// qits-system does not answer; it will not answer the hold either.
		// While one ahead waits, no hold is made on a guess.
		s.logTransient(transientNodesRoom,
			"the nodes' room could not be read before a hold",
			"the nodes' room has not been readable from qits-system; check qits-system health",
			"workKey", v.WorkKey, "error", err)
		return "", len(waits) > 0, nil
	}
	for _, r := range rooms {
		if slices.ContainsFunc(waits, r.Reports) {
			free[r.TargetID] = 0
		}
	}
	// A node ahead waits for may free any moment: then the hold names one.
	if len(waits) == 0 && !slices.ContainsFunc(rooms, func(r system.Room) bool { return r.RequestsFree > 0 && free[r.TargetID] <= 0 }) {
		return "", false, nil
	}
	// The order in which a hold that names no node tries them (nodehome).
	largest := s.largestStep(ctx, v.WorkKey, rooms)
	for _, r := range system.ForNew(rooms, requires, largest) {
		if free[r.TargetID] > 0 {
			return r.TargetID, false, nil
		}
	}
	// With no node that reports what it requires, qits-system says so.
	return "", slices.ContainsFunc(rooms, func(r system.Room) bool { return r.Reports(requires) }), nil
}

// waitAhead is the held volumes of the requests that wait for a place
// (ListPlaceWaiters) and come before v in the queue: a higher priority, or
// the same and opened earlier, as volumes orders them. One that passed up a
// free place for placeHold is left out.
func (s *Service) waitAhead(ctx context.Context, v store.ReleaseVolume) ([]store.ReleaseVolume, error) {
	waiters, err := s.queries().ListPlaceWaiters(ctx, nodeFull)
	if err != nil || len(waiters) == 0 {
		return nil, err
	}
	mine, err := s.rank(ctx, v.RequestID)
	if err != nil {
		return nil, err
	}
	type waiter struct {
		v    store.ReleaseVolume
		rank int
	}
	var ahead []waiter
	for _, w := range waiters {
		if w.RequestID == v.RequestID || s.passedUp(w) {
			continue
		}
		its, err := s.rank(ctx, w.RequestID)
		if err != nil {
			return nil, err
		}
		if its > mine || its == mine && w.CreatedAt.Before(v.CreatedAt) {
			ahead = append(ahead, waiter{w, its})
		}
	}
	// The query's order, when they opened, is kept within a priority.
	slices.SortStableFunc(ahead, func(a, b waiter) int { return b.rank - a.rank })
	out := make([]store.ReleaseVolume, len(ahead))
	for i, w := range ahead {
		out[i] = w.v
	}
	return out, nil
}

// placeOffer is since when a waiting request could take a free place, and
// whether it was logged that it did not.
type placeOffer struct {
	since time.Time
	late  bool
}

// passedUp says whether the waiting request w could take a free place for
// placeHold and did not. The first time it is logged.
func (s *Service) passedUp(w store.ReleaseVolume) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.offers[w.RequestID]
	if !ok || s.now().Sub(o.since) < placeHold {
		return false
	}
	if !o.late {
		o.late = true
		s.offers[w.RequestID] = o
		s.log().Warn("a request does not take the place kept for it; others may take it now", "workKey", w.WorkKey, "since", o.since)
	}
	return true
}

// placeOffers records, after a pass's steps asked for their containers,
// which waiting requests have a free place they could take, whoever else
// waits: one that keeps passing it up (its step waits for something else,
// or qits-system refuses it all the same) loses its turn after placeHold.
// It lives in this process only: a new one gives it placeHold again.
func (s *Service) placeOffers(ctx context.Context, rooms func() ([]system.Room, error)) error {
	waiters, err := s.queries().ListPlaceWaiters(ctx, nodeFull)
	if err != nil {
		return err
	}
	offers := map[string]placeOffer{}
	if len(waiters) > 0 {
		r, err := rooms()
		if err != nil {
			// qits-system does not answer: nothing is known to be free.
			return nil
		}
		free, err := s.placesFree(ctx, r, "")
		if err != nil {
			return err
		}
		for _, w := range waiters {
			if s.placeOf(ctx, w, r, free) == "" {
				continue
			}
			s.mu.Lock()
			o, ok := s.offers[w.RequestID]
			s.mu.Unlock()
			if !ok {
				o.since = s.now()
			}
			offers[w.RequestID] = o
		}
	}
	s.mu.Lock()
	s.offers = offers
	s.mu.Unlock()
	return nil
}

// mostRoomFor is the target other than from with the most room, at least
// needMB, among the targets that report every capability of requires
// (release.yml's requires:, qits-4173) and fits takes; false when none has
// that much. With needMB 0 a node that grants no memory just now does too,
// after every one that does: a request waits there for memory, as
// qits-system would place it (qits-4373). What its container begins with on
// a node (Room.BeginsMB) counts as needed there.
func mostRoomFor(rooms []system.Room, from string, needMB int, requires []string, fits func(targetID string) bool) (system.Room, bool) {
	var best system.Room
	found := false
	for _, r := range rooms {
		if r.TargetID == from || needMB > 0 && r.FreeMB < max(needMB, r.BeginsMB) || !r.Reports(requires) || !fits(r.TargetID) {
			continue
		}
		begins := func(r system.Room) bool { return r.FreeMB >= max(1, r.BeginsMB) }
		better := r.FreeMB > best.FreeMB || r.FreeMB == best.FreeMB && r.Name < best.Name
		if begins(r) != begins(best) {
			better = begins(r)
		}
		if !found || better {
			best, found = r, true
		}
	}
	return best, found
}

// largeEnough leaves out the nodes that are too small for the largest step of the repository of
// workKey, as its latest requests asked (qits-5342). Only the nodes of nodes-control say it.
func (s *Service) largeEnough(ctx context.Context, workKey string, rooms []system.Room, requires []string) []system.Room {
	return system.LargeEnough(rooms, requires, s.largestStep(ctx, workKey, rooms))
}

// largestStep is the most memory, in MB, that a step of the request is expected to need; 0
// when it is not known, or when no node says how much one step can have there.
func (s *Service) largestStep(ctx context.Context, workKey string, rooms []system.Room) int {
	if !slices.ContainsFunc(rooms, func(r system.Room) bool { return r.FitsMB > 0 }) {
		return 0
	}
	mb, err := s.queries().LargestStepMemory(ctx, workKey)
	if err != nil {
		s.log().Warn("the largest step of a request's repository could not be read; its node is chosen without it", "workKey", workKey, "error", err)
		return 0
	}
	return int(mb)
}

// roomOn is target in rooms, with no room when rooms do not name it.
func roomOn(rooms []system.Room, target string) system.Room {
	for _, r := range rooms {
		if r.TargetID == target {
			return r
		}
	}
	return system.Room{}
}

// takeRoom counts mb off target's room: what a move to it takes.
func takeRoom(rooms []system.Room, target string, mb int) {
	for i := range rooms {
		if rooms[i].TargetID == target {
			rooms[i].FreeMB -= mb
		}
	}
}

// moveCost is what a move by itself would cost a request (qits-3997).
type moveCost struct {
	// kept names a step of the repository's (its own or its archetype's)
	// that passed at its commit in a worktree that is not done: its output
	// is on the volume the move purges, so the move would run it again.
	// "" when there is none.
	kept string
	// lost is how long all of those steps took (qits-5200).
	lost time.Duration
	// redo is what the preparation the move runs again took: the checkout
	// and the platform's checks and fetches, and the checkout and the
	// dependencies of the done worktree that took longest on this volume.
	redo time.Duration
	// needMB is the most release memory one of those commands, or a
	// checkout command still to run, holds while it runs: what the new
	// node must have room for first.
	needMB int
}

// moveCost reads what a move by itself would throw away and run again:
// the steps of the current move of every worktree that is not done, the
// worktrees moveAnew checks out again. A done worktree keeps its verdict;
// what it fetched on the volume (the git store, the packages) goes, and the
// worktree that waits fetches it again (qits-4373). A step skipped did no work here; one that failed or
// was superseded left nothing that counts.
//
// The platform's steps (the checkout, the platform's checks and fetches)
// are the move's own cost: they are cheap and run on any node. A step of
// the repository's is its build: once one passed, the request stays, unless
// its node is held (nodeHeld) for longer than the build took.
func (s *Service) moveCost(ctx context.Context, requestID string) (moveCost, error) {
	q := s.queries()
	worktrees, err := q.ListWorktrees(ctx, requestID)
	if err != nil {
		return moveCost{}, err
	}
	heldAt, err := s.heldSince(ctx, requestID)
	if err != nil {
		return moveCost{}, err
	}
	var out moveCost
	var prepared time.Duration
	for _, w := range worktrees {
		if w.State == Left || w.State == Lent || w.WantedSha == nil {
			continue
		}
		runs, err := q.ListStepsOfMove(ctx, store.ListStepsOfMoveParams{WorktreeID: w.ID, Generation: w.Generation})
		if err != nil {
			return moveCost{}, err
		}
		if w.State == Ready || w.State == Failed {
			var took time.Duration
			for _, run := range runs {
				if prepares := run.Phase == string(dsl.Checkout) || run.Phase == string(dsl.Dependencies); !prepares || run.State != apigen.ReleaseStepStateSucceeded.String() ||
					run.StartedAt == nil || run.FinishedAt == nil || heldAt != nil && run.StartedAt.Before(*heldAt) {
					continue
				}
				took += max(0, run.FinishedAt.Sub(*run.StartedAt))
			}
			prepared = max(prepared, took)
			continue
		}
		for _, run := range runs {
			// A step a release kept from its fold (qits-4251) passed there:
			// what it left is on this volume, and a move runs it again.
			passed := run.State == apigen.ReleaseStepStateSucceeded.String() || keptRun(run)
			if passed && run.Owner != string(dsl.OwnerPlatform) {
				out.kept = cmp.Or(out.kept, fmt.Sprintf("%s/%s in %s", run.Phase, run.Step, w.Name))
			}
			if run.MemoryMb != nil && (passed || run.Phase == string(dsl.Checkout)) {
				out.needMB = max(out.needMB, commandMB(int(*run.MemoryMb)))
			}
			if passed && run.StartedAt != nil && run.FinishedAt != nil && run.FinishedAt.After(*run.StartedAt) {
				if took := run.FinishedAt.Sub(*run.StartedAt); run.Owner == string(dsl.OwnerPlatform) {
					out.redo += took
				} else {
					out.lost += took
				}
			}
		}
	}
	out.redo += prepared
	return out, nil
}

// volumesMove moves every request that should move now (qits-3964): one
// asked on command once none of its steps runs, and one that waited
// MoveWait for memory or a builder on its node while another node has
// room for its next step, as qits-system's allocator counts it now, when
// the move throws no passed work away (qits-3997, moveCost), or one whose
// node is held for longer than the move costs (qits-5200). The room a
// move takes is counted off within the pass, so a burst of waiting
// requests spreads over the nodes with room.
func (s *Service) volumesMove(ctx context.Context) error {
	q := s.queries()
	held, err := q.ListHeldVolumes(ctx)
	if err != nil {
		return err
	}
	live, err := q.ListLiveSteps(ctx)
	if err != nil {
		return err
	}
	byRequest := map[string][]store.ReleaseStepRun{}
	for _, run := range live {
		byRequest[run.RequestID] = append(byRequest[run.RequestID], run)
	}
	rooms := map[bool][]system.Room{}
	partial := false
	room := func(imageBuild bool) ([]system.Room, error) {
		if r, ok := rooms[imageBuild]; ok {
			return r, nil
		}
		r, err := s.System.Room(ctx, imageBuild)
		if err != nil && !system.IsPartial(err) {
			return nil, err
		}
		if partial = partial || err != nil; !partial {
			s.transient.ok(transientNodesRoom)
		}
		rooms[imageBuild] = r
		return r, nil
	}
	var failed items
	if err := s.overBound(ctx, held, byRequest); err != nil {
		if err := failed.add(ctx, "the moves off nodes over their bound", err); err != nil {
			return err
		}
	}
	if err := s.placeOffers(ctx, func() ([]system.Room, error) { return room(false) }); err != nil {
		return err
	}
	// free is how many more requests each node takes, read with the first
	// room read and counted off as requests move there in this pass.
	var free map[string]int
	seen := map[string]bool{}
	for _, v := range held {
		seen[v.RequestID] = true
		if v.TargetID == nil || s.wasMoved(v.RequestID) {
			continue
		}
		steps := byRequest[v.RequestID]
		if v.MoveAskedAt != nil {
			if runningStep(steps) != nil {
				// Asked with force: it moves once its step ended.
				continue
			}
			why := "moved on command"
			if refused, err := s.refusedFull(ctx, v); err == nil && refused {
				why = nodeFull
			}
			if err := s.moveTo(ctx, v, text(v.MoveTo), v.MoveForce, why); err != nil {
				if err := failed.add(ctx, "the move of request "+v.RequestID, err); err != nil {
					return err
				}
			}
			continue
		}
		wait, ok := waitsForRoom(steps)
		if !ok {
			s.waited(v.RequestID, 0)
			continue
		}
		since := s.waited(v.RequestID, wait.run.ID)
		waited := s.now().Sub(since)
		if !wait.node && waited < MoveWait || v.MovedAt != nil && s.now().Sub(*v.MovedAt) < MoveEvery {
			continue
		}
		cost, err := s.moveCost(ctx, v.RequestID)
		if err != nil {
			if err := failed.add(ctx, "the move of request "+v.RequestID, err); err != nil {
				return err
			}
			continue
		}
		never := false
		if cost.kept != "" && !wait.node && wait.run.WaitRoomMb != nil {
			// A step that never fits there never runs, whatever is kept (qits-5342).
			if r, err := room(wait.imageBuild); err == nil {
				size := roomOn(r, *v.TargetID).SizeMB
				never = size > 0 && wait.needMB > size
			}
			// What others use there comes back. What only waits for others weighs the same as on a node that is held: the work that
			// runs again against the wait so far.
			never = never || waited >= MoveWait+cost.redo+cost.lost
		}
		if cost.kept != "" && !wait.node && !never {
			if s.keeps(v.RequestID) {
				s.log().Info("a request that waits for room stays on its node: a move would throw away work that passed",
					"workKey", v.WorkKey, "target", text(v.TargetID), "waits", wait.run.Phase+"/"+wait.run.Step, "passed", cost.kept)
			}
			continue
		}
		if !wait.node && waited < MoveWait+cost.redo {
			// The move runs the platform's steps again: a wait shorter
			// than they took plus MoveWait is not worth it.
			continue
		}
		r, err := room(wait.imageBuild)
		if err != nil {
			// qits-system does not answer: no move is made on a guess.
			s.logTransient(transientNodesRoom,
				"the nodes' room could not be read; no request moves now",
				"the nodes' room has not been readable from qits-system; check qits-system health",
				"error", err)
			break
		}
		if partial && !roomRead(r, *v.TargetID) {
			// qits-system does not answer for its node: no move is made on a guess.
			continue
		}
		own := roomOn(r, *v.TargetID)
		if wait.node {
			away := waited
			if own.MaintenanceUntil != nil {
				away = own.MaintenanceUntil.Sub(s.now())
			}
			if !own.Held || away < MoveWait+cost.redo+cost.lost {
				continue
			}
		} else if own.FreeMB >= wait.needMB {
			// Its own node has room: it goes there in its turn.
			continue
		}
		// The new node runs the checkout and the platform's steps first,
		// from release memory; then the step that waits here.
		need, checkout := wait.needMB, r
		if !wait.imageBuild {
			need = max(need, cost.needMB)
		} else if cost.needMB > 0 {
			if checkout, err = room(false); err != nil {
				s.logTransient(transientNodesRoom,
					"the nodes' room could not be read; no request moves now",
					"the nodes' room has not been readable from qits-system; check qits-system health",
					"error", err)
				break
			}
		}
		if free == nil {
			// qits-4022: the places each node has for one more request.
			if free, err = s.placesFree(ctx, r, ""); err != nil {
				return err
			}
		}
		requires, err := s.requiresOf(ctx, v.RequestID)
		if err != nil {
			// Its plan is not read: no move is made on a guess.
			continue
		}
		best, ok := mostRoomFor(s.largeEnough(ctx, v.WorkKey, r, requires), *v.TargetID, need, requires, func(id string) bool {
			if !wait.node && slices.Contains(v.LeftForRoom, id) && (own.MostMB == 0 || wait.needMB <= own.MostMB) {
				// Not back to where it waited for the same, as long as its own node may give
				// it the memory yet.
				return false
			}
			return free[id] > 0 && (!wait.imageBuild || roomOn(checkout, id).FreeMB >= cost.needMB)
		})
		if !ok {
			continue
		}
		why := fmt.Sprintf("%s/%s waited %s for %d MB on its node; %s has %d MB free and takes %d more requests, and no step of the repository's had passed",
			wait.run.Phase, wait.run.Step, waited.Round(time.Second), wait.needMB, cmpName(best), best.FreeMB, free[best.TargetID])
		if cost.kept != "" {
			why = fmt.Sprintf("%s/%s waited %s for %d MB on its node; %s has %d MB free and takes %d more requests, and what it finished (%s) took %s",
				wait.run.Phase, wait.run.Step, waited.Round(time.Second), wait.needMB, cmpName(best), best.FreeMB, free[best.TargetID], cost.kept, cost.lost.Round(time.Second))
		}
		if wait.node {
			why = fmt.Sprintf("%s/%s cannot start on its node: %s; %s has %d MB free and takes %d more requests, and the move costs about %s",
				wait.run.Phase, wait.run.Step, own.Detail, cmpName(best), best.FreeMB, free[best.TargetID], (MoveWait + cost.redo + cost.lost).Round(time.Second))
		}
		if !wait.node && wait.run.WaitRoomMb != nil {
			if err := q.LeaveVolumeForRoom(ctx, store.LeaveVolumeForRoomParams{RequestID: v.RequestID, NodeID: *v.TargetID}); err != nil {
				return err
			}
		}
		if err := s.moveTo(ctx, v, best.TargetID, false, why); err != nil {
			if err := failed.add(ctx, "the move of request "+v.RequestID, err); err != nil {
				return err
			}
			continue
		}
		free[best.TargetID]--
		takeRoom(r, best.TargetID, max(need, best.BeginsMB))
		if wait.imageBuild {
			takeRoom(checkout, best.TargetID, cost.needMB)
		}
	}
	s.mu.Lock()
	for id := range s.waiting {
		if !seen[id] {
			delete(s.waiting, id)
		}
	}
	s.mu.Unlock()
	return failed.err()
}

func cmpName(r system.Room) string {
	if r.Name != "" {
		return r.Name
	}
	return r.TargetID
}

// roomWaitSince is the step a request waits with for room, and since when.
type roomWaitSince struct {
	step  int64
	since time.Time
	// kept: it was logged that the request stays on its node.
	kept bool
}

// waited records which step of the request waits for room now (0: none),
// and answers since when that step has (the zero time when none does). A
// wait is timed per step (qits-3997): a step that waits after another one
// waited and ran starts its own wait.
func (s *Service) waited(requestID string, step int64) time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	if step == 0 {
		delete(s.waiting, requestID)
		return time.Time{}
	}
	if s.waiting == nil {
		s.waiting = map[string]roomWaitSince{}
	}
	w, ok := s.waiting[requestID]
	if !ok || w.step != step {
		w = roomWaitSince{step: step, since: s.now()}
		s.waiting[requestID] = w
	}
	return w.since
}

// keeps marks that the request stays on its node while its step waits,
// and says whether this is the first time it is marked for that wait.
func (s *Service) keeps(requestID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	w, ok := s.waiting[requestID]
	if !ok || w.kept {
		return false
	}
	w.kept = true
	s.waiting[requestID] = w
	return true
}

// moveTo moves v's request to target ("" lets qits-system place it): its
// next hold names the target, by force when force (qits-4022), and the
// volume is held anew (moveAnew).
func (s *Service) moveTo(ctx context.Context, v store.ReleaseVolume, target string, force bool, why string) error {
	var to *string
	if target != "" {
		to = &target
	}
	force = force && to != nil
	if err := s.queries().SetVolumeMoved(ctx, store.SetVolumeMovedParams{RequestID: v.RequestID, MovedAt: ptr(s.now()), MoveTo: to, MoveForce: force}); err != nil {
		return err
	}
	if to == nil {
		// Yielding back to the unprovisioned queue with no node free: pause
		// the request's execution timer immediately (qits-4151).
		if err := s.volumeQueueWait(ctx, v.RequestID, true); err != nil {
			return err
		}
	}
	v.MoveTo, v.MoveForce = to, force
	s.waited(v.RequestID, 0)
	s.refusedSince(v.RequestID, false)
	s.log().Info("a request moves to a node with room", "workKey", v.WorkKey, "from", text(v.TargetID), "to", target, "why", why)
	return s.moveAnew(ctx, v, moveNote+why)
}

// provisionGrace is how long qits-system counts a volume on its node
// before a lease mounts it (its release.provision-grace).
const provisionGrace = 10 * time.Minute

// overBound moves requests off each node that holds more requests than it
// runs at once (qits-4049). That bound falls when the requests' estimate
// rises, after the requests were placed. A request over the bound that runs
// no step moves to a node with a free place or, with none, gives its volume
// back and waits unprovisioned at its place in the queue. A step that runs
// is never stopped: while every request on the node runs one, none moves.
// The requests that leave first are the ones the queue ranks last.
func (s *Service) overBound(ctx context.Context, held []store.ReleaseVolume, byRequest map[string][]store.ReleaseStepRun) error {
	if s.System == nil {
		return nil
	}
	rooms, err := s.System.Room(ctx, false)
	if err != nil {
		// qits-system does not answer: no move is made on a guess.
		s.logTransient(transientNodesRoom,
			"the nodes' room could not be read; no request moves off a node over its bound now",
			"the nodes' room has not been readable from qits-system; check qits-system health",
			"error", err)
		return nil
	}
	s.transient.ok(transientNodesRoom)
	over := map[string]int{}
	for _, r := range rooms {
		if r.RequestsAtOnce > 0 && r.Provisioned > r.RequestsAtOnce {
			over[r.TargetID] = r.Provisioned - r.RequestsAtOnce
		}
	}
	if len(over) == 0 {
		return nil
	}
	q := s.queries()
	containers, err := q.ListLiveContainers(ctx)
	if err != nil {
		return err
	}
	live := map[string]bool{}
	for _, c := range containers {
		live[c.RequestID] = true
	}
	isHeld := map[string]bool{}
	for _, v := range held {
		isHeld[v.RequestID] = true
		if v.TargetID != nil && v.MoveAskedAt != nil {
			// Asked to move: it leaves once its step ended.
			over[*v.TargetID]--
		}
	}
	for id := range live {
		if isHeld[id] {
			continue
		}
		// Held anew: its old volume counts on its node until it is purged.
		v, err := q.GetVolume(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		if v.TargetID != nil && v.VolumeName != nil {
			over[*v.TargetID]--
		}
	}
	type candidate struct {
		v    store.ReleaseVolume
		rank int
	}
	var leave []candidate
	for _, v := range held {
		if v.TargetID == nil || over[*v.TargetID] <= 0 || v.MoveAskedAt != nil || s.wasMoved(v.RequestID) {
			continue
		}
		if runningStep(byRequest[v.RequestID]) != nil {
			continue
		}
		counts, err := s.countsOnNode(ctx, v, live[v.RequestID])
		if err != nil {
			return err
		}
		if !counts {
			// It waits at a gate: qits-system counts it nowhere, and it is
			// refused its node when it resumes while the node is full.
			continue
		}
		rank, err := s.rank(ctx, v.RequestID)
		if err != nil {
			return err
		}
		leave = append(leave, candidate{v: v, rank: rank})
	}
	// Last in the queue first: lowest priority, then the newest.
	slices.SortStableFunc(leave, func(a, b candidate) int {
		if a.rank != b.rank {
			return a.rank - b.rank
		}
		return cmp.Compare(b.v.CreatedAt.UnixNano(), a.v.CreatedAt.UnixNano())
	})
	free, err := s.placesFree(ctx, rooms, "")
	if err != nil {
		return err
	}
	var failed items
	for _, c := range leave {
		from := *c.v.TargetID
		if over[from] <= 0 {
			continue
		}
		to := ""
		// qits-4173: a plan not read names no node; qits-system places
		// it by what it requires when it is held again.
		if requires, err := s.requiresOf(ctx, c.v.RequestID); err == nil {
			if best, ok := mostRoomFor(s.largeEnough(ctx, c.v.WorkKey, rooms, requires), from, 0, requires, func(id string) bool { return free[id] > 0 }); ok {
				to = best.TargetID
			}
		}
		why := fmt.Sprintf("its node holds %d requests more than it runs at once now, and no step of this one runs", over[from])
		if to == "" {
			why += "; no node has a free place, so it waits in the queue"
		}
		if err := s.moveTo(ctx, c.v, to, false, why); err != nil {
			if err := failed.add(ctx, "the move of request "+c.v.RequestID, err); err != nil {
				return err
			}
			continue
		}
		over[from]--
		if to != "" {
			free[to]--
		}
	}
	return failed.err()
}

// countsOnNode says whether qits-system counts v's request on its node
// now: a live container mounts its volume, or it was held less than
// provisionGrace ago and no container of it started since.
func (s *Service) countsOnNode(ctx context.Context, v store.ReleaseVolume, live bool) (bool, error) {
	if live {
		return true, nil
	}
	if v.HeldAt == nil || s.now().Sub(*v.HeldAt) >= provisionGrace {
		return false, nil
	}
	containers, err := s.queries().ListContainersOfRequest(ctx, v.RequestID)
	if err != nil {
		return false, err
	}
	for _, c := range containers {
		if !c.CreatedAt.Before(*v.HeldAt) {
			return false, nil
		}
	}
	return true, nil
}
