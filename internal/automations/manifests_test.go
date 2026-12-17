package automations

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// dep is a pom <dependency> block.
func dep(g, a, v string) string {
	return "    <dependency>\n      <groupId>" + g + "</groupId>\n      <artifactId>" + a + "</artifactId>\n      <version>" + v + "</version>\n    </dependency>\n"
}

// pomOf is a pom defining shared.version and holding deps.
func pomOf(deps ...string) string {
	return "<project>\n  <properties>\n    <shared.version>1</shared.version>\n  </properties>\n  <dependencies>\n" +
		strings.Join(deps, "") + "  </dependencies>\n</project>\n"
}

const ours = "eu.wohlben.qits"

func property(name string) Change {
	return chg(EcoMaven, "pom.xml", name, "1", "2", "property:shared.version")
}

// The decision reads every tracked pom with encoding/xml: a property moves
// only when every use of it is the <version> of an internal coordinate,
// whatever the formatting, and it is defined exactly once, in the pom the
// change names, under <project><properties>. Every escape is refused with
// the file and the element named.
func TestAPropertyMovesOnlyForInternalUses(t *testing.T) {
	x := dep(ours, "x", "${shared.version}")
	for _, c := range []struct {
		name string
		poms map[string]string
		want string
	}{
		{"a third party shares it", map[string]string{"pom.xml": pomOf(x, dep("org.apache", "commons", "${shared.version}"))},
			"pom.xml <project/dependencies/dependency> uses ${shared.version} for org.apache:commons, outside the platform's own groups"},
		{"its version on other lines", map[string]string{"pom.xml": pomOf(x, dep("org.apache", "commons", "\n        ${shared.version}\n      "))},
			"for org.apache:commons, outside"},
		{"in a CDATA section", map[string]string{"pom.xml": pomOf(x, dep("org.apache", "commons", "<![CDATA[${shared.version}]]>"))},
			"for org.apache:commons, outside"},
		{"behind a comment", map[string]string{"pom.xml": pomOf(x, dep("org.apache", "commons", "<!-- pinned -->${shared.version}"))},
			"for org.apache:commons, outside"},
		{"as an entity", map[string]string{"pom.xml": pomOf(x, dep("org.apache", "commons", "$&#123;shared.version}"))},
			"for org.apache:commons, outside"},
		{"in an attribute", map[string]string{"pom.xml": pomOf(x, "    <dependency a=\"${shared.version}\"/>\n")},
			"<project/dependencies/dependency> uses ${shared.version} in its attribute a"},
		{"in another property", map[string]string{"pom.xml": strings.Replace(pomOf(x), "</properties>", "<other>${shared.version}</other></properties>", 1)},
			"<project/properties/other> uses ${shared.version}, and only a <version>"},
		{"inside a longer value", map[string]string{"pom.xml": pomOf(x, dep(ours, "y", "${shared.version}-SNAPSHOT"))},
			"<project/dependencies/dependency/version> uses ${shared.version}, and only"},
		{"in a plugin's configuration", map[string]string{"pom.xml": pomOf(x) + "<!-- -->"[:0] + strings.Replace(pomOf(x), "<dependencies>",
			"<build><plugins><plugin><groupId>"+ours+"</groupId><artifactId>p</artifactId><configuration><version>${shared.version}</version></configuration></plugin></plugins></build><dependencies>", 1)},
			"configuration/version> uses ${shared.version}"},
		{"a plugin of Maven's", map[string]string{"pom.xml": strings.Replace(pomOf(x), "<dependencies>",
			"<build><plugins><plugin><artifactId>maven-surefire-plugin</artifactId><version>${shared.version}</version></plugin></plugins></build><dependencies>", 1)},
			"org.apache.maven.plugins:maven-surefire-plugin, outside"},
		{"a third-party import", map[string]string{"pom.xml": strings.Replace(pomOf(x), "<dependencies>",
			"<dependencyManagement><dependencies>"+dep("io.quarkus", "quarkus-bom", "${shared.version}")+"</dependencies></dependencyManagement><dependencies>", 1)},
			"<project/dependencyManagement/dependencies/dependency> uses ${shared.version} for io.quarkus:quarkus-bom"},
		{"in a profile", map[string]string{"pom.xml": strings.Replace(pomOf(x), "</project>",
			"<profiles><profile><dependencies>"+dep("org.x", "y", "${shared.version}")+"</dependencies></profile></profiles></project>", 1)},
			"<project/profiles/profile/dependencies/dependency> uses ${shared.version} for org.x:y"},
		{"defined in a profile", map[string]string{"pom.xml": strings.Replace(pomOf(x), "</project>",
			"<profiles><profile><properties><shared.version>3</shared.version></properties></profile></profiles></project>", 1)},
			"defines shared.version outside <project><properties>"},
		{"in a child module", map[string]string{"pom.xml": pomOf(x), "sub/pom.xml": "<project><dependencies>" + dep("org.x", "y", "${shared.version}") + "</dependencies></project>"},
			"sub/pom.xml <project/dependencies/dependency> uses ${shared.version} for org.x:y"},
		{"defined twice", map[string]string{"pom.xml": pomOf(x), "sub/pom.xml": pomOf()}, "the tracked poms define it 2 times"},
		{"defined elsewhere", map[string]string{"pom.xml": "<project><dependencies>" + x + "</dependencies></project>", "sub/pom.xml": pomOf()},
			"it is defined in sub/pom.xml, not in pom.xml"},
		{"no use at all", map[string]string{"pom.xml": pomOf(dep(ours, "x", "3"))}, "no dependency, plugin or parent eu.wohlben.qits:x"},
		{"another dependency's", map[string]string{"pom.xml": pomOf(dep(ours, "y", "${shared.version}"))}, "no dependency, plugin or parent eu.wohlben.qits:x"},
		{"coordinates from a property", map[string]string{"pom.xml": pomOf(x, dep("${g}", "y", "${shared.version}"))}, "for coordinates the bump cannot read (${g}:y)"},
		{"a DOCTYPE", map[string]string{"pom.xml": "<!DOCTYPE project>" + pomOf(x)}, "holds a <!DOCTYPE> directive"},
		{"no XML", map[string]string{"pom.xml": "<project>"}, "pom.xml is no XML the bump reads"},
		{"a value that is no version", map[string]string{"pom.xml": strings.Replace(pomOf(x), "<shared.version>1<", "<shared.version>a b<", 1)}, "is no plain version"},
		{"an oversized pom", map[string]string{"pom.xml": pomOf(x) + strings.Repeat(" ", maxManifestBytes)}, "is over"},
		{"a pom path read as an option", map[string]string{"pom.xml": pomOf(x), "-f/pom.xml": "<project/>"}, `a pom.xml at "-f/pom.xml"`},
		{"a pom path with a space", map[string]string{"pom.xml": pomOf(x), "a b/pom.xml": "<project/>"}, `a pom.xml at "a b/pom.xml"`},
		{"a pom path with a command", map[string]string{"pom.xml": pomOf(x), "x$(touch pwned)/pom.xml": "<project/>"}, `x$(touch pwned)/pom.xml`},
	} {
		t.Run(c.name, func(t *testing.T) {
			var poms []string
			for p := range c.poms {
				poms = append(poms, p)
			}
			_, err := planManifests([]Change{property("eu.wohlben.qits:x")}, poms, files(c.poms))
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatal(err)
			}
		})
	}
}

