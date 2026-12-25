package origins

import (
	"fmt"
	"io"
	"os"
	"strings"

	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/tool"
)

// Command is the name of the service binary's command that runs the check
// in a step container: `qits-release-service check-lockfile-origins`. The
// standing checkout runs it as a 0-MB platform step on every worktree, in
// a container that holds no token (feature qits-3377).
const Command = "check-lockfile-origins"

// Main runs the check on the worktree QITS_WORKTREE names, for the domain
// QITS_DOMAIN names and the module prefix QITS_GO_MODULE_PREFIX names, if any,
// and answers the exit code: 0 when every lockfile
// resolves from the platform's registries, 1 when one does not or cannot
// be read, 2 when the environment is wrong. The worktree is opened as an
// os.Root, so no link reaches out of it. The values come from the
// environment and are checked before use.
//
// QITS_FOREIGN_PACKAGES, where qits-release sets it (a request of the
// project qits, qits-5177), is the go and npm artifacts of other projects:
// a file that names one fails the step too. QITS_FOREIGN_PACKAGES_UNKNOWN
// says why qits-release could not tell them; the step then says so and
// checks the origins alone.
func Main(getenv func(string) string, stdout, stderr io.Writer) int {
	o := Options{Domain: getenv("QITS_DOMAIN"), GoModulePrefix: getenv(dsl.GoModulePrefixEnv)}
	if raw := getenv(dsl.ForeignPackagesEnv); raw != "" {
		foreign, err := ParsePackages(raw)
		if err != nil {
			fmt.Fprintf(stderr, "qits-release: %s is wrong: %v\n", dsl.ForeignPackagesEnv, err)
			return 2
		}
		o.Foreign = foreign
	} else if why := getenv(dsl.ForeignPackagesUnknownEnv); why != "" {
		fmt.Fprintf(stdout, "qits-release: modules of other projects not checked: %s\n", oneLine(why))
	}
	root, code := tool.Worktree(getenv, stderr)
	if code != 0 {
		return code
	}
	defer root.Close()
	return run(root, o, stdout, stderr)
}

// run checks the worktree root holds.
func run(root *os.Root, o Options, stdout, stderr io.Writer) int {
	counts, err := CheckWith(tool.FS(root), o)
	if err != nil {
		fmt.Fprint(stderr, err.Error())
		fmt.Fprintln(stderr)
		return 1
	}
	fmt.Fprintf(stdout, "qits-release: %d lockfile(s) read; every one resolves from the platform's registries\n", counts.Lockfiles)
	if o.Foreign != nil {
		fmt.Fprintf(stdout, "qits-release: %d manifest(s) and lockfile(s) read; none names any of the %d module(s) and package(s) of other projects\n",
			counts.Manifests, len(o.Foreign))
	}
	return 0
}

// oneLine is s on one line, at most 300 bytes: it is told by the
// environment and printed into the step's log.
func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 300 {
		s = s[:300] + "…"
	}
	return s
}
