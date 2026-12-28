package dsl

import (
	"crypto/sha256"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/testkit/gitserver"
)

// treeHash is a digest of every path, mode and byte under dir.
func treeHash(t *testing.T, dir string) string {
	t.Helper()
	h := sha256.New()
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		_, _ = io.WriteString(h, strings.TrimPrefix(p, dir)+"\x00"+info.Mode().String()+"\x00")
		if info.Mode().IsRegular() {
			f, err := os.Open(p)
			if err != nil {
				return err
			}
			defer f.Close()
			_, err = io.Copy(h, f)
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(h.Sum(nil))
}

// A design question of qits-3377, answered with real git: can a request
// work on objects it only borrows from a read-only node mirror? Yes. Its
// own store names the mirror's objects as an alternate; a worktree, a
// commit, a derived branch made and reset, and a push to the githost's repository write
// only to the request's store. The mirror's directory, made unwritable, is
// byte for byte what it was.
func TestARequestStoreWorksOnReadOnlyBorrowedObjects(t *testing.T) {
	t.Parallel()
	srv := gitserver.New(t)
	repo := srv.Repo(t, "qits", "qits-x")
	big(t, repo, "main", "blob1")
	sha := repo.Commit(fold, "f", "1\n")
	mirror := filepath.Join(t.TempDir(), "qits-x.git")
	gitserver.Git(t, "", "clone", "--quiet", "--mirror", "--", repo.Bare(), mirror)
	gitserver.Git(t, mirror, "repack", "-a", "-d", "-q")
	chmod := func(add bool) {
		_ = filepath.WalkDir(mirror, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			info, _ := d.Info()
			mode := info.Mode().Perm() &^ 0o222
			if add {
				mode |= 0o200
			}
			return os.Chmod(p, mode)
		})
	}
	chmod(false)
	t.Cleanup(func() { chmod(true) })
	before := treeHash(t, mirror)

	store := filepath.Join(t.TempDir(), "git")
	gitserver.Git(t, "", "init", "--quiet", "--bare", store)
	write(t, store+"/objects/info/alternates", mirror+"/objects\n", 0o644)
	auth := strings.Replace(repo.URL, "https://", "https://x:"+gitserver.Token+"@", 1)
	ca := "http.sslCAInfo=" + srv.CAFile
	n := len(srv.Served())
	gitserver.Git(t, store, "-c", ca, "fetch", "--quiet", auth, "+refs/heads/"+fold+":refs/heads/"+fold)
	if got := bytesSince(srv, n); got > 4<<10 {
		t.Fatalf("the githost sent %d bytes for objects the mirror has", got)
	}
	wt := filepath.Join(t.TempDir(), "fold")
	gitserver.Git(t, store, "worktree", "add", "--quiet", "--detach", wt, sha)
	write(t, wt+"/f", "automation output\n", 0o644)
	gitserver.Git(t, wt, "commit", "--quiet", "-am", "an automation commit")
	gitserver.Git(t, wt, "branch", "rel/x-rr-1/auto", "HEAD")
	write(t, wt+"/g", "release\n", 0o644)
	gitserver.Git(t, wt, "add", "g")
	gitserver.Git(t, wt, "commit", "--quiet", "-m", "the release commit")
	gitserver.Git(t, wt, "tag", "2026.1208.1")
	gitserver.Git(t, wt, "reset", "--quiet", "--hard", "rel/x-rr-1/auto")
	gitserver.Git(t, wt, "branch", "-f", "rel/x-rr-1/auto", "2026.1208.1")
	// The test githost takes no push over HTTP, so the push goes to its repository directly.
	gitserver.Git(t, wt, "push", "--quiet", repo.Bare(), "rel/x-rr-1/auto:refs/heads/rel/x-rr-1/auto", "refs/tags/2026.1208.1")
	if repo.Head("rel/x-rr-1/auto") != gitserver.Git(t, wt, "rev-parse", "2026.1208.1^{commit}") {
		t.Fatal("the push did not land")
	}
	gitserver.Git(t, store, "fsck", "--no-progress", "--no-dangling")
	if treeHash(t, mirror) != before {
		t.Fatal("the read-only mirror was written")
	}
}
