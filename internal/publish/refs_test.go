package publish

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/testkit/gitserver"
)

const (
	routesDir  = "src/testing/browser/freezes"
	routesSite = "/artifacts/docs/docs/@routes/qits-demo"
)

// commitAll makes the request's git store below vol with one commit of files
// and answers its sha. A content that starts with "link:" is a symlink.
func commitAll(t *testing.T, vol string, files map[string]string) string {
	t.Helper()
	src := t.TempDir()
	gitserver.Git(t, src, "init", "-q", "-b", "main")
	for p, content := range files {
		target, link := strings.CutPrefix(content, "link:")
		if !link {
			write(t, filepath.Join(src, p), content)
			continue
		}
		if err := os.MkdirAll(filepath.Dir(filepath.Join(src, p)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(src, p)); err != nil {
			t.Fatal(err)
		}
	}
	gitserver.Git(t, src, "add", "-A", "-f")
	gitserver.Git(t, src, "commit", "-q", "-m", "release")
	gitserver.Git(t, vol, "clone", "-q", "--bare", src, filepath.Join(vol, "git"))
	return gitserver.Git(t, src, "rev-parse", "HEAD")
}

// pages are the frozen pages most tests publish.
func pages() map[string]string {
	return map[string]string{
		"manifest.json": `{"pages":2}`,
		"src/app/[slug]/page.spec.ts/a-dark.html": "<html>dark</html>",
		"src/app/[slug]/page.spec.ts/a.html":      "<html>a</html>",
		"src/app/[slug]/same.html":                "<html>a</html>",
	}
}

func refOf(content string) string {
	return fmt.Sprintf("sha256:%s %d\n", sha([]byte(content)), len(content))
}

func refsTo(files map[string]string) map[string]string {
	out := map[string]string{".baselines/README.md": "# .baselines\n", ".baselines/" + routesDir + "/README.md": "no reference\n"}
	for p, content := range files {
		out[".baselines/"+routesDir+"/"+p+".ref"] = refOf(content)
	}
	return out
}

// hashOfFiles is the content hash of the site when its files are packed.
func hashOfFiles(t *testing.T, files map[string]string) string {
	t.Helper()
	var entries []entry
	for p, content := range files {
		entries = append(entries, entry{name: p, data: []byte(content)})
	}
	hash, err := DocsHash(entries)
	if err != nil {
		t.Fatal(err)
	}
	return hash
}

// routesFixture is a release of an app whose one artifact is its @routes
// site, its commit holding tree.
func routesFixture(t *testing.T, tree map[string]string) *fixture {
	t.Helper()
	vol := t.TempDir()
	wt := filepath.Join(vol, "rel", version)
	if err := os.MkdirAll(wt, 0o755); err != nil {
		t.Fatal(err)
	}
	yml := "contracts:\n  application: qits-demo\n  routes: { from: " + routesDir + " }\n"
	m, blocked, err := DeclareWithRepo([]byte(yml), nil, "qits-demo-app", version, goVersion, modulePrefix)
	if err != nil || len(blocked) != 0 || len(m.Artifacts) != 1 {
		t.Fatalf("%+v %+v %v", m, blocked, err)
	}
	m.CommitSha, m.Repository, m.ProjectSlug = commitAll(t, vol, tree), "qits-demo-app", "qits"
	f := &fixture{vol: vol, wt: wt, env: map[string]string{"QITS_WORKTREE": wt, "QITS_DOMAIN": domain, "QITS_TOKEN": "step-token"}}
	f.tell(m)
	return f
}

// tell gives the steps m.
func (f *fixture) tell(m Manifest) {
	raw, _ := json.Marshal(m)
	f.m, f.env[EnvManifest] = m, string(raw)
}

// fetched puts files where the step `fetch baselines` of an older service
// leaves them.
func (f *fixture) fetched(t *testing.T, files map[string]string) {
	t.Helper()
	for p, content := range files {
		write(t, filepath.Join(f.wt, routesDir, p), content)
	}
}

// docsStore is a store whose newest version of the site has the hash newest,
// and that answers a PUT with status and answer.
type docsStore struct {
	newest, answer string
	status         int
	puts           []*http.Request
	bodies         [][]byte
}

func (s *docsStore) start(t *testing.T) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == routesSite && s.newest != "":
			fmt.Fprintf(w, `{"versions":[{"version":"2026.1201.1","metadata":{"content.hash":%q}}]}`, s.newest)
		case r.Method == http.MethodPut && r.URL.Path == routesSite+"/-/"+version:
			body, _ := io.ReadAll(r.Body)
			s.puts, s.bodies = append(s.puts, r), append(s.bodies, body)
			w.WriteHeader(s.status)
			_, _ = io.WriteString(w, s.answer)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	old := registryBase
	registryBase = func(string) string { return srv.URL }
	t.Cleanup(func() { registryBase = old })
}

