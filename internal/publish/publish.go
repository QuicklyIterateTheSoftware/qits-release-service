package publish

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"qits.wohlben.eu/qits-release-service/internal/tool"
	"regexp"
	"slices"
	"strings"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/release"
	"qits.wohlben.eu/qits-release-service/internal/strict"
)

// The publish step (PublishMain): a 0-MB platform step of the tools image
// with a token of its own (qits:ci-run, its repository claim the
// request's). Its order keeps the token away from anything the volume
// holds:
//
//  1. It makes a directory of its own in the container's /tmp and runs the
//     check (CheckMain) as a child with a cleared environment: no token.
//     The check alone reads the volume, as files; it holds them to the
//     manifest and copies what passes into that directory.
//  2. With the token, it reads only that directory: it hashes each file
//     again and refuses one whose SHA-256 is not the one the check
//     answered. It parses nothing; it sends the bytes.
//
// It calls qits-artifacts' APIs itself, as the qits CLI does
// (`qits artifacts publish maven|npm|go`, `sbom submit`), rather than run
// the CLI: the CLI would read the worktree (the volume) with the token in
// its environment, and this binary is in the tools image, not on the
// volume.

// The step's commands and environment.
const (
	PublishCommand = "publish-artifacts"
	CheckCommand   = "check-artifacts"
	// EnvOut is the check's directory in the container.
	EnvOut = "QITS_PUBLISH_OUT"
	// EnvVolume is the volume the check reads, from the publish step.
	EnvVolume = "QITS_PUBLISH_VOLUME"
)

// The exit codes beside 0, 1 (refused) and 2 (a wrong environment).
const (
	// ExitStore: qits-artifacts did not answer or failed, however often the
	// request was tried (send); the step may be run again.
	ExitStore = 3
)

// The summary lines a step prints last.
const (
	checkPrefix = "qits-release-check: "
	// SummaryPrefix starts the publish step's summary line.
	SummaryPrefix = "qits-release-publish: "
)

// Published is how one artifact of the release stands after the step.
type Published struct {
	ID      string `json:"id"`
	Type    string `json:"type"`
	Name    string `json:"name"`
	Version string `json:"version"`
	// Outcome is published (uploaded now), present (this version was
	// there with the same content: adopted) or unchanged (an if-changed
	// package whose content the newest version, Since, already holds).
	Outcome string `json:"outcome"`
	Since   string `json:"since,omitempty"`
}

// The outcomes.
const (
	OutcomePublished = "published"
	OutcomePresent   = "present"
	OutcomeUnchanged = "unchanged"
)

// Summary is the publish step's last line.
type Summary struct {
	Artifacts []Published `json:"artifacts"`
}

// ParseSummary reads the summary from a step's log tail: its last
// qits-release-publish line.
func ParseSummary(log string) (Summary, bool) {
	var s Summary
	lines := strings.Split(log, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		_, rest, ok := strings.Cut(lines[i], SummaryPrefix)
		if ok {
			return s, json.Unmarshal([]byte(rest), &s) == nil
		}
	}
	return s, false
}

var (
	tmpDir   = os.TempDir()
	outRule  = regexp.MustCompile(`^/[A-Za-z0-9/_.-]*/qits-publish-[0-9]+$`)
	tokenish = regexp.MustCompile(`[A-Za-z0-9_-]{20,}\.[A-Za-z0-9_-]{20,}\.[A-Za-z0-9_-]{20,}`)
)

// checkRun runs the check with env as its whole environment; a test runs
// it in its process.
var checkRun = func(env []string, stdout, stderr io.Writer) (int, error) {
	exe, err := os.Executable()
	if err != nil {
		return 0, err
	}
	cmd := exec.Command(exe, CheckCommand)
	cmd.Env, cmd.Stdout, cmd.Stderr = env, stdout, stderr
	err = cmd.Run()
	if ee, ok := err.(*exec.ExitError); ok && ee.ExitCode() > 0 {
		return ee.ExitCode(), nil
	}
	return 0, err
}

// registryBase is the store's address; a test points it at its server.
var registryBase = func(domain string) string { return "https://registry.qits." + domain }

// client is the HTTP client the step uses; a test sets its own.
var client = &http.Client{Timeout: 5 * time.Minute}

