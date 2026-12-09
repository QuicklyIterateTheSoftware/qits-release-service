package dsl

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/testkit/gitserver"
)

// The store's config and HEAD are the checkout's own text.
func TestTheStoreTextIsTheCheckouts(t *testing.T) {
	script := platformScript("checkout.sh")
	if !strings.Contains(script, "qits_store_config='"+StoreConfig+"'") || !strings.Contains(script, "qits_store_head='"+StoreHead+"'") {
		t.Fatal("checkout.sh writes another config or HEAD than dsl.StoreConfig and dsl.StoreHead")
	}
}

// Only a UUID and a repository name make a borrow line.
func TestBorrowLine(t *testing.T) {
	if got := BorrowLine(borrowProject, "qits-x"); got != "/qits-node-git/"+borrowProject+"/qits-x.git/objects" {
		t.Fatal(got)
	}
	for _, c := range [][2]string{{"qits", "qits-x"}, {borrowProject, ""}, {borrowProject, "../x"}, {borrowProject, "a..b"},
		{borrowProject, ".x"}, {strings.ToUpper(borrowProject), "x"}, {borrowProject, strings.Repeat("x", 101)}} {
		if got := BorrowLine(c[0], c[1]); got != "" {
			t.Fatalf("%v: %q", c, got)
		}
	}
}

// CheckStore takes a store as the checkout leaves it, borrowing or not,
// and names every change the checkout's own check puts back.
func TestCheckStore(t *testing.T) {
	srv := gitserver.New(t)
	repo := srv.Repo(t, "qits", "qits-x")
	sha := repo.Commit(fold, "f", "1\n")
	node := newNodeGit(t, repo)
	v := newVolume(t, srv).borrowing(node)
	if out, code := v.checkoutOf(repo.URL, fold, sha, "/workspace/fold"); code != 0 {
		t.Fatalf("(%d):\n%s", code, out)
	}
	store := v.root + "/git"
	if err := CheckStore(store, node.objects()); err != nil {
		t.Fatal(err)
	}
	if err := CheckStore(store, ""); err == nil || !strings.Contains(err.Error(), "an alternate other than") {
		t.Fatalf("a line while nothing is borrowed: %v", err)
	}
	write(t, store+"/config.lock", "x", 0o644)
	if err := CheckStore(store, node.objects()); err != nil {
		t.Fatalf("git's lock file: %v", err)
	}
	if err := CheckStore(filepath.Join(t.TempDir(), "none"), ""); err == nil {
		t.Fatal("no store")
	}
	for name, c := range map[string]struct {
		plant func()
		want  string
	}{
		"hooks":          {func() { write(t, store+"/hooks/pre-push", "x", 0o755) }, "holds hooks"},
		"info":           {func() { write(t, store+"/info/grafts", sha+"\n", 0o644) }, "holds info"},
		"a link":         {func() { os.Symlink("/etc", store+"/refs2") }, "holds refs2"},
		"objects a file": {func() { os.RemoveAll(store + "/objects"); write(t, store+"/objects", "x", 0o644) }, "holds objects"},
		"a config":       {func() { write(t, store+"/config", StoreConfig+"\n[core]\n\thooksPath = /x\n", 0o644) }, "a config"},
		"a FIFO config":  {func() { os.Remove(store + "/config"); syscall.Mkfifo(store+"/config", 0o644) }, "holds config"},
		"a HEAD":         {func() { write(t, store+"/HEAD", "ref: refs/heads/main\n", 0o644) }, "a HEAD"},
		"http":           {func() { write(t, store+"/objects/info/http-alternates", "http://x/\n", 0o644) }, "http alternate"},
		"another line":   {func() { write(t, store+"/objects/info/alternates", "/elsewhere\n", 0o644) }, "an alternate other than"},
		"a tail":         {func() { write(t, store+"/objects/info/alternates", node.objects()+"\n/x\n", 0o644) }, "an alternate other than"},
	} {
		saved := copyDir(t, store)
		c.plant()
		if err := CheckStore(store, node.objects()); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("%s: %v", name, err)
		}
		os.RemoveAll(store)
		restoreDir(t, saved, store)
	}
}

// copyDir copies dir into a new temporary directory and answers it.
func copyDir(t *testing.T, dir string) string {
	t.Helper()
	to := filepath.Join(t.TempDir(), "copy")
	if err := os.CopyFS(to, os.DirFS(dir)); err != nil {
		t.Fatal(err)
	}
	return to
}

// restoreDir puts a copy back at dir.
func restoreDir(t *testing.T, from, dir string) {
	t.Helper()
	if err := os.CopyFS(dir, os.DirFS(from)); err != nil {
		t.Fatal(err)
	}
}
