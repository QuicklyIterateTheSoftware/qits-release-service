package automations

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/changelogs"
	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

const (
	domain       = "wohlben.eu"
	modulePrefix = "qits." + domain
)

func chg(eco, manifest, name, from, to, location string) Change {
	c := Change{Ecosystem: eco, ManifestPath: manifest, Name: name, To: to}
	if from != "" {
		c.From = &from
	}
	if location != "" {
		c.Location = &location
	}
	return c
}

// A bump moves the platform's own dependencies only, and every value is
// held to the charset of Java's script.
func TestCheckChange(t *testing.T) {
	good := []Change{
		chg(EcoMaven, "pom.xml", "eu.wohlben.qits:qits-x", "1", "2", "property:qits-x.version"),
		chg(EcoMaven, "a/pom.xml", "eu.wohlben.qits.sub:y", "1", "2", "dependency:eu.wohlben.qits.sub:y"),
		chg(EcoMaven, "pom.xml", "eu.wohlben.qits:qits-a-pacts-qits-b", "", "2", "pact-adopt:eu.wohlben.qits:qits-a-pacts-qits-b"),
		chg(EcoMaven, "gradle/libs.versions.toml", "eu.wohlben.qits:y", "1", "2", "property:qitsY"),
		chg(EcoMaven, "app/gradle/libs.versions.toml", "eu.wohlben.qits:y", "1", "2", "dependency:eu.wohlben.qits:y"),
		chg(EcoNpm, "web/package.json", "@QITS/ui", "1.0.0", "1.1.0", ""),
		chg(EcoDocker, "Dockerfile", "qits/build-images/go", "1", "2", ""),
		chg(EcoDocker, "x/build.Dockerfile", "qits/y", "1", "2", "arg:BASE_IMAGE"),
		chg(EcoGo, "go.mod", "qits.wohlben.eu/x", "v0.20261201.1", "2026.1204.81632", ""),
		chg(EcoGitlink, "components/a/b", "qits-b", "abc", "2026.1204.1", ""),
	}
	for _, c := range good {
		if err := CheckChange(c, modulePrefix); err != nil {
			t.Errorf("%+v: %v", c, err)
		}
	}
	withLog := good[0]
	withLog.Changelog = &Changelog{Repository: "qits-x", Versions: []string{"2"}}
	if err := CheckChange(withLog, modulePrefix); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		change Change
		want   string
	}{
		{chg(EcoMaven, "pom.xml", "org.apache:commons", "1", "2", "property:x"), "only the platform's own Maven groups"},
		{chg(EcoMaven, "pom.xml", "eu.wohlben.qitsx:y", "1", "2", "property:x"), "only the platform's own Maven groups"},
		{chg(EcoMaven, "pom.xml", "eu.wohlben.qits:y z", "1", "2", "property:x"), "implausible dependency"},
		{chg(EcoMaven, "build.gradle", "eu.wohlben.qits:y", "1", "2", "property:x"), "not a pom.xml"},
		{chg(EcoMaven, "libs.versions.toml", "eu.wohlben.qits:y", "1", "2", "property:x"), "not a pom.xml or a Gradle version catalog"},
		{chg(EcoMaven, "xgradle/libs.versions.toml", "eu.wohlben.qits:y", "1", "2", "property:x"), "not a pom.xml or a Gradle version catalog"},
		{chg(EcoMaven, "gradle/libs.versions.toml", "org.apache:commons", "1", "2", "property:x"), "only the platform's own Maven groups"},
		{chg(EcoMaven, "gradle/libs.versions.toml", "eu.wohlben.qits:y", "1", "2", "property:x y"), "implausible property"},
		{chg(EcoMaven, "gradle/libs.versions.toml", "eu.wohlben.qits:y", "1", "2", "dependency:org.apache:commons"), "is not its location's"},
		{chg(EcoMaven, "gradle/libs.versions.toml", "eu.wohlben.qits:a-pacts-b", "1", "2", "pact-adopt:eu.wohlben.qits:a-pacts-b"), "refusing a pact adopt in gradle/libs.versions.toml"},
		{chg(EcoMaven, "gradle/libs.versions.toml", "eu.wohlben.qits:y", "1", "2", "somewhere"), "unknown maven location"},
		{chg(EcoMaven, "pom.xml", "eu.wohlben.qits:y", "1", "2", "property:x$y"), "implausible property"},
		{chg(EcoMaven, "pom.xml", "eu.wohlben.qits:y", "1", "2", "dependency:x"), "implausible coordinates"},
		// The name is internal, the edited coordinate is not.
		{chg(EcoMaven, "pom.xml", "eu.wohlben.qits:y", "1", "2", "dependency:org.apache:commons"), "is not its location's org.apache:commons"},
		{chg(EcoMaven, "pom.xml", "eu.wohlben.qits:y", "1", "2", "somewhere"), "unknown maven location"},
		{chg(EcoMaven, "pom.xml", "eu.wohlben.qits:a-pacts-b", "1", "2", "pact-adopt:eu.wohlben.qits:c-pacts-b"), "is not its location's"},
		{chg(EcoMaven, "pom.xml", "eu.wohlben.qits:ab", "1", "2", "pact-adopt:eu.wohlben.qits:ab"), "not a <consumer>-pacts-<provider>"},
		{chg(EcoNpm, "package.json", "left-pad", "1", "2", ""), "only the platform's own npm scope"},
		{chg(EcoNpm, "package.json", "@qits/a b", "1", "2", ""), "implausible dependency"},
		{chg(EcoNpm, "bower.json", "@qits/a", "1", "2", ""), "not a package.json"},
		{chg(EcoDocker, "Dockerfile", "library/alpine", "1", "2", ""), "only the platform's own images"},
		{chg(EcoDocker, "Dockerfile", "qits/a b", "1", "2", ""), "implausible image"},
		{chg(EcoDocker, "Makefile", "qits/a", "1", "2", ""), "not a Dockerfile"},
		{chg(EcoDocker, "Dockerfile", "qits/a", "1", "2", "arg:1X"), "implausible build argument"},
		{chg(EcoGo, "go.mod", "github.com/x/y", "v1", "v0.20261204.1", ""), "only the platform's own Go modules"},
		{chg(EcoGo, "go.mod", "qits.wohlben.eu/", "v1", "v0.20261204.1", ""), "only the platform's own Go modules"},
		{chg(EcoGo, "go.mod", "qits.wohlben.eu/x/./y", "v1", "v0.20261204.1", ""), "implausible Go module path"},
		{chg(EcoGo, "go.sum", "qits.wohlben.eu/x", "v1", "v0.20261204.1", ""), "not a go.mod"},
		{chg(EcoGo, "go.mod", "qits.wohlben.eu/x", "v1", "v1.2.3", ""), "neither v0"},
		{chg(EcoGitlink, "a", "qits b", "1", "2", ""), "implausible submodule"},
		{chg("cargo", "Cargo.toml", "x", "1", "2", ""), "unknown ecosystem"},
		{chg(EcoNpm, "package.json", "@qits/a", "1", "2;rm", ""), "implausible version"},
		{chg(EcoNpm, "../package.json", "@qits/a", "1", "2", ""), "implausible manifest"},
		{chg(EcoNpm, "-x/package.json", "@qits/a", "1", "2", ""), "implausible manifest"},
		{chg(EcoNpm, "package.json", "@qits/a", "1\n2", "2", ""), "implausible from"},
	} {
		if err := CheckChange(c.change, modulePrefix); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%+v: %v, want %q", c.change, err, c.want)
		}
	}
	if err := CheckChange(good[8], ""); err == nil {
		t.Fatal("a Go bump with no domain")
	}
	bad := good[0]
	bad.Changelog = &Changelog{Repository: "a/b"}
	if err := CheckChange(bad, modulePrefix); err == nil || !strings.Contains(err.Error(), "not a repository name") {
		t.Fatal(err)
	}
	bad.Changelog = &Changelog{Repository: "a", Versions: []string{"1/2"}}
	if err := CheckChange(bad, modulePrefix); err == nil || !strings.Contains(err.Error(), "not a version") {
		t.Fatal(err)
	}
}

// Java's calver mapping, and its checks.
func TestGoVersion(t *testing.T) {
	for in, want := range map[string]string{
		"2026.1204.81632": "v0.20261204.81632", "2026.101.0": "v0.20260101.0", "2026.1231.007": "v0.20261231.7",
		"v0.20261204.81632": "v0.20261204.81632",
	} {
		if got, err := GoVersion(in); err != nil || got != want {
			t.Errorf("%s: %s %v", in, got, err)
		}
	}
	for _, in := range []string{"1.2.3", "2026.12345.1", "2026.1204.x", "v0.2026120.1", "v0.20261304.1", "v0.20261200.1", "v0.20261204.01", "v0.20261204."} {
		if _, err := GoVersion(in); err == nil {
			t.Errorf("%s was taken", in)
		}
	}
}

func TestVersionAndTicketOrder(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want int
	}{{"2026.9.1", "2026.10.1", -1}, {"1.2", "1.2.0", -1}, {"1.2.0", "1.2", 1}, {"1.a", "1.b", -1}, {"1.2", "1.2", 0}} {
		if got := versionOrder(c.a, c.b); got != c.want {
			t.Errorf("%s %s: %d", c.a, c.b, got)
		}
	}
	if !ticketLess("qits-9", "qits-10") || ticketLess("qits-10", "qits-9") || !ticketLess("a-5", "qits-1") {
		t.Fatal("ticket order")
	}
	if _, err := associatedTickets("\n\n"); err == nil {
		t.Fatal("an empty changelog")
	}
	if _, err := associatedTickets("text\nmore"); err == nil {
		t.Fatal("no tickets line")
	}
	if ids, err := associatedTickets("x\r\nassociated tickets: `a-1` `b-2`\r\n\r\n"); err != nil || len(ids) != 2 {
		t.Fatal(ids, err)
	}
	if ids, err := associatedTickets("x\nassociated tickets:"); err != nil || len(ids) != 0 {
		t.Fatal(ids, err)
	}
}

// inputs is a plan's inputs with the given changes and nothing resolved.
func inputs(changes ...Change) bumpInputs {
	return bumpInputs{changes: changes, item: "qits-12", domain: domain, projectSlug: "qits", registry: "https://registry.qits.wohlben.eu",
		gitmodules: "[submodule \"qits-b\"]\n\tpath = components/b\n\turl = ../qits-b.git\n[submodule \"b\"]\n\tpath = b\n\turl = ../qits-b.git\n",
		tags:       func(string, string) (string, error) { return "", errors.New("no tags here") },
		changelog:  func(string, string) (changelogRead, error) { return changelogRead{}, changelogs.ErrNotFound },
		read:       files(nil)}
}

// files reads a fold's files from a map.
func files(m map[string]string) func(string) ([]byte, error) {
	return func(p string) ([]byte, error) {
		content, ok := m[p]
		if !ok {
			return nil, refusef("the fold tracks no %s", p)
		}
		return []byte(content), nil
	}
}

// usesPom is a pom whose dependency gid:aid reads ${prop}.
func usesPom(prop, coords string) string {
	g, a, _ := strings.Cut(coords, ":")
	return "<project>\n  <properties>\n    <" + prop + ">1.0</" + prop + ">\n  </properties>\n  <dependencies>\n    <dependency>\n      <groupId>" + g +
		"</groupId>\n      <artifactId>" + a + "</artifactId>\n      <version>${" + prop + "}</version>\n    </dependency>\n  </dependencies>\n</project>\n"
}

// The plan: the exact files the bump may commit, the gitlinks it sets, Java's
// message with the changelogs and tickets, and what the run is told.
func TestPlanBump(t *testing.T) {
	maven := chg(EcoMaven, "pom.xml", "eu.wohlben.qits:qits-x", "1.0", "2.0", "property:qits-x.version")
	maven.Changelog = &Changelog{Repository: "qits-x", Versions: []string{"2026.10.1", "2026.9.1", "2026.9.1"}}
	npm := chg(EcoNpm, "web/package.json", "@qits/ui", "1.0.0", "1.1.0", "")
	npm.Changelog = &Changelog{Repository: "qits-ui", Versions: []string{"1.1.0"}}
	gomod := chg(EcoGo, "go.mod", "qits.wohlben.eu/x", "v0.20261201.1", "2026.1204.81632", "")
	link := chg(EcoGitlink, "components/b", "qits-b", "0000", "2026.1204.1", "")
	in := inputs(maven, npm, gomod, link, chg(EcoDocker, "Dockerfile", "qits/y", "1", "2", ""))
	in.tags = func(sibling, tag string) (string, error) {
		if sibling == "qits-b" && tag == "2026.1204.1" {
			return strings.Repeat("b", 40), nil
		}
		return "", nil
	}
	logs := map[string]string{
		"qits-x 2026.9.1":  "- fix a\n\nassociated tickets: `qits-10` `other-2`\n",
		"qits-x 2026.10.1": "- fix b\n\nassociated tickets: `qits-9`\n\n",
		"qits-ui 1.1.0":    "- ui\n\nassociated tickets: `qits-10`",
	}
	in.changelog = func(repo, v string) (changelogRead, error) {
		return changelogRead{content: logs[repo+" "+v], inRepo: repo == "qits-x"}, nil
	}
	in.tree = []string{"pom.xml", "web/package.json", "go.mod", "Dockerfile"}
	in.read = files(map[string]string{"pom.xml": usesPom("qits-x.version", "eu.wohlben.qits:qits-x"),
		"web/package.json": `{"dependencies":{"@qits/ui":"1.0.0"}}`, "go.mod": "module m\n\nrequire qits.wohlben.eu/x v0.20261201.1\n"})
	rules, err := planBump(in, modulePrefix)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(rules.Paths, " ") != "Dockerfile go.mod go.sum pom.xml web/package-lock.json web/package.json web/pnpm-lock.yaml" {
		t.Fatal(rules.Paths)
	}
	if rules.Gitlinks["components/b"] != strings.Repeat("b", 40) || len(rules.Gitlinks) != 1 {
		t.Fatal(rules.Gitlinks)
	}
	want := "chore(other-2, qits-9, qits-10): bump(qits-12): 5 dependencies\n\n" +
		"- maven eu.wohlben.qits:qits-x 1.0 -> 2.0 (pom.xml)\n" +
		"- npm @qits/ui 1.0.0 -> 1.1.0 (web/package.json)\n" +
		"- go qits.wohlben.eu/x v0.20261201.1 -> v0.20261204.81632 (go.mod)\n" +
		"- gitlink qits-b 0000 -> 2026.1204.1 (components/b)\n" +
		"- docker qits/y 1 -> 2 (Dockerfile)\n\n" +
		"Release notes:\n" +
		"- qits-ui 1.1.0: https://qits.wohlben.eu/projects/qits/components/qits-ui/docs/@changelog/qits-ui/-/1.1.0\n" +
		"- qits-x 2026.9.1: https://qits.wohlben.eu/projects/qits/components/qits-x/code?tag=2026.9.1&path=docs%2Frelease-notes%2F2026.9.1%2FCHANGELOG.md\n" +
		"- qits-x 2026.10.1: https://qits.wohlben.eu/projects/qits/components/qits-x/code?tag=2026.10.1&path=docs%2Frelease-notes%2F2026.10.1%2FCHANGELOG.md\n"
	if rules.Message != want {
		t.Fatalf("%q\n%q", rules.Message, want)
	}
	var run []map[string]any
	if err := json.Unmarshal([]byte(rules.Run[EnvBumpChanges]), &run); err != nil || len(run) != 4 {
		t.Fatal(rules.Run[EnvBumpChanges], err)
	}
	if rules.Run[EnvBumpCommitPaths] != strings.Join(rules.Paths, "\n") || rules.Run[EnvBumpRegistry] != in.registry {
		t.Fatal(rules.Run)
	}
	env := rules.Env()
	env["QITS_DOMAIN"] = domain
	if _, err := rulesFrom(func(k string) string { return env[k] }); err != nil {
		t.Fatal(err)
	}
	// No changelog, no ticket: the bare subject, the body alone.
	plain, err := planBump(inputs(chg(EcoDocker, "Dockerfile", "qits/y", "", "2", "")), modulePrefix)
	if err != nil || plain.Message != "bump(qits-12): 1 dependencies\n\n- docker qits/y  -> 2 (Dockerfile)\n" {
		t.Fatalf("%q %v", plain.Message, err)
	}
	// A gitlink bump edits no file.
	in = inputs(link)
	in.tags = func(string, string) (string, error) { return strings.Repeat("c", 40), nil }
	if only, err := planBump(in, modulePrefix); err != nil || only.Run[EnvBumpChanges] != "[]" || len(only.Paths) != 0 {
		t.Fatal(only, err)
	}
}

