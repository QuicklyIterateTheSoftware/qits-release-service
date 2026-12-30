// Package dsl is the release DSL of qits-release (feature qits-3373): the
// phases of a release, the steps in each, and the memory each build step
// leases. docs/release-dsl.md describes the format.
//
// An archetype (package archetypes) and a repository's
// .config/qits/release-steps.yml are parsed here, and Compose turns the two
// into a Plan: every step of every phase, in order, with its image, user,
// timeout, lease and memory resolved. Nothing here runs a step.
package dsl

import (
	"path"
	"strings"
)

// Phase is one part of a release. The phases run in the order of Phases.
type Phase string

// The phases.
const (
	// Checkout makes and moves the worktrees. No memory lease.
	Checkout Phase = "checkout"
	// Dependencies fetches what a build needs (pnpm, Maven, Go modules).
	// No memory lease. A step runs again only when its key changes.
	Dependencies Phase = "dependencies"
	// Build is QA: compile, test, reports. It runs on the fold and leases
	// the memory each step declares.
	Build Phase = "build"
	// Publish runs after the tag, on the fold at the tag. It leases memory
	// like Build.
	Publish Phase = "publish"
	// Automation runs an automation kind in its own worktree (feature
	// qits-3378). It is the platform's: no file declares it, so it is in
	// no Phases. Its run step leases the memory its kind declares.
	Automation Phase = "automation"
)

// Phases is every phase, in the order they run.
var Phases = []Phase{Checkout, Dependencies, Build, Publish}

// Leased says whether a phase's steps lease memory. Checkout and
// Dependencies steps run with a 0-MB lease under FixedLimitMB, unless one
// declares memory:.
func (p Phase) Leased() bool { return p == Build || p == Publish || p == Automation }

func (p Phase) valid() bool {
	for _, q := range Phases {
		if p == q {
			return true
		}
	}
	return false
}

// Limits of the DSL.
const (
	// FixedLimitMB is the memory limit of a checkout or dependency step. It
	// leases no memory.
	FixedLimitMB = 1000
	// MaxMemoryMB is the most memory one step may declare.
	MaxMemoryMB = 64000
	// DefaultTimeoutSeconds is a step's timeout when nothing declares one.
	DefaultTimeoutSeconds = 1800
	// MaxTimeoutSeconds is the longest timeout a step may declare.
	MaxTimeoutSeconds = 7200
	// ImagePrefix starts every step image: the runner admits no other.
	ImagePrefix = "qits/build-images/"
	// DefaultImage is the image of a step when nothing names one. It holds
	// every tool the archetypes use (qits-build-images-oci, ci-slot).
	DefaultImage = ImagePrefix + "ci-slot:latest"
	// DefaultUser is the user of a step when nothing names one: the
	// non-root user of DefaultImage.
	DefaultUser = "build"
)

// The kinds of output a build step may check (check-outputs:). The check
// regenerates the output and fails when the committed one is stale.
var OutputKinds = []string{"entity-diagram", "screenshot-baselines", "cli-tapes", "pacts-go"}

// Step is one step as a file declares it.
type Step struct {
	// Name is unique within its phase. It is how an override names it.
	Name string
	// Image is under ImagePrefix. Empty: the file's default.
	Image string
	// User runs the script; never root. Empty: the file's default.
	User string
	// TimeoutSeconds; 0: the file's default.
	TimeoutSeconds int
	// MemoryMB is the lease of a build or publish step. Required there,
	// refused on checkout and dependency steps.
	MemoryMB int
	// Key names the lockfiles of a dependency step (globs, ** for any
	// depth). The step runs again only when their content changes.
	// Required on a dependency step, refused elsewhere.
	Key []string
	// Buildkit: the step builds images through BuildKit, so it needs
	// BUILDKIT_HOST and the run's credential as files. Build and publish
	// steps only.
	Buildkit bool
	// CheckOutputs names outputs checked after the step (OutputKinds).
	// Build steps only.
	CheckOutputs []string
	// Script is a shell script, run in the worktree. Its exit code is the
	// verdict.
	Script string
	// Before and After place a new step of an override file. At most one.
	Before, After string
	// Requires (requires:, an archetype's steps only, qits-4188) names the
	// capabilities release.yml's requires: must list for the step to be in
	// the plan at all (the android-app emulator tests need kvm). Empty: the
	// step is always in it.
	Requires []string
	// OnlyWhenDeclared (only-when-declared:, an archetype's steps only,
	// qits-5801): the step is in the plan only when release.yml declares an
	// artifact of a type its Makes names.
	OnlyWhenDeclared bool
	// Makes (makes:, an archetype's publish steps only, qits-5801) says which
	// of the files the release stages the step leaves in the worktree.
	Makes []Makes
	// Writes (writes:, a repository's publish steps only, qits-5801) are the
	// files and directories the step leaves for the release to stage. A
	// release's version is written VersionMark.
	Writes []string
}

// VersionMark stands for the release's version in a path of writes:, which is
// not known before the release.
const VersionMark = "<version>"

// MakesDeclared is a Makes' File or Sbom that is written where release.yml's
// artifact says.
const MakesDeclared = "declared"

// Makes is what a step makes of the artifacts of one type.
type Makes struct {
	// Type is the artifact's type in release.yml.
	Type string
	// File is the artifact's file or directory: MakesDeclared where the
	// release stages it from, or the one path the step writes, a directory
	// with all that is in it; "" for none.
	File string
	// Sbom is its SBOM: MakesDeclared, or a path in which {path} stands for
	// the artifact's path; "" for none.
	Sbom string
}

// SbomPath is where a step writes the SBOM of an artifact at dir whose
// release.yml declares it at declared; "" when it writes none.
func (m Makes) SbomPath(dir, declared string) string {
	if m.Sbom == MakesDeclared {
		return declared
	}
	if m.Sbom == "" {
		return ""
	}
	return path.Clean(strings.ReplaceAll(m.Sbom, "{path}", dir))
}

// Defaults are a file's step defaults.
type Defaults struct {
	Image          string
	User           string
	TimeoutSeconds int
}

// Archetype is a release recipe: the steps of each phase.
type Archetype struct {
	// Name is the archetype's name, as release.yml's archetype: names it.
	Name string
	// Source names the file, for messages.
	Source   string
	Defaults Defaults
	Steps    map[Phase][]Step
	// MemoryProbe (memory-probe:) is whether a step of the archetype probes
	// downward for its memory by default (qits-4007): a step whose peak
	// tracks its limit asks for less now and then, to learn whether it
	// fits. A repository's release.yml says otherwise with memory: {probe:}.
	MemoryProbe bool
}

// StepRef names a step: <phase>/<name>.
type StepRef struct {
	Phase Phase
	Name  string
}

func (r StepRef) String() string { return string(r.Phase) + "/" + r.Name }

// Overrides is a repository's .config/qits/release-steps.yml: memory per
// step, and steps that replace an archetype's (same name) or are added.
type Overrides struct {
	Source string
	// Memory sets the memory of a build or publish step, in MB.
	Memory map[StepRef]int
	// Steps per phase, never Checkout's. A step named like one of the
	// archetype's replaces it; any other is added.
	Steps map[Phase][]Step
}

// OverridesPath is where a repository keeps its overrides. It is not
// release.yml: qits-ci refuses an unknown top-level key there.
const OverridesPath = ".config/qits/release-steps.yml"
