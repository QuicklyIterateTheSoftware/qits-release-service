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
	for name, c := range map[string]struct {
		log  string
		want []failures.Failure
	}{
		"stale code names its files": {start + "--- a/x/q.sql.go\n+++ b/x/q.sql.go\n@@ -1 +1 @@\n-a\n+b\n" + stale + tests,
			[]failures.Failure{red("sqlc diff (./sqlc.yaml)", "the code generated from ./sqlc.yaml is stale — run sqlc generate and commit the result", "x/q.sql.go")}},
		"both of sqlc, and openapigen": {start + "# package x\nq.sql:5:1: no b\n" + stale + "q.sql: A: no-x: no\nsqlc: sqlc vet refused ./sqlc.yaml\ngo: downloading x v1\nopenapigen: one\nexit status 1\n" + tests,
			[]failures.Failure{red("sqlc diff (./sqlc.yaml)", "the code generated from ./sqlc.yaml is stale — run sqlc generate and commit the result", "q.sql:5:1: no b"),
				red("sqlc vet (./sqlc.yaml)", "q.sql: A: no-x: no"), red("openapigen check", "one")}},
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
		"    --- PASS: TestA/b (0.00s)", " \x1b[32m✓\x1b[39m src/a.spec.ts (3 tests) 12ms", "2026-12-27T16:38:34Z ✓  p (1s)", "coverage: 3.0% of statements"}
	kept := []string{"sqlc: x", "✓ built in 1.2s", "✓ 120 modules transformed.", "DONE 5 tests in 1s", "ok, go on", "--- FAIL: TestA (0s)", ""}
	rest, dropped := failures.WithoutPassed(strings.Join(append(append([]string{}, passed...), kept...), "\n"))
	if want := strings.Join(kept, "\n"); rest != want || dropped != len(passed) {
		t.Fatalf("%d dropped, left %q", dropped, rest)
	}
}
