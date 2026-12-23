package automations

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"qits.wohlben.eu/qits-release-service/internal/store"
)

// breaker is how many automation-only folds from the same inputs stop the
// kinds: they do not converge (Java's breaker). Kinds that each committed
// once are no circle, however many they are (qits-4976).
const breaker = 3

// upstreamBreaker is how many automation-only folds in a row stop the kinds
// whatever moved them (qits-4721). A new upstream release starts breaker's
// count again, so releases that keep coming would keep a request folding.
// BumpRestarts (internal/requests) bounds the newer asks that run a bump
// again to 3, and so the folds of a request that converges to 4 lists of
// at most breaker folds; an ask that lands while the bump has not started is
// not counted there. This one counts folds, so nothing gets past it.
const upstreamBreaker = 15

// targets are the versions a request's bumps moved each dependency to, by
// ecosystem and name.
type targets map[string][]string

// add adds a bump list and says which of its changes are a new upstream
// release: a dependency not moved before, or one moved past every version
// it was moved to before. A downgrade and a flip back to an earlier version
// are none.
func (t targets) add(list []byte) (released []string) {
	var changes []Change
	if len(list) == 0 || json.Unmarshal(list, &changes) != nil {
		return nil
	}
	for _, c := range changes {
		key, to := c.Ecosystem+" "+c.Name, c.To
		if c.Ecosystem == EcoGo {
			if v, err := GoVersion(to); err == nil {
				to = v
			}
		}
		had := t[key]
		if slices.Contains(had, to) {
			continue
		}
		// A version that does not compare is new the first time it is seen.
		if best := newest(had); best == "" || !comparableVersion.MatchString(to) || newer(to, best) {
			released = append(released, c.Name+" "+to)
		}
		t[key] = append(had, to)
	}
	return released
}

// convergence is what the automation-only folds in a row up to one fold
// say of its request.
type convergence struct {
	// commits are the output rows those folds took in since the last new
	// upstream release, oldest first; count is how many folds they are.
	commits []store.ReleaseAutomation
	count   int
	// total is how many automation-only folds there are in a row, whatever
	// moved them, and released the upstream releases the last bump of a new
	// one moved to.
	total    int
	released []string
	// asked: the request's ask names an upstream release no fold was decided
	// under yet, so its bump has still to run.
	asked bool
}

// convergenceAt counts the automation-only folds in a row that end at sha,
// an automation-only fold about to be decided under the ask bump.
//
// It reads what is stored: each fold's decision, and the output rows a fold
// took in (folded_sha), whose bump row keeps the list its commit was made
// with (changes). A fold that took in a bump to a new upstream release
// starts the count again, as its first commit: what follows is that
// release's consequence. The list a fold was decided under (ask) does not
// say that: an ask that lands while the bump runs is stored before the
// running bump's commit is folded, so the fold of the old list's commit read
// as the first one of the new list (qonbs-rr-17, qits-4721).
func convergenceAt(ctx context.Context, q *store.Queries, requestID, sha string, bump []byte) (convergence, error) {
	folds, err := q.ListAutomationFolds(ctx, store.ListAutomationFoldsParams{RequestID: requestID, Limit: upstreamBreaker})
	if err != nil {
		return convergence{}, err
	}
	asks := targets{}
	shas := []string{sha}
	for _, f := range folds {
		asks.add(f.Ask)
		if !f.AutomationOnly {
			break
		}
		shas = append(shas, f.Sha)
	}
	slices.Reverse(shas)
	rows, err := q.ListAutomationsFoldedAt(ctx, store.ListAutomationsFoldedAtParams{RequestID: requestID, FoldedShas: shas})
	if err != nil {
		return convergence{}, err
	}
	c := convergence{total: len(shas)}
	moved := targets{}
	for _, at := range shas {
		var took []store.ReleaseAutomation
		var released []string
		for _, a := range rows {
			if *a.FoldedSha != at {
				continue
			}
			took = append(took, a)
			// A row owed again while its commit was being folded has lost its
			// result, and names the list of the run to come.
			if a.Kind == "dependency-bump" && a.ResultSha != nil {
				asks.add(a.Changes)
				released = moved.add(a.Changes)
			}
		}
		if len(released) > 0 {
			c.count, c.commits, c.released = 0, nil, released
		}
		c.count++
		c.commits = append(c.commits, took...)
	}
	c.asked = len(asks.add(bump)) > 0
	return c, nil
}

// stops says why kind k is not run at the fold, or "" when it may run.
func (c convergence) stops(k Kind) string {
	switch {
	case c.count >= breaker && c.repeats() && !c.asked:
		detail := fmt.Sprintf("not converging after %d commits from the same inputs: %s", c.count, c.wrote())
		if !slices.ContainsFunc(c.commits, func(a store.ReleaseAutomation) bool { return a.Kind == k.Name }) {
			detail += "; " + k.Label + " itself changed nothing"
		}
		return detail
	case c.total >= upstreamBreaker:
		detail := fmt.Sprintf("stopped after %d automation commits in a row: upstreams keep releasing while this request folds", c.total)
		if len(c.released) > 0 {
			detail += " (last: " + some(c.released) + ")"
		}
		return detail + "; run it again once they are quiet"
	}
	return ""
}

// repeats says whether a kind's output was taken in more than once. Only then
// do the kinds go in a circle: without it, each one owed a run may still have
// its first.
func (c convergence) repeats() bool {
	seen := map[string]bool{}
	for _, a := range c.commits {
		if seen[a.Kind] {
			return true
		}
		seen[a.Kind] = true
	}
	return false
}

// wrote names each kind whose output the counted folds took in, how often,
// and the paths it changed; the one that wrote most, then last, first.
func (c convergence) wrote() string {
	type output struct {
		label string
		times int
		paths []string
	}
	var outputs []*output
	by := map[string]*output{}
	for _, a := range slices.Backward(c.commits) {
		o := by[a.Kind]
		if o == nil {
			o = &output{label: a.Kind}
			if k, ok := KindOf(a.Kind); ok {
				o.label = k.Label
			}
			by[a.Kind] = o
			outputs = append(outputs, o)
		}
		o.times++
		for _, p := range a.Paths {
			if !slices.Contains(o.paths, p) {
				o.paths = append(o.paths, p)
			}
		}
	}
	slices.SortStableFunc(outputs, func(a, b *output) int { return b.times - a.times })
	said := make([]string, 0, len(outputs))
	for _, o := range outputs {
		s := o.label + " changed " + some(o.paths)
		if len(o.paths) == 0 {
			s = o.label + " changed its output"
		}
		if o.times > 1 {
			s += fmt.Sprintf(" (%d times)", o.times)
		}
		said = append(said, s)
	}
	return strings.Join(said, ", ")
}

// some names the first two of names, each cut to its last 60 characters,
// and how many more there are: the gate quotes 400 characters of a detail.
func some(names []string) string {
	var out []string
	for _, n := range names[:min(2, len(names))] {
		if r := []rune(n); len(r) > 60 {
			n = "…" + string(r[len(r)-59:])
		}
		out = append(out, n)
	}
	said := strings.Join(out, " and ")
	if more := len(names) - len(out); more > 0 {
		said = strings.Join(out, ", ") + fmt.Sprintf(" and %d more", more)
	}
	return said
}
