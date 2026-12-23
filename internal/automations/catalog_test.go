package automations

import (
	"errors"
	"os"
	"strings"
	"testing"
)

const catalogFile = "gradle/libs.versions.toml"

func ref(to string) Change {
	return chg(EcoMaven, catalogFile, ours+":x", "1.0", to, "property:qitsX")
}

func literal(name, to string) Change {
	return chg(EcoMaven, catalogFile, ours+":"+name, "1.0", to, "dependency:"+ours+":"+name)
}

// planned is the catalog after changes.
func planned(content string, changes ...Change) (string, error) {
	plan, err := planManifests(changes, nil, files(map[string]string{catalogFile: content}))
	return string(plan.exact[catalogFile]), err
}

// A catalog edit replaces the version string and no other byte, in every
// spelling of a library, and several changes of one catalog compose.
func TestThePlannedCatalogEdits(t *testing.T) {
	const x = "[libraries]\nx = { module = \"" + ours + ":x\", version.ref = \"qitsX\" }\n"
	for _, c := range []struct {
		name, content string
		changes       []Change
		want          []string // old, new pairs, each once
	}{
		{"a ref among look-alikes", "# qitsX = \"1.0\"\n[metadata]\nqitsX = \"1.0\"\n[versions] # all\nother = \"1.0\"\n  qitsX\t=  \"1.0\"   # qitsX = \"1.0\"\nz = '1.0'\n\n" + x +
			"[bundles]\nqitsX = [\"x\"]\n", []Change{ref("2.0")}, []string{"qitsX\t=  \"1.0\"", "qitsX\t=  \"2.0\""}},
		{"line endings, no last newline", "[versions]\r\nqitsX = '1.0'\r\n" + strings.TrimSpace(x), []Change{ref("2.0")}, []string{"'1.0'", "'2.0'"}},
		{"a ref several own libraries share", "[versions]\nqitsX = \"1.0\"\n" + x + "y = { group = \"" + ours + ".sub\", name = \"y\", version = { ref = \"qitsX\" } }\n",
			[]Change{ref("2.0")}, []string{"\"1.0\"", "\"2.0\""}},
		{"a third party's own ref", "[versions]\nqitsX = \"1.0\"\nz = \"1.0\"\n" + x + "z = { module = \"org.z:z\", version.ref = \"z\" }\n[plugins]\np = { id = \"p\", version.ref = \"z\" }\nq = \"q:1.0\"\n",
			[]Change{ref("2.0")}, []string{"qitsX = \"1.0\"", "qitsX = \"2.0\""}},
		{"a ref already there", "[versions]\nqitsX = \"2.0\"\n" + x, []Change{ref("2.0")}, nil},
		{"every literal of a library", "[libraries]\n# y = \"" + ours + ":y:1.0\"\na = \"" + ours + ":y:1.0\"\nb = { module = \"" + ours + ":y\", version = \"1.1\" }\n" +
			"c = { group = \"" + ours + "\", name = \"y\", version = '1.2' }\nd = { module = \"" + ours + ":y\" }\nz = \"org.z:y:1.0\"\n[libraries.e]\nmodule = \"" + ours + ":y\"\nversion = \"1.3\"\n",
			[]Change{literal("y", "2.0")}, []string{"a = \"" + ours + ":y:1.0", "a = \"" + ours + ":y:2.0", "\"1.1\"", "\"2.0\"", "'1.2'", "'2.0'", "\"1.3\"", "\"2.0\""}},
		{"two changes", "[versions]\nqitsX = \"1.0\"\n" + x + "y = \"" + ours + ":y:1.0\"\n", []Change{ref("2.0"), literal("y", "3.0")},
			[]string{"\"1.0\"", "\"2.0\"", ":y:1.0", ":y:3.0"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			want := c.content
			for i := 0; i < len(c.want); i += 2 {
				if !strings.Contains(want, c.want[i]) {
					t.Fatalf("no %q", c.want[i])
				}
				want = strings.Replace(want, c.want[i], c.want[i+1], 1)
			}
			if got, err := planned(c.content, c.changes...); err != nil || got != want {
				t.Fatalf("%v\n%q\n%q", err, got, want)
			}
		})
	}
}

