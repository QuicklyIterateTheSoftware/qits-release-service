package automations

import (
	"embed"
	"strings"

	"qits.wohlben.eu/qits-release-service/internal/dsl"
)

// The automation kinds (feature qits-3378): what Java's qits-maintenance
// runs as release-request automations in qits-ci, each as steps of the
// request's standing checkout in its own worktree. A kind's run script is
// Java's kind file's script, verbatim (scripts/<kind>.sh, from qits-ci's
// platform-pipelines/automations/<kind>.yml), run as the step's script
// under the same `set -eu`; its commit is made by the publish step from
// its paths alone, with Java's author and subject.

// Stage orders the kinds: a derived kind waits until every source kind of
// the fold is fresh (Java AutomationStage).
type Stage string

// The stages.
const (
	StageSource  Stage = "SOURCE"
	StageDerived Stage = "DERIVED"
)

// The approval roles an automation's output needs, as the requirement's
// admits read them.
const (
	admitAgent  = "agent"
	admitPerson = "person"
)

// Kind is one automation kind.
type Kind struct {
	Name  string
	Label string
	Stage Stage
	// Paths are what it commits: the allowlist (Java commitPaths). The
	// entity map's path is read from release.yml instead (EntityPaths).
	Paths []string
	// Inputs are the paths whose change makes it run again; nil: only a
	// change outside every kind's output does (Java's carry-over rule).
	Inputs []string
	// CheckedByQA: a build step may check it (check-outputs); then it is
	// DEFERRED and runs only when asked, unless RunsWhenChecked. An ask holds
	// at the request's later folds until a run fails (qits-4155).
	CheckedByQA bool
	// RunsWhenChecked: QA's check does not defer it; it still runs at every
	// fold it is owed, so its output is committed before QA checks it
	// (pacts-go: a library bump's re-recorded pacts, qits-3737;
	// screenshot-baselines: any change of a page, qits-5211. Deferred, two
	// changed pages shipped with their old references, qlana-rr-141).
	RunsWhenChecked bool
	// SeedsStore: while this platform has published no release of a repository
	// whose release fetches its baselines, the kind's publish step is told to
	// upload every rendered file the store lacks, not the changed ones alone
	// (Rules.AllBaselines, qits-4843): a new platform's store has none of them,
	// and the release ends on the first one missing.
	SeedsStore bool
	// Admits are the approval roles its changed output needs; none: no
	// approval.
	Admits []string
	// The run step: its memory lease, timeout, image and user. No script:
	// no run step (the service computes the output, estate-pins).
	MemoryMB       int
	TimeoutSeconds int
	Image          string
	User           string
	Script         string
	// Bump: its commit is a bump(<item>): N dependencies.
	Bump bool
	// RunEnv: its run step is told Rules.Run.
	RunEnv bool
	// Buildkit: its run step builds through BuildKit. No release lease
	// carries a builder, and the run step gets no credential, so the step
	// is OWED, never run: the kind reads as owed to the platform until a
	// person waives the fold's automations.
	Buildkit bool
	// TapesKit: before running the kind's script, a platform-owned IMAGE_BUILD
	// step builds docker/Dockerfile target `tapes-kit` into `.qits-tapes-kit`
	// so tapes/prepare.sh plays the tapes via QITS_TAPES_KIT without needing
	// BuildKit inside the automation step container (qits-3750).
	TapesKit bool
	// Background: its run step takes the CPU last (Prioritised). The kinds of
	// a stage run at once in the request's one container, and the browser
	// tests of screenshot-baselines have short time limits (qits-5541).
	Background bool
}

// OwedBuildkit is a Failure's Reason when the run step was owed a BuildKit
// builder rather than failed (qits-3750): the step never ran.
const OwedBuildkit = "BUILDKIT"

//go:embed scripts/*.sh
var scripts embed.FS

func script(kind string) string {
	b, err := scripts.ReadFile("scripts/" + kind + ".sh")
	if err != nil {
		panic(err)
	}
	return string(b)
}

