// Package consistency is the release consistency check (qits-1400), ported
// from qits-ci's CiReleaseConsistency: a fold whose .config/qits/release.yml
// and .config/qits/deployments.yml name two different applications is
// refused before any build step runs.
//
// The application is deployments.yml's application:, or the repository's
// name when that key is absent, as qits-deployments derives it. Two
// declarations of release.yml are bound to it:
//
//   - every { type: docker } entry of artifacts: must be named
//     qits/<application>: it is the image qits-deployments deploys as that
//     application;
//   - contracts: application:, when present, must be the application, the
//     repository's name, or qits-<host> when deployments.yml names a host:
//     (qits-3299).
//
// Only what is present is compared. A repository with no deployments.yml
// deploys nothing and passes; a deployments.yml that is not a readable
// mapping is qits-deployments' refusal to make, not this check's.
//
// It also refuses a fold whose public declarations leave an access out
// (qits-5197), whether or not it has a deployments.yml: every https entry of
// endpoints: in .config/qits/endpoints.yml and each endpoints.<variant>.yml
// must say `access: key` or `access: open` (an open one with its reason in a
// comment beside it); an access that is neither is refused too. A port
// endpoint has no access and is not looked at. A file or an entry of a shape
// it does not know passes: qits-deployments refuses it. qits-deployments
// still reads a missing access as open, so a tag released before this rule
// deploys, redeploys and rolls back as it did; the rule only keeps a new
// release from making a path public by forgetting the line.
//
// It also validates backup declarations in .config/qits/backup[.variant].yml
// against their corresponding deployments[.variant].yml (qits-6000, backup.go),
// verifies that every Go service with SQL migrations (archetype: go-service
// or a deployments.yml, a root go.mod, and migrations/V<n>__*.sql) declares and
// commits both contracts.entities (a non-empty valid JSON file) and
// contracts.database (a directory with at least one .md diagram) in release.yml
// (qits-6208, entitydocs.go), skipping Go libraries like qits-eventstream-golib,
// and validates .config/qits/release-requests.yml review-paths when present
// (qits-6232, reviewpaths.go).
//
// Before the step runs, the service asks qits-deployments whether the
// fold's deployments.yml would be refused at deploy for its host
// (qits-4001, internal/checkout hostRefusal), and fails the step on a
// refusal; this package does not see that check.
//
// It runs as the build phase's first platform step, `check application
// consistency`: this service's binary (`qits-release-service
// check-application-consistency`) in a 0-MB step with no token. It reads
// the two files of the fold's worktree as data.
package consistency

import (
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
	"qits.wohlben.eu/qits-release-service/internal/tool"
)

// Command is the binary's command that runs the check in a step container.
const Command = "check-application-consistency"

// The two files the check reads, relative to the worktree.
const (
	ReleasePath     = ".config/qits/release.yml"
	DeploymentsPath = ".config/qits/deployments.yml"
)

// maxFile is the largest file the check reads (1 MB).
const maxFile = 1 << 20

