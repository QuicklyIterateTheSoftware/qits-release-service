package dsl

import (
	"fmt"
	"slices"
	"strings"
)

// Owner says who declared a step.
type Owner string

// The owners.
const (
	OwnerPlatform   Owner = "platform"
	OwnerArchetype  Owner = "archetype"
	OwnerRepository Owner = "repository"
)

// Plan is a release, composed: every step of every phase, in order.
type Plan struct {
	// Archetype is the archetype composed, "" for none.
	Archetype string
	// MemoryProbe is whether the plan's steps probe downward for their
	// memory (qits-4007): release.yml's memory: {probe:}, else the
	// archetype's memory-probe:, else off.
	MemoryProbe bool
	// Requires is release.yml's requires: (qits-4173): the capabilities
	// the target of every RELEASE lease of the request must report.
	Requires []string
	// AppImage: the platform makes the app's image (WithAppImage).
	AppImage bool
	// Phases in the order of Phases; each holds at least the platform's
	// steps.
	Phases []PlanPhase
}

// PlanPhase is one phase of a plan.
type PlanPhase struct {
	Phase Phase
	Steps []PlanStep
}

// PlanStep is one step of a plan, with everything resolved.
type PlanStep struct {
	Phase Phase
	Name  string
	Owner Owner
	// Source is the file that declared the step; "" for the platform's.
	Source string
	// Builtin, when set, is a duty qits-release does itself: no container,
	// no script. Feature names the feature that brings it.
	Builtin string
	Feature string
	// Kind is the output kind of a check-outputs builtin.
	Kind string
	// Always: the step runs even when an earlier step of its phase failed.
	// Only the platform's ReportsStep has it, and the runner tells it by that
	// (internal/checkout, qits-5225).
	Always bool

	Image          string
	User           string
	TimeoutSeconds int
	// MemoryMB is the memory the step leases; 0 is a 0-MB lease.
	MemoryMB int
	// LimitMB is the container's memory limit: MemoryMB, or FixedLimitMB.
	LimitMB int
	// Key: the lockfile globs of a dependency step.
	Key          []string
	Buildkit     bool
	CheckOutputs []string
	Script       string
	// ScriptFile names the embedded file of a platform script.
	ScriptFile string
	// Repository is the githost id of the one repository a submodule
	// step's token is bound to; "" for every other step.
	Repository string
	// OutputDir is the worktree directory a platform export writes into,
	// when the plan decides it (the daemon SBOM export); "" for the
	// export's fixed one.
	OutputDir string
	// Makes and Writes are what a publish step leaves for the release to
	// stage (Step). Replaced is what the archetype's step made that this step
	// of the repository took the place of: nothing of it is taken over.
	Makes    []Makes
	Writes   []string
	Replaced []Makes
}

// Ref names the step.
func (s PlanStep) Ref() StepRef { return StepRef{s.Phase, s.Name} }

// Worktrees says where a step runs: "each" (every source and the fold:
// checkout and dependencies), or "fold" (build and publish).
func (s PlanStep) Worktrees() string {
	if s.Phase.Leased() {
		return "fold"
	}
	return "each"
}

// Inputs are what the composition needs beyond the two files.
type Inputs struct {
	// GoldenMasters: release.yml's contracts: declares golden masters,
	// from GoldenMastersFrom.
	GoldenMasters     bool
	GoldenMastersFrom string
	// CoverageGate: the coverage check fails the build (true) or only
	// reports.
	CoverageGate bool
	// Publish-phase platform exports derived from release.yml.
	HasSourcemaps bool
	HasDaemon     bool
	HasDaemonSbom bool
	DaemonSbomDir string
	HasOciMaven   bool
	// MemoryProbe is release.yml's memory: {probe:}; nil when it says
	// nothing, and the archetype decides (qits-4007).
	MemoryProbe *bool
	// Requires is release.yml's requires: (qits-4173). An archetype step
	// whose own requires: names a capability missing here is left out of
	// the plan (qits-4188).
	Requires []string
	// AndroidLibrary is release.yml's android-library: (qits-4185); every
	// build and publish step of the archetype and the repository gets its
	// values as variables (AndroidLibrary.Exports).
	AndroidLibrary *AndroidLibrary
	// KotlinAndroidLibrary is the maven artifact of a
	// kotlin-android-library repository (qits-6157); every build and
	// publish step of the archetype and the repository gets its values as
	// variables (KotlinAndroidLibrary.Exports).
	KotlinAndroidLibrary *KotlinAndroidLibrary
	// ArtifactTypes are the types of release.yml's artifacts. An archetype
	// step with only-when-declared: is in the plan only when one of them is a
	// type it makes (qits-5801).
	ArtifactTypes []string
}

