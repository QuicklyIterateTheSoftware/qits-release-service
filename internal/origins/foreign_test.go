package origins

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The go and npm artifacts of the project nodes, as qits-release tells them
// (qits-5177, measured 2026-12-25).
var nodes = []Package{
	{Ecosystem: EcosystemGo, Name: "qits.example.org/nodes-control-golden-masters", Repository: "nodes-control-goservice", Project: "nodes"},
	{Ecosystem: EcosystemNpm, Name: "@qits/nodes-control-golden-masters", Repository: "nodes-control-goservice", Project: "nodes"},
}

const (
	nodesModule  = "qits.example.org/nodes-control-golden-masters"
	nodesPackage = "@qits/nodes-control-golden-masters"
	// A go.mod as the estate writes them: a qits module, a toolchain, a
	// tool and a godebug, none of it foreign.
	goModClean = `module qits.example.org/qits-x-goservice

go 1.27.0

toolchain go1.27.1

godebug default=go1.21

tool golang.org/x/tools/cmd/stringer

require (
	qits.example.org/qits-integrations-golib v0.20261225.40540
	gopkg.in/yaml.v3 v3.0.1
)

require golang.org/x/tools v0.30.0 // indirect
`
	goSumClean = "qits.example.org/qits-integrations-golib v0.20261225.40540 h1:abc=\nqits.example.org/qits-integrations-golib v0.20261225.40540/go.mod h1:def=\n"
)

func lockfileWith(name string) string {
	return `{"lockfileVersion": 3, "packages": {"": {"name": "x"}, "node_modules/` + name +
		`": {"version": "1.0.0", "resolved": "https://registry.qits.example.org/artifacts/npm/npm/x.tgz"}}}`
}

