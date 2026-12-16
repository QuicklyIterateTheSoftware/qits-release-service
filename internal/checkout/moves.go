package checkout

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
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
//     wait, plus what the platform's steps the move runs again took;
//   - the node has room, by qits-system's own count (GET /targets/capacity,
//     which counts keeps and waiting growths since qits-3977), for the
//     waiting step and for the largest command the move runs again first;
//   - it moved no sooner than MoveEvery before, so it never goes back and
//     forth.

// MoveWait is how long a request's step waits for memory or a builder on
// its node, with no step running, before the request moves by itself; the
// time its checkout took is added (moveCost.redo).
const MoveWait = time.Minute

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
	ErrNoRoom = errors.New("no other node has room for the request")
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
// is the node with the most room) on command. A step that runs refuses
// it (ErrStepRuns) unless force, which makes the move once the step ended.
// The move itself is made by the next pass (volumesMove).
func (s *Service) Relocate(ctx context.Context, requestID, target string, force bool, names Targets) (Relocation, error) {
	q := s.queries()
	v, err := q.GetVolume(ctx, requestID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Relocation{}, fmt.Errorf("%w: it holds no volume yet", ErrNotMovable)
	}
	if err != nil {
		return Relocation{}, err
	}
	if v.State != VolumeHeld || v.TargetID == nil {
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
	} else {
		if s.System == nil {
			return Relocation{}, ErrNoRoom
		}
		rooms, err := s.System.Room(ctx, false)
		if err != nil {
			return Relocation{}, err
		}
		best, ok := mostRoom(rooms, *v.TargetID, 1)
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
	if err := q.AskVolumeMove(ctx, store.AskVolumeMoveParams{RequestID: requestID, MoveAskedAt: ptr(s.now()), MoveTo: &to}); err != nil {
		return Relocation{}, err
	}
	s.log().Info("a request is moved on command", "request", requestID, "from", out.From, "to", out.To, "waits", out.Waits)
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
		case run.State == StepRunning, run.State == StepEnding, run.StartedAt != nil,
			run.State == StepLeased && run.GrantedAt != nil:
			return &live[i]
		}
	}
	return nil
}

// roomWait is a request's step that waits for memory or a builder on its
// node: what it needs there, and on which kind of room.
type roomWait struct {
	run        store.ReleaseStepRun
	needMB     int
	imageBuild bool
}

