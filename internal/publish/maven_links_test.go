package publish

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func mavenJar(t *testing.T, group, art, ver string, extra map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create("META-INF/maven/" + group + "/" + art + "/pom.properties")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.Write([]byte("groupId=" + group + "\nartifactId=" + art + "\nversion=" + ver + "\n"))
	for k, v := range extra {
		w, err := zw.Create(k)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte(v))
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestMavenLinkGroupAllOrNothingAndInclude(t *testing.T) {
	vol := t.TempDir()
	wt := filepath.Join(vol, "rel", version)
	pomProto := `<project><groupId>eu.wohlben.qits</groupId><artifactId>proto</artifactId><version>` + version + `</version></project>`
	pomTool := `<project><groupId>eu.wohlben.qits</groupId><artifactId>tool</artifactId><version>` + version + `</version></project>`
	sbomTool := `{"bomFormat":"CycloneDX","metadata":{"component":{"bom-ref":"root","name":"tool"}},"components":[{"bom-ref":"p","group":"eu.wohlben.qits","name":"proto","version":"` + version + `","purl":"pkg:maven/eu.wohlben.qits/proto@` + version + `","hashes":[{"alg":"SHA-256","content":"aaaa"}]}],"dependencies":[{"ref":"root","dependsOn":["p"]}]}`

	write(t, filepath.Join(wt, "proto/pom.xml"), pomProto)
	write(t, filepath.Join(wt, "proto/target/proto-"+version+".jar"), string(mavenJar(t, "eu.wohlben.qits", "proto", version, map[string]string{"eu/A.class": "v1", "ignored/X.txt": "x"})))
	write(t, filepath.Join(wt, "tool/pom.xml"), pomTool)
	toolJarBytes := mavenJar(t, "eu.wohlben.qits", "tool", version, map[string]string{"eu/B.class": "v1"})
	write(t, filepath.Join(wt, "tool/target/tool-"+version+".jar"), string(toolJarBytes))
	write(t, filepath.Join(wt, "tool/target/sbom.json"), sbomTool)

	// Declare dependent BEFORE dependency to verify topological sorting!
	releaseYML := "" +
		"artifacts:\n" +
		"  - { type: maven, name: \"eu.wohlben.qits:tool\", path: tool, sbom: tool/target/sbom.json, link: [proto], publish: if-changed }\n" +
		"  - { type: maven, name: \"eu.wohlben.qits:proto\", path: proto, include: [\"eu/**\"], publish: if-changed }\n"
	m, blocked, err := Declare([]byte(releaseYML), []string{"proto/pom.xml", "tool/pom.xml"}, version, goVersion, modulePrefix)
	if err != nil || len(blocked) != 0 || len(m.Artifacts) != 2 {
		t.Fatalf("Declare: m=%+v blocked=%+v err=%v", m, blocked, err)
	}
	if m.Artifacts[0].Name != "eu.wohlben.qits:proto" || m.Artifacts[1].Name != "eu.wohlben.qits:tool" {
		t.Fatalf("expected topological order [proto, tool], got [%s, %s]", m.Artifacts[0].Name, m.Artifacts[1].Name)
	}
	if m.Artifacts[0].LinkGroup == "" || m.Artifacts[0].LinkGroup != m.Artifacts[1].LinkGroup {
		t.Fatalf("expected shared LinkGroup, got %+v", m.Artifacts)
	}
	if err := Bind(&m, func(p string) ([]byte, error) { return os.ReadFile(filepath.Join(wt, p)) }, nil); err != nil {
		t.Fatal(err)
	}
	m.Repository = "qits-x-service"
	raw, _ := json.Marshal(m)
	env := map[string]string{EnvManifest: string(raw), "QITS_WORKTREE": wt, "QITS_DOMAIN": domain, "QITS_TOKEN": "tok"}
	getenv := func(k string) string { return env[k] }

	var stageOut, stageErr bytes.Buffer
	if code := StageMain(getenv, &stageOut, &stageErr); code != 0 {
		t.Fatalf("StageMain exit %d: %s\n%s", code, stageOut.String(), stageErr.String())
	}
	staged, ok := ParseStaged(stageOut.String())
	if !ok {
		t.Fatalf("no staged summary")
	}
	stagedRaw, _ := json.Marshal(staged)
	env[EnvStaged] = string(stagedRaw)

	// Run 1: store empty -> both proto and tool published in topological order.
	storedHashes := map[string]string{}
	var puts []string
	// The repository the release origins record for 2026.1201.1 (qits-3746).
	originRepo := "qits-x-service"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/artifacts/api/release-origins":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"origins":[{"version":"2026.1201.1","repositoryName":"` + originRepo + `"}]}`))
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/artifacts/content-hashes/maven/"):
			rest := strings.TrimPrefix(r.URL.Path, "/artifacts/content-hashes/maven/")
			coord, which, _ := strings.Cut(rest, "/-/")
			if which == "newest" && storedHashes[coord] != "" {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"version":"2026.1201.1","contentHash":"` + storedHashes[coord] + `"}`))
				return
			}
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodPut:
			puts = append(puts, r.URL.Path)
			if h := r.Header.Get("X-Artifacts-Content-Hash"); h != "" {
				if strings.Contains(r.URL.Path, "/proto/") {
					storedHashes["eu.wohlben.qits:proto"] = h
				} else if strings.Contains(r.URL.Path, "/tool/") {
					storedHashes["eu.wohlben.qits:tool"] = h
				}
			}
			w.WriteHeader(http.StatusCreated)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	origBase := registryBase
	origCheck := checkRun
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
	defer func() {
		registryBase = origBase
		checkRun = origCheck
	}()

	var pubOut, pubErr bytes.Buffer
	if code := PublishMain(getenv, &pubOut, &pubErr); code != 0 {
		t.Fatalf("PublishMain run 1 exit %d: %s\n%s", code, pubOut.String(), pubErr.String())
	}
	sum1, ok := ParseSummary(pubOut.String())
	if !ok || len(sum1.Artifacts) != 2 || sum1.Artifacts[0].Outcome != OutcomePublished || sum1.Artifacts[1].Outcome != OutcomePublished {
		t.Fatalf("unexpected run 1 summary: %+v", sum1)
	}
	// Verify proto was uploaded before tool.
	if !strings.Contains(puts[0], "/proto/") {
		t.Fatalf("expected proto uploaded first, got %v", puts)
	}

	// Run 2: store has newest hashes for both (note: tool's stored hash used
	// proto@version in run 1, while in run 2 dry-run proto is unchanged since
	// 2026.1201.1; set tool's stored newest hash to match proto@2026.1201.1).
	toolEntries, _ := readZip(toolJarBytes)
	toolHashAtPrev, err := MavenHashWithOptions(toolEntries, []byte(sbomTool), nil, map[string]string{"eu.wohlben.qits:proto": "2026.1201.1"})
	if err != nil {
		t.Fatal(err)
	}
	storedHashes["eu.wohlben.qits:tool"] = toolHashAtPrev
	puts = nil
	pubOut.Reset()
	pubErr.Reset()
	if code := PublishMain(getenv, &pubOut, &pubErr); code != 0 {
		t.Fatalf("PublishMain run 2 exit %d: %s\n%s", code, pubOut.String(), pubErr.String())
	}
	sum2, ok := ParseSummary(pubOut.String())
	if !ok || len(sum2.Artifacts) != 2 || sum2.Artifacts[0].Outcome != OutcomeUnchanged || sum2.Artifacts[1].Outcome != OutcomeUnchanged {
		t.Fatalf("expected both unchanged, got %+v", sum2)
	}
	if len(puts) != 0 {
		t.Fatalf("unchanged link group must not upload anything, got %v", puts)
	}

	// Run 2b: the same content, but another repository released
	// 2026.1201.1 (qits-3746): the group publishes, every member.
	originRepo = "qits-x-goservice"
	pubOut.Reset()
	pubErr.Reset()
	if code := PublishMain(getenv, &pubOut, &pubErr); code != 0 {
		t.Fatalf("PublishMain run 2b exit %d: %s\n%s", code, pubOut.String(), pubErr.String())
	}
	sum2b, ok := ParseSummary(pubOut.String())
	if !ok || len(sum2b.Artifacts) != 2 || sum2b.Artifacts[0].Outcome == OutcomeUnchanged || sum2b.Artifacts[1].Outcome == OutcomeUnchanged ||
		!strings.Contains(pubErr.String(), "qits-x-goservice released it, not qits-x-service") {
		t.Fatalf("expected the group published, got %+v\n%s", sum2b, pubErr.String())
	}
	originRepo = "qits-x-service"
	storedHashes["eu.wohlben.qits:tool"] = toolHashAtPrev

	// Run 2c: the same content, this repository's own: unchanged while the
	// tag of 2026.1201.1 stands; every member published once it is gone
	// (qits-4831).
	for _, c := range []struct {
		tags []string
		want string
	}{{[]string{"2026.1201.1", version}, OutcomeUnchanged}, {[]string{version}, OutcomePublished}} {
		m.Tags = c.tags
		raw, _ := json.Marshal(m)
		env[EnvManifest] = string(raw)
		pubOut.Reset()
		pubErr.Reset()
		if code := PublishMain(getenv, &pubOut, &pubErr); code != 0 {
			t.Fatalf("PublishMain run 2c exit %d: %s\n%s", code, pubOut.String(), pubErr.String())
		}
		sum, ok := ParseSummary(pubOut.String())
		if !ok || len(sum.Artifacts) != 2 || sum.Artifacts[0].Outcome != c.want || sum.Artifacts[1].Outcome != c.want {
			t.Fatalf("tags %v: want both %s, got %+v\n%s", c.tags, c.want, sum, pubErr.String())
		}
	}

	// Run 3: only tool changed -> BOTH proto and tool must be uploaded!
	storedHashes["eu.wohlben.qits:tool"] = HashPrefix + strings.Repeat("f", 64)
	puts = nil
	pubOut.Reset()
	pubErr.Reset()
	if code := PublishMain(getenv, &pubOut, &pubErr); code != 0 {
		t.Fatalf("PublishMain run 3 exit %d: %s\n%s", code, pubOut.String(), pubErr.String())
	}
	sum3, ok := ParseSummary(pubOut.String())
	if !ok || len(sum3.Artifacts) != 2 || sum3.Artifacts[0].Outcome != OutcomePublished || sum3.Artifacts[1].Outcome != OutcomePublished {
		t.Fatalf("expected both published when one member changes, got %+v", sum3)
	}

	// Cycle detection refuses cyclic link: graphs.
	cyclicYML := "artifacts:\n" +
		"  - { type: maven, name: \"eu.wohlben.qits:a\", path: a, link: [b] }\n" +
		"  - { type: maven, name: \"eu.wohlben.qits:b\", path: b, link: [a] }\n"
	if _, _, err := Declare([]byte(cyclicYML), nil, version, goVersion, modulePrefix); err == nil || !strings.Contains(err.Error(), "cycle") {
		t.Fatalf("expected cycle error, got %v", err)
	}
}
