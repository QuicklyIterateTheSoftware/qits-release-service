package archetypes

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/automations"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
)

const (
	ownRegistry     = "registry.qits.example.test"
	sourcesRegistry = "registry.qits.sources.example"
	// mirrorBase is where a node mirror serves the registry's paths.
	mirrorBase = "/artifacts/registry"
)

// npmPackages are the packages of the test's lockfiles, by the npm repository
// of the platform's registry that holds each.
var npmPackages = map[string]string{"@qits/ui": "npm", "plain": "npmjs", "@types/x": "npmjs"}

// tarballPath is where the registry serves version 1.0.0 of name.
func tarballPath(name string) string {
	return "/artifacts/npm/" + npmPackages[name] + "/" + name + "/-/" + path.Base(name) + "-1.0.0.tgz"
}

func npmTarball(t *testing.T, name string) []byte {
	t.Helper()
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	tw := tar.NewWriter(gz)
	pkg := []byte(`{"name":"` + name + `","version":"1.0.0"}`)
	if err := tw.WriteHeader(&tar.Header{Name: "package/package.json", Mode: 0o644, Size: int64(len(pkg))}); err != nil {
		t.Fatal(err)
	}
	_, _ = tw.Write(pkg)
	_ = tw.Close()
	_ = gz.Close()
	return b.Bytes()
}

// npmLock is a package.json and its package-lock.json, each package resolved
// from the registry host answers.
func npmLock(t *testing.T, host func(name string) string) (manifest, lock string) {
	t.Helper()
	deps, packages := map[string]string{}, map[string]any{}
	for name := range npmPackages {
		deps[name] = "1.0.0"
		sum := sha512.Sum512(npmTarball(t, name))
		packages["node_modules/"+name] = map[string]string{"version": "1.0.0", "resolved": "https://" + host(name) + tarballPath(name),
			"integrity": "sha512-" + base64.StdEncoding.EncodeToString(sum[:])}
	}
	packages[""] = map[string]any{"name": "app", "version": "1.0.0", "dependencies": deps}
	m, err := json.Marshal(map[string]any{"name": "app", "version": "1.0.0", "dependencies": deps, "scripts": map[string]string{"test:browser": "true"}})
	if err != nil {
		t.Fatal(err)
	}
	l, err := json.Marshal(map[string]any{"name": "app", "version": "1.0.0", "lockfileVersion": 3, "requires": true, "packages": packages})
	if err != nil {
		t.Fatal(err)
	}
	return string(m), string(l)
}

// npmNet is every https host and a node mirror. Each https host answers as a
// platform's registry does, the mirror as the node mirror (qits-3294): also a
// lockfile's path under its registry's own.
type npmNet struct {
	env    []string
	mirror string

	mu    sync.Mutex
	asked []string // "<host> <path>" of each tarball served
	other []string // "<host> <path>" of each request answered 404
}

func (n *npmNet) handler(t *testing.T, mirror bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if mirror {
			p = strings.TrimPrefix(p, mirrorBase)
			if nested, ok := strings.CutPrefix(p, "/artifacts/npm/npmjs/artifacts/npm/"); ok {
				p = "/artifacts/npm/" + nested
			}
		}
		n.mu.Lock()
		defer n.mu.Unlock()
		for name := range npmPackages {
			if p == tarballPath(name) {
				n.asked = append(n.asked, r.Host+" "+p)
				_, _ = w.Write(npmTarball(t, name))
				return
			}
		}
		n.other = append(n.other, r.Host+" "+r.URL.Path)
		http.NotFound(w, r)
	}
}

// everyHTTPSHost has node connect to the test's server for every host's port
// 443. A CONNECT proxy would do it with no hook, but node 24.24 now and then
// drops a TLS connection it makes inside an open tunnel: the request sees the
// handshake's unread answer and takes it for a stale reply (qits-5962,
// nodejs/node#68144). A connection that node dials itself has no such moment.
const everyHTTPSHost = `const { Socket } = require('net');
const connect = Socket.prototype.connect;
Socket.prototype.connect = function (...args) {
  const at = Array.isArray(args[0]) ? args[0] : args; // net passes its arguments as one array
  if (Number(at[0]?.port) === 443) at[0] = { ...at[0], host: '127.0.0.1', port: %d };
  return connect.apply(this, args);
};
`