// A site whose pages are references is published from the list alone, with
// the hash its packed files would have, whether or not a step fetched the
// pages before.
func TestARoutesSiteIsPublishedFromItsReferences(t *testing.T) {
	for name, fetch := range map[string]bool{"with the fetch step": true, "without the fetch step": false} {
		t.Run(name, func(t *testing.T) {
			f := routesFixture(t, refsTo(pages()))
			if fetch {
				f.fetched(t, pages())
			}
			f.stage(t)
			if names, _ := os.ReadDir(f.dir()); len(names) != 0 {
				t.Fatalf("staged %v", names)
			}
			s := &docsStore{status: http.StatusCreated, newest: "sha256:" + strings.Repeat("0", 64)}
			s.start(t)
			code, out, errs := f.publishNow(t)
			if code != 0 {
				t.Fatal(errs)
			}
			if sum, ok := ParseSummary(out); !ok || len(sum.Artifacts) != 1 || sum.Artifacts[0].Outcome != OutcomePublished {
				t.Fatal(out)
			}
			if len(s.puts) != 1 {
				t.Fatalf("%d PUTs", len(s.puts))
			}
			for k, want := range map[string]string{
				"Content-Type":                         "application/json",
				"Authorization":                        "Bearer step-token",
				"X-Artifacts-Meta-git.commit.hash":     f.m.CommitSha,
				"X-Artifacts-Meta-git.repository.name": "qits-demo-app",
				"X-Artifacts-Meta-qits.project.slug":   "qits",
				"X-Artifacts-Meta-content.hash":        hashOfFiles(t, pages()),
			} {
				if got := s.puts[0].Header.Get(k); got != want {
					t.Errorf("%s: %q, want %q", k, got, want)
				}
			}
			var want docsFiles
			for p, content := range pages() {
				want.Files = append(want.Files, docsFile{Path: p, Sha256: sha([]byte(content)), Size: int64(len(content))})
			}
			slices.SortFunc(want.Files, func(a, b docsFile) int { return strings.Compare(a.Path, b.Path) })
			if raw, _ := json.Marshal(want); !bytes.Equal(raw, s.bodies[0]) {
				t.Fatalf("sent %s\nwant %s", s.bodies[0], raw)
			}
		})
	}
}

func TestAnUnchangedRoutesSiteIsNotSent(t *testing.T) {
	f := routesFixture(t, refsTo(pages()))
	f.stage(t)
	s := &docsStore{status: http.StatusCreated, newest: hashOfFiles(t, pages())}
	s.start(t)
	code, out, errs := f.publishNow(t)
	sum, _ := ParseSummary(out)
	if code != 0 || len(sum.Artifacts) != 1 || sum.Artifacts[0].Outcome != OutcomeUnchanged || sum.Artifacts[0].Since != "2026.1201.1" {
		t.Fatalf("%d %s %s", code, out, errs)
	}
	if len(s.puts) != 0 {
		t.Fatalf("%d PUTs", len(s.puts))
	}
}

// A site whose files are in git is staged and sent as an archive.
func TestARoutesSiteInGitIsSentAsAnArchive(t *testing.T) {
	tree := map[string]string{".baselines/README.md": "# .baselines\n"}
	for p, content := range pages() {
		tree[routesDir+"/"+p] = content
	}
	f := routesFixture(t, tree)
	f.fetched(t, pages())
	f.stage(t)
	s := &docsStore{status: http.StatusCreated}
	s.start(t)
	if code, _, errs := f.publishNow(t); code != 0 {
		t.Fatal(errs)
	}
	if len(s.puts) != 1 || s.puts[0].Header.Get("Content-Type") != "application/gzip" || s.puts[0].Header.Get("X-Artifacts-Meta-content.hash") != hashOfFiles(t, pages()) {
		t.Fatalf("%+v", s.puts)
	}
}

