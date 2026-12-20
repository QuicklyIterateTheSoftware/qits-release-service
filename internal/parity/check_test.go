package parity

import (
	"fmt"
	"sort"
	"strings"
	"testing"
)

// The cases of qits-ci's CiPactParityTest, on the same files.

const (
	landingApp = "qits-landing-app"
	cliRepo    = "qits-platform-access-monorepo"
)

// declaration is a release.yml whose contracts pact with providers, plus a
// mirror block.
func declaration(mirror string, providers ...string) []byte {
	s := "contracts:\n  application: x\n"
	if len(providers) == 0 {
		s += "  routes: { from: freezes/ }\n"
	} else {
		s += "  pacts:\n"
	}
	for _, p := range providers {
		s += "    " + p + ": { packages: [maven] }\n"
	}
	return []byte(s + mirror)
}

// pact is a pact v4 file with provider, one interaction per operationId.
func pact(provider string, ops ...string) []byte {
	var is []string
	for _, id := range ops {
		is = append(is, fmt.Sprintf(`{"description":"calls %s","comments":{"references":{"qits-call":{"app":%q,"operationId":%q}}}}`, id, provider, id))
	}
	return []byte(fmt.Sprintf(`{"consumer":{"name":"c"},"provider":{"name":%q},"interactions":[%s],"metadata":{"pactSpecification":{"version":"4.0"}}}`,
		provider, strings.Join(is, ",")))
}

func mirrorOf(repository, framework, excluded string) string {
	s := "  mirror:\n    repository: " + repository + "\n    framework: " + framework + "\n"
	if excluded != "" {
		s += "    excluded:\n" + excluded
	}
	return s
}

