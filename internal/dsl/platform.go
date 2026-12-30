package dsl

import (
	"embed"
	"path"
	"slices"
	"strconv"
	"strings"

	"qits.wohlben.eu/qits-release-service/internal/coverage"
)

// The platform's steps. qits-ci wrapped every step in a prelude and a
// postlude (CiReleaseComposer). Here each duty of those is a step of its
// own that Compose adds, or a builtin: a duty qits-release does itself,
// with no container, which a later feature brings. docs/release-dsl.md
// lists every duty and where it went.

//go:embed platform/*.sh platform/maven-settings.xml platform/gradle-init.gradle.kts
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
	// BuiltinPactParity compares a fold's pacts with its mirror's
	// (qits-2465) and prints the parity report; drift is reported, never
	// refused (qits-3721).
	BuiltinPactParity = "check-pact-parity"
	// BuiltinCheckOutputs runs an output kind's generator and fails when
	// the committed output is stale (qits-1179). Kind is in the step name.
	BuiltinCheckOutputs = "check-outputs"
	// BuiltinReports submits the fold's .qits-reports/ (tests, coverage,
	// pact verification, uncovered operations, stale outputs) whatever the
	// build's verdict (qits-754).
	BuiltinReports = "submit-reports"
	// BuiltinStageArtifacts writes the release's files into
	// /workspace/state/release/<version> (internal/publish, no token).
	BuiltinStageArtifacts = "stage-artifacts"
	// BuiltinPublishArtifacts checks the release's files with no token and
	// publishes them with the step's own (internal/publish).
	BuiltinPublishArtifacts = "publish-artifacts"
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

// BuildAndTestStep is the archetypes' step that builds a repository and runs
// its tests. Its success is an event of its own (ReleaseRequestStepChanged,
// qits-5566): people and agents wait for it by this name.
const BuildAndTestStep = "build and test"

// CoverageArchetypes are the archetypes whose build ends with the
// golden-master coverage check (qits-1940). android-library (qits-4185)
// has no docs/openapi.yml of its own, so its check says it does not apply,
// until it declares golden masters.
var CoverageArchetypes = []string{"java-service", "go-service", "android-library"}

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

// CheckoutStepName is the name of the platform's checkout step.
const CheckoutStepName = "checkout"

// ReleaseMoveStepName is the name of ReleaseMoveStep.
const ReleaseMoveStepName = "move to the release commit"

// SubmodulesKeptEnv tells a release's move that the release keeps a
// submodule from its fold, so no later step checks it out again; the move
// then ends with NotPreparedExit when one is not as its checkout left it.
const (
	SubmodulesKeptEnv = "QITS_SUBMODULES_KEPT"
	NotPreparedExit   = 77
)

// ConfineGitEnv is the service's setting that, when "false", has the
// checkout steps run git without the kernel's confinement (within.sh), and
// the variable that tells them so (qits-4252).
const ConfineGitEnv = "QITS_RELEASE_CONFINE_GIT"

// IsCheckout says whether a step, by its phase, name and owner, puts its
// worktree at its commit: the platform's checkout, or a release's move.
func IsCheckout(phase, name, owner string) bool {
	return phase == string(Checkout) && owner == string(OwnerPlatform) && (name == CheckoutStepName || name == ReleaseMoveStepName)
}

// ReleaseMoveStep is the platform's checkout in the worktree a fold lent to
// its release (qits-4251): it moves the fold's directory in place to the
// release commit and leaves nothing the fold's build made but the installed
// packages, in the submodules of steps (the plan's) too. ok is false when
// steps hold no checkout.
func ReleaseMoveStep(steps []PlanStep) (move PlanStep, ok bool) {
	var subs strings.Builder
	for _, s := range steps {
		switch {
		case s.Phase == Checkout && s.Owner == OwnerPlatform && s.Name == CheckoutStepName:
			move, ok = s, true
		case IsSubmoduleStep(s) && s.Repository != "":
			subs.WriteString(strings.TrimSuffix(s.Script, platformScript("submodule.sh")) + "qits_submodule\n")
		}
	}
	if !ok {
		return PlanStep{}, false
	}
	move.Name, move.ScriptFile = ReleaseMoveStepName, "platform/release-move.sh"
	move.Script = "[ ! -L \"$QITS_WORKTREE\" ] || { echo \"qits-release: the worktree is a link; the release does not run through it\" >&2; exit 2; }\n" +
		move.Script + platformScript("release-move.sh")
	if subs.Len() > 0 {
		// One function for every submodule, a subshell each: submodule.sh
		// ends with exec, and the step's text has a size limit.
		move.Script += "qits_sub_own=1\nqits_submodule() (\n" + platformScript("submodule.sh") + ")\n" + subs.String()
	}
	return move, true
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
	BuiltinStageArtifacts:   "stage-artifacts",
	BuiltinPublishArtifacts: "publish-artifacts",
	BuiltinLockfileOrigins:  "check-lockfile-origins",
	BuiltinConsistency:      "check-application-consistency",
	BuiltinPactParity:       "check-pact-parity",
	BuiltinReports:          "collect-reports",
	BuiltinCheckOutputs:     "check-outputs",
}

