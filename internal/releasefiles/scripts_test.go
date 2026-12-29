package releasefiles

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

const (
	idA = "11111111-1111-4111-8111-111111111111"
	idB = "22222222-2222-4222-8222-222222222222"
)

// disk is a node's Root and Go cache, and beside them what no script may touch.
type disk struct {
	t              *testing.T
	root, go_, out string
}

func newDisk(t *testing.T) *disk {
	t.Helper()
	top := t.TempDir()
	d := &disk{t: t, root: top + "/releases", go_: top + "/go", out: top + "/outside"}
	for _, dir := range []string{d.root, d.go_, d.out + "/cache/pnpm/v11/files/00", d.out + "/build", d.out + "/git"} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	d.write(d.out+"/precious", "kept")
	d.write(d.out+"/build/precious", "kept")
	d.write(d.out+"/cache/pnpm/v11/files/00/precious", "kept")
	d.age(d.out+"/build/precious", 100*time.Hour)
	t.Cleanup(func() {
		for _, f := range []string{"/precious", "/build/precious", "/cache/pnpm/v11/files/00/precious"} {
			if b, err := os.ReadFile(d.out + f); err != nil || string(b) != "kept" {
				t.Errorf("a script left its directories: %s is %q, %v", f, b, err)
			}
		}
		// Go makes modules read-only, which only root does not mind.
		_ = exec.Command("chmod", "-R", "u+w", top).Run()
	})
	return d
}

func (d *disk) write(path, text string) {
	d.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		d.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		d.t.Fatal(err)
	}
}

func (d *disk) link(from, to string) {
	d.t.Helper()
	if err := os.Symlink(from, to); err != nil {
		d.t.Fatal(err)
	}
}

func (d *disk) hard(from, to string) {
	d.t.Helper()
	_ = os.MkdirAll(filepath.Dir(to), 0o755)
	if err := os.Link(from, to); err != nil {
		d.t.Fatal(err)
	}
}

func (d *disk) age(path string, by time.Duration) {
	d.t.Helper()
	at := time.Now().Add(-by)
	if err := os.Chtimes(path, at, at); err != nil {
		d.t.Fatal(err)
	}
}

func (d *disk) env(key, id string) map[string]string {
	return map[string]string{"QITS_FILES_ROOT": d.root, "QITS_FILES_GO": d.go_, "QITS_FILES_KEY": key, "QITS_FILES_ID": id, "QITS_FILES_STORE": storeOf(key),
		"QITS_FILES_USER": fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()), "QITS_FILES_DAY": "20261229", "QITS_FILES_GO_MINUTES": "180", "QITS_FILES_STORE_MINUTES": "1440"}
}

