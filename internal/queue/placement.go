package queue

import (
	"cmp"
	"context"
	"fmt"
	"strings"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/system"
)

// Where each open request runs and what it does there (qits-3961): the
// node that holds its work volume, its container's lease and memory, and
// the step it runs now or what it waits for. The volume and the container
// are this service's rows; their leases and the nodes' names are
// qits-system's, read once for every request of a read and kept for a few
// seconds, never once per request.

// Placement is where a request runs and what it does there. It is flat,
// every field a value or null, so a consumer's pact binds each field in
// every request of a list: an ended request's placement is all null.
//
// While a step runs, Wait is null and Phase, Step and Since name that
// step. While the request waits, Wait is the kind of what it waits for and
// Detail says it; Phase and Step name the step that waits, if one does.
type Placement struct {
	// TargetID is the target that holds its work volume, else the one its
	// running step or its container runs on; nil while none does.
	TargetID *string `json:"targetId"`
	// Node is that target's name at qits-system; nil when not known.
	Node *string `json:"node"`
	// Volume is its work volume's state: COMMISSIONING, HELD, RELEASING or
	// RELEASED; nil while it has none.
	Volume *string `json:"volume"`
	// ContainerID is its live container (a lease at qits-system), and
	// ContainerState that lease's state (QUEUED, GRANTED, RUNNING, ENDING,
	// …); nil while it has none, the state also when qits-system did not
	// answer.
	ContainerID    *string `json:"containerId"`
	ContainerState *string `json:"containerState"`
	// MemoryMB is the release memory its container holds now; RequestedMB
	// what it waits for (a queued container's whole ask, or a running one's
	// growth); nil when it has no container or waits for none.
	MemoryMB    *int `json:"memoryMb"`
	RequestedMB *int `json:"requestedMb"`
	// StepRunID, Phase and Step are the step that runs, or the step that
	// waits; Since when the running one started.
	StepRunID *int64     `json:"stepRunId"`
	Phase     *string    `json:"phase"`
	Step      *string    `json:"step"`
	Since     *time.Time `json:"since"`
	// Wait is the kind of what it waits for (the Wait* constants); nil
	// while a step runs and once it ended. WaitNode is the node it waits
	// on, for memory there.
	Wait     *string `json:"wait"`
	WaitNode *string `json:"waitNode"`
	// Detail says what it waits for.
	Detail *string `json:"detail"`
}

// Now is Placement in one line for a table: "build/build image" while a step
// runs, else "MEMORY on ws-proof: ..." for what it waits for; nil when it does
// neither.
func (p Placement) Now() *string {
	line := ""
	switch {
	case p.Wait != nil:
		line = *p.Wait
		if p.WaitNode != nil {
			line += " on " + *p.WaitNode
		}
		if p.Detail != nil && *p.Detail != "" {
			line += ": " + *p.Detail
		}
	case p.Step != nil:
		line = *p.Step
		if p.Phase != nil {
			line = *p.Phase + "/" + line
		}
	}
	if line = strings.Join(strings.Fields(line), " "); line == "" {
		return nil
	}
	return &line
}

// Wait is what a request waits for.
type Wait struct {
	Kind string
	// Node is the node it waits on; nil when it waits on no node.
	Node *string
	// Detail says what it waits for.
	Detail string
}

// The kinds of a wait.
const (
	// WaitMemory: release memory on its node.
	WaitMemory = "MEMORY"
	// WaitNode: a node to hold its volume, place its container or start its
	// command.
	WaitNode = "NODE"
	// WaitBuilder: an image builder.
	WaitBuilder = "BUILDER"
	// WaitPreparer: its node's preparer.
	WaitPreparer = "PREPARER"
	// WaitTurn: its turn in the scheduler's queue.
	WaitTurn = "TURN"
	// WaitStep: the step before it in its own pipeline.
	WaitStep = "STEP"
	// WaitRequest: an earlier request of its repository it is queued behind.
	WaitRequest = "REQUEST"
	// WaitFold: its fold.
	WaitFold = "FOLD"
	// WaitSources: a source that conflicts or is missing.
	WaitSources = "SOURCES"
	// WaitBuild: its build, which has not started.
	WaitBuild = "BUILD"
	// WaitGate: a gate (automations) that has not passed, or failed.
	WaitGate = "GATE"
	// WaitUpstream: an upstream request in flight.
	WaitUpstream = "UPSTREAM"
	// WaitApproval: a person's approval.
	WaitApproval = "APPROVAL"
	// WaitRelease: its release, once ready.
	WaitRelease = "RELEASE"
	// WaitDeploy: its deploy, once released.
	WaitDeploy = "DEPLOY"
	// WaitPush: a push or a rerun, after its build failed or a gate rejected it.
	WaitPush = "PUSH"
	// WaitRetry: a release that failed and is tried again.
	WaitRetry = "RETRY"
)

