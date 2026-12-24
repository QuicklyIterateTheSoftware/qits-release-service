package origins

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
)

const (
	npmClean = `{"lockfileVersion": 3, "packages": {
  "": {"name": "x", "dependencies": {"a": "^1.0.0"}},
  "node_modules/a": {"version": "1.0.0", "resolved": "https://registry.qits.example.org/artifacts/npm/npmjs/a/-/a-1.0.0.tgz", "funding": {"url": "https://github.com/sponsors/a"}},
  "node_modules/@qits/b": {"version": "1.0.0", "resolved": "https://registry.qits.example.org/artifacts/npm/npm/@qits/b/-/b-1.0.0.tgz"},
  "node_modules/c": {"resolved": "packages/c", "link": true},
  "node_modules/d": {"version": "npm:e@1.0.0", "resolved": "https://registry.qits.example.org/artifacts/npm/npmjs/e/-/e-1.0.0.tgz"},
  "packages/c": {"version": "0.0.1"}
}}`
	npmBad = `{"lockfileVersion": 3, "packages": {"node_modules/a": {"resolved":"https://registry.npmjs.org/a/-/a-1.0.0.tgz"}}}`
	// The estate's pnpm lockfiles carry integrity only; a deprecation text
	// with an address and a package named repo are no origins.
	pnpmClean = `lockfileVersion: '9.0'
importers:
  .:
    dependencies:
      repo:
        specifier: ^1.0.0
        version: 1.0.0
      local:
        specifier: link:../local
        version: link:../local
      peer:
        specifier: ^1.0.0
        version: 1.0.0(@types/node@22.0.0)(x@file:../x)
packages:
  a@1.0.0:
    resolution: {integrity: sha512-abc}
    deprecated: 'Use b instead. See https://example.com/why.'
  b@1.0.0:
    resolution: {integrity: sha512-def, tarball: https://registry.qits.example.org/artifacts/npm/npmjs/b/-/b-1.0.0.tgz}
  c@file:c.tgz:
    resolution: {integrity: sha512-ghi, tarball: file:c.tgz}
  d@1.0.0:
    resolution:
      tarball: 'https://registry.qits.example.org/artifacts/npm/npm/d/-/d-1.0.0.tgz'
  e@file:e:
    resolution: {directory: e, type: directory}
snapshots:
  repo@1.0.0: {}
  x@1.0.0:
    dependencies:
      repo: 1.0.0
`
)

func tree(files map[string]string) fstest.MapFS {
	m := fstest.MapFS{}
	for name, content := range files {
		m[name] = &fstest.MapFile{Data: []byte(content)}
	}
	return m
}

