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
)

func TestDaemonAndDocsStageCheckPublish(t *testing.T) {
	vol := t.TempDir()
	wt := filepath.Join(vol, "rel", version)
	binBytes := []byte("\x7fELF-fake-daemon-binary-bytes-123456")
	binSum := sha256.Sum256(binBytes)
	binDigest := "sha256:" + hex.EncodeToString(binSum[:])
	openapiBytes := []byte("openapi: 3.1.0\ninfo:\n  title: Test\n  version: 1.0.0\n")
	write(t, filepath.Join(wt, "out/qits-demo-daemon"), string(binBytes))
	write(t, filepath.Join(wt, "out/sbom.json"), sbomDoc)
	write(t, filepath.Join(wt, "docs/openapi.yml"), string(openapiBytes))
	write(t, filepath.Join(wt, ".qits-sourcemaps/app.js.map"), `{"version":3,"sources":[]}`)

	releaseYML := "" +
		"contracts:\n" +
		"  provider: qits-demo-service\n" +
		"artifacts:\n" +
		"  - { type: daemon, name: qits-demo-daemon, sbom: out/sbom.json }\n" +
		"  - { type: docs, name: \"@apidocs/qits-demo\", path: docs/openapi.yml }\n" +
		"  - { type: docs, name: \"@sourcemaps/qits-demo\" }\n"
	tree := []string{"docs/openapi.yml"}
	m, blocked, err := Declare([]byte(releaseYML), tree, version, goVersion, domain)
	if err != nil || len(blocked) != 0 || len(m.Artifacts) != 3 {
		t.Fatalf("Declare failed: m=%+v blocked=%+v err=%v", m, blocked, err)
	}
	if err := Bind(&m, func(p string) ([]byte, error) { return os.ReadFile(filepath.Join(wt, p)) }, nil); err != nil {
		t.Fatal(err)
	}
	m.CommitSha = strings.Repeat("a", 40)
	m.Repository = "qits-demo-repo"
	raw, _ := json.Marshal(m)
	env := map[string]string{
		EnvManifest:     string(raw),
		"QITS_WORKTREE": wt,
		"QITS_DOMAIN":   domain,
		"QITS_TOKEN":    "step-token",
	}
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

	// Fake registry answering 201 for daemon, SBOM, and docs; tracks headers.
	var seen []string
	var docsMeta map[string]string
	var apidocsHash string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Method+" "+r.URL.Path)
		switch {
		case r.Method == http.MethodPut && r.URL.Path == "/artifacts/daemons/qits-demo-daemon/"+version:
			body, _ := io.ReadAll(r.Body)
			if !bytes.Equal(body, binBytes) {
				t.Errorf("daemon bytes mismatch")
			}
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodPut && r.URL.Path == "/artifacts/sboms/daemon/qits-demo-daemon/-/"+version:
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodGet && r.URL.Path == "/artifacts/docs/docs/@apidocs/qits-demo":
			if apidocsHash == "" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"name":"@apidocs/qits-demo","versions":[{"version":"2026.1201.1","metadata":{"content.hash":"` + apidocsHash + `"}}]}`))
		case r.Method == http.MethodPut && r.URL.Path == "/artifacts/docs/docs/@apidocs/qits-demo/-/"+version:
			docsMeta = map[string]string{
				"commit": r.Header.Get("X-Artifacts-Meta-git.commit.hash"),
				"repo":   r.Header.Get("X-Artifacts-Meta-git.repository.name"),
				"hash":   r.Header.Get("X-Artifacts-Meta-content.hash"),
			}
			apidocsHash = docsMeta["hash"]
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodPut && r.URL.Path == "/artifacts/docs/docs/@sourcemaps/qits-demo/-/"+version:
			if r.Header.Get("X-Artifacts-Meta-content.hash") != "" {
				t.Errorf("sourcemaps should not send content.hash when ifChanged=false")
			}
			w.WriteHeader(http.StatusCreated)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	origBase := registryBase
	origCheck := checkRun
	registryBase = func(string) string { return srv.URL }
	checkRun = func(cenv []string, stdout, stderr io.Writer) (int, error) {
		m := map[string]string{}
		for _, kv := range cenv {
			if k, v, ok := strings.Cut(kv, "="); ok {
				m[k] = v
			}
		}
		return CheckMain(func(k string) string { return m[k] }, stdout, stderr), nil
	}
	defer func() {
		registryBase = origBase
		checkRun = origCheck
	}()

	var pubOut, pubErr bytes.Buffer
	if code := PublishMain(getenv, &pubOut, &pubErr); code != 0 {
		t.Fatalf("PublishMain exit %d: %s\n%s", code, pubOut.String(), pubErr.String())
	}
	sum, ok := ParseSummary(pubOut.String())
	if !ok || len(sum.Artifacts) != 3 {
		t.Fatalf("unexpected summary: %+v (%s)", sum, pubOut.String())
	}
	for _, a := range sum.Artifacts {
		if a.Outcome != OutcomePublished {
			t.Fatalf("want published, got %+v", a)
		}
	}
	if docsMeta["commit"] != m.CommitSha || docsMeta["repo"] != m.Repository || !strings.HasPrefix(docsMeta["hash"], "sha256:") {
		t.Fatalf("unexpected docs metadata headers: %+v", docsMeta)
	}

	// Second run: daemon returns 409 + HEAD with matching Docker-Content-Digest -> present;
	// apidocs returns unchanged since 2026.1201.1; sourcemaps returns 409 -> present.
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPut && r.URL.Path == "/artifacts/daemons/qits-demo-daemon/"+version:
			w.WriteHeader(http.StatusConflict)
		case r.Method == http.MethodHead && r.URL.Path == "/artifacts/daemons/qits-demo-daemon/"+version:
			w.Header().Set("Docker-Content-Digest", binDigest)
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPut && r.URL.Path == "/artifacts/sboms/daemon/qits-demo-daemon/-/"+version:
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodGet && r.URL.Path == "/artifacts/docs/docs/@apidocs/qits-demo":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"name":"@apidocs/qits-demo","versions":[{"version":"2026.1201.1","metadata":{"content.hash":"` + apidocsHash + `"}}]}`))
		case r.Method == http.MethodPut && r.URL.Path == "/artifacts/docs/docs/@sourcemaps/qits-demo/-/"+version:
			w.WriteHeader(http.StatusConflict)
		case r.Method == http.MethodGet && r.URL.Path == "/artifacts/docs/docs/@sourcemaps/qits-demo/-/"+version:
			w.WriteHeader(http.StatusOK)
		default:
			t.Errorf("unexpected request on replay: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv2.Close()
	registryBase = func(string) string { return srv2.URL }
	pubOut.Reset()
	pubErr.Reset()
	if code := PublishMain(getenv, &pubOut, &pubErr); code != 0 {
		t.Fatalf("replay PublishMain exit %d: %s\n%s", code, pubOut.String(), pubErr.String())
	}
	sum2, ok := ParseSummary(pubOut.String())
	if !ok || len(sum2.Artifacts) != 3 {
		t.Fatalf("unexpected replay summary: %+v", sum2)
	}
	if sum2.Artifacts[0].Outcome != OutcomePresent || sum2.Artifacts[1].Outcome != OutcomeUnchanged || sum2.Artifacts[1].Since != "2026.1201.1" || sum2.Artifacts[2].Outcome != OutcomePresent {
		t.Fatalf("unexpected replay outcomes: %+v", sum2.Artifacts)
	}

	// Third run: daemon 409 + HEAD 200 with a different digest (non-reproducible
	// native rebuild on publish retry) logs a warning and adopts as present.
	srv3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPut && r.URL.Path == "/artifacts/daemons/qits-demo-daemon/"+version:
			w.WriteHeader(http.StatusConflict)
		case r.Method == http.MethodHead && r.URL.Path == "/artifacts/daemons/qits-demo-daemon/"+version:
			w.Header().Set("Docker-Content-Digest", "sha256:"+strings.Repeat("0", 64))
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPut && r.URL.Path == "/artifacts/sboms/daemon/qits-demo-daemon/-/"+version:
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodGet && r.URL.Path == "/artifacts/docs/docs/@apidocs/qits-demo":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"name":"@apidocs/qits-demo","versions":[{"version":"2026.1201.1","metadata":{"content.hash":"` + apidocsHash + `"}}]}`))
		case r.Method == http.MethodPut && r.URL.Path == "/artifacts/docs/docs/@sourcemaps/qits-demo/-/"+version:
			w.WriteHeader(http.StatusConflict)
		case r.Method == http.MethodGet && r.URL.Path == "/artifacts/docs/docs/@sourcemaps/qits-demo/-/"+version:
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv3.Close()
	registryBase = func(string) string { return srv3.URL }
	pubOut.Reset()
	pubErr.Reset()
	if code := PublishMain(getenv, &pubOut, &pubErr); code != 0 || !strings.Contains(pubErr.String(), "adopting stored binary") {
		t.Fatalf("expected daemon 409 adoption with warning, got exit %d: %s\n%s", code, pubOut.String(), pubErr.String())
	}
	if sum3, ok := ParseSummary(pubOut.String()); !ok || len(sum3.Artifacts) != 3 || sum3.Artifacts[0].Outcome != OutcomePresent {
		t.Fatalf("unexpected 409 adoption summary: %+v", sum3)
	}
}

func TestSameSbomIgnoringReleaseHashes(t *testing.T) {
	base := `{"bomFormat":"CycloneDX","specVersion":"1.6","serialNumber":"urn:1","metadata":{"timestamp":"t1","component":{"bom-ref":"root","version":"` + version + `"}},"components":[{"bom-ref":"sib","name":"proto","version":"` + version + `","hashes":[{"alg":"SHA-256","content":"aaaa"}]},{"bom-ref":"ext","name":"ext","version":"1.0.0","hashes":[{"alg":"SHA-256","content":"bbbb"}]}],"dependencies":[{"ref":"root","dependsOn":["sib","ext"]}]}`
	rebuiltSib := strings.Replace(base, `"aaaa"`, `"cccc"`, 1)
	if !sameSbomIgnoringReleaseHashes([]byte(base), []byte(rebuiltSib), version) {
		t.Fatal("expected reactor-sibling hash difference at release version to be adopted")
	}
	changedExt := strings.Replace(base, `"bbbb"`, `"dddd"`, 1)
	if sameSbomIgnoringReleaseHashes([]byte(base), []byte(changedExt), version) {
		t.Fatal("expected external dependency hash difference to be refused")
	}
}

func TestDeclareDocsVariants(t *testing.T) {
	cases := []struct {
		name     string
		yml      string
		tree     []string
		wantKind string
		wantPath string
	}{
		{
			name:     "guides dir",
			yml:      "archetype: java-service\nartifacts:\n  - { type: docs, name: \"@guides/qits-platform\" }\n",
			tree:     []string{"docs/guides/intro.md"},
			wantKind: DocsKindDir,
			wantPath: "docs/guides",
		},
		{
			name:     "apidocs default openapi.yml",
			yml:      "archetype: java-service\nartifacts:\n  - { type: docs, name: \"@apidocs/qits-ci\" }\n",
			tree:     []string{"docs/openapi.yml"},
			wantKind: DocsKindOpenAPI,
			wantPath: "docs/openapi.yml",
		},
		{
			name:     "npm-library storybook",
			yml:      "archetype: npm-library\nartifacts:\n  - { type: docs, name: \"@qits/ui-components\" }\n",
			tree:     []string{"package.json"},
			wantKind: DocsKindDir,
			wantPath: "storybook-static",
		},
		{
			name:     "explicit directory path",
			yml:      "archetype: java-service\nartifacts:\n  - { type: docs, name: \"@guides/custom\", path: site/out }\n",
			tree:     []string{"site/out/index.html"},
			wantKind: DocsKindDir,
			wantPath: "site/out",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m, blocked, err := Declare([]byte(tc.yml), tc.tree, version, goVersion, "example.test")
			if err != nil || len(blocked) != 0 || len(m.Artifacts) != 1 {
				t.Fatalf("Declare: artifacts=%+v blocked=%+v err=%v", m.Artifacts, blocked, err)
			}
			a := m.Artifacts[0]
			if a.Type != TypeDocs || a.DocsKind != tc.wantKind || a.Path != tc.wantPath {
				t.Fatalf("got %+v, want kind=%s path=%s", a, tc.wantKind, tc.wantPath)
			}
		})
	}
}
