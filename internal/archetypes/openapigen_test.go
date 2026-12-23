package archetypes

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
)

// leftOut is the list as openapigen reads it.
func leftOut(t *testing.T) map[string]string {
	t.Helper()
	var list map[string]string
	if err := yaml.Unmarshal([]byte(openapigenLeftOut), &list); err != nil {
		t.Fatal(err)
	}
	return list
}

// Each repository left out has a line of its own, "name: reason", as the step
// reads it with grep, and the list stands in go-service's script.
func TestTheRepositoriesLeftOutOfOpenapigen(t *testing.T) {
	list := leftOut(t)
	lines := strings.Split(strings.TrimSuffix(openapigenLeftOut, "\n"), "\n")
	if len(lines) != len(list) || !slices.IsSorted(lines) {
		t.Errorf("%d lines for %d repositories, or not sorted", len(lines), len(list))
	}
	line := regexp.MustCompile(`^[a-z0-9-]+: \S.*$`)
	for _, l := range lines {
		if !line.MatchString(l) {
			t.Errorf("%q is not a repository with a reason", l)
		}
	}
	for _, name := range []string{"qits-onboarding-goservice", "qits-network-access-goservice", "qits-public-service"} {
		if !strings.Contains(list[name], "qits-4989") {
			t.Errorf("%s: %q does not name qits-4989", name, list[name])
		}
	}
	for _, name := range Names() {
		a, err := Load(name)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range a.Steps[dsl.Build] {
			if strings.Contains(s.Script, strings.TrimSpace(leftOutMark)) {
				t.Errorf("%s/%s keeps the mark of the list", name, s.Name)
			}
			if has, want := strings.Contains(s.Script, openapigenLeftOut), name == "go-service" && s.Name == "build and test"; has != want {
				t.Errorf("%s/%s has the list: %v", name, s.Name, has)
			}
		}
	}
}

// go-service checks the generated API before it compiles anything. A
// repository on the list, one without a root go.mod and one without a document
// whose library has no openapigen run what they ran before, and nothing else.
func TestGoServiceChecksTheGeneratedAPI(t *testing.T) {
	plan, err := Plan([]byte("archetype: go-service\n"), nil, false)
	if err != nil {
		t.Fatal(err)
	}
	step, _ := planStep(t, plan, dsl.Build, "build and test")
	real, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	const tool = "qits.example.test/qits-integrations-golib/openapigen"
	before := []string{"vet ./...", "test"}
	checked := append([]string{"list -deps " + tool, "run " + tool + " check -left-out"}, before...)
	type repository struct {
		repo             string
		document, nested bool
		has, passes      bool // the library has openapigen, and check passes
		prefix           string
		green            bool
		calls            []string
		want             string
	}
	cases := map[string]repository{
		"a new service that follows its document":       {repo: "qits-new-goservice", document: true, has: true, passes: true, green: true, calls: checked},
		"one that does not":                             {repo: "qits-new-goservice", document: true, has: true, calls: checked, want: "refused by the fake"},
		"one that registers routes and has no document": {repo: "qits-new-goservice", has: true, calls: checked, want: "refused by the fake"},
		"a document and a library without openapigen": {repo: "qits-new-goservice", document: true, calls: slices.Concat(checked[:1], before),
			want: "docs/openapi.yml needs the openapigen of qits-integrations-golib"},
		"another module prefix": {repo: "qits-new-goservice", document: true, has: true, passes: true, prefix: "qits.sources.example", green: true,
			calls: slices.Concat([]string{"list -deps qits.sources.example/qits-integrations-golib/openapigen",
				"run qits.sources.example/qits-integrations-golib/openapigen check -left-out"}, before)},
		"no document and a library without openapigen": {repo: "names-proof-goservice", green: true, calls: slices.Concat(checked[:1], before), want: "nothing to check"},
		"no root go.mod": {repo: "qits-new-goservice", document: true, nested: true, green: true, calls: before, want: "no root go.mod, nothing to check"},
		"a name that only starts as one of the list": {repo: "qits-dns", document: true, has: true, calls: checked, want: "refused by the fake"},
	}
	// The library of a listed repository may have no openapigen, or one that refuses it.
	for name, reason := range leftOut(t) {
		cases[name] = repository{repo: name, document: true, green: true, calls: before, want: "not checked: " + name + ": " + reason}
		cases[name+", with openapigen"] = repository{repo: name, document: true, has: true, green: true, calls: before, want: "not checked: "}
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir, log := repoDir(t, "archetype: go-service\n", false), filepath.Join(t.TempDir(), "calls")
			sub := ""
			if c.nested {
				sub = "tools"
			}
			bin := goTree(t, dir, sub, "X()")
			if c.document {
				if err := os.MkdirAll(filepath.Join(dir, "docs"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "docs", "openapi.yml"), []byte("openapi: 3.1.0\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			fake := `#!/bin/bash
case "$1" in
  test) echo test >> "$LOG"; exec "$REAL" "$@" ;;
  vet) echo "$*" >> "$LOG"; exec "$REAL" "$@" ;;
  list) echo "$*" >> "$LOG"; [ "$HAS" = true ] || { echo "no openapigen in the fake library" >&2; exit 1; } ;;
  run) echo "${*:1:4}" >> "$LOG"; cp "$5" "$LOG.list"; [ "$PASSES" = true ] || { echo "refused by the fake" >&2; exit 1; } ;;
  *) echo "$*" >> "$LOG"; exit 9 ;;
esac
`
			if err := os.WriteFile(filepath.Join(bin, "go"), []byte(fake), 0o755); err != nil {
				t.Fatal(err)
			}
			yes := map[bool]string{true: "true", false: "false"}
			out, _, err := tryStep(t, step, dir, bin, "QITS_CI_REPO_NAME="+c.repo, "QITS_CI_SHA="+strings.Repeat("a", 40), dsl.RootEnv+"="+t.TempDir(),
				dsl.GoModulePrefixEnv+"="+c.prefix, "LOG="+log, "REAL="+real, "HAS="+yes[c.has], "PASSES="+yes[c.passes])
			b, _ := os.ReadFile(log)
			calls := strings.Split(strings.TrimSpace(string(b)), "\n")
			if (err == nil) != c.green || !slices.Equal(calls, c.calls) || !strings.Contains(out, c.want) {
				t.Errorf("%v, want green %v; ran %q, want %q\n%s", err, c.green, calls, c.calls, out)
			}
			if c.has && slices.Contains(calls, checked[1]) {
				if b, _ := os.ReadFile(log + ".list"); string(b) != openapigenLeftOut {
					t.Errorf("check was handed %q", b)
				}
			}
		})
	}
}
