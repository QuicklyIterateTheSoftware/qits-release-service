package archetypes

import (
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/dsl"
)

// treeOf lists what is under dir: each path with its mode and its content or
// the target of its link.
func treeOf(t *testing.T, dir string) string {
	t.Helper()
	var b strings.Builder
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || path == dir {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		content := ""
		switch {
		case fi.Mode()&fs.ModeSymlink != 0:
			content, err = os.Readlink(path)
		case fi.Mode().IsRegular():
			var c []byte
			c, err = os.ReadFile(path)
			content = string(c)
		}
		rel, _ := filepath.Rel(dir, path)
		fmt.Fprintf(&b, "%s %v %q\n", rel, fi.Mode(), content)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// The coverage provider's packages, which npm installs beside the repository,
// arrive below its node_modules complete, with their links and modes, and a
// copy that fails is told (qits-5574).
func TestTheCoveragePackagesArriveComplete(t *testing.T) {
	const installed = `mkdir -p node_modules/.bin node_modules/@vitest/coverage-v8/dist node_modules/@vitest/coverage-v8/node_modules/own \
  node_modules/@vitest/utils node_modules/@types/x node_modules/semver/bin
cd node_modules
echo '{"name":"@vitest/coverage-v8"}' > @vitest/coverage-v8/package.json
echo hidden > @vitest/coverage-v8/.hidden
echo own > @vitest/coverage-v8/node_modules/own/index.js
echo dist > @vitest/coverage-v8/dist/a.js
echo utils > @vitest/utils/index.js
echo types > @types/x/index.d.ts
echo run > semver/bin/semver.js && chmod 755 semver/bin/semver.js
echo ro > semver/readonly && chmod 444 semver/readonly
ln -s bin/semver.js semver/link
ln -s ../@vitest/utils semver/utils
ln -s semver linked
`
	const want = `.hidden -rw-r--r-- "hidden\n"
dist drwxr-xr-x ""
dist/a.js -rw-r--r-- "dist\n"
node_modules drwxr-xr-x ""
node_modules/@types drwxr-xr-x ""
node_modules/@types/x drwxr-xr-x ""
node_modules/@types/x/index.d.ts -rw-r--r-- "types\n"
node_modules/@vitest drwxr-xr-x ""
node_modules/@vitest/utils drwxr-xr-x ""
node_modules/@vitest/utils/index.js -rw-r--r-- "utils\n"
node_modules/linked Lrwxrwxrwx "semver"
node_modules/own drwxr-xr-x ""
node_modules/own/index.js -rw-r--r-- "own\n"
node_modules/semver drwxr-xr-x ""
node_modules/semver/bin drwxr-xr-x ""
node_modules/semver/bin/semver.js -rwxr-xr-x "run\n"
node_modules/semver/link Lrwxrwxrwx "bin/semver.js"
node_modules/semver/readonly -r--r--r-- "ro\n"
node_modules/semver/utils Lrwxrwxrwx "../@vitest/utils"
package.json -rw-r--r-- "{\"name\":\"@vitest/coverage-v8\"}\n"
`
	for _, name := range []string{"app", "spa-frontend", "npm-library"} {
		a, err := Load(name)
		if err != nil {
			t.Fatal(err)
		}
		install := ""
		for _, s := range a.Steps[dsl.Dependencies] {
			if _, rest, ok := strings.Cut(s.Script, "install_coverage_provider() {\n"); ok {
				body, _, _ := strings.Cut(rest, "\n}\n")
				install = "install_coverage_provider() {\n" + body + "\n}\n"
			}
		}
		if install == "" {
			t.Fatalf("%s installs no coverage provider", name)
		}
		run := func(tools map[string]string) (string, string, error) {
			t.Helper()
			dir, bin := t.TempDir(), t.TempDir()
			tools["node"] = "echo 4.0.0\n"
			tools["npm"] = "umask 022\n[ \"$1\" = install ] || exit 0\n" + installed
			for tool, script := range tools {
				if err := os.WriteFile(filepath.Join(bin, tool), []byte("#!/bin/bash\nset -eu\n"+script), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.Command("bash", "-c", "set -eu\numask 022\n"+install+"install_coverage_provider env")
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "QITS_STEP_TMP="+t.TempDir(), "TMPDIR="+t.TempDir())
			out, err := cmd.CombinedOutput()
			return filepath.Join(dir, "node_modules/@vitest/coverage-v8"), string(out), err
		}
		provider, out, err := run(map[string]string{})
		if err != nil {
			t.Fatalf("%s: %v\n%s", name, err, out)
		}
		if got := treeOf(t, provider); got != want {
			t.Errorf("%s: the packages are\n%s, want\n%s", name, got, want)
		}
		// Each copy that cannot read all is told, although what came was unpacked.
		for _, part := range []string{"-cf - ./.", "-cf - ./semver", "-cf - ./utils"} {
			if _, out, err := run(map[string]string{"tar": "/bin/tar \"$@\"\ncase \"$*\" in *'" + part + "') exit 2 ;; esac\n"}); err == nil {
				t.Errorf("%s: a tar that failed on %q was not told: %s", name, part, out)
			}
		}
	}
}
