package release_test

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/release"
)

const v = "2026.1208.150000"

// files is a fold's files; read answers them and fails on the others.
type files map[string]string

func (f files) paths() []string {
	var out []string
	for p := range f {
		out = append(out, p)
	}
	slices.Sort(out)
	return out
}

func (f files) read(p string) ([]byte, error) {
	c, ok := f[p]
	if !ok {
		return nil, fmt.Errorf("no %s", p)
	}
	return []byte(c), nil
}

func bump(t *testing.T, f files) map[string]string {
	t.Helper()
	out, err := release.Bump(f.paths(), f.read, v)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for k, c := range out {
		got[k] = string(c)
	}
	return got
}

const rootPom = `<?xml version="1.0"?>
<project>
  <groupId>eu.wohlben.qits</groupId>
  <artifactId>root</artifactId>
  <version>0-SNAPSHOT</version>
  <modules><module>api</module><module>impl/pom.xml</module></modules>
  <dependencies>
    <dependency><groupId>org.other</groupId><artifactId>api</artifactId><version>1.2</version></dependency>
  </dependencies>
</project>
`

const apiPom = `<project>
  <parent><groupId>eu.wohlben.qits</groupId><artifactId>root</artifactId><version>0-SNAPSHOT</version></parent>
  <artifactId>api</artifactId>
</project>
`

const implPom = `<project>
  <!-- a comment outside any version -->
  <parent><groupId>org.spring</groupId><artifactId>boot</artifactId><version>3.0</version></parent>
  <groupId>eu.wohlben.qits</groupId>
  <artifactId>impl</artifactId>
  <version>0-SNAPSHOT</version>
  <dependencyManagement><dependencies>
    <dependency><groupId>eu.wohlben.qits</groupId><artifactId>api</artifactId><version>0-SNAPSHOT</version></dependency>
    <dependency><groupId>${project.groupId}</groupId><artifactId>root</artifactId><version>${project.version}</version></dependency>
  </dependencies></dependencyManagement>
  <dependencies>
    <dependency><artifactId>api</artifactId><version> 0-SNAPSHOT </version></dependency>
  </dependencies>
</project>
`

// The reactor is walked by its modules: each pom's own version, an
// in-reactor parent's and a literal dependency version naming a module are
// stamped; a foreign parent, a foreign dependency and ${…} stay. Nothing
// else of the file changes.
func TestBumpMavenReactor(t *testing.T) {
	got := bump(t, files{"pom.xml": rootPom, "api/pom.xml": apiPom, "impl/pom.xml": implPom, "other/pom.xml": "<project/>"})
	if len(got) != 3 {
		t.Fatalf("%v", got)
	}
	if want := strings.Replace(rootPom, "<version>0-SNAPSHOT</version>", "<version>"+v+"</version>", 1); got["pom.xml"] != want {
		t.Errorf("root:\n%s", got["pom.xml"])
	}
	if want := strings.Replace(apiPom, "0-SNAPSHOT", v, 1); got["api/pom.xml"] != want {
		t.Errorf("api:\n%s", got["api/pom.xml"])
	}
	want := strings.Replace(implPom, "<version>0-SNAPSHOT</version>", "<version>"+v+"</version>", 2)
	want = strings.Replace(want, "<version> 0-SNAPSHOT </version>", "<version>"+v+"</version>", 1)
	if got["impl/pom.xml"] != want {
		t.Errorf("impl:\n%s\nwant\n%s", got["impl/pom.xml"], want)
	}
}

