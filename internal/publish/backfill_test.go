package publish

import (
	"bytes"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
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
	rel := publishContractRelease(t, nil)
	if rel.code != 0 {
		t.Fatalf("PublishMain exit %d: %s\n%s", rel.code, rel.out, rel.errs)
	}
	sum, ok := ParseSummary(rel.out)
	if !ok {
		t.Fatalf("no summary: %s", rel.out)
	}
	for _, p := range sum.Artifacts {
		if p.Name == contractNpmName && p.Outcome != OutcomeUnchanged {
			t.Fatalf("the npm pact is %s, want unchanged", p.Outcome)
		}
	}

	backfilled := map[string][]byte{}
	for p, b := range rel.sbomPuts {
		if !strings.HasSuffix(p, "/-/"+version) {
			backfilled[p] = b
		}
	}
	want := map[string]string{
		"/artifacts/sboms/npm/" + contractNpmName + "/-/2026.1101.1": "pkg:npm/%40qits/demo-service-pacts-qits-idp-service@2026.1101.1",
	}
	for _, v := range contractMavenVersions[2:] { // the newest five
		want["/artifacts/sboms/maven/"+contractMavenName+"/-/"+v] = "pkg:maven/eu.wohlben.qits/qits-demo-service-pacts-qits-idp-service@" + v
	}
	if len(backfilled) != len(want) {
		t.Fatalf("backfilled %v, want %v\n%s", keysOf(backfilled), want, rel.errs)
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
	for _, l := range rel.listings {
		if strings.Contains(l, "routes") {
			t.Errorf("a non-contract package was listed: %s", l)
		}
	}
	if len(rel.listings) != 3 {
		t.Errorf("want the three contract listings, got %v", rel.listings)
	}
	errs := rel.errs
	if !strings.Contains(errs, "sbom backfill: go "+contractGoName+" 2026.1101.1:") || !strings.Contains(errs, "; left") {
		t.Errorf("the 500 is not in the step output:\n%s", errs)
	}
	if !strings.Contains(errs, "sbom backfill: npm "+contractNpmName+" 2026.1101.1 had no SBOM; submitted") {
		t.Errorf("the healing is not in the step output:\n%s", errs)
	}
	if strings.Contains(errs, "the rest is left") {
		t.Errorf("a 500 stopped the backfill:\n%s", errs)
	}
}

// A store that hangs on the SBOM read stops the backfill at the first
// request it does not answer, well inside its own short timeout, with one
// line that the rest is left, and the publish step still succeeds.
func TestSbomBackfillStopsOnAHangingStore(t *testing.T) {
	origReq, origBudget := backfillRequestTimeout, backfillBudget
	backfillRequestTimeout, backfillBudget = 50*time.Millisecond, 5*time.Second
	defer func() { backfillRequestTimeout, backfillBudget = origReq, origBudget }()
	var hung []string
	var mu sync.Mutex
	start := time.Now()
	rel := publishContractRelease(t, func(w http.ResponseWriter, r *http.Request) bool {
		p := r.URL.EscapedPath()
		if r.Method != http.MethodGet || !strings.HasPrefix(p, "/artifacts/sboms/") || strings.HasSuffix(p, "/-/"+version) {
			return false
		}
		mu.Lock()
		hung = append(hung, p)
		mu.Unlock()
		<-r.Context().Done()
		return true
	})
	took := time.Since(start)
	if rel.code != 0 {
		t.Fatalf("PublishMain exit %d: %s\n%s", rel.code, rel.out, rel.errs)
	}
	if took > 3*time.Second {
		t.Errorf("the publish step took %s against a hanging store", took)
	}
	if len(hung) != 1 {
		t.Errorf("want the backfill to stop after the first hung read, got %v", hung)
	}
	if len(rel.listings) != 1 {
		t.Errorf("want no listing after the stop, got %v", rel.listings)
	}
	if n := strings.Count(rel.errs, "the rest is left for the next release"); n != 1 {
		t.Errorf("want one line that the rest is left, got %d:\n%s", n, rel.errs)
	}
	for p := range rel.sbomPuts {
		if !strings.HasSuffix(p, "/-/"+version) {
			t.Errorf("a backfill PUT after the stop: %s", p)
		}
	}
}

// A spent budget stops the backfill before its first request, once.
func TestSbomBackfillOutOfTime(t *testing.T) {
	origBudget := backfillBudget
	backfillBudget = 0
	defer func() { backfillBudget = origBudget }()
	var requests []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	a := Artifact{ID: "a1", Type: TypeGo, Name: "x-pacts", Module: "qits." + domain + "/x-pacts", ContractKind: ContractKindPacts}
	m := Manifest{Version: version, Artifacts: []Artifact{a, a}}
	var log bytes.Buffer
	registry{base: srv.URL, token: "t"}.backfillSboms(m, &log)
	if len(requests) != 0 {
		t.Errorf("requests after the budget ran out: %v", requests)
	}
	if log.String() != "qits-release: sbom backfill: out of time; the rest is left for the next release\n" {
		t.Errorf("log = %q", log.String())
	}
}

const (
	contractNpmName   = "@qits/demo-service-pacts-qits-idp-service"
	contractMavenName = "eu.wohlben.qits:qits-demo-service-pacts-qits-idp-service"
	contractGoName    = "qits-demo-service-pacts-qits-idp-service"
)

// contractMavenVersions are the maven pact's versions in the store.
var contractMavenVersions = []string{"2026.1101.1", "2026.1102.1", "2026.1103.1", "2026.1104.1", "2026.1105.1", "2026.1106.1", "2026.1107.1"}

// contractRelease is what publishContractRelease saw.
type contractRelease struct {
	code      int
	out, errs string
	listings  []string
	sbomPuts  map[string][]byte
}

// publishContractRelease stages and publishes a release with a pact in
// maven, npm and go against a fake store, and answers what it saw. hook,
// when set, sees every request first and answers it when it returns true.
func publishContractRelease(t *testing.T, hook func(http.ResponseWriter, *http.Request) bool) contractRelease {
	t.Helper()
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
	m, blocked, err := DeclareWithRepo([]byte(releaseYML), tree, "qits-demo-service", version, goVersion, modulePrefix)
	if err != nil || len(blocked) != 0 {
		t.Fatalf("DeclareWithRepo: blocked=%+v err=%v", blocked, err)
	}
	if err := Bind(&m, func(p string) ([]byte, error) { return os.ReadFile(filepath.Join(wt, p)) }, nil); err != nil {
		t.Fatal(err)
	}
	m.CommitSha = commitAll(t, vol, map[string]string{"routes/index.json": "{}"})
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
	checked, err := Check(root, m, nil, t.TempDir())
	root.Close()
	if err != nil {
		t.Fatal(err)
	}
	const npmName, goName = contractNpmName, contractGoName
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
	mavenVersions := contractMavenVersions
	held := map[string]bool{"/artifacts/sboms/npm/" + npmName + "/-/2026.1102.1": true}
	var mu sync.Mutex
	var listings []string
	sbomPuts := map[string][]byte{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hook != nil && hook(w, r) {
			return
		}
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
	code := PublishMain(getenv, &pubOut, &pubErr)
	mu.Lock()
	defer mu.Unlock()
	return contractRelease{code: code, out: pubOut.String(), errs: pubErr.String(), listings: slices.Clone(listings), sbomPuts: maps.Clone(sbomPuts)}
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
	m := Manifest{Version: version, Artifacts: []Artifact{a}}
	var log bytes.Buffer
	r.backfillSboms(m, &log)
	if len(puts) != 1 || puts[0] != "/artifacts/sboms/go/x-pacts/-/2026.1101.1" || purl != "pkg:golang/qits."+domain+"/x-pacts@v0.20261101.1?type=module" {
		t.Fatalf("%v %s\n%s", puts, purl, log.String())
	}
	// A store that does not answer the listing stops the backfill.
	r.base = "http://127.0.0.1:1"
	log.Reset()
	r.backfillSboms(m, &log)
	if !strings.Contains(log.String(), "did not answer") || !strings.Contains(log.String(), "the rest is left for the next release") {
		t.Fatal(log.String())
	}
}
