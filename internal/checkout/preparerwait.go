package checkout

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/target"
)

// The replacement of the standing preparers with a newer image (qits-5444).
//
// While it waits, no preparer command of any request starts, so what it waits
// for must be true: a command that runs in a preparer, as its target says,
// for a step or an image push the store holds. What this process remembers
// (prepping) says neither: on 2026-12-26 from 21:10Z the push of a request
// that had moved to another node stayed there for ever, all preparers were idle
// and every release of the platform stood still. A process that just started,
// or another replica, remembers nothing of the commands that do run.

const (
	// updateWarnAfter is how long the replacement waits before the log names,
	// once, the command it waits for.
	updateWarnAfter = 5 * time.Minute
	// resultPatience is how long a command that ended still counts, so that
	// its log is read before its preparer goes. It is read in the next pass.
	resultPatience = 2 * time.Minute
	// overtimeGrace is how long past its time limit a command counts. A step is
	// ended at its limit; a push that hangs is ended by nobody.
	overtimeGrace = 5 * time.Minute
	// unreadPatience is how long a command counts whose state its target does
	// not answer.
	unreadPatience = 5 * time.Minute
	// exchangeEvery is how often an exchange that is not done is looked at.
	exchangeEvery = time.Minute
)

// updateWait is the preparers' update that waits: since when, whether that was
// logged, the command it waits for in words, since when each command's state
// could not be read, and the ones logged as past their limit.
type updateWait struct {
	since  time.Time
	warned bool
	on     string
	unread map[string]time.Time
	late   map[string]bool
}

// preparerCommand is a step's command or an image push that may run in a
// preparer. targetID is "" when it may be any target's.
type preparerCommand struct {
	ref, name, requestID, targetID string
	limit                          time.Duration
}

// updateDetail is the detail of a step that waits for the preparers' update.
func (p *pipeline) updateDetail() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.wait.on == "" {
		return "the preparer is updating to a newer image; this step waits"
	}
	return "the preparer is updating to a newer image once " + p.wait.on + " ended; this step waits"
}

// syncPreparer pins and periodically refreshes the standing release preparers'
// image digest so targets roll onto newly released tools images automatically.
// The first call never replaces a preparer; the second does, when no command
// runs in one.
func (p *pipeline) syncPreparer(ctx context.Context) error {
	syncer, ok := p.t.(preparerSyncer)
	if !ok {
		return nil
	}
	failed := func(err error) error {
		if errors.Is(err, target.ErrUpdateWaits) {
			return nil // for half a minute at most; the next pass asks again
		}
		// Every pass tries, twice: it is said once, and once more when it lasts.
		switch said := p.s.transient.has(transientPreparerSync); {
		case p.s.transient.fail(transientPreparerSync, p.s.now(), p.s.transientGrace()):
			p.s.log().Warn("the standing release preparers' image has not been synced for a while; check qits-system and the registry", "error", err)
		case !said:
			p.s.log().Info("the standing release preparers' image could not be synced; each pass tries again", "error", err)
		}
		return nil
	}
	if err := syncer.SyncPreparer(ctx, true); err != nil {
		return failed(err)
	}
	pending := syncer.PreparerPendingUpdate()
	p.mu.Lock()
	due, starts := pending || !p.synced, p.starting > 0
	if !pending {
		p.wait = updateWait{}
	}
	p.mu.Unlock()
	if !due {
		p.s.transient.ok(transientPreparerSync)
	}
	if !due || starts {
		return nil
	}
	c, node, err := p.preparerRuns(ctx)
	if err != nil {
		return failed(err)
	}
	if c != nil {
		if pending {
			p.updateWaits(ctx, *c, node)
		}
		return nil
	}
	if err := syncer.SyncPreparer(ctx, false); err != nil {
		return failed(err)
	}
	p.s.transient.ok(transientPreparerSync)
	p.mu.Lock()
	p.synced = true
	replaced := pending && !syncer.PreparerPendingUpdate()
	if replaced {
		p.wait = updateWait{}
	}
	p.mu.Unlock()
	if replaced {
		p.s.Kick() // the commands that waited for it may start
	}
	return nil
}

