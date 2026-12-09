package automations

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/tool"
)

// The publish step of an automation (feature qits-3378): a platform step
// of the tools image with a token whose only git ref is the kind's own
// rel/<request>/auto/<kind>. Its order keeps the token away from anything
// the volume holds:
//
//  1. It checks the request's object store on the volume as the checkout
//     does (dsl.CheckStore): qits-release's config and HEAD, no hooks or
//     info, no alternate but the node git mirror's objects (qits-3545).
//     With the token, it fetches the fold from the githost into that store
//     (refs/qits/auto/<kind>/fold), and refuses to go on unless the fold
//     branch still stands at the fold ("superseded before start"). The
//     store borrows the mirror's objects, so little comes over the wire,
//     and nothing is written to the mirror.
//  2. It runs the stage (StageMain) as a child with a cleared environment:
//     no token. The stage reads the worktree as files and builds the
//     commit in the store; its copies and index stay in /tmp.
//  3. With the token again, it checks the commit in the store (one parent,
//     the fold; Java's author; a subject the stage writes; the paths in the
//     allowlist), pushes it from there only to the kind's branch, and sets
//     the store's own rel/<request>/auto/<kind> to it.
//
// The token stage runs nothing from the volume: git runs with the fixed
// configuration (hardened) in a store it checked, and reads the stage's
// summary line (a commit id, checked).

// PublishCommand is the publish step's command.
const PublishCommand = "automation-publish"

// The exit codes of the publish step beside 0, 1 (refused) and 2 (a wrong
// environment).
const (
	// ExitPushRefused: the githost refused or did not take the push, or
	// the fold could not be fetched.
	ExitPushRefused = 4
	// ExitSuperseded: the fold branch moved before the step started.
	ExitSuperseded = 5
)

// caFile, when set, is the certificates git trusts for the githost in
// place of the system's: a test's own server.
var caFile string

// borrowLine is the one alternate the store may name; a test names its
// own mirror.
var borrowLine = dsl.BorrowLine

// stageCommand runs the stage: this binary again.
var stageCommand = func() (*exec.Cmd, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	return exec.Command(exe, StageCommand), nil
}

// stageRun runs the stage with env as its whole environment and answers
// its exit code; err says it did not run. A test runs it in its process.
var stageRun = func(env []string, stdout, stderr io.Writer) (int, error) {
	cmd, err := stageCommand()
	if err != nil {
		return 0, err
	}
	cmd.Env = append(cmd.Env, env...)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	err = cmd.Run()
	if ee, ok := err.(*exec.ExitError); ok && ee.ExitCode() > 0 {
		return ee.ExitCode(), nil
	}
	return 0, err
}

