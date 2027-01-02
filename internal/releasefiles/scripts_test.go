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

// disk is a node's workspacefill.Root (holding releases and mirror/githost), Go cache,
// legacy releases directory, and beside them what no script may touch.
type disk struct {
	t                            *testing.T
	fill, root, go_, legacy, out string
}

func newDisk(t *testing.T) *disk {
	t.Helper()
	top := t.TempDir()
	d := &disk{t: t, fill: top, root: top + "/releases", go_: top + "/go", legacy: top + "/legacy-releases", out: top + "/outside"}
	for _, dir := range []string{d.root, d.go_, d.legacy, d.fill + "/mirror/githost", d.out + "/cache/pnpm/v11/files/00", d.out + "/build", d.out + "/git"} {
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
	return map[string]string{"QITS_FILES_ROOT": d.root, "QITS_FILL_ROOT": d.fill, "QITS_FILES_GO": d.go_, "QITS_FILES_LEGACY": d.legacy, "QITS_FILES_LEGACY_MINUTES": "1440",
		"QITS_FILES_KEY": key, "QITS_FILES_ID": id, "QITS_FILES_STORE": storeOf(key),
		"QITS_FILES_USER": fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()), "QITS_FILES_DAY": "20261229", "QITS_FILES_GO_MINUTES": "180", "QITS_FILES_STORE_MINUTES": "1440", "QITS_FILES_LINK_SECONDS": "30"}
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
		"make: its beginning":  {makeScript, func(d *disk) { d.link(d.out, d.root+"/.making") }, true},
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
		"move: the directory": {moveScript, func(d *disk) { d.link(d.out, d.root+"/"+key) }, false},
		"delete: a cut off make": {deleteScript, func(d *disk) {
			d.write(d.root+"/.purged/"+key+"."+idA+"/x", "")
			d.link(d.out, d.root+"/.making")
		}, false},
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

// slowLinks has the scripts' cp stop: at "before" or "after" it made its links it writes
// the file began and waits until the file goOn is there, or for the time given.
func (d *disk) slowLinks(env map[string]string, stop string, seconds int) (began, goOn string) {
	d.t.Helper()
	bin := d.t.TempDir()
	began, goOn = bin+"/began", bin+"/go-on"
	real, err := exec.LookPath("cp")
	if err != nil {
		d.t.Fatal(err)
	}
	wait := fmt.Sprintf(`: > %q; for i in $(seq %d); do [ ! -e %q ] || break; sleep 0.05; done`, began, seconds*20, goOn)
	before, after := wait, ":"
	if stop == "after" {
		before, after = after, before
	}
	d.write(bin+"/cp", fmt.Sprintf("#!/bin/bash\n%s\n%q \"$@\" || exit\n%s\n", before, real, after))
	if err := os.Chmod(bin+"/cp", 0o755); err != nil {
		d.t.Fatal(err)
	}
	env["PATH"] = bin + ":" + os.Getenv("PATH")
	return began, goOn
}

func waitFor(t *testing.T, path string) {
	t.Helper()
	for until := time.Now().Add(20 * time.Second); !there(path); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(until) {
			t.Fatalf("%s does not come", path)
		}
	}
}

// store hands on a store with the files, as a request that ended.
func (d *disk) store(key, id string, files ...string) {
	d.t.Helper()
	entry := d.root + "/.purged/" + key + "." + id
	for _, f := range files {
		d.write(entry+"/cache/pnpm/v11/files/00/"+f, f)
		d.hard(entry+"/cache/pnpm/v11/files/00/"+f, entry+"/fold/node_modules/"+f)
	}
	d.write(entry+"/cache/pnpm/v11/index.db", strings.Join(files, ","))
	if out := d.run(deleteScript, key, id); out != "kept\ndeleted" {
		d.t.Fatalf("the store was not handed on: %q", out)
	}
}

// The preparer takes the first step of a request as soon as its directory is there, and a
// step begins with making the caches that are missing. qlana-rr-263 lost the store by that.
func TestTheFirstStepFindsTheStore(t *testing.T) {
	d := newDisk(t)
	d.store("rel-a-rr-1", idA, "used")
	env := d.env("rel-a-rr-2", idB)
	d.slowLinks(env, "after", 1)
	at := d.root + "/rel-a-rr-2"
	step := exec.Command("bash", "-c", `until [ -d "$0" ]; do sleep 0.01; done; ls -A "$0"; mkdir -p "$0/cache/npm" "$0/cache/pnpm"`, at)
	var saw strings.Builder
	step.Stdout = &saw
	if err := step.Start(); err != nil {
		t.Fatal(err)
	}
	out, err := d.try(makeScript, env)
	if err != nil || strings.TrimSpace(out) != "made\nlinked" {
		t.Errorf("made: %q, %v", out, err)
	}
	if err := step.Wait(); err != nil {
		t.Error(err)
	}
	if saw.String() != "cache\ngit\n" {
		t.Errorf("the first step saw %q, want the whole directory", saw.String())
	}
	if n := links(t, at+"/cache/pnpm/v11/files/00/used"); n != 2 {
		t.Errorf("the file of the store has %d links, want 2", n)
	}
	d.wants(true, at+"/cache/npm", at+"/cache/pnpm/v11/index.db")
	if left, _ := filepath.Glob(d.root + "/.[mp]*/*" + idB); len(left) != 0 {
		t.Errorf("left: %v", left)
	}
}