// A file of every kind that names the nodes module or package is refused,
// naming the file, the name, its repository and its project; a clean one
// of each kind passes.
func TestForeignNames(t *testing.T) {
	cases := []struct {
		name  string
		files map[string]string
		named string // "": passes
	}{
		{"clean go files", map[string]string{"go.mod": goModClean, "go.sum": goSumClean, "web/package.json": `{"dependencies": {"@qits/x": "1"}}`,
			"web/package-lock.json": npmClean, "ui/pnpm-lock.yaml": pnpmClean}, ""},
		{"go.mod require", map[string]string{"go.mod": goModClean + "require " + nodesModule + " v0.1.0\n"}, nodesModule},
		{"go.mod require, indirect in a block", map[string]string{"svc/go.mod": "module qits.example.org/x\n\nrequire (\n\t" + nodesModule + " v0.1.0 // indirect\n)\n"}, nodesModule},
		{"go.mod replace old", map[string]string{"go.mod": goModClean + "replace " + nodesModule + " => ./gm\n"}, nodesModule},
		{"go.mod replace new", map[string]string{"go.mod": goModClean + "replace qits.example.org/x-golden-masters => " + nodesModule + " v0.1.0\n"}, nodesModule},
		{"go.work replace", map[string]string{"go.work": "go 1.27.0\n\nuse .\n\nreplace " + nodesModule + " v0.1.0 => ../gm\n"}, nodesModule},
		{"go.sum", map[string]string{"go.sum": goSumClean + nodesModule + " v0.1.0 h1:x=\n"}, nodesModule},
		{"go.sum, its go.mod line alone", map[string]string{"go.sum": goSumClean + nodesModule + " v0.1.0/go.mod h1:x=\n"}, nodesModule},
		{"go.sum, a module written with /go.mod", map[string]string{"go.sum": nodesModule + "/go.mod v0.1.0 h1:x=\n"}, nodesModule},
		{"package.json dependencies", map[string]string{"web/package.json": `{"dependencies": {"` + nodesPackage + `": "^1.0.0"}}`}, nodesPackage},
		{"package.json devDependencies", map[string]string{"package.json": `{"devDependencies": {"` + nodesPackage + `": "^1.0.0"}}`}, nodesPackage},
		{"package.json optionalDependencies", map[string]string{"package.json": `{"optionalDependencies": {"` + nodesPackage + `": "^1.0.0"}}`}, nodesPackage},
		{"package.json peerDependencies", map[string]string{"package.json": `{"peerDependencies": {"` + nodesPackage + `": "*"}}`}, nodesPackage},
		{"package.json npm: alias", map[string]string{"package.json": `{"devDependencies": {"gm": "npm:` + nodesPackage + `@^1.0.0"}}`}, nodesPackage},
		{"package-lock.json packages key", map[string]string{"package-lock.json": lockfileWith(nodesPackage)}, nodesPackage},
		{"package-lock.json nested key", map[string]string{"package-lock.json": lockfileWith("a/node_modules/" + nodesPackage)}, nodesPackage},
		{"package-lock.json aliased entry", map[string]string{"package-lock.json": `{"lockfileVersion": 3, "packages": {"node_modules/gm": {"name": "` + nodesPackage +
			`", "version": "1.0.0", "resolved": "https://registry.qits.example.org/artifacts/npm/npm/x.tgz"}}}`}, nodesPackage},
		{"npm-shrinkwrap.json", map[string]string{"npm-shrinkwrap.json": lockfileWith(nodesPackage)}, nodesPackage},
		{"package-lock.json v1 nested dependencies", map[string]string{"package-lock.json": `{"lockfileVersion": 1, "dependencies": {"a": {"version": "1.0.0", "dependencies": {"` +
			nodesPackage + `": {"version": "1.0.0"}}}}}`}, nodesPackage},
		{"pnpm-lock.yaml importer", map[string]string{"pnpm-lock.yaml": "lockfileVersion: '9.0'\nimporters:\n  .:\n    devDependencies:\n      '" + nodesPackage + "':\n        specifier: ^1.0.0\n        version: 1.0.0\n"}, nodesPackage},
		{"pnpm-lock.yaml importer alias", map[string]string{"pnpm-lock.yaml": "lockfileVersion: '9.0'\nimporters:\n  .:\n    dependencies:\n      gm:\n        specifier: npm:" + nodesPackage + "@^1.0.0\n        version: '" + nodesPackage + "@1.0.0'\n"}, nodesPackage},
		{"pnpm-lock.yaml packages", map[string]string{"pnpm-lock.yaml": "lockfileVersion: '9.0'\npackages:\n  '" + nodesPackage + "@1.0.0':\n    resolution: {integrity: sha512-x}\n"}, nodesPackage},
		{"pnpm-lock.yaml packages, lockfile 5", map[string]string{"pnpm-lock.yaml": "lockfileVersion: 5.4\npackages:\n  /" + nodesPackage + "/1.0.0:\n    resolution: {integrity: sha512-x}\n"}, nodesPackage},
		// A name is the whole name: a module or package it is a prefix of is another.
		{"a longer module", map[string]string{"go.mod": goModClean + "require " + nodesModule + "-extra v0.1.0\n"}, ""},
		{"a longer package", map[string]string{"package.json": `{"dependencies": {"` + nodesPackage + `-extra": "1"}}`}, ""},
		{"the package as a script's text", map[string]string{"package.json": `{"scripts": {"x": "` + nodesPackage + `"}}`}, ""},
		// A file neither go nor npm can use names nothing they fetch.
		{"a go.mod template", map[string]string{"templates/go.mod": "module {{.Module}}\n\nrequire {{range .Requires}}\n"}, ""},
		{"a package.json template", map[string]string{"templates/package.json": `{"name": "{{.Name}}", "dependencies": {{.Deps}}}`}, ""},
		{"inside node_modules", map[string]string{"node_modules/x/package.json": `{"dependencies": {"` + nodesPackage + `": "1"}}`}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := CheckWith(tree(tc.files), Options{Domain: "example.org", Foreign: nodes})
			if tc.named == "" {
				if err != nil {
					t.Fatalf("refused:\n%v", err)
				}
				return
			}
			var e *Error
			if !errors.As(err, &e) {
				t.Fatalf("passed, want a refusal naming %s", tc.named)
			}
			var file string
			for f := range tc.files {
				file = f
			}
			want := "qits-release: " + file + " names " + tc.named + ", which nodes-control-goservice of the project nodes releases; " +
				"a repository of the project qits names no module of another project. Write the pact from a committed copy of its golden masters " +
				"(qits-integrations-golib README, contracts, \"A provider of another project\")."
			if err.Error() != want {
				t.Errorf("refusal:\n%s\nwant:\n%s", err, want)
			}
		})
	}
}