// NativeImageBuildMB is the memory of a GraalVM native-image build
// (qits-4024): a java-service's "build image", a daemon's "build daemon",
// "export daemon" and "export daemon sbom", and a java-service's release
// image (imageMemoryMB). Since qits-3959 the build runs in the request's own
// container, so buildkitd, Maven and native-image all count against it.
// Measured 2026-12-16, native-image's own peak RSS: 5.64 GB at -Xmx4g
// (qits-system-service), 6.27 GB at -Xmx5g (qits-deployments-service), 7.52
// GB at -Xmx6g (qits-projects-service, Maven already ended); Maven's JVM
// holds about 1.4 GB beside it. The worst is about 8 GB; 10000 adds 2 GB.
// 6000 was OOM-killed (qcons-rr-32, qsyss-rr-60). It still fits the
// smallest release target (qits-laptop, 13000 MB) once at a time.
const NativeImageBuildMB = 10000

// SourcemapsMB is what the export sourcemaps step declares (qits-4025).
// Since qits-4015 it builds the sourcemaps stage in its own container, so
// the stage's npm ci and app build run under this limit: the landing's
// peaked above 4000 MB, as much as its own build step declares (6000).
const SourcemapsMB = 6000

// The publish phase's platform steps.
const (
	ExportSourcemapsStep = "export sourcemaps"
	ExportDaemonStep     = "export daemon"
	ExportDaemonSbomStep = "export daemon sbom"
	PublishOciMavenStep  = "publish oci jars"
	StageArtifactsStep   = "stage artifacts"
	PublishArtifactsStep = "publish artifacts"
	// SignApkStep signs the release's APKs with the platform's Android key
	// (qits-4187, SignApk).
	SignApkStep = "sign apk"
)

// SignApkArchetypes are the archetypes whose release worktree signs its
// APKs (qits-4187): SignApkStep follows every step that runs the
// repository's code, and precedes stage artifacts, which reads the APK.
var SignApkArchetypes = []string{"android-app"}

// The variables of SignApkStep (qits-4187). The two secrets reach the step
// only as files (the runner's secret files, qits-3510): it is handed
// <KEY>_FILE, never the value. The fingerprint and the APK paths are plain.
const (
	// AndroidKeystoreEnv is the PKCS#12 keystore, base64.
	AndroidKeystoreEnv = "QITS_ANDROID_KEYSTORE_SECRET"
	// AndroidKeystorePasswordEnv is its password, also the key's.
	AndroidKeystorePasswordEnv = "QITS_ANDROID_KEYSTORE_PASSWORD"
	// AndroidCertificateEnv is the stored key's certificate SHA-256, as
	// qits signing-keys show prints it: the signed APK must carry it.
	AndroidCertificateEnv = "QITS_ANDROID_CERTIFICATE_SHA256"
	// SignApkPathsEnv are the worktree paths of the release.yml's apk
	// artifacts, one per line.
	SignApkPathsEnv = "QITS_SIGN_APK_PATHS"
	// DaemonSigningKeyEnv is the active Ed25519 daemon release-signing key's
	// 32-byte seed in standard base64, handed to publish-artifacts only as a
	// 0400 secret file (QITS_DAEMON_SIGNING_KEY_FILE) when the release declares
	// a signable Linux daemon artifact (qits-6018).
	DaemonSigningKeyEnv = "QITS_DAEMON_SIGNING_KEY"
)

// SignApk is the release worktree's signing step (qits-4187): zipalign,
// then apksigner with the platform's key (APK Signature Scheme v2 and v3,
// alias qits-release), then apksigner verify, which must print the stored
// certificate. It runs no repository code, in the target's preparer
// (qits-4249: a request's container holds no platform credential), and
// only with no other step of the request running (checkout's volume
// window), so none changes the APK while it is signed. It declares
// SignApkMB, apksigner's JVM, so the preparer grows for it.
func SignApk() PlanStep {
	s := platformFileStep(Publish, SignApkStep, "sign-apk.sh", checkTimeout)
	s.MemoryMB, s.LimitMB = SignApkMB, SignApkMB
	return s
}

// SignApkMB is the memory the sign step declares (zipalign, then two
// apksigner JVMs one after the other).
const SignApkMB = 1000

// ReportsStep is the name of the build's report step.
const ReportsStep = "submit reports"

// ConsistencyStep is the name of the build's application consistency check.
const ConsistencyStep = "check application consistency"

// PactParityStep is the name of the build's pact parity check, whose
// report this service stores (qits-3721).
const PactParityStep = "check pact parity"

// ToolCommand is the binary's command that runs builtin in a container;
// ok is false for a builtin this service runs itself.
func ToolCommand(builtin string) (command string, ok bool) {
	command, ok = toolCommands[builtin]
	return command, ok
}

// ToolExec starts the script of a step that runs this service's binary in
// the tools image (ToolStep, an automation's publish, the release commit).
const ToolExec = "exec qits-release-service "