// sourceInputs are what Java's entity kinds read.
var sourceInputs = []string{"**/*.java", "**/pom.xml", "**/*.sql", "**/sqlc.yaml", "**/*.go"}

// goldenInputs are what a recording run reads: its manifests and sources.
var goldenInputs = []string{"**/pom.xml", "**/package.json", "**/package-lock.json", "**/pnpm-lock.yaml",
	"**/*.java", "**/*.ts", "**/*.js", "**/*.mjs", "**/*.json", "**/*.go"}

// generatedAPI is where openapigen writes; it is the same in every repository.
const generatedAPI = "internal/apigen/"

// Kinds are every kind, source kinds first, in Java's order.
var Kinds = []Kind{
	{
		// The service reads the siblings' releases and sets the gitlinks; no
		// step runs repository code, so no memory.
		Name: "estate-pins", Label: "Estate pins", Stage: StageSource, Inputs: []string{".gitmodules"}, Bump: true,
	},
	{
		Name: "dependency-bump", Label: "Dependency bump", Stage: StageSource,
		Paths: []string{"**/pom.xml", "**/package.json", "**/package-lock.json", "**/pnpm-lock.yaml", "**/Dockerfile",
			"**/Dockerfile.*", "**/*.Dockerfile", "**/go.mod", "**/go.sum", "**/gradle/libs.versions.toml"},
		Inputs: []string{"**/pom.xml", "**/package.json", "**/package-lock.json", "**/pnpm-lock.yaml", "**/Dockerfile",
			"**/Dockerfile.*", "**/*.Dockerfile", "**/go.mod", "**/go.sum", "**/gradle/libs.versions.toml", ".gitmodules",
			".config/qits/maintenance.yml", ".config/qits/repository.yml"},
		// npm install --package-lock-only and go mod tidy: a light install.
		// The run only edits manifests and lockfiles; the service resolves
		// what Java's script resolved with a token (bump.go) and tells the
		// run through its environment (RunEnv).
		MemoryMB: 2000, TimeoutSeconds: 1800, Bump: true, RunEnv: true, Script: script("dependency-bump"),
	},
	{
		// qits-3831: the memory limit qits-maintenance decides, written to the
		// `memory:` line of the file that declares the application. Like the
		// estate pins, no step runs repository code: the service reads the
		// decision at the run's start (memlimit.go) and the publish step edits
		// the fold's blobs. It applies only to a request asked for it
		// (regenerate), and runs again at each fold of that request.
		Name: MemoryLimitKind, Label: "Memory limit", Stage: StageSource,
		Paths: []string{DeploymentsPath, ".config/qits/deployments.*.yml"},
	},
	{
		Name: "screenshot-baselines", Label: "Screenshot baselines", Stage: StageDerived,
		Paths: []string{"**/__screenshots__/**", "**/testing/browser/renderer.txt", "**/testing/browser/routes.json",
			"**/testing/browser/freezes/**"},
		CheckedByQA: true, RunsWhenChecked: true, SeedsStore: true, Admits: []string{admitAgent, admitPerson},
		// npm ci and a headless browser rendering every spec.
		MemoryMB: 6000, TimeoutSeconds: 1800, RunEnv: true, Script: script("screenshot-baselines"),
	},
	{
		Name: "cli-tapes", Label: "CLI tapes", Stage: StageDerived, Paths: []string{"tapes/golden/**", "tapes/recordings/**", ".baselines/tapes/recordings/**"},
		CheckedByQA: true, Admits: []string{admitAgent, admitPerson},
		// A platform-owned IMAGE_BUILD step (`build cli-tapes`) exports docker/Dockerfile's
		// `tapes-kit` target into `.qits-tapes-kit` first (qits-3750), and then `run cli-tapes`
		// plays the VHS tapes inside DefaultImage (ci-slot, which carries vhs, ttyd, ffmpeg,
		// chromium and java) via QITS_TAPES_KIT with no BuildKit access required.
		MemoryMB: 6000, TimeoutSeconds: 3600, TapesKit: true, Script: script("cli-tapes"),
	},
	{
		Name: "entity-diagram", Label: "Entity diagram", Stage: StageDerived, Paths: []string{"docs/database/**"},
		Inputs: sourceInputs, CheckedByQA: true, Admits: []string{admitAgent, admitPerson},
		// One go test run.
		MemoryMB: 3000, TimeoutSeconds: 1800, Script: script("entity-diagram"),
	},
	{
		Name: "entity-exposure", Label: "Entity exposure", Stage: StageDerived,
		Inputs: append(append([]string{}, sourceInputs...), dsl.ReleasePath), Admits: []string{admitAgent, admitPerson},
		// One test run: EntityExposureTest or TestEntityExposure.
		MemoryMB: 3000, TimeoutSeconds: 1800, User: dsl.DefaultUser, Script: script("entity-exposure"),
	},
	{
		Name: "golden-recordings-maven", Label: "Golden recordings (maven)", Stage: StageDerived, Paths: []string{"pacts/*.json"},
		Inputs: goldenInputs,
		// The service's whole surefire suite, Quarkus tests included.
		MemoryMB: 6000, TimeoutSeconds: 2400, User: dsl.DefaultUser, Script: script("golden-recordings-maven"),
	},
	{
		Name: "golden-recordings-npm", Label: "Golden recordings (npm)", Stage: StageDerived, Paths: []string{"pacts/*.json"},
		Inputs: goldenInputs,
		// npm ci and the jsdom unit tests (qits-landing-app OOMs at 2500 MB).
		// Beside screenshot-baselines, which takes about three times as long.
		MemoryMB: 5000, TimeoutSeconds: 1800, Background: true, Script: script("golden-recordings-npm"),
	},
	{
		// A Go consumer's own pacts (qits-3737): TestOwnPacts of every package
		// that declares it, in update mode. A library bump changes go.mod and
		// go.sum alone, and the recordings carry the library's version, so
		// those are its inputs too. go-service's QA checks it, yet it is not
		// deferred: its run is what commits a bump's re-recorded pacts, and
		// no approval, as golden-recordings'.
		Name: "pacts-go", Label: "Pacts (go)", Stage: StageDerived, Paths: []string{"pacts/*.json"},
		Inputs:      []string{"**/go.mod", "**/go.sum", "**/*.go", dsl.ReleasePath},
		CheckedByQA: true, RunsWhenChecked: true,
		// One go test per package that declares TestOwnPacts, cgo on.
		MemoryMB: 3000, TimeoutSeconds: 1800, User: dsl.DefaultUser, Script: script("pacts-go"),
	},
	{
		// A Go service's API, generated from its document (qits-4859). go.mod
		// and go.sum are inputs, as they name the generator's version. No
		// approval: the document it follows is what a person reviews. go-service's
		// QA runs openapigen check, which finds stale code too.
		Name: "openapigen", Label: "OpenAPI code", Stage: StageDerived, Paths: []string{generatedAPI + "openapi.gen.go"},
		Inputs: []string{"docs/openapi.yml", "go.mod", "go.sum"},
		// One go run of a small program; none of the repository's code.
		MemoryMB: 2000, TimeoutSeconds: 600, Script: script("openapigen"),
	},
}

