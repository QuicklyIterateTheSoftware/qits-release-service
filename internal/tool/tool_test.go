package tool

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Worktree opens only a worktree of the volume, by a clean path; ReadFile
// reads a file of it within a bound, and refuses a link out, a directory
// and a file over the bound. A missing file is no error.
func TestWorktreeAndReadFile(t *testing.T) {
	volume := t.TempDir()
	fold := filepath.Join(volume, "fold")
	if err := os.MkdirAll(filepath.Join(fold, "dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	for p, s := range map[string]string{filepath.Join(fold, "a.txt"): "abc", filepath.Join(volume, "secret"): "s"} {
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(volume, "secret"), filepath.Join(fold, "out")); err != nil {
		t.Fatal(err)
	}
	open := func(dir string) (int, string) {
		var errs bytes.Buffer
		root, code := Worktree(func(string) string { return dir }, &errs)
		if root != nil {
			root.Close()
		}
		return code, errs.String()
	}
	for _, bad := range []string{"", "fold", volume + "/other", volume + "/x/../fold", volume + "/src/.hidden"} {
		if code, errs := open(bad); code != 2 || !strings.Contains(errs, "not a worktree") {
			t.Fatalf("%q: %d %q", bad, code, errs)
		}
	}
	if code, errs := open(volume + "/auto/gone"); code != 1 || !strings.Contains(errs, "cannot be opened") {
		t.Fatalf("%d %q", code, errs)
	}
	root, code := Worktree(func(string) string { return fold }, &bytes.Buffer{})
	if code != 0 {
		t.Fatal(code)
	}
	defer root.Close()
	if b, err := ReadFile(root, "a.txt", 3); err != nil || string(b) != "abc" {
		t.Fatalf("%q %v", b, err)
	}
	if b, err := ReadFile(root, "none.txt", 3); err != nil || b != nil {
		t.Fatalf("%q %v", b, err)
	}
	if _, err := ReadFile(root, "a.txt", 2); !errors.Is(err, ErrTooLarge) {
		t.Fatal(err)
	}
	if _, err := ReadFile(root, "dir", 2); err == nil || !strings.Contains(err.Error(), "not a file") {
		t.Fatal(err)
	}
	if _, err := ReadFile(root, "out", 10); err == nil {
		t.Fatal("a link out of the worktree was read")
	}
}

// Secret reads a secret from the file <key>_FILE names (qits-3510), else
// from the variable; an unreadable file is no secret.
func TestSecret(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "QITS_TOKEN")
	if err := os.WriteFile(file, []byte("from-file\n"), 0o400); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"QITS_TOKEN": "from-env", "QITS_TOKEN_FILE": file}
	getenv := func(k string) string { return env[k] }
	if got := Secret(getenv, "QITS_TOKEN"); got != "from-file" {
		t.Fatalf("%q", got)
	}
	env["QITS_TOKEN_FILE"] = ""
	if got := Secret(getenv, "QITS_TOKEN"); got != "from-env" {
		t.Fatalf("%q", got)
	}
	env["QITS_TOKEN_FILE"] = filepath.Join(dir, "gone")
	if got := Secret(getenv, "QITS_TOKEN"); got != "" {
		t.Fatalf("%q", got)
	}
}