// The platform's prefix is either the domain's or QITS_GO_MODULE_PREFIX
// (qits-4823), on either side: the sources may name a module under the
// other one.
func TestForeignGoModuleUnderTheOtherPrefix(t *testing.T) {
	sources := "qits.sources.example/nodes-control-golden-masters"
	o := Options{Domain: "example.org", GoModulePrefix: "qits.sources.example", Foreign: nodes}
	_, err := CheckWith(tree(map[string]string{"go.mod": goModClean + "require " + sources + " v0.1.0\n"}), o)
	if err == nil || !strings.Contains(err.Error(), "go.mod names "+sources+", which nodes-control-goservice") {
		t.Errorf("the sources' prefix in the file: %v", err)
	}
	o.Foreign = []Package{{Ecosystem: EcosystemGo, Name: sources, Repository: "nodes-control-goservice", Project: "nodes"}}
	_, err = CheckWith(tree(map[string]string{"go.sum": nodesModule + " v0.1.0 h1:x=\n"}), o)
	if err == nil || !strings.Contains(err.Error(), "go.sum names "+nodesModule+",") {
		t.Errorf("the sources' prefix in the set: %v", err)
	}
	// Without the prefix told, another platform's module is another module.
	o = Options{Domain: "example.org", Foreign: nodes}
	if _, err := CheckWith(tree(map[string]string{"go.mod": goModClean + "require " + sources + " v0.1.0\n"}), o); err != nil {
		t.Errorf("another prefix, untold: %v", err)
	}
}

