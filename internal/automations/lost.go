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
)

// A store that borrowed the node git mirror's objects, and the mirror is not
// mounted here (qits-5090): what refs and worktree HEADs name may have been
// only in the mirror, and git's check after a fetch reads them all, so one
// that is not whole fails it. They are taken out of git's way before the
// fetch and brought back after it. The alternates line stays until all of it
// succeeded, so a step that runs again repeats the whole repair. The
// checkout does the same (checkout.sh) and shares the record.

const (
	// lostFile is the record in the store of what was taken out: a line
	// "<commit> <name>" each, the name a full ref or worktrees/<entry>/HEAD.
	lostFile = "qits-lost"
	// lostHead is what a worktree's HEAD holds meanwhile: no such ref exists.
	lostHead = "ref: refs/qits/lost\n"
	// checkMain is the checkout's own ref: it fetches it at every release.
	checkMain = "refs/qits/migration-check-main"
)

var (
	lostNameRule = regexp.MustCompile(`^(refs(/[^/.\x00-\x20\x7f][^/\x00-\x20\x7f]*)+|worktrees/[^/.\x00-\x20\x7f][^/\x00-\x20\x7f]*/HEAD)$`)
	// goneRule is a githost that does not have the commit asked for by id.
	goneRule = regexp.MustCompile(`(?i)not our ref|request for unadvertised object`)
)

type lostRef struct{ commit, name string }

func (l lostRef) isHead() bool { return strings.HasPrefix(l.name, "worktrees/") }

// mirrorGone says whether the store borrows from a directory that is not
// there. The checkout and prepareStore write one absolute path.
func (r *repo) mirrorGone() bool {
	b, err := os.ReadFile(r.alternates())
	line := strings.TrimSpace(string(b))
	if err != nil || line == "" {
		return false
	}
	_, err = os.Stat(line)
	return errors.Is(err, os.ErrNotExist)
}

func (r *repo) alternates() string { return filepath.Join(r.dir, "objects", "info", "alternates") }

// restoreLost puts back what an earlier try took out and did not bring back,
// whole or not, and says whether there was such a try. The record stays.
func (r *repo) restoreLost() (bool, error) {
	b, err := os.ReadFile(filepath.Join(r.dir, lostFile))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for _, line := range strings.Split(string(b), "\n") {
		commit, name, _ := strings.Cut(line, " ")
		if !shaRule.MatchString(commit) || !lostNameRule.MatchString(name) || strings.Contains(name, "..") {
			continue
		}
		if err := r.putBack(lostRef{commit, name}); err != nil {
			return true, err
		}
	}
	return true, nil
}

// putBack writes the ref or HEAD, unless it names something by now or its
// worktree is gone. It writes the file itself: git takes no ref to an object
// the store lacks.
func (r *repo) putBack(l lostRef) error {
	file := filepath.Join(r.dir, l.name)
	// One step writes the store at a time: a killed one left a lock.
	if err := r.remove(file + ".lock"); err != nil {
		return err
	}
	if l.isHead() {
		if b, ok := r.headOf(file); !ok || b != "" && b != lostHead {
			return nil
		}
	} else {
		if _, err := r.git(nil, "rev-parse", "--verify", "--quiet", l.name); err == nil || r.late() {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			return err
		}
	}
	return r.replace(file, l.commit+"\n")
}

// headOf reads a worktree's HEAD, never through a link.
func (r *repo) headOf(file string) (string, bool) {
	if fi, err := os.Lstat(filepath.Dir(file)); err != nil || !fi.IsDir() {
		return "", false
	}
	if fi, err := os.Lstat(file); err != nil || !fi.Mode().IsRegular() {
		return "", false
	}
	b, err := os.ReadFile(file)
	return string(b), err == nil
}

// replace writes a file of the store in one move.
func (r *repo) replace(file, content string) error {
	tmp := filepath.Join(r.dir, lostFile+".new")
	if err := os.WriteFile(tmp, []byte(content), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, file)
}

