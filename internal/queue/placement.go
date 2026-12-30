package queue

import (
	"cmp"
	"context"
	"fmt"
	"strings"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/enum"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-release-service/internal/testcount"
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
// While a release image builds, Step names that build and StepRunID the
// publish artifacts step that waits for it, whose log is the build's.
type Placement = apigen.ReleasePlacementDto

// Now is p in one line for a table: "build/build image" while a step
// runs, else "MEMORY on ws-proof: ..." for what it waits for; nil when it does
// neither.
func Now(p Placement) *string {
	line := ""
	switch {
	case p.Wait != nil:
		line = p.Wait.String()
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
	if system.IsPartial(err) {
		r.log().Warn("the leases could not be read from qits-system; only the containers of nodes-control show a state", "error", err)
	} else if err != nil {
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
func Ended() Placement {
	var none Placement
	return none
}

// PlacementOf is the placement of an open request: from its live steps'
// summary when it has any (live), else from what the request itself waits
// for (wait).
func PlacementOf(f Facts, sum Summary, live bool, wait Wait) Placement {
	p := Placement{Volume: enum.Ptr(apigen.ParseReleaseVolumeState, f.Row.VolumeState), Node: nil, ContainerID: nil, ContainerState: nil, MemoryMb: nil, RequestedMb: nil, StepRunID: nil, Phase: nil, Step: nil, Since: nil, Tests: nil, Wait: nil, WaitNode: nil, Detail: nil}
	var target string
	switch {
	case f.Row.VolumeTargetID != nil:
		target = *f.Row.VolumeTargetID
	case live && sum.Step != nil && sum.Step.Step.TargetID != nil:
		target = *sum.Step.Step.TargetID
	case f.Container != nil && f.Container.TargetID != "":
		target = f.Container.TargetID
	}
	if n := f.Names[target]; n != "" {
		p.Node = ptr(n)
	}
	if f.Row.ContainerID != nil {
		p.ContainerID = f.Row.ContainerID
		if u := f.Container; u != nil {
			p.ContainerState, p.MemoryMb = ptr(u.State), ptr(int32(u.MemoryMB))
			if u.RequestedMB > 0 {
				p.RequestedMb = ptr(int32(u.RequestedMB))
			}
		}
	}

	if live && sum.Step != nil && sum.Group == Running {
		s := sum.Step.Step
		p.StepRunID, p.Phase, p.Step = ptr(s.ID), ptr(s.Phase), ptr(s.Step)
		p.Since, p.Tests = s.StartedAt, testcount.View(s.Tests, s.Attempt)
		if p.Since == nil {
			p.Since = s.GrantedAt
		}
		return p
	}
	if step, since, imgWait, ok := activeImageBuild(f, p.Node); ok {
		p.Phase, p.Step = ptr("publish"), ptr(step)
		if live && sum.Step != nil && sum.Step.Step.Phase == string(dsl.Publish) && sum.Step.Step.Step == dsl.PublishArtifactsStep {
			// The step that waits for the image shows its log (qits-5234).
			p.StepRunID = ptr(sum.Step.Step.ID)
		}
		if imgWait == nil {
			p.Since = &since
			return p
		}
		p.Wait, p.WaitNode, p.Detail = enum.Ptr(apigen.ParseReleasePlacementDtoWait, ptr(imgWait.Kind)), imgWait.Node, ptr(imgWait.Detail)
		return p
	}
	if live && sum.Step != nil {
		s := sum.Step.Step
		p.StepRunID, p.Phase, p.Step = ptr(s.ID), ptr(s.Phase), ptr(s.Step)
		wait = stepWait(f, sum, p.Node)
	} else if wait.Kind == apigen.ReleasePlacementDtoWaitBuild.String() || wait.Kind == apigen.ReleasePlacementDtoWaitTurn.String() {
		// No live step: a volume no node holds yet is what a build waits for.
		if v := f.Row.VolumeState; v != nil && *v == "COMMISSIONING" {
			detail := "Waits for a node to hold its work volume."
			if d := f.Row.VolumeDetail; d != nil && *d != "" {
				detail = "Waits for a node to hold its work volume: " + *d
			}
			wait = Wait{Kind: apigen.ReleasePlacementDtoWaitNode.String(), Detail: detail}
		}
	}
	p.Wait, p.WaitNode, p.Detail = enum.Ptr(apigen.ParseReleasePlacementDtoWait, ptr(wait.Kind)), wait.Node, ptr(wait.Detail)
	return p
}

// ImageBuildPlace is the queue place of a request with an active BUILDING
// release image when no pipeline step is already running.
func ImageBuildPlace(f Facts) (Place, bool) {
	_, _, imgWait, ok := activeImageBuild(f, nil)
	if !ok {
		var none Place
		return none, false
	}
	if imgWait == nil {
		return Place{Group: Running, Position: nil, Reason: nil, PredictedStartAt: nil, PredictedFinishAt: nil}, true
	}
	return Place{Group: Waiting, Reason: ptr(imgWait.Detail), Position: nil, PredictedStartAt: nil, PredictedFinishAt: nil}, true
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
				return step, time.Time{}, &Wait{Kind: cmp.Or(kindOf(c.Detail), apigen.ReleasePlacementDtoWaitNode.String()), Detail: detail}, true
			case c.RequestedMB > c.MemoryMB:
				detail := fmt.Sprintf("Waiting for %d MB of release memory (holds %d MB).", c.RequestedMB, c.MemoryMB)
				if c.Detail != "" {
					detail = c.Detail
				}
				return step, time.Time{}, &Wait{Kind: apigen.ReleasePlacementDtoWaitMemory.String(), Node: node, Detail: detail}, true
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
				return step, time.Time{}, &Wait{Kind: apigen.ReleasePlacementDtoWaitBuilder.String(), Detail: detail}, true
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
		w.Kind = apigen.ReleasePlacementDtoWaitNode.String()
		return w
	}
	if sum.Group == Next && sum.Step.Step.WaitRoomMb != nil && !strings.Contains(w.Detail, " is in maintenance ") {
		// So does its container at nodes-control (qits-5342).
		w.Kind, w.Node = apigen.ReleasePlacementDtoWaitMemory.String(), node
		return w
	}
	if sum.Group == Next && strings.Contains(w.Detail, "downloads the image") {
		w.Kind, w.Node = apigen.ReleasePlacementDtoWaitNode.String(), node
		return w
	}
	for _, b := range f.Builds {
		if b.State == system.Queued {
			w.Kind = apigen.ReleasePlacementDtoWaitBuilder.String()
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
			w.Kind = cmp.Or(kindOf(c.Detail), apigen.ReleasePlacementDtoWaitNode.String())
			return w
		case c.RequestedMB > c.MemoryMB:
			w.Kind, w.Node = apigen.ReleasePlacementDtoWaitMemory.String(), node
			return w
		}
	}
	if k := kindOf(w.Detail); k != "" {
		w.Kind = k
		if k == apigen.ReleasePlacementDtoWaitMemory.String() || k == apigen.ReleasePlacementDtoWaitPreparer.String() {
			w.Node = node
		}
		return w
	}
	if sum.Group == Next {
		w.Kind = apigen.ReleasePlacementDtoWaitTurn.String()
	} else {
		w.Kind = apigen.ReleasePlacementDtoWaitStep.String()
	}
	return w
}

// kindOf reads the kind of a wait from the words the scheduler and the
// pipeline say it in; "" when they name none.
func kindOf(detail string) string {
	d := strings.ToLower(detail)
	switch {
	case strings.Contains(d, " is in maintenance "):
		// First: the window's reason, a person's words, follows (qits-5200).
		return apigen.ReleasePlacementDtoWaitNode.String()
	case strings.Contains(d, "builder"), strings.Contains(d, "buildkit"), strings.Contains(d, "image build"):
		return apigen.ReleasePlacementDtoWaitBuilder.String()
	case strings.Contains(d, "preparer"):
		return apigen.ReleasePlacementDtoWaitPreparer.String()
	case strings.Contains(d, "memory"), strings.Contains(d, "mb free"), strings.Contains(d, "with room"):
		return apigen.ReleasePlacementDtoWaitMemory.String()
	case strings.Contains(d, "waits for a target"), strings.Contains(d, "not signed in"), strings.Contains(d, "not connected"),
		strings.Contains(d, "quarantined"), strings.Contains(d, "release targets"),
		// The preparer's step daemon does not find the request's directory:
		// its node holds no work volume of it yet (daemonproto.VolumeNotHeld).
		strings.Contains(d, "work volume"):
		return apigen.ReleasePlacementDtoWaitNode.String()
	case strings.Contains(d, "the step before it"):
		return apigen.ReleasePlacementDtoWaitStep.String()
	}
	return ""
}
