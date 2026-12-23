package origins

import (
	"fmt"
	"io"
	"os"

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
func Main(getenv func(string) string, stdout, stderr io.Writer) int {
	root, code := tool.Worktree(getenv, stderr)
	if code != 0 {
		return code
	}
	defer root.Close()
	return run(root, getenv("QITS_DOMAIN"), getenv(dsl.GoModulePrefixEnv), stdout, stderr)
}

// run checks the worktree root holds.
func run(root *os.Root, domain, goModulePrefix string, stdout, stderr io.Writer) int {
	n, err := Check(tool.FS(root), domain, goModulePrefix)
	if err != nil {
		fmt.Fprint(stderr, err.Error())
		fmt.Fprintln(stderr)
		return 1
	}
	fmt.Fprintf(stdout, "qits-release: %d lockfile(s) read; every one resolves from the platform's registries\n", n)
	return 0
}
