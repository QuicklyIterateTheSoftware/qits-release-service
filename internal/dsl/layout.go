package dsl

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strings"
)

// The volume of a release request. It lives as long as the request. The
// paths below are its layout as this service stores them, under the logical
// root /workspace; a step finds the volume at $QITS_RELEASE_ROOT, which the
// driver sets (RootEnv): /workspace in a RELEASE lease and in a request's
// container, /work/<work key> in the target's preparer. Every rendered
// script names the root by that variable, never by a path (Shell):
//
//	/workspace/git              the one object store, a bare repository
//	/workspace/fold             the fold's worktree; the build runs here, then the release (qits-4251)
//	/workspace/auto/<kind>      one worktree per automation
//	/workspace/rel/<version>    the release's name for the fold's worktree lent to it, a link; a worktree of its own where the fold's could not be lent
//	/workspace/cache/m2         Maven's local repository (m2/repository) and wrapper (m2/wrapper)
//	/workspace/cache/pnpm       pnpm's content store
//	/workspace/cache/npm        npm's cache
//	/workspace/cache/go/mod     Go's module cache, where the node has none for all requests (qits-5474)
//	/workspace/cache/go/build   Go's build cache, likewise
//	/workspace/bundle           the app the fold built, for its release's image (qits-5522)
//	/workspace/state            kept for the steps (qits-release keeps the dependency keys in its database)
const (
	VolumeRoot   = "/workspace"
	GitDir       = VolumeRoot + "/git"
	FoldWorktree = VolumeRoot + "/fold"
	// SourcesDir held one worktree per source branch before qits-5504; a
	// request from then may still have them.
	SourcesDir     = VolumeRoot + "/src"
	AutomationsDir = VolumeRoot + "/auto"
	// ReleasesDir holds one name per release (ReleaseWorktree), and the
	// release commit's worktree.
	ReleasesDir = VolumeRoot + "/rel"
	CacheDir    = VolumeRoot + "/cache"
	StateDir    = VolumeRoot + "/state"
	// StepHome is HOME in a step: in the container, never on the volume, so
	// a token a step writes there (~/.npmrc) ends with the step.
	StepHome = "/tmp/qits-home"
)

// RootEnv names the variable that holds the request's volume root in a
// step. The driver sets it on every step; nothing in a script hard-codes a
// root.
const RootEnv = "QITS_RELEASE_ROOT"

// Shell is a path of the layout as shell text inside double quotes: the
// logical root replaced by $QITS_RELEASE_ROOT.
func Shell(path string) string {
	return "${" + RootEnv + "}" + strings.TrimPrefix(path, VolumeRoot)
}

// AtRoot is a path of the layout under root, the volume's root in a step.
func AtRoot(root, path string) string {
	return strings.TrimRight(root, "/") + strings.TrimPrefix(path, VolumeRoot)
}

var unsafeName = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// ReleaseWorktree is the worktree of a release, named by its version
// (digits and dots only: the stamp's rule), which the publish steps hold
// to the version they are told. A release runs in its fold's worktree
// (qits-4251); this path is then a link to it (platform/release-move.sh).
func ReleaseWorktree(version string) string {
	return ReleasesDir + "/" + version
}

// ReleaseCommitWorktree is where a release's commit step runs (qits-3545):
// beside the release's worktree, under the releases.
func ReleaseCommitWorktree(version string) string {
	return ReleasesDir + "/" + version + "-commit"
}

// AutomationWorktree is the worktree of an automation kind. The name is made
// safe for a path, and a hash keeps two names apart that come out the same.
func AutomationWorktree(kind string) string {
	return AutomationsDir + "/" + safeName(kind)
}

func safeName(name string) string {
	sum := sha256.Sum256([]byte(name))
	clean := strings.Trim(unsafeName.ReplaceAllString(name, "-"), "-.")
	if len(clean) > 60 {
		clean = clean[:60]
	}
	return clean + "-" + hex.EncodeToString(sum[:4])
}

// StoreEnv is the environment that points every tool at the volume's
// shared stores, in the order Render exports it.
var StoreEnv = []EnvVar{
	{"HOME", StepHome},
	{"MAVEN_USER_HOME", Shell(CacheDir) + "/m2"},
	{"MAVEN_OPTS", "-Dmaven.repo.local=" + Shell(CacheDir) + "/m2/repository${MAVEN_OPTS:+ $MAVEN_OPTS}"},
	{"npm_config_cache", Shell(CacheDir) + "/npm"},
	// pnpm 10 reads npm_config_*, pnpm 11 and newer pnpm_config_* (qits-5494).
	// It links from its store, never clones: on ZFS a clone fails with
	// ERR_PNPM_EAGAIN (qits-618) and takes twice as long.
	{"npm_config_store_dir", Shell(CacheDir) + "/pnpm"},
	{"pnpm_config_store_dir", Shell(CacheDir) + "/pnpm"},
	{"npm_config_package_import_method", "hardlink"},
	{"pnpm_config_package_import_method", "hardlink"},
	// pnpm 12 looks up the age of every package a lockfile names, 232 MB per
	// install. A committed lockfile is reviewed; the check stays for what a
	// bump resolves anew (qits-5494).
	{"pnpm_config_trust_lockfile", "true"},
	{"GOMODCACHE", Shell(CacheDir) + "/go/mod"},
	{"GOCACHE", Shell(CacheDir) + "/go/build"},
	// Every other tool's cache (os.UserCacheDir): pgtest keeps its Postgres
	// binaries here, so a request fetches them once, not in every step
	// (2026-12-09: Go tests hung 10 min, downloading them anew).
	{"XDG_CACHE_HOME", Shell(CacheDir) + "/xdg"},
	// Gradle's user home (qits-4186): its dependency cache and wrapper
	// dists. ci-slot makes /caches/gradle, but nothing mounts a volume there
	// in a release container, so the dependencies phase would fill a
	// directory the build never sees.
	{"GRADLE_USER_HOME", Shell(CacheDir) + "/gradle"},
}