// What the bump cannot read, or must not move, refuses with the file and
// the reason.
func TestTheCatalogRefusals(t *testing.T) {
	const versions = "[versions]\nqitsX = \"1.0\"\n"
	const x = "[libraries]\nx = { module = \"" + ours + ":x\", version.ref = \"qitsX\" }\n"
	for _, c := range []struct {
		name, content string
		change        Change
		want          string
	}{
		{"oversized", versions + x + strings.Repeat(" ", maxManifestBytes), ref("2"), "is over"},
		{"no TOML", versions + x + "[", ref("2"), "is no TOML the bump reads"},
		{"a key twice", versions + "qitsX = \"1.0\"\n" + x, ref("2"), "is no TOML the bump reads"},
		{"a multi-line string", "[versions]\nqitsX = \"\"\"1.0\"\"\"\n" + x, ref("2"), "holds a multi-line string"},
		{"an escaped version", "[versions]\nqitsX = \"\\u0031.0\"\n" + x, ref("2"), "written in a form the bump does not read"},
		{"a long dotted key", versions + x + strings.Repeat("a.", 1<<18) + "a = 1\n", ref("2"), "is nested too deep"},
		{"deep tables", versions + x + "a = " + strings.Repeat("{\"a\"=", 1<<17), ref("2"), "is nested too deep"},
		{"no such ref", "[versions]\nother = \"1.0\"\n" + x, ref("2"), "[versions] does not define it"},
		{"no versions", x, ref("2"), "[versions] does not define it"},
		{"versions is no table", "versions = \"1.0\"\n" + x, ref("2"), "holds a versions that is no table"},
		{"the ref in two spellings", "[versions]\nqits-x = \"1.0\"\nqits_x = \"1.0\"\n" + strings.Replace(x, "qitsX", "qits-x", 1),
			chg(EcoMaven, catalogFile, ours+":x", "1.0", "2", "property:qits-x"), "also defines qits_x"},
		{"the library reads another", versions + strings.Replace(x, "qitsX", "other", 1), ref("2"), "no library eu.wohlben.qits:x uses it"},
		{"the library holds a literal", versions + "[libraries]\nx = \"" + ours + ":x:1.0\"\n", ref("2"), "no library eu.wohlben.qits:x uses it"},
		{"a third party, version.ref", versions + x + "z = { module = \"org.z:z\", version.ref = \"qitsX\" }\n", ref("2"), "libraries.z uses it for org.z:z, outside"},
		{"a third party, a ref table", versions + x + "z = { module = \"org.z:z\", version = { ref = \"qitsX\" } }\n", ref("2"), "libraries.z uses it for org.z:z, outside"},
		{"a third party, group and name", versions + x + "z = { group = \"org.z\", name = \"z\", version.ref = \"qitsX\" }\n", ref("2"), "libraries.z uses it for org.z:z, outside"},
		{"a third party, its own table", versions + x + "[libraries.z]\nmodule = \"org.z:z\"\nversion.ref = \"qitsX\"\n", ref("2"), "libraries.z uses it for org.z:z, outside"},
		{"a group that only starts like ours", versions + x + "z = { module = \"" + ours + "x:z\", version.ref = \"qitsX\" }\n", ref("2"), "outside the platform's own groups"},
		{"a third party in another spelling", "[versions]\nqits-x = \"1.0\"\n" + strings.Replace(x, "qitsX", "qits-x", 1) + "z = { module = \"org.z:z\", version.ref = \"qits_x\" }\n",
			chg(EcoMaven, catalogFile, ours+":x", "1.0", "2", "property:qits-x"), "libraries.z uses it for org.z:z, outside"},
		{"a plugin", versions + x + "[plugins]\np = { id = \"" + ours + ".p\", version.ref = \"qitsX\" }\n", ref("2"), "plugins.p uses it"},
		{"a plugin, a ref table", versions + x + "[plugins]\np = { id = \"p\", version = { ref = \"qitsX\" } }\n", ref("2"), "plugins.p uses it"},
		{"an unreadable library", versions + x + "z = { version.ref = \"qitsX\" }\n", ref("2"), "holds libraries.z in a form"},
		{"a ref beside a rich version", versions + x + "z = { module = \"org.z:z\", version = { ref = \"qitsX\", strictly = \"1\" } }\n", ref("2"), "holds libraries.z in a form"},
		{"a rich ref", "[versions]\nqitsX = { strictly = \"1.0\" }\n" + x, ref("2"), "is no plain version"},
		{"a range", "[versions]\nqitsX = \"[1.0,2.0)\"\n" + x, ref("2"), "is no plain version"},
		{"a dynamic version", "[versions]\nqitsX = \"1.+\"\n" + x, ref("2"), "is no plain version"},
		{"no such library", versions + x, literal("y", "2"), "pins no version of it"},
		{"a library with no version", "[libraries]\ny.module = \"" + ours + ":y\"\n", literal("y", "2"), "pins no version of it"},
		{"a library that reads a ref", versions + x + "x2 = \"" + ours + ":x:1.0\"\n", literal("x", "2"), "libraries.x of gradle/libs.versions.toml reads version qitsX"},
		{"a rich library", "[libraries]\ny = { module = \"" + ours + ":y\", version = { prefer = \"1.0\" } }\n", literal("y", "2"), "holds no plain version"},
		{"a location of no catalog", versions + x, chg(EcoMaven, catalogFile, ours+":x", "1", "2", "pact-adopt:"+ours+":x"), "no location the bump edits"},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, err := planned(c.content, c.change)
			var refused *Refusal
			if !errors.As(err, &refused) || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), catalogFile) {
				t.Fatal(err)
			}
		})
	}
	if _, err := planManifests([]Change{ref("2")}, nil, files(nil)); err == nil {
		t.Fatal("an unreadable catalog")
	}
}