func (d *disk) try(script string, env map[string]string) (string, error) {
	cmd := exec.Command("bash", "-c", script)
	cmd.Dir, cmd.Env = "/", os.Environ()
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (d *disk) run(script, key, id string) string {
	d.t.Helper()
	out, err := d.try(script, d.env(key, id))
	if err != nil {
		d.t.Fatalf("the script failed: %v\n%s", err, out)
	}
	return strings.TrimSpace(out)
}

func there(path string) bool { _, err := os.Lstat(path); return err == nil }

func (d *disk) wants(there_ bool, paths ...string) {
	d.t.Helper()
	for _, p := range paths {
		if there(p) != there_ {
			d.t.Errorf("%s: there is %v, want %v", p, !there_, there_)
		}
	}
}

func links(t *testing.T, path string) int {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return int(fi.Sys().(*syscall.Stat_t).Nlink)
}

func TestMakeKeepsWhatIsThere(t *testing.T) {
	d := newDisk(t)
	if out := d.run(makeScript, "rel-a-rr-1", idA); out != "made" {
		t.Errorf("made: %q", out)
	}
	for _, dir := range []string{"", "/git"} {
		fi, err := os.Stat(d.root + "/rel-a-rr-1" + dir)
		if err != nil || fi.Mode().Perm() != 0o755 {
			t.Errorf("the directory%s: %v, %v", dir, fi, err)
		}
	}
	d.write(d.root+"/rel-a-rr-1/fold/main.go", "work")
	d.run(makeScript, "rel-a-rr-1", idA)
	d.wants(true, d.root+"/rel-a-rr-1/fold/main.go")
}

// Everything in the place of a directory that a script is to make, move or delete may
// be a link that a step made.
func TestScriptsGoThroughNoLink(t *testing.T) {
	const key = "rel-a-rr-1"
	for name, c := range map[string]struct {
		script string
		plant  func(d *disk)
		fails  bool
	}{
		"make: the directory":  {makeScript, func(d *disk) { d.link(d.out, d.root+"/"+key) }, true},
		"make: its git store":  {makeScript, func(d *disk) { d.write(d.root+"/"+key+"/x", ""); d.link(d.out, d.root+"/"+key+"/git") }, true},
		"make: the ended ones": {makeScript, func(d *disk) { d.link(d.out, d.root+"/.purged") }, true},
		"make: the stores":     {makeScript, func(d *disk) { d.link(d.out, d.root+"/.pnpm") }, false},
		"make: the store":      {makeScript, func(d *disk) { d.write(d.root+"/.pnpm/x", ""); d.link(d.out+"/cache/pnpm", d.root+"/.pnpm/a") }, false},
		"make: a version": {makeScript, func(d *disk) {
			d.write(d.root+"/.pnpm/a/x", "")
			d.link(d.out+"/cache/pnpm/v11", d.root+"/.pnpm/a/v11")
		}, false},
		"make: its files": {makeScript, func(d *disk) {
			d.write(d.root+"/.pnpm/a/v11/x", "")
			d.link(d.out+"/cache/pnpm/v11/files", d.root+"/.pnpm/a/v11/files")
		}, false},
		"move: the directory":    {moveScript, func(d *disk) { d.link(d.out, d.root+"/"+key) }, false},
		"delete: the ended ones": {deleteScript, func(d *disk) { d.link(d.out, d.root+"/.purged") }, true},
		"delete: the directory":  {deleteScript, func(d *disk) { d.write(d.root+"/.purged/x", ""); d.link(d.out, d.root+"/.purged/"+key+"."+idA) }, false},
		"delete: links in it": {deleteScript, func(d *disk) {
			e := d.root + "/.purged/" + key + "." + idA
			d.write(e+"/x", "")
			d.link(d.out, e+"/node_modules")
			d.link("/", e+"/all")
		}, false},
		"delete: its cache": {deleteScript, func(d *disk) {
			e := d.root + "/.purged/" + key + "." + idA
			d.write(e+"/x", "")
			d.hard(d.out+"/cache/pnpm/v11/files/00/precious", e+"/node_modules/x")
			d.link(d.out+"/cache", e+"/cache")
		}, false},
		"delete: its store": {deleteScript, func(d *disk) {
			e := d.root + "/.purged/" + key + "." + idA
			d.write(e+"/cache/x", "")
			d.hard(d.out+"/cache/pnpm/v11/files/00/precious", e+"/node_modules/x")
			d.link(d.out+"/cache/pnpm", e+"/cache/pnpm")
		}, false},
		"sweep: the stores":         {sweepScript, func(d *disk) { d.link(d.out, d.root+"/.pnpm") }, false},
		"sweep: a store":            {sweepScript, func(d *disk) { d.write(d.root+"/.pnpm/x", ""); d.link(d.out, d.root+"/.pnpm/a") }, false},
		"sweep: a day that is over": {sweepScript, func(d *disk) { d.link(d.out, d.go_+"/20261228") }, false},
		"sweep: today":              {sweepScript, func(d *disk) { d.link(d.out, d.go_+"/20261229") }, false},
		"sweep: today's results":    {sweepScript, func(d *disk) { d.write(d.go_+"/20261229/x", ""); d.link(d.out+"/build", d.go_+"/20261229/build") }, false},
		"sweep: links in a day":     {sweepScript, func(d *disk) { d.write(d.go_+"/20261228/x", ""); d.link(d.out, d.go_+"/20261228/mod") }, false},
		"sweep: links among results": {sweepScript, func(d *disk) {
			d.write(d.go_+"/20261229/build/x", "")
			d.link(d.out+"/build", d.go_+"/20261229/build/00")
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			d := newDisk(t)
			c.plant(d)
			out, err := d.try(c.script, d.env(key, idA))
			if (err != nil) != c.fails {
				t.Errorf("failed is %v, want %v: %s", err, c.fails, out)
			}
			if c.script == makeScript && !c.fails {
				d.wants(true, d.root+"/"+key+"/git")
				d.wants(false, d.root+"/"+key+"/cache/pnpm/v11/files/00/precious")
			}
			if c.script == deleteScript && !c.fails {
				d.wants(false, d.root+"/.purged/"+key+"."+idA)
			}
			if there(d.out+"/git/x") || !there(d.out+"/cache") {
				t.Error("something outside was changed")
			}
			// Also what a script would make outside.
			if left, _ := os.ReadDir(d.out); len(left) != 4 {
				t.Errorf("outside is %v", left)
			}
		})
	}
}

func TestDeleteTakesOddNames(t *testing.T) {
	d := newDisk(t)
	d.run(makeScript, "rel-a-rr-1", idA)
	d.run(makeScript, "rel-a-rr-2", idB)
	at := d.root + "/rel-a-rr-1/"
	for _, name := range []string{"-rf", "--", "*", " ", "a\nb", "$(touch x)", "`x`", "\\", "'\"", "\xff\xfe", ".hidden/..x", "ä"} {
		d.write(at+name, "x")
		d.write(at+"cache/pnpm/v11/files/"+name, "x")
	}
	if err := os.Chmod(at+".hidden", 0o500); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(at+"pipe", 0o600); err != nil {
		t.Fatal(err)
	}
	if os.Getuid() != 0 {
		_ = os.Chmod(at+".hidden", 0o700)
	} else {
		// As a request's own BuildKit leaves them, with users of its name space, and as
		// the keeper finds them: only root can delete these.
		for i, name := range []string{".hidden", ".hidden/..x", "ä", " ", "cache"} {
			if err := os.Lchown(at+name, 100000+i, 165536); err != nil {
				t.Fatal(err)
			}
		}
	}
	d.run(moveScript, "rel-a-rr-1", idA)
	if out := d.run(deleteScript, "rel-a-rr-1", idA); out != "deleted" {
		t.Errorf("deleted: %q", out)
	}
	d.wants(false, d.root+"/rel-a-rr-1", d.root+"/.purged/rel-a-rr-1."+idA)
	d.wants(true, d.root+"/rel-a-rr-2/git", d.root+"/.purged")
}

func TestNamesThatAreNoneAreRefused(t *testing.T) {
	for _, bad := range []struct{ key, id, store string }{
		{"", idA, "a"}, {"..", idA, "a"}, {".purged", idA, "a"}, {"a/b", idA, "a"}, {"a\nb", idA, "a"}, {"-rf", idA, "a"},
		{"rel-a-rr-1", "", "a"}, {"rel-a-rr-1", "../../x", "a"}, {"rel-a-rr-1", idA + "/x", "a"}, {"rel-a-rr-1", idA, ".."}, {"rel-a-rr-1", idA, "a/b"},
	} {
		d := newDisk(t)
		d.write(d.root+"/rel-a-rr-1/x", "")
		for _, script := range []string{makeScript, moveScript, deleteScript} {
			env := d.env(bad.key, bad.id)
			env["QITS_FILES_STORE"] = bad.store
			if out, err := d.try(script, env); err == nil {
				t.Errorf("%+v was taken: %s", bad, out)
			}
		}
		d.wants(true, d.root+"/rel-a-rr-1/x")
		d.wants(false, d.root+"/.purged")
	}
	d := newDisk(t)
	for _, script := range []string{makeScript, deleteScript, sweepScript} {
		env := d.env("rel-a-rr-1", idA)
		env["QITS_FILES_ROOT"] = "/"
		if out, err := d.try(script, env); err == nil || !strings.Contains(out, "root of the machine") {
			t.Errorf("the root of the machine was taken: %v %s", err, out)
		}
	}
	env := d.env("rel-a-rr-1", idA)
	env["QITS_FILES_DAY"] = ""
	d.write(d.go_+"/20261228/x", "")
	if _, err := d.try(sweepScript, env); err == nil || !there(d.go_+"/20261228/x") {
		t.Error("a sweep without a day was made")
	}
}

// A move that runs once more, after its answer was lost, leaves the directory of a later
// request of the same name alone.
func TestMoveMovesOnce(t *testing.T) {
	d := newDisk(t)
	d.run(makeScript, "rel-a-rr-1", idA)
	d.write(d.root+"/rel-a-rr-1/old", "")
	d.run(moveScript, "rel-a-rr-1", idA)
	if out := d.run(makeScript, "rel-a-rr-1", idA); out != "ended" {
		t.Errorf("a late make of an ended directory: %q", out)
	}
	d.wants(false, d.root+"/rel-a-rr-1")
	d.run(makeScript, "rel-a-rr-1", idB)
	d.write(d.root+"/rel-a-rr-1/new", "")
	d.run(moveScript, "rel-a-rr-1", idA)
	d.run(deleteScript, "rel-a-rr-1", idA)
	d.wants(true, d.root+"/rel-a-rr-1/new")
	d.wants(false, d.root+"/.purged/rel-a-rr-1."+idA)

	// Nothing to move counts as moved too.
	d.run(moveScript, "rel-a-rr-9", idA)
	d.run(makeScript, "rel-a-rr-9", idB)
	d.run(moveScript, "rel-a-rr-9", idA)
	d.wants(true, d.root+"/rel-a-rr-9/git")
}

// The pnpm store goes from one request of a repository to the next, as links, and keeps
// what the last one used.
func TestStoreIsHandedOn(t *testing.T) {
	d := newDisk(t)
	files := func(at string) string { return at + "/v11/files/00/" }
	one, two, three := d.root+"/rel-a-rr-1", d.root+"/rel-a-rr-2", d.root+"/rel-a-rr-3"
	stored := d.root + "/.pnpm/a"

	if out := d.run(makeScript, "rel-a-rr-1", idA); out != "made" {
		t.Errorf("the first: %q", out)
	}
	for _, f := range []string{"used", "unused"} {
		d.write(files(one+"/cache/pnpm")+f, f)
	}
	d.write(one+"/cache/pnpm/v11/index.db", "index")
	d.hard(files(one+"/cache/pnpm")+"used", one+"/fold/node_modules/used")
	d.run(moveScript, "rel-a-rr-1", idA)
	if out := d.run(deleteScript, "rel-a-rr-1", idA); out != "kept\ndeleted" {
		t.Errorf("the first's end: %q", out)
	}
	d.wants(true, files(stored)+"used", stored+"/v11/index.db")
	d.wants(false, files(stored)+"unused")

	if out := d.run(makeScript, "rel-a-rr-2", idA); out != "made\nlinked" {
		t.Errorf("the second: %q", out)
	}
	if n := links(t, files(two+"/cache/pnpm")+"used"); n != 2 {
		t.Errorf("the second has the file with %d links, want 2: it was copied", n)
	}
	d.write(two+"/cache/pnpm/v11/index.db", "changed") // pnpm writes it
	if b, _ := os.ReadFile(stored + "/v11/index.db"); string(b) != "index" {
		t.Errorf("a request writes the index of the store: %q", b)
	}
	if left, _ := filepath.Glob(d.root + "/.pnpm/.*"); len(left) != 0 {
		t.Errorf("left beside the stores: %v", left)
	}
	// It installs another package and not the first.
	d.write(files(two+"/cache/pnpm")+"new", "new")
	d.hard(files(two+"/cache/pnpm")+"new", two+"/fold/node_modules/new")
	// One that ran beside it and installed nothing hands nothing on.
	d.run(makeScript, "rel-a-rr-3", idA)
	d.write(three+"/fold/node_modules/committed", "a file of the repository")
	d.run(moveScript, "rel-a-rr-3", idA)
	if out := d.run(deleteScript, "rel-a-rr-3", idA); out != "deleted" {
		t.Errorf("one that installed nothing: %q", out)
	}
	d.wants(false, three)
	d.wants(true, files(stored)+"used")
	d.run(moveScript, "rel-a-rr-2", idA)
	d.run(deleteScript, "rel-a-rr-2", idA)
	d.wants(true, files(stored)+"new")
	d.wants(false, files(stored)+"used", d.root+"/.pnpm/.old")

	// Another repository's request does not get it, nor a key of no request.
	for _, key := range []string{"rel-b-rr-1", "other"} {
		d.run(makeScript, key, idA)
		d.wants(false, d.root+"/"+key+"/cache")
	}
	// Nor one whose cache is there: it works with it.
	d.write(d.root+"/rel-a-rr-4/cache/x", "")
	if out := d.run(makeScript, "rel-a-rr-4", idA); out != "made" {
		t.Errorf("one with a cache: %q", out)
	}
	d.wants(false, d.root+"/rel-a-rr-4/cache/pnpm")
}

// A deletion may be cut off between any two steps.
func TestDeleteGoesOnAfterItWasCutOff(t *testing.T) {
	d := newDisk(t)
	entry := d.root + "/.purged/rel-a-rr-1." + idA
	// Cut off after the store from before was put aside.
	d.write(entry+"/cache/pnpm/v11/files/00/used", "used")
	d.hard(entry+"/cache/pnpm/v11/files/00/used", entry+"/fold/node_modules/used")
	d.write(d.root+"/.pnpm/.old/v11/files/00/before", "")
	d.write(d.root+"/.pnpm/a/v11/files/00/another", "") // handed on by a request in between
	if out := d.run(deleteScript, "rel-a-rr-1", idA); out != "kept\ndeleted" {
		t.Errorf("deleted: %q", out)
	}
	d.wants(true, d.root+"/.pnpm/a/v11/files/00/used")
	d.wants(false, entry, d.root+"/.pnpm/.old")
	// And after everything, when only the answer was lost.
	if out := d.run(deleteScript, "rel-a-rr-1", idA); out != "deleted" {
		t.Errorf("once more: %q", out)
	}
	d.wants(true, d.root+"/.pnpm/a/v11/files/00/used")
}

func TestSweep(t *testing.T) {
	d := newDisk(t)
	d.write(d.go_+"/20261227/mod/x@v1/go.mod", "")
	if err := os.Chmod(d.go_+"/20261227/mod/x@v1/go.mod", 0o444); err != nil {
		t.Fatal(err)
	}
	d.write(d.go_+"/20261229/mod/y@v1/go.mod", "")
	d.write(d.go_+"/20261229/build/00/old", "")
	d.write(d.go_+"/20261229/build/00/new", "")
	d.age(d.go_+"/20261229/build/00/old", 4*time.Hour)
	d.age(d.go_+"/20261229/build/00/new", 2*time.Hour)
	d.age(d.go_+"/20261229/mod/y@v1/go.mod", 4*time.Hour)
	d.write(d.go_+"/pnpm/x", "")
	d.write(d.root+"/.pnpm/old one/x", "")
	d.write(d.root+"/.pnpm/a/x", "")
	d.write(d.root+"/rel-a-rr-1/x", "")
	d.age(d.root+"/.pnpm/old one", 25*time.Hour)
	d.age(d.root+"/rel-a-rr-1", 25*time.Hour)
	said := strings.Split(d.run(sweepScript, "", ""), "\n")
	slices.Sort(said)
	if want := []string{"day 20261227", `store old\ one`}; !slices.Equal(said, want) {
		t.Errorf("deleted %q, want %q", said, want)
	}
	d.wants(false, d.go_+"/20261227", d.go_+"/20261229/build/00/old", d.root+"/.pnpm/old one")
	d.wants(true, d.go_+"/20261229/build/00/new", d.go_+"/20261229/mod/y@v1/go.mod", d.go_+"/pnpm/x", d.root+"/.pnpm/a/x", d.root+"/rel-a-rr-1/x")

	empty := newDisk(t)
	if out := empty.run(sweepScript, "", ""); out != "" {
		t.Errorf("an empty node: %q", out)
	}
}