// A property change names the pom that defines the property: the root pom
// defining it and a module pom using it, a change naming the module pom is
// refused at planning, before any step runs (the refusal the request's
// automations gate quotes, qits-4060).
func TestAPropertyChangeNamesItsDefiningPom(t *testing.T) {
	const prop = "qits.x-golden-masters.version"
	root := "<project>\n  <properties>\n    <" + prop + ">1</" + prop + ">\n  </properties>\n</project>\n"
	module := "<project>\n  <dependencies>\n" + dep(ours, "qits-x-golden-masters", "${"+prop+"}") + "  </dependencies>\n</project>\n"
	poms := map[string]string{"pom.xml": root, "a/pom.xml": module}
	in := inputs(chg(EcoMaven, "a/pom.xml", ours+":qits-x-golden-masters", "1", "2", "property:"+prop))
	in.tree, in.read = []string{"pom.xml", "a/pom.xml"}, files(poms)
	_, err := planBump(in, domain)
	var refused *Refusal
	if !errors.As(err, &refused) || refused.Reason != "refusing to bump ${"+prop+"}: it is defined in pom.xml, not in a/pom.xml" {
		t.Fatalf("%v", err)
	}
}

// What the decision allows is one targeted edit, the file's formatting
// kept: an internal plugin, parent, managed dependency or profile's
// dependency may share the property.
func TestThePlannedPomEdits(t *testing.T) {
	pom := "<?xml version=\"1.0\"?>\n<!-- a comment ${shared.version} -->\n<project xmlns=\"http://maven.apache.org/POM/4.0.0\">\n" +
		"  <parent><groupId>" + ours + "</groupId><artifactId>parent</artifactId><version>${shared.version}</version></parent>\n" +
		"  <properties>\n    <shared.version>\t1.0 </shared.version>\n  </properties>\n" +
		"  <dependencyManagement><dependencies>" + dep(ours+".sub", "bom", "${shared.version}") + "</dependencies></dependencyManagement>\n" +
		"  <dependencies>\n" + dep(ours, "x", "${shared.version}") + dep(ours, "y", "3") + "  </dependencies>\n" +
		"  <build><plugins><plugin><groupId>" + ours + "</groupId><artifactId>p</artifactId><version>${shared.version}</version>" +
		"<configuration><other>${else}</other></configuration></plugin></plugins></build>\n" +
		"  <profiles><profile><dependencies>" + dep(ours, "z", "${shared.version}") + dep(ours, "y", "3") + "</dependencies></profile></profiles>\n</project>\n"
	plan, err := planManifests([]Change{property("eu.wohlben.qits:x"), chg(EcoMaven, "pom.xml", ours+":y", "3", "4", "dependency:"+ours+":y")},
		[]string{"pom.xml"}, files(map[string]string{"pom.xml": pom}))
	if err != nil {
		t.Fatal(err)
	}
	want := strings.NewReplacer("<shared.version>\t1.0 <", "<shared.version>\t2 <", "<version>3<", "<version>4<").Replace(pom)
	if got := string(plan.exact["pom.xml"]); got != want {
		t.Fatal(got)
	}
	for _, c := range []struct {
		pom, want string
	}{
		{pomOf(dep(ours, "y", "${shared.version}")), "pom.xml pins it with a property"},
		{pomOf(), "pom.xml pins no version of it"},
		{pomOf(dep(ours, "y", "<![CDATA[3]]>")), "is no plain version"},
	} {
		_, err := planManifests([]Change{chg(EcoMaven, "pom.xml", ours+":y", "3", "4", "dependency:"+ours+":y")}, []string{"pom.xml"},
			files(map[string]string{"pom.xml": c.pom}))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Fatal(c.pom, err)
		}
	}
	for _, loc := range []string{"other:x", ""} {
		if _, err := planManifests([]Change{chg(EcoMaven, "pom.xml", ours+":y", "3", "4", loc)}, nil, files(nil)); err == nil {
			t.Fatal(loc)
		}
	}
	if _, err := planManifests([]Change{property(ours + ":x")}, []string{"pom.xml"}, files(nil)); err == nil {
		t.Fatal("an unreadable pom")
	}
	if _, err := planManifests([]Change{chg(EcoMaven, "pom.xml", ours+":y", "3", "4", "dependency:"+ours+":y")}, nil, files(nil)); err == nil {
		t.Fatal("an unreadable manifest")
	}
	// ${project.groupId} resolves against <project><groupId> or <project><parent><groupId> (qits-3835).
	projGroupPom := "<project>\n  <groupId>" + ours + "</groupId>\n  <properties>\n    <shared.version>1</shared.version>\n  </properties>\n" +
		"  <dependencyManagement><dependencies><dependency><groupId>${project.groupId}</groupId><artifactId>x</artifactId><version>${shared.version}</version></dependency></dependencies></dependencyManagement>\n</project>\n"
	if p, err := planManifests([]Change{property(ours + ":x")}, []string{"pom.xml"}, files(map[string]string{"pom.xml": projGroupPom})); err != nil || !strings.Contains(string(p.exact["pom.xml"]), "<shared.version>2</shared.version>") {
		t.Fatalf("${project.groupId} with <project><groupId>: %v %s", err, p.exact["pom.xml"])
	}
	parentGroupPom := "<project>\n  <parent><groupId>" + ours + "</groupId><artifactId>p</artifactId><version>1</version></parent>\n  <properties>\n    <shared.version>1</shared.version>\n  </properties>\n" +
		"  <dependencies><dependency><groupId>${project.groupId}</groupId><artifactId>x</artifactId><version>${shared.version}</version></dependency></dependencies>\n</project>\n"
	if p, err := planManifests([]Change{property(ours + ":x")}, []string{"pom.xml"}, files(map[string]string{"pom.xml": parentGroupPom})); err != nil || !strings.Contains(string(p.exact["pom.xml"]), "<shared.version>2</shared.version>") {
		t.Fatalf("${project.groupId} with <parent><groupId>: %v %s", err, p.exact["pom.xml"])
	}
}