func contractsOf(t *testing.T, yml []byte) *Contracts {
	t.Helper()
	c, err := ReadContracts(yml)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// side is one consumer: its declaration, and a pact per provider.
func side(t *testing.T, repository, at, mirror string, made map[string][]string) Side {
	t.Helper()
	var providers []string
	for p := range made {
		providers = append(providers, p)
	}
	sort.Strings(providers)
	files := map[string][]byte{}
	for p, ops := range made {
		files[PactPath(repository, p)] = pact(p, ops...)
	}
	return Read(repository, at, contractsOf(t, declaration(mirror, providers...)), files)
}

func landing(t *testing.T, excluded string, made map[string][]string) Side {
	return side(t, landingApp, "the fold eeee", mirrorOf(cliRepo, "pact-js", excluded), made)
}

// cli is the counterpart at its release, offering what it makes there and
// in the given open folds.
// driftHeading starts every drift between the landing app and the CLI.
const driftHeading = "pact parity between qits-landing-app and qits-platform-access-monorepo does not hold (contracts.mirror; reported, not refused):"

func cli(t *testing.T, mirror string, made map[string][]string, folds ...map[string][]string) Side {
	s := side(t, cliRepo, "release 2026.1123.1", mirror, made)
	s.Offered = map[string][]string{}
	for p, ops := range s.Made {
		s.Offered[p] = ops
	}
	for i, f := range folds {
		for p, ops := range f {
			s.Offered[p] = union(s.Offered[p], ops)
		}
		s.Folds = append(s.Folds, fmt.Sprintf("%s-rr-%d", cliRepo, 12+i))
	}
	return s
}

func TestIdenticalOperationsPass(t *testing.T) {
	same := map[string][]string{"qits-ci-service": {"listRuns", "getRun"}}
	v := Check(landing(t, "", same), cli(t, mirrorOf(landingApp, "pact-jvm", ""), same))
	if v != (Verdict{}) {
		t.Fatalf("%+v", v)
	}
}

// Drift is told one line per missing operation, sorted, and never refuses
// (qits-3721).
func TestBothDirectionsDriftOneLinePerMissingOperationSorted(t *testing.T) {
	v := Check(
		landing(t, "", map[string][]string{"qits-ci-service": {"listRuns", "getRun"}, "qits-system-service": {"listTargets"}}),
		cli(t, mirrorOf(landingApp, "pact-jvm", ""), map[string][]string{"qits-ci-service": {"listRuns", "retryRun"}, "qits-idp-service": {"token"}}))
	want := strings.Join([]string{
		driftHeading,
		"qits-ci-service getRun: made by qits-landing-app, not by qits-platform-access-monorepo and not excluded",
		"qits-ci-service retryRun: made by qits-platform-access-monorepo, not by qits-landing-app and not excluded",
		"qits-idp-service token: made by qits-platform-access-monorepo, not by qits-landing-app and not excluded",
		"qits-system-service listTargets: made by qits-landing-app, not by qits-platform-access-monorepo and not excluded",
	}, "\n")
	if v.Refusal != "" || v.Drift != want {
		t.Fatalf("got\n%+v\nwant drift\n%s", v, want)
	}
}

func TestTheGatedSidesOperationsAreNotCheckedWhenTheCounterpartDoesNotDeclareIt(t *testing.T) {
	passing := Check(landing(t, "", map[string][]string{"qits-ci-service": {"listRuns", "getRun"}}),
		cli(t, "", map[string][]string{"qits-ci-service": {"listRuns"}}))
	if passing.Refusal != "" || passing.Drift != "" || passing.Note != "qits-platform-access-monorepo at release 2026.1123.1 declares no contracts.mirror naming "+
		"qits-landing-app, so whether qits-platform-access-monorepo makes qits-landing-app's operations is not checked" {
		t.Fatalf("%+v", passing)
	}
	// A counterpart mirroring somebody else is the same skip.
	drifting := Check(landing(t, "", map[string][]string{"qits-ci-service": {"listRuns"}}),
		cli(t, mirrorOf("qits-other-app", "pact-jvm", ""), map[string][]string{"qits-ci-service": {"listRuns", "retryRun"}}))
	lines := strings.Split(drifting.Drift, "\n")
	if drifting.Refusal != "" || len(lines) != 2 || !strings.HasPrefix(lines[1], "qits-ci-service retryRun: made by "+cliRepo) || drifting.Note == "" {
		t.Fatalf("%+v", drifting)
	}
}

func TestProviderWideAndPerOperationExclusionsPass(t *testing.T) {
	v := Check(
		landing(t, "      qits-idp-service: \"the browser signs in through the edge\"\n      qits-ci-service:\n        retryRun: \"retries are a terminal habit\"\n",
			map[string][]string{"qits-ci-service": {"listRuns"}}),
		cli(t, mirrorOf(landingApp, "pact-jvm", "      qits-system-service:\n        listTargets: \"the CLI shows no targets\"\n"),
			map[string][]string{"qits-ci-service": {"listRuns", "retryRun"}, "qits-idp-service": {"token", "introspect"}}))
	if v != (Verdict{}) {
		t.Fatalf("%+v", v)
	}
}

func TestAnUnknownFrameworkFailsNamingTheSupportedOnes(t *testing.T) {
	v := Check(side(t, landingApp, "the fold eeee", mirrorOf(cliRepo, "pact-python", ""), map[string][]string{"qits-ci-service": {"listRuns"}}),
		cli(t, "", nil))
	if v.Refusal != "pact parity between qits-landing-app and qits-platform-access-monorepo fails (contracts.mirror):\n"+
		"qits-landing-app's contracts.mirror.framework is 'pact-python' — this qits-release reads pact-go, pact-js, pact-jvm" {
		t.Fatal(v.Refusal)
	}
	undeclared := Check(side(t, landingApp, "the fold eeee", "  mirror: { repository: "+cliRepo+" }\n", nil), cli(t, "", nil))
	if !strings.Contains(undeclared.Refusal, "contracts.mirror.framework is missing") {
		t.Fatal(undeclared.Refusal)
	}
}

func TestAnInteractionWithoutAnOperationIdFailsNamingItsDescription(t *testing.T) {
	c := contractsOf(t, declaration(mirrorOf(cliRepo, "pact-js", ""), "qits-ci-service"))
	path := PactPath(landingApp, "qits-ci-service")
	file := `{"provider":{"name":"qits-ci-service"},"interactions":[{"description":"show-active-builds: list","comments":{}}]}`
	v := Check(Read(landingApp, "the fold eeee", c, map[string][]byte{path: []byte(file)}), cli(t, mirrorOf(landingApp, "pact-jvm", ""), nil))
	if v.Refusal != "pact parity between qits-landing-app and qits-platform-access-monorepo fails (contracts.mirror):\n"+
		"qits-landing-app's pacts/qits-landing-app_qits-ci-service.json: interaction 'show-active-builds: list' carries no "+
		"comments.references.qits-call.operationId" {
		t.Fatal(v.Refusal)
	}
}

func TestADeclaredPactTheFoldDoesNotCarryFailsNamingTheFile(t *testing.T) {
	c := contractsOf(t, declaration(mirrorOf(cliRepo, "pact-js", ""), "qits-ci-service"))
	v := Check(Read(landingApp, "the fold eeee", c, map[string][]byte{}), cli(t, mirrorOf(landingApp, "pact-jvm", ""), nil))
	if !strings.Contains(v.Refusal, "qits-landing-app declares pacts/qits-landing-app_qits-ci-service.json "+
		"under contracts.pacts, but the fold eeee carries no such file") {
		t.Fatal(v.Refusal)
	}
}

// The counterpart's files are another repository's: one it cannot read
// whole is drift, not a refusal of this fold (qits-3721).
func TestACounterpartsUnreadablePactDriftsNamingTheFile(t *testing.T) {
	c := contractsOf(t, declaration(mirrorOf(landingApp, "pact-jvm", ""), "qits-ci-service"))
	v := Check(landing(t, "", nil), Read(cliRepo, "release 2026.1123.1", c, map[string][]byte{}))
	if v.Refusal != "" || !strings.Contains(v.Drift, "qits-platform-access-monorepo declares pacts/qits-platform-access-monorepo_qits-ci-service.json "+
		"under contracts.pacts, but release 2026.1123.1 carries no such file") {
		t.Fatalf("%+v", v)
	}
}

func TestACounterpartThatCannotBeComparedDrifts(t *testing.T) {
	v := Check(landing(t, "", map[string][]string{"qits-ci-service": {"listRuns"}}),
		Side{Repository: cliRepo, Unavailable: cliRepo + " has no release, so its pacts cannot be read"})
	if v.Refusal != "" || v.Drift != driftHeading+"\n"+
		"qits-platform-access-monorepo has no release, so its pacts cannot be read" {
		t.Fatalf("%+v", v)
	}
}

func TestWithoutAMirrorNothingIsChecked(t *testing.T) {
	plain := side(t, landingApp, "the fold eeee", "", map[string][]string{"qits-ci-service": {"listRuns"}})
	if v := Check(plain, Side{Repository: cliRepo, Unavailable: "never read"}); v != (Verdict{}) {
		t.Fatalf("%+v", v)
	}
}

// qits-2604: the counterpart offers its open release requests' folds too.

func TestAnOperationAnOpenFoldOfTheCounterpartMakesIsNoDrift(t *testing.T) {
	v := Check(landing(t, "", map[string][]string{"qits-ci-service": {"listRuns", "listArtifactVersions"}}),
		cli(t, mirrorOf(landingApp, "pact-jvm", ""), map[string][]string{"qits-ci-service": {"listRuns"}},
			map[string][]string{"qits-ci-service": {"listRuns", "listArtifactVersions"}}))
	if v != (Verdict{}) {
		t.Fatalf("%+v", v)
	}
}

func TestAnOpenFoldsOwnNewOperationIsNotDemandedOfTheGatedSide(t *testing.T) {
	v := Check(landing(t, "", map[string][]string{"qits-ci-service": {"listRuns"}}),
		cli(t, mirrorOf(landingApp, "pact-jvm", ""), map[string][]string{"qits-ci-service": {"listRuns"}},
			map[string][]string{"qits-ci-service": {"listRuns", "retryRun"}, "qits-idp-service": {"token"}}))
	if v != (Verdict{}) {
		t.Fatalf("%+v", v)
	}
}

func TestAnOperationNeitherMakesDriftsAndIsNotRefused(t *testing.T) {
	v := Check(landing(t, "", map[string][]string{"qits-ci-service": {"listRuns", "getRun"}}),
		cli(t, mirrorOf(landingApp, "pact-jvm", ""), map[string][]string{"qits-ci-service": {"listRuns"}},
			map[string][]string{"qits-ci-service": {"listRuns"}}, map[string][]string{}))
	want := strings.Join([]string{
		driftHeading,
		"qits-ci-service getRun: made by qits-landing-app, not by qits-platform-access-monorepo and not excluded",
	}, "\n")
	if v.Refusal != "" || v.Drift != want {
		t.Fatalf("got\n%+v\nwant drift\n%s", v, want)
	}
}

func TestAMissingOperationOfTheGatedSideNamesNoReleaseRequests(t *testing.T) {
	v := Check(landing(t, "", map[string][]string{"qits-ci-service": {"listRuns"}}),
		cli(t, mirrorOf(landingApp, "pact-jvm", ""), map[string][]string{"qits-ci-service": {"listRuns", "retryRun"}}))
	if n := len(strings.Split(v.Drift, "\n")); v.Refusal != "" || n != 2 {
		t.Fatalf("%+v", v)
	}
}

// Every framework reads pact v4 alike; a file that is no pact says why.
func TestReadPact(t *testing.T) {
	f := ReadPact("pacts/qits-x-goservice_qits-ci-service.json", []byte(`{"provider": {"name": "qits-ci-service"},
		"interactions": [{"description": "lists runs", "comments": {"references": {"qits-call": {"operationId": "listRuns"}}}},
		{"description": "lists runs again", "comments": {"references": {"qits-call": {"operationId": "listRuns"}}}}]}`))
	if f.Provider != "qits-ci-service" || strings.Join(f.Operations, ",") != "listRuns" || len(f.Failures) != 0 {
		t.Fatalf("%+v", f)
	}
	for content, want := range map[string]string{
		`{not json`:                                    "p.json is not JSON: ",
		`{"interactions":[]}`:                          "p.json names no provider.name",
		`{"provider":{"name":"x"}}`:                    "p.json has no interactions array",
		`{"provider":{"name":" "},"x":1}`:              "p.json names no provider.name",
		`{"provider":{"name":"x"},"interactions":[1]}`: "p.json: interaction 'null' carries no comments.references.qits-call.operationId",
	} {
		if f := ReadPact("p.json", []byte(content)); len(f.Failures) == 0 || !strings.HasPrefix(f.Failures[0], want) {
			t.Fatalf("%s: %+v", content, f)
		}
	}
}

// The counterpart travels as JSON in the step's environment: within a
// bound, of one shape, naming a repository.
func TestEncodeAndDecode(t *testing.T) {
	s := cli(t, mirrorOf(landingApp, "pact-jvm", "      qits-idp-service: \"no\"\n"), map[string][]string{"qits-ci-service": {"listRuns"}},
		map[string][]string{"qits-ci-service": {"getRun"}})
	raw, err := Encode(s)
	if err != nil {
		t.Fatal(err)
	}
	back, err := Decode(raw)
	if err != nil || back.Repository != cliRepo || back.Mirror.Excluded["qits-idp-service"].Reason != "no" ||
		strings.Join(back.Offered["qits-ci-service"], ",") != "getRun,listRuns" || back.Folds[0] != cliRepo+"-rr-12" {
		t.Fatalf("%+v %v", back, err)
	}
	big := Side{Repository: cliRepo, Made: map[string][]string{"p": {strings.Repeat("x", MaxEncoded)}}}
	if _, err := Encode(big); err == nil || !strings.Contains(err.Error(), "more operations than") {
		t.Fatal(err)
	}
	for raw, want := range map[string]string{
		"":                                "not set",
		strings.Repeat(" ", MaxEncoded+1): "longer than",
		`{"repository":"x","evil":1}`:     "not a counterpart",
		`[]`:                              "not a counterpart",
		`{"repository":"../x"}`:           "names no repository",
	} {
		if _, err := Decode(raw); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%q: %v", raw, err)
		}
	}
}