// A foreign name and a foreign origin are both told, the origin with its
// advice; one file names a module once however often it does.
func TestForeignNamesBesideOrigins(t *testing.T) {
	files := map[string]string{
		"go.sum":            nodesModule + " v0.1.0 h1:x=\n" + nodesModule + " v0.1.0/go.mod h1:y=\n",
		"package-lock.json": npmBad,
	}
	counts, err := CheckWith(tree(files), Options{Domain: "example.org", Foreign: nodes})
	var e *Error
	if !errors.As(err, &e) || len(e.Problems) != 2 {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(err.Error(), "regenerate it against the public registries") || strings.Count(err.Error(), "go.sum names ") != 1 {
		t.Errorf("refusal:\n%v", err)
	}
	if counts.Lockfiles != 1 || counts.Manifests != 2 {
		t.Errorf("counts = %+v", counts)
	}
}

// With no foreign set no Go file is read: a go.mod that names the module
// passes, and so does one that cannot be read.
func TestNoForeignSetReadsNoGoFile(t *testing.T) {
	files := tree(map[string]string{"go.mod": "require " + nodesModule + " v0.1.0\n", "package.json": `{"dependencies": {"` + nodesPackage + `": "1"}}`})
	if counts, err := CheckWith(failFS{MapFS: files, open: "go.mod"}, Options{Domain: "example.org"}); err != nil || counts.Manifests != 0 {
		t.Errorf("no foreign set: %+v %v", counts, err)
	}
	if _, err := CheckWith(failFS{MapFS: files, open: "go.mod"}, Options{Domain: "example.org", Foreign: []Package{}}); err == nil ||
		!strings.Contains(err.Error(), "go.mod: the file cannot be read") {
		t.Errorf("an unreadable go.mod with a set: %v", err)
	}
	if _, err := CheckWith(files, Options{Domain: "example.org", Foreign: []Package{}}); err != nil {
		t.Errorf("an empty set: %v", err)
	}
}

func TestPackagesRoundTrip(t *testing.T) {
	encoded, err := EncodePackages(append([]Package{nodes[1], nodes[0]}, nodes[1]))
	if err != nil {
		t.Fatal(err)
	}
	want := `[{"ecosystem":"go","name":"qits.example.org/nodes-control-golden-masters","repository":"nodes-control-goservice","project":"nodes"},` +
		`{"ecosystem":"npm","name":"@qits/nodes-control-golden-masters","repository":"nodes-control-goservice","project":"nodes"}]`
	if encoded != want {
		t.Errorf("encoded:\n%s\nwant:\n%s", encoded, want)
	}
	if none, _ := EncodePackages(nil); none != "[]" {
		t.Errorf("none = %s", none)
	}
	got, err := ParsePackages(encoded)
	if err != nil || len(got) != 2 || got[0] != nodes[0] {
		t.Errorf("parsed %+v %v", got, err)
	}
	for _, bad := range []string{"x", "{}", "null", `[{"ecosystem":"maven","name":"a","repository":"r","project":"p"}]`,
		`[{"ecosystem":"go","name":"","repository":"r","project":"p"}]`, `[{"ecosystem":"go","name":"a","repository":"r","project":"p","x":1}]`, "[] []"} {
		if _, err := ParsePackages(bad); err == nil {
			t.Errorf("%s parsed", bad)
		}
	}
}

// The command reads QITS_FOREIGN_PACKAGES and QITS_FOREIGN_PACKAGES_UNKNOWN.
func TestMainTakesTheForeignSet(t *testing.T) {
	fold := filepath.Join(t.TempDir(), "fold")
	if err := os.MkdirAll(fold, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fold, "go.mod"), []byte(goModClean+"require "+nodesModule+" v0.1.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	set, err := EncodePackages(nodes)
	if err != nil {
		t.Fatal(err)
	}
	run := func(more map[string]string) (int, string, string) {
		vars := map[string]string{"QITS_WORKTREE": fold, "QITS_DOMAIN": "example.org"}
		for k, v := range more {
			vars[k] = v
		}
		var out, errs bytes.Buffer
		code := Main(env(vars), &out, &errs)
		return code, out.String(), errs.String()
	}
	if code, out, errs := run(map[string]string{"QITS_FOREIGN_PACKAGES": set}); code != 1 ||
		!strings.Contains(errs, "go.mod names "+nodesModule+", which nodes-control-goservice of the project nodes releases") {
		t.Errorf("a foreign module: %d %q %q", code, out, errs)
	}
	if code, out, errs := run(map[string]string{"QITS_FOREIGN_PACKAGES": "[]"}); code != 0 ||
		!strings.Contains(out, "none names any of the 0 module(s)") {
		t.Errorf("none foreign: %d %q %q", code, out, errs)
	}
	if code, out, errs := run(map[string]string{"QITS_FOREIGN_PACKAGES_UNKNOWN": "qits-maintenance answered\n500"}); code != 0 ||
		!strings.Contains(out, "qits-release: modules of other projects not checked: qits-maintenance answered 500\n") {
		t.Errorf("unknown: %d %q %q", code, out, errs)
	}
	if code, out, errs := run(nil); code != 0 || strings.Contains(out, "other projects") {
		t.Errorf("not told: %d %q %q", code, out, errs)
	}
	for _, bad := range []string{"{", `[{"ecosystem":"go"}]`} {
		if code, _, errs := run(map[string]string{"QITS_FOREIGN_PACKAGES": bad}); code != 2 || !strings.Contains(errs, "QITS_FOREIGN_PACKAGES is wrong") {
			t.Errorf("malformed %s: %d %q", bad, code, errs)
		}
	}
}