const goMod = "module m\n\ngo 1.22\n\nrequire (\n\tqits.wohlben.eu/x v0.20261201.1 // indirect\n\tgithub.com/a/b v1.0.0\n)\n\nreplace github.com/a/b => ../b\n"

// go.mod is read line by line, strictly: the one require moves, its comment
// kept; whatever the reader does not understand refuses.
func TestTheGoModEdit(t *testing.T) {
	gomod := func(content string) error {
		_, err := planManifests([]Change{chg(EcoGo, "go.mod", "qits.wohlben.eu/x", "", "2026.1204.81632", "")}, nil,
			files(map[string]string{"go.mod": content}))
		return err
	}
	plan, err := planManifests([]Change{chg(EcoGo, "go.mod", "qits.wohlben.eu/x", "", "2026.1204.81632", "")}, nil,
		files(map[string]string{"go.mod": goMod}))
	if err != nil || string(plan.exact["go.mod"]) != strings.Replace(goMod, "v0.20261201.1 //", "v0.20261204.81632 //", 1) {
		t.Fatal(string(plan.exact["go.mod"]), err)
	}
	if err := gomod("module m\nrequire qits.wohlben.eu/x v1\n"); err != nil {
		t.Fatal(err)
	}
	for content, want := range map[string]string{
		goMod + "replace qits.wohlben.eu/x => ../x\n":                       "line 11 names qits.wohlben.eu/x in a replace directive",
		goMod + "replace (\n\tgithub.com/c v1 => qits.wohlben.eu/x v1\n)\n": "in a replace directive",
		goMod + "exclude qits.wohlben.eu/x v0.1.0\n":                        "in a exclude directive",
		goMod + "require qits.wohlben.eu/x v0.2.0\n":                        "requires qits.wohlben.eu/x a second time",
		goMod + "frobnicate x\n":                                            "holds frobnicate, which the bump does not read",
		goMod + "require \"qits.wohlben.eu/x\" v1\n":                        "which the bump does not read",
		"module m\nrequire qits.wohlben.eu/x\n":                             "in a form the bump does not read",
		"module m\n":                                                        "go.mod requires no such module",
		strings.Repeat(" ", maxManifestBytes+1):                             "is over",
	} {
		if err := gomod(content); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want %s", content, err, want)
		}
	}
}

