package dsl

import (
	"embed"
	"slices"
	"strings"
)

// The platform's steps. qits-ci wrapped every step in a prelude and a
// postlude (CiReleaseComposer). Here each duty of those is a step of its
// own that Compose adds, or a builtin: a duty qits-release does itself,
// with no container, which a later feature brings. docs/release-dsl.md
// lists every duty and where it went.

//go:embed platform/*.sh
var platformScripts embed.FS

func platformScript(name string) string {
	b, err := platformScripts.ReadFile("platform/" + name)
	if err != nil {
		panic("dsl: the platform script " + name + " is not embedded")
	}
	return string(b)
}

// The builtins: duties qits-release does itself. Each names the feature
// that brings it; until then a runner of the plan skips it and says so.
const (
	// BuiltinConsistency refuses a fold whose release.yml and
	// deployments.yml name another application (qits-1400).
	BuiltinConsistency = "check-consistency"
	// BuiltinPactParity refuses a fold whose pacts drift from its mirror's
	// (qits-2465).
	BuiltinPactParity = "check-pact-parity"
	// BuiltinCheckOutputs runs an output kind's generator and fails when
	// the committed output is stale (qits-1179). Kind is in the step name.
	BuiltinCheckOutputs = "check-outputs"
	// BuiltinReports submits the fold's .qits-reports/ (tests, coverage,
	// pact verification, uncovered operations, stale outputs) whatever the
	// build's verdict (qits-754).
	BuiltinReports = "submit-reports"
	// BuiltinPublishArtifacts uploads every maven, npm and go entry of
	// release.yml's artifacts:, in link: order, if-changed groups together
	// (qits-620).
	BuiltinPublishArtifacts = "publish-artifacts"
	// BuiltinPublishContracts packs and publishes the contracts: packages,
	// the contract docs, and the @routes site after pulling .baselines/
	// (qits-620, qits-1948, qits-3013).
	BuiltinPublishContracts = "publish-contracts"
	// BuiltinPublishDocs publishes the @sourcemaps site and every @apidocs
	// document (qits-2765, qits-620).
	BuiltinPublishDocs = "publish-docs"
	// BuiltinPublishChangelog publishes the release's changelog (qits-893).
	BuiltinPublishChangelog = "publish-changelog"
	// BuiltinSubmitSboms submits every declared SBOM the worktree holds
	// (qits-621).
	BuiltinSubmitSboms = "submit-sboms"
	// BuiltinCheckSboms fails when a declared SBOM did not arrive (qits-621).
	BuiltinCheckSboms = "check-sboms"
	// BuiltinAnnounce announces the release's artifacts (SoftwareRelease)
	// once the publish is green.
	BuiltinAnnounce = "announce-release"
)

const (
	featureBuild   = "qits-3377"
	featureAuto    = "qits-3378"
	featureRelease = "qits-3379"
)

// CoverageArchetypes are the archetypes whose build ends with the
// golden-master coverage check (qits-1940).
var CoverageArchetypes = []string{"java-service", "go-service"}

const (
	checkTimeout    = 300
	checkoutTimeout = 900
)

func platformStep(phase Phase, name, script string, timeout int) PlanStep {
	return PlanStep{
		Phase: phase, Name: name, Owner: OwnerPlatform, Image: DefaultImage, User: DefaultUser,
		TimeoutSeconds: timeout, LimitMB: FixedLimitMB, Script: script,
	}
}

// platformFileStep is a platform step whose script is an embedded file.
func platformFileStep(phase Phase, name, file string, timeout int) PlanStep {
	s := platformStep(phase, name, platformScript(file), timeout)
	s.ScriptFile = "platform/" + file
	return s
}

func builtin(phase Phase, name, kind, feature string) PlanStep {
	return PlanStep{Phase: phase, Name: name, Owner: OwnerPlatform, Builtin: kind, Feature: feature}
}

// originChecks are qits-ci's prelude checks, as steps: npm lockfiles name
// only the platform's registries (qits-731), migration versions are unique
// and, at a tag, newer than main's (qits-1669), Go modules build from
// GOPROXY with checksums (qits-3101). They run after the checkout steps,
// so they see the submodules too.
func originChecks(phase Phase) []PlanStep {
	return []PlanStep{
		platformFileStep(phase, "check lockfile origins", "lockfile-origins.sh", checkTimeout),
		platformFileStep(phase, "check migration versions", "migration-versions.sh", checkTimeout),
		platformFileStep(phase, "check go module origins", "go-origins.sh", checkTimeout),
	}
}