// CheckMain is the check: no token, the volume read as data.
func CheckMain(getenv func(string) string, stdout, stderr io.Writer) int {
	m, _, err := ReadManifestEnv(getenv)
	out, volume := getenv(EnvOut), getenv(EnvVolume)
	if err != nil || !outRule.MatchString(out) || path.Clean(out) != out || !path.IsAbs(volume) || path.Clean(volume) != volume {
		fmt.Fprintln(stderr, "qits-release: the check was told no manifest or no directory of its own")
		return 2
	}
	vol, err := os.OpenRoot(volume)
	if err != nil {
		fmt.Fprintln(stderr, "qits-release: the volume cannot be opened:", err)
		return 1
	}
	defer vol.Close()
	for _, d := range []string{"state", "state/release", "state/release/" + m.Version} {
		if info, err := vol.Lstat(d); err != nil || !info.IsDir() {
			fmt.Fprintf(stderr, "qits-release: %s/%s is no directory; the release's files are not staged\n", volume, d)
			return 1
		}
	}
	dir, err := vol.OpenRoot("state/release/" + m.Version)
	if err != nil {
		fmt.Fprintln(stderr, "qits-release: the release directory cannot be opened:", err)
		return 1
	}
	defer dir.Close()
	staged, err := stagedOf(getenv(EnvStaged))
	if err != nil {
		fmt.Fprintln(stderr, "qits-release: the check was told no record of the staged files:", err)
		return 2
	}
	var checked []Checked
	refs, err := refsOf(volume, m)
	if err == nil {
		checked, err = Check(dir, m, refs, out)
	}
	if err == nil {
		err = sameAsStaged(checked, staged)
	}
	if err != nil {
		fmt.Fprintln(stderr, "qits-release: the release's files are refused:", err)
		return 1
	}
	b, _ := json.Marshal(checked)
	fmt.Fprintln(stdout, checkPrefix+string(b))
	return 0
}