// The list of a large site is over 1 MiB, more than the check's stdout may
// hold.
func TestALargeRoutesSite(t *testing.T) {
	files := map[string]string{}
	for i := range 5400 {
		files[fmt.Sprintf("src/app/routes/projects/[slug]/components/[repo]/release-requests/a-page.browser.spec.ts/state-%04d-desktop-dark.html", i)] = fmt.Sprint("page ", i)
	}
	f := routesFixture(t, refsTo(files))
	f.stage(t)
	s := &docsStore{status: http.StatusCreated}
	s.start(t)
	if code, _, errs := f.publishNow(t); code != 0 {
		t.Fatal(errs)
	}
	if len(s.puts) != 1 || s.puts[0].Header.Get("X-Artifacts-Meta-content.hash") != hashOfFiles(t, files) {
		t.Fatalf("%d PUTs", len(s.puts))
	}
	var sent docsFiles
	if err := json.Unmarshal(s.bodies[0], &sent); err != nil || len(sent.Files) != len(files) || len(s.bodies[0]) <= 1<<20 {
		t.Fatalf("%d files, %d bytes, %v", len(sent.Files), len(s.bodies[0]), err)
	}
}

// The store lacks files: the release fails, names the first of them and the
// command that uploads them.
func TestTheStoreLacksFilesOfARoutesSite(t *testing.T) {
	files := map[string]string{}
	for i := range 7 {
		files[fmt.Sprintf("p%d.html", i)] = fmt.Sprint("page ", i)
	}
	missing := func(n int) string {
		var sums []string
		for i := range n {
			sums = append(sums, sha([]byte(files[fmt.Sprintf("p%d.html", i)])))
		}
		raw, _ := json.Marshal(map[string]any{"message": "no", "missing": sums})
		return string(raw)
	}
	first := sha([]byte("page 0")) + " (p0.html)"
	for name, c := range map[string]struct {
		answer string
		says   []string
		not    string
	}{
		"one":               {missing(1), []string{"lacks 1 file(s)", first + ". Upload them with `qits release-request regenerate --kind screenshot-baselines`"}, "more"},
		"more than shown":   {missing(7), []string{"lacks 7 file(s)", first, "(p4.html), and 2 more."}, "p5.html"},
		"a hash not sent":   {`{"missing":["` + strings.Repeat("e", 64) + `"]}`, []string{strings.Repeat("e", 64) + ". Upload"}, "(" + "p"},
		"an answer of none": {`{"message":"another reason"}`, []string{"answered 422", "another reason"}, "regenerate"},
	} {
		t.Run(name, func(t *testing.T) {
			f := routesFixture(t, refsTo(files))
			f.stage(t)
			s := &docsStore{status: http.StatusUnprocessableEntity, answer: c.answer}
			s.start(t)
			code, _, errs := f.publishNow(t)
			if code != 1 || len(s.puts) != 1 {
				t.Fatalf("exit %d after %d PUTs: %s", code, len(s.puts), errs)
			}
			for _, want := range c.says {
				if !strings.Contains(errs, want) {
					t.Errorf("%q does not say %q", errs, want)
				}
			}
			if strings.Contains(errs, c.not) {
				t.Errorf("%q says %q", errs, c.not)
			}
		})
	}
}