// coverageStep is the golden-master coverage check (qits-1940): every
// operation of docs/openapi.yml has a golden master. It writes the
// uncovered operations to .qits-reports/, where the reports find them.
func coverageStep(in Inputs) PlanStep {
	var b strings.Builder
	b.WriteString("# qits-release: every operation in docs/openapi.yml has a golden master (qits-1940).\n")
	b.WriteString("uncovered=.qits-reports/uncovered-operations.tsv\n")
	b.WriteString("mkdir -p .qits-reports\n")
	b.WriteString("rm -f \"$uncovered\"\n")
	args := ""
	if !in.GoldenMasters {
		args = " --no-golden-masters"
		b.WriteString("if [ ! -f docs/openapi.yml ]; then\n")
		b.WriteString("  echo \"qits-release: golden-master coverage not applicable: no golden masters declared and no exported OpenAPI at docs/openapi.yml\" >&2\n")
		b.WriteString("  exit 0\n")
		b.WriteString("fi\n")
	} else if from := strings.TrimRight(in.GoldenMastersFrom, "/"); from != "" && from != "golden-masters" {
		args = " --index " + shellQuote(from+"/index.json")
	}
	b.WriteString("echo \"qits-release: checking golden-master coverage\" >&2\n")
	b.WriteString("coverage_exit=0\n")
	b.WriteString("qits contracts coverage --out \"$uncovered\"" + args + " || coverage_exit=$?\n")
	if !in.CoverageGate {
		b.WriteString("if [ \"$coverage_exit\" -ne 0 ]; then\n")
		b.WriteString("  echo \"qits-release: golden-master coverage is report-only (exit $coverage_exit); the verdict is unchanged\" >&2\n")
		b.WriteString("fi\n")
		b.WriteString("exit 0\n")
	} else {
		b.WriteString("case \"$coverage_exit\" in\n")
		b.WriteString("  0) exit 0 ;;\n")
		b.WriteString("  3) why=\"some operations have no golden master (the uncovered: lines above)\" ;;\n")
		b.WriteString("  1) why=\"the exported OpenAPI or the golden-master index is missing or malformed\" ;;\n")
		b.WriteString("  2) why=\"the pinned qits CLI lacks 'qits contracts coverage'\" ;;\n")
		b.WriteString("  *) why=\"the check could not run (exit $coverage_exit)\" ;;\n")
		b.WriteString("esac\n")
		b.WriteString("echo \"qits-release: golden-master coverage failed: $why\" >&2\n")
		b.WriteString("exit 1\n")
	}
	s := platformStep(Build, "check golden-master coverage", b.String(), checkTimeout)
	s.QitsCli = true
	return s
}

// wrap adds the platform's steps around the declared steps of a phase.
func wrap(phase Phase, declared []PlanStep, archetype string, in Inputs, needCli bool) []PlanStep {
	var out []PlanStep
	switch phase {
	case Checkout:
		out = append(out, platformFileStep(Checkout, "checkout", "checkout.sh", checkoutTimeout))
		out = append(out, declared...)
		out = append(out, originChecks(Checkout)...)
	case Dependencies:
		if needCli {
			out = append(out, platformFileStep(Dependencies, "fetch the qits CLI", "qits-cli.sh", checkTimeout))
		}
		out = append(out, declared...)
	case Build:
		out = append(out,
			builtin(Build, "check application consistency", BuiltinConsistency, featureBuild),
			builtin(Build, "check pact parity", BuiltinPactParity, featureBuild))
		for _, s := range declared {
			out = append(out, s)
			for _, kind := range s.CheckOutputs {
				c := builtin(Build, "check "+kind, BuiltinCheckOutputs, featureAuto)
				c.Kind = kind
				out = append(out, c)
			}
		}
		if slices.Contains(CoverageArchetypes, archetype) {
			out = append(out, coverageStep(in))
		}
		reports := builtin(Build, "submit reports", BuiltinReports, featureBuild)
		reports.Always = true
		out = append(out, reports)
	case Publish:
		out = append(out, platformFileStep(Publish, "checkout the tag", "checkout-tag.sh", checkoutTimeout))
		out = append(out, originChecks(Publish)...)
		out = append(out, declared...)
		out = append(out,
			builtin(Publish, "publish artifacts", BuiltinPublishArtifacts, featureRelease),
			builtin(Publish, "publish contracts", BuiltinPublishContracts, featureRelease),
			builtin(Publish, "publish docs", BuiltinPublishDocs, featureRelease),
			builtin(Publish, "publish changelog", BuiltinPublishChangelog, featureRelease),
			builtin(Publish, "submit SBOMs", BuiltinSubmitSboms, featureRelease),
			builtin(Publish, "check SBOMs", BuiltinCheckSboms, featureRelease),
			builtin(Publish, "announce the release", BuiltinAnnounce, featureRelease))
	}
	return out
}