// PublishMain is the publish step.
func PublishMain(getenv func(string) string, stdout, stderr io.Writer) int {
	// A step that is cancelled is killed, and its repeats with it.
	ctx, cancel := context.WithTimeout(context.Background(), stepWork)
	defer cancel()
	m, manifestVars, err := ReadManifestEnv(getenv)
	if err != nil {
		fmt.Fprintln(stderr, "qits-release:", err)
		return 2
	}
	domain, token := getenv("QITS_DOMAIN"), tool.Secret(getenv, "QITS_TOKEN")
	volume, ok := volumeOf(getenv, m)
	if !domainRule.MatchString(domain) || token == "" || !ok {
		fmt.Fprintln(stderr, "qits-release: this step was told no domain, no token or not this release's worktree")
		return 2
	}
	var daemonKey ed25519.PrivateKey
	if HasSignableDaemon(m) {
		rawKey := tool.Secret(getenv, EnvDaemonSigningKey)
		if rawKey == "" {
			fmt.Fprintln(stderr, "qits-release: release declares signable daemon artifact(s) but QITS_DAEMON_SIGNING_KEY is not set; refusing to publish unsigned binaries")
			return 1
		}
		var kerr error
		daemonKey, kerr = parseDaemonSigningKey(rawKey)
		if kerr != nil {
			fmt.Fprintln(stderr, "qits-release:", kerr)
			return 1
		}
	}
	work, err := os.MkdirTemp(tmpDir, "qits-publish-")
	if err != nil {
		fmt.Fprintln(stderr, "qits-release: no directory of its own:", err)
		return 1
	}
	defer os.RemoveAll(work)
	var out bytes.Buffer
	checkEnv := append([]string{"PATH=/usr/local/bin:/usr/bin:/bin", "LANG=C.UTF-8", EnvOut + "=" + work, EnvVolume + "=" + volume, EnvStaged + "=" + getenv(EnvStaged)}, manifestVars...)
	code, err := checkRun(checkEnv,
		&limited{w: &out, left: 1 << 20}, stderr)
	if err != nil || code != 0 {
		fmt.Fprintf(stderr, "qits-release: the check refused the release's files (exit %d %v); nothing is published\n", code, err)
		return 1
	}
	checked, err := checkedOf(out.String(), m)
	if err != nil {
		fmt.Fprintln(stderr, "qits-release:", err)
		return 1
	}
	earlier, err := earlierOf(getenv(EnvEarlier))
	if err != nil {
		fmt.Fprintln(stderr, "qits-release: this step was told no record of the release's earlier publish attempts:", err)
		return 2
	}
	r := registry{base: registryBase(domain), token: token, log: stderr, ctx: ctx, earlier: earlier, record: stdout, bound: tool.Bound(getenv), getenv: getenv, daemonSigningKey: daemonKey}
	var summary Summary
	doneGroup := map[string]bool{}
	for i, a := range m.Artifacts {
		if a.LinkGroup != "" {
			if doneGroup[a.LinkGroup] {
				continue
			}
			doneGroup[a.LinkGroup] = true
			var members []Artifact
			var mChecked []Checked
			for j, cand := range m.Artifacts {
				if cand.LinkGroup == a.LinkGroup {
					members = append(members, cand)
					mChecked = append(mChecked, checked[j])
				}
			}
			ps, err := r.publishLinkGroup(members, mChecked, work, m, stderr)
			if err != nil {
				fmt.Fprintf(stderr, "qits-release: link group %s: %s\n", a.LinkGroup, redact(err.Error()))
				var se storeError
				if errors.As(err, &se) {
					return ExitStore
				}
				return 1
			}
			summary.Artifacts = append(summary.Artifacts, ps...)
			continue
		}
		files, err := r.load(work, checked[i])
		if err != nil {
			fmt.Fprintln(stderr, "qits-release:", err)
			return 1
		}
		p, err := r.publish(a, m, files, checked[i].ContentHash, stderr)
		if err != nil {
			fmt.Fprintf(stderr, "qits-release: %s %s: %s\n", a.Type, a.Name, redact(err.Error()))
			var se storeError
			if errors.As(err, &se) {
				return ExitStore
			}
			return 1
		}
		summary.Artifacts = append(summary.Artifacts, p)
	}
	if m.ContractDocs != nil {
		cdChecked := checked[len(m.Artifacts)]
		files, err := r.load(work, cdChecked)
		if err != nil {
			fmt.Fprintln(stderr, "qits-release:", err)
			return 1
		}
		p, err := r.publishContractDocs(m.ContractDocs, m, files[contractDocsStagedFile], summary.Artifacts, stderr)
		if err != nil {
			fmt.Fprintf(stderr, "qits-release: contract-docs %s: %s\n", m.ContractDocs.Application, redact(err.Error()))
			var se storeError
			if errors.As(err, &se) {
				return ExitStore
			}
			return 1
		}
		if p != nil {
			summary.Artifacts = append(summary.Artifacts, *p)
		}
	}
	// The images' SBOMs (qits-3934), last: a failed submit is logged and
	// fails nothing.
	var wt *os.Root
	if slices.ContainsFunc(m.Images, func(img ImageSbom) bool { return img.Path != "" }) {
		// The SBOMs the image builds exported are in the release worktree
		// (qits-3883); one that cannot be read gives way to its Dockerfile's.
		if root, code := tool.Worktree(getenv, io.Discard); code == 0 {
			wt = root
			defer root.Close()
		}
	}
	for _, img := range m.Images {
		r.imageSbom(img, m.Version, wt, stderr)
	}
	// The release is published; heal the SBOMs its contract packages'
	// earlier versions lack (qits-3927). Never fails the step.
	r.backfillSboms(m, stderr)
	// And the SBOMs its images' earlier versions lack (qits-3949).
	r.backfillImageSboms(m, stderr)
	b, _ := json.Marshal(summary)
	fmt.Fprintln(stdout, tool.Bound(getenv)+SummaryPrefix+string(b))
	return 0
}

// checkedOf reads the check's summary: one entry per artifact, in order.
func checkedOf(out string, m Manifest) ([]Checked, error) {
	var checked []Checked
	ok := false
	sc := bufio.NewScanner(strings.NewReader(out))
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		if rest, found := strings.CutPrefix(sc.Text(), checkPrefix); found {
			ok = json.Unmarshal([]byte(rest), &checked) == nil
		}
	}
	wantLen := len(m.Artifacts)
	if m.ContractDocs != nil {
		wantLen++
	}
	if !ok || len(checked) != wantLen {
		return nil, errors.New("the check answered no summary of the release's files")
	}
	for i, a := range m.Artifacts {
		names := checkedFiles(a, checked[i])
		validHash := strings.HasPrefix(checked[i].ContentHash, HashPrefix) ||
			((a.Type == TypeDaemon || a.Type == TypeDocs || a.Type == TypeApk) && strings.HasPrefix(checked[i].ContentHash, "sha256:"))
		if checked[i].ID != a.ID || len(checked[i].Files) != len(names) || !validHash {
			return nil, fmt.Errorf("the check's summary does not answer %s", a.ID)
		}
		for _, n := range names {
			if _, ok := checked[i].Files[n]; !ok {
				return nil, fmt.Errorf("the check's summary does not answer %s", n)
			}
		}
	}
	if m.ContractDocs != nil {
		cd := checked[len(m.Artifacts)]
		if cd.ID != ContractDocsID || cd.Files[contractDocsStagedFile] == "" || !strings.HasPrefix(cd.ContentHash, "sha256:") {
			return nil, errors.New("the check's summary does not answer contract-docs")
		}
	}
	return checked, nil
}

