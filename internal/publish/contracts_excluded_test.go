package publish

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/parity"
)

const excludedCallsJSON = `{"formatVersion":1,"repository":"qits-demo-app","guard":"go","excluded":[` +
	`{"kind":"operation","name":"listThings","reason":"no page yet","where":["src/a.ts"],"count":1,"stale":false},` +
	`{"kind":"url","name":"/api/raw","reason":"bytes","where":["src/b.ts","src/c.ts"],"count":2,"stale":true}]}`

// releaseContractDocs declares, binds, stages, checks and publishes a
// release, answering the published entries and the @contracts/<app> bundle's
// files by name.
func releaseContractDocs(t *testing.T, releaseYML string, files map[string]string, repo, app string) ([]Published, map[string][]byte) {
	t.Helper()
	wt := filepath.Join(t.TempDir(), "rel", version)
	var tree []string
	for p, c := range files {
		write(t, filepath.Join(wt, p), c)
		tree = append(tree, p)
	}
	m, blocked, err := DeclareWithRepo([]byte(releaseYML), tree, repo, version, goVersion, modulePrefix)
	if err != nil || len(blocked) != 0 {
		t.Fatalf("DeclareWithRepo: blocked=%+v err=%v", blocked, err)
	}
	if m.ContractDocs == nil {
		t.Fatal("no contract docs declared")
	}
	if err := Bind(&m, func(p string) ([]byte, error) { return os.ReadFile(filepath.Join(wt, p)) }, nil); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(m)
	env := map[string]string{EnvManifest: string(raw), "QITS_WORKTREE": wt, "QITS_DOMAIN": domain, "QITS_TOKEN": "step-token"}
	getenv := func(k string) string { return env[k] }
	var stageOut, stageErr bytes.Buffer
	if code := StageMain(getenv, &stageOut, &stageErr); code != 0 {
		t.Fatalf("StageMain exit %d: %s\n%s", code, stageOut.String(), stageErr.String())
	}
	staged, ok := ParseStaged(stageOut.String())
	if !ok {
		t.Fatalf("no staged summary: %s", stageOut.String())
	}
	stagedRaw, _ := json.Marshal(staged)
	env[EnvStaged] = string(stagedRaw)

	var cdocsTgz []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPut:
			body, _ := io.ReadAll(r.Body)
			if r.URL.Path == "/artifacts/docs/docs/@contracts/"+app+"/-/"+version {
				cdocsTgz = body
			}
			w.WriteHeader(http.StatusCreated)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	origBase, origCheck := registryBase, checkRun
	registryBase = func(string) string { return srv.URL }
	checkRun = func(cenv []string, stdout, stderr io.Writer) (int, error) {
		cm := map[string]string{}
		for _, kv := range cenv {
			if k, v, ok := strings.Cut(kv, "="); ok {
				cm[k] = v
			}
		}
		return CheckMain(func(k string) string { return cm[k] }, stdout, stderr), nil
	}
	defer func() { registryBase, checkRun = origBase, origCheck }()

	var pubOut, pubErr bytes.Buffer
	if code := PublishMain(getenv, &pubOut, &pubErr); code != 0 {
		t.Fatalf("PublishMain exit %d: %s\n%s", code, pubOut.String(), pubErr.String())
	}
	sum, ok := ParseSummary(pubOut.String())
	if !ok {
		t.Fatalf("no summary: %s", pubOut.String())
	}
	if cdocsTgz == nil {
		t.Fatalf("@contracts/%s was not published: %s", app, pubErr.String())
	}
	entries, err := readTarGz(cdocsTgz)
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string][]byte{}
	for _, e := range entries {
		byName[e.name] = e.data
	}
	return sum.Artifacts, byName
}

type contractsDoc struct {
	Application string `json:"application"`
	Packages    []any  `json:"packages"`
	Excluded    *struct {
		CallSites int                   `json:"callSites"`
		Mirror    []parity.ExclusionRow `json:"mirror"`
	} `json:"excluded"`
}

