package automations

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// hardened is the only git configuration a git call of the commit and push
// commands reads: none from the system, the user or the environment, and
// nothing that runs a program: hooks, fsmonitor, ssh, the file and ext
// protocols, credential helpers and filters are off. The repository they
// run in is a new one in the container's /tmp; the volume's object store
// is read through it as data (an alternate), never as a repository.
var hardened = []string{
	"-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "-c", "core.sshCommand=false",
	"-c", "protocol.allow=never", "-c", "protocol.https.allow=always", "-c", "protocol.file.allow=never",
	"-c", "protocol.ext.allow=never", "-c", "core.alternateRefsCommand=true", "-c", "credential.helper=",
	"-c", "gc.auto=0", "-c", "maintenance.auto=false", "-c", "core.symlinks=true", "-c", "core.untrackedCache=false",
	"-c", "core.attributesFile=/dev/null", "-c", "core.excludesFile=/dev/null", "-c", "submodule.recurse=false",
	"-c", "diff.external=", "-c", "core.pager=cat", "-c", "core.autocrlf=false", "-c", "core.safecrlf=false",
}

// gitEnv is a clean environment for git: nothing of the step's own, so no
// token and no GIT_* variable reaches it, and no configuration file is read.
func gitEnv(extra ...string) []string {
	return append([]string{
		"PATH=" + os.Getenv("PATH"), "HOME=/nonexistent", "LANG=C.UTF-8",
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0",
	}, extra...)
}

// repo is a bare repository of this container, made for one command, whose
// object store borrows the volume's (alternates).
type repo struct {
	dir string
	// env is added to every call (the work tree and index for the commit).
	env []string
	// timeout bounds each call.
	timeout time.Duration
}

// newRepo makes a bare repository in a new directory under tmp that reads
// store's objects as an alternate.
func newRepo(tmp, store string) (*repo, error) {
	dir, err := os.MkdirTemp(tmp, "qits-automation-")
	if err != nil {
		return nil, err
	}
	r := &repo{dir: dir, timeout: 10 * time.Minute}
	if _, err := r.git(nil, "init", "--quiet", "--bare", "--template=", dir); err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(dir, "objects", "info"), 0o700); err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(dir, "objects", "info", "alternates"), []byte(filepath.Join(store, "objects")+"\n"), 0o600); err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	return r, nil
}

func (r *repo) close() { os.RemoveAll(r.dir) }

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