// Facts are what a placement is made from, for one request.
type Facts struct {
	Row store.ListRequestPlacementsRow
	// Names name the targets by id.
	Names map[string]string
	// Container is its live container's lease; nil when it has none or
	// qits-system did not answer.
	Container *system.Use
	// Builds are its image builds' live leases.
	Builds []system.Use
	// ImageBuild is a release image currently BUILDING for this request
	// (from release_image_build); nil when none is building.
	ImageBuild *store.ReleaseImageBuild
}

// Uses lists this service's live leases at qits-system.
type Uses interface {
	Uses(ctx context.Context) ([]system.Use, error)
}

// usesFor is how long the leases read once are kept: a list read by many
// callers at once asks qits-system once.
const usesFor = 5 * time.Second

// uses are this service's live leases, kept for usesFor; nil when
// qits-system did not answer and nothing was kept.
func (r *Reader) uses(ctx context.Context) []system.Use {
	if r.Leases == nil {
		return nil
	}
	r.usesMu.Lock()
	defer r.usesMu.Unlock()
	if r.usesRead != nil && r.now().Sub(r.usesAt) < usesFor {
		return r.usesRead
	}
	got, err := r.Leases.Uses(ctx)
	if err != nil {
		r.log().Warn("the leases could not be read from qits-system; the requests show no container state", "error", err)
		return r.usesRead
	}
	if got == nil {
		got = []system.Use{}
	}
	r.usesRead, r.usesAt = got, r.now()
	return got
}

