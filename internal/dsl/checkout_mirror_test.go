package dsl

import (
	"crypto/rand"
	"fmt"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/testkit/gitserver"
)

// bytesSince is what the server sent in its answers from request n on.
func bytesSince(s *gitserver.Server, n int) int {
	total := 0
	for _, r := range s.Served()[n:] {
		total += r.Bytes
	}
	return total
}

// big commits 1 MiB that does not compress, so a full download shows.
func big(t *testing.T, repo *gitserver.Repo, branch, path string) string {
	t.Helper()
	b := make([]byte, 1<<20)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return repo.Commit(branch, path, fmt.Sprintf("%x", b))
}

const fold = "rel/x-rr-1/fold"

// The script takes no lock on the volume: qits-release orders the steps that
// write a request's store (internal/checkout). A lock path planted there, as
// a file, a link, a FIFO or a directory, is neither opened nor changed, and
// a checkout beside it neither waits nor fails.
func TestACheckoutOpensNoLockOnTheVolume(t *testing.T) {
	t.Parallel()
	if script := platformScript("checkout.sh"); strings.Contains(script, "flock") || strings.Contains(script, ".store.") {
		t.Fatal("checkout.sh names a lock on the volume")
	}
	srv := gitserver.New(t)
	repo := srv.Repo(t, "qits", "qits-x")
	sha := repo.Commit(fold, "f", "1\n")
	for name, plant := range map[string]func(path string) error{
		"file": func(p string) error { return os.WriteFile(p, []byte("held\n"), 0o644) },
		"link": func(p string) error { return os.Symlink("/nonexistent/qits-lock", p) },
		"fifo": func(p string) error { return syscall.Mkfifo(p, 0o644) },
		"dir":  func(p string) error { return os.Mkdir(p, 0o755) },
	} {
		t.Run(name, func(t *testing.T) {
			v := newVolume(t, srv)
			var planted []string
			for _, lock := range []string{"/.store.flock", "/.store.lock"} {
				if err := plant(v.root + lock); err != nil {
					t.Fatal(err)
				}
				planted = append(planted, v.root+lock)
			}
			before := map[string]os.FileInfo{}
			for _, p := range planted {
				fi, err := os.Lstat(p)
				if err != nil {
					t.Fatal(err)
				}
				before[p] = fi
			}
			start := time.Now()
			out, code := v.checkout(repo.URL, fold, sha, "/workspace/fold")
			if code != 0 || time.Since(start) > 10*time.Second {
				t.Fatalf("(%d, %v):\n%s", code, time.Since(start), out)
			}
			for _, p := range planted {
				fi, err := os.Lstat(p)
				if err != nil || fi.Mode() != before[p].Mode() || fi.Size() != before[p].Size() || !fi.ModTime().Equal(before[p].ModTime()) {
					t.Fatalf("%s was changed: %v", p, err)
				}
			}
			if _, err := os.Lstat("/nonexistent/qits-lock"); err == nil {
				t.Fatal("a lock link was followed")
			}
		})
	}
}