// package.json is read with encoding/json: one plain declaration of the
// package moves; an alias, an npm: specifier, an override or a resolution
// naming it refuses.
func TestTheNpmPlan(t *testing.T) {
	npm := func(content string) (manifestPlan, error) {
		return planManifests([]Change{chg(EcoNpm, "package.json", "@qits/ui", "", "2.0.0", "")}, nil,
			files(map[string]string{"package.json": content}))
	}
	plan, err := npm(`{"devDependencies":{"@qits/ui":"^1.0.0","react":"18"}}`)
	if err != nil || plan.npm["package.json"][0] != (npmSpec{section: "devDependencies", name: "@qits/ui", spec: "^2.0.0"}) {
		t.Fatal(plan, err)
	}
	if !npmLeft([]byte(`{"devDependencies":{"@qits/ui":"^1.0.0","react":"18"}}`),
		[]byte("{\n  \"devDependencies\": {\n    \"react\": \"18\",\n    \"@qits/ui\": \"^2.0.0\"\n  }\n}\n"), plan.npm["package.json"]) {
		t.Fatal("the same JSON, formatted by npm")
	}
	for _, left := range []string{`{"devDependencies":{"@qits/ui":"^2.0.0","react":"19"}}`, `{"devDependencies":{"@qits/ui":"^2.0.0"}}`, `x`} {
		if npmLeft([]byte(`{"devDependencies":{"@qits/ui":"^1.0.0","react":"18"}}`), []byte(left), plan.npm["package.json"]) {
			t.Fatal(left)
		}
	}
	for content, want := range map[string]string{
		`{"dependencies":{"ui":"npm:@qits/ui@1.0.0"}}`:                                 `aliases it (ui: "npm:@qits/ui@1.0.0")`,
		`{"dependencies":{"@qits/ui":"npm:left-pad@1"}}`:                               "aliases it",
		`{"dependencies":{"@qits/ui":"1.0.0"},"overrides":{"@qits/ui":"1"}}`:           "names it in overrides",
		`{"dependencies":{"@qits/ui":"1.0.0"},"resolutions":{"**/@qits/ui":"1"}}`:      "names it in resolutions",
		`{"dependencies":{"@qits/ui":"1.0.0"},"pnpm":{"overrides":{"@qits/ui":"1"}}}`:  "names it in pnpm",
		`{"dependencies":{"@qits/ui":"1.0.0"},"devDependencies":{"@qits/ui":"1.0.0"}}`: "declares it in",
		`{"peerDependencies":{"@qits/ui":"1.0.0"}}`:                                    "names it in peerDependencies",
		`{"dependencies":{"@qits/ui":"latest"}}`:                                       `pins it as "latest"`,
		`{"dependencies":{}}`:                                                          "declares no dependency on it",
		`[1]`:                                                                          "is no package.json the bump reads",
	} {
		if _, err := npm(content); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %s", content, err, want)
		}
	}
	if _, err := npm(`{"dependencies":{"@qits/ui":"~1.0.0"}}`); err != nil {
		t.Fatal(err)
	}
	if _, err := planManifests([]Change{chg(EcoNpm, "package.json", "@qits/ui", "", "2.0.0", "")}, nil, files(nil)); err == nil {
		t.Fatal("an unreadable package.json")
	}
}