// qits-5053: qits-maintenance plans the gitlink of a new project's wrapper.
// It is the estate pins' to move, and must not turn the bump red.
func TestPlanBumpLeavesAWrappersGitlinksToTheEstatePins(t *testing.T) {
	link := chg(EcoGitlink, "b", "qits-b", "1", "2", "")
	in := inputs(link)
	in.wrapper = true
	rules, err := planBump(in, modulePrefix)
	if err != nil || rules.Message != "" || len(rules.Gitlinks) != 0 || len(rules.Estate) != 1 {
		t.Fatalf("%+v %v", rules, err)
	}
	if d := rules.SkippedDetail(); d != "left 1 gitlink(s) of the wrapper to the estate pins: gitlink qits-b -> 2 (b)" {
		t.Fatal(d)
	}
	// The rest of the bump goes ahead.
	in = inputs(link, chg(EcoDocker, "Dockerfile", "qits/y", "1", "2", ""))
	in.wrapper = true
	rules, err = planBump(in, modulePrefix)
	if err != nil || len(rules.Changes) != 1 || rules.Changes[0].Ecosystem != EcoDocker || len(rules.Gitlinks) != 0 || len(rules.Estate) != 1 {
		t.Fatalf("%+v %v", rules, err)
	}
	// A coordinate that is not the platform's is refused all the same.
	in = inputs(chg(EcoGitlink, "b", "../evil", "1", "2", ""))
	in.wrapper = true
	if rules, err := planBump(in, modulePrefix); err == nil {
		t.Fatalf("%+v", rules)
	}
}

func TestPlanBumpRefuses(t *testing.T) {
	logged := chg(EcoDocker, "Dockerfile", "qits/y", "1", "2", "")
	logged.Changelog = &Changelog{Repository: "qits-y", Versions: []string{"2"}}
	link := chg(EcoGitlink, "b", "qits-b", "", "1", "")
	down := errors.New("down")
	for _, c := range []struct {
		name string
		in   func() bumpInputs
		want string
	}{
		{"no change", func() bumpInputs { return inputs() }, "asked for no change"},
		{"a third party", func() bumpInputs { return inputs(chg(EcoNpm, "package.json", "react", "1", "2", "")) }, "only the platform's own npm scope"},
		{"no tag", func() bumpInputs {
			in := inputs(link)
			in.tags = func(string, string) (string, error) { return "", nil }
			return in
		}, "no tag 1 in qits-b"},
		{"tags unreadable", func() bumpInputs { return inputs(link) }, "no tags here"},
		{"another submodule's path", func() bumpInputs {
			return inputs(chg(EcoGitlink, "components/b", "qits-c", "", "1", ""))
		}, ".gitmodules declares no submodule of qits-c there"},
		{"no changelog", func() bumpInputs { return inputs(logged) }, "no changelog for qits-y 2"},
		{"changelog unreadable", func() bumpInputs {
			in := inputs(logged)
			in.changelog = func(string, string) (changelogRead, error) { return changelogRead{}, down }
			return in
		}, "down"},
		{"malformed changelog", func() bumpInputs {
			in := inputs(logged)
			in.changelog = func(string, string) (changelogRead, error) { return changelogRead{content: "no tickets"}, nil }
			return in
		}, "is malformed"},
		{"a message too long", func() bumpInputs {
			many := chg(EcoDocker, "Dockerfile", "qits/y", "1", "2", "")
			vs := make([]string, 600)
			for i := range vs {
				vs[i] = fmt.Sprintf("2026.101.%d", i)
			}
			many.Changelog = &Changelog{Repository: "qits-y", Versions: vs}
			in := inputs(many)
			in.changelog = func(string, string) (changelogRead, error) {
				return changelogRead{content: "ok\nassociated tickets:", inRepo: true}, nil
			}
			return in
		}, "commits at most"},
		{"a change list too long", func() bumpInputs {
			var cs []Change
			for i := 0; i < 2000; i++ {
				cs = append(cs, chg(EcoDocker, fmt.Sprintf("d%d/Dockerfile", i), "qits/"+strings.Repeat("y", 40), "1", "2", ""))
			}
			return inputs(cs...)
		}, "a bump step carries at most"},
		{"an adopt with no pom", func() bumpInputs {
			return inputs(chg(EcoMaven, "pom.xml", "eu.wohlben.qits:a-pacts-b", "", "2", "pact-adopt:eu.wohlben.qits:a-pacts-b"))
		}, "tracks no pom.xml"},
	} {
		if _, err := planBump(c.in(), modulePrefix); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}

// The service's decisions of a pact adopt are the awk programs'.
func TestAdoption(t *testing.T) {
	root := "<project>\n  <properties>\n    <qits.c-pacts-p.version>1</qits.c-pacts-p.version>\n  </properties>\n</project>\n"
	sub := "<project>\n  <dependencies>\n    <dependency>\n      <artifactId>qits-c-pacts-p</artifactId>\n      <version>${qits.c-pacts-p.version}</version>\n    </dependency>\n  </dependencies>\n</project>\n"
	poms := map[string]string{"pom.xml": root, "a/pom.xml": sub}
	got, err := adoption("eu.wohlben.qits:qits-n-pacts-p", "2", []string{"a/pom.xml", "pom.xml"}, poms)
	if err != nil || got.pinned || got.template != "qits-c" || strings.Join(got.edited, ",") != "pom.xml,a/pom.xml" {
		t.Fatalf("%+v %v", got, err)
	}
	if got, _ := adoption("eu.wohlben.qits:qits-c-pacts-p", "2", []string{"pom.xml", "a/pom.xml"}, poms); !got.pinned {
		t.Fatal("an adopt already pinned")
	}
	if _, err := adoption("eu.wohlben.qits:qits-n-pacts-q", "2", []string{"pom.xml", "a/pom.xml"}, poms); err == nil || !strings.Contains(err.Error(), "pins no consumer pact") {
		t.Fatal(err)
	}
	if _, err := adoption("eu.wohlben.qits:qits-n-pacts-p", "2", []string{"pom.xml"}, map[string]string{"pom.xml": strings.Replace(sub, "<dependency>", "<!-- <dependency> -->", 1)}); err == nil || !strings.Contains(err.Error(), "no <dependency> block") {
		t.Fatal(err)
	}
}

// bumpWorld is the service with a fold of files and a bump asked for.
func bumpWorld(t *testing.T, files map[string]string, changes ...Change) *world {
	w := newWorld(t)
	w.s.Domain, w.s.GoModulePrefix = domain, modulePrefix
	raw, _ := json.Marshal(changes)
	if _, err := w.q.UpsertDependencyBump(ctx, store.UpsertDependencyBumpParams{RequestID: "r", Changes: raw, AskedBy: "m",
		AskedAt: clock, Opened: true}); err != nil {
		t.Fatal(err)
	}
	w.gh.files[sha1Fold] = files
	if err := w.q.UpdateRequest(ctx, updateTo(sha1Fold)); err != nil {
		t.Fatal(err)
	}
	return w
}

// The service plans a Go bump under its module prefix, on a platform of any
// domain, and refuses it under another (qits-4823).
func TestTheServicePlansAGoBumpUnderTheModulePrefix(t *testing.T) {
	for prefix, state := range map[string]string{modulePrefix: Running, "qits.other.example": Failed} {
		w := bumpWorld(t, map[string]string{"go.mod": "module qits.wohlben.eu/app\n\nrequire qits.wohlben.eu/lib v0.20261201.1\n"},
			chg(EcoGo, "go.mod", "qits.wohlben.eu/lib", "v0.20261201.1", "v0.20261204.1", ""))
		w.s.Domain, w.s.GoModulePrefix = "other.example", prefix
		w.pass()
		if a := w.row(sha1Fold, "dependency-bump"); a.State != state {
			t.Errorf("%s: %+v, want %s", prefix, a, state)
		}
	}
}

type fakeChangelogs map[string]string

func (f fakeChangelogs) Changelog(_ context.Context, repo, v string) (string, error) {
	if c, ok := f[repo+" "+v]; ok {
		return c, nil
	}
	if repo == "down" {
		return "", errors.New("unreachable")
	}
	return "", changelogs.ErrNotFound
}

// The service reads what the plan needs: the poms of an adopt, the sibling's
// tags, the changelogs. A refusal fails the kind before it runs; a githost
// or docs store that does not answer makes it wait.
func TestTheServicePlansTheBump(t *testing.T) {
	adopt := chg(EcoMaven, "pom.xml", "eu.wohlben.qits:qits-n-pacts-p", "", "2", "pact-adopt:eu.wohlben.qits:qits-n-pacts-p")
	link := chg(EcoGitlink, "b", "qits-b", "", "1", "")
	link.Changelog = &Changelog{Repository: "qits-b", Versions: []string{"1"}}
	pom := "<project>\n  <dependencies>\n    <dependency>\n      <artifactId>qits-c-pacts-p</artifactId>\n      <version>1</version>\n    </dependency>\n  </dependencies>\n</project>\n"
	w := bumpWorld(t, map[string]string{"pom.xml": pom, "x.txt": "", ".gitmodules": "[submodule \"qits-b\"]\n\tpath = components/b\n\turl = ../qits-b.git\n[submodule \"b\"]\n\tpath = b\n\turl = ../qits-b.git\n"}, adopt, link)
	w.gh.repos = []githost.Repository{{ID: "arch", Name: ptr("qits-b"), Archived: true}, {ID: "b", Name: ptr("qits-b")}}
	w.gh.tags["b"] = []githost.Tag{{Name: "0", CommitSha: strings.Repeat("0", 40)}, {Name: "1", CommitSha: strings.Repeat("1", 40)}}
	w.s.Changelogs = fakeChangelogs{"qits-b 1": "- b\n\nassociated tickets: `qits-3`\n"}
	w.pass()
	a := w.row(sha1Fold, "dependency-bump")
	if a.State != Running || w.run.runs["dependency-bump"] != 1 {
		t.Fatalf("%+v %v", a, a.Detail)
	}
	rules, err := w.s.Rules(ctx, mustRequest(t, w), a)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(rules.Message, "chore(qits-3): bump(platform): 2 dependencies\n\n- maven eu.wohlben.qits:qits-n-pacts-p adopt qits-n's pact 2, copying qits-c's (pom.xml)\n- gitlink qits-b  -> 1 (b)\n") ||
		rules.Gitlinks["b"] != strings.Repeat("1", 40) || strings.Join(rules.Paths, ",") != "pom.xml" {
		t.Fatalf("%+v", rules)
	}
	if rules.Run[EnvBumpRegistry] != "https://registry.qits.wohlben.eu" || rules.Run[EnvBumpPoms] != "pom.xml" {
		t.Fatal(rules.Run)
	}
	w.s.Registries = func() string { return "http://r" }
	if rules, _ := w.s.Rules(ctx, mustRequest(t, w), a); rules.Run[EnvBumpRegistry] != "http://r" {
		t.Fatal(rules.Run)
	}

	for _, c := range []struct {
		name  string
		setup func(w *world)
		state string
		want  string
	}{
		{"no sibling", func(w *world) { w.gh.repos = nil }, Failed, "no repository of the project has that name"},
		{"no tag", func(w *world) { w.gh.tags["b"] = nil }, Failed, "no tag 1 in qits-b"},
		{"tags unreadable", func(w *world) { w.gh.tagErr = errors.New("down") }, Requested, ""},
		{"no changelogs client", func(w *world) { w.s.Changelogs = nil }, Failed, "no docs store is configured"},
		{"changelog unpublished", func(w *world) { w.s.Changelogs = fakeChangelogs{} }, Failed, "no changelog for qits-b 1"},
		{"poms unreadable", func(w *world) { w.gh.err = errors.New("down") }, Requested, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := bumpWorld(t, map[string]string{"pom.xml": pom, ".gitmodules": "[submodule \"qits-b\"]\n\tpath = components/b\n\turl = ../qits-b.git\n[submodule \"b\"]\n\tpath = b\n\turl = ../qits-b.git\n"}, adopt, link)
			w.gh.repos = []githost.Repository{{ID: "b", Name: ptr("qits-b")}}
			w.gh.tags["b"] = []githost.Tag{{Name: "1", CommitSha: strings.Repeat("1", 40)}}
			w.s.Changelogs = fakeChangelogs{"qits-b 1": "- b\n\nassociated tickets:\n"}
			c.setup(w)
			_ = w.s.Pass(ctx)
			a, err := w.q.GetAutomation(ctx, store.GetAutomationParams{RequestID: "r", Sha: sha1Fold, Kind: "dependency-bump"})
			if c.state == Requested {
				if err == nil && a.State != Requested || w.run.runs["dependency-bump"] != 0 {
					t.Fatalf("%+v %v", a, err)
				}
				return
			}
			if err != nil || a.State != c.state || !strings.Contains(*a.Detail, c.want) || w.run.runs["dependency-bump"] != 0 {
				t.Fatalf("%+v %v", a, err)
			}
		})
	}
	// A docs store that does not answer is waited out.
	w = bumpWorld(t, map[string]string{"go.mod": ""}, func() Change {
		c := chg(EcoGo, "go.mod", "qits.wohlben.eu/x", "", "2026.1204.1", "")
		c.Changelog = &Changelog{Repository: "down", Versions: []string{"1"}}
		return c
	}())
	w.s.Changelogs = fakeChangelogs{}
	if err := w.s.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	if w.run.runs["dependency-bump"] != 0 {
		t.Fatal("ran without its changelog")
	}
	// An unreadable change list fails the kind.
	w = bumpWorld(t, map[string]string{"go.mod": ""})
	if _, err := w.q.UpsertDependencyBump(ctx, store.UpsertDependencyBumpParams{RequestID: "r", Changes: []byte(`{"a":1}`), AskedBy: "m",
		AskedAt: clock, Opened: true}); err != nil {
		t.Fatal(err)
	}
	w.pass()
	if a := w.row(sha1Fold, "dependency-bump"); a.State != Failed || !strings.Contains(*a.Detail, "unreadable") {
		t.Fatalf("%+v", a)
	}
}

