package automations

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// The memory limit (qits-3831). qits-maintenance decides each deployed
// application's memory limit from its measured working set (GET
// /maintenance/api/memory-limits?repository=<name>); this kind commits the
// decision. It runs no step of the repository's code, like the estate pins:
// at its start the service reads the decision and the fold's deployment
// files and plans one edit per application, the `memory:` line of the file
// that declares it; the publish step makes those edits from the fold's
// blobs and nothing else. The decision is read at each run, never stored
// ahead of it, so a late fold never writes a stale limit.

// MemoryLimitKind is the kind's name.
const MemoryLimitKind = "memory-limit"

// DeploymentsPath is the file a deployable repository declares.
const DeploymentsPath = ".config/qits/deployments.yml"

// MemoryLimitUnasked is the kind's NOT_APPLICABLE detail on a fold that
// deploys but whose request nobody asked for a memory limit: regenerate is
// that ask (requests.Service.Regenerate).
const MemoryLimitUnasked = "nobody asked for a memory limit on this request; " +
	"`qits release-request regenerate --kind memory-limit` asks for one"

// memoryLimitNoDeployments is its detail on a fold that deploys nothing.
const memoryLimitNoDeployments = "no " + DeploymentsPath + ": the repository deploys nothing"

// MemoryLimits reads qits-maintenance's memory-limit decisions of one
// repository. *maintenance.Client is one.
type MemoryLimits interface {
	MemoryLimits(ctx context.Context, repository string) ([]MemoryDecision, error)
}

// MemoryWindow is a decision's window, both days included.
type MemoryWindow struct {
	From  string `json:"from"`
	Until string `json:"until"`
}

// MemoryDecision is one application's decision, as qits-maintenance answers
// it (MemoryLimitDecisionDto): only what this kind reads.
type MemoryDecision struct {
	Repository          string       `json:"repository"`
	File                string       `json:"file"`
	Application         string       `json:"application"`
	Current             *string      `json:"current"`
	Proposed            *string      `json:"proposed"`
	Step                *string      `json:"step"`
	Reason              string       `json:"reason"`
	HeldBecause         *string      `json:"heldBecause"`
	Explanation         string       `json:"explanation"`
	PeakBytes           *int64       `json:"peakBytes"`
	WorkingSetPeakBytes *int64       `json:"workingSetPeakBytes"`
	EffectivePeakBytes  *int64       `json:"effectivePeakBytes"`
	OOMKills            int64        `json:"oomKills"`
	LimitHits           int64        `json:"limitHits"`
	SqueezedDays        int64        `json:"squeezedDays"`
	Window              MemoryWindow `json:"window"`
	Version             *string      `json:"version"`
}

// MemoryEdit is one planned edit: the `memory:` line of Path goes from From
// to To. The rest says why, for the commit message.
type MemoryEdit struct {
	Path                string       `json:"path"`
	Application         string       `json:"application"`
	From                string       `json:"from"`
	To                  string       `json:"to"`
	Reason              string       `json:"reason"`
	Step                string       `json:"step"`
	Explanation         string       `json:"explanation,omitempty"`
	PeakBytes           *int64       `json:"peakBytes,omitempty"`
	WorkingSetPeakBytes *int64       `json:"workingSetPeakBytes,omitempty"`
	EffectivePeakBytes  *int64       `json:"effectivePeakBytes,omitempty"`
	OOMKills            int64        `json:"oomKills"`
	LimitHits           int64        `json:"limitHits"`
	SqueezedDays        int64        `json:"squeezedDays"`
	Window              MemoryWindow `json:"window"`
	Version             string       `json:"version,omitempty"`
}

