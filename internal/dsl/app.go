package dsl

import (
	_ "embed"
	"path"
	"slices"
)

// The image of an app without a Dockerfile (qits-5522). `build and test`
// makes the app in the fold; the release copies it into the platform's
// Dockerfile, so the image build installs and builds nothing.

// AppArchetype is the archetype whose image the platform can make.
const AppArchetype = "app"

const (
	// AppKeepStep keeps the fold's finished app beside its worktree.
	AppKeepStep = "keep app bundle"
	// AppBundleStep puts the app, the Dockerfile and the source maps into
	// the release's worktree.
	AppBundleStep = "app bundle"
	// AppImageDir is the worktree directory it puts the first two in, the
	// image build's DockerfileDir.
	AppImageDir = ".qits-app"
	// AppFoldEnv tells AppBundleStep the fold whose app the release may
	// ship: the release commit changes only the version since.
	AppFoldEnv = "QITS_APP_FOLD"
	// AppBundleMB is the memory AppBundleStep declares: it builds the app
	// where the fold's cannot be taken, and that is what an app's `build
	// and test` declares.
	AppBundleMB = 6000
)

// AppDockerfile is the Dockerfile the platform gives an app.
//
//go:embed app/Dockerfile
var AppDockerfile []byte

// AppVersionFiles are the files a release commit may change while the
// fold's app stays the release's: their only change is the version.
var AppVersionFiles = []string{"package.json", "package-lock.json"}

// AppImageProvided says whether the platform makes the image of a
// repository whose release.yml is release: an app that declares an image and
// names no Dockerfile or stage of its own for it. The caller knows whether
// the repository has a Dockerfile in one of AppDockerfiles; it has none then.
func AppImageProvided(release []byte) (bool, error) {
	facts, err := ReadRelease(release)
	if err != nil || facts.Archetype != AppArchetype {
		return false, err
	}
	images, err := ReadImages(release)
	if err != nil || len(images) == 0 {
		return false, err
	}
	own := slices.ContainsFunc(images, func(d ImageDecl) bool {
		return d.Build != nil && (d.Build.Dockerfile != "" || d.Build.Target != "" || d.Build.SbomTarget != "" || len(d.Build.Check) > 0)
	})
	return !own, nil
}

// AppDockerfiles are where an app keeps a Dockerfile of its own.
var AppDockerfiles = []string{"Dockerfile", "docker/Dockerfile"}

// WithAppImage is an app's plan when the platform makes its image: the fold
// keeps what `build and test` made, and the release's `app bundle` replaces
// the archetype's `publish image` and the `export sourcemaps` build. A
// publish step the repository declares itself stays.
func WithAppImage(p Plan) Plan {
	out := p
	out.AppImage = true
	out.Phases = make([]PlanPhase, len(p.Phases))
	for i, ph := range p.Phases {
		out.Phases[i] = ph
		switch ph.Phase {
		case Build:
			steps := slices.Clone(ph.Steps)
			at := slices.IndexFunc(steps, func(s PlanStep) bool { return s.Name == ReportsStep && s.Owner == OwnerPlatform })
			if j := slices.IndexFunc(steps, func(s PlanStep) bool { return s.Name == BuildAndTestStep }); j >= 0 {
				at = j + 1
			}
			out.Phases[i].Steps = slices.Insert(steps, max(at, 0), platformFileStep(Build, AppKeepStep, "app-keep.sh", checkTimeout))
		case Publish:
			var steps []PlanStep
			maps := false
			for _, s := range ph.Steps {
				if s.Owner == OwnerPlatform && s.Name == ExportSourcemapsStep {
					maps = true
					continue
				}
				if s.Owner == OwnerArchetype && s.Buildkit {
					continue
				}
				steps = append(steps, s)
			}
			b := platformFileStep(Publish, AppBundleStep, "app-bundle.sh", 1800)
			b.MemoryMB, b.LimitMB = AppBundleMB, AppBundleMB
			if maps {
				b.Script = "export QITS_APP_SOURCEMAPS=1\n" + b.Script
				b.Makes = sourcemapsMade
			}
			b.Script += "cat > " + path.Join(AppImageDir, "Dockerfile") + " <<'QITS_DOCKERFILE'\n" + string(AppDockerfile) + "QITS_DOCKERFILE\n"
			// After the repository's own steps, before the platform's.
			at := slices.IndexFunc(steps, func(s PlanStep) bool { return s.Owner == OwnerPlatform })
			out.Phases[i].Steps = slices.Insert(steps, max(at, 0), b)
		}
	}
	return out
}
