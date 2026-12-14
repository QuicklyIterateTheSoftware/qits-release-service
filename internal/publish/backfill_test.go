package publish

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

// isVersionListing says whether path is one of the backfill's version
// listings: maven-metadata.xml, an npm packument, a Go module's @v/list.
func isVersionListing(path string) bool {
	return strings.HasSuffix(path, "/maven-metadata.xml") || strings.HasSuffix(path, "/@v/list") ||
		(strings.HasPrefix(path, "/artifacts/npm/npm/") && !strings.Contains(strings.TrimPrefix(path, "/artifacts/npm/npm/"), "/"))
}

// A release heals the SBOMs its contract packages' earlier versions lack
// (qits-3927): only a 404 is filled, for the newest backfillNewest
// versions, an unchanged package included, a non-contract package never,
// and an error other than 404 is logged and left without failing.
func TestSbomBackfillHealsContractPackages(t *testing.T) {
	vol := t.TempDir()
	wt := filepath.Join(vol, "rel", version)
	write(t, filepath.Join(wt, "pacts/qits-demo-service_qits-idp-service.json"), `{"consumer":"qits-demo-service"}`)
	write(t, filepath.Join(wt, "routes/index.json"), `{"routes":["/"]}`)
	releaseYML := "" +
		"contracts:\n" +
		"  application: qits-demo\n" +
		"  routes:\n" +
		"    from: routes/\n" +
		"  pacts:\n" +
		"    qits-idp-service:\n" +
		"      packages: [maven, npm, go]\n"
	tree := []string{"pacts/qits-demo-service_qits-idp-service.json", "routes/index.json"}
	m, blocked, err := DeclareWithRepo([]byte(releaseYML), tree, "qits-demo-service", version, goVersion, domain)
	if err != nil || len(blocked) != 0 {
		t.Fatalf("DeclareWithRepo: blocked=%+v err=%v", blocked, err)
	}
	if err := Bind(&m, func(p string) ([]byte, error) { return os.ReadFile(filepath.Join(wt, p)) }, nil); err != nil {
		t.Fatal(err)
	}
	m.CommitSha = strings.Repeat("b", 40)
	raw, _ := json.Marshal(m)
	env := map[string]string{EnvManifest: string(raw), "QITS_WORKTREE": wt, "QITS_DOMAIN": domain, "QITS_TOKEN": "step-token"}
	getenv := func(k string) string { return env[k] }
	var stageOut, stageErr bytes.Buffer
	if code := StageMain(getenv, &stageOut, &stageErr); code != 0 {
		t.Fatalf("StageMain exit %d: %s", code, stageErr.String())
	}
	staged, ok := ParseStaged(stageOut.String())
	if !ok {
		t.Fatalf("no staged summary: %s", stageOut.String())
	}
	stagedRaw, _ := json.Marshal(staged)
	env[EnvStaged] = string(stagedRaw)

	// The npm pact's content is the newest version's: unchanged, not
	// published, and still healed.
	root, err := os.OpenRoot(filepath.Join(vol, "state", "release", version))
	if err != nil {
		t.Fatal(err)
	}
	checked, err := Check(root, m, t.TempDir())
	root.Close()
	if err != nil {
		t.Fatal(err)
	}
	const npmName = "@qits/demo-service-pacts-qits-idp-service"
	const mavenName = "eu.wohlben.qits:qits-demo-service-pacts-qits-idp-service"
	const goName = "qits-demo-service-pacts-qits-idp-service"
	var npmHash string
	for i, a := range m.Artifacts {
		if a.Type == TypeNpm && a.Name == npmName {
			npmHash = checked[i].ContentHash
		}
	}
	if npmHash == "" {
		t.Fatalf("no npm pact in %+v", m.Artifacts)
	}

	// The store: npm holds 2026.1101.1 without an SBOM and 2026.1102.1 with
	// one; maven holds seven versions without and this release's; the go
	// module's one earlier version answers the SBOM read with a 500.
	mavenVersions := []string{"2026.1101.1", "2026.1102.1", "2026.1103.1", "2026.1104.1", "2026.1105.1", "2026.1106.1", "2026.1107.1"}
	held := map[string]bool{"/artifacts/sboms/npm/" + npmName + "/-/2026.1102.1": true}
	var mu sync.Mutex
	var listings []string
	sbomPuts := map[string][]byte{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		p := r.URL.EscapedPath()
		switch {
		case r.Method == http.MethodGet && p == "/artifacts/content-hashes/npm/"+npmName+"/-/newest":
			_ = json.NewEncoder(w).Encode(map[string]any{"version": "2026.1102.1", "contentHash": npmHash})
		case r.Method == http.MethodGet && strings.HasPrefix(p, "/artifacts/content-hashes/"):
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodGet && p == "/artifacts/api/release-origins":
			_ = json.NewEncoder(w).Encode(map[string]any{"origins": []map[string]any{{"version": "2026.1102.1", "repositoryName": "qits-demo-service"}}})
		case r.Method == http.MethodGet && strings.HasPrefix(p, "/artifacts/docs/docs/"):
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodGet && p == "/artifacts/npm/npm/@qits%2fdemo-service-pacts-qits-idp-service":
			listings = append(listings, p)
			_, _ = io.WriteString(w, `{"name":"`+npmName+`","versions":{"2026.1101.1":{},"2026.1102.1":{}}}`)
		case r.Method == http.MethodGet && p == "/artifacts/maven/maven/eu/wohlben/qits/qits-demo-service-pacts-qits-idp-service/maven-metadata.xml":
			listings = append(listings, p)
			var b strings.Builder
			b.WriteString("<metadata><versioning><versions>")
			for _, v := range append(slices.Clone(mavenVersions), version) {
				b.WriteString("<version>" + v + "</version>")
			}
			b.WriteString("</versions></versioning></metadata>")
			_, _ = io.WriteString(w, b.String())
		case r.Method == http.MethodGet && p == "/artifacts/go/go/qits."+domain+"/"+goName+"/@v/list":
			listings = append(listings, p)
			_, _ = io.WriteString(w, "v0.20261101.1\n")
		case r.Method == http.MethodGet && isVersionListing(p):
			listings = append(listings, p)
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodGet && p == "/artifacts/sboms/go/"+goName+"/-/2026.1101.1":
			w.WriteHeader(http.StatusInternalServerError)
		case r.Method == http.MethodGet && strings.HasPrefix(p, "/artifacts/sboms/"):
			if held[p] || sbomPuts[p] != nil {
				_, _ = io.WriteString(w, `{"bomFormat":"CycloneDX"}`)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodPut && strings.HasPrefix(p, "/artifacts/sboms/"):
			if held[p] {
				t.Errorf("a held SBOM was overwritten: %s", p)
			}
			sbomPuts[p], _ = io.ReadAll(r.Body)
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodPut:
			if strings.HasPrefix(p, "/artifacts/npm/npm/") {
				t.Errorf("the unchanged npm pact was published: %s", p)
			}
			w.WriteHeader(http.StatusCreated)
		default:
			t.Errorf("unexpected %s %s", r.Method, p)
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
	for _, p := range sum.Artifacts {
		if p.Name == npmName && p.Outcome != OutcomeUnchanged {
			t.Fatalf("the npm pact is %s, want unchanged", p.Outcome)
		}
	}

	backfilled := map[string][]byte{}
	for p, b := range sbomPuts {
		if !strings.HasSuffix(p, "/-/"+version) {
			backfilled[p] = b
		}
	}
	want := map[string]string{
		"/artifacts/sboms/npm/" + npmName + "/-/2026.1101.1": "pkg:npm/%40qits/demo-service-pacts-qits-idp-service@2026.1101.1",
	}
	for _, v := range mavenVersions[2:] { // the newest five
		want["/artifacts/sboms/maven/"+mavenName+"/-/"+v] = "pkg:maven/eu.wohlben.qits/qits-demo-service-pacts-qits-idp-service@" + v
	}
	if len(backfilled) != len(want) {
		t.Fatalf("backfilled %v, want %v\n%s", keysOf(backfilled), want, pubErr.String())
	}
	for p, purl := range want {
		var doc struct {
			Metadata struct {
				Component struct {
					Purl    string `json:"purl"`
					Version string `json:"version"`
				} `json:"component"`
			} `json:"metadata"`
		}
		if err := json.Unmarshal(backfilled[p], &doc); err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		if doc.Metadata.Component.Purl != purl || !strings.HasSuffix(p, "/-/"+doc.Metadata.Component.Version) {
			t.Errorf("%s component = %+v, want %s", p, doc.Metadata.Component, purl)
		}
	}
	for _, l := range listings {
		if strings.Contains(l, "routes") {
			t.Errorf("a non-contract package was listed: %s", l)
		}
	}
	if len(listings) != 3 {
		t.Errorf("want the three contract listings, got %v", listings)
	}
	errs := pubErr.String()
	if !strings.Contains(errs, "sbom backfill: go "+goName+" 2026.1101.1:") || !strings.Contains(errs, "; left") {
		t.Errorf("the 500 is not in the step output:\n%s", errs)
	}
	if !strings.Contains(errs, "sbom backfill: npm "+npmName+" 2026.1101.1 had no SBOM; submitted") {
		t.Errorf("the healing is not in the step output:\n%s", errs)
	}
}

// A Go module version backfilled carries the module version in its purl
// and is keyed by the release version.
func TestSbomBackfillGoVersion(t *testing.T) {
	var puts []string
	var purl string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/@v/list"):
			_, _ = io.WriteString(w, "v0.20261101.1\nv0.20261208.150000\nnot-a-release\n")
		case r.Method == http.MethodGet:
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodPut:
			puts = append(puts, r.URL.Path)
			var doc struct {
				Metadata struct {
					Component struct {
						Purl string `json:"purl"`
					} `json:"component"`
				} `json:"metadata"`
			}
			b, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(b, &doc)
			purl = doc.Metadata.Component.Purl
			w.WriteHeader(http.StatusCreated)
		}
	}))
	defer srv.Close()
	r := registry{base: srv.URL, token: "t"}
	a := Artifact{ID: "a1", Type: TypeGo, Name: "x-pacts", Module: "qits." + domain + "/x-pacts", ContractKind: ContractKindPacts}
	var log bytes.Buffer
	r.backfillSbom(a, version, &log)
	if len(puts) != 1 || puts[0] != "/artifacts/sboms/go/x-pacts/-/2026.1101.1" || purl != "pkg:golang/qits."+domain+"/x-pacts@v0.20261101.1?type=module" {
		t.Fatalf("%v %s\n%s", puts, purl, log.String())
	}
	// A failing listing is logged and left.
	r.base = "http://127.0.0.1:1"
	log.Reset()
	r.backfillSbom(a, version, &log)
	if !strings.Contains(log.String(), "the versions cannot be listed") {
		t.Fatal(log.String())
	}
}
