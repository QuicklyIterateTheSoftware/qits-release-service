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
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-release-service/internal/target"
)

// The limit on the waiting for a step daemon (qits-5338). A step starts only
// through the daemon of its container, so in a container whose daemon stays
// away it would wait for ever.
//
// When a request's container ran for daemonPatience and its daemon was away in
// all that time while a step waited for it, the container is ended, and the
// next pass makes a new one. After maxDaemonless new ones in a row whose daemon
// never connected, the steps that wait fail. Only time in which the node was
// online and this process looked counts, so a node that is switched off, or a
// deploy, ends nothing.
//
// A container in which a step may still run is left: one with a step whose end
// is not stored, unless that end was asked for, or with a command that
// qits-system runs. The decision and the offers exclude one another in the
// database (daemonhost.GiveUp).
//
// A preparer is left too: it is qits-system's, one for each node, and runs the
// commands of many requests. Its steps wait, and say so.

const (
	// daemonPatience is how long a container's daemon may be away.
	daemonPatience = 10 * time.Minute
	// daemonGap is how long after the last look the count starts anew: nobody
	// knows what happened meanwhile.
	daemonGap = 3 * time.Minute
	// maxDaemonless is how many new containers in a row may have no daemon.
	maxDaemonless = 2
)

// awayNote starts the detail of a running step whose daemon is away.
const awayNote = "Its step daemon is not connected since "

// daemonWait is a container whose daemon is away: since when that counts, and
// when it was last looked at. left is why it is not ended.
type daemonWait struct {
	since, seen time.Time
	left        string
}

func clockTime(t time.Time) string { return t.UTC().Format("2006-01-02 15:04:05 UTC") }

// waitsForDaemon notes that l waits for the daemon of container, and answers
// what its step says.
func (p *pipeline) waitsForDaemon(l system.StepLease, container string) string {
	now := p.s.now()
	p.mu.Lock()
	defer p.mu.Unlock()
	p.noDaemon[l.OwnerRef] = container
	w := p.away[container]
	if w == nil {
		w = &daemonWait{since: now, seen: now}
		p.away[container] = w
	}
	if l.Place == apigen.ReleaseStepPlacePreparer.String() {
		return fmt.Sprintf("the step daemon of the preparer of its node is not connected since %s. The step waits for it with no limit: "+
			"the preparer (lease %s) runs the steps of every request on the node, and qits-release does not end it. "+
			"A person can end that lease (qits targets leases end), and qits-system makes a new one", clockTime(w.since), container)
	}
	said := fmt.Sprintf("the step daemon of its container is not connected since %s. ", clockTime(w.since))
	if w.left != "" {
		return said + "The container is not ended, because " + w.left
	}
	return said + fmt.Sprintf("After %d minutes in which its node is online, the container is ended and a new one is made; "+
		"after %d new ones in a row without a daemon, the step fails", int(daemonPatience.Minutes()), maxDaemonless)
}

// runsWithoutDaemon answers since when the daemon of container is away, once
// that lasts daemonPatience.
func (p *pipeline) runsWithoutDaemon(container string) (time.Time, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	w := p.away[container]
	if w == nil || p.s.now().Sub(w.since) < daemonPatience {
		return time.Time{}, false
	}
	return w.since, true
}

// daemonAwayDetail is what a running step says whose lease is l: nil when its
// daemon is there.
func daemonAwayDetail(r store.ReleaseRequest, run store.ReleaseStepRun, l system.Lease) *string {
	if l.DaemonAway == nil {
		return nil
	}
	return ptr(clip(fmt.Sprintf("%s%s. Its container is not ended, because the step may still run in it. Unless the daemon connects again, %s.",
		awayNote, clockTime(*l.DaemonAway), wayOut(r, run, false))))
}

// wayOut says what ends run, a step of r, while its daemon is away. Its commands
// are complete, to be copied.
func wayOut(r store.ReleaseRequest, run store.ReleaseStepRun, offered bool) string {
	cancel := fmt.Sprintf("a cancel ends the step: qits release-request cancel-step %s %d", inProject(r), run.ID)
	if publishes(run) {
		cancel = "a publish step takes no cancel, " + withdrawn(r)
	}
	if offered || run.TimeoutSeconds == nil {
		// Its time limit counts from its start, which nobody knows of.
		return cancel
	}
	limit := fmt.Sprintf("its time limit of %d s ends the step", *run.TimeoutSeconds)
	if publishes(run) {
		return limit + "; before that, " + withdrawn(r)
	}
	return limit + ", or " + cancel
}