func TestCheck(t *testing.T) {
	cases := []struct {
		name  string
		files map[string]string
		want  []string // empty: the check passes
	}{
		{"no lockfiles", map[string]string{"README": "x"}, nil},
		{"clean npm", map[string]string{"package-lock.json": npmClean}, nil},
		{"clean npm, lockfileVersion 1", map[string]string{"package-lock.json": `{"lockfileVersion": 1, "dependencies": {"a": {"version": "1.0.0", "resolved": "https://registry.qits.example.org/artifacts/npm/npmjs/a/-/a-1.0.0.tgz", "dependencies": {"b": {"version": "file:b"}}}}}`}, nil},
		{"retired mirror.qits origin rejected", map[string]string{"package-lock.json": `{"lockfileVersion": 3, "packages": {"node_modules/a": {"resolved": "https://mirror.qits.example.org/npm/npmjs/a/-/a-1.0.0.tgz"}}}`},
			[]string{"package-lock.json resolves 1 package(s)", "https://mirror.qits.example.org/npm/npmjs/a/-/a-1.0.0.tgz"}},
		{"bad npm origin", map[string]string{"package-lock.json": npmBad},
			[]string{"package-lock.json resolves 1 package(s)", "https://registry.npmjs.org/a/-/a-1.0.0.tgz"}},
		{"escaped slashes", map[string]string{"package-lock.json": `{"lockfileVersion": 3, "packages": {"node_modules/a": {"resolved": "https:\/\/evil.example.com\/a.tgz"}}}`},
			[]string{"https://evil.example.com/a.tgz"}},
		{"unicode escapes and odd spacing", map[string]string{"package-lock.json": "{\"lockfileVersion\":3,\"packages\":{\"node_modules/a\":{\n\"resolved\"\t:\n\"\\u0068ttps://evil.example.com/a.tgz\"}}}"},
			[]string{"https://evil.example.com/a.tgz"}},
		{"a duplicate key: the last wins, as in npm", map[string]string{"package-lock.json": `{"lockfileVersion": 3, "packages": {"node_modules/a": {"resolved": "https://registry.qits.example.org/a.tgz", "resolved": "https://evil.example.com/a.tgz"}}}`},
			[]string{"https://evil.example.com/a.tgz"}},
		{"an origin that holds the registry as a prefix", map[string]string{"package-lock.json": `{"lockfileVersion": 3, "packages": {"node_modules/a": {"resolved": "https://registry.qits.example.org.evil.net/a.tgz"}}}`},
			[]string{"registry.qits.example.org.evil.net"}},
		{"an upper-case scheme", map[string]string{"package-lock.json": `{"lockfileVersion": 3, "packages": {"node_modules/a": {"resolved": "HTTPS://registry.qits.example.org/a.tgz"}}}`},
			[]string{"HTTPS://registry.qits.example.org/a.tgz"}},
		{"npm git dependency", map[string]string{"package-lock.json": `{"lockfileVersion": 3, "packages": {"node_modules/y": {"resolved": "git+ssh://git@github.com/x/y.git#abc"}}}`},
			[]string{"git+ssh://git@github.com/x/y.git#abc"}},
		{"npm tarball spec in version", map[string]string{"package-lock.json": `{"lockfileVersion": 1, "dependencies": {"y": {"version": "https://evil.example.com/y.tgz"}}}`},
			[]string{"https://evil.example.com/y.tgz"}},
		// Local overrides (qits-5150).
		{"npm link out of the checkout", map[string]string{"web/package-lock.json": `{"lockfileVersion": 3, "packages": {"node_modules/@qits/x-golden-masters": {"resolved": "../../x/gm", "link": true}}}`},
			[]string{"web/package-lock.json", "is ../../x/gm, a path outside this checkout"}},
		{"npm tarball out of the checkout", map[string]string{"package-lock.json": `{"lockfileVersion": 3, "packages": {"node_modules/a": {"resolved": "file:../a.tgz"}}}`},
			[]string{"is file:../a.tgz, a path outside this checkout"}},
		{"npm absolute path", map[string]string{"package-lock.json": `{"lockfileVersion": 1, "dependencies": {"a": {"version": "file:/tmp/a"}}}`},
			[]string{"is file:/tmp/a, a path outside this checkout"}},
		{"npm link inside the checkout, from a lower directory", map[string]string{"web/package-lock.json": `{"lockfileVersion": 3, "packages": {"node_modules/a": {"resolved": "../lib/a", "link": true}}}`}, nil},
		{"npm golden masters copied into the checkout", map[string]string{"package-lock.json": `{"lockfileVersion": 3, "packages": {"node_modules/@qits/x-golden-masters": {"resolved": "gm", "link": true}}}`},
			[]string{"golden masters come only from their provider's release"}},
		{"npm git shorthands", map[string]string{"package-lock.json": `{"lockfileVersion": 1, "dependencies": {"y": {"version": "github:x/y#abc", "dependencies": {"z": {"from": "z@git@github.com:x/z.git"}}}}}`},
			[]string{"package(s)", "github:x/y#abc", "z@git@github.com:x/z.git"}},
		{"npm link that is no boolean", map[string]string{"package-lock.json": `{"lockfileVersion": 3, "packages": {"node_modules/a": {"link": "https://evil.example.com"}}}`},
			[]string{"link is no true or false"}},
		{"npm resolved that is no string", map[string]string{"package-lock.json": `{"lockfileVersion": 3, "packages": {"node_modules/a": {"resolved": ["https://evil.example.com"]}}}`},
			[]string{"resolved is no string"}},
		{"npm packages that is no object", map[string]string{"package-lock.json": `{"lockfileVersion": 3, "packages": []}`}, []string{`"packages" is no object`}},
		{"npm entry that is no object", map[string]string{"package-lock.json": `{"lockfileVersion": 3, "packages": {"node_modules/a": "https://evil.example.com"}}`}, []string{"is no object"}},
		{"npm dependencies that is no object", map[string]string{"package-lock.json": `{"lockfileVersion": 1, "dependencies": "x"}`}, []string{"dependencies is no object"}},
		{"npm unknown lockfileVersion", map[string]string{"package-lock.json": `{"lockfileVersion": 4, "packages": {}}`}, []string{"lockfileVersion 4 is not 1, 2 or 3"}},
		{"npm no object", map[string]string{"package-lock.json": `null`}, []string{"no JSON object"}},
		{"npm truncated", map[string]string{"package-lock.json": npmClean[:200]}, []string{"cannot be checked: no valid JSON"}},
		{"npm with more after the value", map[string]string{"package-lock.json": npmClean + `{"x": 1}`}, []string{"more after the first value"}},
		{"bad npm-shrinkwrap origin", map[string]string{"npm-shrinkwrap.json": npmBad}, []string{"npm-shrinkwrap.json resolves 1 package(s)"}},

		{"clean pnpm", map[string]string{"pnpm-lock.yaml": pnpmClean}, nil},
		{"bad pnpm tarball", map[string]string{"pnpm-lock.yaml": "lockfileVersion: '9.0'\npackages:\n  a@1.0.0:\n    resolution: {integrity: sha512-x, tarball: https://registry.npmjs.org/a/-/a-1.0.0.tgz}\n"},
			[]string{"pnpm-lock.yaml resolves 1 package(s)", "https://registry.npmjs.org/a/-/a-1.0.0.tgz"}},
		{"pnpm block scalar", map[string]string{"pnpm-lock.yaml": "packages:\n  a@1.0.0:\n    resolution:\n      tarball: >-\n        https://evil.example.com/a.tgz\n"},
			[]string{"https://evil.example.com/a.tgz"}},
		{"pnpm double-quoted escapes", map[string]string{"pnpm-lock.yaml": "packages:\n  a@1.0.0:\n    resolution: {\"tarball\": \"https:\\x2F\\x2Fevil.example.com/a.tgz\"}\n"},
			[]string{"https://evil.example.com/a.tgz"}},
		{"pnpm anchor and alias", map[string]string{"pnpm-lock.yaml": "x: &evil {tarball: https://evil.example.com/a.tgz}\npackages:\n  a@1.0.0:\n    resolution: *evil\n"},
			[]string{"an anchor (&evil)"}},
		{"pnpm merge key", map[string]string{"pnpm-lock.yaml": "packages:\n  a@1.0.0:\n    resolution:\n      <<: {tarball: https://evil.example.com/a.tgz}\n"},
			[]string{"merge key"}},
		{"pnpm custom tag", map[string]string{"pnpm-lock.yaml": "packages:\n  a@1.0.0:\n    resolution: !evil {integrity: x}\n"}, []string{"the tag !evil"}},
		{"pnpm flow mapping on several lines", map[string]string{"pnpm-lock.yaml": "packages:\n  a@1.0.0:\n    resolution: {\n      integrity: x,\n      tarball:\n        'https://evil.example.com/a.tgz'}\n"},
			[]string{"https://evil.example.com/a.tgz"}},
		{"pnpm git dependency over https", map[string]string{"pnpm-lock.yaml": "packages:\n  y@git+https://github.com/x/y.git#abc:\n    resolution: {commit: abc, repo: https://github.com/x/y.git, type: git}\n"},
			[]string{"https://github.com/x/y.git"}},
		{"pnpm git dependency over ssh", map[string]string{"pnpm-lock.yaml": "packages:\n  y@1.0.0:\n    resolution: {commit: abc, repo: git@github.com:x/y.git, type: git}\n"},
			[]string{"git@github.com:x/y.git"}},
		{"pnpm git without repo", map[string]string{"pnpm-lock.yaml": "packages:\n  y@1.0.0:\n    resolution: {commit: abc, type: git}\n"}, []string{"git resolution without a repo"}},
		{"pnpm unknown resolution key", map[string]string{"pnpm-lock.yaml": "packages:\n  y@1.0.0:\n    resolution: {integrity: x, registry: https://evil.example.com/}\n"}, []string{`"registry"`}},
		{"pnpm unknown resolution type", map[string]string{"pnpm-lock.yaml": "packages:\n  y@1.0.0:\n    resolution: {type: variations}\n"}, []string{`type "variations"`}},
		{"pnpm resolution that is no mapping", map[string]string{"pnpm-lock.yaml": "packages:\n  y@1.0.0:\n    resolution: https://evil.example.com/y.tgz\n"}, []string{"resolution that is no mapping"}},
		{"pnpm resolution field that is no scalar", map[string]string{"pnpm-lock.yaml": "packages:\n  y@1.0.0:\n    resolution: {tarball: [https://evil.example.com/y.tgz]}\n"}, []string{"tarball is no scalar"}},
		{"pnpm key that is no scalar", map[string]string{"pnpm-lock.yaml": "packages:\n  ? [a, b]\n  : {}\n"}, []string{"key that is no scalar"}},
		{"pnpm tarball in a version", map[string]string{"pnpm-lock.yaml": "importers:\n  .:\n    dependencies:\n      y:\n        version: https://evil.example.com/y.tgz\n"},
			[]string{"https://evil.example.com/y.tgz"}},
		{"pnpm tarball inside a list", map[string]string{"pnpm-lock.yaml": "x:\n  - resolution: {tarball: https://evil.example.com/y.tgz}\n"},
			[]string{"https://evil.example.com/y.tgz"}},
		{"pnpm second document", map[string]string{"pnpm-lock.yaml": "lockfileVersion: '9.0'\n---\npackages:\n  y@1.0.0:\n    resolution: {tarball: https://evil.example.com/y.tgz}\n"},
			[]string{"https://evil.example.com/y.tgz"}},
		{"pnpm document that is no mapping", map[string]string{"pnpm-lock.yaml": "- a\n"}, []string{"no mapping"}},
		{"pnpm empty", map[string]string{"pnpm-lock.yaml": ""}, []string{"the lockfile is empty"}},
		{"pnpm truncated", map[string]string{"pnpm-lock.yaml": "packages:\n  a@1.0.0:\n    resolution: {integrity: sha512-x, tarb"}, []string{"no valid YAML"}},
		{"pnpm duplicate key", map[string]string{"pnpm-lock.yaml": "packages:\n  a@1.0.0:\n    resolution: {integrity: x}\n    resolution: {tarball: https://evil.example.com/a.tgz}\n"}, []string{`the key "resolution" twice`}},

		{"yarn.lock present", map[string]string{"package-lock.json": npmClean, "yarn.lock": "a@^1:\n  resolved \"https://registry.yarnpkg.com/a\"\n"},
			[]string{"yarn.lock: a lockfile this check cannot read"}},
		{"bun.lock present", map[string]string{"web/bun.lock": "{}"}, []string{"web/bun.lock: a lockfile this check cannot read"}},
		{"bun.lockb present", map[string]string{"bun.lockb": "\x00"}, []string{"bun.lockb: a lockfile this check cannot read"}},
		{"nested lockfiles", map[string]string{"package-lock.json": npmClean, "service/src/main/webui/package-lock.json": npmBad, "libs/ui/pnpm-lock.yaml": "packages:\n  u@1.0.0:\n    resolution: {tarball: http://evil.example.com/u.tgz}\n"},
			[]string{"service/src/main/webui/package-lock.json resolves", "libs/ui/pnpm-lock.yaml resolves", "http://evil.example.com/u.tgz"}},
		{"a newline in a path", map[string]string{"web\nx/package-lock.json": npmBad}, []string{"web\nx/package-lock.json resolves 1"}},
		{"pruned directories", map[string]string{"package-lock.json": npmClean, "node_modules/a/package-lock.json": npmBad, "target/test/yarn.lock": "x", ".git/pnpm-lock.yaml": "x: [", "web/node_modules/b/bun.lock": "{}"}, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := Check(tree(c.files), "example.org", "")
			if len(c.want) == 0 {
				if err != nil {
					t.Fatalf("refused: %v", err)
				}
				return
			}
			var e *Error
			if !errors.As(err, &e) {
				t.Fatalf("err = %v, want a refusal", err)
			}
			for _, w := range c.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("refusal lacks %q:\n%s", w, err)
				}
			}
			if !strings.Contains(err.Error(), "regenerate it against the public registries") {
				t.Errorf("refusal lacks the advice:\n%s", err)
			}
		})
	}
}

