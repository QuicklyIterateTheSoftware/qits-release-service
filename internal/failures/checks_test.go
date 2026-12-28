package failures_test

import (
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/failures"
)

func red(name string, lines ...string) failures.Failure {
	return failures.Failure{Kind: apigen.ReleaseStepFailureDtoKindError.String(), Name: name, Lines: append([]string{}, lines...)}
}

const usageview = "internal/checkout/usageview.go:17 makes apigen.ReleaseRequestUsageDto without Totals, which docs/openapi.yml requires; name each, a zero value too"

// qrels-rr-446's build and test (step 513181, shortened): openapigen check was
// red, its reports above its reason, and then every test passed.
func TestARedOpenapigenBeforePassedTests(t *testing.T) {
	log := read(t, "go-check.log")
	check(t, failures.Summarize(log), red("openapigen check", usageview))
	// Without go run's exit status the check was green.
	check(t, failures.Summarize(strings.Replace(log, "exit status 1\n", "", 1)), []failures.Failure{}...)
}

// Tests that failed are shown as before; a red check beside them is named
// first, in the text with one line of its message.
func TestARedCheckBesideFailedTests(t *testing.T) {
	log := "sqlc diff and sqlc vet for ./sqlc.yaml\n# package x\nq.sql:5:1: relation \"b\" does not exist\nsqlc: sqlc vet refused ./sqlc.yaml\n" +
		"go vet and go test in .\n=== FAIL: p TestA (0.00s)\n    a_test.go:1: a\n    a_test.go:2: b\n"
	s := failures.Summarize(log)
	check(t, s, red("sqlc vet (./sqlc.yaml)", `q.sql:5:1: relation "b" does not exist`), test("p TestA", "a_test.go:1: a", "a_test.go:2: b"))
	if got, want := s.Text(0), "1 test failed, 1 error:\n- sqlc vet (./sqlc.yaml)\n    q.sql:5:1: relation \"b\" does not exist\n- p TestA\n    a_test.go:1: a\n    a_test.go:2: b"; got != want {
		t.Fatalf("%q, want %q", got, want)
	}
}