func mustRequest(t *testing.T, w *world) store.ReleaseRequest {
	t.Helper()
	r, err := w.q.GetRequest(ctx, "r")
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// --- the run, against real tools -------------------------------------------

// tryBump runs the kind's script in the fixture's worktree as the run step
// does: under set -eu, told the plan's Run, with no token, answering its
// output and exit.
func (f *fixture) tryBump(rules Rules, env ...string) ([]byte, error) {
	k, _ := KindOf("dependency-bump")
	cmd := exec.Command("bash", "-c", "set -eu\ncd \"$QITS_WORKTREE\"\n"+k.Script)
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "HOME=" + f.t.TempDir(), "QITS_WORKTREE=" + f.wt, "QITS_DOMAIN=" + domain}, env...)
	for k, v := range rules.Run {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	return cmd.CombinedOutput()
}

// runBump runs the kind's script, which must pass, then hands the publish
// step the plan's rules.
func (f *fixture) runBump(rules Rules, env ...string) string {
	f.t.Helper()
	out, err := f.tryBump(rules, env...)
	if err != nil {
		f.t.Fatalf("the bump's run failed: %v\n%s", err, out)
	}
	for k, v := range rules.Env() {
		f.env[k] = v
	}
	return string(out)
}

// published publishes and checks the commit: on the fold, changing exactly
// paths, by Java's author (CiAutomationComposer.java:752-753), with the
// service's message verbatim (the postlude's printf of subject and body,
// CiAutomationComposer.java:746-749, committed --cleanup=verbatim at :753).
func (f *fixture) published(rules Rules, paths ...string) string {
	f.t.Helper()
	if code := f.publish(); code != 0 {
		f.t.Fatalf("%d %s", code, f.stderr.String())
	}
	commit := f.pushed("dependency-bump", paths...)
	raw := f.server("cat-file", "commit", commit)
	head, msg, _ := strings.Cut(raw, "\n\n")
	if !strings.Contains(head, "\nauthor qits maintenance <maintenance@qits.local> ") || !strings.Contains(head, "\ncommitter qits maintenance <maintenance@qits.local> ") {
		f.t.Fatal(head)
	}
	if msg != strings.TrimRight(rules.Message, "\n") {
		f.t.Fatalf("%q, want %q", msg, rules.Message)
	}
	return commit
}

func (f *fixture) show(commit, p string) string {
	f.t.Helper()
	return f.server("show", commit+":"+p)
}

// A maven property bump: the property's line and no other (Java
// dependency-bump.yml bump-property.awk, the `property:` arm).
func TestBumpMavenFixture(t *testing.T) {
	pom := "<project>\n  <properties>\n    <qits-x.version>1.0</qits-x.version>\n    <other.version>1.0</other.version>\n  </properties>\n  <dependencies>\n    <dependency>\n      <groupId>eu.wohlben.qits</groupId>\n      <artifactId>qits-x</artifactId>\n      <version>${qits-x.version}</version>\n      <exclusions>\n        <exclusion>\n          <groupId>org.x</groupId>\n          <artifactId>y</artifactId>\n        </exclusion>\n      </exclusions>\n    </dependency>\n    <dependency>\n      <groupId>eu.wohlben.qits</groupId>\n      <artifactId>qits-y</artifactId>\n      <version>3</version>\n    </dependency>\n  </dependencies>\n</project>\n"
	f := newFixture(t, "dependency-bump", nil, "pom.xml", pom, "sub/pom.xml", "<project/>\n", "Dockerfile", "FROM qits/build-images/go:1 AS build\n")
	in := inputs(chg(EcoMaven, "pom.xml", "eu.wohlben.qits:qits-x", "1.0", "2.0", "property:qits-x.version"),
		chg(EcoMaven, "pom.xml", "eu.wohlben.qits:qits-y", "3", "4", "dependency:eu.wohlben.qits:qits-y"),
		chg(EcoDocker, "Dockerfile", "qits/build-images/go", "1", "2", ""))
	in.tree = []string{"pom.xml", "sub/pom.xml", "Dockerfile"}
	in.read = files(map[string]string{"pom.xml": pom, "sub/pom.xml": "<project/>\n"})
	rules, err := planBump(in, modulePrefix)
	if err != nil {
		t.Fatal(err)
	}
	f.runBump(rules)
	// What a build leaves beside the edit is not committed.
	f.write(f.wt, "target/classes/x.class", "x")
	f.write(f.wt, "sub/target/pom.xml", "<project>written by a plugin</project>\n")
	commit := f.published(rules, "Dockerfile", "pom.xml")
	want := strings.NewReplacer("<qits-x.version>1.0<", "<qits-x.version>2.0<", "<version>3<", "<version>4<").Replace(pom)
	if got := f.show(commit, "pom.xml"); got != strings.TrimRight(want, "\n") {
		t.Fatal(got)
	}
	if got := f.show(commit, "Dockerfile"); got != "FROM qits/build-images/go:2 AS build" {
		t.Fatal(got)
	}
}

// Templated registry hosts and --<flag> options on FROM (and $REG hosts on ARG)
// are stepped over and preserved intact when dependency-bump rewrites tags (qits-6134).
func TestBumpDockerTemplatedAndFlaggedFromFixture(t *testing.T) {
	df := strings.Join([]string{
		"ARG QITS_DOMAIN",
		"ARG REG",
		"ARG BASE=$REG/qits/arg-img:1 # arg comment",
		"FROM ${IMAGE:-registry.qits.wohlben.eu/qits/x:1} AS fallback",
		"FROM registry.qits.${QITS_DOMAIN}/qits/build-images/backup-runner:1",
		"FROM --platform=linux/amd64 registry.qits.${QITS_DOMAIN}/qits/x:1 AS build # keep",
		"FROM --platform=$BUILDPLATFORM ${REG}/qits/y:1",
		"FROM $REG/qits/z:1 AS run",
		"",
	}, "\n")
	f := newFixture(t, "dependency-bump", nil, "Dockerfile", df)
	in := inputs(
		chg(EcoDocker, "Dockerfile", "qits/arg-img", "1", "2", "arg:BASE"),
		chg(EcoDocker, "Dockerfile", "qits/build-images/backup-runner", "1", "2026.1231.103218", "FROM:qits/build-images/backup-runner"),
		chg(EcoDocker, "Dockerfile", "qits/x", "1", "2", "FROM:qits/x"),
		chg(EcoDocker, "Dockerfile", "qits/y", "1", "3", "FROM:qits/y"),
		chg(EcoDocker, "Dockerfile", "qits/z", "1", "4", "FROM:qits/z"),
	)
	in.tree = []string{"Dockerfile"}
	in.read = files(map[string]string{"Dockerfile": df})
	rules, err := planBump(in, modulePrefix)
	if err != nil {
		t.Fatal(err)
	}
	f.runBump(rules)
	commit := f.published(rules, "Dockerfile")
	want := strings.Join([]string{
		"ARG QITS_DOMAIN",
		"ARG REG",
		"ARG BASE=$REG/qits/arg-img:2 # arg comment",
		"FROM ${IMAGE:-registry.qits.wohlben.eu/qits/x:1} AS fallback",
		"FROM registry.qits.${QITS_DOMAIN}/qits/build-images/backup-runner:2026.1231.103218",
		"FROM --platform=linux/amd64 registry.qits.${QITS_DOMAIN}/qits/x:2 AS build # keep",
		"FROM --platform=$BUILDPLATFORM ${REG}/qits/y:3",
		"FROM $REG/qits/z:4 AS run",
	}, "\n")
	if got := f.show(commit, "Dockerfile"); got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

// The downgrade guard reads current tags on FROM lines with templated registry
// hosts and --<flag> options, and on ARG lines with $REG hosts (qits-6134).
func TestPlanBumpDowngradeGuardOnTemplatedAndFlaggedFrom(t *testing.T) {
	df := strings.Join([]string{
		"ARG BASE=$REG/qits/arg-img:2026.1231.200000",
		"FROM registry.qits.${QITS_DOMAIN}/qits/build-images/backup-runner:2026.1231.200000",
		"FROM --platform=linux/amd64 registry.qits.${QITS_DOMAIN}/qits/x:2026.1231.200000 AS build",
		"FROM ${REG}/qits/y:2026.1231.200000",
		"FROM --platform=$BUILDPLATFORM registry.qits.${QITS_DOMAIN}/qits/older:2026.1230.100000",
		"",
	}, "\n")
	in := inputs(
		chg(EcoDocker, "Dockerfile", "qits/arg-img", "2026.1230.1", "2026.1231.100000", "arg:BASE"),
		chg(EcoDocker, "Dockerfile", "qits/build-images/backup-runner", "2026.1230.1", "2026.1231.100000", "FROM:qits/build-images/backup-runner"),
		chg(EcoDocker, "Dockerfile", "qits/x", "2026.1230.1", "2026.1231.100000", "FROM:qits/x"),
		chg(EcoDocker, "Dockerfile", "qits/y", "2026.1230.1", "2026.1231.100000", "FROM:qits/y"),
		chg(EcoDocker, "Dockerfile", "qits/older", "2026.1230.100000", "2026.1231.100000", "FROM:qits/older"),
	)
	in.tree = []string{"Dockerfile"}
	in.read = files(map[string]string{"Dockerfile": df})
	rules, err := planBump(in, modulePrefix)
	if err != nil {
		t.Fatal(err)
	}
	wantSkipped := []string{
		"docker qits/arg-img -> 2026.1231.100000 (Dockerfile arg:BASE): the fold pins 2026.1231.200000, which is newer",
		"docker qits/build-images/backup-runner -> 2026.1231.100000 (Dockerfile FROM:qits/build-images/backup-runner): the fold pins 2026.1231.200000, which is newer",
		"docker qits/x -> 2026.1231.100000 (Dockerfile FROM:qits/x): the fold pins 2026.1231.200000, which is newer",
		"docker qits/y -> 2026.1231.100000 (Dockerfile FROM:qits/y): the fold pins 2026.1231.200000, which is newer",
	}
	if strings.Join(rules.Skipped, "\n") != strings.Join(wantSkipped, "\n") {
		t.Fatalf("skipped:\n%s\nwant:\n%s", strings.Join(rules.Skipped, "\n"), strings.Join(wantSkipped, "\n"))
	}
	if len(rules.Changes) != 1 || rules.Changes[0].Name != "qits/older" {
		t.Fatalf("kept changes = %+v, want only qits/older", rules.Changes)
	}
}

// A pact adopt copies the template's pin in every pom that names it, as
// the service planned (bump-pact-template.awk, bump-pact-adopt.awk).
func TestBumpPactAdoptFixture(t *testing.T) {
	root := "<project>\n  <properties>\n    <qits.c-pacts-p.version>1</qits.c-pacts-p.version>\n  </properties>\n</project>\n"
	sub := "<project>\n  <dependencies>\n    <dependency>\n      <groupId>eu.wohlben.qits</groupId>\n      <artifactId>qits-c-pacts-p</artifactId>\n      <version>${qits.c-pacts-p.version}</version>\n    </dependency>\n  </dependencies>\n</project>\n"
	f := newFixture(t, "dependency-bump", nil, "pom.xml", root, "a/pom.xml", sub, "b/pom.xml", "<project/>\n")
	in := inputs(chg(EcoMaven, "pom.xml", "eu.wohlben.qits:qits-n-pacts-p", "", "2", "pact-adopt:eu.wohlben.qits:qits-n-pacts-p"))
	in.tree = []string{"pom.xml", "a/pom.xml", "b/pom.xml"}
	in.poms = map[string]string{"pom.xml": root, "a/pom.xml": sub, "b/pom.xml": "<project/>\n"}
	in.read = files(in.poms)
	rules, err := planBump(in, modulePrefix)
	if err != nil {
		t.Fatal(err)
	}
	out := f.runBump(rules)
	if !strings.Contains(out, "adopted eu.wohlben.qits:qits-n-pacts-p at 2 in pom.xml, a/pom.xml, copying qits-c's pin") ||
		!strings.Contains(rules.Message, "- maven eu.wohlben.qits:qits-n-pacts-p adopt qits-n's pact 2, copying qits-c's (pom.xml, a/pom.xml)") {
		t.Fatalf("%s\n%s", out, rules.Message)
	}
	commit := f.published(rules, "a/pom.xml", "pom.xml")
	if got := f.show(commit, "pom.xml"); !strings.Contains(got, "<qits.n-pacts-p.version>2</qits.n-pacts-p.version>") {
		t.Fatal(got)
	}
	if got := f.show(commit, "a/pom.xml"); !strings.Contains(got, "<artifactId>qits-n-pacts-p</artifactId>\n      <version>${qits.n-pacts-p.version}</version>") {
		t.Fatal(got)
	}
}

// goProxy is a GOPROXY directory serving module at each version, a
// package x whose file says the version.
func goProxy(t *testing.T, module string, versions ...string) string {
	dir := t.TempDir()
	at := filepath.Join(dir, filepath.FromSlash(module), "@v")
	os.MkdirAll(at, 0o755)
	os.WriteFile(filepath.Join(at, "list"), []byte(strings.Join(versions, "\n")+"\n"), 0o644)
	for _, v := range versions {
		mod := "module " + module + "\n\ngo 1.22\n"
		os.WriteFile(filepath.Join(at, v+".mod"), []byte(mod), 0o644)
		os.WriteFile(filepath.Join(at, v+".info"), []byte(`{"Version":"`+v+`","Time":"2026-12-04T08:00:00Z"}`), 0o644)
		var b bytes.Buffer
		z := zip.NewWriter(&b)
		for name, content := range map[string]string{"go.mod": mod, "x.go": "package x\n\nconst V = \"" + v + "\"\n"} {
			w, _ := z.Create(module + "@" + v + "/" + name)
			w.Write([]byte(content))
		}
		z.Close()
		os.WriteFile(filepath.Join(at, v+".zip"), b.Bytes(), 0o644)
	}
	return "file://" + dir
}

// A go bump: go get and go mod tidy write go.mod and go.sum, from what the
// proxy serves, with no token (the `go` arm, qits-3116).
func TestBumpGoFixture(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Fatal("go is not on PATH; the ci-slot image has it")
	}
	module := "qits.wohlben.eu/lib"
	proxy := goProxy(t, module, "v0.20261201.1", "v0.20261204.81632")
	cache := t.TempDir()
	env := []string{"GOPROXY=" + proxy, "GONOSUMDB=qits.wohlben.eu", "GOFLAGS=-modcacherw", "GOMODCACHE=" + cache, "GOCACHE=" + t.TempDir(), "GOTOOLCHAIN=local"}
	// The fold as a repository has it: go.mod and go.sum written by go at the old version.
	seed := t.TempDir()
	os.WriteFile(filepath.Join(seed, "go.mod"), []byte("module qits.wohlben.eu/app\n\ngo 1.22\n\nrequire "+module+" v0.20261201.1\n"), 0o644)
	os.WriteFile(filepath.Join(seed, "main.go"), []byte("package main\n\nimport \"qits.wohlben.eu/lib\"\n\nfunc main() { println(x.V) }\n"), 0o644)
	tidy := exec.Command("go", "mod", "tidy")
	tidy.Dir, tidy.Env = seed, append(os.Environ(), env...)
	if out, err := tidy.CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	read := func(p string) string { b, _ := os.ReadFile(filepath.Join(seed, p)); return string(b) }
	f := newFixture(t, "dependency-bump", nil, "go.mod", read("go.mod"), "go.sum", read("go.sum"), "main.go", read("main.go"))
	in := inputs(chg(EcoGo, "go.mod", module, "v0.20261201.1", "2026.1204.81632", ""))
	in.tree = []string{"go.mod", "go.sum", "main.go"}
	in.read = files(map[string]string{"go.mod": read("go.mod")})
	rules, err := planBump(in, modulePrefix)
	if err != nil {
		t.Fatal(err)
	}
	f.runBump(rules, env...)
	f.write(f.wt, "vendor/junk.txt", "x")
	commit := f.published(rules, "go.mod", "go.sum")
	if got := f.show(commit, "go.mod"); !strings.Contains(got, "require "+module+" v0.20261204.81632") {
		t.Fatal(got)
	}
	sum := f.show(commit, "go.sum")
	if !strings.Contains(sum, module+" v0.20261204.81632 h1:") || !strings.Contains(sum, module+" v0.20261204.81632/go.mod h1:") || strings.Contains(sum, "v0.20261201.1") {
		t.Fatal(sum)
	}
	if !strings.Contains(rules.Message, "- go "+module+" v0.20261201.1 -> v0.20261204.81632 (go.mod)") {
		t.Fatal(rules.Message)
	}
}

