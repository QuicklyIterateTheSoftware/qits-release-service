package publish

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestFlattenMavenPom_LocalParent(t *testing.T) {
	parentPom := `<?xml version="1.0" encoding="UTF-8"?>
<project xmlns="http://maven.apache.org/POM/4.0.0">
  <modelVersion>4.0.0</modelVersion>
  <groupId>eu.wohlben.qits</groupId>
  <artifactId>qits-system-runner</artifactId>
  <version>2026.1211.164811</version>
  <packaging>pom</packaging>
  <properties>
    <qits.runner-protocol.version>2026.1211.4840</qits.runner-protocol.version>
  </properties>
  <dependencyManagement>
    <dependencies>
      <dependency>
        <groupId>eu.wohlben.qits</groupId>
        <artifactId>qits-runner-protocol</artifactId>
        <version>${qits.runner-protocol.version}</version>
      </dependency>
    </dependencies>
  </dependencyManagement>
</project>
`
	childPom := `<?xml version="1.0" encoding="UTF-8"?>
<project xmlns="http://maven.apache.org/POM/4.0.0">
  <modelVersion>4.0.0</modelVersion>
  <parent>
    <groupId>eu.wohlben.qits</groupId>
    <artifactId>qits-system-runner</artifactId>
    <version>2026.1211.164811</version>
    <relativePath>../pom.xml</relativePath>
  </parent>
  <groupId>eu.wohlben.qits</groupId>
  <artifactId>qits-system-runner-protocol</artifactId>
  <dependencies>
    <dependency>
      <groupId>eu.wohlben.qits</groupId>
      <artifactId>qits-runner-protocol</artifactId>
    </dependency>
    <dependency>
      <groupId>org.junit.jupiter</groupId>
      <artifactId>junit-jupiter</artifactId>
      <scope>test</scope>
    </dependency>
  </dependencies>
</project>
`
	files := map[string][]byte{
		"pom.xml":                        []byte(parentPom),
		"system-runner-protocol/pom.xml": []byte(childPom),
	}
	read := func(p string) ([]byte, error) {
		return files[p], nil
	}

	flat, err := flattenMavenPom(read, "system-runner-protocol", nil)
	if err != nil {
		t.Fatalf("flattenMavenPom: %v", err)
	}
	got := string(flat)
	if strings.Contains(got, "<parent>") {
		t.Fatalf("flattened POM must not reference unpublished local parent:\n%s", got)
	}
	if strings.Contains(got, "junit-jupiter") {
		t.Fatalf("flattened POM must drop test-scoped dependencies:\n%s", got)
	}
	if !strings.Contains(got, "<version>2026.1211.164811</version>") {
		t.Fatalf("flattened POM missing inherited project version:\n%s", got)
	}
	if !strings.Contains(got, "<version>2026.1211.4840</version>") {
		t.Fatalf("flattened POM missing resolved managed dependency version:\n%s", got)
	}
	g, art, v, err := pomCoordinates(flat)
	if err != nil {
		t.Fatalf("pomCoordinates(flat): %v", err)
	}
	if g != "eu.wohlben.qits" || art != "qits-system-runner-protocol" || v != "2026.1211.164811" {
		t.Fatalf("got coords %s:%s:%s", g, art, v)
	}

	// End-to-end Bind + stage + Check round-trip on disk.
	wt := t.TempDir()
	for rel, data := range files {
		full := filepath.Join(wt, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	jarPath := filepath.Join(wt, "system-runner-protocol/target/qits-system-runner-protocol-2026.1211.164811.jar")
	if err := os.MkdirAll(filepath.Dir(jarPath), 0o755); err != nil {
		t.Fatal(err)
	}
	jarBytes := mavenJar(t, "eu.wohlben.qits", "qits-system-runner-protocol", "2026.1211.164811", map[string]string{"eu/A.class": "v1"})
	if err := os.WriteFile(jarPath, jarBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	yml := `artifacts:
  - { type: maven, name: "eu.wohlben.qits:qits-system-runner-protocol", path: system-runner-protocol, publish: always }
`
	m, blocked, err := Declare([]byte(yml), []string{"pom.xml", "system-runner-protocol/pom.xml"}, "2026.1211.164811", "v0.20261211.164811", "wohlben.eu")
	if err != nil || len(blocked) != 0 {
		t.Fatalf("Declare: blocked=%v err=%v", blocked, err)
	}
	if err := Bind(&m, read, nil); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	root, err := os.OpenRoot(wt)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	staged, err := stage(root, m, nil, time.Now().UTC())
	if err != nil {
		t.Fatalf("stage: %v", err)
	}
	relDir := t.TempDir()
	for name, b := range staged {
		if err := os.WriteFile(filepath.Join(relDir, name), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	relRoot, err := os.OpenRoot(relDir)
	if err != nil {
		t.Fatal(err)
	}
	defer relRoot.Close()
	outDir := t.TempDir()
	if _, err := Check(relRoot, m, nil, outDir); err != nil {
		t.Fatalf("Check failed on flattened POM: %v", err)
	}
}

func TestFlattenMavenPom_StandaloneAndExternalParentUnchanged(t *testing.T) {
	standalone := `<?xml version="1.0" encoding="UTF-8"?><project><groupId>eu.wohlben.qits</groupId><artifactId>solo</artifactId><version>1.0.0</version></project>`
	external := `<?xml version="1.0" encoding="UTF-8"?><project><parent><groupId>org.example</groupId><artifactId>ext</artifactId><version>1.0</version><relativePath/></parent><artifactId>child</artifactId></project>`
	for name, raw := range map[string]string{"standalone": standalone, "external": external} {
		got, err := flattenMavenPom(func(p string) ([]byte, error) {
			if p == "pom.xml" {
				return []byte(raw), nil
			}
			return nil, nil
		}, ".", nil)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if string(got) != raw {
			t.Fatalf("%s changed raw POM:\ngot:  %s\nwant: %s", name, got, raw)
		}
	}
}

// The reactor of qits-integrations-quarkus-javalib as it stood at
// 2026.1213.225125 (qits-3888): the parent imports quarkus-bom, the module
// names its dependencies without versions.
const bomParentPom = `<?xml version="1.0" encoding="UTF-8"?>
<project xmlns="http://maven.apache.org/POM/4.0.0">
  <modelVersion>4.0.0</modelVersion>
  <groupId>eu.wohlben.qits</groupId>
  <artifactId>qits-integrations-quarkus</artifactId>
  <version>2026.1213.225125</version>
  <packaging>pom</packaging>
  <properties>
    <quarkus.platform.artifact-id>quarkus-bom</quarkus.platform.artifact-id>
    <quarkus.platform.group-id>io.quarkus.platform</quarkus.platform.group-id>
    <quarkus.platform.version>3.40.1</quarkus.platform.version>
  </properties>
  <dependencyManagement>
    <dependencies>
      <dependency>
        <groupId>${quarkus.platform.group-id}</groupId>
        <artifactId>${quarkus.platform.artifact-id}</artifactId>
        <version>${quarkus.platform.version}</version>
        <type>pom</type>
        <scope>import</scope>
      </dependency>
      <dependency>
        <groupId>eu.wohlben.qits</groupId>
        <artifactId>qits-pact-consumer</artifactId>
        <version>${project.version}</version>
      </dependency>
    </dependencies>
  </dependencyManagement>
</project>
`

const bomChildPom = `<?xml version="1.0" encoding="UTF-8"?>
<project xmlns="http://maven.apache.org/POM/4.0.0">
  <modelVersion>4.0.0</modelVersion>
  <parent>
    <groupId>eu.wohlben.qits</groupId>
    <artifactId>qits-integrations-quarkus</artifactId>
    <version>2026.1213.225125</version>
  </parent>
  <artifactId>qits-http-core</artifactId>
  <packaging>jar</packaging>
  <name>qits-http-core</name>
  <dependencies>
    <dependency><groupId>jakarta.ws.rs</groupId><artifactId>jakarta.ws.rs-api</artifactId></dependency>
    <dependency><groupId>org.eclipse.microprofile.config</groupId><artifactId>microprofile-config-api</artifactId></dependency>
    <dependency><groupId>io.opentelemetry</groupId><artifactId>opentelemetry-api</artifactId></dependency>
    <dependency><groupId>jakarta.enterprise</groupId><artifactId>jakarta.enterprise.cdi-api</artifactId><scope>provided</scope></dependency>
    <dependency><groupId>io.quarkus</groupId><artifactId>quarkus-vertx-http</artifactId></dependency>
    <dependency><groupId>eu.wohlben.qits</groupId><artifactId>qits-pact-consumer</artifactId></dependency>
    <dependency><groupId>io.quarkus</groupId><artifactId>quarkus-junit5-internal</artifactId></dependency>
    <dependency><groupId>org.junit.jupiter</groupId><artifactId>junit-jupiter</artifactId><scope>test</scope></dependency>
  </dependencies>
</project>
`

// quarkus-bom's pom, trimmed: it inherits a parent whose properties name
// the versions, imports a BOM of its own, and manages an exclusion and a
// scope.
var bomRepository = map[string]string{
	"io.quarkus.platform:quarkus-bom:3.40.1": `<project>
  <parent><groupId>io.quarkus.platform</groupId><artifactId>quarkus-bom-parent</artifactId><version>3.40.1</version></parent>
  <artifactId>quarkus-bom</artifactId>
  <packaging>pom</packaging>
  <dependencyManagement><dependencies>
    <dependency><groupId>jakarta.ws.rs</groupId><artifactId>jakarta.ws.rs-api</artifactId><version>${jaxrs.version}</version></dependency>
    <dependency><groupId>org.eclipse.microprofile.config</groupId><artifactId>microprofile-config-api</artifactId><version>3.1.1</version>
      <exclusions><exclusion><groupId>org.osgi</groupId><artifactId>org.osgi.annotation.versioning</artifactId></exclusion></exclusions></dependency>
    <dependency><groupId>jakarta.enterprise</groupId><artifactId>jakarta.enterprise.cdi-api</artifactId><version>4.1.0</version></dependency>
    <dependency><groupId>io.quarkus</groupId><artifactId>quarkus-vertx-http</artifactId><version>${project.version}</version></dependency>
    <dependency><groupId>io.quarkus</groupId><artifactId>quarkus-junit5-internal</artifactId><version>${project.version}</version><scope>test</scope></dependency>
    <dependency><groupId>io.opentelemetry</groupId><artifactId>opentelemetry-bom</artifactId><version>1.62.0</version><type>pom</type><scope>import</scope></dependency>
    <dependency><groupId>eu.wohlben.qits</groupId><artifactId>qits-pact-consumer</artifactId><version>0.0.1</version></dependency>
  </dependencies></dependencyManagement>
</project>`,
	"io.quarkus.platform:quarkus-bom-parent:3.40.1": `<project>
  <groupId>io.quarkus.platform</groupId><artifactId>quarkus-bom-parent</artifactId><version>3.40.1</version><packaging>pom</packaging>
  <properties><jaxrs.version>3.1.0</jaxrs.version></properties>
</project>`,
	"io.opentelemetry:opentelemetry-bom:1.62.0": `<project>
  <groupId>io.opentelemetry</groupId><artifactId>opentelemetry-bom</artifactId><version>1.62.0</version><packaging>pom</packaging>
  <dependencyManagement><dependencies>
    <dependency><groupId>io.opentelemetry</groupId><artifactId>opentelemetry-api</artifactId><version>1.62.0</version></dependency>
    <dependency><groupId>jakarta.ws.rs</groupId><artifactId>jakarta.ws.rs-api</artifactId><version>9.9.9</version></dependency>
  </dependencies></dependencyManagement>
</project>`,
}

func bomSource(t *testing.T, repo map[string]string, reads map[string]int) PomSource {
	return func(g, a, v string) ([]byte, error) {
		reads[g+":"+a+":"+v]++
		if s, ok := repo[g+":"+a+":"+v]; ok {
			return []byte(s), nil
		}
		return nil, nil
	}
}

func bomReactor(child string) func(string) ([]byte, error) {
	files := map[string][]byte{"pom.xml": []byte(bomParentPom), "qits-http-core/pom.xml": []byte(child)}
	return func(p string) ([]byte, error) { return files[p], nil }
}

// TestFlattenMavenPom_ImportedBOM is qits-3888: the versions a module takes
// from a BOM its reactor parent imports are in the published pom, with the
// BOM's exclusions, and every published dependency has a version.
func TestFlattenMavenPom_ImportedBOM(t *testing.T) {
	reads := map[string]int{}
	flat, err := flattenMavenPom(bomReactor(bomChildPom), "qits-http-core", bomSource(t, bomRepository, reads))
	if err != nil {
		t.Fatalf("flattenMavenPom: %v", err)
	}
	p, err := parseRawPom(flat)
	if err != nil {
		t.Fatal(err)
	}
	if p.Parent != nil || p.DepMgmt != nil {
		t.Fatalf("the published pom must stand alone:\n%s", flat)
	}
	want := map[string]string{
		"jakarta.ws.rs:jakarta.ws.rs-api":                         "3.1.0", // the BOM's parent's property, over the nested import's 9.9.9
		"org.eclipse.microprofile.config:microprofile-config-api": "3.1.1",
		"io.opentelemetry:opentelemetry-api":                      "1.62.0", // the BOM's own import
		"jakarta.enterprise:jakarta.enterprise.cdi-api":           "4.1.0",
		"io.quarkus:quarkus-vertx-http":                           "3.40.1",           // ${project.version} is the BOM's
		"eu.wohlben.qits:qits-pact-consumer":                      "2026.1213.225125", // the reactor's own entry wins over the import
	}
	got := map[string]rawPomDependency{}
	for _, d := range p.Dependencies {
		got[d.GroupID+":"+d.ArtifactID] = d
	}
	if len(got) != len(want) {
		t.Fatalf("published dependencies %v, want %v (test scope dropped, the BOM's managed test scope applied):\n%s", got, want, flat)
	}
	for ga, v := range want {
		if got[ga].Version != v {
			t.Errorf("%s: version %q, want %q", ga, got[ga].Version, v)
		}
	}
	if got["jakarta.enterprise:jakarta.enterprise.cdi-api"].Scope != "provided" {
		t.Errorf("the module's own scope is kept")
	}
	ex := got["org.eclipse.microprofile.config:microprofile-config-api"].Exclusions
	if len(ex) != 1 || ex[0].GroupID != "org.osgi" || ex[0].ArtifactID != "org.osgi.annotation.versioning" {
		t.Errorf("the BOM's managed exclusion is lost: %+v", ex)
	}
	if err := consumablePom(flat); err != nil {
		t.Errorf("consumablePom(flattened): %v", err)
	}
	if reads["io.quarkus.platform:quarkus-bom:3.40.1"] != 1 || reads["io.opentelemetry:opentelemetry-bom:1.62.0"] != 1 {
		t.Errorf("each BOM is read once: %v", reads)
	}
}

// TestFlattenMavenPom_RefusesAVersionlessDependency: a pom that would go
// out with a dependency Maven cannot version is refused, naming it — with
// no repository to read the import from, and with a BOM that does not
// manage it.
func TestFlattenMavenPom_RefusesAVersionlessDependency(t *testing.T) {
	if _, err := flattenMavenPom(bomReactor(bomChildPom), "qits-http-core", nil); err == nil ||
		!strings.Contains(err.Error(), "io.quarkus.platform:quarkus-bom:3.40.1") {
		t.Fatalf("no repository: err = %v, want a refusal naming the BOM", err)
	}
	child := strings.Replace(bomChildPom, "<dependencies>",
		"<dependencies><dependency><groupId>org.example</groupId><artifactId>unmanaged</artifactId></dependency>", 1)
	_, err := flattenMavenPom(bomReactor(child), "qits-http-core", bomSource(t, bomRepository, map[string]int{}))
	if err == nil || !strings.Contains(err.Error(), "org.example:unmanaged (no version)") {
		t.Fatalf("unmanaged: err = %v, want a refusal naming org.example:unmanaged", err)
	}
	missing := map[string]string{}
	for k, v := range bomRepository {
		if k != "io.opentelemetry:opentelemetry-bom:1.62.0" {
			missing[k] = v
		}
	}
	if _, err := flattenMavenPom(bomReactor(bomChildPom), "qits-http-core", bomSource(t, missing, map[string]int{})); err == nil ||
		!strings.Contains(err.Error(), "io.opentelemetry:opentelemetry-bom:1.62.0") {
		t.Fatalf("absent BOM: err = %v, want a refusal naming it", err)
	}
	standalone := `<project><groupId>g</groupId><artifactId>solo</artifactId><version>1</version>
  <dependencies><dependency><groupId>org.example</groupId><artifactId>x</artifactId></dependency></dependencies></project>`
	if _, err := flattenMavenPom(func(p string) ([]byte, error) { return []byte(standalone), nil }, ".", nil); err == nil {
		t.Fatalf("a standalone pom with a versionless dependency is refused")
	}
}

// TestBind_CarriesThePublishedPom: Bind records the flattened pom in the
// manifest, stage writes exactly it, and the check takes it.
func TestBind_CarriesThePublishedPom(t *testing.T) {
	yml := `artifacts:
  - { type: maven, name: "eu.wohlben.qits:qits-http-core", path: qits-http-core }
`
	m, _, err := Declare([]byte(yml), []string{"pom.xml", "qits-http-core/pom.xml"}, "2026.1213.225125", "v0.20261213.225125", "wohlben.eu")
	if err != nil {
		t.Fatal(err)
	}
	if err := Bind(&m, bomReactor(bomChildPom), bomSource(t, bomRepository, map[string]int{})); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	if !strings.Contains(string(m.Artifacts[0].Pom), "<version>3.40.1</version>") {
		t.Fatalf("the manifest carries no flattened pom:\n%s", m.Artifacts[0].Pom)
	}
	wt := t.TempDir()
	jar := filepath.Join(wt, "qits-http-core/target/qits-http-core-2026.1213.225125.jar")
	if err := os.MkdirAll(filepath.Dir(jar), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(jar, mavenJar(t, "eu.wohlben.qits", "qits-http-core", "2026.1213.225125", map[string]string{"eu/A.class": "v1"}), 0o644); err != nil {
		t.Fatal(err)
	}
	// The worktree's pom.xml is not read: the stage step has no repository
	// to read the BOM from, and the manifest's pom is the tag's.
	root, err := os.OpenRoot(wt)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	staged, err := stage(root, m, nil, time.Now().UTC())
	if err != nil {
		t.Fatalf("stage: %v", err)
	}
	if string(staged["a1.pom"]) != string(m.Artifacts[0].Pom) {
		t.Fatalf("stage wrote another pom")
	}
	rel := t.TempDir()
	for name, b := range staged {
		if err := os.WriteFile(filepath.Join(rel, name), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	relRoot, err := os.OpenRoot(rel)
	if err != nil {
		t.Fatal(err)
	}
	defer relRoot.Close()
	if _, err := Check(relRoot, m, nil, t.TempDir()); err != nil {
		t.Fatalf("Check: %v", err)
	}
	// A manifest whose pom is not the bound one is no manifest a step takes.
	m.Artifacts[0].Pom = append([]byte(nil), m.Artifacts[0].Pom...)
	m.Artifacts[0].Pom[len(m.Artifacts[0].Pom)-2] = ' '
	raw, _ := json.Marshal(m)
	if _, _, err := ReadManifestEnv(func(k string) string {
		if k == EnvManifest {
			return string(raw)
		}
		return ""
	}); err == nil {
		t.Fatalf("a manifest whose pom does not match its digest is accepted")
	}
}

// TestConsumablePom: a published pom names a version on every dependency,
// or has a parent or dependencyManagement that supplies it. The first is
// qits-http-core 2026.1213.225125's published pom, which broke every
// consumer that bumped to it.
func TestConsumablePom(t *testing.T) {
	broken := `<?xml version="1.0" encoding="UTF-8"?>
<project xmlns="http://maven.apache.org/POM/4.0.0">
  <modelVersion>4.0.0</modelVersion>
  <groupId>eu.wohlben.qits</groupId>
  <artifactId>qits-http-core</artifactId>
  <version>2026.1213.225125</version>
  <dependencies>
    <dependency><groupId>jakarta.ws.rs</groupId><artifactId>jakarta.ws.rs-api</artifactId></dependency>
    <dependency><groupId>io.opentelemetry</groupId><artifactId>opentelemetry-api</artifactId></dependency>
  </dependencies>
</project>`
	err := consumablePom([]byte(broken))
	if err == nil || !strings.Contains(err.Error(), "jakarta.ws.rs:jakarta.ws.rs-api (no version)") || !strings.Contains(err.Error(), "io.opentelemetry:opentelemetry-api") {
		t.Fatalf("the broken pom: err = %v", err)
	}
	for name, pom := range map[string]string{
		"versions": `<project><dependencies><dependency><groupId>a</groupId><artifactId>b</artifactId><version>1</version></dependency></dependencies></project>`,
		"parent":   `<project><parent><groupId>p</groupId><artifactId>q</artifactId><version>1</version></parent><dependencies><dependency><groupId>a</groupId><artifactId>b</artifactId></dependency></dependencies></project>`,
		"managed":  `<project><dependencyManagement><dependencies><dependency><groupId>a</groupId><artifactId>b</artifactId><version>1</version></dependency></dependencies></dependencyManagement><dependencies><dependency><groupId>a</groupId><artifactId>b</artifactId></dependency></dependencies></project>`,
		"import":   `<project><dependencyManagement><dependencies><dependency><groupId>x</groupId><artifactId>bom</artifactId><version>1</version><type>pom</type><scope>import</scope></dependency></dependencies></dependencyManagement><dependencies><dependency><groupId>a</groupId><artifactId>b</artifactId></dependency></dependencies></project>`,
		"property": `<project><properties><b.version>1</b.version></properties><dependencies><dependency><groupId>a</groupId><artifactId>b</artifactId><version>${b.version}</version></dependency></dependencies></project>`,
	} {
		if err := consumablePom([]byte(pom)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := consumablePom([]byte(`<project><dependencies><dependency><groupId>a</groupId><artifactId>b</artifactId><version>${nowhere}</version></dependency></dependencies></project>`)); err == nil {
		t.Errorf("an undefined placeholder is accepted")
	}
}
