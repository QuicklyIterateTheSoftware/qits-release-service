package checkout

import (
	"context"
	"errors"
	"sync"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/target"
)

// The commands' states, read in parallel once a pass (qits-4220). The pass
// followed each running command with its own read, one at a time: in 60 s
// of qits-release 2026.1219.174654, 207 exec reads took 25.8 s (p50
// 122 ms), and none overlapped. Before the steps phase, readStates reads
// the state of every command the pass follows, at most stateReads at once;
// the pass's serial decisions then use those answers (state). Nothing is
// kept past the pass (endPass).
//
// A command started in the pass (Run) or ended by it (done) is read again
// when it is asked about: an answer from before would be stale. A read
// that failed is not kept, so the serial code asks again, as before.

// stateReads is how many commands' states are read at once.
const stateReads = 8

// stateRead is one command's state as the pass read it: gone is
// target.ErrNotFound.
type stateRead struct {
	e    target.ExecState
	gone bool
}

func stateKey(containerID, ref string) string { return containerID + "/" + ref }

// state reads command ref in containerID: the pass's answer when it read
// one, else the target's, kept for the rest of the pass.
func (p *pipeline) state(ctx context.Context, containerID, ref string) (target.ExecState, error) {
	key := stateKey(containerID, ref)
	p.mu.Lock()
	r, ok := p.states[key]
	p.mu.Unlock()
	if ok {
		if r.gone {
			return target.ExecState{}, target.ErrNotFound
		}
		return r.e, nil
	}
	e, err := p.t.State(ctx, containerID, ref)
	gone := errors.Is(err, target.ErrNotFound)
	if err == nil || gone {
		p.mu.Lock()
		if p.states != nil {
			p.states[key] = stateRead{e: e, gone: gone}
		}
		p.mu.Unlock()
	}
	return e, err
}

// unread forgets the pass's answer for command ref in containerID: it
// started or ended in this pass.
func (p *pipeline) unread(containerID, ref string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.states, stateKey(containerID, ref))
}

// readStates starts the pass's answers and reads, at most stateReads at
// once, the state of every command the pass follows: each live step's
// command that started (not one that waits in this process, nor one on
// the shared builder), and each release image's own build that runs in a
// live request container. Which container each runs in is found first,
// one at a time (where), as the pass found it before.
func (p *pipeline) readStates(ctx context.Context) error {
	p.mu.Lock()
	p.states = map[string]stateRead{}
	p.mu.Unlock()
	q := p.s.queries()
	type command struct{ container, ref string }
	var cmds []command
	seen := map[string]bool{}
	add := func(cid, ref string) {
		if cid != "" && !seen[stateKey(cid, ref)] {
			seen[stateKey(cid, ref)] = true
			cmds = append(cmds, command{cid, ref})
		}
	}
	live, err := q.ListLiveSteps(ctx)
	if err != nil {
		return err
	}
	for _, run := range live {
		if run.LeaseID == nil || run.State != apigen.ReleaseStepStateLeased.String() && run.State != apigen.ReleaseStepStateRunning.String() && run.State != apigen.ReleaseStepStateEnding.String() ||
			!execRef(*run.LeaseID) {
			continue
		}
		ref := *run.LeaseID
		if _, shared := p.sharedOf(ref); shared {
			continue
		}
		p.mu.Lock()
		_, waits := p.pending[ref]
		p.mu.Unlock()
		if waits {
			continue
		}
		cid, err := p.where(ctx, ref)
		if err != nil {
			// The serial code finds it, or says why it cannot.
			continue
		}
		add(cid, ref)
	}
	rows, err := q.ListLiveContainers(ctx)
	if err != nil {
		return err
	}
	var imageCmds []command
	for _, row := range rows {
		if row.ContainerID == nil {
			continue
		}
		builds, err := q.ListBuildingImageBuilds(ctx, row.RequestID)
		if err != nil {
			return err
		}
		for _, b := range builds {
			if b.LeaseID == nil {
				continue
			}
			ref := *b.LeaseID
			isRun := imageRunRefRule.MatchString(ref)
			isPush := imagePushRefRule.MatchString(ref)
			if !isRun && !isPush {
				continue
			}
			p.mu.Lock()
			_, waits := p.pending[ref]
			p.mu.Unlock()
			if waits {
				continue
			}
			cid := *row.ContainerID
			if isPush {
				cid, err = p.where(ctx, ref)
				if err != nil || cid == "" {
					continue
				}
			}
			add(cid, ref)
			imageCmds = append(imageCmds, command{cid, ref})
		}
	}
	// Also follow any in-flight preparer image pushes whose request has no live container.
	p.mu.Lock()
	for ref, cid := range p.started {
		if imagePushRefRule.MatchString(ref) && cid != "" && !seen[stateKey(cid, ref)] {
			add(cid, ref)
			imageCmds = append(imageCmds, command{cid, ref})
		}
	}
	p.mu.Unlock()
	sem := make(chan struct{}, stateReads)
	var wg sync.WaitGroup
	for _, c := range cmds {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			// A failed read is not kept: the serial code asks again.
			_, _ = p.state(ctx, c.container, c.ref)
		}()
	}
	wg.Wait()
	if len(imageCmds) > 0 {
		ended := false
		p.mu.Lock()
		for _, c := range imageCmds {
			if r, ok := p.states[stateKey(c.container, c.ref)]; ok && (r.gone || r.e.State != target.ExecRunning) {
				ended = true
				break
			}
		}
		p.mu.Unlock()
		if ended {
			p.s.releaseProgress()
		}
	}
	return nil
}

// endPass forgets the pass's answers.
func (p *pipeline) endPass() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.states = nil
}
