package automations

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

// fixed is the git configuration of every git call of these steps, beside
// the store's own: no credential helper (the token goes as a header,
// tokenEnv), no garbage collection in a store that borrows objects, and
// files read and written byte for byte. Every call runs in the request's
// object store (qits-3545), or in a test's repository.
var fixed = []string{
	"-c", "credential.helper=", "-c", "gc.auto=0", "-c", "maintenance.auto=false",
	"-c", "core.attributesFile=/dev/null", "-c", "core.autocrlf=false", "-c", "core.safecrlf=false",
	"-c", "core.pager=cat", "-c", "safe.directory=*",
}

// gitEnv is a clean environment for git: nothing of the step's own, so no
// token reaches it but as tokenEnv sets it.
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
	// timeout bounds each call, and end, where it is set, all of them.
	timeout time.Duration
	end     time.Time
	// intact are commits whose whole history the store holds (whole).
	intact []string
}

// git runs git in the repository with stdin and answers its stdout.
func (r *repo) git(stdin []byte, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), r.timeout)
	defer cancel()
	if !r.end.IsZero() {
		var stop context.CancelFunc
		ctx, stop = context.WithDeadline(ctx, r.end)
		defer stop()
	}
	cmd := exec.CommandContext(ctx, "git", append(append([]string{}, fixed...), args...)...)
	cmd.Env = gitEnv(append([]string{"GIT_DIR=" + r.dir}, r.env...)...)
	cmd.Dir = r.dir
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var out, errs bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errs
	if err := cmd.Run(); err != nil {
		said := alternatesRule.ReplaceAllString(errs.String(), "")
		return out.Bytes(), &gitError{fmt.Sprintf("git %s: %v: %s", args[0], err, strings.TrimSpace(lastLine(said))), said}
	}
	return out.Bytes(), nil
}

// alternatesRule is what each git process says of a store that borrows from
// a mirror that is not here (qits-5090): never why a call failed.
var alternatesRule = regexp.MustCompile(`(?m)^error: (unable to normalize alternate object path|object directory .* does not exist; check ).*\n?`)

// gitError is a failed git call: says ends in git's last line, stderr is all
// git said but alternatesRule's.
type gitError struct{ says, stderr string }

func (e *gitError) Error() string { return e.says }

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		return s[i+1:]
	}
	return s
}
