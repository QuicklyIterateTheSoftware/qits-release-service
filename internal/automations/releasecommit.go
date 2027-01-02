package automations

import (
	"bytes"
	"compress/gzip"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	rel "qits.wohlben.eu/qits-release-service/internal/release"
	"qits.wohlben.eu/qits-release-service/internal/reports"
	"qits.wohlben.eu/qits-release-service/internal/tool"
)

// The release commit step (qits-3545, pipeline runner): the release
// commit is made in the request's object store and pushed from there, in
// place of the githost's commits API. It is a platform step of the tools
// image in the checkout phase (the preparer, where the store is, one store
// writer at a time) with a token whose only git ref is the fold branch:
//
//  1. With the token, it fetches the fold branch into the store, never the
//     whole history into an empty one (fetchFold).
//  2. The branch must stand at the fold, or at a release commit on it (one
//     parent, the fold, a release( subject). One with this release's
//     message is this release's own, written by an earlier run whose answer
//     was lost: it is taken as it is, and nothing is pushed again.
//  3. It makes the plan's edits again from the fold's tree in the store
//     (release.Bump) and refuses unless each file's size and SHA-256 are
//     the plan's, writes the commit with the release author, and pushes it
//     with a lease on what the branch stood at, so two runs never stack two
//     commits. The store keeps the fold branch at it.
//
// The service then checks the branch at the githost (parent, paths,
// content) as it checks a commit the githost wrote.

// ReleaseCommitCommand is the release commit step's command.
const ReleaseCommitCommand = "release-commit"

// What the release commit step is told beyond any step's.
const (
	// EnvReleaseEdits is the plan's edits as JSON: [{path, bytes, sha256}].
	EnvReleaseEdits = "QITS_RELEASE_EDITS"
	// EnvReleaseRequest is the request's qualified id, for the message.
	EnvReleaseRequest = "QITS_RELEASE_REQUEST"
	// EnvReleaseFilesURL is the nonce-authenticated endpoint serving generated
	// docs/release-notes/<version>/* files for the release commit (qits-6230).
	EnvReleaseFilesURL = "QITS_RELEASE_FILES_URL"
)

const (
	releaseFilesFetchTimeout = 30 * time.Second
	releaseFilesFetchTries   = 3
	maxReleaseFilesResponse  = 8 << 20
)

var releaseFilesRetryPause = time.Second

