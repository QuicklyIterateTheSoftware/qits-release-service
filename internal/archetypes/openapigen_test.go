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
	"qits.wohlben.eu/qits-release-service/internal/failures"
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
	for _, name := range []string{"qits-network-access-goservice", "qits-public-service"} {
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
	before := []string{"test"}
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

// A red check does not end go-service's build and test; the summary of its log
// reads which one was red from the lines the script prints (qits-5543), with
// and without a failed test beside it.
func TestARedCheckIsReadFromTheScriptsOwnLog(t *testing.T) {
	plan, err := Plan([]byte("archetype: go-service\n"), nil, false)
	if err != nil {
		t.Fatal(err)
	}
	step, _ := planStep(t, plan, dsl.Build, "build and test")
	real, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	const stale = "sqlc diff (./sqlc.yaml)|the code generated from ./sqlc.yaml is stale — run sqlc generate and commit the result|x/q.sql.go"
	const vet = "sqlc vet (./sqlc.yaml)|q.sql: A: no-x: no many queries"
	const refused = "openapigen check|x.go:1 makes X without Y"
	for name, c := range map[string]struct {
		red, body string
		want      []string
	}{
		"all green":         {"", "X()", nil},
		"sqlc diff":         {"diff", "X()", []string{stale}},
		"sqlc vet":          {"vet", "X()", []string{vet}},
		"openapigen":        {"run", "X()", []string{refused}},
		"no openapigen":     {"list", "X()", []string{"openapigen check|docs/openapi.yml needs the openapigen of qits-integrations-golib, and go.mod does not give it (qits-4859)|no such package"}},
		"all, and one test": {"diff vet run", `t.Fatal("boom")`, []string{stale, vet, refused, "TestX|x_test.go:5: boom"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := repoDir(t, "archetype: go-service\n", false)
			bin := goTree(t, dir, "", c.body)
			if err := os.MkdirAll(filepath.Join(dir, "docs"), 0o755); err != nil {
				t.Fatal(err)
			}
			for path, content := range map[string]string{
				filepath.Join(dir, "docs", "openapi.yml"): "openapi: 3.1.0\n",
				filepath.Join(dir, "sqlc.yaml"):           "version: \"2\"\n",
				filepath.Join(bin, "sqlc"): `#!/bin/bash
case " $RED " in *" $1 "*) ;; *) exit 0 ;; esac
[ "$1" = diff ] && printf -- '--- a/x/q.sql.go\n+++ b/x/q.sql.go\n@@ -1 +1 @@\n-a\n+b\n' || echo "q.sql: A: no-x: no many queries" >&2
exit 1
`,
				filepath.Join(bin, "go"): `#!/bin/bash
red() { case " $RED " in *" $1 "*) return 0 ;; esac; return 1; }
case "$1" in
  list) if red list; then echo "no such package" >&2; exit 1; fi ;;
  run)
    echo "openapigen: technical ids in answers: 14, and 0 more excepted in openapigen.yaml" >&2
    if red run; then printf 'openapigen: x.go:1 makes X without Y\nexit status 1\n' >&2; exit 1; fi ;;
  *) exec "$REAL" "$@" ;;
esac
`,
			} {
				if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			out, _, err := tryStep(t, step, dir, bin, "QITS_CI_REPO_NAME=qits-new-goservice", "QITS_CI_SHA="+strings.Repeat("a", 40),
				dsl.RootEnv+"="+t.TempDir(), dsl.GoModulePrefixEnv+"=", "REAL="+real, "RED="+c.red)
			var got []string
			for _, f := range failures.Summarize(out).Failures {
				got = append(got, strings.Join(append([]string{f.Name}, f.Lines...), "|"))
			}
			if (err == nil) != (c.want == nil) || !slices.Equal(got, c.want) {
				t.Errorf("%v, read %q, want %q from\n%s", err, got, c.want, out)
			}
		})
	}
}