func TestRedChecks(t *testing.T) {
	const tests = "go vet and go test in .\n✓  p (1s)\n"
	const start = "sqlc diff and sqlc vet for ./sqlc.yaml\n"
	const stale = "sqlc: the code generated from ./sqlc.yaml is stale — run sqlc generate and commit the result\n"
	const isStale = "the code generated from ./sqlc.yaml is stale — run sqlc generate and commit the result"
	const failed = "=== FAIL: p TestA (0.00s)\n    a_test.go:1: a\n"
	const report = "openapigen: technical ids in answers: 1, and 0 more excepted in openapigen.yaml\n"
	const lib = "../../go/pkg/mod/qits.example/golib@v1/openapigen/main.go"
	const broken = "# qits.example/golib/openapigen\n" + lib + ":12:2: undefined: x\n" + lib + ":14:5: undefined: y\n"
	const many = "# m\nm.go:1:1: bad\nm.go:2:1: bad\nm.go:3:1: bad\nm.go:4:1: bad\nm.go:5:1: bad\n"
	const panics = "panic: runtime error: index out of range [3] with length 3\n\ngoroutine 1 [running]:\nmain.check(...)\n\t/m/check.go:12 +0x1d\n" +
		"main.main()\n\t/m/main.go:9 +0x2c\nexit status 2\n"
	diff := func(files ...string) (out string) {
		for _, f := range files {
			out += "--- a/" + f + "\n+++ b/" + f + "\n@@ -1 +1 @@\n-a\n+b\n"
		}
		return out
	}
	for name, c := range map[string]struct {
		log  string
		want []failures.Failure
	}{
		"stale code names its files": {start + "--- a/x/q.sql.go\n+++ b/x/q.sql.go\n@@ -1 +1 @@\n-a\n+b\n" + stale + tests,
			[]failures.Failure{red("sqlc diff (./sqlc.yaml)", "the code generated from ./sqlc.yaml is stale — run sqlc generate and commit the result", "x/q.sql.go")}},
		"both of sqlc, and openapigen": {start + "# package x\nq.sql:5:1: no b\n" + stale + "q.sql: A: no-x: no\nsqlc: sqlc vet refused ./sqlc.yaml\ngo: downloading x v1\nopenapigen: one\nexit status 1\n" + tests,
			[]failures.Failure{red("sqlc diff (./sqlc.yaml)", "the code generated from ./sqlc.yaml is stale — run sqlc generate and commit the result", "q.sql:5:1: no b"),
				red("sqlc vet (./sqlc.yaml)", "q.sql: A: no-x: no"), red("openapigen check", "one")}},
		"two stale files": {start + diff("a.go", "b.go") + stale + tests,
			[]failures.Failure{red("sqlc diff (./sqlc.yaml)", isStale, "a.go", "b.go")}},
		"four stale files": {start + diff("a.go", "b.go", "c.go", "d.go") + stale + tests,
			[]failures.Failure{red("sqlc diff (./sqlc.yaml)", isStale, "a.go", "b.go and 2 more")}},
		"openapigen does not compile, beside a failed test": {start + broken + tests + failed,
			[]failures.Failure{compile(lib+":12:2", "undefined: x"), compile(lib+":14:5", "undefined: y"), test("p TestA", "a_test.go:1: a")}},
		"openapigen does not compile": {start + broken + tests,
			[]failures.Failure{compile(lib+":12:2", "undefined: x"), compile(lib+":14:5", "undefined: y")}},
		"many errors do not push the failed test out": {many + tests + failed,
			[]failures.Failure{compile("m.go:1:1", "bad"), compile("m.go:2:1", "bad"), compile("m.go:3:1", "bad"), test("p TestA", "a_test.go:1: a"),
				compile("m.go:4:1", "bad"), compile("m.go:5:1", "bad")}},
		"openapigen panics after its reports": {start + report + "openapigen: texts that become an enum: 0\n" + panics + tests,
			[]failures.Failure{red("openapigen check", "panic: runtime error: index out of range [3] with length 3", "(5 more lines below this one in the log)")}},
		"openapigen panics before any report": {start + panics + tests,
			[]failures.Failure{red("openapigen check", "panic: runtime error: index out of range [3] with length 3", "(5 more lines below this one in the log)")}},
		"sqlc panics": {start + strings.TrimSuffix(panics, "exit status 2\n") + "sqlc: sqlc vet refused ./sqlc.yaml\n" + tests,
			[]failures.Failure{red("sqlc vet (./sqlc.yaml)", "panic: runtime error: index out of range [3] with length 3", "(5 more lines below this one in the log)")}},
		"no sqlc": {"sqlc: this repository has sqlc configs and this step has no sqlc (the ci-slot image carries it from qits-3131 on)\n" + tests,
			[]failures.Failure{red("sqlc", "this repository has sqlc configs and this step has no sqlc (the ci-slot image carries it from qits-3131 on)")}},
		"a library without openapigen": {"no required module provides it\nopenapigen: docs/openapi.yml needs the openapigen of qits-integrations-golib, and go.mod does not give it (qits-4859)\n" + tests,
			[]failures.Failure{red("openapigen check", "docs/openapi.yml needs the openapigen of qits-integrations-golib, and go.mod does not give it (qits-4859)", "no required module provides it")}},
		"many refusals": {"openapigen: one\nopenapigen: two\nopenapigen: three\nopenapigen: four\nexit status 1\n" + tests,
			[]failures.Failure{red("openapigen check", "three", "four", "(2 more lines above these in the log)")}},
		"openapigen killed": {"openapigen: technical ids in answers: 1, and 0 more excepted in openapigen.yaml\nsignal: killed\n" + tests,
			[]failures.Failure{red("openapigen check", "signal: killed")}},
		"all green": {start + "openapigen: technical ids in answers: 1, and 0 more excepted in openapigen.yaml\n" + tests, nil},
		// A test's output may quote the script's lines, as this repository's own do.
		"after the tests began":   {tests + stale + "openapigen: one\nexit status 1\n", nil},
		"in another tool's log":   {stale + "openapigen: one\nexit status 1\n", nil},
		"no line of openapigen's": {"exit status 1\n" + tests, nil},
	} {
		t.Run(name, func(t *testing.T) { check(t, failures.Summarize(c.log), append([]failures.Failure{}, c.want...)...) })
	}
}

func TestWithoutPassed(t *testing.T) {
	passed := []string{"✓  internal/app (71ms) (coverage: 0.0% of statements in ./...)", "∅  docs", "ok  \tp\t0.1s", "?   \tp\t[no test files]", "PASS", "=== RUN   TestA",
		"    --- PASS: TestA/b (0.00s)", " \x1b[32m✓\x1b[39m src/a.spec.ts (3 tests) 12ms", "2026-12-27T16:38:34Z ✓  p (1s)", "coverage: 3.0% of statements",
		"[INFO] Running eu.example.ATest", "[INFO] Tests run: 12, Failures: 0, Errors: 0, Skipped: 0, Time elapsed: 0.1 s -- in eu.example.ATest",
		"[WARNING] Tests run: 3, Failures: 0, Errors: 0, Skipped: 1", "PASS src/a.spec.ts (5.1 s)", "PASS src/b.test.jsx",
		"  ok 1 [chromium] › a.spec.ts:3:1 › opens (1.2s)"}
	kept := []string{"sqlc: x", "✓ built in 1.2s", "✓ 120 modules transformed.", "DONE 5 tests in 1s", "ok, go on", "--- FAIL: TestA (0s)",
		"[ERROR] Tests run: 3, Failures: 1, Errors: 0, Skipped: 0", "[ERROR] Tests run: 3, Failures: 0, Errors: 1, Skipped: 0", "[INFO] Running a tool of two words",
		"FAIL src/a.spec.ts", "PASS the salt", "not ok 1 [chromium] › a.spec.ts:3:1 › opens (1.2s)", "ok 1 file", ""}
	rest, dropped := failures.WithoutPassed(strings.Join(append(append([]string{}, passed...), kept...), "\n"))
	if want := strings.Join(kept, "\n"); rest != want || dropped != len(passed) {
		t.Fatalf("%d dropped, left %q", dropped, rest)
	}
}