// The values a decision must hold before it reaches a file or a message.
var (
	// memoryRule is the deployer's spelling of a limit (qits-deployments
	// DeploymentSpecParser.memory): digits, an optional unit.
	memoryRule      = regexp.MustCompile(`^[1-9][0-9]{0,8}[bkmg]?$`)
	applicationRule = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	reasonRule      = regexp.MustCompile(`^(RAISE_[A-Z_]{1,30}|LOWER)$`)
	dayRule         = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}$`)
	versionRule     = regexp.MustCompile(`^[0-9A-Za-z.+-]{1,64}$`)
	// memoryLine is a top-level `memory: <value>` line, with an optional
	// comment after it.
	memoryLine = regexp.MustCompile(`^memory:([ \t]*)([^ \t#]+)([ \t]*(#.*)?)$`)
	// memorySubject is the subject of the kind's commit.
	memorySubject = `chore\([A-Za-z0-9-]+\): memory limits? [ -~]{1,400}`
	memoryRuleSub = regexp.MustCompile(`^` + memorySubject + `$`)
)

// deploymentFile says whether p is a deployment file the kind may edit:
// deployments.yml or a variant's deployments.<variant>.yml.
func deploymentFile(p string) bool {
	k, _ := KindOf(MemoryLimitKind)
	return safePath(p) && touched([]string{p}, k.Paths)
}

// memoryPlan is what the kind commits at a fold: the edits, and why each
// other decision was left.
type memoryPlan struct {
	edits []MemoryEdit
	notes []string
}

// planMemory reads the decisions of r's repository and plans the edits at
// the fold sha. A decision is taken when it proposes a limit other than
// the one it found and nothing holds it; it is left, with a note, when the
// fold declares the proposed limit already, or another limit than the one
// qits-maintenance read on main (a source of the request moved it: the
// person's value stands). A decision that is no value this kind writes
// refuses the run.
func (s *Service) planMemory(ctx context.Context, r store.ReleaseRequest, sha string) (memoryPlan, error) {
	var plan memoryPlan
	if s.MemoryLimits == nil {
		return plan, refusef("no qits-maintenance client reads the memory-limit decisions")
	}
	if r.RepoName == nil || *r.RepoName == "" {
		return plan, refusef("the request names no repository to read the memory-limit decisions of")
	}
	repo := *r.RepoName
	decisions, err := s.MemoryLimits.MemoryLimits(ctx, repo)
	if err != nil {
		return plan, fmt.Errorf("%w: %v", ErrMaintenance, err)
	}
	sort.SliceStable(decisions, func(i, j int) bool {
		if decisions[i].File != decisions[j].File {
			return decisions[i].File < decisions[j].File
		}
		return decisions[i].Application < decisions[j].Application
	})
	seen := map[string]bool{}
	for _, d := range decisions {
		if d.Repository != repo {
			continue
		}
		if d.Proposed == nil || d.Current == nil || *d.Proposed == *d.Current {
			continue
		}
		if d.HeldBecause != nil {
			plan.notes = append(plan.notes, fmt.Sprintf("%s held at %s (%s)", d.Application, *d.Current, clean(*d.HeldBecause, 120)))
			continue
		}
		switch {
		case !deploymentFile(d.File):
			return plan, refusef("refusing the memory limit of %q: %q is no deployment file", d.Application, d.File)
		case !applicationRule.MatchString(d.Application):
			return plan, refusef("refusing the memory limit of %q: no application name", d.Application)
		case !memoryRule.MatchString(*d.Current) || !memoryRule.MatchString(*d.Proposed):
			return plan, refusef("refusing the memory limit of %s: %q -> %q is no limit the deployer reads", d.Application, *d.Current, *d.Proposed)
		case !reasonRule.MatchString(d.Reason):
			return plan, refusef("refusing the memory limit of %s: %q is no reason to change it", d.Application, d.Reason)
		case !dayRule.MatchString(d.Window.From) || !dayRule.MatchString(d.Window.Until):
			return plan, refusef("refusing the memory limit of %s: its window is no pair of days", d.Application)
		case d.Step != nil && !memoryRule.MatchString(*d.Step):
			return plan, refusef("refusing the memory limit of %s: %q is no step", d.Application, *d.Step)
		case d.Version != nil && !versionRule.MatchString(*d.Version):
			return plan, refusef("refusing the memory limit of %s: %q is no version", d.Application, *d.Version)
		case seen[d.File]:
			return plan, refusef("refusing the memory limits of %s: two applications name one file", d.File)
		}
		seen[d.File] = true
		content, err := s.Githost.File(ctx, r.RepoID, sha, d.File)
		if errors.Is(err, githost.ErrNotFound) {
			plan.notes = append(plan.notes, fmt.Sprintf("%s left: the fold holds no %s", d.Application, d.File))
			continue
		}
		if err != nil {
			return plan, githostErr(d.File, err)
		}
		at, err := MemoryOf(content)
		switch {
		case err != nil:
			plan.notes = append(plan.notes, fmt.Sprintf("%s left: %s %s", d.Application, d.File, err.Error()))
			continue
		case at == *d.Proposed:
			plan.notes = append(plan.notes, fmt.Sprintf("%s already at %s", d.Application, at))
			continue
		case at != *d.Current:
			plan.notes = append(plan.notes, fmt.Sprintf("%s left: the fold declares %s, qits-maintenance decided on %s", d.Application, at, *d.Current))
			continue
		}
		step := *d.Proposed
		if d.Step != nil {
			step = *d.Step
		}
		e := MemoryEdit{Path: d.File, Application: d.Application, From: *d.Current, To: *d.Proposed, Reason: d.Reason, Step: step,
			Explanation: clean(d.Explanation, 400), PeakBytes: d.PeakBytes, WorkingSetPeakBytes: d.WorkingSetPeakBytes,
			EffectivePeakBytes: d.EffectivePeakBytes, OOMKills: d.OOMKills, LimitHits: d.LimitHits, SqueezedDays: d.SqueezedDays,
			Window: d.Window}
		if d.Version != nil {
			e.Version = *d.Version
		}
		plan.edits = append(plan.edits, e)
	}
	return plan, nil
}

// ErrMaintenance wraps a read of qits-maintenance that failed: the kind
// waits for the next pass.
var ErrMaintenance = errors.New("qits-maintenance could not be read")

// clean is s on one line, printable, at most n runes.
func clean(s string, n int) string {
	var b strings.Builder
	k := 0
	for _, c := range s {
		if k == n {
			b.WriteString("...")
			break
		}
		if !unicode.IsPrint(c) {
			c = ' '
		}
		b.WriteRune(c)
		k++
	}
	return strings.TrimSpace(b.String())
}

// MemoryOf is the value of the one top-level `memory:` line of a deployment
// file; an error when there is none or more than one.
func MemoryOf(content string) (string, error) {
	var values []string
	for _, line := range strings.Split(content, "\n") {
		if m := memoryLine.FindStringSubmatch(strings.TrimSuffix(line, "\r")); m != nil {
			values = append(values, m[2])
		}
	}
	switch len(values) {
	case 0:
		return "", errors.New("declares no memory: line")
	case 1:
		return values[0], nil
	}
	return "", fmt.Errorf("declares %d memory: lines", len(values))
}

// EditMemory sets the one top-level `memory:` line of a deployment file
// from from to to, keeping its spacing, its comment and every other byte;
// an error when the file has no such line at from, or more than one
// memory: line.
func EditMemory(content, from, to string) (string, error) {
	lines := strings.Split(content, "\n")
	at := -1
	for i, line := range lines {
		body, cr := strings.CutSuffix(line, "\r")
		m := memoryLine.FindStringSubmatch(body)
		if m == nil {
			continue
		}
		if at >= 0 {
			return "", errors.New("declares more than one memory: line")
		}
		if m[2] != from {
			return "", fmt.Errorf("declares memory: %s, not %s", m[2], from)
		}
		at = i
		lines[i] = "memory:" + m[1] + to + m[3]
		if cr {
			lines[i] += "\r"
		}
	}
	if at < 0 {
		return "", errors.New("declares no memory: line")
	}
	return strings.Join(lines, "\n"), nil
}

// mib is n bytes in MiB with one decimal.
func mib(n int64) string { return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20)) }