// updateWaits records that the preparers' update waits for c on node, and logs
// it once when it has waited updateWarnAfter.
func (p *pipeline) updateWaits(ctx context.Context, c preparerCommand, node string) {
	request := c.requestID
	if r, err := p.s.queries().GetRequest(ctx, c.requestID); err == nil {
		request = r.QualifiedID
	}
	if name := p.s.knownTarget(&node); name != "" {
		node = name
	}
	now := p.s.now()
	p.mu.Lock()
	if p.wait.since.IsZero() {
		p.wait.since = now
	}
	since := p.wait.since
	warn := !p.wait.warned && now.Sub(since) >= updateWarnAfter
	p.wait.warned = p.wait.warned || warn
	p.wait.on = fmt.Sprintf("%s of %s on %s", c.name, request, node)
	p.mu.Unlock()
	if warn {
		p.s.log().Warn("the preparers wait to be replaced with a newer image, and no preparer command of any request starts meanwhile",
			"since", since, "waits for", c.name, "command", c.ref, "request", request, "node", node)
	}
}

// preparerRuns answers a command that runs in a preparer, and its target; nil
// when none does. Every live step's and image push's command counts, whichever
// process started it; what waits for its start is no command of the target's.
func (p *pipeline) preparerRuns(ctx context.Context) (*preparerCommand, string, error) {
	cmds, err := p.preparerCommands(ctx)
	if err != nil || len(cmds) == 0 {
		return nil, "", err
	}
	preps, err := p.t.Preparers(ctx)
	if err != nil {
		return nil, "", err
	}
	for _, c := range cmds {
		for _, on := range preps {
			if (c.targetID == "" || c.targetID == on.TargetID) && p.counts(ctx, on.ID, c) {
				return &c, on.TargetID, nil
			}
		}
	}
	return nil, "", nil
}

// preparerCommands are the commands the store holds that may run in a
// preparer: the live steps placed there, those known to run first, and the
// image pushes. A push runs where it was started, also when its request moved.
func (p *pipeline) preparerCommands(ctx context.Context) ([]preparerCommand, error) {
	q := p.s.queries()
	live, err := q.ListLiveSteps(ctx)
	if err != nil {
		return nil, err
	}
	at, err := placesOf(ctx, q, live...)
	if err != nil {
		return nil, err
	}
	var runs, waits []preparerCommand
	for _, run := range live {
		// The ref is stored before the lease's answer is (qits-4732).
		ref := text(run.LeaseID)
		if ref == "" {
			ref = text(run.OwnerRef)
		}
		if !stepOwnerRef.MatchString(ref) || at.of(run) != apigen.ReleaseStepPlacePreparer.String() {
			continue
		}
		c := preparerCommand{ref: ref, name: run.Phase + "/" + run.Step, requestID: run.RequestID, targetID: text(run.TargetID),
			limit: dsl.MaxTimeoutSeconds * time.Second}
		if run.TimeoutSeconds != nil {
			c.limit = time.Duration(*run.TimeoutSeconds) * time.Second
		}
		if run.StartedAt != nil {
			runs = append(runs, c)
		} else {
			waits = append(waits, c)
		}
	}
	pushes, err := q.ListBuildingImagePushes(ctx)
	if err != nil {
		return nil, err
	}
	for _, b := range pushes {
		runs = append(runs, preparerCommand{ref: text(b.LeaseID), name: "the push of the image " + b.Name, requestID: b.RequestID,
			limit: imagePushTimeout * time.Second})
	}
	return slices.Concat(runs, waits), nil
}