// A pact adopt composes cleanly with a property or dependency version
// change on the same pom.xml, in either order.
func TestAnAdoptAndAnEditOfOnePom(t *testing.T) {
	root := "<project>\n  <properties>\n    <qits.c-pacts-p.version>1</qits.c-pacts-p.version>\n    <qits.y.version>3</qits.y.version>\n  </properties>\n  <dependencies>\n" +
		"    <dependency>\n      <groupId>eu.wohlben.qits</groupId>\n      <artifactId>qits-c-pacts-p</artifactId>\n      <version>${qits.c-pacts-p.version}</version>\n    </dependency>\n" +
		dep(ours, "y", "${qits.y.version}") + "  </dependencies>\n</project>\n"
	adopt := chg(EcoMaven, "pom.xml", ours+":qits-n-pacts-p", "", "2", "pact-adopt:"+ours+":qits-n-pacts-p")
	prop := chg(EcoMaven, "pom.xml", ours+":y", "3", "4", "property:qits.y.version")
	for name, changes := range map[string][]Change{
		"adopt then property": {adopt, prop},
		"property then adopt": {prop, adopt},
	} {
		t.Run(name, func(t *testing.T) {
			plan, err := planManifests(changes, []string{"pom.xml"}, files(map[string]string{"pom.xml": root}))
			if err != nil {
				t.Fatal(err)
			}
			got := string(plan.exact["pom.xml"])
			if !strings.Contains(got, "<qits.n-pacts-p.version>2</qits.n-pacts-p.version>") ||
				!strings.Contains(got, "<artifactId>qits-n-pacts-p</artifactId>\n      <version>${qits.n-pacts-p.version}</version>") ||
				!strings.Contains(got, "<qits.y.version>4</qits.y.version>") {
				t.Fatalf("unexpected pom:\n%s", got)
			}
		})
	}
	if _, err := planManifests([]Change{adopt}, []string{"pom.xml"}, files(nil)); err == nil {
		t.Fatal("an unreadable pom")
	}
}