// PublishMain is the publish step.
func PublishMain(getenv func(string) string, stdout, stderr io.Writer) int {
	wt, base, branch, ref := getenv("QITS_WORKTREE"), getenv("QITS_CI_SHA"), getenv("QITS_CI_BRANCH"), getenv(EnvRef)
	// The platform may name the githost's certificates (a test's own
	// server); a file on the volume, which repository code writes, never.
	if ca := getenv("GIT_SSL_CAINFO"); ca != "" && filepath.IsAbs(ca) && filepath.Clean(ca) == ca && !strings.HasPrefix(ca, volumeOf(wt)) {
		caFile = ca
	}
	switch {
	case !worktreeRule.MatchString(wt) || filepath.Clean(wt) != wt:
		fmt.Fprintln(stderr, "qits-release: QITS_WORKTREE is no automation worktree")
		return 2
	case !shaRule.MatchString(base):
		fmt.Fprintln(stderr, "qits-release: QITS_CI_SHA is no commit")
		return 2
	case !foldRule.MatchString(branch):
		fmt.Fprintln(stderr, "qits-release: QITS_CI_BRANCH is no fold branch rel/<request>/fold")
		return 2
	case !refRule.MatchString(ref):
		fmt.Fprintln(stderr, "qits-release: "+EnvRef+" is no rel/<request>/auto/<kind> branch")
		return 2
	}
	rules, err := rulesFrom(getenv)
	if err != nil {
		fmt.Fprintln(stderr, "qits-release: "+err.Error())
		return 2
	}
	if ref != "refs/heads/"+strings.TrimSuffix(branch, "/fold")+"/auto/"+rules.Kind {
		fmt.Fprintln(stderr, "qits-release: "+EnvRef+" is not the branch of "+rules.Kind+" in this request")
		return 2
	}
	remote, header, err := remoteOf(getenv)
	if err != nil {
		fmt.Fprintln(stderr, "qits-release: "+err.Error())
		return 2
	}
	store := storeOf(wt)
	if err := dsl.CheckStore(store, borrowLine(getenv("QITS_CI_PROJECT_ID"), getenv("QITS_CI_REPO_NAME"))); err != nil {
		fmt.Fprintln(stderr, "qits-release: "+err.Error()+"; the next checkout puts it back")
		return 1
	}
	r := &repo{dir: store, timeout: 10 * time.Minute}
	withToken := tokenEnv(remote, header)

	// 1. The fold, from the githost, into the store.
	foldRef := "refs/qits/auto/" + rules.Kind + "/fold"
	if _, err := r.gitWith(withToken, "fetch", "--quiet", "--no-tags", "--no-write-fetch-head", remote, "+refs/heads/"+branch+":"+foldRef); err != nil {
		fmt.Fprintln(stderr, "qits-release: the fold could not be fetched from the githost: "+redact(err.Error()))
		return ExitPushRefused
	}
	if got, err := r.git(nil, "rev-parse", "--verify", foldRef+"^{commit}"); err != nil || strings.TrimSpace(string(got)) != base {
		fmt.Fprintf(stderr, "qits-release: superseded before start: %s is no longer at the fold %s\n", branch, base[:12])
		return ExitSuperseded
	}

	// 2. The stage, with no token.
	summary, code := runStage(r, getenv, stderr)
	if code != 0 {
		return code
	}
	if summary.Commit == nil {
		fmt.Fprintf(stdout, "unchanged at fold %s: the %s regeneration changed nothing under the commit paths\n", base[:12], rules.Kind)
		printSummary(stdout, tool.Bound(getenv), summary)
		return 0
	}

	// 3. Check and push.
	commit := *summary.Commit
	paths, err := verify(r, rules, base, commit)
	if err != nil {
		fmt.Fprintln(stderr, "qits-release: the commit of "+rules.Kind+" is refused: "+err.Error())
		return 1
	}
	if _, err := r.gitWith(withToken, "push", "--quiet", "--force", "--no-verify", remote, commit+":"+ref); err != nil {
		fmt.Fprintln(stderr, "qits-release: the githost did not take the push of "+commit+" to "+ref+": "+redact(err.Error()))
		return ExitPushRefused
	}
	// The store keeps the derived branch it pushed.
	if _, err := r.git(nil, "update-ref", ref, commit); err != nil {
		fmt.Fprintln(stderr, "qits-release: "+err.Error())
		return 1
	}
	fmt.Fprintf(stdout, "pushed %s to %s (fold %s): %d path(s)\n", commit, strings.TrimPrefix(ref, "refs/heads/"), base[:12], len(paths))
	summary.Paths = paths
	printSummary(stdout, tool.Bound(getenv), summary)
	return 0
}

func printSummary(w io.Writer, bound string, s Summary) {
	b, _ := json.Marshal(s)
	fmt.Fprintln(w, bound+SummaryPrefix+string(b))
}

// runStage runs the stage with only what it needs: no token, no variable
// of the step's beyond the rules and the worktree.
func runStage(r *repo, getenv func(string) string, stderr io.Writer) (Summary, int) {
	env := []string{"PATH=" + os.Getenv("PATH"), "HOME=/nonexistent", "LANG=C.UTF-8", "TMPDIR=" + os.TempDir(), envRepo + "=" + r.dir}
	for _, k := range []string{"QITS_WORKTREE", "QITS_CI_SHA", EnvKind, EnvPaths, EnvGitlinks, EnvBump, EnvItem, EnvMessage, EnvChanges, "QITS_DOMAIN"} {
		env = append(env, k+"="+getenv(k))
	}
	var out bytes.Buffer
	code, err := stageRun(env, &limited{w: &out, n: 1 << 20}, stderr)
	if err != nil {
		fmt.Fprintln(stderr, "qits-release: the stage did not run: "+err.Error())
		return Summary{}, 1
	}
	if code != 0 {
		return Summary{}, code
	}
	s, ok := ParseSummary(out.String())
	if !ok {
		fmt.Fprintln(stderr, "qits-release: the stage printed no summary")
		return Summary{}, 1
	}
	return s, 0
}

// limited writes at most n bytes to w and drops the rest.
type limited struct {
	w io.Writer
	n int
}

func (l *limited) Write(b []byte) (int, error) {
	k := min(len(b), l.n)
	l.n -= k
	if k > 0 {
		if _, err := l.w.Write(b[:k]); err != nil {
			return 0, err
		}
	}
	return len(b), nil
}

// gitWith runs git with extra environment for this call only.
func (r *repo) gitWith(extra []string, args ...string) ([]byte, error) {
	was := r.env
	r.env = append(append([]string{}, r.env...), extra...)
	defer func() { r.env = was }()
	return r.git(nil, args...)
}