// npm: package.json, package-lock.json (its version and its root
// package's) and every workspace project's package.json.
func TestBumpNpm(t *testing.T) {
	got := bump(t, files{
		"package.json":                  `{"name":"@qits/a","version":"0.0.0","dependencies":{"x":{"version":"9"}}}`,
		"package-lock.json":             "{\n  \"version\": \"0.0.0\",\n  \"packages\": {\"\": {\"version\" : \"0.0.0\"}, \"node_modules/x\": {\"version\": \"1.0.0\"}}\n}",
		"projects/lib/package.json":     `{"version":"0.0.0"}`,
		"projects/lib/sub/package.json": `{"version":"0.0.0"}`,
	})
	if got["package.json"] != `{"name":"@qits/a","version":"`+v+`","dependencies":{"x":{"version":"9"}}}` ||
		got["package-lock.json"] != "{\n  \"version\": \""+v+"\",\n  \"packages\": {\"\": {\"version\" : \""+v+"\"}, \"node_modules/x\": {\"version\": \"1.0.0\"}}\n}" ||
		got["projects/lib/package.json"] != `{"version":"`+v+`"}` || len(got) != 3 {
		t.Fatalf("%v", got)
	}
}

// A fold with neither manifest has no edit: the fold itself is tagged.
func TestBumpNothing(t *testing.T) {
	if got := bump(t, files{"go.mod": "module x\n", "Dockerfile": "FROM x"}); len(got) != 0 {
		t.Fatalf("%v", got)
	}
}

// Each manifest that cannot be stamped refuses the release, naming it.
func TestBumpRefusals(t *testing.T) {
	for name, c := range map[string]struct {
		f    files
		says string
	}{
		"a module leaving the repository": {files{"pom.xml": `<project><artifactId>r</artifactId><version>1</version><modules><module>../x</module></modules></project>`}, "leaves the repository"},
		"an absolute module":              {files{"pom.xml": `<project><artifactId>r</artifactId><version>1</version><modules><module>/x</module></modules></project>`}, "not a path"},
		"a module with no pom":            {files{"pom.xml": `<project><artifactId>r</artifactId><version>1</version><modules><module>x</module></modules></project>`}, "no such pom"},
		"a pom that is not XML":           {files{"pom.xml": `<project><artifactId>r</artifactId>`}, "not well-formed"},
		"a pom with no artifactId":        {files{"pom.xml": `<project><version>1</version></project>`}, "no <artifactId>"},
		"a version holding a comment":     {files{"pom.xml": `<project><artifactId>r</artifactId><version>1<!-- x --></version></project>`}, "comment"},
		"a reactor with no version":       {files{"pom.xml": `<project><artifactId>r</artifactId><version>${v}</version></project>`}, "no version to stamp"},
		"a package.json with no version":  {files{"package.json": `{"name":"a"}`}, "has no version"},
		"a version that is no string":     {files{"package.json": `{"version":1}`}, "is not a string"},
		"a version named twice":           {files{"package.json": `{"version":"1","version":"2"}`}, "twice"},
		"a package.json that is no JSON":  {files{"package.json": `{"version":"1"`}, "not JSON"},
		"two JSON values":                 {files{"package.json": `{"version":"1"} {}`}, "more than one"},
		"a lockfile with no root package": {files{"package.json": `{"version":"1"}`, "package-lock.json": `{"version":"1","packages":{}}`}, "packages//version"},
		"a lockfile with a bad key":       {files{"package.json": `{"version":"1"}`, "package-lock.json": `{"version":"1","packages":{"":{"version":"1",}}}`}, "not JSON"},
	} {
		_, err := release.Bump(c.f.paths(), c.f.read, v)
		if !errors.Is(err, release.ErrManifest) || !strings.Contains(err.Error(), c.says) {
			t.Errorf("%s: %v, want ErrManifest saying %q", name, err, c.says)
		}
	}
	if _, err := release.Bump([]string{"pom.xml"}, files{}.read, v); err == nil || errors.Is(err, release.ErrManifest) {
		t.Errorf("an unreadable pom: %v", err)
	}
	if _, err := release.Bump(nil, files{}.read, "-1"); !errors.Is(err, release.ErrManifest) {
		t.Errorf("a bad version: %v", err)
	}
}