func readContractsDoc(t *testing.T, b []byte) contractsDoc {
	t.Helper()
	var doc contractsDoc
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatalf("contracts.json: %v\n%s", err, b)
	}
	return doc
}

// A consumer-only repository (qits-3877): no golden masters, but its
// excluded calls and its mirror's exclusions are published in a bundle.
func TestContractDocsConsumerOnlyExcludedAndMirror(t *testing.T) {
	releaseYML := "" +
		"contracts:\n" +
		"  application: qits-demo\n" +
		"  excluded: docs/excluded-calls.json\n" +
		"  pacts:\n" +
		"    qits-idp-service: { packages: [maven] }\n" +
		"  mirror:\n" +
		"    repository: qits-demo-cli\n" +
		"    excluded:\n" +
		"      qits-zeta-service: \"no door of it\"\n" +
		"      qits-idp-service:\n" +
		"        register: \"the idp's own page\"\n" +
		"        deleteUser: \"the idp's users page\"\n"
	published, files := releaseContractDocs(t, releaseYML, map[string]string{
		"docs/excluded-calls.json":                  excludedCallsJSON,
		"pacts/qits-demo-app_qits-idp-service.json": `{"consumer":"qits-demo-app"}`,
	}, "qits-demo-app", "qits-demo")
	if got := string(files[ExcludedCallsFile]); got != excludedCallsJSON {
		t.Errorf("%s = %q", ExcludedCallsFile, got)
	}
	for name := range files {
		if strings.HasPrefix(name, "golden-masters/") {
			t.Errorf("a consumer-only bundle holds %s", name)
		}
	}
	doc := readContractsDoc(t, files["contracts.json"])
	if doc.Application != "qits-demo" || doc.Packages == nil || len(doc.Packages) != 0 {
		t.Errorf("contracts.json = %+v, want application qits-demo and no packages", doc)
	}
	if doc.Excluded == nil || doc.Excluded.CallSites != 2 {
		t.Fatalf("contracts.json excluded = %+v, want 2 call sites", doc.Excluded)
	}
	want := []parity.ExclusionRow{
		{Provider: "qits-idp-service", Operation: "deleteUser", Reason: "the idp's users page"},
		{Provider: "qits-idp-service", Operation: "register", Reason: "the idp's own page"},
		{Provider: "qits-zeta-service", Operation: "*", Reason: "no door of it"},
	}
	if got, _ := json.Marshal(doc.Excluded.Mirror); string(got) != mustJSON(want) {
		t.Errorf("mirror = %s, want %s", got, mustJSON(want))
	}
	var cdocs *Published
	for i := range published {
		if published[i].ID == "cdocs" {
			cdocs = &published[i]
		}
	}
	if cdocs == nil || cdocs.Outcome != OutcomePublished {
		t.Errorf("cdocs = %+v, want published", cdocs)
	}
}

// Beside golden masters, the excluded calls file is staged and counted, and
// the mirror block is empty.
func TestContractDocsGoldenMastersWithExcluded(t *testing.T) {
	releaseYML := "" +
		"contracts:\n" +
		"  application: qits-demo\n" +
		"  golden-masters: { from: golden-masters, packages: [maven] }\n" +
		"  excluded: docs/excluded-calls.json\n"
	_, files := releaseContractDocs(t, releaseYML, map[string]string{
		"golden-masters/index.json": `{}`,
		"docs/excluded-calls.json":  excludedCallsJSON,
	}, "qits-demo-service", "qits-demo")
	if len(files["golden-masters/index.json"]) == 0 || len(files[ExcludedCallsFile]) == 0 {
		t.Errorf("bundle files = %v", keysOfBytes(files))
	}
	doc := readContractsDoc(t, files["contracts.json"])
	if doc.Excluded == nil || doc.Excluded.CallSites != 2 || doc.Excluded.Mirror == nil || len(doc.Excluded.Mirror) != 0 {
		t.Errorf("excluded = %+v, want 2 call sites and an empty mirror", doc.Excluded)
	}
	if len(doc.Packages) != 1 {
		t.Errorf("packages = %v", doc.Packages)
	}
}