// RunsTool says whether s runs this service's binary from the tools image.
// That binary is the one the tools image carries, not this process: it
// lags this service by the bump train (QITS_RELEASE_TOOLS_IMAGE pins the
// image, the image pins a released qits-release), so what such a step is
// handed must be what an older binary still reads.
func RunsTool(s PlanStep) bool { return strings.HasPrefix(s.Script, ToolExec) }

// ToolStep is a builtin as the step a container runs: this service's
// binary in image, a 0-MB platform step with the fixed limit. It keeps the
// builtin's phase, name and Always. A builtin no command runs is answered
// as it is.
func ToolStep(builtin PlanStep, image string) PlanStep {
	command, ok := ToolCommand(builtin.Builtin)
	if !ok {
		return builtin
	}
	s := platformStep(builtin.Phase, builtin.Name, ToolExec+command+"\n", checkTimeout)
	s.Image, s.Always = image, builtin.Always
	return s
}

// coverageStep is the golden-master coverage check (qits-1940): every
// operation of docs/openapi.yml has a golden master. It writes the
// uncovered operations to .qits-reports/, where the reports find them.
// It runs this service's binary (internal/coverage) from the tools image,
// which may lag this service (RunsTool): a binary without the command exits
// 1, and the script only reports that. So it is no ToolStep, whose exit code
// is the verdict.
func coverageStep(in Inputs) PlanStep {
	var b strings.Builder
	b.WriteString("# qits-release: every operation in docs/openapi.yml has a golden master (qits-1940).\n")
	b.WriteString("rm -f .qits-reports/uncovered-operations.tsv || :\n")
	masters := ""
	if !in.GoldenMasters {
		b.WriteString("if [ ! -f docs/openapi.yml ]; then\n")
		b.WriteString("  echo \"qits-release: golden-master coverage not applicable: no golden masters declared and no exported OpenAPI at docs/openapi.yml\" >&2\n")
		b.WriteString("  exit 0\n")
		b.WriteString("fi\n")
	} else if masters = strings.TrimRight(in.GoldenMastersFrom, "/"); masters == "" {
		masters = "golden-masters"
	}
	b.WriteString("echo \"qits-release: checking golden-master coverage\" >&2\n")
	b.WriteString("coverage_exit=0\n")
	b.WriteString(coverage.EnvGoldenMasters + "=" + shellQuote(masters) + " qits-release-service " + coverage.Command + " || coverage_exit=$?\n")
	if !in.CoverageGate {
		b.WriteString("if [ \"$coverage_exit\" -ne 0 ]; then\n")
		b.WriteString("  echo \"qits-release: golden-master coverage is report-only (exit $coverage_exit); the verdict is unchanged\" >&2\n")
		b.WriteString("fi\n")
		b.WriteString("exit 0\n")
	} else {
		b.WriteString("case \"$coverage_exit\" in\n")
		b.WriteString("  0) exit 0 ;;\n")
		b.WriteString("  3) why=\"some operations have no golden master (the uncovered: lines above)\" ;;\n")
		b.WriteString("  1) why=\"the exported OpenAPI or the golden-master index is missing or malformed, or the tools image's qits-release lacks this check\" ;;\n")
		b.WriteString("  2) why=\"the check was told a wrong environment\" ;;\n")
		b.WriteString("  *) why=\"the check could not run (exit $coverage_exit)\" ;;\n")
		b.WriteString("esac\n")
		b.WriteString("echo \"qits-release: golden-master coverage failed: $why\" >&2\n")
		b.WriteString("exit 1\n")
	}
	return platformStep(Build, "check golden-master coverage", b.String(), checkTimeout)
}

// sourcemapsMade is what the step that writes the source maps leaves, for a
// release.yml that declares them (HasSourcemaps).
var sourcemapsMade = []Makes{{Type: "docs", File: ".qits-sourcemaps"}}