// limited writes at most left bytes and drops the rest.
type limited struct {
	w    io.Writer
	left int
}

func (l *limited) Write(b []byte) (int, error) {
	n := min(len(b), l.left)
	if n > 0 {
		_, _ = l.w.Write(b[:n])
		l.left -= n
	}
	return len(b), nil
}

func redact(s string) string { return tokenish.ReplaceAllString(s, "<redacted>") }

// storeError is a failure of the store, not a refusal: the step may run
// again.
type storeError struct{ msg string }

func (e storeError) Error() string { return e.msg }

type registry struct {
	base, token string
	// earlier is this release's earlier publish attempts (EnvEarlier).
	earlier Earlier
	// record gets the StoredPrefix lines, each after bound (the nonce).
	record io.Writer
	bound  string
	// log gets a line for each repeat of a request; ctx is the step's
	// (context). Either may be nil.
	log io.Writer
	ctx context.Context
	// getenv is the step's environment: the apk versionCode
	// (apkversion.Env) and what apksigner runs with.
	getenv func(string) string
	// daemonSigningKey is the active Ed25519 private key for signing
	// *-linux-{amd64,arm64} daemon binaries (qits-6018).
	daemonSigningKey ed25519.PrivateKey
}

// env reads the step's environment; "" when it was given none.
func (r registry) env(key string) string {
	if r.getenv == nil {
		return ""
	}
	return r.getenv(key)
}

// load reads the check's copies and holds each to the SHA-256 the check
// answered.
func (r registry) load(work string, c Checked) (map[string][]byte, error) {
	out := map[string][]byte{}
	for name, want := range c.Files {
		b, err := os.ReadFile(path.Join(work, name))
		if err != nil {
			return nil, fmt.Errorf("the checked copy of %s cannot be read: %v", name, err)
		}
		sum := sha256.Sum256(b)
		if hex.EncodeToString(sum[:]) != want {
			return nil, fmt.Errorf("the checked copy of %s changed after the check", name)
		}
		out[name] = b
	}
	return out, nil
}

// do is send, for a caller that reads no header.
func (r registry) do(method, url string, body []byte, ctype string, headers map[string]string) (int, []byte, error) {
	a, err := r.send(method, url, body, ctype, headers)
	return a.status, a.body, err
}

// put sends body and refuses an answer other than 200 or 201.
func (r registry) put(url string, body []byte, ctype string, headers map[string]string) error {
	a, err := r.send(http.MethodPut, url, body, ctype, headers)
	if err != nil {
		return err
	}
	return taken(url, a)
}

// taken refuses an answer to the PUT of url other than 200 or 201.
func taken(url string, a answer) error {
	if a.status != http.StatusOK && a.status != http.StatusCreated {
		return fmt.Errorf("PUT %s answered %d: %s", url, a.status, excerpt(a.body))
	}
	return nil
}

func excerpt(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 300 {
		s = s[:300]
	}
	return s
}

// stored is the content hash the store keeps for a version.
type stored struct {
	Version     string  `json:"version"`
	ContentHash *string `json:"contentHash"`
}

// hashOf reads the store's content hash of name at which (a version or
// newest); nil when there is none.
func (r registry) hashOf(eco, name, which string) (*stored, error) {
	url := r.base + "/artifacts/content-hashes/" + eco + "/" + name + "/-/" + which
	status, body, err := r.do(http.MethodGet, url, nil, "", nil)
	switch {
	case err != nil:
		return nil, err
	case status == http.StatusNotFound:
		return nil, nil
	case status != http.StatusOK:
		return nil, storeError{fmt.Sprintf("GET %s answered %d; not deciding on an error", url, status)}
	}
	var s stored
	if json.Unmarshal(body, &s) != nil || s.Version == "" {
		return nil, storeError{"GET " + url + " answered no version"}
	}
	return &s, nil
}

