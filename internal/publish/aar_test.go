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
	}
}
