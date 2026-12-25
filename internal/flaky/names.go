// Package flaky is the rule for flaky tests (qits-4741): a test is flaky
// when it passed before, failed, and passed again on the commit it failed
// at. It also matches the two names a test has: a runner's log names a
// failed test one way, its JUnit report another.
package flaky

import "strings"

// Match answers the name under which a test that a log calls failed is in
// passed, the names of the JUnit reports; ok is false when it is in none.
// A report's name is the longer one: it has the whole package.
func Match(passed []string, failed string) (name string, ok bool) {
	want := canon(failed)
	if want == "" {
		return "", false
	}
	for _, cut := range []func(string) string{func(s string) string { return s }, method} {
		w := cut(want)
		for _, p := range passed {
			if c := cut(canon(p)); c == w || strings.HasSuffix(c, w) && boundary(c[len(c)-len(w)-1]) {
				return p, true
			}
		}
	}
	return "", false
}

// consumerPacts is the Go test in which a provider verifies the deployed
// consumers' pacts. The go-service archetype relies on the same name.
const consumerPacts = "TestConsumerPacts"

// IsPactTest says whether name, a log's or a report's, is consumerPacts or a
// subtest of it (qits-5294). What it tests is also the deployed pacts, which
// may change while the commit stays the same.
func IsPactTest(name string) bool {
	_, test, ok := strings.Cut("."+canon(name), ".Test")
	top, _, _ := strings.Cut(test, "/")
	return ok && "Test"+top == consumerPacts
}

func boundary(b byte) bool { return b == '.' || b == '/' || b == '$' }

// canon brings a name to one spelling: "<package or file>.<test>".
//
//	go:     internal/server TestA/b      and  qits.x/internal/server.TestA/b
//	maven:  SubTest>BaseTest.method      and  pkg.SubTest.method
//	vitest: src/a.spec.ts > list > item  and  src/a.spec.ts.list > item
func canon(name string) string {
	name = strings.TrimSpace(name)
	if class, rest, ok := strings.Cut(name, ">"); ok && !strings.Contains(name, " > ") && !strings.ContainsAny(class, " /(") {
		if i := strings.LastIndex(before(rest, "(["), "."); i >= 0 {
			name = class + rest[i:]
		}
	}
	if !strings.Contains(name, " > ") {
		if pkg, test, ok := strings.Cut(name, " "); ok && strings.HasPrefix(test, "Test") {
			// gotestsum calls the module's root package ".".
			name = strings.TrimPrefix(pkg+"."+test, "..")
		}
	}
	return strings.ReplaceAll(name, " > ", ".")
}

// method cuts what a JUnit report adds to a parameterized Java test:
// method(String)[1]. A Go subtest keeps its name.
func method(name string) string {
	if strings.Contains(name, "/") {
		return name
	}
	return before(name, "([{")
}

func before(s, chars string) string {
	if i := strings.IndexAny(s, chars); i > 0 {
		return s[:i]
	}
	return s
}
