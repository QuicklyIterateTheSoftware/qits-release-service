// Package gitserver is a githost's git over HTTPS for tests: git
// http-backend behind a TLS server that admits one bearer as the basic-auth
// password, as the githost admits a step's token. A step's checkout runs
// against it for real. NewMirror is a node's git mirror beside it: plain
// HTTP, no authentication, read-only.
package gitserver

import (
	"crypto/subtle"
	"encoding/pem"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// Token is the bearer the server admits.
const Token = "eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiJxaXRzLXJlbGVhc2UifQ.c2lnbmF0dXJl"

// Served is one request the server answered.
type Served struct {
	Path       string
	Authorized bool
	// Credential says the request carried any Authorization header.
	Credential bool
	// Bytes is the size of the answer's body.
	Bytes int
}

// Server is a git host over HTTPS.
type Server struct {
	// URL is the origin: https://127.0.0.1:<port>.
	URL string
	// CAFile is the server certificate, for GIT_SSL_CAINFO.
	CAFile string
	// Root holds the bare repositories, <project>/<name>.
	Root string

	mu     sync.Mutex
	served []Served
	down   int
	// bound are tokens that reach one repository each: token to
	// <project>/<name>.
	bound map[string]string
}

// Bind admits token for project/name alone, as the githost admits a token
// bound to one repository.
func (s *Server) Bind(token, project, name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.bound == nil {
		s.bound = map[string]string{}
	}
	s.bound[token] = project + "/" + name
}

// Unbind admits a bound token no more, as the githost refuses a deleted one.
func (s *Server) Unbind(token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.bound, token)
}

// Unavailable makes the next n requests answer 503, as a githost does while
// it is redeployed.
func (s *Server) Unavailable(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.down = n
}

// New starts a server for the test.
func New(t testing.TB) *Server {
	t.Helper()
	return start(t, true)
}

// NewMirror starts a node mirror for the test: plain HTTP at
// http://127.0.0.1:<port>, every request served without a credential, and
// no push. CAFile is empty.
func NewMirror(t testing.TB) *Server {
	t.Helper()
	return start(t, false)
}

func start(t testing.TB, githost bool) *Server {
	t.Helper()
	exe, err := exec.Command("git", "--exec-path").Output()
	if err != nil {
		t.Fatal("git is needed: ", err)
	}
	s := &Server{Root: t.TempDir()}
	backend := &cgi.Handler{
		Path: filepath.Join(strings.TrimSpace(string(exe)), "git-http-backend"),
		Root: "/git",
		Env:  []string{"GIT_PROJECT_ROOT=" + s.Root, "GIT_HTTP_EXPORT_ALL=1", "GIT_CONFIG_NOSYSTEM=1", "HOME=" + s.Root},
	}
	if !githost {
		// The node mirror's own settings: partial clones served, pushes refused.
		backend.Env = append(backend.Env, "GIT_CONFIG_COUNT=2", "GIT_CONFIG_KEY_0=uploadpack.allowFilter",
			"GIT_CONFIG_VALUE_0=true", "GIT_CONFIG_KEY_1=http.receivepack", "GIT_CONFIG_VALUE_1=false")
	}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, password, ok := r.BasicAuth()
		authorized := ok && subtle.ConstantTimeCompare([]byte(password), []byte(Token)) == 1
		counted := &counter{ResponseWriter: w}
		s.mu.Lock()
		if repo, bound := s.bound[password]; ok && bound && strings.HasPrefix(r.URL.Path, "/git/"+repo+"/") {
			authorized = true
		}
		down := s.down > 0
		if down {
			s.down--
		}
		s.mu.Unlock()
		if down {
			w.WriteHeader(http.StatusServiceUnavailable)
		} else if authorized || !githost {
			backend.ServeHTTP(counted, r)
		} else {
			w.Header().Set("WWW-Authenticate", `Basic realm="githost"`)
			w.WriteHeader(http.StatusUnauthorized)
		}
		s.mu.Lock()
		s.served = append(s.served, Served{Path: r.URL.RequestURI(), Authorized: authorized,
			Credential: r.Header.Get("Authorization") != "", Bytes: counted.n})
		s.mu.Unlock()
	})
	if !githost {
		srv := httptest.NewServer(handler)
		t.Cleanup(srv.Close)
		s.URL = srv.URL
		return s
	}
	srv := httptest.NewTLSServer(handler)
	t.Cleanup(srv.Close)
	s.URL = srv.URL
	s.CAFile = filepath.Join(t.TempDir(), "ca.pem")
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	if err := os.WriteFile(s.CAFile, ca, 0o600); err != nil {
		t.Fatal(err)
	}
	return s
}

type counter struct {
	http.ResponseWriter
	n int
}

func (c *counter) Write(b []byte) (int, error) {
	n, err := c.ResponseWriter.Write(b)
	c.n += n
	return n, err
}

// Served are the requests answered so far.
func (s *Server) Served() []Served {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Served(nil), s.served...)
}

// Repo is a repository on the server and a working clone to commit from.
type Repo struct {
	// URL is its address on the server: <origin>/git/<project>/<name>.
	URL  string
	bare string
	work string
	t    testing.TB
}

