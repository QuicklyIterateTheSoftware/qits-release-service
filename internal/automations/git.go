package automations

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

// hardened is the only git configuration a git call of the publish step
// reads: none from the system, the user or the environment, and nothing
// that runs a program: hooks, fsmonitor, ssh, the file and ext protocols,
// credential helpers and filters are off, and every object fetched is
// checked. Every call runs in the request's object store (qits-3545),
// checked first (dsl.CheckStore), or in a test's repository of /tmp.
var hardened = []string{
	"-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "-c", "core.sshCommand=false",
	"-c", "protocol.allow=never", "-c", "protocol.https.allow=always", "-c", "protocol.file.allow=never",
	"-c", "protocol.ext.allow=never", "-c", "core.alternateRefsCommand=true", "-c", "credential.helper=",
	"-c", "gc.auto=0", "-c", "maintenance.auto=false", "-c", "core.untrackedCache=false",
	"-c", "core.attributesFile=/dev/null", "-c", "core.excludesFile=/dev/null", "-c", "submodule.recurse=false",
	"-c", "diff.external=", "-c", "core.pager=cat", "-c", "core.autocrlf=false", "-c", "core.safecrlf=false",
	"-c", "core.commitGraph=false", "-c", "fetch.fsckObjects=true", "-c", "transfer.fsckObjects=true",
}

// gitEnv is a clean environment for git: nothing of the step's own, so no
// token and no GIT_* variable reaches it, no configuration file is read and
// no replace ref is honoured.
func gitEnv(extra ...string) []string {
	return append([]string{
		"PATH=" + os.Getenv("PATH"), "HOME=/nonexistent", "LANG=C.UTF-8",
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0", "GIT_NO_REPLACE_OBJECTS=1",
	}, extra...)
}

// repo is a bare repository: the request's object store on the volume.
type repo struct {
	dir string
	// work holds the stage's file copies and its index, in the
	// container's /tmp: nothing but git's own objects and refs is written
	// into the store.
	work string
	// env is added to every call.
	env []string
	// timeout bounds each call.
	timeout time.Duration
}

// git runs git in the repository with stdin and answers its stdout.
func (r *repo) git(stdin []byte, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), r.timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", append(append([]string{}, hardened...), args...)...)
	cmd.Env = gitEnv(append([]string{"GIT_DIR=" + r.dir}, r.env...)...)
	cmd.Dir = r.dir
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var out, errs bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errs
	if err := cmd.Run(); err != nil {
		return out.Bytes(), fmt.Errorf("git %s: %v: %s", args[0], err, strings.TrimSpace(lastLine(errs.String())))
	}
	return out.Bytes(), nil
}

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		return s[i+1:]
	}
	return s
}