type result struct {
	out string
	err error
}

func (d *disk) start(script string, env map[string]string) chan result {
	done := make(chan result, 1)
	go func() { out, err := d.try(script, env); done <- result{strings.TrimSpace(out), err} }()
	return done
}

func (d *disk) stillRuns(what string, done chan result) {
	d.t.Helper()
	select {
	case r := <-done:
		d.t.Fatalf("%s did not wait: %q, %v", what, r.out, r.err)
	case <-time.After(500 * time.Millisecond):
	}
}

// Another request of the repository ends, or the store grows old, while it is linked: the
// new request has it whole, and the store changes after that.
func TestAStoreIsLeftAloneWhileItIsLinked(t *testing.T) {
	for _, stop := range []string{"before", "after"} {
		t.Run(stop, func(t *testing.T) {
			d := newDisk(t)
			d.store("rel-a-rr-1", idA, "old", "both")
			ended := d.root + "/.purged/rel-a-rr-3." + idA
			for _, f := range []string{"new", "both"} {
				d.write(ended+"/cache/pnpm/v11/files/00/"+f, f)
				d.hard(ended+"/cache/pnpm/v11/files/00/"+f, ended+"/fold/node_modules/"+f)
			}
			d.write(ended+"/cache/pnpm/v11/index.db", "new,both")
			d.age(d.root+"/.pnpm/a", 25*time.Hour)

			env := d.env("rel-a-rr-2", idB)
			began, goOn := d.slowLinks(env, stop, 20)
			made := d.start(makeScript, env)
			waitFor(t, began)
			swept := d.start(sweepScript, d.env("rel-a-rr-3", idA))
			d.stillRuns("the sweep", swept)
			deleted := d.start(deleteScript, d.env("rel-a-rr-3", idA))
			d.stillRuns("the end of a request", deleted)
			d.write(goOn, "")

			if r := <-made; r.err != nil || r.out != "made\nlinked" {
				t.Errorf("made: %q, %v", r.out, r.err)
			}
			pnpm, stored := d.root+"/rel-a-rr-2/cache/pnpm/v11", d.root+"/.pnpm/a/v11"
			d.wants(true, pnpm+"/files/00/old", pnpm+"/files/00/both")
			if b, _ := os.ReadFile(pnpm + "/index.db"); string(b) != "old,both" {
				t.Errorf("the index is of %q", b)
			}
			if r := <-swept; r.err != nil {
				t.Errorf("swept: %q, %v", r.out, r.err)
			}
			if r := <-deleted; r.err != nil || r.out != "kept\ndeleted" {
				t.Errorf("deleted: %q, %v", r.out, r.err)
			}
			d.wants(true, stored+"/files/00/new", stored+"/files/00/both")
			d.wants(false, stored+"/files/00/old")
		})
	}
}