// Repo makes project/name with main at a first commit.
func (s *Server) Repo(t testing.TB, project, name string) *Repo {
	t.Helper()
	r := &Repo{URL: s.URL + "/git/" + project + "/" + name, bare: filepath.Join(s.Root, project, name), work: t.TempDir(), t: t}
	Git(t, "", "init", "--quiet", "--bare", "-b", "main", r.bare)
	Git(t, r.work, "init", "--quiet", "-b", "main", ".")
	r.Commit("main", "README.md", "a repository\n")
	return r
}

// Commit writes path on branch (made off main when it is new), commits and
// pushes it, and answers the commit.
func (r *Repo) Commit(branch, path, content string) string {
	r.t.Helper()
	return r.CommitMode(branch, path, content, 0o644)
}

// CommitMode is Commit with the file's mode: 0o755 commits an executable.
func (r *Repo) CommitMode(branch, path, content string, mode os.FileMode) string {
	r.t.Helper()
	if Git(r.t, r.work, "rev-parse", "--verify", "--quiet", "HEAD^{commit}") != "" {
		if Git(r.t, r.work, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch) != "" {
			Git(r.t, r.work, "checkout", "--quiet", branch)
		} else {
			Git(r.t, r.work, "checkout", "--quiet", "-b", branch, "main")
		}
	}
	file := filepath.Join(r.work, path)
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(content), mode); err != nil {
		r.t.Fatal(err)
	}
	if err := os.Chmod(file, mode); err != nil {
		r.t.Fatal(err)
	}
	Git(r.t, r.work, "add", "--", path)
	Git(r.t, r.work, "commit", "--quiet", "-m", "change "+path)
	Git(r.t, r.work, "push", "--quiet", "--force", r.bare, "HEAD:refs/heads/"+branch)
	return Git(r.t, r.work, "rev-parse", "HEAD")
}

// Remove deletes path on branch, commits and pushes it, and answers the
// commit.
func (r *Repo) Remove(branch, path string) string {
	r.t.Helper()
	Git(r.t, r.work, "checkout", "--quiet", branch)
	Git(r.t, r.work, "rm", "--quiet", "--", path)
	Git(r.t, r.work, "commit", "--quiet", "-m", "remove "+path)
	Git(r.t, r.work, "push", "--quiet", "--force", r.bare, "HEAD:refs/heads/"+branch)
	return Git(r.t, r.work, "rev-parse", "HEAD")
}

// Gitlink pins path on branch to the commit sha of another repository, as
// a submodule, commits and pushes it, and answers the commit. The
// .gitmodules entry is the caller's (Commit).
func (r *Repo) Gitlink(branch, path, sha string) string {
	r.t.Helper()
	if Git(r.t, r.work, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch) != "" {
		Git(r.t, r.work, "checkout", "--quiet", branch)
	} else {
		Git(r.t, r.work, "checkout", "--quiet", "-b", branch, "main")
	}
	Git(r.t, r.work, "update-index", "--add", "--cacheinfo", "160000,"+sha+","+path)
	Git(r.t, r.work, "commit", "--quiet", "-m", "pin "+path)
	Git(r.t, r.work, "push", "--quiet", "--force", r.bare, "HEAD:refs/heads/"+branch)
	return Git(r.t, r.work, "rev-parse", "HEAD")
}

// Mirror makes project/name on s a mirror of r as it is now, as the node
// mirror clones a repository: every ref, kept until Mirror is called again.
func (s *Server) Mirror(t testing.TB, r *Repo, project, name string) string {
	t.Helper()
	dir := filepath.Join(s.Root, project, name)
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	Git(t, "", "clone", "--quiet", "--mirror", "--", r.bare, dir)
	return dir
}

// Tag tags the working clone's HEAD and pushes the tag.
func (r *Repo) Tag(name string) {
	r.t.Helper()
	Git(r.t, r.work, "tag", name)
	Git(r.t, r.work, "push", "--quiet", r.bare, "refs/tags/"+name)
}

// Head is where branch stands on the server.
func (r *Repo) Head(branch string) string {
	r.t.Helper()
	return Git(r.t, r.bare, "rev-parse", "refs/heads/"+branch)
}

// Rename gives the repository another name in its project: the server
// answers its old address no more, as the githost does.
func (r *Repo) Rename(name string) {
	r.t.Helper()
	bare := filepath.Join(filepath.Dir(r.bare), name)
	if err := os.Rename(r.bare, bare); err != nil {
		r.t.Fatal(err)
	}
	r.bare, r.URL = bare, r.URL[:strings.LastIndexByte(r.URL, '/')+1]+name
}

// Bare is the repository's directory on the server.
func (r *Repo) Bare() string { return r.bare }

// Git runs git in dir with a clean configuration and answers its output,
// trimmed. A failure ends the test, except for rev-parse --verify, which
// answers "".
func Git(t testing.TB, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = Env(t)
	out, err := cmd.Output()
	if err != nil {
		if len(args) > 1 && args[0] == "rev-parse" && args[1] == "--verify" {
			return ""
		}
		msg := ""
		if ee, ok := err.(*exec.ExitError); ok {
			msg = string(ee.Stderr)
		}
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, msg)
	}
	return strings.TrimSpace(string(out))
}

// Env is a clean environment for git: no system or user configuration, and
// a committer.
func Env(t testing.TB) []string {
	return []string{"PATH=/usr/local/bin:/usr/bin:/bin", "HOME=" + t.TempDir(), "GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t"}
}