// repositoryRule is a repository name as a step is told it.
var repositoryRule = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`)

// Main runs the check on the worktree QITS_WORKTREE names, for the
// repository QITS_CI_REPO_NAME names. It answers 0 when the fold is
// consistent, 1 when it is refused or a file cannot be read, 2 when the
// environment is wrong.
func Main(getenv func(string) string, stdout, stderr io.Writer) int {
	repository := getenv("QITS_CI_REPO_NAME")
	if !repositoryRule.MatchString(repository) {
		fmt.Fprintln(stderr, "qits-release: QITS_CI_REPO_NAME is not a repository name")
		return 2
	}
	root, code := tool.Worktree(getenv, stderr)
	if code != 0 {
		return code
	}
	defer root.Close()
	release, err := tool.ReadFile(root, ReleasePath, maxFile)
	if err == nil && release == nil {
		err = fmt.Errorf("%s is not in the worktree", ReleasePath)
	}
	if err != nil {
		fmt.Fprintln(stderr, "qits-release: the consistency check cannot read the fold:", err)
		return 1
	}
	deployments, err := tool.ReadFile(root, DeploymentsPath, maxFile)
	if err != nil {
		fmt.Fprintln(stderr, "qits-release: the consistency check cannot read the fold:", err)
		return 1
	}
	refusal, err := Refusal(repository, release, deployments)
	if err != nil {
		fmt.Fprintln(stderr, "qits-release: the consistency check cannot read the fold:", err)
		return 1
	}
	declarations, access, err := accessOf(root)
	if err != nil {
		fmt.Fprintln(stderr, "qits-release: the consistency check cannot read the fold:", err)
		return 1
	}
	if access != "" {
		if refusal != "" {
			refusal += "; "
		}
		refusal += access
	}
	backups, backupRefusal, err := backupOf(root)
	if err != nil {
		fmt.Fprintln(stderr, "qits-release: the consistency check cannot read the fold:", err)
		return 1
	}
	if backupRefusal != "" {
		if refusal != "" {
			refusal += "; "
		}
		refusal += backupRefusal
	}
	entityDocsChecked, entityDocsRefusal, err := entityDocsOf(root, release, deployments)
	if err != nil {
		fmt.Fprintln(stderr, "qits-release: the consistency check cannot read the fold:", err)
		return 1
	}
	if entityDocsRefusal != "" {
		if refusal != "" {
			refusal += "; "
		}
		refusal += entityDocsRefusal
	}
	releaseRequestsChecked, releaseRequestsRefusal, err := releaseRequestsOf(root)
	if err != nil {
		fmt.Fprintln(stderr, "qits-release: the consistency check cannot read the fold:", err)
		return 1
	}
	if releaseRequestsRefusal != "" {
		if refusal != "" {
			refusal += "; "
		}
		refusal += releaseRequestsRefusal
	}
	if refusal != "" {
		fmt.Fprintln(stderr, "qits-release: this fold is refused: "+refusal)
		return 1
	}
	if deployments == nil {
		fmt.Fprintln(stdout, "qits-release: no "+DeploymentsPath+": the repository deploys nothing, so there is nothing to compare")
	} else {
		fmt.Fprintln(stdout, "qits-release: release.yml and deployments.yml name the same application")
	}
	if declarations == 0 {
		fmt.Fprintln(stdout, "qits-release: no endpoints.yml: nothing public to check for its access")
	} else {
		fmt.Fprintln(stdout, "qits-release: every https endpoint says its access")
	}
	if backups > 0 {
		fmt.Fprintln(stdout, "qits-release: every backup declaration is valid")
	}
	if entityDocsChecked {
		fmt.Fprintln(stdout, "qits-release: entity and database reports are declared and present")
	}
	if releaseRequestsChecked {
		fmt.Fprintln(stdout, "qits-release: release-requests.yml review-paths is valid")
	}
	return 0
}

// accessOf reads the public declarations of ConfigDir in the worktree
// (PublicDeclaration) and answers how many there are and the sentences of
// AccessRefusals joined by "; ". An error is a file it cannot read.
func accessOf(root *os.Root) (int, string, error) {
	names, err := tool.ReadDirNames(root, ConfigDir)
	if err != nil {
		return 0, "", err
	}
	count := 0
	var refusals []string
	for _, name := range names {
		if !PublicDeclaration(name) {
			continue
		}
		raw, err := tool.ReadFile(root, ConfigDir+"/"+name, maxFile)
		if err != nil {
			return 0, "", err
		}
		if raw == nil {
			continue
		}
		count++
		refusals = append(refusals, AccessRefusals(name, raw)...)
	}
	return count, strings.Join(refusals, "; "), nil
}

// releaseFile is what the check reads of release.yml.
type releaseFile struct {
	Artifacts []map[string]any `yaml:"artifacts"`
	Contracts *struct {
		Application *string `yaml:"application"`
	} `yaml:"contracts"`
}

// Refusal says why the fold must be refused, one sentence per disagreement
// joined by "; ", or "" when it must not. repository names the repository,
// the application when deployments.yml names none; release is release.yml,
// deployments is deployments.yml or nil when the fold carries none. An
// error is a release.yml that cannot be read as qits-ci reads it.
func Refusal(repository string, release, deployments []byte) (string, error) {
	if deployments == nil {
		return "", nil
	}
	var rel releaseFile
	if err := yaml.Unmarshal(release, &rel); err != nil {
		return "", fmt.Errorf("%s does not parse: %v", ReleasePath, err)
	}
	var root map[string]any
	if err := yaml.Unmarshal(deployments, &root); err != nil {
		// Not this check's refusal to make: qits-deployments refuses it.
		return "", nil
	}
	application, derived := repository, true
	if named, ok := root["application"].(string); ok && strings.TrimSpace(named) != "" {
		application, derived = strings.TrimSpace(named), false
	}
	deployed := "deployments.yml's application is `" + application + "`"
	if derived {
		deployed += " (the repository name: it declares no `application:`)"
	}
	var refusals []string
	image := "qits/" + application
	for _, a := range rel.Artifacts {
		if a["type"] != "docker" {
			continue
		}
		if name := fmt.Sprint(a["name"]); name != image {
			refusals = append(refusals, "release.yml's docker artifact is `"+name+"` but "+deployed+": they must move together ("+image+")")
		}
	}
	host := ""
	if label, ok := root["host"].(string); ok && strings.TrimSpace(label) != "" {
		host = "qits-" + strings.TrimSpace(label)
	}
	if c := rel.Contracts; c != nil && c.Application != nil {
		named := *c.Application
		if named != application && named != repository && named != host {
			s := "release.yml's contracts application is `" + named + "` but " + deployed + " and the repository is `" + repository + "`"
			if host != "" {
				s += " and its host names `" + host + "`"
			}
			s += ": it must be one of them (" + application
			if application != repository {
				s += " or " + repository
			}
			if host != "" {
				s += " or " + host
			}
			refusals = append(refusals, s+")")
		}
	}
	return strings.Join(refusals, "; "), nil
}