// The publish step commits the plan's edit, never what the run left: a
// pom, go.mod or package.json the run changed otherwise, a manifest no
// change names, or a removed one is refused.
func TestThePublishHoldsTheManifestsToThePlan(t *testing.T) {
	pom := pomOf(dep(ours, "x", "${shared.version}"), dep("org.apache", "commons", "5"))
	setup := func(t *testing.T, changes []Change, paths []string) *fixture {
		f := newFixture(t, "dependency-bump", paths, "pom.xml", pom, "sub/pom.xml", "<project/>\n", "go.mod", goMod,
			"package.json", `{"dependencies":{"@qits/ui":"1.0.0"}}`)
		rules := Rules{Kind: "dependency-bump", Paths: paths, Item: "qits-12", Bump: true, Changes: changes,
			Message: "bump(qits-12): 1 dependencies\n"}
		for k, v := range rules.Env() {
			f.env[k] = v
		}
		return f
	}
	prop := []Change{property(ours + ":x")}
	all := []string{"pom.xml", "sub/pom.xml", "go.mod", "package.json"}
	t.Run("a third party moved beside", func(t *testing.T) {
		f := setup(t, prop, all)
		f.write(f.wt, "pom.xml", strings.Replace(strings.Replace(pom, "<version>5<", "<version>6<", 1), ">1<", ">2<", 1))
		f.refused(1, "the run left pom.xml with other content than the planned edit")
	})
	t.Run("a pom no change names", func(t *testing.T) {
		f := setup(t, prop, all)
		f.write(f.wt, "sub/pom.xml", "<project><x/></project>\n")
		f.refused(1, "the run left sub/pom.xml changed, and no planned edit touches it")
	})
	t.Run("a removed manifest", func(t *testing.T) {
		f := setup(t, prop, all)
		os.Remove(filepath.Join(f.wt, "go.mod"))
		f.refused(1, "the run left go.mod removed")
	})
	t.Run("go.mod moved beyond its require", func(t *testing.T) {
		f := setup(t, []Change{chg(EcoGo, "go.mod", "qits.wohlben.eu/x", "", "2026.1204.81632", "")}, all)
		f.write(f.wt, "go.mod", strings.Replace(strings.Replace(goMod, "v1.0.0", "v1.1.0", 1), "v0.20261201.1", "v0.20261204.81632", 1))
		f.refused(1, "the run left go.mod with other content than the planned edit")
	})
	t.Run("go.mod indirect require tidied by go mod tidy", func(t *testing.T) {
		f := setup(t, []Change{chg(EcoGo, "go.mod", "qits.wohlben.eu/x", "", "2026.1204.81632", "")}, all)
		tidied := "module m\n\ngo 1.22\n\nrequire (\n\tqits.wohlben.eu/x v0.20261204.81632 // indirect\n\tgithub.com/a/b v1.0.0\n\tgithub.com/c/d v0.3.0 // indirect\n)\n\nreplace github.com/a/b => ../b\n"
		f.write(f.wt, "go.mod", tidied)
		if code := f.publish(); code != 0 {
			t.Fatal(f.stderr.String())
		}
		if got := f.server("show", f.pushed("dependency-bump", "go.mod")+":go.mod"); got != strings.TrimSpace(tidied) {
			t.Fatalf("committed go.mod =\n%q\nwant:\n%q", got, strings.TrimSpace(tidied))
		}
	})
	t.Run("go.mod indirect require promoted to direct at same version", func(t *testing.T) {
		f := setup(t, []Change{chg(EcoGo, "go.mod", "qits.wohlben.eu/x", "", "2026.1204.81632", "")}, all)
		promoted := "module m\n\ngo 1.22\n\nrequire (\n\tqits.wohlben.eu/x v0.20261204.81632\n\tgithub.com/a/b v1.0.0\n)\n\nreplace github.com/a/b => ../b\n"
		f.write(f.wt, "go.mod", promoted)
		if code := f.publish(); code != 0 {
			t.Fatal(f.stderr.String())
		}
		if got := f.server("show", f.pushed("dependency-bump", "go.mod")+":go.mod"); got != strings.TrimSpace(promoted) {
			t.Fatalf("committed go.mod =\n%q\nwant:\n%q", got, strings.TrimSpace(promoted))
		}
	})
	t.Run("go.mod go directive changed", func(t *testing.T) {
		f := setup(t, []Change{chg(EcoGo, "go.mod", "qits.wohlben.eu/x", "", "2026.1204.81632", "")}, all)
		changedGo := strings.Replace(strings.Replace(goMod, "go 1.22", "go 1.25", 1), "v0.20261201.1", "v0.20261204.81632", 1)
		f.write(f.wt, "go.mod", changedGo)
		f.refused(1, "the run left go.mod with other content than the planned edit")
	})
	t.Run("go.mod planned indirect dropped", func(t *testing.T) {
		f := setup(t, []Change{chg(EcoGo, "go.mod", "qits.wohlben.eu/x", "", "2026.1204.81632", "")}, all)
		dropped := "module m\n\ngo 1.22\n\nrequire github.com/a/b v1.0.0\n\nreplace github.com/a/b => ../b\n"
		f.write(f.wt, "go.mod", dropped)
		f.refused(1, "the run left go.mod with other content than the planned edit")
	})
	t.Run("go.mod not bumped", func(t *testing.T) {
		f := setup(t, []Change{chg(EcoGo, "go.mod", "qits.wohlben.eu/x", "", "2026.1204.81632", "")}, all)
		f.refused(1, "the run left go.mod as the fold had it, though the bump edits it")
	})
	t.Run("package.json moved beyond its specifier", func(t *testing.T) {
		f := setup(t, []Change{chg(EcoNpm, "package.json", "@qits/ui", "", "2.0.0", "")}, all)
		f.write(f.wt, "package.json", `{"dependencies":{"@qits/ui":"2.0.0","left-pad":"1"}}`)
		f.refused(1, "the run left package.json with other changes than the planned specifiers")
	})
	t.Run("package.json not bumped", func(t *testing.T) {
		f := setup(t, []Change{chg(EcoNpm, "package.json", "@qits/ui", "", "2.0.0", "")}, all)
		f.refused(1, "the run left package.json as the fold had it, though the bump moves @qits/ui")
	})
	t.Run("package.json already at target version on re-fold", func(t *testing.T) {
		f := setup(t, []Change{chg(EcoNpm, "package.json", "@qits/ui", "1.0.0", "1.0.0", "")}, all)
		if code := f.publish(); code != 0 {
			t.Fatal(f.stderr.String())
		}
	})
	t.Run("a plan the fold refuses", func(t *testing.T) {
		f := setup(t, []Change{property(ours + ":nobody")}, all)
		f.refused(1, "no dependency, plugin or parent eu.wohlben.qits:nobody")
	})
	t.Run("an oversized manifest", func(t *testing.T) {
		f := setup(t, []Change{chg(EcoNpm, "package.json", "@qits/ui", "", "2.0.0", "")}, all)
		f.write(f.wt, "package.json", strings.Repeat(" ", maxManifestBytes+1))
		f.refused(1, "over")
	})
	t.Run("the edits as planned", func(t *testing.T) {
		f := setup(t, []Change{property(ours + ":x"), chg(EcoGo, "go.mod", "qits.wohlben.eu/x", "", "2026.1204.81632", ""),
			chg(EcoNpm, "package.json", "@qits/ui", "", "2.0.0", ""), chg(EcoMaven, "pom.xml", "eu.wohlben.qits:x", "", "1", "property:shared.version")}, all)
		// The run edits no pom; the last change moves the property back to
		// the fold's value, so the pom is committed as the fold had it.
		f.write(f.wt, "go.mod", strings.Replace(goMod, "v0.20261201.1", "v0.20261204.81632", 1))
		f.write(f.wt, "package.json", "{\n  \"dependencies\": {\n    \"@qits/ui\": \"2.0.0\"\n  }\n}\n")
		if code := f.publish(); code != 0 {
			t.Fatal(f.stderr.String())
		}
		f.pushed("dependency-bump", "go.mod", "package.json")
	})
	t.Run("a pom the run edited as planned", func(t *testing.T) {
		f := setup(t, prop, all)
		f.write(f.wt, "pom.xml", strings.Replace(pom, "<shared.version>1<", "<shared.version>2<", 1))
		if code := f.publish(); code != 0 {
			t.Fatal(f.stderr.String())
		}
		if got := f.server("show", f.pushed("dependency-bump", "pom.xml")+":pom.xml"); !strings.Contains(got, "<shared.version>2<") {
			t.Fatal(got)
		}
	})
	t.Run("an edit back to the fold's value the run made too", func(t *testing.T) {
		f := setup(t, []Change{chg(EcoMaven, "pom.xml", "eu.wohlben.qits:x", "", "1", "property:shared.version")}, all)
		f.write(f.wt, "pom.xml", pom+"\n")
		f.refused(1, "the run left pom.xml with other content than the planned edit")
	})
}