// foreign answers why eco name@newest is not this release's repository's
// to skip onto, or "" when it is (qits-3746, the qits CLI's Decision).
// Coordinates change hands: a release that answers "unchanged since" a
// version another repository released loses its artifact when that
// repository is retired, because the purge counts the version as the
// retired repository's. So matching content is "unchanged" only when the
// store's release origins record repo as the one that released newest.
// Another repository, none recorded, or a release that names none:
// publish. Go modules are not asked: the store records no origin for them
// and the purge never touches them; republish holds them to this
// repository's tags instead.
//
// A 4xx on the read tells nothing about the version and is read as none
// recorded (one more version, never a missing one); a 5xx or an
// unreadable answer is the store failing, as on the content-hash reads.
func (r registry) foreign(eco, name, newest, repo string, log io.Writer) (string, error) {
	if eco == TypeGo {
		return "", nil
	}
	if repo == "" {
		return "this release names no repository to tell whether that version is its own", nil
	}
	u := r.base + "/artifacts/api/release-origins?packageType=" + url.QueryEscape(eco) + "&packageName=" + url.QueryEscape(name)
	status, body, err := r.do(http.MethodGet, u, nil, "", nil)
	switch {
	case err != nil:
		return "", err
	case status >= 400 && status < 500:
		fmt.Fprintf(log, "qits-release: warning: the release-origin read GET %s answered %d: %s; reading it as no repository recorded\n", u, status, excerpt(body))
		return "the store records no repository as having released it, so it may not be " + repo + "'s", nil
	case status != http.StatusOK:
		return "", storeError{fmt.Sprintf("the release-origin read GET %s answered %d; not deciding on an error", u, status)}
	}
	var answer struct {
		Origins *[]struct {
			Version        string  `json:"version"`
			RepositoryName *string `json:"repositoryName"`
		} `json:"origins"`
	}
	if json.Unmarshal(body, &answer) != nil || answer.Origins == nil {
		return "", storeError{"the release-origin read GET " + u + " answered no origins list"}
	}
	for _, o := range *answer.Origins {
		if o.Version != newest {
			continue
		}
		switch {
		case o.RepositoryName == nil || strings.TrimSpace(*o.RepositoryName) == "":
		case strings.TrimSpace(*o.RepositoryName) == repo:
			return "", nil
		default:
			return strings.TrimSpace(*o.RepositoryName) + " released it, not " + repo, nil
		}
		break
	}
	return "the store records no repository as having released it, so it may not be " + repo + "'s", nil
}

// untagged answers why eco's version newest has no source any more, or ""
// when its release tag stands (qits-4831): the tags nothing keeps are
// collected, and a consumer that packs its pins from their tags (a fresh
// platform) cannot get a version without one. A release that was told no
// tags (Manifest.Tags) is not held to them, and says so.
func untagged(eco, newest string, tags []string, log io.Writer) string {
	if len(tags) == 0 {
		fmt.Fprintf(log, "qits-release: warning: this step was told no release tags; whether %s still has its tag is not checked\n", newest)
		return ""
	}
	if slices.ContainsFunc(tags, func(tag string) bool {
		if eco == TypeGo {
			tag, _ = release.GoVersion(tag)
		}
		return tag == newest
	}) {
		return ""
	}
	return "its release tag is not in this release's repository any more"
}

// republish answers why an if-changed package is published although eco
// name@newest holds the same content, or "" when it is unchanged since
// newest: that version must have its release tag and be this repository's
// own. A package published for either reason is the newest itself then, with
// both, so the next release finds it unchanged.
func (r registry) republish(eco, name, newest string, m Manifest, log io.Writer) (string, error) {
	if why := untagged(eco, newest, m.Tags, log); why != "" {
		return why, nil
	}
	return r.foreign(eco, name, newest, m.Repository, log)
}

