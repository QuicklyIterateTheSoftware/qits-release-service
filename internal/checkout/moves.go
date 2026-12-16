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
// of one. By itself it moves only when it waited MoveWait and moved no
// sooner than MoveEvery before, so it never goes back and forth. On
// command (Relocate) it moves at once, or once its running step ended.

// MoveWait is how long a request waits for memory or a builder on its node,
// with no step running, before it moves by itself.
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
	var best system.Room
	found := false
	for _, r := range rooms {
		if r.TargetID == from || r.FreeMB < needMB {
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

// volumesMove moves every request that should move now (qits-3964): one
// asked on command once none of its steps runs, and one that waited
// MoveWait for memory or a builder on its node while another node has
// room for its next step, as qits-system's allocator counts it now. The
// room a move takes is counted off within the pass, so a burst of
// waiting requests spreads over the nodes with room.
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
			s.waited(v.RequestID, false)
			continue
		}
		since := s.waited(v.RequestID, true)
		if s.now().Sub(since) < MoveWait || v.MovedAt != nil && s.now().Sub(*v.MovedAt) < MoveEvery {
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
		best, ok := mostRoom(r, *v.TargetID, wait.needMB)
		if !ok {
			continue
		}
		why := fmt.Sprintf("%s/%s waited %s for %d MB on its node; %s has %d MB free",
			wait.run.Phase, wait.run.Step, s.now().Sub(since).Round(time.Second), wait.needMB, cmpName(best), best.FreeMB)
		if err := s.moveTo(ctx, v, best.TargetID, why); err != nil {
			if err := failed.add(ctx, "the move of request "+v.RequestID, err); err != nil {
				return err
			}
			continue
		}
		for i := range r {
			if r[i].TargetID == best.TargetID {
				r[i].FreeMB -= wait.needMB
			}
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

// waited records whether the request waits for room now, and answers since
// when it has (the zero time when it does not).
func (s *Service) waited(requestID string, waits bool) time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !waits {
		delete(s.waiting, requestID)
		return time.Time{}
	}
	if s.waiting == nil {
		s.waiting = map[string]time.Time{}
	}
	since, ok := s.waiting[requestID]
	if !ok {
		since = s.now()
		s.waiting[requestID] = since
	}
	return since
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
	s.waited(v.RequestID, false)
	s.log().Info("a request moves to a node with room", "workKey", v.WorkKey, "from", text(v.TargetID), "to", target, "why", why)
	return s.moveAnew(ctx, v, moveNote+why)
}