// KindOf finds a kind by name.
func KindOf(name string) (Kind, bool) {
	for _, k := range Kinds {
		if k.Name == name {
			return k, true
		}
	}
	return Kind{}, false
}

// DefaultEntitiesPath is where the entity map is when release.yml names no
// other (Java contracts.entities).
const DefaultEntitiesPath = "docs/entities.json"

// The steps of a kind, in the automation phase.
const (
	buildPrefix   = "build "
	runPrefix     = "run "
	publishPrefix = "publish "
)

// BuildStep, RunStep and PublishStep name a kind's steps.
func BuildStep(kind string) string   { return buildPrefix + kind }
func RunStep(kind string) string     { return runPrefix + kind }
func PublishStep(kind string) string { return publishPrefix + kind }

// KindOfStep is the kind a step of the automation phase belongs to.
func KindOfStep(name string) (kind string, publish bool) {
	if k, ok := strings.CutPrefix(name, publishPrefix); ok {
		return k, true
	}
	if k, ok := strings.CutPrefix(name, buildPrefix); ok {
		return k, false
	}
	return strings.TrimPrefix(name, runPrefix), false
}

// Steps are a kind's steps: an optional platform-owned BuildKit pre-step
// (e.g. cli-tapes' tapes-kit export), its run (the repository's code, no
// token, the kind's memory) when it has one, then the publish step (the
// platform's, this service's binary in toolsImage, 0 MB, the only one with
// a token).
func Steps(k Kind, toolsImage string) []dsl.PlanStep {
	var steps []dsl.PlanStep
	if k.TapesKit {
		// The tapes kit holds the CLI built by GraalVM native-image (-Xmx4g), with
		// buildkitd and Maven in the same container: a native-image build's memory
		// (qits-4208). At 4000 MB the kernel killed an uncached build (qplam-rr-61).
		steps = append(steps, dsl.PlanStep{
			Phase: dsl.Automation, Name: BuildStep(k.Name), Owner: dsl.OwnerPlatform,
			Image: dsl.DefaultImage, User: dsl.DefaultUser,
			TimeoutSeconds: 5400, MemoryMB: dsl.NativeImageBuildMB, LimitMB: dsl.NativeImageBuildMB, Buildkit: true,
		})
	}
	if k.Script != "" {
		image, user := k.Image, k.User
		if image == "" {
			image = dsl.DefaultImage
		}
		if user == "" {
			user = dsl.DefaultUser
		}
		steps = append(steps, dsl.PlanStep{
			Phase: dsl.Automation, Name: RunStep(k.Name), Owner: dsl.OwnerPlatform, Image: image, User: user,
			TimeoutSeconds: k.TimeoutSeconds, MemoryMB: k.MemoryMB, LimitMB: k.MemoryMB, Buildkit: k.Buildkit,
			Script: k.Script,
		})
	}
	steps = append(steps, dsl.PlanStep{
		Phase: dsl.Automation, Name: PublishStep(k.Name), Owner: dsl.OwnerPlatform, Image: toolsImage, User: dsl.DefaultUser,
		TimeoutSeconds: 600, LimitMB: dsl.FixedLimitMB, Script: dsl.ToolExec + PublishCommand + "\n",
	})
	return steps
}