// publish is the qits CLI's Decision, then the upload: a version the store
// already holds with this content is adopted and one with other content
// stops the release (never overwritten); an if-changed package whose
// content the newest version holds is not published.
func (r registry) publish(a Artifact, m Manifest, files map[string][]byte, hash string, log io.Writer) (Published, error) {
	switch a.Type {
	case TypeDaemon:
		return r.publishDaemon(a, m, files, hash, log)
	case TypeDocs:
		return r.publishDocs(a, m, files, hash, log)
	case TypeApk:
		return r.publishApk(a, m, files, hash, log)
	}
	p := Published{ID: a.ID, Type: a.Type, Name: a.Name, Version: m.Version}
	name := a.Name
	if a.Type == TypeGo {
		name, p.Version = a.Module, m.GoVersion
	}
	existing, err := r.hashOf(a.Type, name, p.Version)
	if err != nil {
		return p, err
	}
	if existing != nil {
		if existing.ContentHash != nil && *existing.ContentHash != hash {
			return p, fmt.Errorf("%s@%s already holds other content: the store records %s and this release hashes to %s; it is never overwritten",
				name, p.Version, *existing.ContentHash, hash)
		}
		p.Outcome = OutcomePresent
		return p, r.sbom(a, m.Version, files)
	}
	if a.IfChanged {
		newest, err := r.hashOf(a.Type, name, "newest")
		if err != nil {
			return p, err
		}
		if newest != nil && newest.ContentHash != nil && *newest.ContentHash == hash {
			why, err := r.republish(a.Type, name, newest.Version, m, log)
			if err != nil {
				return p, err
			}
			if why == "" {
				p.Outcome, p.Since = OutcomeUnchanged, newest.Version
				fmt.Fprintf(log, "qits-release: %s is unchanged since %s; not published\n", name, newest.Version)
				return p, nil
			}
			fmt.Fprintf(log, "qits-release: %s: the newest version %s holds the same content, but %s; publishing\n", name, newest.Version, why)
		}
	}
	if err := r.upload(a, m, files, hash); err != nil {
		return p, err
	}
	p.Outcome = OutcomePublished
	fmt.Fprintf(log, "qits-release: published %s %s\n", name, p.Version)
	return p, r.sbom(a, m.Version, files)
}

// upload sends a package as the qits CLI does.
func (r registry) upload(a Artifact, m Manifest, files map[string][]byte, hash string) error {
	withHash := map[string]string{"X-Artifacts-Content-Hash": hash}
	switch a.Type {
	case TypeMaven:
		group, artifact, _ := strings.Cut(a.Name, ":")
		dir := r.base + "/artifacts/maven/maven/" + strings.ReplaceAll(group, ".", "/") + "/" + artifact + "/" + m.Version + "/" + artifact + "-" + m.Version
		if a.Packaging == PackagingAar {
			if err := r.put(dir+".aar", files[a.ID+".aar"], "application/vnd.android.aar", nil); err != nil {
				return err
			}
		} else if err := r.put(dir+".jar", files[a.ID+".jar"], "application/java-archive", nil); err != nil {
			return err
		}
		return r.put(dir+".pom", files[a.ID+".pom"], "application/xml", withHash)
	case TypeGo:
		dir := r.base + "/artifacts/go/go/" + caseEscape(a.Module) + "/@v/" + m.GoVersion
		if err := r.put(dir+".mod", files[a.ID+".mod"], "text/plain", nil); err != nil {
			return err
		}
		return r.put(dir+".zip", files[a.ID+".zip"], "application/zip", withHash)
	case TypeNpm:
		tgz := files[a.ID+".tgz"]
		entries, err := readTarGz(tgz)
		if err != nil {
			return err
		}
		var manifest map[string]any
		i := slices.IndexFunc(entries, func(e entry) bool { return e.name == "package/package.json" })
		if i < 0 || strict.JSON(entries[i].data) != nil || json.Unmarshal(entries[i].data, &manifest) != nil {
			return errors.New("the tarball's package.json cannot be read")
		}
		sum := sha1.Sum(tgz)
		manifest["_id"] = a.Name + "@" + m.Version
		manifest["dist"] = map[string]any{"shasum": hex.EncodeToString(sum[:])}
		doc := map[string]any{"_id": a.Name, "name": a.Name, "dist-tags": map[string]string{"latest": m.Version},
			"versions": map[string]any{m.Version: manifest},
			"_attachments": map[string]any{a.Name + "-" + m.Version + ".tgz": map[string]any{
				"content_type": "application/octet-stream", "data": base64.StdEncoding.EncodeToString(tgz), "length": len(tgz)}}}
		body, _ := json.Marshal(doc)
		if err := r.uploadNpm(a.Name, m.Version, body, hash); err != nil {
			return err
		}
		if a.NoMainTag {
			return nil
		}
		quoted, _ := json.Marshal(m.Version)
		return r.put(r.base+"/artifacts/npm/npm/-/package/"+a.Name+"/dist-tags/main", quoted, "application/json", nil)
	}
	return fmt.Errorf("the type %q is not published", a.Type)
}