// NodeGoCacheEnv is set by the runner to the directory of the Go cache that
// all release containers of a node share (qits-5474), named like the runner's
// slots.GoCacheEnv.
const NodeGoCacheEnv = "QITS_NODE_GO_CACHE"

// nodeGoCache points Go at today's directory of the node's Go cache, so that a
// request neither fetches nor compiles the libraries again. The runner deletes
// a day's directory 3 h after the day is over (UTC). Our own packages are
// compiled per request all the same: their path is in the cache's key, which is
// also why no test result of another request counts. Without the cache, or when
// this step's user cannot write there, the request's own stores stay.
//
// pnpm keeps its package details there too: a bump of qits-landing-app fetches
// 211 MB of them, 8 s, and 0.3 s with the cache. It asks the registry again
// for a version the cache does not name.
const nodeGoCache = "if [ -n \"${" + NodeGoCacheEnv + ":-}\" ]; then\n" +
	"  qits_go_day=\"$" + NodeGoCacheEnv + "/$(date -u +%Y%m%d)\"\n" +
	"  if mkdir -p -- \"$qits_go_day/mod\" \"$qits_go_day/build\" 2>/dev/null && [ -w \"$qits_go_day/mod\" ] && [ -w \"$qits_go_day/build\" ]; then\n" +
	"    export GOMODCACHE=\"$qits_go_day/mod\" GOCACHE=\"$qits_go_day/build\"\n" +
	"  else\n" +
	"    echo \"qits-release: the node's Go cache cannot be written; this step uses the request's own\" >&2\n" +
	"  fi\n" +
	"  if mkdir -p -- \"$qits_go_day/pnpm\" 2>/dev/null && [ -w \"$qits_go_day/pnpm\" ]; then\n" +
	"    export npm_config_cache_dir=\"$qits_go_day/pnpm\" pnpm_config_cache_dir=\"$qits_go_day/pnpm\"\n" +
	"  fi\n" +
	"fi\n"

// GoTmpEnv is set by the runner to a directory in memory of a release
// container (qits-5474), named like the runner's slots.GoTmpEnv.
const GoTmpEnv = "QITS_GO_TMP"

// goTmp lets go build in memory: it writes every result and every test program
// there first and deletes it right after. The go command reads the directory
// from its own settings file (GOENV), so the tests do not get it: t.TempDir
// follows a GOTMPDIR in the environment, and what the tests make belongs on
// the disk (qits-5514). The directory is named by the step's shell, so what a
// killed step left is found, and no longer takes memory, once that process is
// gone; a step that ends removes its own.
const goTmp = "if [ -n \"${" + GoTmpEnv + ":-}\" ] && [ -w \"$" + GoTmpEnv + "\" ]; then\n" +
	"  for qits_go_left in \"$" + GoTmpEnv + "\"/step.*; do\n" +
	"    [ ! -d \"$qits_go_left\" ] || kill -0 \"${qits_go_left##*.}\" 2>/dev/null || rm -rf -- \"$qits_go_left\"\n" +
	"  done\n" +
	"  qits_go_tmp=\"$" + GoTmpEnv + "/step.$$\"\n" +
	"  if mkdir -p -- \"$qits_go_tmp\"; then\n" +
	"    {\n" +
	"      cat -- \"${GOENV:-${XDG_CONFIG_HOME:-${HOME:-/nonexistent}/.config}/go/env}\" 2>/dev/null || true\n" +
	"      printf '\\nGOTMPDIR=%s\\n' \"$qits_go_tmp\"\n" +
	"    } > \"$qits_go_tmp/env\"\n" +
	"    export GOENV=\"$qits_go_tmp/env\"\n" +
	"  fi\n" +
	"fi\n"

// GoModulePrefixEnv is the prefix of the platform's own Go modules, for a step
// of a platform where it is not qits.$QITS_DOMAIN (qits-4823).
const GoModulePrefixEnv = "QITS_GO_MODULE_PREFIX"

// HadDeployedPactsEnv tells a declared build step whether this platform once
// had a deployed consumer's pact for its repository (qits-4846): "true" from
// the fold on that first fetched one, else "false". Only qits-release's
// database decides it.
const HadDeployedPactsEnv = "QITS_HAD_DEPLOYED_PACTS"