// Without excluded or mirror, contracts.json says nothing of exclusions.
func TestContractDocsWithoutExclusionsOmitsBlock(t *testing.T) {
	releaseYML := "" +
		"contracts:\n" +
		"  application: qits-demo\n" +
		"  golden-masters: { from: golden-masters, packages: [maven] }\n"
	_, files := releaseContractDocs(t, releaseYML, map[string]string{"golden-masters/index.json": `{}`}, "qits-demo-service", "qits-demo")
	if strings.Contains(string(files["contracts.json"]), `"excluded"`) {
		t.Errorf("contracts.json = %s, want no excluded block", files["contracts.json"])
	}
}

func TestContractDocsExcludedDeclaration(t *testing.T) {
	tree := []string{"docs/excluded-calls.json", "pacts/qits-demo-app_qits-idp-service.json"}
	for _, tc := range []struct {
		name, yml, wantErr string
	}{
		{"not a string", "contracts:\n  application: qits-demo\n  excluded: { from: docs }\n", "must be the repository-relative path"},
		{"outside the tree", "contracts:\n  application: qits-demo\n  excluded: ../excluded-calls.json\n", "outside its tree"},
		{"not at the tag", "contracts:\n  application: qits-demo\n  excluded: docs/missing.json\n", "no file at the tag"},
		{"no application", "contracts:\n  excluded: docs/excluded-calls.json\n", "needs contracts.application"},
		{"bad mirror", "contracts:\n  application: qits-demo\n  mirror: { repository: qits-x, colour: red }\n", "unknown key 'colour'"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := DeclareWithRepo([]byte(tc.yml), tree, "qits-demo-app", version, goVersion, modulePrefix)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("err = %v, want %q", err, tc.wantErr)
			}
		})
	}
	// Neither excluded nor mirror exclusions: no bundle, as before.
	m, _, err := DeclareWithRepo([]byte("contracts:\n  application: qits-demo\n  pacts:\n    qits-idp-service: { packages: [maven] }\n  mirror: { repository: qits-x }\n"), tree, "qits-demo-app", version, goVersion, modulePrefix)
	if err != nil || m.ContractDocs != nil {
		t.Errorf("ContractDocs = %+v, err = %v, want none", m.ContractDocs, err)
	}
	// Mirror exclusions alone give no bundle either: a consumer-only
	// repository such as qits-landing-app publishes none until it declares
	// contracts.excluded.
	m, _, err = DeclareWithRepo([]byte("contracts:\n  application: qits-demo\n  pacts:\n    qits-idp-service: { packages: [maven] }\n  mirror: { repository: qits-x, excluded: { qits-zeta-service: why } }\n"), tree, "qits-demo-app", version, goVersion, modulePrefix)
	if err != nil || m.ContractDocs != nil {
		t.Errorf("mirror-only ContractDocs = %+v, err = %v, want none", m.ContractDocs, err)
	}
	// Beside golden masters, the mirror's rows ride along in the bundle.
	gmTree := append([]string{"golden-masters/index.json"}, tree...)
	m, _, err = DeclareWithRepo([]byte("contracts:\n  application: qits-demo\n  golden-masters: { from: golden-masters, packages: [maven] }\n  mirror: { repository: qits-x, excluded: { qits-zeta-service: why } }\n"), gmTree, "qits-demo-app", version, goVersion, modulePrefix)
	if err != nil || m.ContractDocs == nil || len(m.ContractDocs.Mirror) != 1 {
		t.Errorf("golden masters + mirror ContractDocs = %+v, err = %v, want one mirror row", m.ContractDocs, err)
	}
	// A mirror without an application gives no bundle, and refuses nothing.
	m, _, err = DeclareWithRepo([]byte("contracts:\n  mirror: { repository: qits-x, excluded: { qits-zeta-service: why } }\n"), tree, "qits-demo-app", version, goVersion, modulePrefix)
	if err != nil || m.ContractDocs != nil {
		t.Errorf("ContractDocs = %+v, err = %v, want none", m.ContractDocs, err)
	}
}