func newNpmNet(t *testing.T) *npmNet {
	t.Helper()
	n := &npmNet{}
	hosts := httptest.NewTLSServer(n.handler(t, false))
	t.Cleanup(hosts.Close)
	mirror := httptest.NewServer(n.handler(t, true))
	t.Cleanup(mirror.Close)
	n.mirror = mirror.URL
	hook := filepath.Join(t.TempDir(), "every-https-host.cjs")
	if err := os.WriteFile(hook, fmt.Appendf(nil, everyHTTPSHost, hosts.Listener.Addr().(*net.TCPAddr).Port), 0o644); err != nil {
		t.Fatal(err)
	}
	// No retry: a dropped connection is a failure.
	n.env = []string{"HOME=" + t.TempDir(), "npm_config_update_notifier=false",
		"npm_config_fetch_retries=0", "npm_config_strict_ssl=false", "NODE_OPTIONS=--require=" + hook}
	for _, key := range []string{"HTTPS_PROXY", "HTTP_PROXY", "ALL_PROXY", "PROXY"} {
		n.env = append(n.env, key+"=", strings.ToLower(key)+"=")
	}
	n.env = append(n.env, "npm_config_https_proxy=", "npm_config_proxy=")
	return n
}

// npmBin is a directory whose npm and pnpm are the tools' own, not a wrapper of
// the image that sets the registries itself (qits-workspace-oci's). Its npm
// writes the registry and replace-registry-host of each `npm ci` to ci. With no
// real tools asked for, it has no pnpm and its npm installs nothing.
func npmBin(t *testing.T, real bool) (bin, ci string) {
	t.Helper()
	bin = t.TempDir()
	ci = filepath.Join(bin, "ci")
	npm := "exit 0"
	if real {
		npm = ownTool(t, "npm", "npm-cli.js")
		if err := os.WriteFile(filepath.Join(bin, "pnpm"), []byte("#!/bin/sh\n"+ownTool(t, "pnpm", "pnpm.js")+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	script := "#!/bin/sh\n[ \"$1\" != ci ] || echo \"$npm_config_registry $npm_config_replace_registry_host\" >> '" + ci + "'\n" + npm + "\n"
	if err := os.WriteFile(filepath.Join(bin, "npm"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, ci
}

// ownTool is the shell line that runs the tool on PATH that is a link to its
// own script, past any wrapper before it.
func ownTool(t *testing.T, name, script string) string {
	t.Helper()
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if p, err := filepath.EvalSymlinks(filepath.Join(dir, name)); err == nil && filepath.Base(p) == script {
			return `exec node "` + p + `" "$@"`
		}
	}
	t.Fatalf("%s is not on PATH; the ci-slot image has it", name)
	return ""
}

// npmInstall is a script that runs `npm ci`, and where in the tree it does.
type npmInstall struct {
	name, dir string
	step      dsl.PlanStep
}

// npmInstalls are the scripts that install from a package-lock.json.
func npmInstalls(t *testing.T) []npmInstall {
	t.Helper()
	var out []npmInstall
	for _, a := range Names() {
		x, err := Load(a)
		if err != nil {
			t.Fatal(err)
		}
		for phase, steps := range x.Steps {
			for _, s := range steps {
				if strings.Contains(s.Script, "npm ci --") {
					dir := "."
					if strings.Contains(s.Script, "webui_dirs") {
						dir = "webui"
					}
					out = append(out, npmInstall{a, dir, dsl.PlanStep{Phase: phase, Name: s.Name, Script: s.Script}})
				}
			}
		}
	}
	for _, kind := range []string{"screenshot-baselines", "golden-recordings-npm"} {
		k, ok := automations.KindOf(kind)
		if !ok {
			t.Fatalf("no automation %s", kind)
		}
		out = append(out, npmInstall{kind, ".", dsl.PlanStep{Phase: dsl.Automation, Name: kind, Script: k.Script}})
	}
	if len(out) != 6 {
		t.Fatalf("%d scripts run npm ci, want the 4 archetypes' and the 2 automations'", len(out))
	}
	return out
}

func npmTree(t *testing.T, dir, manifest, lock string) string {
	t.Helper()
	tree := t.TempDir()
	files := map[string]string{filepath.Join(dir, "package.json"): manifest, filepath.Join(dir, "package-lock.json"): lock}
	if dir != "." {
		files[".gitmodules"] = "[submodule \"w\"]\n\tpath = " + dir + "\n\turl = ../w.git\n"
	}
	for name, content := range files {
		p := filepath.Join(tree, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return tree
}

// noStepRegistries takes away what the release step that runs these tests was
// itself told, such as its node mirror: a case says what its script is told.
func noStepRegistries(t *testing.T) {
	t.Helper()
	for _, key := range []string{"QITS_NPM_PROXY_URL", "QITS_NPM_REGISTRY_URL", "QITS_GO_MODULE_PREFIX"} {
		t.Setenv(key, "") // puts the old value back at the end
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
	}
}

const toldPrefix = "QITS_GO_MODULE_PREFIX=qits.sources.example"

func throughMirror(mirror string) []string {
	return []string{"QITS_NPM_PROXY_URL=" + mirror + mirrorBase + "/artifacts/npm/npmjs/", "QITS_NPM_REGISTRY_URL=" + mirror + mirrorBase + "/artifacts/npm/npm/"}
}

// On a platform of another domain than the sources' (qits-4826) every npm ci
// installs a lockfile that names the sources' registry, or both registries,
// from the platform's own: with npm itself, straight and through the node
// mirror. The lockfile stays as committed.
func TestNpmInstallsFromThePlatformWhateverTheLockNames(t *testing.T) {
	noStepRegistries(t)
	n := newNpmNet(t)
	manifest, lock := npmLock(t, func(name string) string {
		if name == "plain" { // a mixed lock, as a bump leaves it
			return ownRegistry
		}
		return sourcesRegistry
	})
	bin, _ := npmBin(t, true)
	for _, in := range npmInstalls(t) {
		for host, env := range map[string][]string{ownRegistry: nil, strings.TrimPrefix(n.mirror, "http://"): throughMirror(n.mirror)} {
			n.mu.Lock()
			n.asked, n.other = nil, nil
			n.mu.Unlock()
			tree := npmTree(t, in.dir, manifest, lock)
			out, _, err := tryStep(t, in.step, tree, bin, slices.Concat(n.env, []string{toldPrefix, "npm_config_cache=" + t.TempDir()}, env)...)
			if err != nil {
				t.Errorf("%s from %s: %v\n%s", in.name, host, err, out)
				continue
			}
			var want []string
			for name := range npmPackages {
				want = append(want, host+" "+tarballPath(name))
				if _, err := os.Stat(filepath.Join(tree, in.dir, "node_modules", name, "package.json")); err != nil {
					t.Errorf("%s from %s: %s is not installed: %v", in.name, host, name, err)
				}
			}
			slices.Sort(want)
			n.mu.Lock()
			slices.Sort(n.asked)
			if !slices.Equal(n.asked, want) || slices.ContainsFunc(n.other, func(r string) bool { return strings.HasPrefix(r, sourcesRegistry) }) {
				t.Errorf("%s from %s: fetched %q and asked %q, want %q", in.name, host, n.asked, n.other, want)
			}
			n.mu.Unlock()
			if b, err := os.ReadFile(filepath.Join(tree, in.dir, "package-lock.json")); err != nil || string(b) != lock {
				t.Errorf("%s from %s rewrote the lockfile: %v", in.name, host, err)
			}
		}
	}
}

// A replaced host does not loosen the lock: a tarball of another content than
// the lock's integrity is refused.
func TestNpmStillChecksTheLocksIntegrity(t *testing.T) {
	noStepRegistries(t)
	n := newNpmNet(t)
	manifest, lock := npmLock(t, func(string) string { return sourcesRegistry })
	sum := sha512.Sum512(npmTarball(t, "plain"))
	other := sha512.Sum512([]byte("another tarball"))
	lock = strings.Replace(lock, base64.StdEncoding.EncodeToString(sum[:]), base64.StdEncoding.EncodeToString(other[:]), 1)
	bin, _ := npmBin(t, true)
	in := npmInstalls(t)[0]
	for name, env := range map[string][]string{"straight": nil, "through the mirror": throughMirror(n.mirror)} {
		out, _, err := tryStep(t, in.step, npmTree(t, in.dir, manifest, lock), bin, slices.Concat(n.env, []string{toldPrefix, "npm_config_cache=" + t.TempDir()}, env)...)
		if err == nil || !strings.Contains(out, "EINTEGRITY") {
			t.Errorf("%s: %v\n%s", name, err, out)
		}
	}
}

// What npm ci is told: with no module prefix told, what it always was.
func TestNpmReplacesTheRegistryHost(t *testing.T) {
	noStepRegistries(t)
	const own = "https://" + ownRegistry + "/"
	mirror := "http://10.0.0.1:47380"
	manifest, lock := npmLock(t, func(string) string { return ownRegistry })
	public := []string{"QITS_NPM_PROXY_URL=" + own + "artifacts/npm/npmjs/", "QITS_NPM_REGISTRY_URL=" + own + "artifacts/npm/npm/"}
	for _, in := range npmInstalls(t) {
		for _, c := range []struct {
			name, want string
			env        []string
		}{
			{"untold", own + "artifacts/npm/npmjs/ npmjs", nil},
			{"untold, the platform's addresses", own + "artifacts/npm/npmjs/ npmjs", public},
			{"untold, the node mirror", mirror + mirrorBase + "/artifacts/npm/npmjs/ always", throughMirror(mirror)},
			{"told", own + " always", []string{toldPrefix}},
			{"told, the platform's addresses", own + " always", append([]string{toldPrefix}, public...)},
			{"told, the node mirror", mirror + mirrorBase + "/artifacts/npm/npmjs/ always", append([]string{toldPrefix}, throughMirror(mirror)...)},
		} {
			bin, ci := npmBin(t, false)
			out, _, err := tryStep(t, in.step, npmTree(t, in.dir, manifest, lock), bin, c.env...)
			if err != nil {
				t.Fatalf("%s, %s: %v\n%s", in.name, c.name, err, out)
			}
			if b, _ := os.ReadFile(ci); string(b) != c.want+"\n" {
				t.Errorf("%s, %s: npm ci ran with %q, want %q", in.name, c.name, b, c.want)
			}
		}
	}
}

// An app's image runs npm ci in its Dockerfile, which takes the registry and
// replace-registry-host as build args: the same values as the step's own.
func TestAnAppsImageBuildReplacesTheRegistryHost(t *testing.T) {
	noStepRegistries(t)
	const own = "https://" + ownRegistry + "/"
	a, err := Load("app")
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(a.Steps[dsl.Publish], func(s dsl.Step) bool { return strings.Contains(s.Script, "buildctl build") })
	if i < 0 {
		t.Fatal("app builds no image")
	}
	step := dsl.PlanStep{Phase: dsl.Publish, Name: a.Steps[dsl.Publish][i].Name, Script: a.Steps[dsl.Publish][i].Script}
	release := "archetype: app\nartifacts:\n  - { type: docker, name: qits/x, sbom: .sbom/sbom.json }\n  - { type: docs, name: \"@sourcemaps/x\" }\n"
	for _, c := range []struct {
		name, registry, replace string
		env                     []string
	}{
		{"untold", own + "artifacts/npm/npmjs/", "npmjs", nil},
		{"told", own, "always", []string{toldPrefix}},
		{"told, the node mirror", "http://10.0.0.1:47380" + mirrorBase + "/artifacts/npm/npmjs/", "always", append([]string{toldPrefix}, throughMirror("http://10.0.0.1:47380")...)},
	} {
		bin := fakeTools(t, "buildctl", "npm")
		// The step ends at the empty sourcemaps export of the fake builder, after both builds.
		out, _, err := tryStep(t, step, repoDir(t, release, false), bin, append([]string{"QITS_IMAGE_REPOSITORY=qits", "QITS_PUBLISH_TOKEN_COMMAND="}, c.env...)...)
		if err == nil || !strings.Contains(out, "holds no .map file") {
			t.Fatalf("%s: %v\n%s", c.name, err, out)
		}
		b, _ := os.ReadFile(filepath.Join(bin, "buildctl.calls"))
		for _, want := range []string{"build-arg:QITS_NPM_PROXY_URL=" + c.registry + " ", "build-arg:QITS_NPM_REPLACE_REGISTRY_HOST=" + c.replace + " "} {
			if strings.Count(string(b), want) != 2 {
				t.Errorf("%s: the two builds lack %q:\n%s", c.name, want, b)
			}
		}
	}
}