// On a platform of another domain a bump moves the modules of the sources'
// prefix, in the plan, the run and the publish step, and refuses those of the
// platform's own domain (qits-4823). Untold, the run holds to the domain.
func TestBumpGoUnderAnotherModulePrefix(t *testing.T) {
	const other, module = "QITS_DOMAIN=other.example", "qits.wohlben.eu/lib"
	proxy := goProxy(t, module, "v0.20261201.1", "v0.20261204.81632")
	seed := t.TempDir()
	env := []string{"GOPROXY=" + proxy, "GONOSUMDB=" + modulePrefix + ",qits.other.example", "GOFLAGS=-modcacherw", "GOMODCACHE=" + t.TempDir(), "GOCACHE=" + t.TempDir(), "GOTOOLCHAIN=local"}
	os.WriteFile(filepath.Join(seed, "go.mod"), []byte("module qits.wohlben.eu/app\n\ngo 1.22\n\nrequire "+module+" v0.20261201.1\n"), 0o644)
	os.WriteFile(filepath.Join(seed, "main.go"), []byte("package main\n\nimport \"qits.wohlben.eu/lib\"\n\nfunc main() { println(x.V) }\n"), 0o644)
	tidy := exec.Command("go", "mod", "tidy")
	tidy.Dir, tidy.Env = seed, append(os.Environ(), env...)
	if out, err := tidy.CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	read := func(p string) string { b, _ := os.ReadFile(filepath.Join(seed, p)); return string(b) }
	f := newFixture(t, "dependency-bump", nil, "go.mod", read("go.mod"), "go.sum", read("go.sum"), "main.go", read("main.go"))
	in := inputs(chg(EcoGo, "go.mod", module, "v0.20261201.1", "2026.1204.81632", ""))
	in.tree = []string{"go.mod", "go.sum", "main.go"}
	in.read = files(map[string]string{"go.mod": read("go.mod")})
	if _, err := planBump(in, "qits.other.example"); err == nil || !strings.Contains(err.Error(), "own Go modules (qits.other.example/...)") {
		t.Fatalf("the plan under the domain's prefix: %v", err)
	}
	rules, err := planBump(in, modulePrefix)
	if err != nil {
		t.Fatal(err)
	}
	if out, err := f.tryBump(rules, append(env, other)...); err == nil || !strings.Contains(string(out), "own Go modules (qits.other.example/...)") {
		t.Fatalf("a run told no prefix: %v %s", err, out)
	}
	f.runBump(rules, append(env, other, "QITS_GO_MODULE_PREFIX="+modulePrefix)...)
	f.env["QITS_DOMAIN"], f.env["QITS_GO_MODULE_PREFIX"] = "other.example", modulePrefix
	commit := f.published(rules, "go.mod", "go.sum")
	if got := f.show(commit, "go.mod"); !strings.Contains(got, "require "+module+" v0.20261204.81632") {
		t.Fatal(got)
	}
}

// flakyProxy serves the GOPROXY directory of goProxy over HTTP, answering
// its first reads of qits.wohlben.eu/lib's newest .info (one per go get;
// go also asks for the parent path's) with the statuses fails names. (No subtest of a
// GOPROXY directory may name a comma: GOPROXY is a list.)
func flakyProxy(t *testing.T, proxy string, fails ...int) string {
	files := http.FileServer(http.Dir(strings.TrimPrefix(proxy, "file://")))
	var mu sync.Mutex
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/lib/@v/v0.20261204.81632.info") {
			files.ServeHTTP(w, r)
			return
		}
		mu.Lock()
		i := n
		n++
		mu.Unlock()
		if i >= len(fails) {
			files.ServeHTTP(w, r)
			return
		}
		w.WriteHeader(fails[i])
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// A go bump tries a transient GOPROXY failure again
// (a 5xx; go names a timeout or a failed connection the same way), three
// attempts in all; a 404 fails at once (qits-3757).
func TestBumpGoRetriesTheRegistry(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Fatal("go is not on PATH; the ci-slot image has it")
	}
	module := "qits.wohlben.eu/lib"
	for _, tc := range []struct {
		name    string
		fails   []int
		ok      bool
		retries int
	}{
		{"a gateway timeout", []int{504}, true, 1},
		{"two 503s", []int{503, 503}, true, 2},
		{"three 503s", []int{503, 503, 503, 503, 503, 503, 503, 503, 503, 503, 503, 503}, false, 2},
		{"404", []int{404}, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proxy := goProxy(t, module, "v0.20261201.1", "v0.20261204.81632")
			cache := t.TempDir()
			env := []string{"GOPROXY=" + proxy, "GONOSUMDB=qits.wohlben.eu", "GOFLAGS=-modcacherw", "GOMODCACHE=" + cache, "GOCACHE=" + t.TempDir(), "GOTOOLCHAIN=local"}
			seed := t.TempDir()
			os.WriteFile(filepath.Join(seed, "go.mod"), []byte("module qits.wohlben.eu/app\n\ngo 1.22\n\nrequire "+module+" v0.20261201.1\n"), 0o644)
			os.WriteFile(filepath.Join(seed, "main.go"), []byte("package main\n\nimport \"qits.wohlben.eu/lib\"\n\nfunc main() { println(x.V) }\n"), 0o644)
			tidy := exec.Command("go", "mod", "tidy")
			tidy.Dir, tidy.Env = seed, append(os.Environ(), env...)
			if out, err := tidy.CombinedOutput(); err != nil {
				t.Fatalf("%v %s", err, out)
			}
			read := func(p string) string { b, _ := os.ReadFile(filepath.Join(seed, p)); return string(b) }
			f := newFixture(t, "dependency-bump", nil, "go.mod", read("go.mod"), "go.sum", read("go.sum"), "main.go", read("main.go"))
			in := inputs(chg(EcoGo, "go.mod", module, "v0.20261201.1", "2026.1204.81632", ""))
			in.tree = []string{"go.mod", "go.sum", "main.go"}
			in.read = files(map[string]string{"go.mod": read("go.mod")})
			rules, err := planBump(in, modulePrefix)
			if err != nil {
				t.Fatal(err)
			}
			env[0] = "GOPROXY=" + flakyProxy(t, proxy, tc.fails...)
			out, err := f.tryBump(rules, env...)
			if (err == nil) != tc.ok {
				t.Fatalf("ok %v, got %v\n%s", tc.ok, err, out)
			}
			if got := strings.Count(string(out), "retrying go get "+module+"@v0.20261204.81632"); got != tc.retries {
				t.Fatalf("%d retries, want %d\n%s", got, tc.retries, out)
			}
			if tc.ok && !strings.Contains(string(mustRead(t, filepath.Join(f.wt, "go.mod"))), module+" v0.20261204.81632") {
				t.Fatal("go.mod not bumped")
			}
		})
	}
}

func mustRead(t *testing.T, p string) []byte {
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// npmRegistry serves @qits/ui at each version, as the platform's npm
// registry answers npm.
func npmRegistry(t *testing.T, versions ...string) (*httptest.Server, *int) {
	tarballs := map[string][]byte{}
	var srv *httptest.Server
	mux := http.NewServeMux()
	srv = httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	shown := len(versions)
	docs := map[string]any{}
	for _, v := range versions {
		var b bytes.Buffer
		gz := gzip.NewWriter(&b)
		tw := tar.NewWriter(gz)
		pkg := []byte(`{"name":"@qits/ui","version":"` + v + `"}`)
		tw.WriteHeader(&tar.Header{Name: "package/package.json", Mode: 0o644, Size: int64(len(pkg))})
		tw.Write(pkg)
		tw.Close()
		gz.Close()
		tarballs[v] = b.Bytes()
		sum := sha512.Sum512(b.Bytes())
		docs[v] = map[string]any{"name": "@qits/ui", "version": v, "dist": map[string]any{
			"tarball":   srv.URL + "/artifacts/npm/npm/@qits/ui/-/ui-" + v + ".tgz",
			"integrity": "sha512-" + base64.StdEncoding.EncodeToString(sum[:])}}
	}
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		switch p := r.URL.Path; {
		case p == "/artifacts/npm/npm/@qits/ui" || p == "/artifacts/npm/npm/@qits%2fui" || r.URL.RawPath == "/artifacts/npm/npm/@qits%2fui":
			seen := map[string]any{}
			for _, v := range versions[:shown] {
				seen[v] = docs[v]
			}
			json.NewEncoder(w).Encode(map[string]any{"name": "@qits/ui", "versions": seen, "dist-tags": map[string]string{"latest": versions[shown-1]}})
		case strings.HasPrefix(p, "/artifacts/npm/npm/@qits/ui/-/ui-"):
			v := strings.TrimSuffix(strings.TrimPrefix(p, "/artifacts/npm/npm/@qits/ui/-/ui-"), ".tgz")
			w.Write(tarballs[v])
		default:
			http.NotFound(w, r)
		}
	})
	return srv, &shown
}