// withdrawn says how the end of r ends what runs in its container.
func withdrawn(r store.ReleaseRequest) string {
	who := ""
	if r.Version != nil {
		// requests.Withdraw: only a person ends a tagged release.
		who = " (its version is tagged, so only a person may)"
	}
	return fmt.Sprintf("the end of its request ends it%s: qits release-request withdraw %s --request=%s", who, inProject(r), r.QualifiedID)
}

func inProject(r store.ReleaseRequest) string {
	return fmt.Sprintf("--project=%s --repository=%s", cmp.Or(text(r.ProjectSlug), r.ProjectID), cmp.Or(text(r.RepoName), r.RepoID))
}

// daemonless is a container that daemonWaits looks at. row is nil for a
// preparer.
type daemonless struct {
	id, targetID string
	row          *store.ReleaseContainer
	state        string
	daemon       target.Daemon
	// waiting are the commands that wait for its daemon.
	waiting []string
}

// daemonWaits ends the requests' containers whose daemon was away for too long
// while a step waited for it, and says which ones it leaves.
func (p *pipeline) daemonWaits(ctx context.Context) error {
	w, ok := p.t.(target.DaemonWatch)
	if !ok {
		return nil
	}
	q := p.s.queries()
	rows, err := q.ListLiveContainers(ctx)
	if err != nil {
		return err
	}
	waiting := p.waitingForDaemon()
	known := map[string]bool{}
	var gone []daemonless
	for _, row := range rows {
		if row.ContainerID == nil {
			continue
		}
		c := daemonless{id: *row.ContainerID, row: &row, daemon: w.Daemon(*row.ContainerID, row.OwnerRef), waiting: waiting[*row.ContainerID]}
		known[c.id] = true
		if row.DaemonConnectedAt == nil && !c.daemon.Seen.IsZero() {
			if err := q.SetContainerDaemonConnected(ctx, store.SetContainerDaemonConnectedParams{ID: row.ID, ConnectedAt: p.s.now()}); err != nil {
				return err
			}
		}
		switch {
		case row.DaemonGivenUpAt != nil:
			// Decided in an earlier pass, or by a process that ended.
			if err := p.endDaemonless(ctx, c); err != nil {
				return err
			}
		case !c.daemon.Connected:
			gone = append(gone, c)
		default:
			p.daemonBack(c.id)
		}
	}
	for _, on := range p.preps {
		c := daemonless{id: on.ID, targetID: on.TargetID, state: on.State, daemon: w.Daemon(on.ID, ""), waiting: waiting[on.ID]}
		known[c.id] = true
		if c.daemon.Connected {
			p.daemonBack(c.id)
		} else {
			gone = append(gone, c)
		}
	}
	p.mu.Lock()
	for id := range p.away {
		if !known[id] {
			delete(p.away, id)
		}
	}
	for id := range p.awayTold {
		if !known[id] {
			delete(p.awayTold, id)
		}
	}
	p.mu.Unlock()
	if len(gone) == 0 {
		return nil
	}
	online, err := w.Online(ctx)
	if err != nil {
		p.s.log().Warn("which nodes are online could not be read; no container without a step daemon is ended now", "error", err)
		return nil
	}
	for _, c := range gone {
		if err := p.daemonAway(ctx, w, c, online); err != nil {
			return err
		}
	}
	return nil
}

// waitingForDaemon are the commands that still wait for a daemon, by container.
func (p *pipeline) waitingForDaemon() map[string][]string {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := map[string][]string{}
	for ref, id := range p.noDaemon {
		if _, held := p.pending[ref]; !held {
			delete(p.noDaemon, ref)
			continue
		}
		out[id] = append(out[id], ref)
	}
	for _, refs := range out {
		slices.Sort(refs)
	}
	return out
}

func (p *pipeline) daemonBack(container string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.away, container)
}

