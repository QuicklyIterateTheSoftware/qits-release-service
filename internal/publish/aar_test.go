package publish

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func aarOf(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	for k, v := range files {
		w, _ := z.Create(k)
		_, _ = w.Write([]byte(v))
	}
	_ = z.Close()
	return b.Bytes()
}

// newAarFixture is a release worktree of an android-library (qits-4185):
// the bound .aar under target/, no pom.xml at the tag.
func newAarFixture(t *testing.T, aar []byte, release string) *fixture {
	t.Helper()
	vol := t.TempDir()
	wt := filepath.Join(vol, "rel", version)
	write(t, filepath.Join(wt, "go.mod"), "module qits.example.test/qits-x-tunnel-golib\n\ngo 1.27\n")
	write(t, filepath.Join(wt, "target/qits-x-tunnel-"+version+".aar"), string(aar))
	write(t, filepath.Join(wt, "target/sbom.json"), sbomDoc)
	m, _, err := Declare([]byte(release), []string{"go.mod", "tunnel/t.go"}, version, goVersion, modulePrefix)
	if err != nil {
		t.Fatal(err)
	}
	if err := Bind(&m, func(p string) ([]byte, error) {
		t.Fatalf("an .aar's pom is the platform's, and Bind read %s", p)
		return nil, nil
	}, nil); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(m)
	if _, err := ParseManifest(string(raw)); err != nil {
		t.Fatalf("the manifest is refused: %v", err)
	}
	return &fixture{vol: vol, wt: wt, m: m, env: map[string]string{EnvManifest: string(raw), "QITS_WORKTREE": wt,
		"QITS_DOMAIN": domain, "QITS_TOKEN": "step-token"}}
}

const aarRelease = "archetype: android-library\n" +
	"android-library: { package: ./tunnel, javapkg: eu.wohlben.qits.tunnel, androidapi: 29 }\n" +
	"artifacts:\n  - { type: maven, name: \"eu.wohlben.qits:qits-x-tunnel\", sbom: target/sbom.json }\n"

func TestAnAndroidLibraryPublishesItsAarWithAGeneratedPom(t *testing.T) {
	s, _ := newStore(t)
	f := newAarFixture(t, aarOf(t, map[string]string{"AndroidManifest.xml": "<manifest/>", "classes.jar": "jar", "jni/arm64-v8a/libgojni.so": "so"}), aarRelease)
	a := f.m.Artifacts[0]
	if a.Packaging != PackagingAar || !strings.Contains(string(a.Pom), "<packaging>aar</packaging>") ||
		!strings.Contains(string(a.Pom), "<version>"+version+"</version>") || strings.Join(FilesOf(a), ",") != "a1.aar,a1.pom,a1.sbom.json" {
		t.Fatalf("%+v\n%s", a, a.Pom)
	}
	f.stage(t)
	if code, why := f.check(t); code != 0 {
		t.Fatal(why)
	}
	code, out, errs := f.publishNow(t)
	if code != 0 {
		t.Fatalf("%s %s", out, errs)
	}
	dir := "/artifacts/maven/maven/eu/wohlben/qits/qits-x-tunnel/" + version + "/qits-x-tunnel-" + version
	if _, ok := s.puts[dir+".aar"]; !ok {
		t.Fatalf("no PUT of the .aar in %v", keys(s.puts))
	}
	if string(s.puts[dir+".pom"]) != string(a.Pom) {
		t.Fatalf("the pom PUT is %q", s.puts[dir+".pom"])
	}
	if _, ok := s.puts[dir+".jar"]; ok {
		t.Fatal("an .aar release PUT a jar")
	}
}