// A pin the fold's catalog already carries newer is skipped, and one it no
// longer carries is dropped; the poms say nothing of a catalog's pin, nor
// the catalog of a pom's.
func TestPlanBumpSkipsCatalogPins(t *testing.T) {
	const newerRef = "[versions]\nqitsX = \"1.10\"\n[libraries]\nx = { module = \"" + ours + ":x\", version.ref = \"qitsX\" }\n"
	pom := pomOf(dep(ours, "x", "1.0"))
	for _, c := range []struct {
		name, content    string
		change           Change
		skipped, dropped string
	}{
		{"a newer ref", newerRef, ref("1.9"), "the fold pins 1.10, which is newer", ""},
		{"a newer literal", "[libraries]\ny = \"" + ours + ":y:1.10\"\n", literal("y", "1.9"), "the fold pins 1.10, which is newer", ""},
		{"no catalog", "", ref("2.0"), "", "the fold no longer pins it"},
		{"neither the ref nor the library", "[versions]\nz = \"1\"\n", ref("2.0"), "", "the fold no longer pins it"},
		{"no such library", newerRef, literal("y", "2.0"), "", "the fold no longer pins it"},
		{"an older ref", newerRef, ref("1.11"), "", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			in := inputs(c.change)
			fold := map[string]string{"pom.xml": pom}
			in.tree = []string{"pom.xml"}
			if c.content != "" {
				fold[catalogFile], in.tree = c.content, append(in.tree, catalogFile)
			}
			in.read = files(fold)
			rules, err := planBump(in, modulePrefix)
			if err != nil {
				t.Fatal(err)
			}
			skipped, dropped := strings.Join(rules.Skipped, "\n"), strings.Join(rules.Dropped, "\n")
			if (skipped == "") != (c.skipped == "") || !strings.Contains(skipped, c.skipped) || (dropped == "") != (c.dropped == "") || !strings.Contains(dropped, c.dropped) {
				t.Fatalf("%q %q", skipped, dropped)
			}
			if kept := len(rules.Changes) == 1; kept != (c.skipped+c.dropped == "") || kept && strings.Join(rules.Paths, " ") != catalogFile {
				t.Fatalf("%+v", rules)
			}
		})
	}
	// A catalog that names the ref or the library, or that cannot be read, is
	// not dropped: the planning refuses it.
	for name, content := range map[string]string{
		"defined, not used": "[versions]\nqitsX = \"1.0\"\n",
		"used, not defined": "[libraries]\nx = \"" + ours + ":x:1.0\"\n",
		"no TOML":           "[",
	} {
		in := inputs(ref("2.0"))
		in.tree, in.read = []string{catalogFile}, files(map[string]string{catalogFile: content})
		if rules, err := planBump(in, modulePrefix); err == nil || len(rules.Dropped) != 0 {
			t.Errorf("%s: %+v %v", name, rules, err)
		}
	}
	// A pom's pin is dropped though a catalog names the library.
	in := inputs(chg(EcoMaven, "pom.xml", ours+":x", "1", "2", "property:qitsX"))
	in.tree, in.read = []string{"pom.xml", catalogFile}, files(map[string]string{"pom.xml": "<project/>", catalogFile: newerRef})
	if rules, err := planBump(in, modulePrefix); err != nil || len(rules.Dropped) != 1 {
		t.Fatalf("%+v %v", rules, err)
	}
	// A githost that does not answer is waited on.
	in = inputs(ref("2.0"))
	in.tree = []string{catalogFile}
	in.read = func(string) ([]byte, error) { return nil, errors.New("githost down") }
	if _, err := planBump(in, modulePrefix); err == nil || !strings.Contains(err.Error(), "githost down") {
		t.Fatal(err)
	}
}