// Every problem is named, the first five addresses of a lockfile and its
// count, in path order.
func TestCheckNamesEveryProblem(t *testing.T) {
	var pkgs []string
	for _, n := range []string{"a", "b", "c", "d", "e", "f", "g"} {
		pkgs = append(pkgs, `"node_modules/`+n+`": {"resolved": "https://evil.example.com/`+n+`.tgz"}`)
	}
	files := map[string]string{
		"z/package-lock.json": `{"lockfileVersion": 3, "packages": {` + strings.Join(pkgs, ",") + `}}`,
		"a/yarn.lock":         "x",
		"m/package-lock.json": npmClean,
	}
	n, err := Check(tree(files), "example.org", "")
	var e *Error
	if !errors.As(err, &e) || len(e.Problems) != 2 {
		t.Fatalf("err = %v", err)
	}
	if e.Problems[0].Path != "a/yarn.lock" || e.Problems[1].Path != "z/package-lock.json" {
		t.Errorf("order: %+v", e.Problems)
	}
	if p := e.Problems[1]; p.Count != 7 || len(p.Foreign) != 5 || strings.Contains(err.Error(), "f.tgz") {
		t.Errorf("foreign: %+v", p)
	}
	if n != 2 {
		t.Errorf("read %d lockfiles, want 2", n)
	}
	if n, err := Check(tree(map[string]string{"package-lock.json": npmClean, "x/pnpm-lock.yaml": pnpmClean}), "example.org", ""); err != nil || n != 2 {
		t.Errorf("clean: %d %v", n, err)
	}
}