// While a store is handed on there may be none at its place: a new request waits for it.
func TestANewRequestWaitsForTheStore(t *testing.T) {
	d := newDisk(t)
	d.store("rel-a-rr-1", idA, "used")
	stores, err := os.Open(d.root + "/.pnpm")
	if err != nil {
		t.Fatal(err)
	}
	defer stores.Close()
	if err := syscall.Flock(int(stores.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(d.root+"/.pnpm/a", d.root+"/.pnpm/.old"); err != nil {
		t.Fatal(err)
	}
	made := d.start(makeScript, d.env("rel-a-rr-2", idB))
	d.stillRuns("the new request", made)
	if err := os.Rename(d.root+"/.pnpm/.old", d.root+"/.pnpm/a"); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(stores.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	if r := <-made; r.err != nil || r.out != "made\nlinked" {
		t.Errorf("made: %q, %v", r.out, r.err)
	}
}

// Without the store the directory is made all the same, and nothing of a store is in it.
func TestLinkingThatTakesTooLong(t *testing.T) {
	d := newDisk(t)
	d.store("rel-a-rr-1", idA, "used")
	env := d.env("rel-a-rr-2", idB)
	env["QITS_FILES_LINK_SECONDS"] = "1"
	d.slowLinks(env, "after", 5)
	if out, err := d.try(makeScript, env); err != nil || out != "made\nthe pnpm store of a was not linked\n" {
		t.Errorf("made: %q, %v", out, err)
	}
	d.wants(true, d.root+"/rel-a-rr-2/git", d.root+"/.pnpm/a/v11/files/00/used")
	d.wants(false, d.root+"/rel-a-rr-2/cache", d.root+"/.pnpm/.in.rel-a-rr-2."+idB)
}

// The keeper is exchanged while it makes a directory: none is there, and the next run
// makes it whole. One that ended instead leaves nothing.
func TestMakeGoesOnAfterItWasCutOff(t *testing.T) {
	d := newDisk(t)
	d.store("rel-a-rr-1", idA, "used")
	env := d.env("rel-a-rr-2", idB)
	began, _ := d.slowLinks(env, "after", 20)
	cmd := exec.Command("bash", "-c", makeScript)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, began)
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	_ = cmd.Wait()
	aside, in := d.root+"/.making/rel-a-rr-2."+idB, d.root+"/.pnpm/.in.rel-a-rr-2."+idB
	d.wants(false, d.root+"/rel-a-rr-2")
	d.wants(true, aside, in)
	if out := d.run(makeScript, "rel-a-rr-2", idB); out != "made\nlinked" {
		t.Errorf("once more: %q", out)
	}
	d.wants(true, d.root+"/rel-a-rr-2/cache/pnpm/v11/files/00/used")
	d.wants(false, aside, in)

	d.write(d.root+"/.making/rel-a-rr-3."+idA+"/git/x", "")
	d.run(moveScript, "rel-a-rr-3", idA)
	d.run(deleteScript, "rel-a-rr-3", idA)
	d.wants(false, d.root+"/.making/rel-a-rr-3."+idA)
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
	// Legacy releases: entries older than 24h are drained; active/recent ones stay.
	d.write(d.legacy+"/rel-old-rr-1/x", "old")
	d.age(d.legacy+"/rel-old-rr-1/x", 25*time.Hour)
	d.age(d.legacy+"/rel-old-rr-1", 25*time.Hour)
	d.write(d.legacy+"/rel-active-rr-2/fold/recent", "active")
	d.age(d.legacy+"/rel-active-rr-2", 25*time.Hour)
	d.write(d.legacy+"/rel-fresh-rr-3/x", "fresh")
	d.link(d.out, d.legacy+"/old-link")
	said := strings.Split(d.run(sweepScript, "", ""), "\n")
	slices.Sort(said)
	if want := []string{"day 20261227", "legacy rel-old-rr-1", `store old\ one`}; !slices.Equal(said, want) {
		t.Errorf("deleted %q, want %q", said, want)
	}
	d.wants(false, d.go_+"/20261227", d.go_+"/20261229/build/00/old", d.root+"/.pnpm/old one", d.legacy+"/rel-old-rr-1")
	d.wants(true, d.go_+"/20261229/build/00/new", d.go_+"/20261229/mod/y@v1/go.mod", d.go_+"/pnpm/x", d.root+"/.pnpm/a/x", d.root+"/rel-a-rr-1/x",
		d.legacy+"/rel-active-rr-2/fold/recent", d.legacy+"/rel-fresh-rr-3/x")

	empty := newDisk(t)
	if out := empty.run(sweepScript, "", ""); out != "" {
		t.Errorf("an empty node: %q", out)
	}
}

// seedMirror creates a repacked bare repository in d.fill/mirror/githost/<project>/<repo>.git
// with read-only (0444) packfiles, as the node mirror holds it.
func (d *disk) seedMirror(project, repo string) (mirrorRepo, headSHA string) {
	d.t.Helper()
	src := d.t.TempDir()
	runGit := func(dir string, args ...string) string {
		d.t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.test",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.test",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			d.t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	runGit(src, "init", "-q", "-b", "main")
	d.write(src+"/hello.txt", "hello world\n")
	runGit(src, "add", "hello.txt")
	runGit(src, "commit", "-q", "-m", "init")
	headSHA = runGit(src, "rev-parse", "HEAD")

	mirrorRepo = filepath.Join(d.fill, "mirror", "githost", project, repo+".git")
	if err := os.MkdirAll(filepath.Dir(mirrorRepo), 0o755); err != nil {
		d.t.Fatal(err)
	}
	runGit(src, "clone", "-q", "--mirror", src, mirrorRepo)
	runGit(mirrorRepo, "repack", "-a", "-d", "-q")
	packs, err := filepath.Glob(filepath.Join(mirrorRepo, "objects", "pack", "*.pack"))
	if err != nil || len(packs) == 0 {
		d.t.Fatalf("expected mirror packfiles: %v %v", packs, err)
	}
	for _, p := range packs {
		if err := os.Chmod(p, 0o444); err != nil {
			d.t.Fatal(err)
		}
	}
	return mirrorRepo, headSHA
}

// makeScript hardlinks the bare store from the node mirror (sharing packfile inodes,
// leaving mirror bytes/owner/mode untouched, and writing no alternates) and falls back
// cleanly to an empty git/ directory when the mirror does not hold the repository (qits-5405).
func TestMakeHardlinksBareStoreFromMirror(t *testing.T) {
	d := newDisk(t)
	const project, repo = "0198c0de-0000-4000-8000-000000000001", "qits-x"
	mirrorRepo, headSHA := d.seedMirror(project, repo)
	mirrorPacks, err := filepath.Glob(filepath.Join(mirrorRepo, "objects", "pack", "*.pack"))
	if err != nil || len(mirrorPacks) == 0 {
		t.Fatalf("mirror packs: %v %v", mirrorPacks, err)
	}
	beforeStat := map[string]syscall.Stat_t{}
	beforeBytes := map[string][]byte{}
	for _, p := range mirrorPacks {
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		beforeStat[filepath.Base(p)] = *fi.Sys().(*syscall.Stat_t)
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		beforeBytes[filepath.Base(p)] = b
	}

	env := d.env("rel-a-rr-1", idA)
	env["QITS_FILES_PROJECT_ID"] = project
	env["QITS_FILES_REPO"] = repo
	out, err := d.try(makeScript, env)
	if err != nil || strings.TrimSpace(out) != "made" {
		t.Fatalf("makeScript failed (%v):\n%s", err, out)
	}

	gitDir := filepath.Join(d.root, "rel-a-rr-1", "git")
	if _, err := os.Lstat(filepath.Join(gitDir, "objects", "info", "alternates")); err == nil {
		t.Fatal("hardlinked bare store must not write objects/info/alternates")
	}
	for _, mp := range mirrorPacks {
		base := filepath.Base(mp)
		rp := filepath.Join(gitDir, "objects", "pack", base)
		rfi, err := os.Stat(rp)
		if err != nil {
			t.Fatalf("release packfile missing: %v", err)
		}
		rst := *rfi.Sys().(*syscall.Stat_t)
		mst := beforeStat[base]
		if rst.Ino != mst.Ino || rst.Dev != mst.Dev {
			t.Errorf("packfile %s was copied, not hardlinked: release ino=%d mirror ino=%d", base, rst.Ino, mst.Ino)
		}
		if rst.Nlink != 2 {
			t.Errorf("packfile %s nlink = %d, want 2", base, rst.Nlink)
		}
		mfi, err := os.Stat(mp)
		if err != nil {
			t.Fatal(err)
		}
		afterSt := *mfi.Sys().(*syscall.Stat_t)
		if afterSt.Uid != mst.Uid || afterSt.Gid != mst.Gid || mfi.Mode().Perm() != 0o444 {
			t.Errorf("mirror packfile %s owner/mode mutated: uid=%d->%d gid=%d->%d mode=%o", base, mst.Uid, afterSt.Uid, mst.Gid, afterSt.Gid, mfi.Mode().Perm())
		}
		afterBytes, err := os.ReadFile(mp)
		if err != nil || string(afterBytes) != string(beforeBytes[base]) {
			t.Errorf("mirror packfile %s bytes changed", base)
		}
	}

	// Deleting the mirror leaves the hardlinked store self-contained and intact.
	if err := os.RemoveAll(mirrorRepo); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("git", "-C", gitDir, "rev-parse", "HEAD")
	got, err := cmd.CombinedOutput()
	if err != nil || strings.TrimSpace(string(got)) != headSHA {
		t.Fatalf("hardlinked store HEAD after mirror removal = %q (%v), want %s", got, err, headSHA)
	}
	if out, err := exec.Command("git", "-C", gitDir, "fsck", "--no-progress", "--no-dangling").CombinedOutput(); err != nil {
		t.Fatalf("git fsck after mirror removal failed: %v\n%s", err, out)
	}
}

func TestMakeFallsBackWhenMirrorLacksRepo(t *testing.T) {
	d := newDisk(t)
	env := d.env("rel-a-rr-1", idA)
	env["QITS_FILES_PROJECT_ID"] = "0198c0de-0000-4000-8000-000000000001"
	env["QITS_FILES_REPO"] = "missing-repo"
	out, err := d.try(makeScript, env)
	if err != nil {
		t.Fatalf("makeScript must not fail when mirror lacks repo: %v\n%s", err, out)
	}
	if !strings.Contains(out, "made\n") || !strings.Contains(out, "the git store was not linked") {
		t.Errorf("unexpected output:\n%s", out)
	}
	gitDir := filepath.Join(d.root, "rel-a-rr-1", "git")
	entries, err := os.ReadDir(gitDir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("fallback git/ = %v (%v), want empty directory", entries, err)
	}
}