// The staged excluded-calls.json is held to the tag's digest, and a file
// that is not an excluded calls file is refused at staging.
func TestContractDocsExcludedDigestAndFormat(t *testing.T) {
	sum := sha256.Sum256([]byte(excludedCallsJSON))
	spec := &ContractDocsSpec{Application: "qits-demo", Excluded: "docs/excluded-calls.json",
		Tag: map[string]string{ExcludedCallsFile: hex.EncodeToString(sum[:])}}
	good, _ := writeDeterministicTarGz([]entry{{name: ExcludedCallsFile, data: []byte(excludedCallsJSON)}})
	if err := checkContractDocs(spec, good); err != nil {
		t.Errorf("checkContractDocs(good) = %v", err)
	}
	tampered, _ := writeDeterministicTarGz([]entry{{name: ExcludedCallsFile, data: []byte(`{"formatVersion":1,"excluded":[]}`)}})
	if err := checkContractDocs(spec, tampered); err == nil || !strings.Contains(err.Error(), "does not match the tag") {
		t.Errorf("checkContractDocs(tampered) = %v", err)
	}
	missing, _ := writeDeterministicTarGz([]entry{{name: "database/index.json", data: []byte(`{}`)}})
	if err := checkContractDocs(spec, missing); err == nil || !strings.Contains(err.Error(), "missing "+ExcludedCallsFile) {
		t.Errorf("checkContractDocs(missing) = %v", err)
	}

	for _, bad := range []string{`not json`, `{"formatVersion":2,"excluded":[]}`, `{"formatVersion":1,"excluded":{}}`} {
		dir := t.TempDir()
		write(t, filepath.Join(dir, "docs/excluded-calls.json"), bad)
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := stageContractDocs(root, spec); err == nil {
			t.Errorf("stageContractDocs(%q) staged it", bad)
		}
		root.Close()
	}
}

func mustJSON(v any) string { b, _ := json.Marshal(v); return string(b) }

func keysOfBytes(m map[string][]byte) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

// qits-5285: an attempt stored the golden masters and ended before their
// contract docs. The next one finds the golden masters present and still
// publishes the docs, which name this release's version of them; golden
// masters unchanged since an earlier release bring none.
func TestContractDocsFollowGoldenMastersOfAnEarlierAttempt(t *testing.T) {
	bundle, err := writeDeterministicTarGz([]entry{{name: "golden-masters/a.json", data: []byte("{}")}})
	if err != nil {
		t.Fatal(err)
	}
	spec := &ContractDocsSpec{Application: "qits-demo", Packages: []ContractDocsPackage{{ArtifactID: "a1", Ecosystem: TypeGo, Coordinate: "x"}}}
	for outcome, want := range map[string]string{OutcomePresent: OutcomePublished, OutcomePublished: OutcomePublished, OutcomeUnchanged: OutcomeUnchanged} {
		puts := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			puts++
			w.WriteHeader(http.StatusCreated)
		}))
		p, err := registry{base: srv.URL}.publishContractDocs(spec, Manifest{Version: version}, bundle, []Published{{ID: "a1", Outcome: outcome, Version: version}}, io.Discard)
		srv.Close()
		if err != nil || p.Outcome != want || (puts == 1) != (want == OutcomePublished) {
			t.Errorf("golden masters %s: %+v %v, %d uploads, want %s", outcome, p, err, puts, want)
		}
	}
}