// tokenEnv carries the step's token to git as a header of the githost's
// address only, through the environment, never argv.
func tokenEnv(remote, header string) []string {
	u, _ := url.Parse(remote)
	env := []string{"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http." + u.Scheme + "://" + u.Host + "/.extraHeader", "GIT_CONFIG_VALUE_0=" + header}
	if caFile != "" {
		env = append(env, "GIT_SSL_CAINFO="+caFile)
	}
	return env
}

// remoteOf is the githost address and the Authorization header of the
// step's token. The address must be https, with no user, query or fragment.
func remoteOf(getenv func(string) string) (remote, header string, err error) {
	remote = getenv("QITS_CI_REPOSITORY_URL")
	u, perr := url.Parse(remote)
	if perr != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
		strings.ContainsAny(remote, " \t\r\n\"'\\") {
		return "", "", fmt.Errorf("QITS_CI_REPOSITORY_URL is no https address of the githost")
	}
	token, subject := getenv("QITS_TOKEN"), getenv("QITS_TOKEN_SUBJECT")
	if token == "" {
		return "", "", fmt.Errorf("this step was given no token, and the push needs one")
	}
	if subject == "" {
		subject = "qits-release"
	}
	if strings.ContainsAny(token, "\r\n") || strings.ContainsAny(subject, "\r\n:") {
		return "", "", fmt.Errorf("the step's token or its subject holds a character a header cannot carry")
	}
	return remote, "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte(subject+":"+token)), nil
}

// verify checks the commit as the stage made it: one parent, the fold;
// the fixed author and committer; a subject the stage writes; its changes
// against the fold held to the rules again.
func verify(r *repo, rules Rules, base, commit string) ([]string, error) {
	raw, err := r.git(nil, "cat-file", "commit", commit)
	if err != nil {
		return nil, fmt.Errorf("the step's repository lacks the commit %s", commit)
	}
	head, msg, _ := strings.Cut(string(raw), "\n\n")
	var parents []string
	for _, line := range strings.Split(head, "\n") {
		key, value, _ := strings.Cut(line, " ")
		switch key {
		case "parent":
			parents = append(parents, value)
		case "author", "committer":
			if !strings.HasPrefix(value, AuthorName+" <"+AuthorEmail+"> ") {
				return nil, fmt.Errorf("its %s is not %s <%s>", key, AuthorName, AuthorEmail)
			}
		case "tree":
		default:
			return nil, fmt.Errorf("it carries a %q header the stage never writes", key)
		}
	}
	if len(parents) != 1 || parents[0] != base {
		return nil, fmt.Errorf("its parents are %v, not the fold %s alone", parents, base)
	}
	subject, _, _ := strings.Cut(msg, "\n")
	if !subjectRule.MatchString(subject) || rules.Bump != bumpRule.MatchString(subject) {
		return nil, fmt.Errorf("its subject %q is not one the stage writes for %s", subject, rules.Kind)
	}
	out, err := r.git(nil, "diff-tree", "-r", "-z", "--no-renames", "--no-commit-id", base, commit)
	if err != nil {
		return nil, err
	}
	var paths []string
	fields := bytes.Split(out, []byte{0})
	for i := 0; i+1 < len(fields); i += 2 {
		head := strings.Fields(strings.TrimPrefix(string(fields[i]), ":"))
		p := string(fields[i+1])
		if len(head) != 5 {
			return nil, fmt.Errorf("git answered a diff line it does not write: %q", fields[i])
		}
		oldMode, newMode, newID := head[0], head[1], head[3]
		switch {
		case !safePath(p):
			return nil, fmt.Errorf("it changes %q, a path no automation commits", p)
		case newMode == "160000" || oldMode == "160000":
			if want, ok := rules.Gitlinks[p]; !ok || want != newID {
				return nil, fmt.Errorf("it moves the gitlink %s, which %s does not set so", p, rules.Kind)
			}
		case !rules.allowed(p):
			return nil, fmt.Errorf("it changes %s, which is outside what %s may commit", p, rules.Kind)
		case newMode != "000000" && newMode != "100644" && newMode != "100755":
			return nil, fmt.Errorf("it leaves %s as mode %s; an automation commits only files", p, newMode)
		}
		paths = append(paths, p)
	}
	if len(paths) == 0 {
		return nil, fmt.Errorf("it changes nothing")
	}
	return paths, nil
}

// bearerish is what a token looks like in git's words.
var bearerish = regexp.MustCompile(`eyJ[A-Za-z0-9_-]{4,}\.[A-Za-z0-9_-]{4,}\.[A-Za-z0-9_-]*|qits_tok_[A-Za-z0-9_-]+|Basic [A-Za-z0-9+/=]{8,}`)

func redact(s string) string { return bearerish.ReplaceAllString(s, "<redacted>") }
