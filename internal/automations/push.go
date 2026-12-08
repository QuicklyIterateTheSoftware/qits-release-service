package automations

import (
	"encoding/base64"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// The exit codes of the push step beside 0, 1 (refused) and 2 (a wrong
// environment): the githost refused or did not take the push.
const ExitPushRefused = 4

// caFile, when set, is the certificates git trusts for the githost in
// place of the system's: a test's own server.
var caFile string

// subjectRule is a first line the commit step writes, and nothing else.
var subjectRule = regexp.MustCompile(`^(chore\([A-Za-z0-9-]+\): update [a-z0-9 ]+|bump\([A-Za-z0-9-]+\): [0-9]+ dependencies)$`)

// PushMain is the push step: check the commit the commit step made, then
// push it to the kind's own ref with the step's token. It never opens the
// worktree, and runs nothing from the volume: the store's objects are read
// as data through a repository of this container.
func PushMain(getenv func(string) string, stdout, stderr io.Writer) int {
	wt, base, commit, ref := getenv("QITS_WORKTREE"), getenv("QITS_CI_SHA"), getenv(EnvCommit), getenv(EnvRef)
	switch {
	case !worktreeRule.MatchString(wt) || filepath.Clean(wt) != wt:
		fmt.Fprintln(stderr, "qits-release: QITS_WORKTREE is no automation worktree")
		return 2
	case !shaRule.MatchString(base) || !shaRule.MatchString(commit):
		fmt.Fprintln(stderr, "qits-release: QITS_CI_SHA or "+EnvCommit+" is no commit")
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
	if !strings.HasSuffix(ref, "/auto/"+rules.Kind) {
		fmt.Fprintln(stderr, "qits-release: "+EnvRef+" is not the branch of "+rules.Kind)
		return 2
	}
	remote, header, err := remoteOf(getenv)
	if err != nil {
		fmt.Fprintln(stderr, "qits-release: "+err.Error())
		return 2
	}
	repo, err := newRepo(os.TempDir(), filepath.Join(volumeOf(wt), "git"))
	if err != nil {
		fmt.Fprintln(stderr, "qits-release: "+err.Error())
		return 1
	}
	defer repo.close()
	paths, err := verify(repo, rules, base, commit)
	if err != nil {
		fmt.Fprintln(stderr, "qits-release: the commit of "+rules.Kind+" is refused: "+err.Error())
		return 1
	}
	u, _ := url.Parse(remote)
	repo.env = []string{"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http." + u.Scheme + "://" + u.Host + "/.extraHeader", "GIT_CONFIG_VALUE_0=" + header}
	if caFile != "" {
		repo.env = append(repo.env, "GIT_SSL_CAINFO="+caFile)
	}
	if out, err := repo.git(nil, "push", "--quiet", "--force", "--no-verify", remote, commit+":"+ref); err != nil {
		fmt.Fprintln(stderr, "qits-release: the githost did not take the push of "+commit+" to "+ref+": "+redact(err.Error()+" "+string(out)))
		return ExitPushRefused
	}
	fmt.Fprintf(stdout, "pushed %s to %s (fold %s): %d path(s)\n", commit, strings.TrimPrefix(ref, "refs/heads/"), base[:12], len(paths))
	return 0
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

// verify checks the commit as the commit step made it: one parent, the fold;
// the fixed author and committer; a subject the commit step writes; and its
// changes against the fold held to the rules again. A commit that anything
// else wrote into the store fails here.
func verify(repo *repo, rules Rules, base, commit string) ([]string, error) {
	raw, err := repo.git(nil, "cat-file", "commit", commit)
	if err != nil {
		return nil, fmt.Errorf("the object store lacks the commit %s", commit)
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
			return nil, fmt.Errorf("it carries a %q header the commit step never writes", key)
		}
	}
	if len(parents) != 1 || parents[0] != base {
		return nil, fmt.Errorf("its parents are %v, not the fold %s alone", parents, base)
	}
	subject, _, _ := strings.Cut(msg, "\n")
	if !subjectRule.MatchString(subject) || rules.Bump != strings.HasPrefix(subject, "bump(") {
		return nil, fmt.Errorf("its subject %q is not one the commit step writes for %s", subject, rules.Kind)
	}
	out, err := repo.git(nil, "diff-tree", "-r", "--raw", "-z", "--no-renames", "--no-commit-id", base, commit)
	if err != nil {
		return nil, err
	}
	changes, err := readRaw(out)
	if err != nil {
		return nil, err
	}
	paths, err := rules.check(repo, changes)
	if err != nil {
		return nil, err
	}
	if len(paths) == 0 {
		return nil, fmt.Errorf("it changes nothing")
	}
	return paths, nil
}

// bearerish is what a token looks like in git's words.
var bearerish = regexp.MustCompile(`eyJ[A-Za-z0-9_-]{4,}\.[A-Za-z0-9_-]{4,}\.[A-Za-z0-9_-]*|qits_tok_[A-Za-z0-9_-]+|Basic [A-Za-z0-9+/=]{8,}`)

func redact(s string) string { return bearerish.ReplaceAllString(s, "<redacted>") }
