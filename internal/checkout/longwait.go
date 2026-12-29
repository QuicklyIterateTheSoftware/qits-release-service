package checkout

import (
	"context"
	"errors"
	"strings"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/system"
)

// A command whose request has its containers from nodes-control says in the log that it waits
// (qits-5342): the first release there hung for its directory, and only its step said so.
// Whatever it waits for (its directory, the preparer, its container, memory, an image
// builder, its step daemon), the detail of its lease has the reason.
const (
	waitWarnAfter = 5 * time.Minute
	waitWarnAgain = 30 * time.Minute
)

// commandWait is since when a command waits, when it was tried last, and when the log said so.
type commandWait struct{ since, seen, told time.Time }

func (p *pipeline) longWait(ctx context.Context, l system.StepLease, out system.Lease, err error) {
	now := p.s.now()
	p.mu.Lock()
	if errors.Is(err, errReplaced) || err == nil && out.State != system.Queued && out.State != system.Granted {
		delete(p.waits, l.OwnerRef)
		p.mu.Unlock()
		return
	}
	if p.waits == nil {
		p.waits = map[string]commandWait{}
	}
	for ref, w := range p.waits {
		if now.Sub(w.seen) >= waitWarnAgain {
			delete(p.waits, ref) // its step ended
		}
	}
	w, known := p.waits[l.OwnerRef]
	if !known {
		w.since = now
	}
	w.seen = now
	tell := now.Sub(w.since) >= waitWarnAfter && (w.told.IsZero() || now.Sub(w.told) >= waitWarnAgain)
	if tell {
		w.told = now
	}
	p.waits[l.OwnerRef] = w
	p.mu.Unlock()
	if !tell || ctx.Err() != nil {
		return
	}
	q := p.s.queries()
	v, verr := q.GetVolumeByWorkKey(ctx, l.WorkKey)
	if verr != nil || !strings.HasPrefix(text(v.VolumeName), "/") {
		return // in a lease of qits-system, which has its own words for it
	}
	request, step := v.RequestID, l.OwnerRef
	if r, err := q.GetRequest(ctx, v.RequestID); err == nil {
		request = r.QualifiedID
	}
	if id, ok := stepRunID(l.OwnerRef); ok {
		if run, err := q.GetStepRun(ctx, id); err == nil {
			step = run.Phase + "/" + run.Step
		}
	} else if owner, ok := imageCommandOwner(l.OwnerRef); ok {
		if b, err := q.GetImageBuild(ctx, owner); err == nil {
			step = "the image " + b.Name
		}
	}
	reason := out.Detail
	switch {
	case err != nil:
		reason = err.Error()
	case reason == "":
		reason = "its container starts"
	}
	node := l.TargetID
	if node == "" {
		node = text(v.TargetID)
	}
	if name := p.s.knownTarget(&node); name != "" {
		node = name
	}
	p.s.log().Warn("a step of a release waits for long", "request", request, "step", step, "reason", clip(reason), "node", node,
		"since", w.since, "command", l.OwnerRef)
}