// An npm bump: the spec keeps its shape and npm writes the lock against
// the platform's two registries (the `npm` arm, qits-731, qits-3004).
func TestBumpNpmFixture(t *testing.T) {
	realNpm(t)
	srv, shown := npmRegistry(t, "1.0.0", "1.1.0")
	*shown = 1
	env := []string{"npm_config_cache=" + t.TempDir(), "npm_config_update_notifier=false"}
	seed := t.TempDir()
	os.WriteFile(filepath.Join(seed, "package.json"), []byte("{\n  \"name\": \"app\",\n  \"version\": \"1.0.0\",\n  \"dependencies\": {\n    \"@qits/ui\": \"^1.0.0\"\n  }\n}\n"), 0o644)
	lock := exec.Command("npm", "install", "--package-lock-only", "--no-audit", "--no-fund")
	lock.Dir = seed
	lock.Env = append(append(os.Environ(), env...), "npm_config_registry="+srv.URL+"/npm/npmjs/", "npm_config_@qits:registry="+srv.URL+"/artifacts/npm/npm/")
	if out, err := lock.CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	read := func(p string) string { b, _ := os.ReadFile(filepath.Join(seed, p)); return string(b) }
	if !strings.Contains(read("package-lock.json"), "ui-1.0.0.tgz") {
		t.Fatal(read("package-lock.json"))
	}
	*shown = 2
	f := newFixture(t, "dependency-bump", nil, "web/package.json", read("package.json"), "web/package-lock.json", read("package-lock.json"))
	in := inputs(chg(EcoNpm, "web/package.json", "@qits/ui", "1.0.0", "1.1.0", ""))
	in.registry = srv.URL
	in.read = files(map[string]string{"web/package.json": read("package.json")})
	rules, err := planBump(in, modulePrefix)
	if err != nil {
		t.Fatal(err)
	}
	f.runBump(rules, env...)
	f.write(f.wt, "web/node_modules/@qits/ui/package.json", "{}")
	commit := f.published(rules, "web/package-lock.json", "web/package.json")
	if got := f.show(commit, "web/package.json"); !strings.Contains(got, `"@qits/ui": "^1.1.0"`) {
		t.Fatal(got)
	}
	if got := f.show(commit, "web/package-lock.json"); !strings.Contains(got, srv.URL+"/artifacts/npm/npm/@qits/ui/-/ui-1.1.0.tgz") || strings.Contains(got, "ui-1.0.0") {
		t.Fatal(got)
	}
}

// An npm bump through the node mirror: the public registry answers 401
// without a token, the step reads through QITS_NPM_REGISTRY_URL /
// QITS_NPM_PROXY_URL, and the committed lockfile records only the public
// origin (never the node mirror).
func TestBumpNpmThroughNodeMirrorFixture(t *testing.T) {
	realNpm(t)
	// Public registry refuses unauthenticated requests (401).
	pub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	}))
	t.Cleanup(pub.Close)
	// Node mirror serves the packument with its own rewritten tarball URLs.
	mirror, shown := npmRegistry(t, "1.0.0", "1.1.0")
	*shown = 1
	env := []string{"npm_config_cache=" + t.TempDir(), "npm_config_update_notifier=false"}
	seed := t.TempDir()
	os.WriteFile(filepath.Join(seed, "package.json"), []byte("{\n  \"name\": \"app\",\n  \"version\": \"1.0.0\",\n  \"dependencies\": {\n    \"@qits/ui\": \"1.0.0\"\n  }\n}\n"), 0o644)
	lock := exec.Command("npm", "install", "--package-lock-only", "--no-audit", "--no-fund")
	lock.Dir = seed
	lock.Env = append(append(os.Environ(), env...), "npm_config_registry="+mirror.URL+"/npm/npmjs/", "npm_config_@qits:registry="+mirror.URL+"/artifacts/npm/npm/")
	if out, err := lock.CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	seedLock := strings.ReplaceAll(string(mustRead(t, filepath.Join(seed, "package-lock.json"))), mirror.URL, pub.URL)
	*shown = 2
	f := newFixture(t, "dependency-bump", nil, "web/package.json", string(mustRead(t, filepath.Join(seed, "package.json"))), "web/package-lock.json", seedLock)
	in := inputs(chg(EcoNpm, "web/package.json", "@qits/ui", "1.0.0", "1.1.0", ""))
	in.registry = pub.URL
	in.read = files(map[string]string{"web/package.json": string(mustRead(t, filepath.Join(seed, "package.json")))})
	rules, err := planBump(in, modulePrefix)
	if err != nil {
		t.Fatal(err)
	}
	f.runBump(rules, append(env,
		"QITS_NPM_PROXY_URL="+mirror.URL+"/npm/npmjs/",
		"QITS_NPM_REGISTRY_URL="+mirror.URL+"/artifacts/npm/npm/",
	)...)
	commit := f.published(rules, "web/package-lock.json", "web/package.json")
	if got := f.show(commit, "web/package.json"); !strings.Contains(got, `"@qits/ui": "1.1.0"`) {
		t.Fatal(got)
	}
	if got := f.show(commit, "web/package-lock.json"); !strings.Contains(got, pub.URL+"/artifacts/npm/npm/@qits/ui/-/ui-1.1.0.tgz") || strings.Contains(got, mirror.URL) {
		t.Fatal(got)
	}
}

// On a platform of another domain than the sources' (qits-4826) a bump takes a
// package-lock that names the sources' registry: what it changes it writes with
// the own registry, the rest keeps its host, and the next bump takes that mixed
// lock too. Any other host is refused as before.
func TestBumpNpmTakesTheSourcesRegistry(t *testing.T) {
	realNpm(t)
	srv, _ := npmRegistry(t, "1.0.0", "1.1.0")
	const told, sources = "QITS_GO_MODULE_PREFIX=qits.sources.example", "https://registry.qits.sources.example/artifacts/npm/"
	manifest := func(v string) string {
		return `{"name": "app", "version": "1.0.0", "dependencies": {"@qits/ui": "` + v + `", "plain": "1.0.0"}}` + "\n"
	}
	lock := func(v, ui, plain string) string {
		return `{"name": "app", "version": "1.0.0", "lockfileVersion": 3, "requires": true, "packages": {"": {"name": "app", "version": "1.0.0", "dependencies": {"@qits/ui": "` + v + `", "plain": "1.0.0"}},
"node_modules/@qits/ui": {"version": "` + v + `", "resolved": "` + ui + `", "integrity": "sha512-AAAA"}, "node_modules/plain": {"version": "1.0.0", "resolved": "` + plain + `", "integrity": "sha512-AAAA"}}}` + "\n"
	}
	const ui, plain = "npm/@qits/ui/-/ui-1.0.0.tgz", "npmjs/plain/-/plain-1.0.0.tgz"
	mirror := []string{"QITS_NPM_PROXY_URL=" + srv.URL + "/mirror/npmjs/", "QITS_NPM_REGISTRY_URL=" + srv.URL + "/artifacts/npm/npm/"}
	for _, c := range []struct {
		name, lock, refused string // refused is "" for a pass
		env                 []string
	}{
		{"the sources' lock", lock("1.0.0", sources+ui, sources+plain), "", []string{told}},
		{"the sources' lock through the node mirror", lock("1.0.0", sources+ui, sources+plain), "", append([]string{told}, mirror...)},
		{"a mixed lock", lock("1.0.0", srv.URL+"/artifacts/npm/"+ui, sources+plain), "", []string{told}},
		{"untold", lock("1.0.0", sources+ui, sources+plain), "resolves packages outside", nil},
		{"npmjs", lock("1.0.0", sources+ui, "https://registry.npmjs.org/plain/-/plain-1.0.0.tgz"), "resolves packages outside", []string{told}},
		{"a longer host", lock("1.0.0", sources+ui, "https://registry.qits.sources.example.evil.org/"+plain), "resolves packages outside", []string{told}},
		{"a user part", lock("1.0.0", sources+ui, "https://registry.qits.sources.example@evil.org/"+plain), "resolves packages outside", []string{told}},
		{"a port", lock("1.0.0", sources+ui, "https://registry.qits.sources.example:8443/"+plain), "resolves packages outside", []string{told}},
		{"http", lock("1.0.0", sources+ui, "http://registry.qits.sources.example/"+plain), "resolves packages outside", []string{told}},
		{"a prefix that is no domain's", lock("1.0.0", sources+ui, sources+plain), "implausible module prefix", []string{"QITS_GO_MODULE_PREFIX=github.com"}},
		{"a prefix with a path", lock("1.0.0", sources+ui, sources+plain), "implausible module prefix", []string{told + "/x"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t, "dependency-bump", nil, "package.json", manifest("1.0.0"), "package-lock.json", c.lock)
			in := inputs(chg(EcoNpm, "package.json", "@qits/ui", "1.0.0", "1.1.0", ""))
			in.registry = srv.URL
			in.read = files(map[string]string{"package.json": manifest("1.0.0")})
			rules, err := planBump(in, modulePrefix)
			if err != nil {
				t.Fatal(err)
			}
			out, err := f.tryBump(rules, append([]string{"npm_config_cache=" + t.TempDir(), "npm_config_update_notifier=false"}, c.env...)...)
			if (err == nil) != (c.refused == "") || !strings.Contains(string(out), c.refused) {
				t.Fatalf("%v, want refusal %q:\n%s", err, c.refused, out)
			}
			if got := string(mustRead(t, filepath.Join(f.wt, "package-lock.json"))); c.refused == "" &&
				(!strings.Contains(got, `"`+srv.URL+`/artifacts/npm/npm/@qits/ui/-/ui-1.1.0.tgz"`) || !strings.Contains(got, `"`+sources+plain+`"`)) {
				t.Fatal(got)
			}
		})
	}
}

// realNpm puts npm's own npm first in PATH: a workspace's is a wrapper that
// sets the registries itself, over the test's.
func realNpm(t *testing.T) {
	t.Helper()
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if p, err := filepath.EvalSymlinks(filepath.Join(dir, "npm")); err == nil && filepath.Base(p) == "npm-cli.js" {
			bin := t.TempDir()
			if err := os.Symlink(p, filepath.Join(bin, "npm")); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			return
		}
	}
	t.Fatal("npm is not on PATH; the ci-slot image has it")
}

// A pact adopt and a property bump on the same pom.xml compose cleanly
// through both run and publish.
func TestBumpPactAdoptAndPropertyTogetherFixture(t *testing.T) {
	root := "<project>\n  <properties>\n    <qits.c-pacts-p.version>1</qits.c-pacts-p.version>\n    <qits.other.version>10</qits.other.version>\n  </properties>\n  <dependencies>\n" +
		"    <dependency>\n      <groupId>eu.wohlben.qits</groupId>\n      <artifactId>qits-c-pacts-p</artifactId>\n      <version>${qits.c-pacts-p.version}</version>\n    </dependency>\n" +
		"    <dependency>\n      <groupId>eu.wohlben.qits</groupId>\n      <artifactId>qits-other</artifactId>\n      <version>${qits.other.version}</version>\n    </dependency>\n" +
		"  </dependencies>\n</project>\n"
	f := newFixture(t, "dependency-bump", nil, "pom.xml", root)
	in := inputs(
		chg(EcoMaven, "pom.xml", "eu.wohlben.qits:qits-other", "10", "11", "property:qits.other.version"),
		chg(EcoMaven, "pom.xml", "eu.wohlben.qits:qits-n-pacts-p", "", "2", "pact-adopt:eu.wohlben.qits:qits-n-pacts-p"),
	)
	in.tree = []string{"pom.xml"}
	in.poms = map[string]string{"pom.xml": root}
	in.read = files(in.poms)
	rules, err := planBump(in, modulePrefix)
	if err != nil {
		t.Fatal(err)
	}
	f.runBump(rules)
	commit := f.published(rules, "pom.xml")
	got := f.show(commit, "pom.xml")
	if !strings.Contains(got, "<qits.other.version>11</qits.other.version>") ||
		!strings.Contains(got, "<qits.n-pacts-p.version>2</qits.n-pacts-p.version>") ||
		!strings.Contains(got, "<artifactId>qits-n-pacts-p</artifactId>\n      <version>${qits.n-pacts-p.version}</version>") {
		t.Fatalf("unexpected pom:\n%s", got)
	}
}

// A gitlink bump: the run edits nothing, the publish step writes the
// gitlink the service resolved, as a 160000 entry.
func TestBumpGitlinkFixture(t *testing.T) {
	f := newFixture(t, "dependency-bump", nil, ".gitmodules", "[submodule \"b\"]\n\tpath = b\n\turl = ../qits-b.git\n")
	sha := strings.Repeat("ab", 20)
	in := inputs(chg(EcoGitlink, "b", "qits-b", "", "1", ""))
	in.tags = func(string, string) (string, error) { return sha, nil }
	rules, err := planBump(in, modulePrefix)
	if err != nil {
		t.Fatal(err)
	}
	if out := f.runBump(rules); !strings.Contains(out, "no manifest to edit") {
		t.Fatal(out)
	}
	commit := f.published(rules, "b")
	if got := f.server("ls-tree", commit, "b"); got != "160000 commit "+sha+"\tb" {
		t.Fatal(got)
	}
}

// The run refuses what the service would: a third-party coordinate or a
// registry origin that is not one, even if it reached the run.
func TestBumpRunRefuses(t *testing.T) {
	f := newFixture(t, "dependency-bump", nil, "go.mod", "module x\n")
	k, _ := KindOf("dependency-bump")
	for _, c := range []struct {
		env  map[string]string
		want string
	}{
		{map[string]string{EnvBumpRegistry: "file:///etc"}, "implausible registry origin"},
		{map[string]string{EnvBumpRegistry: "https://r/x?y"}, "implausible registry origin"},
		{map[string]string{EnvBumpRegistry: "https://r",
			EnvBumpChanges: `[{"ecosystem":"go","manifestPath":"go.mod","name":"github.com/x/y","to":"v0.20261204.1"}]`}, "only the platform's own Go modules"},
		{map[string]string{EnvBumpRegistry: "https://r", EnvBumpChanges: `{}`}, "not a non-empty array"},
	} {
		cmd := exec.Command("bash", "-c", "set -eu\ncd \"$QITS_WORKTREE\"\n"+k.Script)
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "QITS_WORKTREE=" + f.wt, "QITS_DOMAIN=" + domain, "GOPROXY=off"}
		for key, v := range c.env {
			cmd.Env = append(cmd.Env, key+"="+v)
		}
		if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), c.want) {
			t.Errorf("%v: %v %s", c.env, err, out)
		}
	}
}