// ForeignPackagesEnv tells `check lockfile origins` of a request of the
// project qits the go and npm artifacts that repositories of other projects
// release (qits-5177): a JSON array of {ecosystem, name, repository,
// project}, "[]" when there are none (origins.EncodePackages). A file of
// the worktree that names one fails the step.
const ForeignPackagesEnv = "QITS_FOREIGN_PACKAGES"

// ForeignPackagesUnknownEnv is set in its place when qits-release could not
// read them: why, in a few words. The step says so and passes on the
// origins alone, so a qits-maintenance that is down can still release.
const ForeignPackagesUnknownEnv = "QITS_FOREIGN_PACKAGES_UNKNOWN"

// EnvVar is one exported variable. Value is shell text inside double
// quotes.
type EnvVar struct {
	Name, Value string
}

// The environment a step container gets from the runner of a plan
// (features qits-3376, qits-3377, qits-3379). The archetype scripts read
// the same names the qits-ci steps read, so they did not change.
var StepEnv = []string{
	RootEnv,                                                            // the root of the request's volume, as the step sees it
	"QITS_WORKTREE",                                                    // the worktree the step runs in
	"QITS_DOMAIN",                                                      // the platform's public domain
	GoModulePrefixEnv,                                                  // the prefix of the platform's Go modules, only where it is not qits.$QITS_DOMAIN
	"QITS_TOKEN",                                                       // the step's bearer
	"QITS_TOKEN_SUBJECT",                                               // its subject
	"QITS_PUBLISH_TOKEN_COMMAND",                                       // prints a fresh token
	"QITS_CI_REPO_NAME",                                                // the repository's name
	"QITS_CI_PROJECT_ID",                                               // its project's UUID: with the name, where the node git mirror keeps its objects
	"QITS_CI_REPOSITORY_URL",                                           // its git URL on the githost
	"QITS_CI_BRANCH",                                                   // the branch of the worktree: the source, or rel/<request>/fold
	"QITS_CI_SHA",                                                      // the commit it is at
	HadDeployedPactsEnv,                                                // build only: whether this platform once had a deployed consumer's pact for the repository
	ForeignPackagesEnv,                                                 // check lockfile origins of a qits request only: the go and npm artifacts of other projects (qits-5177)
	ForeignPackagesUnknownEnv,                                          // or, in its place, why they are not known
	"QITS_VERSION",                                                     // publish only: the release version, also the tag
	"QITS_APK_VERSION_CODE",                                            // publish only: the release's Android versionCode (apkversion.FromCalver)
	AndroidKeystoreEnv + "_FILE", AndroidKeystorePasswordEnv + "_FILE", // sign apk only: the platform's keystore (base64) and password, as secret files (qits-4187)
	AndroidCertificateEnv, SignApkPathsEnv, // sign apk only: the stored certificate SHA-256, the apk artifacts' paths
	DaemonSigningKeyEnv + "_FILE", // publish-artifacts only: the Ed25519 daemon signing seed (base64), as a secret file (qits-6018)
	"QITS_IMAGE_REPOSITORY",                                                                              // the image namespace (qits)
	"QITS_MAVEN_REPOSITORY_URL", "QITS_MAVEN_CENTRAL_URL", "QITS_NPM_REGISTRY_URL", "QITS_NPM_PROXY_URL", // reads, may name the node's mirror
	"GOPROXY", "GONOSUMDB", "GOAUTH",
	"QITS_MAVEN_GOOGLE_URL", // the Google Maven read (Gradle's init script), may name the node's mirror
	"QITS_NODE_GOPROXY",     // set by the runner on a release lease: the node's Go module mirror, which go-origins.sh admits in GOPROXY
	"QITS_NODE_GIT_URL",     // set by the runner on a release lease: the node's git mirror, http://<IPv4>:<port>/git/, which checkout.sh fetches from first, with no credential
	"QITS_NODE_GIT_OBJECTS", // set by the runner on a request's lease that names its repository: that repository's mirrored objects, mounted read-only (NodeGitObjects)
	"QITS_NODE_GIT_MIRROR",  // set by the runner on the preparer: the whole node git mirror, mounted read-only at NodeGitDir
	ConfineGitEnv,           // the platform's checkout steps only, and only "false": git runs without the kernel's confinement (within.sh)
	// Never BUILDKIT_HOST: qits-system and the runner refuse a release lease
	// that carries it, so a buildkit step stays OWED (docs/release-dsl.md,
	// "Image builds").
}

// NodeGitDir is where the runner mounts its node git mirror, read-only
// (qits-3545): whole in the preparer (QITS_NODE_GIT_MIRROR), and one
// repository's objects in a request's lease (QITS_NODE_GIT_OBJECTS), at the
// same path in both.
const NodeGitDir = "/qits-node-git"

// NodeGitObjects is the path of a repository's mirrored objects, which the
// checkout names as its store's alternate when the path is there.
func NodeGitObjects(projectID, name string) string {
	return NodeGitDir + "/" + projectID + "/" + name + ".git/objects"
}