// What the release commit may not hold is refused by the stage step and,
// with no staged file to go by, by the check.
func TestRefusedReferences(t *testing.T) {
	const at = ".baselines/" + routesDir + "/"
	good := refOf("x")
	for name, c := range map[string]struct {
		plant map[string]string
		says  string
	}{
		"no digest":                {map[string]string{at + "bad.html.ref": "hello\n"}, at + "bad.html.ref is no baseline reference"},
		"no size":                  {map[string]string{at + "bad.html.ref": "sha256:" + strings.Repeat("a", 64) + "\n"}, "is no baseline reference"},
		"no newline":               {map[string]string{at + "bad.html.ref": strings.TrimSpace(good)}, "is no baseline reference"},
		"upper case":               {map[string]string{at + "bad.html.ref": "sha256:" + strings.Repeat("A", 64) + " 1\n"}, "is no baseline reference"},
		"two lines":                {map[string]string{at + "bad.html.ref": "sha256:" + strings.Repeat("a", 64) + " 1\n\n"}, "is no baseline reference"},
		"empty":                    {map[string]string{at + "bad.html.ref": ""}, "is no baseline reference"},
		"too long":                 {map[string]string{at + "bad.html.ref": strings.Repeat("a", 200)}, "is no baseline reference"},
		"a size too large":         {map[string]string{at + "bad.html.ref": "sha256:" + strings.Repeat("a", 64) + " 9999999999999999999\n"}, "names a size no file has"},
		"a link":                   {map[string]string{at + "bad.html.ref": "link:other"}, "is no baseline reference"},
		"an unsafe path":           {map[string]string{at + "a b.html.ref": good}, "names an unsafe path"},
		"dots":                     {map[string]string{at + "a..b.ref": good}, "names an unsafe path"},
		"no name":                  {map[string]string{at + ".ref": good}, "names an unsafe path"},
		"files beside refs":        {map[string]string{routesDir + "/b.html": "b"}, "keep the files in git or as references, not both"},
		"a link for the directory": {map[string]string{routesDir: "link:/etc"}, "not both"},
	} {
		t.Run(name, func(t *testing.T) {
			tree := refsTo(pages())
			for p, content := range c.plant {
				tree[p] = content
			}
			f := routesFixture(t, tree)
			f.refused(t, c.says)
		})
	}
}

// refused holds the stage step and the check to a refusal that says says.
func (f *fixture) refused(t *testing.T, says string) {
	t.Helper()
	var out, errs bytes.Buffer
	if code := StageMain(f.getenv, &out, &errs); code != 1 || !strings.Contains(errs.String(), says) {
		t.Errorf("stage %d: %s; want %q", code, errs.String(), says)
	}
	if err := writeRelease(f.vol, version, nil); err != nil {
		t.Fatal(err)
	}
	f.env[EnvStaged] = `{"files":{}}`
	if code, why := f.check(t); code != 1 || !strings.Contains(why, says) {
		t.Errorf("check %d: %s; want %q", code, why, says)
	}
}

// The references are read from the request's own store at the release commit,
// or not at all.
func TestReferencesNeedTheRequestsStore(t *testing.T) {
	t.Run("a commit the store lacks", func(t *testing.T) {
		f := routesFixture(t, refsTo(pages()))
		f.m.CommitSha = strings.Repeat("d", 40)
		f.tell(f.m)
		f.refused(t, "git ls-tree")
	})
	t.Run("no commit", func(t *testing.T) {
		f := routesFixture(t, refsTo(pages()))
		f.m.CommitSha = ""
		f.tell(f.m)
		f.refused(t, "names no release commit")
	})
	t.Run("a link for the store", func(t *testing.T) {
		f := routesFixture(t, refsTo(pages()))
		store := filepath.Join(f.vol, "git")
		if err := os.Rename(store, store+"2"); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(store+"2", store); err != nil {
			t.Fatal(err)
		}
		f.refused(t, "is no directory")
	})
	t.Run("the worktree is not read", func(t *testing.T) {
		f := routesFixture(t, refsTo(pages()))
		write(t, filepath.Join(f.wt, ".baselines", routesDir, "planted.html.ref"), refOf("planted"))
		write(t, filepath.Join(f.wt, routesDir, "planted.html"), "planted")
		files, err := refsOf(f.vol, f.m)
		if err != nil || len(files["a1"]) != len(pages()) {
			t.Fatalf("%+v %v", files, err)
		}
	})
}

// An archive staged by a step that knows no references is refused, not sent.
func TestAStagedArchiveBesideReferencesIsRefused(t *testing.T) {
	f := routesFixture(t, refsTo(pages()))
	f.stage(t)
	write(t, filepath.Join(f.dir(), "a1.tgz"), "x")
	if code, why := f.check(t); code != 1 || !strings.Contains(why, "a1.tgz, which the release does not declare") {
		t.Fatalf("%d %s", code, why)
	}
}

func TestTheListCannotBeWritten(t *testing.T) {
	if _, err := checkRefs(Artifact{ID: "a1"}, []docsFile{{Path: "a"}}, filepath.Join(t.TempDir(), "gone")); err == nil {
		t.Fatal("a list was written into no directory")
	}
}