// wrap adds the platform's steps around the declared steps of a phase.
func wrap(phase Phase, declared []PlanStep, archetype string, in Inputs) []PlanStep {
	var out []PlanStep
	switch phase {
	case Checkout:
		out = append(out, platformFileStep(Checkout, CheckoutStepName, "checkout.sh", checkoutTimeout))
		out = append(out, declared...)
		out = append(out, originChecks(Checkout)...)
	case Dependencies:
		if slices.Contains(PactProviderArchetypes, archetype) {
			out = append(out, platformFileStep(Dependencies, DeployedPactsStep, "deployed-pacts.sh", checkTimeout))
		}
		out = append(out, declared...)
	case Build:
		out = append(out,
			builtin(Build, ConsistencyStep, BuiltinConsistency, featureBuild),
			builtin(Build, PactParityStep, BuiltinPactParity, featureBuild))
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
		// The publish phase runs in the release's own worktree at the
		// release commit, after its checkout and dependency phases: the
		// archetype's steps (no token) build the packages, then platform
		// BuildKit exports run, then the platform stages and publishes them.
		out = append(out, declared...)
		if in.HasSourcemaps {
			s := platformStep(Publish, ExportSourcemapsStep, "", 1800)
			s.Makes = sourcemapsMade
			s.Buildkit = true
			s.MemoryMB, s.LimitMB = SourcemapsMB, SourcemapsMB
			out = append(out, s)
		}
		if in.HasDaemon {
			s := platformStep(Publish, ExportDaemonStep, "", 5400)
			s.Makes = []Makes{{Type: "daemon", File: "out"}}
			s.Buildkit = true
			s.MemoryMB, s.LimitMB = NativeImageBuildMB, NativeImageBuildMB
			out = append(out, s)
		}
		if in.HasDaemonSbom {
			s := platformStep(Publish, ExportDaemonSbomStep, "", 5400)
			s.Buildkit = true
			s.OutputDir = in.DaemonSbomDir
			s.Makes = []Makes{{Type: "daemon", Sbom: path.Join(in.DaemonSbomDir, "sbom.json")}}
			s.MemoryMB, s.LimitMB = NativeImageBuildMB, NativeImageBuildMB
			out = append(out, s)
		}
		if in.HasOciMaven {
			script := "qits_domain=${QITS_DOMAIN:?this step was told no QITS_DOMAIN}\n" +
				"export QITS_MAVEN_REPOSITORY_URL=\"${QITS_MAVEN_REPOSITORY_URL:-https://registry.qits.$qits_domain/artifacts/maven/maven}\"\n" +
				"export QITS_MAVEN_CENTRAL_URL=\"${QITS_MAVEN_CENTRAL_URL:-https://registry.qits.$qits_domain/artifacts/maven/central}\"\n" +
				"settings=\"\"\n" +
				"if [ -f .qits-maven-settings.xml ]; then\n" +
				"  settings=\"-s .qits-maven-settings.xml\"\n" +
				"fi\n" +
				"mvn_cmd=\"./mvnw\"\n" +
				"if [ ! -x ./mvnw ]; then\n" +
				"  mvn_cmd=\"mvn\"\n" +
				"fi\n" +
				"\"$mvn_cmd\" -B -ntp $settings -DskipTests \\\n" +
				"  package \\\n" +
				"  org.cyclonedx:cyclonedx-maven-plugin:2.9.1:makeBom \\\n" +
				"  -DoutputFormat=json -DoutputName=sbom -DschemaVersion=1.6 \\\n" +
				"  -Dqits.maven.repository.url=\"$QITS_MAVEN_REPOSITORY_URL\"\n"
			s := platformStep(Publish, PublishOciMavenStep, script, 1800)
			s.Makes = []Makes{{Type: "maven", File: MakesDeclared, Sbom: "{path}/target/sbom.json"}}
			s.MemoryMB, s.LimitMB = 2000, 2000
			out = append(out, s)
		}
		if slices.Contains(SignApkArchetypes, archetype) {
			// After every step that runs the repository's code: the key is
			// in the container only once none of it runs any more.
			out = append(out, SignApk())
		}
		out = append(out,
			builtin(Publish, StageArtifactsStep, BuiltinStageArtifacts, featureRelease),
			builtin(Publish, PublishArtifactsStep, BuiltinPublishArtifacts, featureRelease))
	}
	return out
}

// pattern is a path of the layout as a case pattern: the root quoted, so
// it matches as text.
func pattern(path string) string {
	return "\"$" + RootEnv + "\"" + strings.TrimPrefix(path, VolumeRoot)
}

// LacksBorrowedExit is the exit of a step whose container does not see the
// objects the request's store borrows (qits-4030), and LacksBorrowedNote
// the line it prints. qits-release makes the container again, and moves
// the request when a new one lacks them too.
const (
	LacksBorrowedExit = 76
	LacksBorrowedNote = "qits-release: this container does not see the objects the request's store borrows"
)

// LacksBorrowed answers the path a step's log names after LacksBorrowedNote,
// when it lies under the node git mirror's mount (NodeGitDir); ok is false
// for any other log.
func LacksBorrowed(log string) (path string, ok bool) {
	i := strings.LastIndex(log, LacksBorrowedNote+" (")
	if i < 0 {
		return "", false
	}
	rest := log[i+len(LacksBorrowedNote)+2:]
	j := strings.Index(rest, ")")
	if j < 0 {
		return "", false
	}
	path = rest[:j]
	if !strings.HasPrefix(path, NodeGitDir+"/") || strings.Contains(path, "/../") || !strings.HasSuffix(path, ".git/objects") {
		return "", false
	}
	return path, true
}

// borrowedPrologue: in a request's container (the preparer is told
// QITS_NODE_GIT_MIRROR, and sees the whole mirror), every path under
// NodeGitDir the store's objects/info/alternates names must be there
// (qits-4030); a line anywhere else is no mount of the runner's, and left
// to git. The checkout,
// in the preparer, borrows the node mirror's objects where it sees them;
// a container made without the mirror's objects (one made while its
// runner updated) would fail every git read, on every rerun.
var borrowedPrologue = "if [ -z \"${QITS_NODE_GIT_MIRROR:-}\" ] && [ -f \"$" + RootEnv + "/git/objects/info/alternates\" ]; then\n" +
	"  while IFS= read -r qits_borrowed || [ -n \"$qits_borrowed\" ]; do\n" +
	"    case \"$qits_borrowed\" in\n" +
	"      " + NodeGitDir + "/*/*.git/objects)\n" +
	"        if [ ! -d \"$qits_borrowed\" ]; then\n" +
	"          echo \"" + LacksBorrowedNote + " (" + "$qits_borrowed" + "); it is made again\" >&2\n" +
	"          exit " + strconv.Itoa(LacksBorrowedExit) + "\n" +
	"        fi ;;\n" +
	"    esac\n" +
	"  done < \"$" + RootEnv + "/git/objects/info/alternates\"\n" +
	"fi\n"