func TestCheckNeedsADomain(t *testing.T) {
	if _, err := Check(tree(nil), " ", ""); err == nil || !strings.Contains(err.Error(), "no QITS_DOMAIN") {
		t.Errorf("err = %v", err)
	}
}

// failFS fails to open or list the paths it names.
type failFS struct {
	fstest.MapFS
	open, list string
}

func (f failFS) Open(name string) (fs.File, error) {
	if name == f.open {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrPermission}
	}
	return f.MapFS.Open(name)
}

func (f failFS) ReadDir(name string) ([]fs.DirEntry, error) {
	if name == f.list {
		return nil, &fs.PathError{Op: "readdir", Path: name, Err: fs.ErrPermission}
	}
	return f.MapFS.ReadDir(name)
}

// A lockfile or a directory the check cannot read is a refusal, never a
// pass.
func TestUnreadable(t *testing.T) {
	files := tree(map[string]string{"package-lock.json": npmClean, "web/x": "x"})
	_, err := Check(failFS{MapFS: files, open: "package-lock.json"}, "example.org", "")
	if err == nil || !strings.Contains(err.Error(), "package-lock.json: the lockfile cannot be read") {
		t.Errorf("unreadable lockfile: %v", err)
	}
	_, err = Check(failFS{MapFS: files, list: "web"}, "example.org", "")
	if err == nil || !strings.Contains(err.Error(), "web: the directory cannot be read") {
		t.Errorf("unreadable directory: %v", err)
	}
	big := tree(map[string]string{"package-lock.json": ""})
	big["package-lock.json"].Data = make([]byte, maxLockfile+1)
	if _, err := Check(big, "example.org", ""); err == nil || !strings.Contains(err.Error(), "larger than 64 MB") {
		t.Errorf("too large: %v", err)
	}
}