// A bump never downgrades a pin (qits-3930): a change whose pin the fold
// already carries at a newer version, as a ticket branch may have moved it,
// is skipped and named; the others go ahead. A pin the guard cannot read or
// compare is bumped as before.
func TestPlanBumpSkipsANewerPinOnTheFold(t *testing.T) {
	image := "qits/qits-release"
	// The near-miss of 2026-12-14: ticket/qits-3888 pinned 2026.1214.4808 on
	// the fold, main's bump planned 2026.1213.224315.
	arg := chg(EcoDocker, "Dockerfile", image, "2026.1213.1", "2026.1213.224315", "arg:QITS_RELEASE_IMAGE")
	arg.Changelog = &Changelog{Repository: "qits-release-service", Versions: []string{"2026.1213.224315"}}
	from := chg(EcoDocker, "build.Dockerfile", "qits/go", "2026.1201.1", "2026.1213.5", "")
	property := chg(EcoMaven, "pom.xml", "eu.wohlben.qits:qits-x", "1.0", "1.9", "property:qits-x.version")
	dependency := chg(EcoMaven, "a/pom.xml", "eu.wohlben.qits:qits-y", "3.0", "3.1", "dependency:eu.wohlben.qits:qits-y")
	gomod := chg(EcoGo, "go.mod", "qits.wohlben.eu/x", "v0.20261201.1", "2026.1213.224315", "")
	npm := chg(EcoNpm, "web/package.json", "@qits/ui", "1.0.0", "1.1.0", "")
	link := chg(EcoGitlink, "components/b", "qits-b", "", "2026.1213.1", "")
	// Older on the fold, or not comparable: bumped as before.
	older := chg(EcoDocker, "old.Dockerfile", image, "", "2026.1213.224315", "")
	odd := chg(EcoDocker, "odd.Dockerfile", image, "", "2026.1213.224315", "")
	in := inputs(arg, from, property, dependency, gomod, npm, link, older, odd)
	in.tree = []string{"Dockerfile", "build.Dockerfile", "old.Dockerfile", "odd.Dockerfile", "pom.xml", "a/pom.xml", "go.mod", "web/package.json"}
	in.read = files(map[string]string{
		"Dockerfile":       "ARG QITS_RELEASE_IMAGE=registry.qits.${QITS_DOMAIN}/qits/qits-release:2026.1214.4808\nFROM ${QITS_RELEASE_IMAGE}\n",
		"build.Dockerfile": "FROM qits/go:2026.1213.10@sha256:abc AS build\n",
		"old.Dockerfile":   "FROM qits/qits-release:2026.1213.1\n",
		"odd.Dockerfile":   "FROM qits/qits-release:latest\n",
		"pom.xml":          strings.Replace(usesPom("qits-x.version", "eu.wohlben.qits:qits-x"), ">1.0<", ">1.10<", 1),
		"a/pom.xml": "<project>\n  <dependencies>\n    <dependency>\n      <groupId>eu.wohlben.qits</groupId>\n      <artifactId>qits-y</artifactId>\n" +
			"      <version>3.2</version>\n    </dependency>\n  </dependencies>\n</project>\n",
		"go.mod":           "module m\n\nrequire qits.wohlben.eu/x v0.20261214.4808\n",
		"web/package.json": `{"dependencies":{"@qits/ui":"^1.2.0"}}`,
	})
	in.tags = func(string, string) (string, error) { return strings.Repeat("b", 40), nil }
	in.linked = func(p, sibling string) (string, error) {
		if p == "components/b" && sibling == "qits-b" {
			return "2026.1214.2", nil
		}
		return "", nil
	}
	rules, err := planBump(in, modulePrefix)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"docker qits/qits-release -> 2026.1213.224315 (Dockerfile arg:QITS_RELEASE_IMAGE): the fold pins 2026.1214.4808, which is newer",
		"docker qits/go -> 2026.1213.5 (build.Dockerfile): the fold pins 2026.1213.10, which is newer",
		"maven eu.wohlben.qits:qits-x -> 1.9 (pom.xml property:qits-x.version): the fold pins 1.10, which is newer",
		"maven eu.wohlben.qits:qits-y -> 3.1 (a/pom.xml dependency:eu.wohlben.qits:qits-y): the fold pins 3.2, which is newer",
		"go qits.wohlben.eu/x -> 2026.1213.224315 (go.mod): the fold pins v0.20261214.4808, which is newer",
		"npm @qits/ui -> 1.1.0 (web/package.json): the fold pins 1.2.0, which is newer",
		"gitlink qits-b -> 2026.1213.1 (components/b): the fold pins 2026.1214.2, which is newer",
	}
	if strings.Join(rules.Skipped, "\n") != strings.Join(want, "\n") {
		t.Fatalf("%q", rules.Skipped)
	}
	if d := rules.SkippedDetail(); !strings.HasPrefix(d, "skipped 7 edit(s) that would downgrade a pin: docker qits/qits-release -> 2026.1213.224315") {
		t.Fatal(d)
	}
	// The other edits go ahead: the run, the publish step and the message
	// take only them, and no skipped change's changelog.
	if len(rules.Changes) != 2 || rules.Changes[0].ManifestPath != "old.Dockerfile" || rules.Changes[1].ManifestPath != "odd.Dockerfile" ||
		len(rules.Gitlinks) != 0 || strings.Join(rules.Paths, " ") != "odd.Dockerfile old.Dockerfile" {
		t.Fatalf("%+v", rules)
	}
	if rules.Message != "bump(qits-12): 2 dependencies\n\n- docker qits/qits-release  -> 2026.1213.224315 (old.Dockerfile)\n"+
		"- docker qits/qits-release  -> 2026.1213.224315 (odd.Dockerfile)\n" {
		t.Fatalf("%q", rules.Message)
	}
	var run []Change
	if err := json.Unmarshal([]byte(rules.Run[EnvBumpChanges]), &run); err != nil || len(run) != 2 {
		t.Fatal(rules.Run[EnvBumpChanges], err)
	}
	// A pin the fold does not carry is bumped as before.
	arg.Changelog = nil
	only, err := planBump(inputs(arg), modulePrefix)
	if err != nil || len(only.Skipped) != 0 || only.Message == "" {
		t.Fatal("an unreadable pin is bumped as before", only, err)
	}
	// Every change skipped: nothing to run, no message, every skip named.
	in = inputs(arg)
	in.read = files(map[string]string{"Dockerfile": "ARG QITS_RELEASE_IMAGE=qits/qits-release:2026.1214.4808\n"})
	if none, err := planBump(in, modulePrefix); err != nil || len(none.Skipped) != 1 || none.Message != "" || len(none.Changes) != 0 {
		t.Fatal(none, err)
	}
	// A skip never lets a refused change through, and a githost that does
	// not answer is waited on rather than guessed past.
	in = inputs(arg, chg(EcoDocker, "Dockerfile", "library/alpine", "", "2", ""))
	in.read = files(map[string]string{"Dockerfile": "ARG QITS_RELEASE_IMAGE=qits/qits-release:2026.1214.4808\n"})
	if _, err := planBump(in, modulePrefix); err == nil || !strings.Contains(err.Error(), "only the platform's own images") {
		t.Fatal(err)
	}
	in = inputs(arg)
	in.read = func(string) ([]byte, error) { return nil, errors.New("githost down") }
	if _, err := planBump(in, modulePrefix); err == nil || !strings.Contains(err.Error(), "githost down") {
		t.Fatal(err)
	}
	for _, c := range []struct {
		current, to string
		want        bool
	}{
		{"2026.1214.4808", "2026.1213.224315", true}, {"2026.1213.224315", "2026.1214.4808", false}, {"2026.1214.4808", "2026.1214.4808", false},
		{"v0.20261214.4808", "v0.20261213.224315", true}, {"1.10", "1.9", true}, {"latest", "1", false}, {"2.0-SNAPSHOT", "1.0", false},
		{"v0.0.0-20261214-abc", "v0.20261213.1", false},
	} {
		if got := newer(c.current, c.to); got != c.want {
			t.Errorf("newer(%s, %s) = %v", c.current, c.to, got)
		}
	}
}

// The service reads the fold's gitlink and the sibling's tag at it, and says
// what it skipped in the kind's detail: running with the rest, or fresh when
// nothing is left.
func TestTheServiceSkipsANewerPin(t *testing.T) {
	newerArg := "ARG QITS_RELEASE_IMAGE=registry.qits.${QITS_DOMAIN}/qits/qits-release:2026.1214.4808\nFROM ${QITS_RELEASE_IMAGE}\n"
	arg := chg(EcoDocker, "Dockerfile", "qits/qits-release", "", "2026.1213.224315", "arg:QITS_RELEASE_IMAGE")
	w := bumpWorld(t, map[string]string{"Dockerfile": newerArg}, arg)
	w.pass()
	a := w.row(sha1Fold, "dependency-bump")
	if a.State != Fresh || w.run.runs["dependency-bump"] != 0 || !strings.Contains(*a.Detail, "unchanged at fold") ||
		!strings.Contains(*a.Detail, "skipped 1 edit(s) that would downgrade a pin: docker qits/qits-release -> 2026.1213.224315 (Dockerfile arg:QITS_RELEASE_IMAGE): the fold pins 2026.1214.4808") {
		t.Fatalf("%+v %s", a, *a.Detail)
	}
	gitmodules := "[submodule \"qits-b\"]\n\tpath = b\n\turl = ../qits-b.git\n"
	link := chg(EcoGitlink, "b", "qits-b", "", "1", "")
	w = bumpWorld(t, map[string]string{"Dockerfile": newerArg, ".gitmodules": gitmodules}, arg, link)
	w.gh.links[sha1Fold] = map[string]string{"b": strings.Repeat("0", 40)}
	w.gh.repos = []githost.Repository{{ID: "b", Name: ptr("qits-b")}}
	w.gh.tags["b"] = []githost.Tag{{Name: "0", CommitSha: strings.Repeat("0", 40)}, {Name: "1", CommitSha: strings.Repeat("1", 40)}}
	w.pass()
	a = w.row(sha1Fold, "dependency-bump")
	if a.State != Running || w.run.runs["dependency-bump"] != 1 || !strings.HasPrefix(*a.Detail, "its steps run; skipped 1 edit(s)") {
		t.Fatalf("%+v %s", a, *a.Detail)
	}
	rules, err := w.s.Rules(ctx, mustRequest(t, w), a)
	if err != nil || rules.Gitlinks["b"] != strings.Repeat("1", 40) || len(rules.Skipped) != 1 {
		t.Fatalf("%+v %v", rules, err)
	}
	// The gitlink already at a newer release is skipped too.
	w.gh.tags["b"] = []githost.Tag{{Name: "2", CommitSha: strings.Repeat("0", 40)}, {Name: "1", CommitSha: strings.Repeat("1", 40)}}
	if rules, err := w.s.Rules(ctx, mustRequest(t, w), a); err != nil || len(rules.Skipped) != 2 || rules.Message != "" {
		t.Fatalf("%+v %v", rules, err)
	}
}

// releaseArg moves the qits-release image olderArg pins to to.
func releaseArg(to string) Change {
	return chg(EcoDocker, "Dockerfile", "qits/qits-release", "", to, "arg:QITS_RELEASE_IMAGE")
}

const olderArg = "ARG QITS_RELEASE_IMAGE=registry.qits.${QITS_DOMAIN}/qits/qits-release:2026.1214.1\nFROM ${QITS_RELEASE_IMAGE}\n"

// ask replaces the request's ask, as a newer ask of qits-maintenance does.
func (w *world) ask(changes ...Change) {
	w.t.Helper()
	raw, _ := json.Marshal(changes)
	if _, err := w.q.UpsertDependencyBump(ctx, store.UpsertDependencyBumpParams{RequestID: "r", Changes: raw, AskedBy: "m",
		AskedAt: clock, Opened: true}); err != nil {
		w.t.Fatal(err)
	}
}

// A late release (qits-3933): the fold was decided with one ask, and a
// newer one replaced it before the bump started. The run is told the newer
// list, the row keeps it, and the commit it proves is the newer one's.
func TestTheBumpRunsTheNewestAsk(t *testing.T) {
	w := bumpWorld(t, map[string]string{"Dockerfile": olderArg}, releaseArg("2026.1214.132217"))
	if err := w.s.decide(ctx, mustRequest(t, w)); err != nil {
		t.Fatal(err)
	}
	if a := w.row(sha1Fold, "dependency-bump"); a.State != Requested || !strings.Contains(string(a.Changes), "2026.1214.132217") {
		t.Fatalf("%+v", a)
	}
	w.ask(releaseArg("2026.1214.144512"))
	w.pass()
	a := w.row(sha1Fold, "dependency-bump")
	if a.State != Running || !strings.Contains(string(a.Changes), "2026.1214.144512") || strings.Contains(string(a.Changes), "132217") {
		t.Fatalf("%+v", a)
	}
	rules, err := w.s.Rules(ctx, mustRequest(t, w), a)
	if err != nil {
		t.Fatal(err)
	}
	if run := rules.Run[EnvBumpChanges]; !strings.Contains(run, `"to":"2026.1214.144512"`) || strings.Contains(run, "132217") {
		t.Fatal(run)
	}
	if !strings.Contains(rules.Message, "2026.1214.144512") || strings.Contains(rules.Message, "132217") {
		t.Fatal(rules.Message)
	}
	commit := strings.Repeat("c", 40)
	w.pushed("dependency-bump", commit, sha1Fold, "Dockerfile")
	w.run.outcomes["dependency-bump"] = Outcome{Done: true, Summary: &Summary{Kind: "dependency-bump", Commit: &commit, Paths: []string{"Dockerfile"}}}
	w.pass()
	if a := w.row(sha1Fold, "dependency-bump"); a.State != Committed || *a.ResultSha != commit || !strings.Contains(string(a.Changes), "2026.1214.144512") {
		t.Fatalf("%+v %s", a, *a.Detail)
	}
}