// Compose makes the plan of a repository: its archetype (nil for none) and
// its overrides (nil for none). It is a pure function.
func Compose(arch *Archetype, over *Overrides, in Inputs) (Plan, error) {
	plan := Plan{Requires: in.Requires}
	defaults := Defaults{}
	if arch != nil {
		plan.Archetype = arch.Name
		defaults = arch.Defaults
		plan.MemoryProbe = arch.MemoryProbe
	}
	if in.MemoryProbe != nil {
		plan.MemoryProbe = *in.MemoryProbe
	}
	declared := map[Phase][]PlanStep{}
	for _, phase := range Phases {
		var steps []PlanStep
		if arch != nil {
			for _, s := range arch.Steps[phase] {
				if !in.provides(s.Requires) || s.OnlyWhenDeclared && !in.declares(s.Makes) {
					// release.yml does not require what the step needs
					// (qits-4188), or declares nothing it makes (qits-5801):
					// the plan is the one without it.
					continue
				}
				steps = append(steps, resolve(phase, s, defaults, OwnerArchetype, arch.Source))
			}
		}
		if over != nil {
			var err error
			if steps, err = override(phase, steps, over, defaults); err != nil {
				return Plan{}, err
			}
		}
		if in.AndroidLibrary != nil && phase.Leased() {
			for i := range steps {
				steps[i].Script = in.AndroidLibrary.Exports() + steps[i].Script
			}
		}
		if in.KotlinAndroidLibrary != nil && phase.Leased() {
			for i := range steps {
				steps[i].Script = in.KotlinAndroidLibrary.Exports() + steps[i].Script
			}
		}
		declared[phase] = steps
	}
	if over != nil {
		for _, ref := range sortedRefs(over.Memory) {
			i := slices.IndexFunc(declared[ref.Phase], func(s PlanStep) bool { return s.Name == ref.Name })
			if i < 0 {
				return Plan{}, &Error{Source: over.Source, Msg: fmt.Sprintf("memory: names %s, and the plan has no such step; its %s steps are %s", ref, ref.Phase, names(declared[ref.Phase]))}
			}
			declared[ref.Phase][i].MemoryMB = over.Memory[ref]
			declared[ref.Phase][i].LimitMB = over.Memory[ref]
		}
	}
	if len(declared[Build]) == 0 {
		source := OverridesPath
		if over != nil {
			source = over.Source
		}
		return Plan{}, &Error{Source: source, Msg: "the plan has no build step; name an archetype in release.yml or declare build: steps here"}
	}
	for _, phase := range Phases {
		plan.Phases = append(plan.Phases, PlanPhase{phase, wrap(phase, declared[phase], plan.Archetype, in)})
	}
	// A step of the archetype or the repository never takes the name of a
	// platform step: the service reads a platform step's output by its
	// name (and its owner and nonce), so a name is reserved in every phase.
	reserved := map[string]bool{
		CheckoutStepName: true, ReleaseMoveStepName: true, StageArtifactsStep: true, PublishArtifactsStep: true,
		ExportSourcemapsStep: true, ExportDaemonStep: true, ExportDaemonSbomStep: true,
		AppKeepStep: true, AppBundleStep: true,
		PublishOciMavenStep: true, SignApkStep: true, DeployedPactsStep: true, ReportsStep: true,
	}
	for _, ph := range plan.Phases {
		for _, s := range ph.Steps {
			if s.Owner == OwnerPlatform {
				reserved[s.Name] = true
			}
		}
	}
	for _, ph := range plan.Phases {
		for _, s := range ph.Steps {
			if s.Owner != OwnerPlatform && (reserved[s.Name] || strings.HasPrefix(s.Name, "publish ") && ph.Phase == Automation) {
				source := s.Source
				return Plan{}, &Error{Source: source, Msg: fmt.Sprintf("%s step %q takes a name the platform reserves for its own steps; name it otherwise", ph.Phase, s.Name)}
			}
		}
	}
	return plan, nil
}

// provides says whether release.yml's requires: lists every capability
// of need.
func (in Inputs) provides(need []string) bool {
	for _, c := range need {
		if !slices.Contains(in.Requires, c) {
			return false
		}
	}
	return true
}

// declares says whether release.yml declares an artifact of a type in made.
func (in Inputs) declares(made []Makes) bool {
	return slices.ContainsFunc(made, func(m Makes) bool { return slices.Contains(in.ArtifactTypes, m.Type) })
}

func resolve(phase Phase, s Step, d Defaults, owner Owner, source string) PlanStep {
	p := PlanStep{
		Phase: phase, Name: s.Name, Owner: owner, Source: source,
		Image: first(s.Image, d.Image, DefaultImage), User: first(s.User, d.User, DefaultUser),
		TimeoutSeconds: firstInt(s.TimeoutSeconds, d.TimeoutSeconds, DefaultTimeoutSeconds),
		Key:            s.Key, Buildkit: s.Buildkit, CheckOutputs: s.CheckOutputs, Script: s.Script,
		Makes: s.Makes, Writes: s.Writes,
	}
	if phase.Leased() || phase == Dependencies && s.MemoryMB > 0 {
		// A dependency step may ask for memory (a large pnpm install);
		// without memory: it runs under the fixed limit.
		p.MemoryMB, p.LimitMB = s.MemoryMB, s.MemoryMB
	} else {
		p.LimitMB = FixedLimitMB
	}
	return p
}