// backgroundPriority lowers the CPU priority of the step's shell, and so of
// all it starts. It holds within the container only: a core that nothing else
// there wants is still the step's, and against other containers nothing
// changes. 10, not 19: this suite has time limits too, and at 10 a process
// keeps about a tenth of a core that one other process wants. A step is never
// failed for its priority.
const backgroundPriority = `renice -n 10 -p $$ >/dev/null || echo "qits-release: this step runs at the normal CPU priority" >&2
`

// Prioritised is the step as a container runs it: the run step of a
// Background kind with its CPU priority lowered. It is no part of the planned
// step: the plan's digest would change with it, and two versions of this
// service beside each other would each plan the other's steps again.
func Prioritised(step dsl.PlanStep) dsl.PlanStep {
	if step.Phase != dsl.Automation || step.Owner != dsl.OwnerPlatform {
		return step
	}
	kind, isRun := strings.CutPrefix(step.Name, runPrefix)
	if k, ok := KindOf(kind); isRun && ok && k.Background {
		step.Script = backgroundPriority + step.Script
	}
	return step
}

// ReleaseCommitStepName is the release commit step's name (qits-3545).
const ReleaseCommitStepName = "release commit"

// ReleaseCommitStep is the one step of a release commit worktree: the
// release commit made in the request's object store and pushed from there,
// in the checkout phase, so it runs in the preparer and as the one step
// that writes the store at a time.
func ReleaseCommitStep(toolsImage string) dsl.PlanStep {
	return dsl.PlanStep{
		Phase: dsl.Checkout, Name: ReleaseCommitStepName, Owner: dsl.OwnerPlatform, Image: toolsImage, User: dsl.DefaultUser,
		TimeoutSeconds: 600, LimitMB: dsl.FixedLimitMB, Script: dsl.ToolExec + ReleaseCommitCommand + "\n",
	}
}