// A bump carried FRESH from the last fold runs again when the request's ask
// is no longer the list it ran with; the same list still carries.
func TestANewerAskIsNotCarried(t *testing.T) {
	for _, c := range []struct {
		name    string
		reask   Change
		carried bool
	}{
		{"a newer list", releaseArg("2026.1214.144512"), false},
		{"the same list", releaseArg("2026.1214.132217"), true},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := bumpWorld(t, map[string]string{"Dockerfile": olderArg}, releaseArg("2026.1214.132217"))
			w.pass()
			w.run.outcomes["dependency-bump"] = Outcome{Done: true, Summary: &Summary{Kind: "dependency-bump", Paths: []string{}}}
			w.pass()
			if a := w.row(sha1Fold, "dependency-bump"); a.State != Fresh {
				t.Fatalf("%+v", a)
			}
			w.ask(c.reask)
			w.fold(sha2Fold, map[string]string{"Dockerfile": olderArg}, "src/A.java")
			a := w.row(sha2Fold, "dependency-bump")
			if c.carried {
				if a.State != Fresh || !strings.Contains(*a.Detail, "carried from fold") || w.run.runs["dependency-bump"] != 1 {
					t.Fatalf("%+v %s", a, *a.Detail)
				}
				return
			}
			if a.State != Running || w.run.runs["dependency-bump"] != 2 || !strings.Contains(string(a.Changes), "2026.1214.144512") {
				t.Fatalf("%+v %s", a, *a.Detail)
			}
		})
	}
}

// bumpFolds folds the bump's output once per step, a step asking first
// for the qits-release image at its version when it names one, and answers
// the bump's state at each fold (qits-3938).
func bumpFolds(t *testing.T, steps ...string) []string {
	w := bumpWorld(t, map[string]string{"Dockerfile": olderArg}, releaseArg("2026.1214.100000"))
	w.pass()
	prev := sha1Fold
	var got []string
	for i, v := range steps {
		if v != "" {
			w.ask(releaseArg(v))
		}
		sha := strings.Repeat(fmt.Sprint(i+2), 40)
		w.foldOutput(prev, "dependency-bump", sha, map[string]string{"Dockerfile": olderArg}, "Dockerfile")
		if f, err := w.q.GetAutomationFold(ctx, store.GetAutomationFoldParams{RequestID: "r", Sha: sha}); err != nil || !f.AutomationOnly {
			t.Fatalf("fold %d: %+v %v", i+1, f, err)
		}
		got = append(got, w.row(sha, "dependency-bump").State)
		prev = sha
	}
	return got
}

// qbuio-rr-53 (qits-3938): qits-release released four times, each release
// asked again and each bump moved the pin once more. Output that changes
// because the ask changed is no output that does not settle.
func TestReasksDoNotTripTheBreaker(t *testing.T) {
	got := bumpFolds(t, "2026.1214.110000", "2026.1214.120000", "2026.1214.130000", "2026.1214.140000")
	if !slices.Equal(got, []string{Running, Running, Running, Running}) {
		t.Fatal(got)
	}
}

// Output that keeps changing under one ask still stops at the third fold.
func TestUnsettledOutputUnderOneAskTripsTheBreaker(t *testing.T) {
	got := bumpFolds(t, "", "", "")
	if !slices.Equal(got, []string{Running, Running, Failed}) {
		t.Fatal(got)
	}
}

// A newer ask after two unsettled folds starts the count again at the fold
// that takes in its first commit, and stops at its third. The fold the ask
// came at took in the older list's commit, so it is none of the three
// (qits-4721).
func TestAReaskResetsTheStreak(t *testing.T) {
	got := bumpFolds(t, "", "", "2026.1214.110000", "", "", "")
	if !slices.Equal(got, []string{Running, Running, Running, Running, Running, Failed}) {
		t.Fatal(got)
	}
}

// agentsPom is qits-agents-service's root pom after qits-3398: it pins the Go
// service's golden masters and no longer the retired Java service's.
const agentsPom = `<project>
  <groupId>eu.wohlben.qits</groupId>
  <properties>
    <qits.projects-goservice-golden-masters.version>2026.1216.163203</qits.projects-goservice-golden-masters.version>
    <qits.system-golden-masters.version>2026.1211.114629</qits.system-golden-masters.version>
  </properties>
  <dependencyManagement>
    <dependencies>
      <dependency>
        <groupId>${project.groupId}</groupId>
        <artifactId>qits-projects-goservice-golden-masters</artifactId>
        <version>${qits.projects-goservice-golden-masters.version}</version>
      </dependency>
      <dependency>
        <groupId>${project.groupId}</groupId>
        <artifactId>qits-system-golden-masters</artifactId>
        <version>${qits.system-golden-masters.version}</version>
      </dependency>
    </dependencies>
  </dependencyManagement>
</project>
`

// The case of qits-4033: qits-maintenance plans from main and asks to move
// ${qits.projects-golden-masters.version}, which the fold dropped. That one
// change is skipped and named; the others go ahead.
func TestPlanBumpSkipsAPinTheFoldDropped(t *testing.T) {
	gone := chg(EcoMaven, "pom.xml", "eu.wohlben.qits:qits-projects-golden-masters", "2026.1209.200940", "2026.1216.140923",
		"property:qits.projects-golden-masters.version")
	system := chg(EcoMaven, "pom.xml", "eu.wohlben.qits:qits-system-golden-masters", "2026.1211.114629", "2026.1216.212008",
		"property:qits.system-golden-masters.version")
	literal := chg(EcoMaven, "service/pom.xml", "eu.wohlben.qits:qits-z", "1.0", "1.1", "dependency:eu.wohlben.qits:qits-z")
	npm := chg(EcoNpm, "web/package.json", "@qits/projects-golden-masters", "1.0.0", "1.1.0", "")
	npmGone := chg(EcoNpm, "old/package.json", "@qits/ui", "1.0.0", "1.1.0", "")
	gomod := chg(EcoGo, "go.mod", "qits.wohlben.eu/qits-projects-golden-masters", "v0.20261209.1", "v0.20261216.140923", "")
	in := inputs(gone, system, literal, npm, npmGone, gomod)
	in.tree = []string{"pom.xml", "service/pom.xml", "web/package.json", "go.mod"}
	in.read = files(map[string]string{
		"pom.xml": agentsPom,
		"service/pom.xml": "<project>\n  <dependencies>\n    <dependency>\n      <groupId>eu.wohlben.qits</groupId>\n" +
			"      <artifactId>qits-projects-goservice-golden-masters</artifactId>\n    </dependency>\n  </dependencies>\n</project>\n",
		"web/package.json": `{"devDependencies":{"@qits/projects-goservice-golden-masters":"2026.1216.163203"}}`,
		"go.mod":           "module m\n\nrequire qits.wohlben.eu/qits-projects-goservice-golden-masters v0.20261216.163203\n",
	})
	rules, err := planBump(in, modulePrefix)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"maven eu.wohlben.qits:qits-projects-golden-masters -> 2026.1216.140923 (pom.xml property:qits.projects-golden-masters.version): the fold no longer pins it",
		"maven eu.wohlben.qits:qits-z -> 1.1 (service/pom.xml dependency:eu.wohlben.qits:qits-z): the fold no longer pins it",
		"npm @qits/projects-golden-masters -> 1.1.0 (web/package.json): the fold no longer pins it",
		"npm @qits/ui -> 1.1.0 (old/package.json): the fold no longer pins it",
		"go qits.wohlben.eu/qits-projects-golden-masters -> v0.20261216.140923 (go.mod): the fold no longer pins it",
	}
	if strings.Join(rules.Dropped, "\n") != strings.Join(want, "\n") || len(rules.Skipped) != 0 {
		t.Fatalf("%q %q", rules.Dropped, rules.Skipped)
	}
	if d := rules.SkippedDetail(); !strings.HasPrefix(d, "skipped 5 edit(s) of a pin the fold no longer carries: maven eu.wohlben.qits:qits-projects-golden-masters") {
		t.Fatal(d)
	}
	if len(rules.Changes) != 1 || rules.Changes[0].Name != system.Name || strings.Join(rules.Paths, " ") != "pom.xml" ||
		!strings.HasPrefix(rules.Message, "bump(qits-12): 1 dependencies\n") {
		t.Fatalf("%+v", rules)
	}

	// A pin the fold still names in any form is not dropped: the edit's own
	// planning decides it, and refuses as before.
	for name, pom := range map[string]string{
		"defined, not used": "<project>\n  <properties>\n    <qits.projects-golden-masters.version>1</qits.projects-golden-masters.version>\n  </properties>\n</project>\n",
		"used, not defined": "<project>\n  <dependencies>\n    <dependency>\n      <groupId>eu.wohlben.qits</groupId>\n" +
			"      <artifactId>qits-projects-golden-masters</artifactId>\n      <version>2026.1209.200940</version>\n    </dependency>\n  </dependencies>\n</project>\n",
		"not a pom it reads": "<project><!DOCTYPE x></project>",
	} {
		in := inputs(gone)
		in.tree = []string{"pom.xml"}
		in.read = files(map[string]string{"pom.xml": pom})
		if rules, err := planBump(in, modulePrefix); err == nil || len(rules.Dropped) != 0 {
			t.Errorf("%s: %+v %v", name, rules, err)
		}
	}
	// A package the manifest still names, an alias included, is not dropped.
	in = inputs(npm)
	in.tree = []string{"web/package.json"}
	in.read = files(map[string]string{"web/package.json": `{"dependencies":{"x":"npm:@qits/projects-golden-masters@1.0.0"}}`})
	if rules, err := planBump(in, modulePrefix); err == nil || len(rules.Dropped) != 0 {
		t.Fatalf("%+v %v", rules, err)
	}
	// A githost that does not answer is waited on, not taken for a drop.
	in = inputs(gone)
	in.tree = []string{"pom.xml"}
	in.read = func(string) ([]byte, error) { return nil, errors.New("githost down") }
	if _, err := planBump(in, modulePrefix); err == nil || !strings.Contains(err.Error(), "githost down") {
		t.Fatal(err)
	}
}

// The service says the dropped pin in the kind's detail, and with nothing
// left to move the bump is fresh rather than failed.
func TestTheServiceSkipsADroppedPin(t *testing.T) {
	gone := chg(EcoMaven, "pom.xml", "eu.wohlben.qits:qits-projects-golden-masters", "2026.1209.200940", "2026.1216.140923",
		"property:qits.projects-golden-masters.version")
	w := bumpWorld(t, map[string]string{"pom.xml": agentsPom}, gone)
	w.pass()
	a := w.row(sha1Fold, "dependency-bump")
	if a.State != Fresh || w.run.runs["dependency-bump"] != 0 || !strings.Contains(*a.Detail, "unchanged at fold") ||
		!strings.Contains(*a.Detail, "skipped 1 edit(s) of a pin the fold no longer carries: maven eu.wohlben.qits:qits-projects-golden-masters") {
		t.Fatalf("%+v %s", a, *a.Detail)
	}
}

// reask stores a newer ask and owes the bump at the request's fold a run
// with it, as requests.Service.reask does for a bump that ran there
// (qits-3933): its row is rewritten to the newer list.
func (w *world) reask(at string, changes ...Change) {
	w.t.Helper()
	w.ask(changes...)
	raw, _ := json.Marshal(changes)
	row := w.row(at, "dependency-bump")
	if _, err := w.q.CountBumpRestart(ctx, "r"); err != nil {
		w.t.Fatal(err)
	}
	if _, err := w.q.RequestBumpAgain(ctx, store.RequestBumpAgainParams{ID: row.ID, Was: row.State, Changes: raw, At: time.Now(),
		Detail: "owed a run at this fold: m asked for newer versions"}); err != nil {
		w.t.Fatal(err)
	}
}

// commits answers kind's run as one commit on the fold at, changing paths.
func (w *world) commits(kind, at, commit string, paths ...string) {
	w.t.Helper()
	w.pushed(kind, commit, at, paths...)
	w.run.outcomes[kind] = Outcome{Done: true, Summary: &Summary{Kind: kind, Commit: &commit, Paths: paths}}
	w.pass()
	if a := w.row(at, kind); a.State != Committed {
		w.t.Fatalf("%s at %s: %+v %s", kind, short(at), a, *a.Detail)
	}
	delete(w.run.outcomes, kind)
}

// landing is an npm frontend with pinned golden masters, as
// qits-landing-app: the bump and golden-recordings-npm apply.
func landing(workspaces, release string) map[string]string {
	return map[string]string{
		"package.json":      fmt.Sprintf(`{"dependencies":{"@qits/workspaces-golden-masters":%q,"@qits/release-golden-masters":%q}}`, workspaces, release),
		"package-lock.json": "{}",
		"pacts/qits-landing-app_qits-workspaces-goservice.json": "{}",
		".config/qits/release.yml":                              "archetype: frontend\ncontracts:\n  pacts:\n    qits-workspaces-goservice: {}\n",
	}
}