// waitsForRoom is the step of live that waits for release memory or a
// builder on the request's node, when no step runs; false otherwise.
func waitsForRoom(live []store.ReleaseStepRun) (roomWait, bool) {
	if len(live) == 0 || runningStep(live) != nil {
		return roomWait{}, false
	}
	for _, run := range live {
		if run.State != StepLeased || run.Detail == nil || !strings.HasPrefix(*run.Detail, "Waiting: ") {
			continue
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
		need := dsl.FixedLimitMB
		if run.MemoryMb != nil && *run.MemoryMb > 0 {
			need = int(*run.MemoryMb)
		}
		return roomWait{run: run, needMB: need, imageBuild: builder}, true
	}
	return roomWait{}, false
}

// mostRoom is the target other than from with the most room, at least
// needMB; false when none has that much.
func mostRoom(rooms []system.Room, from string, needMB int) (system.Room, bool) {
	return mostRoomFor(rooms, from, needMB, func(string) bool { return true })
}

// mostRoomFor is mostRoom over the targets fits takes.
func mostRoomFor(rooms []system.Room, from string, needMB int, fits func(targetID string) bool) (system.Room, bool) {
	var best system.Room
	found := false
	for _, r := range rooms {
		if r.TargetID == from || r.FreeMB < needMB || !fits(r.TargetID) {
			continue
		}
		if !found || r.FreeMB > best.FreeMB || r.FreeMB == best.FreeMB && r.Name < best.Name {
			best, found = r, true
		}
	}
	return best, found
}

// roomOf is the room target has; 0 when rooms do not name it.
func roomOf(rooms []system.Room, target string) int {
	for _, r := range rooms {
		if r.TargetID == target {
			return r.FreeMB
		}
	}
	return 0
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
	// redo is what the platform's steps the move runs again took: the
	// checkout and the platform's checks and fetches.
	redo time.Duration
	// needMB is the most release memory one of those commands, or a
	// checkout command still to run, holds while it runs: what the new
	// node must have room for first.
	needMB int
}

// moveCost reads what a move by itself would throw away and run again:
// the steps of the current move of every worktree that is not done, the
// worktrees moveAnew checks out again. A done worktree keeps its verdict
// and loses nothing. A step skipped did no work here; one that failed or
// was superseded left nothing that counts.
//
// The platform's steps (the checkout, the platform's checks and fetches)
// are the move's own cost: they are cheap and run on any node. A step of
// the repository's is its build: once one passed, the request stays.
func (s *Service) moveCost(ctx context.Context, requestID string) (moveCost, error) {
	q := s.queries()
	worktrees, err := q.ListWorktrees(ctx, requestID)
	if err != nil {
		return moveCost{}, err
	}
	var out moveCost
	for _, w := range worktrees {
		if w.State == Left || w.State == Ready || w.State == Failed || w.WantedSha == nil {
			continue
		}
		runs, err := q.ListStepsOfMove(ctx, store.ListStepsOfMoveParams{WorktreeID: w.ID, Generation: w.Generation})
		if err != nil {
			return moveCost{}, err
		}
		for _, run := range runs {
			passed := run.State == StepSucceeded
			if passed && run.Owner != string(dsl.OwnerPlatform) {
				out.kept = fmt.Sprintf("%s/%s in %s", run.Phase, run.Step, w.Name)
				return out, nil
			}
			if run.MemoryMb != nil && (passed || run.Phase == string(dsl.Checkout)) {
				out.needMB = max(out.needMB, commandMB(int(*run.MemoryMb)))
			}
			if passed && run.StartedAt != nil && run.FinishedAt != nil && run.FinishedAt.After(*run.StartedAt) {
				out.redo += run.FinishedAt.Sub(*run.StartedAt)
			}
		}
	}
	return out, nil
}

// volumesMove moves every request that should move now (qits-3964): one
// asked on command once none of its steps runs, and one that waited
// MoveWait for memory or a builder on its node while another node has
// room for its next step, as qits-system's allocator counts it now, when
// the move throws no passed work away (qits-3997, moveCost). The room a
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
	room := func(imageBuild bool) ([]system.Room, error) {
		if r, ok := rooms[imageBuild]; ok {
			return r, nil
		}
		r, err := s.System.Room(ctx, imageBuild)
		if err != nil {
			return nil, err
		}
		rooms[imageBuild] = r
		return r, nil
	}
	seen := map[string]bool{}
	var failed items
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
			if err := s.moveTo(ctx, v, text(v.MoveTo), "moved on command"); err != nil {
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
		if waited < MoveWait || v.MovedAt != nil && s.now().Sub(*v.MovedAt) < MoveEvery {
			continue
		}
		cost, err := s.moveCost(ctx, v.RequestID)
		if err != nil {
			if err := failed.add(ctx, "the move of request "+v.RequestID, err); err != nil {
				return err
			}
			continue
		}
		if cost.kept != "" {
			if s.keeps(v.RequestID) {
				s.log().Info("a request that waits for room stays on its node: a move would throw away work that passed",
					"workKey", v.WorkKey, "target", text(v.TargetID), "waits", wait.run.Phase+"/"+wait.run.Step, "passed", cost.kept)
			}
			continue
		}
		if waited < MoveWait+cost.redo {
			// The move runs the platform's steps again: a wait shorter
			// than they took plus MoveWait is not worth it.
			continue
		}
		r, err := room(wait.imageBuild)
		if err != nil {
			// qits-system does not answer: no move is made on a guess.
			s.log().Warn("the nodes' room could not be read; no request moves now", "error", err)
			break
		}
		if roomOf(r, *v.TargetID) >= wait.needMB {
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
				s.log().Warn("the nodes' room could not be read; no request moves now", "error", err)
				break
			}
		}
		best, ok := mostRoomFor(r, *v.TargetID, need, func(id string) bool {
			return !wait.imageBuild || roomOf(checkout, id) >= cost.needMB
		})
		if !ok {
			continue
		}
		why := fmt.Sprintf("%s/%s waited %s for %d MB on its node; %s has %d MB free, and no step of the repository's had passed",
			wait.run.Phase, wait.run.Step, waited.Round(time.Second), wait.needMB, cmpName(best), best.FreeMB)
		if err := s.moveTo(ctx, v, best.TargetID, why); err != nil {
			if err := failed.add(ctx, "the move of request "+v.RequestID, err); err != nil {
				return err
			}
			continue
		}
		takeRoom(r, best.TargetID, need)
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
// next hold names the target, and the volume is held anew (moveAnew).
func (s *Service) moveTo(ctx context.Context, v store.ReleaseVolume, target, why string) error {
	var to *string
	if target != "" {
		to = &target
	}
	if err := s.queries().SetVolumeMoved(ctx, store.SetVolumeMovedParams{RequestID: v.RequestID, MovedAt: ptr(s.now()), MoveTo: to}); err != nil {
		return err
	}
	v.MoveTo = to
	s.waited(v.RequestID, 0)
	s.log().Info("a request moves to a node with room", "workKey", v.WorkKey, "from", text(v.TargetID), "to", target, "why", why)
	return s.moveAnew(ctx, v, moveNote+why)
}