// storesPrologue makes the volume's shared stores and its state, through no
// link (qits-4252): the volume is written by steps that run the
// repository's code, and in the preparer a link there would make the
// directories in another request's volume.
var storesPrologue = "[ -d \"$" + RootEnv + "\" ] || mkdir -p -- \"$" + RootEnv + "\"\n" +
	"(\n  for qits_store in" + func() string {
	var b strings.Builder
	for _, dir := range []string{CacheDir + "/m2/repository", CacheDir + "/npm", CacheDir + "/pnpm", CacheDir + "/go/mod", CacheDir + "/go/build", CacheDir + "/xdg", CacheDir + "/gradle", StateDir} {
		b.WriteString(" " + strings.TrimPrefix(dir, VolumeRoot+"/"))
	}
	return b.String()
}() + "; do\n    qits_into \"$" + RootEnv + "\" \"$qits_store\" store || exit\n  done\n) || exit\n"

// worktreePrologue goes into the step's worktree, made where it is not
// there, through no link (qits-4252) but one: rel/<version>, the name a
// release's stage and publish steps know its fold's directory by, which
// platform/release-move.sh links to ../fold. The step then stands in the
// fold's directory itself. The platform's checkout replaces a link in place
// of its worktree, and a release's move refuses it, each by itself, so those
// two start at the volume's root then.
func worktreePrologue(s PlanStep) string {
	text := "qits_worktree=${QITS_WORKTREE#\"$" + RootEnv + "\"/}\n" +
		"case \"$qits_worktree\" in\n" +
		"  rel/*) [ ! -L \"$QITS_WORKTREE\" ] || [ \"$(readlink -- \"$QITS_WORKTREE\")\" != ../fold ] || qits_worktree=fold ;;\n" +
		"esac\n"
	into := "qits_into \"$" + RootEnv + "\" \"$qits_worktree\" make || {\n" +
		"  qits_status=$?\n" +
		"  [ \"$qits_status\" -ne 2 ] || echo \"qits-release: the worktree is reached through a link; this step does not run in it\" >&2\n" +
		"  exit \"$qits_status\"\n}\n"
	if IsCheckout(string(s.Phase), s.Name, string(s.Owner)) {
		return text + "if [ -L \"$QITS_WORKTREE\" ]; then\n  cd -- \"$" + RootEnv + "\"\nelse\n" + into + "fi\n"
	}
	return text + into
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
	b.WriteString(": \"${" + RootEnv + ":?this step was told no " + RootEnv + ", the root of its volume}\"\n")
	b.WriteString("case \"$" + RootEnv + "\" in\n  /*/.* | /*/ | *[!A-Za-z0-9._/-]*)\n" +
		"    echo \"qits-release: " + RootEnv + " is not a directory this step takes\" >&2; exit 2 ;;\n  /?*) ;;\n" +
		"  *) echo \"qits-release: " + RootEnv + " is not a directory this step takes\" >&2; exit 2 ;;\nesac\n")
	b.WriteString(": \"${QITS_WORKTREE:?this step was told no QITS_WORKTREE}\"\n")
	b.WriteString("case \"$QITS_WORKTREE\" in\n  " + pattern(FoldWorktree) + " | " + pattern(SourcesDir) + "/?* | " + pattern(AutomationsDir) + "/?* | " + pattern(ReleasesDir) + "/?*) ;;\n" +
		"  *) echo \"qits-release: QITS_WORKTREE is not a worktree of the volume\" >&2; exit 2 ;;\nesac\n")
	b.WriteString("case \"$QITS_WORKTREE\" in\n  */.* | *[!A-Za-z0-9._/-]*)\n" +
		"    echo \"qits-release: QITS_WORKTREE is not a worktree of the volume\" >&2; exit 2 ;;\nesac\n")
	b.WriteString(stepTmpPrologue)
	if s.Phase != Checkout {
		// The checkout drops a line it does not see itself (checkout.sh).
		b.WriteString(borrowedPrologue)
	}
	for _, v := range StoreEnv {
		b.WriteString("export " + v.Name + "=\"" + v.Value + "\"\n")
	}
	b.WriteString(nodeGoCache)
	b.WriteString(goTmp)
	b.WriteString(registryPrologue)
	b.WriteString(platformScript("retry.sh"))
	b.WriteString(platformScript("token.sh"))
	b.WriteString(platformScript("into.sh"))
	if s.Phase == Checkout && s.Owner == OwnerPlatform {
		b.WriteString(platformScript("within.sh"))
	}
	if RunsMavenWrapper(s) {
		b.WriteString(platformScript("maven-wrapper.sh"))
	}
	b.WriteString("mkdir -p \"$HOME\"\n")
	b.WriteString(storesPrologue)
	if GitCredential(s) {
		b.WriteString(gitCredentialPrologue)
	}
	if s.Phase == Dependencies {
		b.WriteString("stores=\n")
		b.WriteString("for store in m2 pnpm npm go/mod; do\n")
		b.WriteString("  size=$(du -sh \"" + Shell(CacheDir) + "/$store\" 2>/dev/null | cut -f1) || size=\n")
		b.WriteString("  stores=\"$stores $store=${size:-unknown}\"\n")
		b.WriteString("done\n")
		b.WriteString("echo \"qits-release: stores$stores\" >&2 || true\n")
	}
	b.WriteString(worktreePrologue(s))
	if s.Buildkit {
		b.WriteString(": \"${BUILDKIT_HOST:?the platform builder is off or not injected; this step builds only through it}\"\n")
		b.WriteString("(\n  umask 077\n  if qits_has_token; then\n")
		b.WriteString("    qits_client_id=$(qits_token_subject)\n")
		b.WriteString("    printf '%s' \"${qits_client_id:-qits-release}\" > /tmp/qits-client-id\n")
		b.WriteString("    qits_token > /tmp/qits-client-secret\n")
		b.WriteString("  else\n    printf '' > /tmp/qits-client-id\n    printf '' > /tmp/qits-client-secret\n  fi\n)\n")
	}
	kept := s.Phase == Dependencies && len(s.Key) > 0
	retried := DependencyRetried(s)
	if kept {
		b.WriteString(depsKeptPrologue(StepDigest(s)))
	}
	b.WriteString("# --- " + string(s.Owner) + " step ---\n")
	switch {
	case retried:
		b.WriteString(depsRetryOpen)
	case kept:
		b.WriteString("(\n")
	}
	if RunsMavenWrapper(s) {
		b.WriteString("qits_maven_wrapper || exit\n")
	}
	b.WriteString(s.Script)
	if !strings.HasSuffix(s.Script, "\n") {
		b.WriteString("\n")
	}
	switch {
	case retried:
		b.WriteString(depsRetryClose)
	case kept:
		b.WriteString(")\n")
	}
	if kept {
		b.WriteString(depsKeptEpilogue)
	}
	return b.String()
}

