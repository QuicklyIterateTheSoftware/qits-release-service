package dsl

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/testkit/gitserver"
)

// linkCopies are the only cp calls the steps' scripts may hold: cp -al makes
// hard links and reads no file, qits_copy's cp reads a pipe, and the other two
// run only where a hard link cannot be made.
var linkCopies = regexp.MustCompile(`cp (-al -- |-T --no-preserve=mode --remove-destination -- /dev/stdin |-a -- (dist "\$keep\.new/dist"|"\$kept/dist" "\$app/dist")$)`)

var plainCopy = regexp.MustCompile("(^|[\\s;&|(`])(\\S*/)?cp\\s")

// No script of a step copies a file with cp (qits-5574): cp asks where the
// file has holes, and for one written a moment ago ZFS answers only once the
// whole pool is on the disks, up to a minute later on ws-proof. Use qits_copy
// (into.sh), cat, or tar to tar.
func TestNoScriptCopiesWithCp(t *testing.T) {
	seen := map[string]int{}
	err := filepath.WalkDir("..", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == "testdata" {
				return filepath.SkipDir
			}
			return nil
		}
		ext := filepath.Ext(path)
		if ext != ".sh" && ext != ".yml" && ext != ".go" || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		seen[filepath.Dir(path)+" "+ext]++
		for i, line := range strings.Split(string(b), "\n") {
			code := strings.TrimSpace(line)
			if strings.HasPrefix(code, "#") || strings.HasPrefix(code, "//") {
				continue
			}
			if plainCopy.MatchString(linkCopies.ReplaceAllString(code, "")) {
				t.Errorf("%s:%d copies with cp, which can wait for all the node's disks: %s", path, i+1, code)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"../dsl/platform .sh", "../automations/scripts .sh", "../archetypes/files .yml", "../archetypes .sh"} {
		if seen[dir] == 0 {
			t.Errorf("no script was read in %s", dir)
		}
	}
}

// qits_copy replaces a link at the destination and never writes through it,
// gives the copy the mode of any new file, and fails when the source cannot
// be read.
func TestCopyReplacesAPlantedLink(t *testing.T) {
	const run = `umask 022; qits_copy "$SRC" "$DST"`
	for _, shell := range shells {
		if out, code := inShell(t, shell, platformScript("into.sh")+run, "SRC=/nowhere/x", "DST="+t.TempDir()+"/dst"); code == 0 {
			t.Errorf("%s copied a source that is not there: %s", shell, out)
		}
	}
	for name, plant := range map[string]func(dst, outside string) error{
		"nothing there":         func(string, string) error { return nil },
		"a file":                func(dst, _ string) error { return os.WriteFile(dst, []byte("old, and longer\n"), 0o600) },
		"a link to a file":      func(dst, outside string) error { return os.Symlink(outside+"/precious", dst) },
		"a link to nothing yet": func(dst, outside string) error { return os.Symlink(outside+"/new", dst) },
		"a link to a directory": func(dst, outside string) error { return os.Symlink(outside, dst) },
		"a hard link":           func(dst, outside string) error { return os.Link(outside+"/precious", dst) },
	} {
		for _, shell := range shells {
			t.Run(name+" in "+shell, func(t *testing.T) {
				dir := t.TempDir()
				src, dst, outside := dir+"/src", dir+"/in/dst", dir+"/outside"
				write(t, src, "new\n", 0o644)
				write(t, outside+"/precious", "kept\n", 0o644)
				mustDo(t, os.Mkdir(dir+"/in", 0o755))
				mustDo(t, plant(dst, outside))
				if out, code := inShell(t, shell, platformScript("into.sh")+run, "SRC="+src, "DST="+dst); code != 0 || out != "" {
					t.Fatalf("(%d): %s", code, out)
				}
				fi, err := os.Lstat(dst)
				mustDo(t, err)
				if b, _ := os.ReadFile(dst); fi.Mode() != 0o644 || string(b) != "new\n" {
					t.Errorf("the copy is %v %q", fi.Mode(), b)
				}
				entries, _ := os.ReadDir(outside)
				if b, _ := os.ReadFile(outside + "/precious"); len(entries) != 1 || string(b) != "kept\n" {
					t.Errorf("written through the link: %v %q", entries, b)
				}
			})
		}
	}
}

// A pact that cannot be read fails the step, although cp then copied what
// came through the pipe.
func TestDeployedPactsThatCannotBeCopiedFail(t *testing.T) {
	f := newPactsFetch(t)
	write(t, f.bin+"/cat", "#!/bin/bash\ncase \"$*\" in *_qits-x-goservice.json) echo '{'; exit 1 ;; esac\nexec /bin/cat \"$@\"\n", 0o755)
	if out, code := f.run(twoPacts, nil); code != 2 || !strings.Contains(out, "cannot be copied to the volume") {
		t.Fatalf("(%d):\n%s", code, out)
	}
}

// A link planted at a pact's path in the directory the step just made is
// replaced by the pact, and what it names stays as it is. The fake mkdir
// plants it: no other command runs between the directory and the copy.
func TestDeployedPactsReplaceAPlantedLink(t *testing.T) {
	const pact = "qits-landing-app_qits-x-goservice.json"
	f := newPactsFetch(t)
	other := t.TempDir() + "/other.json"
	write(t, other, "another request's file\n", 0o644)
	write(t, f.bin+"/mkdir", `#!/bin/bash
/bin/mkdir "$@" || exit
if [ "${!#}" = ./1.2.3 ]; then ln -s `+other+` ./1.2.3/`+pact+` && : > `+f.seen+`/planted; fi
`, 0o755)
	if out, code := f.run(twoPacts, nil); code != 0 {
		t.Fatalf("(%d):\n%s", code, out)
	}
	replacedPlantedLink(t, f.seen+"/planted", f.dest()+"/qits-landing-app/1.2.3/"+pact, `{"provider":{"name":"qits-x-goservice"}}`, other)
}

// A link planted at a baseline's path after the step looked for one is
// replaced by the baseline, and what it names stays as it is. The trap
// plants it right before the first command that names the path and is not
// that look, whatever that command copies with.
func TestBaselinesReplaceAPlantedLink(t *testing.T) {
	v := newVolume(t, gitserver.New(t))
	curl := newFakeCurl(t)
	baselineRef(t, v, "app/shot.png", curl.serve("a baseline\n"))
	other, planted := t.TempDir()+"/other.png", t.TempDir()+"/planted"
	write(t, other, "another request's file\n", 0o644)
	step := baselinesStep(nil)
	step.Script = `plant() {
  case "$1" in
    "[ "*) ;;
    *'./$name'*) [ -e ` + planted + ` ] || { ln -s ` + other + ` "./$name" && : > ` + planted + `; } ;;
  esac
}
trap 'plant "$BASH_COMMAND"' DEBUG
` + step.Script
	if out, code := v.run(step, baselinesEnv(curl.bin, false)); code != 0 {
		t.Fatalf("(%d):\n%s", code, out)
	}
	replacedPlantedLink(t, planted, v.root+"/rel/1.0/routes/app/shot.png", "a baseline\n", other)
}

// replacedPlantedLink fails the test unless the link was planted (the file
// planted says so), dst is now a file with want, and other, which the link
// named, was not written.
func replacedPlantedLink(t *testing.T, planted, dst, want, other string) {
	t.Helper()
	if _, err := os.Stat(planted); err != nil {
		t.Fatalf("no link was planted, so this shows nothing: %v", err)
	}
	fi, err := os.Lstat(dst)
	mustDo(t, err)
	if b, _ := os.ReadFile(dst); !fi.Mode().IsRegular() || string(b) != want {
		t.Errorf("the copy is %v %q", fi.Mode(), b)
	}
	if b, _ := os.ReadFile(other); string(b) != "another request's file\n" {
		t.Errorf("written through the link: %q", b)
	}
}

// A link planted at the APK's path while it is signed is replaced by the
// signed APK, and what it names stays as it is.
func TestTheSignedApkReplacesAPlantedLink(t *testing.T) {
	r := newSignRun(t)
	apk, other := r.v.root+"/rel/1.0/"+apkPath, t.TempDir()+"/other.apk"
	write(t, other, "another request's apk\n", 0o644)
	r.env["FAKE_PLANT"], r.env["FAKE_PLANT_AT"] = other, apk
	if out, code := r.run(); code != 0 {
		t.Fatalf("(%d):\n%s", code, out)
	}
	fi, err := os.Lstat(apk)
	mustDo(t, err)
	if b, _ := os.ReadFile(apk); fi.Mode() != 0o644 || !strings.HasSuffix(string(b), "signed\n") {
		t.Errorf("the APK is %v %q", fi.Mode(), b)
	}
	if b, _ := os.ReadFile(other); string(b) != "another request's apk\n" {
		t.Errorf("written through the link: %q", b)
	}
}