// MemoryMessage is the commit message of the planned edits: the subject
// names the application, its limit before and after, the reason, the peak,
// the window and the step; the body one entry per application.
func MemoryMessage(item string, edits []MemoryEdit) string {
	var subject string
	if len(edits) == 1 {
		e := edits[0]
		subject = fmt.Sprintf("chore(%s): memory limit %s %s -> %s (%s)", item, e.Application, e.From, e.To, e.Reason)
		if e.EffectivePeakBytes != nil {
			subject += ": peak " + mib(*e.EffectivePeakBytes) + " +10%"
		} else {
			subject += ":"
		}
		subject += fmt.Sprintf(" in %s..%s, step %s", e.Window.From, e.Window.Until, e.Step)
	} else {
		parts := make([]string, 0, len(edits))
		for _, e := range edits {
			parts = append(parts, fmt.Sprintf("%s %s -> %s (%s)", e.Application, e.From, e.To, e.Reason))
		}
		subject = fmt.Sprintf("chore(%s): memory limits of %d applications: %s", item, len(edits), strings.Join(parts, ", "))
	}
	var body []string
	for _, e := range edits {
		line := fmt.Sprintf("- %s (%s): %s -> %s, %s, step %s, window %s..%s", e.Application, e.Path, e.From, e.To, e.Reason, e.Step,
			e.Window.From, e.Window.Until)
		var measured []string
		if e.EffectivePeakBytes != nil {
			measured = append(measured, "peak "+mib(*e.EffectivePeakBytes))
		}
		if e.WorkingSetPeakBytes != nil {
			measured = append(measured, "working set "+mib(*e.WorkingSetPeakBytes))
		}
		if e.PeakBytes != nil {
			measured = append(measured, "memory.peak "+mib(*e.PeakBytes))
		}
		measured = append(measured, fmt.Sprintf("%d OOM kills, %d limit hits, %d squeezed days", e.OOMKills, e.LimitHits, e.SqueezedDays))
		if e.Version != "" {
			measured = append(measured, "version "+e.Version)
		}
		line += "\n  " + strings.Join(measured, ", ")
		if e.Explanation != "" {
			line += "\n  " + e.Explanation
		}
		body = append(body, line)
	}
	return subject + "\n\n" + strings.Join(body, "\n") + "\n\nDecided by qits-maintenance (GET /maintenance/api/memory-limits).\n"
}