// RunsMavenWrapper says whether a step's script calls ./mvnw, so the
// platform installs the wrapper's distribution first (qits-4767,
// platform/maven-wrapper.sh). That runs the repository's mvnw, so only a
// step that runs it anyway gets it, and never a checkout step, which holds
// a token.
func RunsMavenWrapper(s PlanStep) bool {
	return s.Phase != Checkout && strings.Contains(s.Script, "./mvnw")
}

// DependencyRetried says whether a step runs again after a failure that
// may pass (qits-3987): the dependency steps of the archetype and of the
// repository, which only download. The platform's own dependency steps
// retry their fetches themselves (qits_retry) and hold a token that is
// dropped on the way, so they run once.
func DependencyRetried(s PlanStep) bool {
	return s.Phase == Dependencies && s.Owner != OwnerPlatform && s.Builtin == ""
}

// DepsRetrySecondsEnv bounds how long a dependency step keeps running
// again (qits-3987); DepsRetryFirstEnv is its first wait. Both are read
// from the environment only for the tests: no lease sets them.
const (
	DepsRetrySecondsEnv = "QITS_DEPS_RETRY_SECONDS"
	DepsRetryFirstEnv   = "QITS_DEPS_RETRY_FIRST"
)

// TransientCause matches a log line that names a failure that may pass: an
// HTTP 401, 408, 429 or 5xx as Maven, Go, npm and curl print them, a cut,
// refused or timed-out connection, a name that did not resolve. A 401 is
// in it because the platform answered every bearer 401 for minutes while
// qits-system redeployed (2026-12-16 12:13-12:20 CET), and that rejected
// several requests; a 401 that stays fails the step once the time is up.
const TransientCause = `(status( code)?:? |HTTP/[0-9.]+ |returned error: |code E|error E)(401|408|429|5[0-9][0-9])([^0-9]|$)` +
	`|[^0-9](401|408|429|5[0-9][0-9]) (Unauthorized|Request Timeout|Too Many Requests|Internal Server Error|Bad Gateway|Service Unavailable|Gateway Time-?out)` +
	`|connection (reset|refused|timed out|closed)|connect timed out|read timed out|i/o timeout|tls handshake timeout|unexpected eof` +
	`|could not resolve host|temporary failure in name resolution|no such host|eai_again|econnreset|econnrefused|etimedout|socket hang up`

// depsRetryOpen and depsRetryClose run a dependency step again while it
// fails for a cause that may pass (qits-3987). A dependency step only
// downloads, so a 401, a 5xx or a cut connection of the platform or the
// node mirror is waited out: 5 s, doubling up to 60 s, for at most 300 s
// in all. Each try's output still reaches the log as it is written (tee
// from a fifo, as sh has no pipefail); its status is the subshell's, whose
// own set -e holds. A failure naming no such cause fails at once; one that
// lasts fails with a last line naming the cause.
var depsRetryOpen = "qits_deps_try=1\n" +
	"qits_deps_wait=${" + DepsRetryFirstEnv + ":-5}\n" +
	"qits_deps_start=$(date +%s)\n" +
	"while :; do\n" +
	"  rm -f -- \"$" + StepTmpEnv + "/deps.fifo\"\n" +
	"  mkfifo \"$" + StepTmpEnv + "/deps.fifo\"\n" +
	"  tee \"$" + StepTmpEnv + "/deps.log\" < \"$" + StepTmpEnv + "/deps.fifo\" &\n" +
	"  qits_deps_tee=$!\n" +
	"  set +e\n" +
	"  (\n" +
	"    set -e\n"