// counts says whether the preparer containerID may not be replaced for c. It
// asks the target itself, never the pass's kept answers. Every way a command
// counts ends: it ends, or it is past its limit, or its state could not be read
// for too long.
func (p *pipeline) counts(ctx context.Context, containerID string, c preparerCommand) bool {
	e, err := p.t.State(ctx, containerID, c.ref)
	key, now := stateKey(containerID, c.ref), p.s.now()
	if err != nil && !errors.Is(err, target.ErrNotFound) {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.wait.unread == nil {
			p.wait.unread = map[string]time.Time{}
		}
		first, ok := p.wait.unread[key]
		if !ok {
			first = now
			p.wait.unread[key] = now
		}
		return now.Sub(first) < unreadPatience
	}
	p.mu.Lock()
	delete(p.wait.unread, key)
	p.mu.Unlock()
	switch {
	case err != nil:
		return false
	case e.State == target.ExecRunning:
		if e.StartedAt != nil && now.Sub(*e.StartedAt) >= c.limit+overtimeGrace {
			p.mu.Lock()
			told := p.wait.late[key]
			if p.wait.late == nil {
				p.wait.late = map[string]bool{}
			}
			p.wait.late[key] = true
			p.mu.Unlock()
			if !told {
				p.s.log().Warn("a preparer command runs past its time limit; the preparers' update waits for it no longer",
					"command", c.ref, "what", c.name, "request", c.requestID, "started", *e.StartedAt)
			}
			return false
		}
		return true
	case e.State == target.ExecExited:
		return e.EndedAt != nil && now.Sub(*e.EndedAt) < resultPatience
	}
	return false
}

// exchangeTarget is a target that knows which preparers run the spec put last
// (daemontarget.Target).
type exchangeTarget interface {
	// PreparerSpecPut names the put of the accepted spec, and its time; ""
	// when there is none. It asks the store only.
	PreparerSpecPut(ctx context.Context) (put string, at time.Time, err error)
	// PreparersOnSpec asks qits-system for the live preparers.
	PreparersOnSpec(ctx context.Context) ([]target.PreparerOnSpec, error)
}

// exchange is what watchExchange saw of one put: the nodes that run its spec,
// and those it named. Only the pass touches it.
type exchange struct {
	started, asked time.Time
	put            string
	seen, warned   map[string]bool
	done           bool
}

// watchExchange logs once each node whose preparer still does not run the spec
// put updateWarnAfter ago (qits-5451): its commands wait, with no time limit,
// and nobody may be waiting to say so. It only looks, once per exchangeEvery
// and until every node was seen on that spec.
func (p *pipeline) watchExchange(ctx context.Context) error {
	t, ok := p.t.(exchangeTarget)
	if !ok {
		return nil
	}
	x, now := &p.exchange, p.s.now()
	if x.started.IsZero() {
		x.started = now
	}
	if !x.asked.IsZero() && now.Sub(x.asked) < exchangeEvery {
		return nil
	}
	x.asked = now
	unread := func(err error) error {
		p.s.log().Warn("whether the preparers run their newest spec could not be read; it is read again", "error", err)
		return nil
	}
	put, at, err := t.PreparerSpecPut(ctx)
	if err != nil {
		return unread(err)
	}
	if put != x.put {
		x.put, x.seen, x.warned, x.done = put, map[string]bool{}, map[string]bool{}, false
	}
	if put == "" || x.done {
		return nil
	}
	preps, err := t.PreparersOnSpec(ctx)
	if err != nil {
		return unread(err)
	}
	since := at
	if x.started.After(at) {
		// The daemons connect to this process only since it runs.
		since = x.started
	}
	x.done = len(preps) > 0
	for _, on := range preps {
		if on.On {
			x.seen[on.TargetID] = true
		}
		if x.seen[on.TargetID] {
			continue
		}
		x.done = false
		if !on.Running || x.warned[on.TargetID] || now.Sub(since) < updateWarnAfter {
			continue
		}
		x.warned[on.TargetID] = true
		node := on.TargetID
		if name := p.s.knownTarget(&node); name != "" {
			node = name
		}
		p.s.log().Warn("a node's preparer is not replaced with the newer image yet, or its step daemon does not connect; its preparer commands may wait for it",
			"node", node, "since", since)
	}
	return nil
}