// qlana-rr-69 (qits-4154): the bump committed list 1 (1fdac), qits-maintenance
// asked again while the request was at 1fdac and the bump there committed list
// 2 (89eed), and golden-recordings-npm re-recorded (95b6a). The ask rewrote
// 1fdac's bump row, so the breaker read 1fdac as a fold of list 2 and failed
// golden-recordings-npm at 95b6a, the third fold, where it also ran again on
// its own pacts. 1fdac was decided under list 1: list 2's streak is two
// folds, and the recordings carry from their own commit.
func TestAReaskAfterTheFoldWasDecidedRestartsTheCount(t *testing.T) {
	ws := func(to string) Change {
		return chg(EcoNpm, "package.json", "@qits/workspaces-golden-masters", "1.0.0", to, "")
	}
	rel := chg(EcoNpm, "package.json", "@qits/release-golden-masters", "1.0.0", "1.1.0", "")
	w := bumpWorld(t, landing("1.0.0", "1.0.0"), ws("1.1.0"))
	w.pass()
	if got := w.states(sha1Fold); got["dependency-bump"] != Running || got["golden-recordings-npm"] != Waiting {
		t.Fatalf("%v", got)
	}
	bumpPaths := []string{"package-lock.json", "package.json"}
	fdac, eed, b6a := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("e", 40)

	// List 1's commit.
	w.commits("dependency-bump", sha1Fold, fdac, bumpPaths...)
	w.foldOutput(sha1Fold, "dependency-bump", fdac, landing("1.1.0", "1.0.0"), bumpPaths...)
	if got := w.states(fdac); got["dependency-bump"] != Fresh || got["golden-recordings-npm"] != Running {
		t.Fatalf("1fdac: %v", got)
	}
	// List 2, asked while the request is at 1fdac: its bump row is rewritten.
	list2 := []Change{ws("1.1.0"), rel}
	w.reask(fdac, list2...)
	w.pass()
	if a := w.row(fdac, "dependency-bump"); a.State != Running || !strings.Contains(string(a.Changes), "release-golden-masters") {
		t.Fatalf("%+v %s", a, *a.Detail)
	}
	w.commits("dependency-bump", fdac, eed, bumpPaths...)
	w.foldOutput(fdac, "dependency-bump", eed, landing("1.1.0", "1.1.0"), bumpPaths...)
	if got := w.states(eed); got["dependency-bump"] != Fresh || got["golden-recordings-npm"] != Running {
		t.Fatalf("89eed: %v", got)
	}
	// The recordings' own commit.
	runs := w.run.runs["golden-recordings-npm"]
	pact := "pacts/qits-landing-app_qits-workspaces-goservice.json"
	w.commits("golden-recordings-npm", eed, b6a, pact)
	w.foldOutput(eed, "golden-recordings-npm", b6a, landing("1.1.0", "1.1.0"), pact)
	got := w.states(b6a)
	if got["dependency-bump"] != Fresh || got["golden-recordings-npm"] != Fresh || w.run.runs["golden-recordings-npm"] != runs {
		t.Fatalf("95b6a: %v, %d runs", got, w.run.runs["golden-recordings-npm"])
	}
	if d := *w.row(b6a, "golden-recordings-npm").Detail; !strings.Contains(d, "carried from fold "+short(eed)+", where it was COMMITTED") {
		t.Fatal(d)
	}
	// Each fold kept the list it was decided under.
	list1, _ := json.Marshal([]Change{ws("1.1.0")})
	raw2, _ := json.Marshal(list2)
	for sha, want := range map[string][]byte{fdac: list1, eed: raw2, b6a: raw2} {
		f, err := w.q.GetAutomationFold(ctx, store.GetAutomationFoldParams{RequestID: "r", Sha: sha})
		if err != nil || !f.AutomationOnly || !SameChanges(f.Ask, want) {
			t.Fatalf("%s: %+v %s %v", short(sha), f, f.Ask, err)
		}
	}
}

// A kind's own commit is no input of it, but the other paths the fold took
// in still are: golden-recordings-npm runs again when a source's test came in
// with its pacts.
func TestOwnOutputIsNoInputButOtherOutputIs(t *testing.T) {
	w := bumpWorld(t, landing("1.0.0", "1.0.0"), chg(EcoNpm, "package.json", "@qits/workspaces-golden-masters", "1.0.0", "1.1.0", ""))
	w.pass()
	w.run.outcomes["dependency-bump"] = Outcome{Done: true, Summary: &Summary{Kind: "dependency-bump", Paths: []string{}}}
	w.pass()
	w.pass()
	if got := w.states(sha1Fold); got["dependency-bump"] != Fresh || got["golden-recordings-npm"] != Running {
		t.Fatalf("%v", got)
	}
	pact := "pacts/qits-landing-app_qits-workspaces-goservice.json"
	commit := strings.Repeat("c", 40)
	w.commits("golden-recordings-npm", sha1Fold, commit, pact)
	// A source changed a test in the fold that took the pacts in.
	w.foldOutput(sha1Fold, "golden-recordings-npm", sha2Fold, landing("1.0.0", "1.0.0"), pact, "src/app.spec.ts")
	if got := w.states(sha2Fold); got["golden-recordings-npm"] != Running {
		t.Fatalf("%v", got)
	}
}

// A newer ask that rewrites the bump row of a fold already decided
// (qits-3933) does not make that fold one of the newer list's streak
// (qits-4154): it was decided under the older list, and the newer list's
// streak starts at the fold after it.
func TestAReaskAtADecidedFoldRestartsTheCount(t *testing.T) {
	files := map[string]string{"Dockerfile": olderArg}
	w := bumpWorld(t, files, releaseArg("2026.1214.100000"))
	w.pass()
	s2, s3, s4, s5 := strings.Repeat("2", 40), strings.Repeat("3", 40), strings.Repeat("4", 40), strings.Repeat("5", 40)
	w.foldOutput(sha1Fold, "dependency-bump", s2, files, "Dockerfile")
	w.foldOutput(s2, "dependency-bump", s3, files, "Dockerfile")
	w.run.outcomes["dependency-bump"] = Outcome{Done: true, Summary: &Summary{Kind: "dependency-bump", Paths: []string{}}}
	w.pass()
	delete(w.run.outcomes, "dependency-bump")
	if a := w.row(s3, "dependency-bump"); a.State != Fresh {
		t.Fatalf("%+v", a)
	}
	w.reask(s3, releaseArg("2026.1214.110000"))
	w.pass()
	// Before qits-4154 s5 read as the third fold of the newer list: s3's row
	// carries it now.
	w.foldOutput(s3, "dependency-bump", s4, files, "Dockerfile")
	w.foldOutput(s4, "dependency-bump", s5, files, "Dockerfile")
	if a := w.row(s5, "dependency-bump"); a.State != Running {
		t.Fatalf("%+v %s", a, *a.Detail)
	}
	// Its third fold still trips the breaker.
	s6 := strings.Repeat("6", 40)
	w.foldOutput(s5, "dependency-bump", s6, files, "Dockerfile")
	if a := w.row(s6, "dependency-bump"); a.State != Failed {
		t.Fatalf("%+v %s", a, *a.Detail)
	}
}

// screenshotLanding is qits-landing-app with its screenshot specs: the
// bump, golden-recordings-npm and screenshot-baselines apply.
func screenshotLanding(release string) map[string]string {
	files := landing("1.0.0", release)
	files["package.json"] = fmt.Sprintf(`{"scripts":{"test:browser":"vitest"},"dependencies":{"@qits/release-golden-masters":%q,"@qits/angular":"1.0.0"}}`, release)
	files["src/testing/browser/renderer.txt"] = "chromium"
	return files
}

// qlana-rr-73 (qits-4211): qits-maintenance bumped four golden masters onto
// the request, golden-recordings-npm re-recorded the pacts, and the
// screenshot baselines stayed deferred to QA. The request shipped main with
// the old baselines, and every later request showed the pages the golden
// masters changed as its own change. The baselines are owed a run in the same
// request, after the bump's commit.
func TestAGoldenMasterBumpOwesTheScreenshotBaselines(t *testing.T) {
	rel := chg(EcoNpm, "package.json", "@qits/release-golden-masters", "1.0.0", "1.1.0", "")
	w := bumpWorld(t, screenshotLanding("1.0.0"), rel)
	w.run.checked = []string{"screenshot-baselines"}
	w.pass()
	// The bump runs first; the baselines wait for it, not for QA.
	if got := w.states(sha1Fold); got["dependency-bump"] != Running || got["screenshot-baselines"] != Waiting {
		t.Fatalf("%v", got)
	}
	bumpPaths := []string{"package-lock.json", "package.json"}
	bumped, baselines := strings.Repeat("a", 40), strings.Repeat("b", 40)
	w.commits("dependency-bump", sha1Fold, bumped, bumpPaths...)
	w.foldOutput(sha1Fold, "dependency-bump", bumped, screenshotLanding("1.1.0"), bumpPaths...)
	a := w.row(bumped, "screenshot-baselines")
	if a.State != Running || a.Trigger != triggerFold {
		t.Fatalf("%+v %s", a, *a.Detail)
	}
	// Its commit rides in the request: the fold that takes it in carries it.
	ref := ".baselines/src/app/__screenshots__/a.png.ref"
	w.commits("screenshot-baselines", bumped, baselines, ref)
	w.foldOutput(bumped, "screenshot-baselines", baselines, screenshotLanding("1.1.0"), ref)
	if got := w.states(baselines); got["screenshot-baselines"] != Fresh || got["dependency-bump"] != Fresh {
		t.Fatalf("%v", got)
	}
	// A source joins and the fold is made again without the baselines: the
	// fold no longer holds them, so they are rendered again.
	runs := w.run.runs["screenshot-baselines"]
	s4 := strings.Repeat("4", 40)
	w.fold(s4, screenshotLanding("1.1.0"), "src/app.ts", ref)
	if got := w.states(s4)["screenshot-baselines"]; got != Running || w.run.runs["screenshot-baselines"] != runs+1 {
		t.Fatalf("%s, %d runs", got, w.run.runs["screenshot-baselines"])
	}
}

// Any bump may change what a page shows, not a golden master's alone
// (qits-5211): the baselines run after it, though QA checks them.
func TestABumpWithoutGoldenMastersOwesTheScreenshotBaselines(t *testing.T) {
	w := bumpWorld(t, screenshotLanding("1.0.0"), chg(EcoNpm, "package.json", "@qits/angular", "1.0.0", "1.1.0", ""))
	w.run.checked = []string{"screenshot-baselines"}
	w.pass()
	if got := w.states(sha1Fold); got["dependency-bump"] != Running || got["screenshot-baselines"] != Waiting {
		t.Fatalf("%v", got)
	}
	paths := []string{"package-lock.json", "package.json"}
	bumped := strings.Repeat("a", 40)
	w.commits("dependency-bump", sha1Fold, bumped, paths...)
	w.foldOutput(sha1Fold, "dependency-bump", bumped, screenshotLanding("1.0.0"), paths...)
	if a := w.row(bumped, "screenshot-baselines"); a.State != Running || a.Trigger != triggerFold {
		t.Fatalf("%+v %s", a, *a.Detail)
	}
}

// Every changelog rendered by internal/changelogs.Render must parse cleanly
// through automations.associatedTickets (qits-6109).
func TestRenderedChangelogParsesWithAssociatedTickets(t *testing.T) {
	withTickets := changelogs.Render(changelogs.Input{
		Repository:     "qits-release-service",
		Version:        "2026.1231.120000",
		Domain:         "example.test",
		SourceBranches: []string{"ticket/qits-6109", "epic/qits-42"},
		Commits: []githost.Commit{
			{Hash: "abc1234", Message: "feat(qits-6109): restore changelogs"},
			{Hash: "def5678", Message: "chore(qits-999): bump(targeted): 1 dependencies"},
		},
	})
	ids, err := associatedTickets(withTickets)
	if err != nil || !slices.Equal(ids, []string{"qits-42", "qits-6109"}) {
		t.Fatalf("withTickets: ids=%v err=%v\n%s", ids, err, withTickets)
	}

	empty := changelogs.Render(changelogs.Input{
		Repository: "qits-empty",
		Version:    "2026.1231.120000",
	})
	ids, err = associatedTickets(empty)
	if err != nil || len(ids) != 0 {
		t.Fatalf("empty: ids=%v err=%v\n%s", ids, err, empty)
	}
}

// Dependency bumps read upstream docs/release-notes/<version>/CHANGELOG.md at
// refs/tags/<version> first (preserving associated tickets: and linking directly
// to the upstream repo Code viewer), fall back to @changelog artifacts for
// legacy versions, and degrade cleanly when domain/projectSlug is absent (qits-6230).
func TestBumpReadsInRepoReleaseNotesWithLegacyFallback(t *testing.T) {
	c1 := chg(EcoGo, "go.mod", "qits.wohlben.eu/qits-lib", "v0.20261201.1", "2027.102.100000", "")
	c1.Changelog = &Changelog{Repository: "qits-lib", Versions: []string{"2027.102.100000", "2026.1201.1"}}
	w := bumpWorld(t, map[string]string{
		"go.mod": "module qits.wohlben.eu/app\n\nrequire qits.wohlben.eu/qits-lib v0.20261201.1\n",
	}, c1)
	w.gh.repos = []githost.Repository{{ID: "lib-id", Name: ptr("qits-lib"), ProjectSlug: "qits"}}
	// 2027.102.100000 has in-repo release notes at refs/tags/2027.102.100000.
	w.gh.files["refs/tags/2027.102.100000"] = map[string]string{
		"docs/release-notes/2027.102.100000/CHANGELOG.md": "# qits-lib 2027.102.100000\n\n- feat: secret body not copied\n\nassociated tickets: `qits-6230`\n",
	}
	// 2026.1201.1 is a legacy release only present in @changelog artifact store.
	w.s.Changelogs = fakeChangelogs{
		"qits-lib 2026.1201.1": "# qits-lib 2026.1201.1\n\n- legacy body not copied\n\nassociated tickets: `qits-100`\n",
	}
	w.pass()
	a := w.row(sha1Fold, "dependency-bump")
	if a.State != Running {
		t.Fatalf("state=%s detail=%v", a.State, a.Detail)
	}
	rules, err := w.s.Rules(ctx, mustRequest(t, w), a)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(rules.Message, "chore(qits-100, qits-6230): bump(platform): 1 dependencies\n") {
		t.Fatalf("unexpected subject:\n%s", rules.Message)
	}
	if strings.Contains(rules.Message, "secret body not copied") || strings.Contains(rules.Message, "legacy body not copied") {
		t.Fatalf("upstream changelog body should not be duplicated in bump commit:\n%s", rules.Message)
	}
	wantLinks := "Release notes:\n" +
		"- qits-lib 2026.1201.1: https://qits.wohlben.eu/projects/qits/components/qits-lib/docs/@changelog/qits-lib/-/2026.1201.1\n" +
		"- qits-lib 2027.102.100000: https://qits.wohlben.eu/projects/qits/components/qits-lib/code?tag=2027.102.100000&path=docs%2Frelease-notes%2F2027.102.100000%2FCHANGELOG.md\n"
	if !strings.Contains(rules.Message, wantLinks) {
		t.Fatalf("missing expected Release notes links:\n%s\nwant:\n%s", rules.Message, wantLinks)
	}

	// Fallback when domain/slug unavailable.
	in := inputs(chg(EcoDocker, "Dockerfile", "qits/y", "1", "2", ""))
	in.changes[0].Changelog = &Changelog{Repository: "qits-y", Versions: []string{"2027.102.1"}}
	in.domain, in.projectSlug = "", ""
	in.changelog = func(string, string) (changelogRead, error) {
		return changelogRead{content: "ok\nassociated tickets: `qits-5`\n", inRepo: true}, nil
	}
	fallbackRules, err := planBump(in, modulePrefix)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(fallbackRules.Message, "- qits-y 2027.102.1 (docs/release-notes/2027.102.1/CHANGELOG.md)\n") {
		t.Fatalf("unexpected fallback message:\n%s", fallbackRules.Message)
	}
}