var (
	releaseWorktreeRule = regexp.MustCompile(`^(/[A-Za-z0-9_-][A-Za-z0-9._-]*)+/rel/[A-Za-z0-9_-][A-Za-z0-9._-]{0,99}$`)
	qualifiedRule       = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,78}-rr-[0-9]{1,18}$`)
)

// maxEdits bounds the plan's edits a step takes.
const maxEdits = 200

// ReleaseCommitMain is the release commit step.
func ReleaseCommitMain(getenv func(string) string, stdout, stderr io.Writer) int {
	wt, fold, branch := getenv("QITS_WORKTREE"), getenv("QITS_CI_SHA"), getenv("QITS_CI_BRANCH")
	version, qid := getenv("QITS_VERSION"), getenv(EnvReleaseRequest)
	if ca := getenv("GIT_SSL_CAINFO"); ca != "" && filepath.IsAbs(ca) && filepath.Clean(ca) == ca && !strings.HasPrefix(ca, volumeOf(wt)) {
		caFile = ca
	}
	refuse := func(format string, args ...any) int {
		fmt.Fprintf(stderr, "qits-release: "+format+"\n", args...)
		return 2
	}
	var edits []rel.Edit
	switch {
	case !releaseWorktreeRule.MatchString(wt) || filepath.Clean(wt) != wt:
		return refuse("QITS_WORKTREE is no release worktree")
	case !shaRule.MatchString(fold):
		return refuse("QITS_CI_SHA is no commit")
	case !foldRule.MatchString(branch):
		return refuse("QITS_CI_BRANCH is no fold branch rel/<request>/fold")
	case !qualifiedRule.MatchString(qid):
		return refuse("%s is no request's qualified id", EnvReleaseRequest)
	case json.Unmarshal([]byte(getenv(EnvReleaseEdits)), &edits) != nil || len(edits) == 0 || len(edits) > maxEdits:
		return refuse("%s names no edits of a release commit", EnvReleaseEdits)
	}
	if _, ok := rel.TimeOf(version); !ok {
		return refuse("QITS_VERSION is no release version")
	}
	remote, header, err := remoteOf(getenv)
	if err != nil {
		return refuse("%s", err.Error())
	}
	r := &repo{dir: storeOf(wt), timeout: 10 * time.Minute}
	// The fold's checkout made the store; a volume made anew has none yet.
	if _, err := os.Stat(filepath.Join(r.dir, "HEAD")); err != nil {
		if err := os.MkdirAll(r.dir, 0o755); err != nil {
			fmt.Fprintln(stderr, "qits-release: the request's object store could not be made: "+err.Error())
			return 1
		}
		if _, err := r.git(nil, "init", "--quiet", "--bare", "--template=", r.dir); err != nil {
			fmt.Fprintln(stderr, "qits-release: the request's object store could not be made: "+err.Error())
			return 1
		}
	}
	withToken := tokenEnv(remote, header)
	msg := rel.Message(version, qid)
	ref := "refs/heads/" + branch

	// 1. The fold branch, from the githost, into the store.
	const foldRef = "refs/qits/release/fold"
	if err := r.fetchFold(withToken, remote, ref, foldRef, stderr); err != nil {
		fmt.Fprintln(stderr, "qits-release: the fold branch could not be fetched from the githost: "+redact(err.Error()))
		return ExitPushRefused
	}
	out, err := r.git(nil, "rev-parse", "--verify", foldRef+"^{commit}")
	if err != nil {
		fmt.Fprintln(stderr, "qits-release: "+err.Error())
		return 1
	}
	head := strings.TrimSpace(string(out))

	// 2. Where it stands.
	if head != fold {
		parents, subject, err := commitOf(r, head)
		if err != nil || !slices.Equal(parents, []string{fold}) || !strings.HasPrefix(subject, "release(") {
			fmt.Fprintf(stderr, "qits-release: superseded: %s stands at %s, neither the fold %s nor a release commit on it\n", branch, short12(head), short12(fold))
			return ExitSuperseded
		}
		if subject == msg {
			if _, err := r.git(nil, "update-ref", ref, head); err != nil {
				fmt.Fprintln(stderr, "qits-release: "+err.Error())
				return 1
			}
			fmt.Fprintf(stdout, "qits-release: %s already stands at this release's commit %s; nothing is pushed\n", branch, head)
			return 0
		}
	}

	// 3. The commit, and the push.
	commit, err := buildRelease(r, fold, version, msg, edits, getenv(EnvReleaseFilesURL), getenv(tool.EnvNonce))
	if err != nil {
		fmt.Fprintln(stderr, "qits-release: the release commit is refused: "+err.Error())
		return 1
	}
	if _, err := r.gitWith(withToken, "push", "--quiet", "--no-verify", "--force-with-lease="+ref+":"+head, remote, commit+":"+ref); err != nil {
		fmt.Fprintln(stderr, "qits-release: the githost did not take the push of "+commit+" to "+branch+": "+redact(err.Error()))
		return ExitPushRefused
	}
	if _, err := r.git(nil, "update-ref", ref, commit); err != nil {
		fmt.Fprintln(stderr, "qits-release: "+err.Error())
		return 1
	}
	fmt.Fprintf(stdout, "qits-release: pushed the release commit %s of %s to %s (fold %s)\n", commit, version, branch, short12(fold))
	return 0
}

// commitOf reads a commit's parents and its message's first line.
func commitOf(r *repo, sha string) ([]string, string, error) {
	raw, err := r.git(nil, "cat-file", "commit", sha)
	if err != nil {
		return nil, "", err
	}
	head, msg, _ := strings.Cut(string(raw), "\n\n")
	var parents []string
	for _, line := range strings.Split(head, "\n") {
		if p, ok := strings.CutPrefix(line, "parent "); ok {
			parents = append(parents, p)
		}
	}
	subject, _, _ := strings.Cut(msg, "\n")
	return parents, subject, nil
}

// buildRelease makes the plan's edits from the fold's tree in the store,
// fetches any generated docs/release-notes/<version>/* files from filesURL
// using nonce, checks every path and digest against want, and commits them
// onto the fold.
func buildRelease(r *repo, fold, version, msg string, want []rel.Edit, filesURL, nonce string) (string, error) {
	out, err := r.git(nil, "ls-tree", "-r", "-z", "--full-tree", fold)
	if err != nil {
		return "", fmt.Errorf("the store lacks the fold %s", short12(fold))
	}
	modes := map[string]string{}
	var paths []string
	for _, line := range bytes.Split(out, []byte{0}) {
		head, p, ok := strings.Cut(string(line), "\t")
		if f := strings.Fields(head); ok && len(f) == 3 {
			modes[p] = f[0]
			paths = append(paths, p)
		}
	}
	read := func(p string) ([]byte, error) {
		if _, ok := modes[p]; !ok {
			return nil, fmt.Errorf("the fold has no %s", p)
		}
		return r.git(nil, "cat-file", "blob", fold+":"+p)
	}
	content, err := rel.Bump(paths, read, version)
	if err != nil {
		return "", err
	}
	needsGenerated := false
	for _, e := range want {
		if _, ok := content[e.Path]; !ok {
			needsGenerated = true
			break
		}
	}
	if needsGenerated {
		extra, err := fetchReleaseCommitFiles(filesURL, nonce, version)
		if err != nil {
			return "", err
		}
		for p, body := range extra {
			if !rel.IsReleaseNotesFile(version, p) {
				return "", fmt.Errorf("generated release file %q is not under %s", p, rel.ReleaseNotesPrefix(version))
			}
			if _, exists := content[p]; exists {
				return "", fmt.Errorf("generated release file %q collides with a manifest edit", p)
			}
			content[p] = []byte(body)
		}
	}
	sort.Slice(want, func(i, j int) bool { return want[i].Path < want[j].Path })
	if got := rel.Edits(content); !slices.Equal(got, want) {
		return "", fmt.Errorf("the release commit files differ from the plan: %d file(s) made, %d planned", len(got), len(want))
	}
	work, err := os.MkdirTemp("", "qits-release-commit-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(work)
	r.env = []string{"GIT_INDEX_FILE=" + filepath.Join(work, "index")}
	defer func() { r.env = nil }()
	if _, err := r.git(nil, "read-tree", fold); err != nil {
		return "", err
	}
	var info bytes.Buffer
	for _, e := range want {
		mode, ok := modes[e.Path]
		if ok {
			if mode != "100644" && mode != "100755" {
				return "", fmt.Errorf("%s is no file of the fold", e.Path)
			}
		} else if rel.IsReleaseNotesFile(version, e.Path) {
			mode = "100644"
		} else {
			return "", fmt.Errorf("%s is no file of the fold", e.Path)
		}
		id, err := r.git(content[e.Path], "hash-object", "-w", "--no-filters", "--stdin")
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&info, "%s %s\t%s\x00", mode, strings.TrimSpace(string(id)), e.Path)
	}
	if _, err := r.git(info.Bytes(), "update-index", "-z", "--index-info"); err != nil {
		return "", err
	}
	tree, err := r.git(nil, "write-tree")
	if err != nil {
		return "", err
	}
	a := rel.Author
	r.env = append(r.env, "GIT_AUTHOR_NAME="+a.Name, "GIT_AUTHOR_EMAIL="+a.Email, "GIT_COMMITTER_NAME="+a.Name, "GIT_COMMITTER_EMAIL="+a.Email)
	sha, err := r.git([]byte(msg+"\n"), "commit-tree", strings.TrimSpace(string(tree)), "-p", fold, "-F", "-")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(sha)), nil
}

// fetchReleaseCommitFiles downloads the generated docs/release-notes/<version>/*
// files from the service using the running step's nonce, retrying transient errors.
func fetchReleaseCommitFiles(address, nonce, version string) (map[string]string, error) {
	if strings.TrimSpace(address) == "" {
		return nil, fmt.Errorf("%s is not set for generated release files", EnvReleaseFilesURL)
	}
	if !tool.IsNonce(nonce) {
		return nil, fmt.Errorf("%s is not set for generated release files", tool.EnvNonce)
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if caFile != "" {
		pem, err := os.ReadFile(caFile)
		if err != nil {
			return nil, fmt.Errorf("reading CA %s: %w", caFile, err)
		}
		pool, _ := x509.SystemCertPool()
		if pool == nil {
			pool = x509.NewCertPool()
		}
		pool.AppendCertsFromPEM(pem)
		transport.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	}
	client := &http.Client{
		Timeout:       releaseFilesFetchTimeout,
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	var lastErr error
	for attempt := range releaseFilesFetchTries {
		if attempt > 0 {
			time.Sleep(releaseFilesRetryPause * time.Duration(attempt))
		}
		req, err := http.NewRequest(http.MethodGet, address, nil)
		if err != nil {
			return nil, fmt.Errorf("fetching release commit files: %w", err)
		}
		req.Header.Set(reports.NonceHeader, nonce)
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Accept-Encoding", "gzip")
		res, err := client.Do(req)
		if err != nil {
			lastErr = fmt.Errorf("fetching release commit files: %w", err)
			continue
		}
		var body io.Reader = io.LimitReader(res.Body, maxReleaseFilesResponse+1)
		if strings.EqualFold(res.Header.Get("Content-Encoding"), "gzip") {
			gz, gzErr := gzip.NewReader(res.Body)
			if gzErr != nil {
				_ = res.Body.Close()
				return nil, fmt.Errorf("decompressing release commit files: %w", gzErr)
			}
			body = io.LimitReader(gz, maxReleaseFilesResponse+1)
			raw, readErr := io.ReadAll(body)
			_ = gz.Close()
			_ = res.Body.Close()
			if readErr != nil {
				lastErr = fmt.Errorf("reading release commit files: %w", readErr)
				continue
			}
			if res.StatusCode != http.StatusOK {
				lastErr = releaseFilesStatusErr(res.StatusCode, raw)
				if res.StatusCode >= 500 || res.StatusCode == http.StatusTooManyRequests {
					continue
				}
				return nil, lastErr
			}
			return parseReleaseCommitFiles(raw, version)
		}
		raw, readErr := io.ReadAll(body)
		_ = res.Body.Close()
		if readErr != nil {
			lastErr = fmt.Errorf("reading release commit files: %w", readErr)
			continue
		}
		if res.StatusCode != http.StatusOK {
			lastErr = releaseFilesStatusErr(res.StatusCode, raw)
			if res.StatusCode >= 500 || res.StatusCode == http.StatusTooManyRequests {
				continue
			}
			return nil, lastErr
		}
		return parseReleaseCommitFiles(raw, version)
	}
	return nil, lastErr
}

func releaseFilesStatusErr(status int, raw []byte) error {
	var refused struct{ Message string }
	_ = json.Unmarshal(raw, &refused)
	if refused.Message != "" {
		return fmt.Errorf("the service answered %d for release commit files: %.300s", status, refused.Message)
	}
	return fmt.Errorf("the service answered %d for release commit files", status)
}

func parseReleaseCommitFiles(raw []byte, version string) (map[string]string, error) {
	if len(raw) > maxReleaseFilesResponse {
		return nil, fmt.Errorf("release commit files response exceeds %d bytes", maxReleaseFilesResponse)
	}
	var payload struct {
		Version string            `json:"version"`
		Files   map[string]string `json:"files"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, fmt.Errorf("decoding release commit files: %w", err)
	}
	if payload.Version != version {
		return nil, fmt.Errorf("release commit files version %q does not match %q", payload.Version, version)
	}
	return payload.Files, nil
}

func short12(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}