// override applies a repository's steps of one phase: a step named like
// one of the archetype's replaces it in place (and keeps its memory when it
// declares none); any other is added, at before:/after: or at the end.
func override(phase Phase, steps []PlanStep, over *Overrides, d Defaults) ([]PlanStep, error) {
	for _, s := range over.Steps[phase] {
		p := resolve(phase, s, d, OwnerRepository, over.Source)
		where := fmt.Sprintf("%s step %q", phase, s.Name)
		if i := slices.IndexFunc(steps, func(x PlanStep) bool { return x.Name == s.Name }); i >= 0 {
			if (s.Before != "" || s.After != "") && !keepsPlace(steps, i, s.Before, s.After) {
				return nil, &Error{Source: over.Source, Msg: where + " replaces the archetype's step of that name, which keeps its place; drop before:/after:"}
			}
			if phase.Leased() && s.MemoryMB == 0 {
				p.MemoryMB, p.LimitMB = steps[i].MemoryMB, steps[i].LimitMB
			}
			p.Replaced = steps[i].Makes
			steps[i] = p
			continue
		}
		if phase.Leased() && s.MemoryMB == 0 {
			return nil, &Error{Source: over.Source, Msg: where + " is a new step and needs memory: in MB (4 GB is 4000)"}
		}
		at := len(steps)
		if anchor := first(s.Before, s.After); anchor != "" {
			i := slices.IndexFunc(steps, func(x PlanStep) bool { return x.Name == anchor })
			if i < 0 {
				return nil, &Error{Source: over.Source, Msg: fmt.Sprintf("%s is placed next to %q, and the %s phase has no such step; its steps are %s", where, anchor, phase, names(steps))}
			}
			at = i
			if s.After != "" {
				at = i + 1
			}
		}
		steps = slices.Insert(steps, at, p)
	}
	return steps, nil
}

// keepsPlace says whether a replacement's before:/after: already holds for
// the place of the step it replaces (index i): a step a repository added
// with `before: build daemon` keeps working once the archetype brings a step
// of that name in that place (qits-3756). Any other anchor is refused.
func keepsPlace(steps []PlanStep, i int, before, after string) bool {
	if before != "" && after != "" {
		return false
	}
	anchor := first(before, after)
	j := slices.IndexFunc(steps, func(x PlanStep) bool { return x.Name == anchor })
	if j < 0 {
		return false
	}
	if before != "" {
		return i < j
	}
	return i > j
}

func names(steps []PlanStep) string {
	if len(steps) == 0 {
		return "none"
	}
	var n []string
	for _, s := range steps {
		n = append(n, fmt.Sprintf("%q", s.Name))
	}
	return strings.Join(n, ", ")
}

func sortedRefs(m map[StepRef]int) []StepRef {
	var refs []StepRef
	for r := range m {
		refs = append(refs, r)
	}
	slices.SortFunc(refs, func(a, b StepRef) int { return strings.Compare(a.String(), b.String()) })
	return refs
}

func first(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}

func firstInt(v ...int) int {
	for _, i := range v {
		if i != 0 {
			return i
		}
	}
	return 0
}

// Text writes the plan as text: one block per step, its rendered script
// included. The golden files are this text.
func (p Plan) Text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "# plan of archetype %q\n", p.Archetype)
	for _, ph := range p.Phases {
		fmt.Fprintf(&b, "\n## phase %s (%d steps)\n", ph.Phase, len(ph.Steps))
		for i, s := range ph.Steps {
			fmt.Fprintf(&b, "\n### %s %d: %s\n", ph.Phase, i+1, s.Name)
			fmt.Fprintf(&b, "owner: %s", s.Owner)
			if s.Source != "" {
				fmt.Fprintf(&b, " (%s)", s.Source)
			}
			b.WriteString("\n")
			if s.Builtin != "" {
				fmt.Fprintf(&b, "builtin: %s, brought by %s\n", s.Builtin, s.Feature)
				if s.Kind != "" {
					fmt.Fprintf(&b, "kind: %s\n", s.Kind)
				}
				if s.Always {
					b.WriteString("always: true\n")
				}
				continue
			}
			fmt.Fprintf(&b, "runs on: %s\nimage: %s\nuser: %s\ntimeout: %ds\n", s.Worktrees(), s.Image, s.User, s.TimeoutSeconds)
			fmt.Fprintf(&b, "lease: %d MB, limit %d MB\n", s.MemoryMB, s.LimitMB)
			if len(s.Key) > 0 {
				fmt.Fprintf(&b, "key: %s\n", strings.Join(s.Key, ", "))
			}
			if s.Buildkit {
				b.WriteString("buildkit: true\n")
			}
			if s.OutputDir != "" {
				fmt.Fprintf(&b, "output: %s\n", s.OutputDir)
			}
			if s.ScriptFile != "" {
				fmt.Fprintf(&b, "script: %s\n", s.ScriptFile)
				continue
			}
			b.WriteString("script:\n")
			for _, line := range strings.Split(strings.TrimSuffix(s.Script, "\n"), "\n") {
				if line == "" {
					b.WriteString("\n")
				} else {
					b.WriteString("  " + line + "\n")
				}
			}
		}
	}
	return b.String()
}
