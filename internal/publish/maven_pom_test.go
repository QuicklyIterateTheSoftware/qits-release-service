package publish

import (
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

	flat, err := flattenMavenPom(read, "system-runner-protocol")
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
	if err := Bind(&m, read); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	root, err := os.OpenRoot(wt)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	staged, err := stage(root, m, time.Now().UTC())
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
	if _, err := Check(relRoot, m, outDir); err != nil {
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
		}, ".")
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if string(got) != raw {
			t.Fatalf("%s changed raw POM:\ngot:  %s\nwant: %s", name, got, raw)
		}
	}
}