// memoryRules are the rules of a planned memory-limit run: only the edited
// files, only those edits, the message composed here.
func memoryRules(rules Rules, changes []byte) (Rules, error) {
	var edits []MemoryEdit
	if err := json.Unmarshal(changes, &edits); err != nil || len(edits) == 0 {
		return Rules{}, fmt.Errorf("the memory-limit edits are unreadable")
	}
	rules.Paths = nil
	for _, e := range edits {
		rules.Paths = append(rules.Paths, e.Path)
	}
	rules.Edits = edits
	rules.Message = MemoryMessage(rules.Item, edits)
	return rules, nil
}

// memoryEdits holds the stage of a memory-limit run to its edits: the run
// has no step, so the worktree must be the fold's, and each edit is made
// here from the fold's blob, its one memory: line changed.
func memoryEdits(r *repo, rules Rules, tree map[string]entry, changes []change) ([]change, error) {
	if len(changes) > 0 {
		return nil, fmt.Errorf("%s runs no step, yet the worktree changed %s", rules.Kind, changes[0].path)
	}
	for n, e := range rules.Edits {
		t, ok := tree[e.Path]
		if !ok || t.mode != "100644" && t.mode != "100755" {
			return nil, fmt.Errorf("the fold holds no file %s", e.Path)
		}
		fold, err := r.git(nil, "cat-file", "blob", t.id)
		if err != nil {
			return nil, err
		}
		edited, err := EditMemory(string(fold), e.From, e.To)
		if err != nil {
			return nil, fmt.Errorf("%s %s", e.Path, err.Error())
		}
		c := change{path: e.Path, mode: t.mode, copy: filepath.Join(r.work, "memory-"+strconv.Itoa(n))}
		if err := os.WriteFile(c.copy, []byte(edited), 0o600); err != nil {
			return nil, err
		}
		changes = append(changes, c)
	}
	return changes, nil
}