// uploadNpm sends the publish document of an npm package. The store refuses a
// version it holds with 403 even when the bytes are the same, so a repeat that
// is refused asks whether an earlier try was stored: by the content hash, and,
// as at the start of publish, a version whose hash is not recorded passes (the
// store records it only after the version, and may have failed in between).
func (r registry) uploadNpm(name, version string, body []byte, hash string) error {
	url := r.base + "/artifacts/npm/npm/" + name
	a, err := r.send(http.MethodPut, url, body, "application/json", map[string]string{"X-Artifacts-Content-Hash": hash})
	if err != nil {
		return err
	}
	if a.repeated && a.status == http.StatusForbidden {
		held, err := r.hashOf(TypeNpm, name, version)
		if err != nil {
			return err
		}
		if held != nil && (held.ContentHash == nil || *held.ContentHash == hash) {
			return nil
		}
	}
	return taken(url, a)
}

// sbom submits a's SBOM (the qits CLI's sbom submit). The store keeps the
// first: one it already holds with other bytes passes only when the two
// differ in serialNumber and metadata.timestamp alone.
func (r registry) sbom(a Artifact, version string, files map[string][]byte) error {
	doc, ok := files[a.ID+".sbom.json"]
	if !ok {
		return nil
	}
	url := r.base + "/artifacts/sboms/" + a.Type + "/" + a.Name + "/-/" + version
	status, body, err := r.do(http.MethodPut, url, doc, "application/vnd.cyclonedx+json", nil)
	switch {
	case err != nil:
		return err
	case status == http.StatusCreated:
		return nil
	case status != http.StatusOK:
		return fmt.Errorf("PUT %s answered %d: %s", url, status, excerpt(body))
	}
	var receipt struct {
		Digest string `json:"digest"`
	}
	_ = json.Unmarshal(body, &receipt)
	sum := sha256.Sum256(doc)
	mine := hex.EncodeToString(sum[:])
	if receipt.Digest == "" || strings.TrimPrefix(receipt.Digest, "sha256:") == mine {
		return nil
	}
	status, held, err := r.do(http.MethodGet, url, nil, "", nil)
	if err != nil {
		return err
	}
	if status != http.StatusOK || !sameSbom(held, doc) {
		return fmt.Errorf("the store already holds another SBOM for %s %s %s", a.Type, a.Name, version)
	}
	return nil
}

// sameSbom says whether two SBOMs differ in serialNumber and
// metadata.timestamp alone.
func sameSbom(a, b []byte) bool {
	norm := func(raw []byte) (string, bool) {
		v, err := decode(raw)
		doc, ok := v.(map[string]any)
		if err != nil || !ok {
			return "", false
		}
		delete(doc, "serialNumber")
		if meta, ok := doc["metadata"].(map[string]any); ok {
			delete(meta, "timestamp")
		}
		var s strings.Builder
		canonical(doc, &s)
		return s.String(), true
	}
	x, okA := norm(a)
	y, okB := norm(b)
	return okA && okB && x == y
}

// caseEscape is the Go proxy's escaping: an upper-case letter is '!' and
// the letter in lower case.
func caseEscape(module string) string {
	var b strings.Builder
	for _, r := range module {
		if r >= 'A' && r <= 'Z' {
			b.WriteByte('!')
			r += 'a' - 'A'
		}
		b.WriteRune(r)
	}
	return b.String()
}

// sameAsStaged holds the checked files to what the stage step wrote, as the
// service recorded it when that step ended: the same names, the same
// digests, nothing more and nothing less. A list of refs is the check's own.
func sameAsStaged(checked []Checked, staged Staged) error {
	n := 0
	for _, c := range checked {
		for name, sum := range c.Files {
			if strings.HasSuffix(name, refsFile) {
				continue
			}
			n++
			if staged.Files[name] != sum {
				return fmt.Errorf("%s is not the file the stage step wrote", name)
			}
		}
	}
	if n != len(staged.Files) {
		return errors.New("the stage step wrote other files than the release's")
	}
	return nil
}