func TestTheCheckRefusesAnAarThatIsNoAndroidLibrary(t *testing.T) {
	f := newAarFixture(t, aarOf(t, map[string]string{"classes.jar": "jar"}), aarRelease)
	f.stage(t)
	if code, why := f.check(t); code == 0 || !strings.Contains(why, "AndroidManifest.xml") {
		t.Fatalf("%d %s", code, why)
	}
	// A pom planted beside it is not the platform's.
	f = newAarFixture(t, aarOf(t, map[string]string{"AndroidManifest.xml": "<manifest/>", "classes.jar": "jar"}), aarRelease)
	f.stage(t)
	if err := os.WriteFile(filepath.Join(f.dir(), "a1.pom"), []byte(strings.Replace(string(f.m.Artifacts[0].Pom), "aar", "jar", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, why := f.check(t); code == 0 || !strings.Contains(why, "pom") {
		t.Fatalf("%d %s", code, why)
	}
}

func TestAnAarCannotLinkOrInclude(t *testing.T) {
	for _, extra := range []string{", link: [x]", ", include: [\"eu/**\"]"} {
		release := "archetype: android-library\nartifacts:\n  - { type: maven, name: \"eu.wohlben.qits:qits-x-tunnel\"" + extra + " }\n"
		if _, _, err := Declare([]byte(release), nil, version, goVersion, modulePrefix); err == nil || !strings.Contains(err.Error(), "android-library .aar") {
			t.Errorf("%q: %v", extra, err)
		}
		kRelease := "archetype: kotlin-android-library\nartifacts:\n  - { type: maven, name: \"eu.wohlben.qits:qits-x-android\"" + extra + " }\n"
		if _, _, err := Declare([]byte(kRelease), nil, version, goVersion, modulePrefix); err == nil || !strings.Contains(err.Error(), "kotlin-android-library .aar") {
			t.Errorf("kotlin-android-library %q: %v", extra, err)
		}
	}
}

const kotlinAarRelease = "archetype: kotlin-android-library\n" +
	"artifacts:\n  - { type: maven, name: \"eu.wohlben.qits:qits-x-android\", path: ., sbom: .sbom/sbom.json }\n"

func gradleAarPom(group, artifact, ver, packaging, deps string) string {
	return `<?xml version="1.0" encoding="UTF-8"?>
<project xmlns="http://maven.apache.org/POM/4.0.0">
  <modelVersion>4.0.0</modelVersion>
  <groupId>` + group + `</groupId>
  <artifactId>` + artifact + `</artifactId>
  <version>` + ver + `</version>
  <packaging>` + packaging + `</packaging>
` + deps + `</project>
`
}

func newKotlinAarFixture(t *testing.T, aar []byte, pom string, includePom bool) *fixture {
	t.Helper()
	vol := t.TempDir()
	wt := filepath.Join(vol, "rel", version)
	write(t, filepath.Join(wt, "settings.gradle.kts"), "rootProject.name = \"qits-x-android\"\n")
	write(t, filepath.Join(wt, "target/qits-x-android-"+version+".aar"), string(aar))
	if includePom {
		write(t, filepath.Join(wt, "target/qits-x-android-"+version+".pom"), pom)
	}
	write(t, filepath.Join(wt, ".sbom/sbom.json"), sbomDoc)
	m, _, err := Declare([]byte(kotlinAarRelease), []string{"settings.gradle.kts"}, version, goVersion, modulePrefix)
	if err != nil {
		t.Fatal(err)
	}
	if err := Bind(&m, func(p string) ([]byte, error) {
		t.Fatalf("a kotlin-android-library's pom is generated by Gradle, and Bind read %s", p)
		return nil, nil
	}, nil); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(m)
	if _, err := ParseManifest(string(raw)); err != nil {
		t.Fatalf("the manifest is refused: %v", err)
	}
	return &fixture{vol: vol, wt: wt, m: m, env: map[string]string{EnvManifest: string(raw), "QITS_WORKTREE": wt,
		"QITS_DOMAIN": domain, "QITS_TOKEN": "step-token"}}
}

// qits-6157: kotlin-android-library publishes its Gradle-built .aar,
// Gradle-generated .pom, and CycloneDX SBOM without a tag pom.xml.
func TestAKotlinAndroidLibraryPublishesItsAarAndGradlePom(t *testing.T) {
	s, _ := newStore(t)
	pom := gradleAarPom("eu.wohlben.qits", "qits-x-android", version, "aar",
		"  <dependencies><dependency><groupId>com.squareup.okhttp3</groupId><artifactId>okhttp</artifactId><version>5.0.0</version></dependency></dependencies>\n")
	f := newKotlinAarFixture(t, aarOf(t, map[string]string{"AndroidManifest.xml": "<manifest/>", "classes.jar": "jar"}), pom, true)
	a := f.m.Artifacts[0]
	if a.Packaging != PackagingAar || !a.GradlePom || len(a.Pom) != 0 || len(a.Tag) != 0 ||
		strings.Join(FilesOf(a), ",") != "a1.aar,a1.pom,a1.sbom.json" {
		t.Fatalf("%+v", a)
	}
	needs := Needs(a, version)
	var needPaths []string
	for _, n := range needs {
		needPaths = append(needPaths, n.Path)
	}
	if got := strings.Join(needPaths, ","); got != "target/qits-x-android-"+version+".aar,target/qits-x-android-"+version+".pom,.sbom/sbom.json" {
		t.Fatalf("Needs = %s", got)
	}
	f.stage(t)
	if code, why := f.check(t); code != 0 {
		t.Fatal(why)
	}
	code, out, errs := f.publishNow(t)
	if code != 0 {
		t.Fatalf("%s %s", out, errs)
	}
	dir := "/artifacts/maven/maven/eu/wohlben/qits/qits-x-android/" + version + "/qits-x-android-" + version
	if _, ok := s.puts[dir+".aar"]; !ok {
		t.Fatalf("no PUT of the .aar in %v", keys(s.puts))
	}
	if string(s.puts[dir+".pom"]) != pom {
		t.Fatalf("the pom PUT is %q", s.puts[dir+".pom"])
	}
	if _, ok := s.puts[dir+".jar"]; ok {
		t.Fatal("a kotlin-android-library release PUT a jar")
	}
}

func TestTheCheckRefusesBadKotlinAndroidLibraryArtifacts(t *testing.T) {
	validAar := aarOf(t, map[string]string{"AndroidManifest.xml": "<manifest/>", "classes.jar": "jar"})
	validPom := gradleAarPom("eu.wohlben.qits", "qits-x-android", version, "aar", "")

	// Missing .pom fails at staging.
	missingPom := newKotlinAarFixture(t, validAar, "", false)
	var stageOut, stageErr bytes.Buffer
	if code := StageMain(missingPom.getenv, &stageOut, &stageErr); code == 0 || !strings.Contains(stageErr.String(), ".pom") {
		t.Fatalf("staging without .pom: %d %s", code, stageErr.String())
	}

	for name, c := range map[string]struct {
		aar  []byte
		pom  string
		want string
	}{
		"missing AndroidManifest.xml": {
			aar:  aarOf(t, map[string]string{"classes.jar": "jar"}),
			pom:  validPom,
			want: "AndroidManifest.xml",
		},
		"missing classes.jar": {
			aar:  aarOf(t, map[string]string{"AndroidManifest.xml": "<manifest/>"}),
			pom:  validPom,
			want: "classes.jar",
		},
		"wrong packaging": {
			aar:  validAar,
			pom:  gradleAarPom("eu.wohlben.qits", "qits-x-android", version, "jar", ""),
			want: `declares packaging "jar", want "aar"`,
		},
		"empty packaging": {
			aar:  validAar,
			pom:  gradleAarPom("eu.wohlben.qits", "qits-x-android", version, "", ""),
			want: `declares packaging "", want "aar"`,
		},
		"wrong groupId": {
			aar:  validAar,
			pom:  gradleAarPom("eu.other", "qits-x-android", version, "aar", ""),
			want: "eu.other:qits-x-android:" + version,
		},
		"wrong artifactId": {
			aar:  validAar,
			pom:  gradleAarPom("eu.wohlben.qits", "other", version, "aar", ""),
			want: "eu.wohlben.qits:other:" + version,
		},
		"wrong version": {
			aar:  validAar,
			pom:  gradleAarPom("eu.wohlben.qits", "qits-x-android", "2020.101.1", "aar", ""),
			want: "2020.101.1",
		},
		"doctype in pom": {
			aar:  validAar,
			pom:  "<?xml version=\"1.0\"?>\n<!DOCTYPE project>\n<project><groupId>eu.wohlben.qits</groupId><artifactId>qits-x-android</artifactId><version>" + version + "</version><packaging>aar</packaging></project>",
			want: "DOCTYPE",
		},
		"unconsumable pom": {
			aar: validAar,
			pom: gradleAarPom("eu.wohlben.qits", "qits-x-android", version, "aar",
				"  <dependencies><dependency><groupId>com.example</groupId><artifactId>dep</artifactId></dependency></dependencies>\n"),
			want: "com.example:dep (no version)",
		},
		"malformed xml pom": {
			aar:  validAar,
			pom:  "<project><groupId>eu.wohlben.qits</project>",
			want: "not well-formed XML",
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newKotlinAarFixture(t, c.aar, c.pom, true)
			f.stage(t)
			if code, why := f.check(t); code == 0 || !strings.Contains(why, c.want) {
				t.Fatalf("check = (%d, %q), want %q", code, why, c.want)
			}
		})
	}
}

func TestParseManifestRefusesTamperedGradlePomArtifact(t *testing.T) {
	base := Manifest{
		Version:   version,
		GoVersion: goVersion,
		Artifacts: []Artifact{{ID: "a1", Type: TypeMaven, Name: "eu.wohlben.qits:qits-x-android", Path: ".", Packaging: PackagingAar, GradlePom: true}},
	}
	raw, _ := json.Marshal(base)
	if _, err := ParseManifest(string(raw)); err != nil {
		t.Fatalf("valid gradlePom manifest refused: %v", err)
	}
	for name, mutate := range map[string]func(*Artifact){
		"jar packaging": func(a *Artifact) { a.Packaging = "" },
		"non-empty tag": func(a *Artifact) { a.Tag = map[string]string{"pom.xml": strings.Repeat("a", 64)} },
		"non-empty pom": func(a *Artifact) { a.Pom = []byte("<project/>") },
		"with link":     func(a *Artifact) { a.Link = []string{"other"} },
		"with include":  func(a *Artifact) { a.Include = []string{"eu/**"} },
	} {
		t.Run(name, func(t *testing.T) {
			m := base
			a := base.Artifacts[0]
			mutate(&a)
			m.Artifacts = []Artifact{a}
			b, _ := json.Marshal(m)
			if _, err := ParseManifest(string(b)); err == nil {
				t.Errorf("%s: ParseManifest accepted tampered manifest", name)
			}
		})
	}
}