// No path the repository controls reaches a command as an option or is
// split: a pact adopt over poms named -f, --version, "a b.xml" and
// x$(touch pwned).xml refuses before any edit, and the reactor walk of
// golden-recordings-maven reads such modules as files and runs nothing.
func TestRepositoryPathsAreNeverOptions(t *testing.T) {
	k, _ := KindOf("dependency-bump")
	for _, pom := range []string{"-f", "--version", "a b.xml", "x$(touch pwned).xml", "sub/-n/pom.xml"} {
		t.Run(pom, func(t *testing.T) {
			f := newFixture(t, "dependency-bump", nil, "pom.xml", "<project/>\n")
			cmd := exec.Command("bash", "-c", "set -eu\ncd \"$QITS_WORKTREE\"\n"+k.Script)
			cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "QITS_WORKTREE=" + f.wt, "QITS_DOMAIN=" + domain,
				EnvBumpRegistry + "=https://r", EnvBumpMirror + "=https://m", EnvBumpPoms + "=pom.xml\n" + pom, EnvBumpCommitPaths + "=pom.xml",
				EnvBumpChanges + `=[{"ecosystem":"maven","manifestPath":"pom.xml","name":"eu.wohlben.qits:qits-n-pacts-p","to":"2","location":"pact-adopt:eu.wohlben.qits:qits-n-pacts-p"}]`}
			out, err := cmd.CombinedOutput()
			if err == nil || !strings.Contains(string(out), "a tracked pom.xml has an implausible path") {
				t.Fatalf("%v %s", err, out)
			}
			if _, err := os.Stat(filepath.Join(f.wt, "pwned")); err == nil {
				t.Fatal("a path ran a command")
			}
		})
	}
	f := newFixture(t, "golden-recordings-maven", nil,
		"pom.xml", "<project><modules><module>-f</module><module>--version</module><module>a b.xml</module>"+
			"<module>x$(touch pwned).xml</module><module>*</module></modules></project>\n",
		"-f/pom.xml", "<project>quarkus-quinoa</project>\n", "--version/pom.xml", "<project/>\n",
		"x$(touch pwned).xml", "<project>qits.maven.repository.url</project>\n",
		"+x mvnw", "#!/bin/bash\nprintf '%s\\n' \"$@\" > \"$TMPDIR/args\"\n")
	tmp := t.TempDir()
	f.runKind("golden-recordings-maven", nil, "TMPDIR="+tmp, "QITS_MAVEN_REPOSITORY_URL=https://m")
	args, _ := os.ReadFile(filepath.Join(tmp, "args"))
	if _, err := os.Stat(filepath.Join(f.wt, "pwned")); err == nil {
		t.Fatal("a module ran a command")
	}
	if !strings.Contains(string(args), "-Dquarkus.quinoa=false") || !strings.Contains(string(args), "-Dqits.maven.repository.url=https://m") {
		t.Fatalf("the modules named like options were not read as files: %s", args)
	}
}