// On a real tree: a linked lockfile is read through the link, a linked
// directory is walked, a link out of the worktree is refused (os.Root), a
// link that cannot be followed is refused, a link loop stops, and a file the user may not read is refused.
func TestOnDisk(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	write := func(p, content string) {
		t.Helper()
		full := filepath.Join(dir, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	link := func(target, p string) {
		t.Helper()
		if err := os.Symlink(target, filepath.Join(dir, p)); err != nil {
			t.Fatal(err)
		}
	}
	check := func() error {
		t.Helper()
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()
		_, err = Check(root.FS(), "example.org", "")
		return err
	}

	write("elsewhere/lock.json", npmBad)
	link("elsewhere/lock.json", "package-lock.json")
	if err := check(); err == nil || !strings.Contains(err.Error(), "package-lock.json resolves 1 package(s)") {
		t.Fatalf("linked lockfile: %v", err)
	}
	os.Remove(filepath.Join(dir, "package-lock.json"))

	write("real/web/pnpm-lock.yaml", "packages:\n  a@1:\n    resolution: {tarball: https://evil.example.com/a.tgz}\n")
	link("real/web", "web")
	if err := check(); err == nil || !strings.Contains(err.Error(), "web/pnpm-lock.yaml resolves") {
		t.Fatalf("linked directory: %v", err)
	}
	os.RemoveAll(filepath.Join(dir, "real"))
	os.Remove(filepath.Join(dir, "web"))

	if err := os.WriteFile(filepath.Join(outside, "package-lock.json"), []byte(npmClean), 0o644); err != nil {
		t.Fatal(err)
	}
	link(filepath.Join(outside, "package-lock.json"), "package-lock.json")
	if err := check(); err == nil || !strings.Contains(err.Error(), "qits-release: package-lock.json: a link that cannot be followed") {
		t.Fatalf("link out of the worktree: %v", err)
	}
	os.Remove(filepath.Join(dir, "package-lock.json"))
	link(outside, "out")
	if err := check(); err == nil || !strings.Contains(err.Error(), "out: a link that cannot be followed") {
		t.Fatalf("linked directory out of the worktree: %v", err)
	}
	os.Remove(filepath.Join(dir, "out"))

	link(".", "loop")
	if err := check(); err == nil || !strings.Contains(err.Error(), "linked directories deep") {
		t.Fatalf("link loop: %v", err)
	}
	os.Remove(filepath.Join(dir, "loop"))

	write("pnpm-lock.yaml", pnpmClean)
	if err := os.Chmod(filepath.Join(dir, "pnpm-lock.yaml"), 0); err != nil {
		t.Fatal(err)
	}
	if os.Getuid() != 0 {
		if err := check(); err == nil || !strings.Contains(err.Error(), "pnpm-lock.yaml: the lockfile cannot be read") {
			t.Fatalf("unreadable file: %v", err)
		}
	}
}

// On a platform of another domain than the sources' (qits-4826) a
// package-lock may name the sources' registry beside the own one, and no
// other place; a pnpm-lock may not, as pnpm fetches from the host it names.
func TestCheckTakesTheSourcesRegistry(t *testing.T) {
	const own, sources = "https://registry.qits.example.org/artifacts/npm/npmjs/a.tgz", "https://registry.qits.sources.example/artifacts/npm/npmjs/a.tgz"
	npm := func(resolved ...string) map[string]string {
		var pkgs []string
		for i, r := range resolved {
			pkgs = append(pkgs, `"node_modules/`+string(rune('a'+i))+`": {"resolved": "`+r+`"}`)
		}
		return map[string]string{"package-lock.json": `{"lockfileVersion": 3, "packages": {` + strings.Join(pkgs, ",") + `}}`}
	}
	const told = "qits.sources.example"
	for _, c := range []struct {
		name, prefix string
		files        map[string]string
		ok           bool
	}{
		{"the sources' registry", told, npm(sources), true},
		{"the own registry", told, npm(own), true},
		{"both, as a bump leaves it", told, npm(own, sources), true},
		{"npm-shrinkwrap", told, map[string]string{"npm-shrinkwrap.json": npm(sources)["package-lock.json"]}, true},
		{"lockfileVersion 1", told, map[string]string{"package-lock.json": `{"lockfileVersion": 1, "dependencies": {"a": {"version": "1.0.0", "resolved": "` + sources + `"}}}`}, true},
		{"untold", "", npm(sources), false},
		{"told the domain's own", "qits.example.org", npm(sources), false},
		{"npmjs beside it", told, npm(sources, "https://registry.npmjs.org/a/-/a-1.0.0.tgz"), false},
		{"http", told, npm("http://registry.qits.sources.example/a.tgz"), false},
		{"an upper-case scheme", told, npm("HTTPS://registry.qits.sources.example/a.tgz"), false},
		{"a longer host", told, npm("https://registry.qits.sources.example.evil.org/a.tgz"), false},
		{"a user part", told, npm("https://registry.qits.sources.example@evil.org/a.tgz"), false},
		{"a user before the host", told, npm("https://u@registry.qits.sources.example/a.tgz"), false},
		{"a port", told, npm("https://registry.qits.sources.example:8443/a.tgz"), false},
		{"another host of the sources", told, npm("https://githost.qits.sources.example/a.tgz"), false},
		{"the module prefix itself", told, npm("https://qits.sources.example/a.tgz"), false},
		{"no path", told, npm("https://registry.qits.sources.example"), false},
		{"a pnpm tarball", told, map[string]string{"pnpm-lock.yaml": "packages:\n  a@1.0.0:\n    resolution: {tarball: " + sources + "}\n"}, false},
		{"a pnpm tarball of the own registry", told, map[string]string{"pnpm-lock.yaml": "packages:\n  a@1.0.0:\n    resolution: {tarball: " + own + "}\n"}, true},
	} {
		if _, err := Check(tree(c.files), "example.org", c.prefix); (err == nil) != c.ok {
			t.Errorf("%s: %v", c.name, err)
		}
	}
	// A prefix that is no domain's opens nothing, and stops the check.
	for _, prefix := range []string{"github.com", "qits.evil", "qits.sources.example/x", "qits.a.b@evil.org", "qits.a.b:1", "qits..b.c", " "} {
		if _, err := Check(tree(npm(own)), "example.org", prefix); err == nil || !strings.Contains(err.Error(), "names no domain") {
			t.Errorf("the prefix %q: %v", prefix, err)
		}
	}
}
