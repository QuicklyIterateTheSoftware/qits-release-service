package tool

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// within fails the test when f does not end soon: a file it opened blocks.
func within(t *testing.T, what string, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); f() }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal(what + " blocks")
	}
}

// qits-4252: a named pipe in a file's or a directory's place, which nobody
// writes, is refused at once by every way a tool opens the worktree, and a
// file, a directory and a link that stays inside are read as before.
func TestAPipeHoldsNoToolUp(t *testing.T) {
	dir := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(dir, "pipe"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "file"), []byte("abc"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	for link, to := range map[string]string{"in": "file", "topipe": "pipe", "out": "/etc/passwd"} {
		if err := os.Symlink(to, filepath.Join(dir, link)); err != nil {
			t.Fatal(err)
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	fsys := FS(root)
	for _, name := range []string{"pipe", "topipe", "out"} {
		within(t, name, func() {
			if _, err := ReadFile(root, name, 10); err == nil || name != "out" && !strings.Contains(err.Error(), "is not a file") {
				t.Errorf("ReadFile(%s): %v", name, err)
			}
			if f, err := fsys.Open(name); err == nil || f != nil {
				t.Errorf("FS.Open(%s): %v %v", name, f, err)
			}
			if _, err := OpenDir(root, name); err == nil {
				t.Errorf("OpenDir(%s) opened it", name)
			}
		})
	}
	for _, name := range []string{"file", "in"} {
		if b, err := ReadFile(root, name, 3); err != nil || string(b) != "abc" {
			t.Errorf("%s: %q %v", name, b, err)
		}
		if b, err := fs.ReadFile(fsys, name); err != nil || string(b) != "abc" {
			t.Errorf("FS %s: %q %v", name, b, err)
		}
	}
	if b, err := ReadFile(root, "gone", 3); b != nil || err != nil {
		t.Errorf("a missing file: %q %v", b, err)
	}
	var walked []string
	if err := fs.WalkDir(fsys, ".", func(p string, _ fs.DirEntry, err error) error { walked = append(walked, p); return err }); err != nil ||
		strings.Join(walked, " ") != ". file in out pipe sub topipe" {
		t.Errorf("%v %v", walked, err)
	}
	if info, err := fs.Stat(fsys, "in"); err != nil || !info.Mode().IsRegular() {
		t.Errorf("%v %v", info, err)
	}
	if to, err := fs.ReadLink(fsys, "in"); err != nil || to != "file" {
		t.Errorf("%q %v", to, err)
	}
	if info, err := fs.Lstat(fsys, "in"); err != nil || info.Mode().IsRegular() {
		t.Errorf("%v %v", info, err)
	}
	if d, err := OpenDir(root, "sub"); err != nil {
		t.Error(err)
	} else {
		d.Close()
	}
	if _, err := fsys.Open("../x"); err == nil {
		t.Error("a path out of the tree was opened")
	}
}

// qits-5197: ReadDirNames lists a directory of the root sorted, answers
// nothing for one that is not there, and refuses a file, a pipe and a link
// out of the root.
func TestReadDirNames(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []string{"sub/b", "sub/a", "file"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, n)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, n), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := syscall.Mkfifo(filepath.Join(dir, "pipe"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(os.TempDir(), filepath.Join(dir, "out")); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if names, err := ReadDirNames(root, "sub"); err != nil || strings.Join(names, ",") != "a,b" {
		t.Fatalf("sub: %v %v", names, err)
	}
	if names, err := ReadDirNames(root, "gone"); err != nil || names != nil {
		t.Fatalf("gone: %v %v", names, err)
	}
	for _, n := range []string{"file", "pipe", "out"} {
		within(t, n, func() {
			if _, err := ReadDirNames(root, n); err == nil {
				t.Errorf("%s was listed", n)
			}
		})
	}
}