var depsRetryClose = "  ) > \"$" + StepTmpEnv + "/deps.fifo\" 2>&1\n" +
	"  qits_deps_status=$?\n" +
	"  set -e\n" +
	"  wait \"$qits_deps_tee\" || :\n" +
	"  [ \"$qits_deps_status\" -ne 0 ] || break\n" +
	"  qits_deps_cause=$(grep -Ei -e '" + TransientCause + "' \"$" + StepTmpEnv + "/deps.log\" | tail -n 1 | cut -c1-300) || qits_deps_cause=\n" +
	"  [ -n \"$qits_deps_cause\" ] || exit \"$qits_deps_status\"\n" +
	"  qits_deps_spent=$(($(date +%s) - qits_deps_start))\n" +
	"  if [ $((qits_deps_spent + qits_deps_wait)) -gt \"${" + DepsRetrySecondsEnv + ":-300}\" ]; then\n" +
	"    echo \"qits-release: it failed $qits_deps_try times in ${qits_deps_spent}s, the last time for a cause that may pass, which lasted: $qits_deps_cause\" >&2\n" +
	"    exit \"$qits_deps_status\"\n" +
	"  fi\n" +
	"  echo \"qits-release: try $qits_deps_try failed for a cause that may pass ($qits_deps_cause); it runs again in ${qits_deps_wait}s\" >&2\n" +
	"  sleep \"$qits_deps_wait\"\n" +
	"  qits_deps_try=$((qits_deps_try + 1))\n" +
	"  qits_deps_wait=$((qits_deps_wait * 2))\n" +
	"  [ \"$qits_deps_wait\" -le 60 ] || qits_deps_wait=60\n" +
	"done\n"

// DepsKeptEnv names the variable that tells a dependency step with a key
// that its key did not change since a run of it succeeded in its worktree
// (qits-3976). The step then fetches nothing only when what that run left in
// the worktree is all still there: the service's record of the run cannot see
// the volume. On 2026-12-15 qlana-rr-49's fold skipped "npm packages" for an
// unchanged lockfile while its node_modules had lost .bin, and the build
// failed "prettier: not found".
const DepsKeptEnv = "QITS_DEPS_KEPT"

// depsKeptPrologue checks a keyed dependency step's mark: what the last run
// of it (its digest) in this worktree left there, the paths under every
// node_modules (all the checkout keeps of a worktree it moves). With
// DepsKeptEnv set and every path still there, the step ends at once. Else
// the mark goes before the step runs, so a run that does not end well
// leaves none.
func depsKeptPrologue(digest string) string {
	return "qits_deps_mark=\"$" + RootEnv + "/state/deps/${QITS_WORKTREE#\"$" + RootEnv + "\"/}/" + digest + "\"\n" +
		"qits_deps_paths() {\n" +
		"  find . -name .git -prune -o -type d -name node_modules -prune -print 2>/dev/null |\n" +
		"    while IFS= read -r qits_dir; do find \"$qits_dir\" -print 2>/dev/null; done | LC_ALL=C sort\n" +
		"}\n" +
		"if [ \"${" + DepsKeptEnv + ":-}\" = 1 ] && [ -f \"$qits_deps_mark\" ]; then\n" +
		"  qits_deps_gone=$(qits_deps_paths | LC_ALL=C comm -23 \"$qits_deps_mark\" - | head -n 3)\n" +
		"  if [ -z \"$qits_deps_gone\" ]; then\n" +
		"    echo \"qits-release: its key did not change and what it fetched is all in the worktree; nothing is fetched\"\n" +
		"    exit 0\n" +
		"  fi\n" +
		"  echo \"qits-release: its key did not change, but what it fetched is not all in the worktree (gone: $(echo $qits_deps_gone)); it fetches again\"\n" +
		"fi\n" +
		"rm -f -- \"$qits_deps_mark\"\n"
}

// depsKeptEpilogue writes the mark once the step's script ended well.
const depsKeptEpilogue = "mkdir -p -- \"${qits_deps_mark%/*}\"\n" +
	"qits_deps_paths > \"$qits_deps_mark.part\"\n" +
	"mv -f -- \"$qits_deps_mark.part\" \"$qits_deps_mark\"\n"

// StepTmpEnv names the step's own temporary directory. The preparer runs
// several commands at once in one container, so they share /tmp: a fixed
// path there is a race (one command rewrote the git credential helper
// while another ran it, "Text file busy"). Every file a step keeps in /tmp
// goes in this directory instead; the prologue makes it and the step
// removes it when it ends.
const StepTmpEnv = "QITS_STEP_TMP"