// daemonAway looks at one container whose daemon is away.
func (p *pipeline) daemonAway(ctx context.Context, w target.DaemonWatch, c daemonless, online map[string]time.Time) error {
	open, err := w.OpenSteps(ctx, c.id)
	if err != nil {
		return err
	}
	if len(open) == 0 && len(c.waiting) == 0 {
		p.daemonBack(c.id)
		return nil
	}
	if c.row != nil {
		on, err := p.t.Get(ctx, c.id)
		if err != nil {
			return nil // the barrier pass ends the row of one that is gone
		}
		c.state, c.targetID = on.State, on.TargetID
	}
	since, up := online[c.targetID]
	if c.state != target.Running || !up {
		p.daemonBack(c.id)
		return nil
	}
	now := p.s.now()
	p.mu.Lock()
	at := p.away[c.id]
	if at == nil || now.Sub(at.seen) > daemonGap {
		at = &daemonWait{since: now}
		p.away[c.id] = at
	}
	at.seen = now
	for _, later := range []time.Time{since, c.daemon.Seen} {
		if later.After(at.since) {
			at.since = later
		}
	}
	away := at.since
	p.mu.Unlock()
	if now.Sub(away) < daemonPatience {
		return nil
	}
	left, err := p.leaves(ctx, w, c, open)
	if err != nil {
		return err
	}
	if left == nil && c.row != nil {
		p.mu.Lock()
		at.left = ""
		p.mu.Unlock()
		if len(c.waiting) == 0 {
			return nil // nothing needs a new one
		}
		given, err := w.GiveUp(ctx, c.id)
		if err != nil {
			return err
		}
		if !given {
			return nil // its daemon connected, or a step was offered: the next pass looks again
		}
		return p.endDaemonless(ctx, c)
	}
	p.mu.Lock()
	if left != nil {
		at.left = left.why
	}
	told := p.awayTold[c.id]
	p.awayTold[c.id] = true
	p.mu.Unlock()
	if told {
		return nil
	}
	node := c.targetID
	if name := p.s.knownTarget(&node); name != "" {
		node = name
	}
	attrs := []any{"container", c.id, "node", node, "since", away}
	if left != nil {
		attrs = append(attrs, "request", left.request, "step", left.step, "command", left.ref)
	}
	if c.row == nil {
		p.s.log().Warn("the step daemon of a node's preparer is not connected; the preparer commands of every request on the node wait for it, and qits-release does not end a preparer",
			append(attrs, "waiting", strings.Join(p.named(ctx, c.waiting), ", "), "way out", "qits targets leases end "+c.id)...)
		return nil
	}
	p.s.log().Warn("the step daemon of a request's container is not connected; the container is not ended, as a step may still run in it",
		append(attrs, "way out", left.out)...)
	return nil
}

// leftFor is the command a container is left for: its request's qualified id, the
// step's name and command, why in words, and what ends it.
type leftFor struct{ request, step, ref, why, out string }

// leaves answers why a container is not ended for its daemon; nil when nothing
// may run in it.
func (p *pipeline) leaves(ctx context.Context, w target.DaemonWatch, c daemonless, open []target.OpenStep) (*leftFor, error) {
	for _, s := range open {
		if s.Stopped {
			continue
		}
		l, name, err := p.leftForCommand(ctx, c, s.Key, s.Offered)
		if err != nil {
			return nil, err
		}
		how := "may still run in it"
		if s.Offered {
			how = "was given to its daemon, which did not say whether it runs"
		}
		l.why = fmt.Sprintf("%s %s: %s", name, how, l.out)
		return l, nil
	}
	if c.row == nil || len(c.waiting) == 0 {
		return nil, nil
	}
	ref, err := w.RunningExec(ctx, c.id)
	if err != nil {
		return &leftFor{step: "unknown", why: clip("qits-system does not say whether a command runs in it: " + err.Error()),
			out: "qits-system answers which commands run in the container"}, nil
	}
	if ref == "" {
		return nil, nil
	}
	l, name, err := p.leftForCommand(ctx, c, ref, false)
	if err != nil {
		return nil, err
	}
	l.why = fmt.Sprintf("%s still runs in it as a command of qits-system: %s", name, l.out)
	return l, nil
}

// leftForCommand names the command ref of c, its request and its way out.
func (p *pipeline) leftForCommand(ctx context.Context, c daemonless, ref string, offered bool) (*leftFor, string, error) {
	name, run, err := p.commandName(ctx, ref)
	if err != nil {
		return nil, "", err
	}
	q := p.s.queries()
	id := ""
	if run != nil {
		id = run.RequestID
	} else if owner, ok := imageCommandOwner(ref); ok {
		b, err := q.GetImageBuild(ctx, owner)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, "", err
		}
		id = b.RequestID
	}
	if id == "" && c.row != nil {
		id = c.row.RequestID
	}
	l := &leftFor{step: name, ref: ref, out: "its command ends by itself"}
	r, err := q.GetRequest(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return l, name, nil
	}
	if err != nil {
		return nil, "", err
	}
	l.request = r.QualifiedID
	if run != nil {
		l.out = wayOut(r, *run, offered)
	} else {
		l.out += ", and " + withdrawn(r)
	}
	return l, name, nil
}

