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
	// BuiltinLockfileOrigins refuses a worktree whose JavaScript lockfiles
	// name an origin outside the platform's registries, or that holds a
	// lockfile it cannot read (qits-731). It is internal/origins, run
	// inside qits-release on the worktree's files: the step images carry no
	// YAML parser, and a check by grep can be passed. Unlike the other
	// builtins, a runner never skips it: a runner that cannot run it fails
	// the phase.
	BuiltinLockfileOrigins = "check-lockfile-origins"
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
	featureCheckout = "qits-3376"
	featureBuild    = "qits-3377"
	featureAuto     = "qits-3378"
	featureRelease  = "qits-3379"
)

// phaseFeature is the feature that runs a phase's builtins.
var phaseFeature = map[Phase]string{Checkout: featureCheckout, Publish: featureRelease}

// PactProviderArchetypes are the archetypes whose build verifies the
// deployed consumers' pacts. Their dependencies phase starts with
// DeployedPactsStep, a platform step with a token of its own that fetches
// those pacts onto the volume, for the fold alone.
var PactProviderArchetypes = []string{"java-service", "go-service"}

// DeployedPactsStep is the name of that step.
const DeployedPactsStep = "fetch deployed pacts"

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

// CliStep is the platform's dependency step that fetches the pinned qits
// CLI onto the volume.
func CliStep() PlanStep {
	return platformFileStep(Dependencies, "fetch the qits CLI", "qits-cli.sh", checkTimeout)
}

// originChecks are qits-ci's prelude checks, as steps: npm and pnpm lockfiles name
// only the platform's registries (qits-731, a builtin), migration versions are unique
// and, at a tag, newer than main's (qits-1669), Go modules build from
// GOPROXY with checksums (qits-3101). They run after the checkout steps,
// so they see the submodules too.
func originChecks(phase Phase) []PlanStep {
	return []PlanStep{
		builtin(phase, "check lockfile origins", BuiltinLockfileOrigins, phaseFeature[phase]),
		platformFileStep(phase, "check migration versions", "migration-versions.sh", checkTimeout),
		platformFileStep(phase, "check go module origins", "go-origins.sh", checkTimeout),
	}
}

// toolCommands are the builtins a container runs rather than this service:
// each reads the worktree's files, which only a step on the volume can.
// The step runs this service's own binary with the command named here, in
// the tools image (QITS_RELEASE_TOOLS_IMAGE), as a 0-MB platform step with
// no token (feature qits-3377).
var toolCommands = map[string]string{
	BuiltinLockfileOrigins: "check-lockfile-origins",
	BuiltinConsistency:     "check-application-consistency",
	BuiltinPactParity:      "check-pact-parity",
	BuiltinReports:         "collect-reports",
	BuiltinCheckOutputs:    "check-outputs",
}

// ReportsStep is the name of the build's report step.
const ReportsStep = "submit reports"

// ToolCommand is the binary's command that runs builtin in a container;
// ok is false for a builtin this service runs itself.
func ToolCommand(builtin string) (command string, ok bool) {
	command, ok = toolCommands[builtin]
	return command, ok
}