// The publish step commits the planned catalog, never what the run left.
func TestThePublishHoldsTheCatalogToThePlan(t *testing.T) {
	const fold = "[versions]\nqitsX = \"1.0\"\nz = \"1.0\"\n[libraries]\nx = { module = \"" + ours + ":x\", version.ref = \"qitsX\" }\n"
	const other = "sub/gradle/libs.versions.toml"
	want := strings.Replace(fold, "qitsX = \"1.0\"", "qitsX = \"2.0\"", 1)
	for _, c := range []struct {
		name    string
		run     func(f *fixture)
		refused string
	}{
		{"left as the fold had it", func(*fixture) {}, ""},
		{"edited as planned", func(f *fixture) { f.write(f.wt, catalogFile, want) }, ""},
		{"a third party moved beside", func(f *fixture) { f.write(f.wt, catalogFile, strings.Replace(want, "z = \"1.0\"", "z = \"2.0\"", 1)) },
			"the run left " + catalogFile + " with other content than the planned edit"},
		{"a comment added", func(f *fixture) { f.write(f.wt, catalogFile, fold+"# x\n") },
			"the run left " + catalogFile + " with other content than the planned edit"},
		{"removed", func(f *fixture) { os.Remove(f.wt + "/" + catalogFile) }, "the run left " + catalogFile + " removed"},
		{"a catalog no change names", func(f *fixture) { f.write(f.wt, other, want) }, "the run left " + other + " changed, and no planned edit touches it"},
	} {
		t.Run(c.name, func(t *testing.T) {
			paths := []string{catalogFile, other}
			f := newFixture(t, "dependency-bump", paths, catalogFile, fold, other, fold)
			rules := Rules{Kind: "dependency-bump", Paths: paths, Item: "qits-12", Bump: true, Changes: []Change{ref("2.0")},
				Message: "bump(qits-12): 1 dependencies\n"}
			for k, v := range rules.Env() {
				f.env[k] = v
			}
			c.run(f)
			if c.refused != "" {
				f.refused(1, c.refused)
				return
			}
			if code := f.publish(); code != 0 {
				t.Fatal(f.stderr.String())
			}
			f.holds(f.pushed("dependency-bump", catalogFile), catalogFile, want)
		})
	}
}

// holds checks that commit has exactly content at p, byte for byte.
func (f *fixture) holds(commit, p, content string) {
	f.t.Helper()
	id, err := blobID(strings.NewReader(content), int64(len(content)))
	if err != nil {
		f.t.Fatal(err)
	}
	if got := f.server("rev-parse", commit+":"+p); got != id {
		f.t.Fatalf("%s is\n%s", p, f.show(commit, p))
	}
}

// The catalog of qits-landing-kotlinapp, verbatim: the run leaves it, and
// the commit changes the one line of the tunnel's version (qits-4977).
func TestBumpCatalogFixture(t *testing.T) {
	const from, to = "2026.1222.31043", "2026.1223.120000"
	fold := string(mustRead(t, "testdata/libs.versions.toml"))
	f := newFixture(t, "dependency-bump", nil, catalogFile, fold)
	in := inputs(chg(EcoMaven, catalogFile, ours+":qits-network-access-tunnel", from, to, "property:qitsTunnel"))
	in.tree = []string{catalogFile}
	in.read = files(map[string]string{catalogFile: fold})
	rules, err := planBump(in, modulePrefix)
	if err != nil {
		t.Fatal(err)
	}
	f.runBump(rules)
	if string(mustRead(t, f.wt+"/"+catalogFile)) != fold {
		t.Fatal("the run edited the catalog")
	}
	commit := f.published(rules, catalogFile)
	before := strings.Split(fold, "\n")
	after := strings.Split(fold, "\n")
	changed := 0
	for i, line := range after {
		if line == `qitsTunnel = "`+from+`"` {
			after[i] = `qitsTunnel = "` + to + `"`
			changed++
		}
	}
	if changed != 1 || len(before) != len(after) {
		t.Fatalf("%d lines name the tunnel's version", changed)
	}
	f.holds(commit, catalogFile, strings.Join(after, "\n"))
}

// The kind may commit a catalog, and one that changed runs it again, in the
// root's gradle/ as in any directory's.
func TestTheBumpKindKnowsTheCatalog(t *testing.T) {
	k, _ := KindOf("dependency-bump")
	for _, p := range []string{catalogFile, "app/gradle/libs.versions.toml", "a/b/gradle/libs.versions.toml"} {
		if !(Rules{Paths: k.Paths}).allowed(p) || !touched([]string{p}, k.Inputs) || !isManifest(p) {
			t.Error(p)
		}
	}
	for _, p := range []string{"libs.versions.toml", "xgradle/libs.versions.toml", "gradle/other.versions.toml"} {
		if (Rules{Paths: k.Paths}).allowed(p) || isManifest(p) {
			t.Error(p)
		}
	}
}