// commandName names a command for a person: a step with its kind and id. run
// is nil for one that is no step's.
func (p *pipeline) commandName(ctx context.Context, ref string) (string, *store.ReleaseStepRun, error) {
	id, ok := stepRunID(ref)
	if !ok {
		return "the image command " + ref, nil, nil
	}
	run, err := p.s.queries().GetStepRun(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "the command " + ref, nil, nil
	}
	if err != nil {
		return "", nil, err
	}
	kind := "the step"
	if publishes(run) {
		kind = "the publish step"
	}
	return fmt.Sprintf("%s %s/%s (%d)", kind, run.Phase, run.Step, run.ID), &run, nil
}

func (p *pipeline) named(ctx context.Context, refs []string) []string {
	var out []string
	for _, ref := range refs {
		name, _, err := p.commandName(ctx, ref)
		if err != nil {
			name = ref
		}
		out = append(out, name)
	}
	return out
}

// endDaemonless ends a container that was given up. Its steps wait for the new
// one, or fail when too many in a row had no daemon.
func (p *pipeline) endDaemonless(ctx context.Context, c daemonless) error {
	n, err := p.daemonlessInARow(ctx, c.row.RequestID)
	if err != nil {
		return err
	}
	why := fmt.Sprintf("its step daemon was not connected for %d minutes", int(daemonPatience.Minutes()))
	refused := "The door of qits-release knows of no refusal: the daemon did not start, or did not reach it."
	if c.daemon.Refused != "" {
		refused = "The door of qits-release refused the daemon: " + c.daemon.Refused + "."
	}
	if err := p.endLive(ctx, c.row.RequestID, why); err != nil {
		p.s.log().Warn("a container without a step daemon could not be ended; the next pass tries again", "container", c.id, "error", err)
		return nil
	}
	p.daemonBack(c.id)
	p.s.log().Warn("a request's container was ended: "+why, "container", c.id, "request", c.row.RequestID,
		"new containers in a row without a daemon", n, "waiting", strings.Join(p.named(ctx, c.waiting), ", "), "door", refused)
	if n >= maxDaemonless {
		for _, ref := range c.waiting {
			if err := p.failDaemonless(ctx, ref, fmt.Sprintf("%d new containers in a row had no step daemon to run the step: "+
				"none connected within %d minutes, and each container was ended. %s", n, int(daemonPatience.Minutes()), refused)); err != nil {
				return err
			}
		}
	}
	p.s.Kick()
	return nil
}

// daemonlessInARow counts the request's newest containers that were each made
// for one given up, and given up themselves without their daemon ever
// connecting.
func (p *pipeline) daemonlessInARow(ctx context.Context, requestID string) (int, error) {
	rows, err := p.s.queries().ListContainersOfRequest(ctx, requestID)
	if err != nil {
		return 0, err
	}
	n := 0
	for n+1 < len(rows) && rows[n].DaemonGivenUpAt != nil && rows[n].DaemonConnectedAt == nil && rows[n+1].DaemonGivenUpAt != nil {
		n++
	}
	return n, nil
}

// withdraw asks for the end of a command that waits in this process and may have
// been offered to its daemon, which did not answer: the daemon would run it when
// it connects, and its container would be left for it.
func (p *pipeline) withdraw(ctx context.Context, ref string) error {
	w, ok := p.t.(target.DaemonWatch)
	if !ok {
		return nil
	}
	cid, err := p.where(ctx, ref)
	if err != nil || cid == "" {
		return err
	}
	return w.Withdraw(ctx, cid, ref)
}

// failDaemonless fails a waiting command: its step at once; an image's command
// answers it when its build asks (Step).
func (p *pipeline) failDaemonless(ctx context.Context, ref, why string) error {
	p.mu.Lock()
	delete(p.pending, ref)
	delete(p.builds, ref)
	delete(p.asked, ref)
	delete(p.noDaemon, ref)
	id, step := stepRunID(ref)
	if !step {
		p.failed[ref] = why
	}
	p.mu.Unlock()
	if !step {
		return nil
	}
	q := p.s.queries()
	run, err := q.GetStepRun(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if cmp.Or(text(run.LeaseID), text(run.OwnerRef)) != ref || !slices.Contains(liveStates, run.State) {
		return nil
	}
	w, err := q.GetWorktree(ctx, run.WorktreeID)
	if err != nil {
		return err
	}
	return p.s.fail(ctx, &w, run, FailNotStarted, why)
}