// ToolStep is a builtin as the step a container runs: this service's
// binary in image, a 0-MB platform step with the fixed limit. It keeps the
// builtin's phase, name and Always. A builtin no command runs is answered
// as it is.
func ToolStep(builtin PlanStep, image string) PlanStep {
	command, ok := ToolCommand(builtin.Builtin)
	if !ok {
		return builtin
	}
	s := platformStep(builtin.Phase, builtin.Name, "exec qits-release-service "+command+"\n", checkTimeout)
	s.Image, s.Always = image, builtin.Always
	return s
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
		if slices.Contains(PactProviderArchetypes, archetype) {
			out = append(out, platformFileStep(Dependencies, DeployedPactsStep, "deployed-pacts.sh", checkTimeout))
		}
		if needCli {
			out = append(out, CliStep())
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
		reports := builtin(Build, ReportsStep, BuiltinReports, featureBuild)
		reports.Always = true
		out = append(out, reports)
	case Publish:
		out = append(out, platformFileStep(Publish, TagCheckoutStep, "checkout-tag.sh", checkoutTimeout))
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

// TagCheckoutStep is the platform's step of publish that moves the fold's
// worktree to the release tag: it fetches into the object store.
const TagCheckoutStep = "checkout the tag"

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
	b.WriteString("case \"$QITS_WORKTREE\" in\n  " + FoldWorktree + " | " + SourcesDir + "/?* | " + AutomationsDir + "/?*) ;;\n" +
		"  *) echo \"qits-release: QITS_WORKTREE is not a worktree of the volume\" >&2; exit 2 ;;\nesac\n")
	b.WriteString("case \"$QITS_WORKTREE\" in\n  */.* | *[!A-Za-z0-9._/-]*)\n" +
		"    echo \"qits-release: QITS_WORKTREE is not a worktree of the volume\" >&2; exit 2 ;;\nesac\n")
	for _, v := range StoreEnv {
		b.WriteString("export " + v.Name + "=\"" + v.Value + "\"\n")
	}
	b.WriteString("mkdir -p \"$HOME\" " + CacheDir + "/m2/repository " + CacheDir + "/npm " + CacheDir + "/pnpm " + CacheDir + "/go/mod " + CacheDir + "/go/build " + StateDir + "\n")
	if GitCredential(s) {
		b.WriteString(gitCredentialPrologue)
	}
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

// GitCredential says whether a step gets the git credential helper. Only
// the steps whose git calls reach the githost get it: every checkout step
// (the platform's checkout, the archetype's submodules, a repository's own
// checkout steps) and the platform's steps of publish (the tag checkout,
// and the migration check that fetches main). Dependency and build steps
// fetch from GOPROXY and the registries, never with git from the githost.
func GitCredential(s PlanStep) bool {
	return s.Phase == Checkout || (s.Phase == Publish && s.Owner == OwnerPlatform)
}

// GitCredentialHelper is where the prologue writes the helper.
const GitCredentialHelper = "/tmp/qits-git-credential"

// gitCredentialPrologue writes a git credential helper that answers with
// the step's bearer for one host only: the githost of
// QITS_CI_REPOSITORY_URL, the address the checkout clones from. git asks it
// only for that host (the config key names it), and the helper itself also
// checks the protocol and host git hands it and says nothing for any other.
// So a script or a package that makes git reach another host never gets the
// token. The address must be https; else the step stops.
const gitCredentialPrologue = `# git authenticates with the step's bearer, at the githost only.
case "${QITS_CI_REPOSITORY_URL:-}" in
  https://*) ;;
  '')
    echo "qits-release: this step was told no QITS_CI_REPOSITORY_URL, so git has no githost to authenticate to" >&2
    exit 1 ;;
  *)
    echo "qits-release: QITS_CI_REPOSITORY_URL is not an https:// address; git sends the step's token over https only" >&2
    exit 1 ;;
esac
qits_githost=${QITS_CI_REPOSITORY_URL#https://}
qits_githost=${qits_githost%%/*}
qits_githost_name=${qits_githost%%:*}
qits_githost_port=
case "$qits_githost" in
  *:*) qits_githost_port=${qits_githost#*:} ;;
esac
case "$qits_githost_name" in
  '' | *[!A-Za-z0-9.-]*) qits_githost_bad=1 ;;
  *) qits_githost_bad= ;;
esac
case "$qits_githost" in
  *:*)
    case "$qits_githost_port" in
      '' | *[!0-9]*) qits_githost_bad=1 ;;
    esac ;;
esac
if [ -n "$qits_githost_bad" ]; then
  echo "qits-release: QITS_CI_REPOSITORY_URL names no plain host[:port] ($qits_githost); git gets no credential for it" >&2
  exit 1
fi
(
  umask 077
  printf '%s\n' '#!/bin/sh' \
    '# The step bearer for the githost only; nothing for any other protocol or host.' \
    '[ "$1" = get ] || exit 0' \
    'protocol= host=' \
    'while IFS= read -r line; do' \
    '  case "$line" in' \
    '    protocol=*) protocol=${line#protocol=} ;;' \
    '    host=*) host=${line#host=} ;;' \
    "    '') break ;;" \
    '  esac' \
    'done' \
    '[ "$protocol" = https ] || exit 0' \
    "[ \"\$host\" = '$qits_githost' ] || exit 0" \
    'echo "username=${QITS_TOKEN_SUBJECT:-qits-release}"' \
    'echo "password=${QITS_TOKEN:-}"' > ` + GitCredentialHelper + `
  chmod 700 ` + GitCredentialHelper + `
)
export GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0="credential.https://$qits_githost.helper" GIT_CONFIG_VALUE_0=` + GitCredentialHelper + `
`

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