// stepTmpPrologue makes the step's temporary directory. Its /tmp/qits-
// prefix lets the tests move it with the rest of the step's /tmp paths.
// A step that ends with exec (the tool steps) or is killed leaves its
// directory behind, so the prologue also removes those older than a day:
// no step runs that long.
const stepTmpPrologue = "find /tmp -maxdepth 1 -type d -name 'qits-step.*' -mmin +1440 -exec rm -rf -- {} + 2>/dev/null || true\n" +
	"qits_step_tmp=$(mktemp -d /tmp/qits-step.XXXXXX)\n" +
	"export " + StepTmpEnv + "=\"$qits_step_tmp\"\n" +
	"trap 'rm -rf -- \"$" + StepTmpEnv + "\" ${qits_go_tmp:+\"$qits_go_tmp\"}' EXIT\n"

// MavenSettings is where the prologue writes the global Maven settings.
const MavenSettings = "$" + StepTmpEnv + "/maven-settings.xml"

// GradleInitEnv names the Gradle init script the prologue writes, the
// counterpart of the Maven settings: a step runs gradle -I "$QITS_GRADLE_INIT".
const GradleInitEnv = "QITS_GRADLE_INIT"

// GradleInit is where the prologue writes it.
const GradleInit = "$" + StepTmpEnv + "/gradle-init.gradle.kts"

// registryPrologue sends every package manager's reads through the
// platform's addresses, whatever the repository configures. The runner
// puts its node mirror in the QITS_* variables; the defaults are the
// platform's public names. Maven reads its mirrors from a global settings
// file (MAVEN_ARGS -gs), so a repository with no settings file of its own
// no longer reads Maven Central directly. npm and pnpm get the npm proxy
// as their default registry, so an npx in a build does not reach
// registry.npmjs.org. Go already reads only GOPROXY, which ends in off.
// Gradle has no global settings it reads by itself, so the prologue writes
// an init script (platform/gradle-init.gradle.kts: the platform's
// repository, then Google Maven, then Central) and names it in
// QITS_GRADLE_INIT for the step's gradle -I.
var registryPrologue = "export QITS_MAVEN_REPOSITORY_URL=\"${QITS_MAVEN_REPOSITORY_URL:-https://registry.qits.$QITS_DOMAIN/artifacts/maven/maven}\"\n" +
	"export QITS_MAVEN_GOOGLE_URL=\"${QITS_MAVEN_GOOGLE_URL:-https://registry.qits.$QITS_DOMAIN/artifacts/maven/google}\"\n" +
	"export QITS_MAVEN_CENTRAL_URL=\"${QITS_MAVEN_CENTRAL_URL:-https://registry.qits.$QITS_DOMAIN/artifacts/maven/central}\"\n" +
	"export npm_config_registry=\"${QITS_NPM_PROXY_URL:-https://registry.qits.$QITS_DOMAIN/artifacts/npm/npmjs/}\"\n" +
	"cat > \"" + MavenSettings + "\" <<'QITS_MAVEN_SETTINGS'\n" + platformScript("maven-settings.xml") + "QITS_MAVEN_SETTINGS\n" +
	"export MAVEN_ARGS=\"-gs " + MavenSettings + "${MAVEN_ARGS:+ $MAVEN_ARGS}\"\n" +
	"cat > \"" + GradleInit + "\" <<'QITS_GRADLE_INIT_SCRIPT'\n" + platformScript("gradle-init.gradle.kts") + "QITS_GRADLE_INIT_SCRIPT\n" +
	"export " + GradleInitEnv + "=\"" + GradleInit + "\"\n"

// GitCredential says whether a step gets the git credential helper. Only
// the steps whose git calls reach the githost get it: every checkout step
// (the platform's checkout, the archetype's submodules, a repository's own
// checkout steps, the migration check that fetches main). Dependency,
// build and publish steps fetch from GOPROXY and the registries, never with
// git from the githost; the release's worktree is checked out at the
// release commit by the platform's checkout, like any other.
func GitCredential(s PlanStep) bool {
	return s.Phase == Checkout
}

// GitCredentialHelper is where the prologue writes the helper: in the
// step's own directory, so concurrent steps never share one.
const GitCredentialHelper = "$" + StepTmpEnv + "/git-credential"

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
    '# The token from the file the runner names (qits-3510), else its variable (an older runner).' \
    'user=${QITS_TOKEN_SUBJECT:-} pass=${QITS_TOKEN:-}' \
    '[ -z "${QITS_TOKEN_SUBJECT_FILE:-}" ] || user=$(cat -- "$QITS_TOKEN_SUBJECT_FILE" 2>/dev/null) || user=' \
    '[ -z "${QITS_TOKEN_FILE:-}" ] || pass=$(cat -- "$QITS_TOKEN_FILE" 2>/dev/null) || pass=' \
    'printf "username=%s\n" "${user:-qits-release}"' \
    'printf "password=%s\n" "$pass"' > "` + GitCredentialHelper + `"
  chmod 700 "` + GitCredentialHelper + `"
)
export GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0="credential.https://$qits_githost.helper" GIT_CONFIG_VALUE_0="` + GitCredentialHelper + `"
`

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
