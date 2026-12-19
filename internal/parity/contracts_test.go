package parity

import (
	"strings"
	"testing"
)

// contracts: is read as qits-ci's CiContracts reads pacts: and mirror:;
// what it refuses is an error naming the file and the key.
func TestReadContracts(t *testing.T) {
	c := contractsOf(t, []byte(`archetype: app
contracts:
  application: x
  pacts:
    qits-ci-service: { packages: [maven] }
    qits-projects-service: { packages: [npm] }
  mirror:
    repository: qits-platform-access-monorepo
    framework: " pact-js "
    excluded:
      qits-system-service: "the CLI has no system verbs"
      qits-workspaces-service:
        getAgentActiveProcess: "a live terminal view"
`))
	if strings.Join(c.Pacts, ",") != "qits-ci-service,qits-projects-service" || c.Mirror.Repository != cliRepo || c.Mirror.Framework != "pact-js" ||
		!c.Mirror.excludes("qits-system-service", "any") || !c.Mirror.excludes("qits-workspaces-service", "getAgentActiveProcess") ||
		c.Mirror.excludes("qits-workspaces-service", "other") || c.Mirror.excludes("qits-ci-service", "listRuns") {
		t.Fatalf("%+v %+v", c, c.Mirror)
	}
	if got := strings.Join(PactPaths("qits-landing-app", c), ","); got != "pacts/qits-landing-app_qits-ci-service.json,pacts/qits-landing-app_qits-projects-service.json" {
		t.Fatal(got)
	}
	if PactPaths("x", nil) != nil {
		t.Fatal("paths of nothing")
	}
	for _, none := range []string{"", "archetype: app\n", "# nothing\n"} {
		if c, err := ReadContracts([]byte(none)); c != nil || err != nil {
			t.Fatalf("%q: %+v %v", none, c, err)
		}
	}
	if c := contractsOf(t, []byte("contracts:\n  application: x\n")); c.Mirror != nil || c.Pacts != nil {
		t.Fatalf("%+v", c)
	}
	for yml, want := range map[string]string{
		"contracts: [unclosed\n":     "does not parse",
		"- a\n":                      "a mapping at the document root",
		"contracts: x\n":             "contracts must be a mapping",
		"contracts:\n  pacts: [a]\n": "contracts.pacts must be a mapping",
		"contracts:\n  pacts:\n    qits-ci: {}\n":                                              "names provider 'qits-ci'",
		"contracts:\n  mirror: x\n":                                                            "must be a mapping of { repository, framework, excluded }",
		"contracts:\n  mirror: { repository: a, extra: 1 }\n":                                  "unknown key 'extra'",
		"contracts:\n  mirror: { framework: pact-js }\n":                                       "contracts.mirror.repository is missing",
		"contracts:\n  mirror: { repository: Upper }\n":                                        "contracts.mirror.repository is 'Upper'",
		"contracts:\n  mirror: { repository: a, framework: ' ' }\n":                            "contracts.mirror.framework must be the name",
		"contracts:\n  mirror: { repository: a, excluded: [x] }\n":                             "contracts.mirror.excluded must be a mapping",
		"contracts:\n  mirror: { repository: a, excluded: { x: y } }\n":                        "contracts.mirror.excluded names provider 'x'",
		"contracts:\n  mirror: { repository: a, excluded: { qits-ci-service: {} } }\n":         "excludes no operation",
		"contracts:\n  mirror: { repository: a, excluded: { qits-ci-service: ' ' } }\n":        "must be the reason it is excluded",
		"contracts:\n  mirror: { repository: a, excluded: { qits-ci-service: 3 } }\n":          "must be the reason it is excluded",
		"contracts:\n  mirror: { repository: a, excluded: { qits-ci-service: { '': r } } }\n":  "names operation ''",
		"contracts:\n  mirror: { repository: a, excluded: { qits-ci-service: { op: '' } } }\n": "excluded.qits-ci-service.op must be the reason",
	} {
		if _, err := ReadContracts([]byte(yml)); err == nil || !strings.Contains(err.Error(), want) || !strings.HasPrefix(err.Error(), ReleasePath) {
			t.Fatalf("%q: %v", yml, err)
		}
	}
}

func TestReadMirrorRows(t *testing.T) {
	m, err := ReadMirror([]byte("contracts:\n" +
		"  pacts:\n    not a provider: {}\n" +
		"  mirror:\n" +
		"    repository: qits-landing-app\n" +
		"    excluded:\n" +
		"      qits-b-service:\n        zed: \"z\"\n        alpha: \"a\"\n" +
		"      qits-a-service: \"whole\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	got := m.Rows()
	want := []ExclusionRow{
		{"qits-a-service", WholeProvider, "whole"},
		{"qits-b-service", "alpha", "a"},
		{"qits-b-service", "zed", "z"},
	}
	if len(got) != len(want) {
		t.Fatalf("rows = %+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("row %d = %+v, want %+v", i, got[i], want[i])
		}
	}
	if m, err := ReadMirror([]byte("contracts:\n  application: x\n")); m != nil || err != nil {
		t.Errorf("no mirror: %+v %v", m, err)
	}
	if _, err := ReadMirror([]byte("contracts:\n  mirror: { repository: x, colour: red }\n")); err == nil {
		t.Error("an unknown mirror key was accepted")
	}
}
