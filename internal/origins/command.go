package origins

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
)

// Command is the name of the service binary's command that runs the check
// in a step container: `qits-release-service check-lockfile-origins`. The
// standing checkout runs it as a 0-MB platform step on every worktree, in
// a container that holds no token (feature qits-3377).
const Command = "check-lockfile-origins"

// worktreeRule is a worktree of the request's volume (the volume is
// /workspace in a step), as the step's prologue checks it too.
var worktreeRule = regexp.MustCompile(`^(/[A-Za-z0-9_-][A-Za-z0-9._-]*)+/(fold|(src|auto)/[A-Za-z0-9_-][A-Za-z0-9._-]{0,99})$`)

// Main runs the check on the worktree QITS_WORKTREE names, for the domain
// QITS_DOMAIN names, and answers the exit code: 0 when every lockfile
// resolves from the platform's registries, 1 when one does not or cannot
// be read, 2 when the environment is wrong. The worktree is opened as an
// os.Root, so no link reaches out of it. Both values come from the
// environment and are checked before use.
func Main(getenv func(string) string, stdout, stderr io.Writer) int {
	dir, domain := getenv("QITS_WORKTREE"), getenv("QITS_DOMAIN")
	if !worktreeRule.MatchString(dir) || filepath.Clean(dir) != dir {
		fmt.Fprintln(stderr, "qits-release: QITS_WORKTREE is not a worktree of the volume")
		return 2
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		fmt.Fprintln(stderr, "qits-release: the worktree cannot be opened:", err)
		return 1
	}
	defer root.Close()
	return run(root, domain, stdout, stderr)
}

// run checks the worktree root holds.
func run(root *os.Root, domain string, stdout, stderr io.Writer) int {
	n, err := Check(root.FS(), domain)
	if err != nil {
		fmt.Fprint(stderr, err.Error())
		fmt.Fprintln(stderr)
		return 1
	}
	fmt.Fprintf(stdout, "qits-release: %d lockfile(s) read; every one resolves from the platform's registries\n", n)
	return 0
}
