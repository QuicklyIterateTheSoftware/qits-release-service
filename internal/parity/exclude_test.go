package parity

import (
	"errors"
	"strings"
	"testing"
)

const releaseYML = `archetype: go-service
# the contracts
contracts:
  pacts:
    qits-ci-service: {}
  mirror:
    repository: qits-platform-access-monorepo
    framework: pact-js
    excluded:
      qits-artifacts-goservice:
        getApk: "qits artifacts apk download"
        listApks: "qits artifacts apk list;
          the page shows one app"
      # a whole provider
      qits-certificates-service: "no door"
      qits-deployments-service:
          abortDatabaseMove: "qits deployments database abort"

publish:
  - x
`

// An exclusion is inserted as text, sorted among its siblings with their
// indentation, and the file keeps every other line as it was.
func TestAddExclusion(t *testing.T) {
	cases := []struct {
		name, provider, op, want string
	}{
		{"between two operations", "qits-artifacts-goservice", "getMaven", `        getApk: "qits artifacts apk download"
        getMaven: "the reason"
        listApks: "qits artifacts apk list;`},
		{"first operation", "qits-artifacts-goservice", "deleteApk", `      qits-artifacts-goservice:
        deleteApk: "the reason"
        getApk:`},
		{"after a scalar that runs over two lines", "qits-artifacts-goservice", "zap", `          the page shows one app"
        zap: "the reason"
      # a whole provider`},
		{"a provider's own indentation", "qits-deployments-service", "retire", `          abortDatabaseMove: "qits deployments database abort"
          retire: "the reason"

publish:`},
		{"a new provider block, sorted", "qits-ci-service", "getRun", `      qits-certificates-service: "no door"
      qits-ci-service:
        getRun: "the reason"
      qits-deployments-service:`},
		{"a new provider block, last", "qits-events-service", "getEvent", `          abortDatabaseMove: "qits deployments database abort"
      qits-events-service:
        getEvent: "the reason"
`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := AddExclusion([]byte(releaseYML), c.provider, c.op, "  the reason ")
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(got), c.want) {
				t.Fatalf("got\n%s\nwant it to hold\n%s", got, c.want)
			}
			if n := strings.Count(string(got), "\n") - strings.Count(releaseYML, "\n"); n < 1 || n > 2 {
				t.Fatalf("%d lines added:\n%s", n, got)
			}
			m, err := ReadMirror(got)
			if err != nil || !m.excludes(c.provider, c.op) || m.Excluded[c.provider].Operations[c.op] != "the reason" {
				t.Fatalf("%+v %v", m, err)
			}
		})
	}
}

// A mirror with no excluded gets one, last.
func TestAddExclusionWithoutExcluded(t *testing.T) {
	in := "contracts:\n  mirror:\n    repository: qits-landing-app\n    framework: pact-jvm\nother: 1\n"
	got, err := AddExclusion([]byte(in), "qits-ci-service", "getRun", `a "quoted" <reason> & more`)
	if err != nil {
		t.Fatal(err)
	}
	want := "contracts:\n  mirror:\n    repository: qits-landing-app\n    framework: pact-jvm\n    excluded:\n      qits-ci-service:\n" +
		"        getRun: \"a \\\"quoted\\\" <reason> & more\"\nother: 1\n"
	if string(got) != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// What AddExclusion refuses, writing nothing.
func TestAddExclusionRefusals(t *testing.T) {
	for _, c := range []struct {
		name, content, provider, op, reason string
		want                                error
	}{
		{"no mirror", "contracts:\n  pacts:\n    qits-ci-service: {}\n", "qits-ci-service", "getRun", "r", ErrNoMirror},
		{"no contracts", "archetype: x\n", "qits-ci-service", "getRun", "r", ErrNoMirror},
		{"excluded already", releaseYML, "qits-artifacts-goservice", "getApk", "r", ErrAlreadyExcluded},
		{"a whole provider", releaseYML, "qits-certificates-service", "issue", "r", ErrAlreadyExcluded},
		{"flow style", "contracts:\n  mirror: {repository: qits-landing-app, excluded: {qits-ci-service: {a: b}}}\n", "qits-ci-service", "getRun", "r", ErrNotEditable},
		{"flow-style excluded", "contracts:\n  mirror:\n    repository: qits-landing-app\n    excluded: {qits-ci-service: {a: b}}\n", "qits-ci-service", "getRun", "r", ErrNotEditable},
		{"no reason", releaseYML, "qits-ci-service", "getRun", "  ", nil},
		{"a reason of two lines", releaseYML, "qits-ci-service", "getRun", "a\nb", nil},
		{"a long reason", releaseYML, "qits-ci-service", "getRun", strings.Repeat("x", MaxReasonLength+1), nil},
		{"a bad operation", releaseYML, "qits-ci-service", "get: Run", "r", nil},
		{"a bad provider", releaseYML, "Qits", "getRun", "r", nil},
		{"a file that does not parse", "contracts: [\n", "qits-ci-service", "getRun", "r", nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, err := AddExclusion([]byte(c.content), c.provider, c.op, c.reason)
			if err == nil || got != nil || c.want != nil && !errors.Is(err, c.want) {
				t.Fatalf("%v %s", err, got)
			}
		})
	}
}