// Facts reads the facts of the given requests: one query, and qits-system's
// leases and targets as kept.
func (r *Reader) Facts(ctx context.Context, q *store.Queries, ids []string) (map[string]Facts, error) {
	out := map[string]Facts{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := q.ListRequestPlacements(ctx, ids)
	if err != nil {
		return nil, err
	}
	names := r.targetNames(ctx)
	byID, byKey := map[string]system.Use{}, map[string][]system.Use{}
	for _, u := range r.uses(ctx) {
		byID[u.ID] = u
		if u.WorkKey != "" {
			byKey[u.WorkKey] = append(byKey[u.WorkKey], u)
		}
	}
	for _, row := range rows {
		f := Facts{Row: row, Names: names}
		if row.ContainerID != nil {
			if u, ok := byID[*row.ContainerID]; ok {
				f.Container = &u
			}
		}
		if row.WorkKey != nil {
			for _, u := range byKey[*row.WorkKey] {
				if u.SlotType == "IMAGE_BUILD" {
					f.Builds = append(f.Builds, u)
				}
			}
		}
		out[row.RequestID] = f
	}
	return out, nil
}

// Ended is the placement of an ended request: all null.
func Ended() Placement { return Placement{} }

// PlacementOf is the placement of an open request: from its live steps'
// summary when it has any (live), else from what the request itself waits
// for (wait).
func PlacementOf(f Facts, sum Summary, live bool, wait Wait) Placement {
	p := Placement{Volume: f.Row.VolumeState}
	switch {
	case f.Row.VolumeTargetID != nil:
		p.TargetID = f.Row.VolumeTargetID
	case live && sum.Step != nil && sum.Step.Step.TargetID != nil:
		p.TargetID = sum.Step.Step.TargetID
	case f.Container != nil && f.Container.TargetID != "":
		p.TargetID = ptr(f.Container.TargetID)
	}
	if p.TargetID != nil {
		if n, ok := f.Names[*p.TargetID]; ok && n != "" {
			p.Node = ptr(n)
		}
	}
	if f.Row.ContainerID != nil {
		p.ContainerID = f.Row.ContainerID
		if u := f.Container; u != nil {
			p.ContainerState, p.MemoryMB = ptr(u.State), ptr(u.MemoryMB)
			if u.RequestedMB > 0 {
				p.RequestedMB = ptr(u.RequestedMB)
			}
		}
	}

	if live && sum.Step != nil && sum.Group == Running {
		s := sum.Step.Step
		p.StepRunID, p.Phase, p.Step = ptr(s.ID), ptr(s.Phase), ptr(s.Step)
		p.Since = s.StartedAt
		if p.Since == nil {
			p.Since = s.GrantedAt
		}
		return p
	}
	if step, since, imgWait, ok := activeImageBuild(f, p.Node); ok {
		p.Phase, p.Step = ptr("publish"), ptr(step)
		if imgWait == nil {
			p.Since = &since
			return p
		}
		p.Wait, p.WaitNode, p.Detail = ptr(imgWait.Kind), imgWait.Node, ptr(imgWait.Detail)
		return p
	}
	if live && sum.Step != nil {
		s := sum.Step.Step
		p.StepRunID, p.Phase, p.Step = ptr(s.ID), ptr(s.Phase), ptr(s.Step)
		wait = stepWait(f, sum, p.Node)
	} else if wait.Kind == WaitBuild || wait.Kind == WaitTurn {
		// No live step: a volume no node holds yet is what a build waits for.
		if v := f.Row.VolumeState; v != nil && *v == "COMMISSIONING" {
			detail := "Waits for a node to hold its work volume."
			if d := f.Row.VolumeDetail; d != nil && *d != "" {
				detail = "Waits for a node to hold its work volume: " + *d
			}
			wait = Wait{Kind: WaitNode, Detail: detail}
		}
	}
	p.Wait, p.WaitNode, p.Detail = ptr(wait.Kind), wait.Node, ptr(wait.Detail)
	return p
}

// ImageBuildPlace is the queue place of a request with an active BUILDING
// release image when no pipeline step is already running.
func ImageBuildPlace(f Facts) (Place, bool) {
	_, _, imgWait, ok := activeImageBuild(f, nil)
	if !ok {
		return Place{}, false
	}
	if imgWait == nil {
		return Place{Group: Running}, true
	}
	return Place{Group: Waiting, Reason: ptr(imgWait.Detail)}, true
}

// activeImageBuild describes a release image currently BUILDING for a request.
// wait is nil when the build or push is actively running, or non-nil when it is
// queued on a builder, container, or memory grant.
func activeImageBuild(f Facts, node *string) (step string, since time.Time, wait *Wait, ok bool) {
	b := f.ImageBuild
	if b == nil || b.State != "BUILDING" {
		return "", time.Time{}, nil, false
	}
	ref := ""
	if b.LeaseID != nil {
		ref = *b.LeaseID
	}
	switch {
	case strings.HasPrefix(ref, "imgp-"):
		return "push image " + b.Name, b.UpdatedAt, nil, true
	case strings.HasPrefix(ref, "imgr-"):
		step = "build image " + b.Name
		if c := f.Container; c != nil {
			switch {
			case c.State == system.Queued:
				detail := "An image build waits for a container."
				if c.Detail != "" {
					detail = c.Detail
				}
				return step, time.Time{}, &Wait{Kind: cmp.Or(kindOf(c.Detail), WaitNode), Detail: detail}, true
			case c.RequestedMB > c.MemoryMB:
				detail := fmt.Sprintf("Waiting for %d MB of release memory (holds %d MB).", c.RequestedMB, c.MemoryMB)
				if c.Detail != "" {
					detail = c.Detail
				}
				return step, time.Time{}, &Wait{Kind: WaitMemory, Node: node, Detail: detail}, true
			}
		}
		return step, b.UpdatedAt, nil, true
	default:
		step = "build image " + b.Name
		for _, u := range f.Builds {
			if (ref == "" || u.ID == ref) && u.State == system.Queued {
				detail := "An image build waits for a builder."
				if u.Detail != "" {
					detail = "An image build waits for a builder: " + u.Detail
				}
				return step, time.Time{}, &Wait{Kind: WaitBuilder, Detail: detail}, true
			}
		}
		return step, b.UpdatedAt, nil, true
	}
}

// stepWait is what a request whose first live step does not run waits for.
func stepWait(f Facts, sum Summary, node *string) Wait {
	w := Wait{Detail: text(sum.Reason)}
	if sum.Group == Next && text(sum.Step.Step.WaitOn) == store.WaitOnNode {
		// Its node refused or failed to start its command (qits-4386): the
		// step's own row says so, whatever words the reason holds.
		w.Kind = WaitNode
		return w
	}
	if sum.Group == Next && strings.Contains(w.Detail, "downloads the image") {
		w.Kind, w.Node = WaitNode, node
		return w
	}
	for _, b := range f.Builds {
		if b.State == system.Queued {
			w.Kind = WaitBuilder
			if b.Detail != "" {
				w.Detail = "An image build waits for a builder: " + b.Detail
			}
			return w
		}
	}
	if c := f.Container; c != nil && sum.Group == Next {
		switch {
		case c.State == system.Queued:
			// Its container waits for a node to place it on.
			w.Kind = cmp.Or(kindOf(c.Detail), WaitNode)
			return w
		case c.RequestedMB > c.MemoryMB:
			w.Kind, w.Node = WaitMemory, node
			return w
		}
	}
	if k := kindOf(w.Detail); k != "" {
		w.Kind = k
		if k == WaitMemory || k == WaitPreparer {
			w.Node = node
		}
		return w
	}
	if sum.Group == Next {
		w.Kind = WaitTurn
	} else {
		w.Kind = WaitStep
	}
	return w
}

// kindOf reads the kind of a wait from the words the scheduler and the
// pipeline say it in; "" when they name none.
func kindOf(detail string) string {
	d := strings.ToLower(detail)
	switch {
	case strings.Contains(d, "builder"), strings.Contains(d, "buildkit"), strings.Contains(d, "image build"):
		return WaitBuilder
	case strings.Contains(d, "preparer"):
		return WaitPreparer
	case strings.Contains(d, "memory"), strings.Contains(d, "mb free"), strings.Contains(d, "with room"):
		return WaitMemory
	case strings.Contains(d, "waits for a target"), strings.Contains(d, "not signed in"), strings.Contains(d, "not connected"),
		strings.Contains(d, "quarantined"), strings.Contains(d, "release targets"),
		// qits-system's EXEC_REFUSED: no node holds its work volume yet.
		strings.Contains(d, "work volume"):
		return WaitNode
	case strings.Contains(d, "the step before it"):
		return WaitStep
	}
	return ""
}
