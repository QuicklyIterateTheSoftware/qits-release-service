package automations

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/dsl"
)

// The fold's fetch from the githost into the request's object store
// (qits-5087). A store that holds something is fetched into as it is. An
// empty one (a volume made anew) never gets the repository's whole history:
// where this container sees the node git mirror's copy of the repository,
// the store borrows its objects, as the checkout does (checkout.sh), and the
// githost sends only what the mirror lacks; else only the branch's head and
// its parents come, and the store is shallow until the next checkout of a
// worktree that is no release's completes it.

// nodeGitDir is where the preparer sees the node git mirror; a test's own.
var nodeGitDir = dsl.NodeGitDir

// foldDepth covers the fold and a release commit on it.
const foldDepth = "--depth=2"

// fetchPauses are the waits before a fetch that was cut off runs again.
var fetchPauses = []time.Duration{3 * time.Second, 6 * time.Second, 12 * time.Second}

var (
	projectRule  = regexp.MustCompile(`^[0-9a-f]{8}-([0-9a-f]{4}-){3}[0-9a-f]{12}$`)
	repoNameRule = regexp.MustCompile(`^[A-Za-z0-9_-][A-Za-z0-9._-]{0,99}$`)
	// refusedRule is an answer that stays: a refusal, a repository, a ref
	// or a commit that is not there, a full disk.
	refusedRule = regexp.MustCompile(`(?i)returned error: 4(0[0-79]|1\d|2[0-8])|authentication failed|repository .* not found|couldn't find remote ref|not our ref|no space left`)
	// cutOffRule is a connection or a githost that went away meanwhile:
	// qits_retry's rule (dsl, retry.sh), and index-pack cut short.
	cutOffRule = regexp.MustCompile(`(?i)returned error: (5\d\d|429|408)|service unavailable|bad gateway|gateway time-?out|could not resolve host|failed to connect|connection (refused|reset|timed out)|operation timed out|early eof|invalid index-pack output|rpc failed|empty reply|remote end hung up|unexpected disconnect|ssl_error_syscall|curl: \((6|7|28|35|52|55|56)\)`)
)

// fetchFold fetches the githost's branch src into the store's ref dst, and
// tries again after a cut-off, all within r.timeout. Where the store borrowed
// from a mirror that is not here, it first makes the store whole without it
// (qits-5090, lost.go).
func (r *repo) fetchFold(getenv func(string) string, withToken []string, remote, src, dst string, stderr io.Writer) error {
	r.end = time.Now().Add(r.timeout)
	defer func() { r.end, r.intact = time.Time{}, nil }()
	fetch := func(what string, opts ...string) error {
		args := append([]string{"fetch", "--quiet", "--no-tags", "--no-write-fetch-head"}, opts...)
		return r.fetchAgain(withToken, append(args, remote, what), stderr)
	}

	tried, err := r.restoreLost()
	if err != nil {
		return err
	}
	shallow, err := r.prepareStore(getenv)
	if err != nil {
		return err
	}
	var opts []string
	if shallow {
		opts = append(opts, foldDepth)
	}
	gone := r.mirrorGone()
	if !gone && !tried {
		return fetch("+"+src+":"+dst, opts...)
	}

	if gone {
		fmt.Fprintln(stderr, "qits-release: the node mirror's objects are not mounted here; the store fetches what it borrowed")
		opts = append(opts, "--refetch")
	}
	lost, err := r.takeOut()
	if err != nil {
		return err
	}
	if err := fetch("+"+src+":"+dst, opts...); err != nil {
		return err
	}
	if err := r.bringBack(lost, dst, func(commit string) error { return fetch(commit) }, stderr); err != nil {
		return err
	}
	// The record first: with the line still there, a step killed in between
	// repairs again. A record alone would put back what the githost lacks.
	if err := r.remove(filepath.Join(r.dir, lostFile)); err != nil || !gone {
		return err
	}
	return r.remove(r.alternates())
}

// fetchAgain runs a fetch, again after a cut-off.
func (r *repo) fetchAgain(withToken, args []string, stderr io.Writer) error {
	for try := 0; ; try++ {
		_, err := r.gitWith(withToken, args...)
		if err == nil || !cutOff(err) || try == len(fetchPauses) || time.Until(r.end) <= fetchPauses[try] {
			return err
		}
		fmt.Fprintf(stderr, "qits-release: the fetch from the githost was cut off; trying again in %s: %s\n",
			fetchPauses[try], redact(err.Error()))
		time.Sleep(fetchPauses[try])
	}
}

// prepareStore says whether the fetch is to be shallow: into an empty store
// with no mirror to borrow from, or into one that is shallow already. An
// empty store borrows the mirror where it is there. A store with history is
// left alone: a depth would cut it.
func (r *repo) prepareStore(getenv func(string) string) (shallow bool, err error) {
	// The default format reads the object, which the store may lack (qits-5090).
	refs, err := r.git(nil, "for-each-ref", "--count=1", "--format=%(refname)")
	if err != nil {
		return false, nil // no store: the fetch says so
	}
	if len(refs) > 0 {
		fi, err := os.Stat(filepath.Join(r.dir, "shallow"))
		shallow = err == nil && fi.Size() > 0
	} else {
		alternates := r.alternates()
		if mirror := mirrorOf(getenv); mirror != "" {
			if err := os.MkdirAll(filepath.Dir(alternates), 0o755); err != nil {
				return false, err
			}
			return false, os.WriteFile(alternates, []byte(mirror+"/objects\n"), 0o644)
		}
		// What a checkout that failed borrowed, and this container lacks.
		if err := os.Remove(alternates); err != nil && !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
		shallow = true
	}
	if shallow {
		// One step writes the store at a time, so a lock here is one a
		// killed fetch left.
		if err := os.Remove(filepath.Join(r.dir, "shallow.lock")); err != nil && !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
	}
	return shallow, nil
}

// mirrorOf is the node git mirror's copy of the step's repository where this
// container sees all of it, its refs too; else "".
func mirrorOf(getenv func(string) string) string {
	project, name := getenv("QITS_CI_PROJECT_ID"), getenv("QITS_CI_REPO_NAME")
	if !projectRule.MatchString(project) || !repoNameRule.MatchString(name) || strings.Contains(name, "..") {
		return ""
	}
	dir := filepath.Join(nodeGitDir, project, name+".git")
	for _, p := range []string{"HEAD", "objects"} {
		if _, err := os.Stat(filepath.Join(dir, p)); err != nil {
			return ""
		}
	}
	return dir
}

// cutOff says whether a git call failed on its way, so that the same call
// may succeed.
func cutOff(err error) bool {
	var ge *gitError
	return errors.As(err, &ge) && !refusedRule.MatchString(ge.stderr) && cutOffRule.MatchString(ge.stderr)
}