// Render is the shell text a container runs for a step (the runner's
// QITS_RELEASE_STEP): the platform's prologue, then the step's script. A
// builtin has none.
func Render(s PlanStep) string {
	if s.Builtin != "" {
		return ""
	}
	var b strings.Builder
	b.WriteString("set -eu\n")
	b.WriteString("# --- qits-release prologue: " + string(s.Phase) + "/" + s.Name + " ---\n")
	b.WriteString(": \"${QITS_DOMAIN:?this step was told no QITS_DOMAIN, so it has no platform address}\"\n")
	b.WriteString(": \"${QITS_WORKTREE:?this step was told no QITS_WORKTREE}\"\n")
	for _, v := range StoreEnv {
		b.WriteString("export " + v.Name + "=\"" + v.Value + "\"\n")
	}
	b.WriteString("mkdir -p \"$HOME\" " + CacheDir + "/m2/repository " + CacheDir + "/npm " + CacheDir + "/pnpm " + CacheDir + "/go/mod " + CacheDir + "/go/build " + StateDir + "\n")
	// git authenticates with the step's own bearer, for every git call of
	// the step: the checkout, a submodule, a tag fetch.
	b.WriteString("(\n  umask 077\n  printf '%s\\n' '#!/bin/sh' '[ \"$1\" = get ] || exit 0' 'echo \"username=${QITS_TOKEN_SUBJECT:-qits-release}\"' 'echo \"password=${QITS_TOKEN:-}\"' > /tmp/qits-git-credential\n  chmod 700 /tmp/qits-git-credential\n)\n")
	b.WriteString("export GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=credential.helper GIT_CONFIG_VALUE_0=/tmp/qits-git-credential\n")
	if s.Phase == Dependencies {
		b.WriteString("stores=\n")
		b.WriteString("for store in m2 pnpm npm go/mod; do\n")
		b.WriteString("  size=$(du -sh \"" + CacheDir + "/$store\" 2>/dev/null | cut -f1) || size=\n")
		b.WriteString("  stores=\"$stores $store=${size:-unknown}\"\n")
		b.WriteString("done\n")
		b.WriteString("echo \"qits-release: stores$stores\" >&2 || true\n")
	}
	b.WriteString("mkdir -p \"$QITS_WORKTREE\"\n")
	b.WriteString("cd \"$QITS_WORKTREE\"\n")
	if s.QitsCli {
		b.WriteString(": \"${QITS_ARTIFACTS_CLI_VERSION:?this step needs the qits CLI, and no version is pinned}\"\n")
		b.WriteString("export PATH=\"" + CliDir + "/$QITS_ARTIFACTS_CLI_VERSION:$PATH\"\n")
		b.WriteString("[ -x \"" + CliDir + "/$QITS_ARTIFACTS_CLI_VERSION/qits\" ] || { echo \"qits-release: the qits CLI is not on the volume; the dependencies phase fetches it\" >&2; exit 1; }\n")
	}
	if s.Buildkit {
		b.WriteString(": \"${BUILDKIT_HOST:?the platform builder is off or not injected; this step builds only through it}\"\n")
		b.WriteString("(\n  umask 077\n  if [ -n \"${QITS_TOKEN:-}\" ]; then\n")
		b.WriteString("    printf '%s' \"${QITS_TOKEN_SUBJECT:-qits-release}\" > /tmp/qits-client-id\n")
		b.WriteString("    printf '%s' \"$QITS_TOKEN\" > /tmp/qits-client-secret\n")
		b.WriteString("  else\n    printf '' > /tmp/qits-client-id\n    printf '' > /tmp/qits-client-secret\n  fi\n)\n")
	}
	b.WriteString("# --- " + string(s.Owner) + " step ---\n")
	b.WriteString(s.Script)
	if !strings.HasSuffix(s.Script, "\n") {
		b.WriteString("\n")
	}
	return b.String()
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