// late says whether the time of all calls is over (repo.end): a call that
// failed then says nothing about the store.
func (r *repo) late() bool { return !r.end.IsZero() && !time.Now().Before(r.end) }

// whole says whether the store holds all of a commit's history. What was
// found whole is not walked again.
func (r *repo) whole(commit string) (bool, error) {
	ask := commit + "\n"
	for _, c := range r.intact {
		ask += "^" + c + "\n"
	}
	if _, err := r.git([]byte(ask), "rev-list", "--objects", "--quiet", "--stdin"); err != nil {
		if r.late() {
			return false, err
		}
		return false, nil
	}
	r.intact = append(r.intact, commit)
	return true, nil
}

// takeOut finds every ref and worktree HEAD whose history is not whole,
// records them, and only then takes them out. Symbolic ones stay.
func (r *repo) takeOut() ([]lostRef, error) {
	out, err := r.git(nil, "for-each-ref", "--format=%(objectname) %(refname) %(symref)")
	if err != nil {
		return nil, err
	}
	var all []lostRef
	for _, line := range strings.Split(string(out), "\n") {
		if f := strings.Fields(line); len(f) == 2 {
			all = append(all, lostRef{f[0], f[1]})
		}
	}
	heads, err := filepath.Glob(filepath.Join(r.dir, "worktrees", "*", "HEAD"))
	if err != nil {
		return nil, err
	}
	for _, file := range heads {
		b, _ := r.headOf(file)
		if commit := strings.TrimSpace(b); shaRule.MatchString(commit) {
			all = append(all, lostRef{commit, "worktrees/" + filepath.Base(filepath.Dir(file)) + "/HEAD"})
		}
	}

	known := map[string]bool{} // a worktree's ref and HEAD name one commit
	var lost []lostRef
	var record strings.Builder
	for _, l := range all {
		ok, seen := known[l.commit]
		if !seen {
			if ok, err = r.whole(l.commit); err != nil {
				return nil, err
			}
			known[l.commit] = ok
		}
		if !ok {
			lost = append(lost, l)
			record.WriteString(l.commit + " " + l.name + "\n")
		}
	}
	if len(lost) == 0 {
		return nil, r.remove(filepath.Join(r.dir, lostFile))
	}
	if err := r.replace(filepath.Join(r.dir, lostFile), record.String()); err != nil {
		return nil, err
	}
	for _, l := range lost {
		if l.isHead() {
			err = r.replace(filepath.Join(r.dir, l.name), lostHead)
		} else {
			_, err = r.git(nil, "update-ref", "--no-deref", "-d", l.name)
		}
		if err != nil {
			return nil, err
		}
	}
	return lost, nil
}

// bringBack fetches by its id each commit that is still not whole, and puts
// its ref or HEAD back. One the githost no longer has is left out: its
// worktree's next checkout makes it anew. Any other failure ends it, and the
// next try finds the record.
func (r *repo) bringBack(lost []lostRef, dst string, fetch func(commit string) error, stderr io.Writer) error {
	var gone []lostRef
	for _, l := range lost {
		if l.name == dst || l.name == checkMain {
			continue
		}
		ok, err := r.whole(l.commit)
		if err != nil {
			return err
		}
		if !ok {
			// No depth, in a shallow store too: it would cut what other refs hold.
			var ge *gitError
			if err := fetch(l.commit); errors.As(err, &ge) && goneRule.MatchString(ge.stderr) {
				gone = append(gone, l)
				continue
			} else if err != nil {
				return err
			}
		}
		if err := r.putBack(l); err != nil {
			return err
		}
	}
	// A later one may have brought what a gone one lacked.
	for _, l := range gone {
		ok, err := r.whole(l.commit)
		if err != nil {
			return err
		}
		if ok {
			if err := r.putBack(l); err != nil {
				return err
			}
			continue
		}
		fmt.Fprintf(stderr, "qits-release: the githost no longer has %s (%s); the store goes on without it\n", l.commit, l.name)
	}
	return nil
}

func (r *repo) remove(file string) error {
	if err := os.Remove(file); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
