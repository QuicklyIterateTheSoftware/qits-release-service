package requests

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
	"qits.wohlben.eu/qits-release-service/internal/githost"
)

// The feature freeze (epic qits-1580 of the Java flow). Once the active
// request holds as many counted branches as the threshold, it is frozen,
// and a new branch goes into the one request queued behind it. 0 turns the
// freeze off.
const (
	// DefaultFreeze is the platform's threshold.
	DefaultFreeze = 3
	maxFreeze     = 20
	// maxDeployHoldReason is the maximum length in runes of a deploy hold
	// reason (matching release_request.deploy_hold_reason varchar(120)).
	maxDeployHoldReason = 120
	// The files and keys that set it: the repository's own, else its
	// project's (in the project's wrapper).
	repositorySettings = ".config/qits/release-requests.yml"
	projectSettings    = ".config/qits/project.yml"
)

// Fallback deploy hold reasons when .config/qits/release-requests.yml at main
// cannot be read, does not parse, or holds an invalid manual-deploy value
// (qits-5815): each fits inside varchar(120).
const (
	holdReasonUnread      = "could not read .config/qits/release-requests.yml at main; held until verified"
	holdReasonUnparseable = "could not parse .config/qits/release-requests.yml at main; held until fixed"
	holdReasonInvalid     = "manual-deploy in .config/qits/release-requests.yml is invalid; held until fixed"
)

var errSettingsUnparseable = errors.New("release-requests.yml does not parse")

// The levels a threshold comes from.
const (
	FromRepository = "REPOSITORY"
	FromProject    = "PROJECT"
	FromPlatform   = "PLATFORM"
)

// Freeze is the threshold in force and where it came from.
type Freeze struct {
	Threshold int
	Source    string
}

// freezes says whether counted branches freeze a request.
func (f Freeze) freezes(counted int) bool { return f.Threshold > 0 && counted >= f.Threshold }

// repoSettingsFile is one read of .config/qits/release-requests.yml at a
// repository's main branch, shared between freezeFrom and manualDeployFrom so
// open() fetches the file once.
type repoSettingsFile struct {
	found   bool
	content string
	err     error
}

// initialDeployHold is the deploy hold a newly minted request starts with,
// read from .config/qits/release-requests.yml at main (qits-5815).
type initialDeployHold struct {
	on      bool
	reason  string
	problem error
	unread  bool
}

func (s *Service) readRepoSettings(ctx context.Context, repo githost.Repository) repoSettingsFile {
	content, err := s.Githost.File(ctx, repo.ID, repo.Main(), repositorySettings)
	if errors.Is(err, githost.ErrNotFound) {
		return repoSettingsFile{}
	}
	if err != nil {
		return repoSettingsFile{err: err}
	}
	return repoSettingsFile{found: true, content: content}
}

// freezeOf reads the threshold for repo at its main: the repository's own
// feature_freeze, else its project's release_requests.feature_freeze, else
// DefaultFreeze. A level that cannot be read or does not parse is logged and
// skipped: the freeze orders work, it guards nothing.
func (s *Service) freezeOf(ctx context.Context, repo ownedRepository) Freeze {
	return s.freezeFrom(ctx, repo, s.readRepoSettings(ctx, repo.Repository))
}

func (s *Service) freezeFrom(ctx context.Context, repo ownedRepository, file repoSettingsFile) Freeze {
	if v, ok := s.freezeInFile(repo.Repository, repositorySettings, file, func(doc map[string]any) any { return doc["feature_freeze"] }); ok {
		return Freeze{v, FromRepository}
	}
	wrapper, err := s.wrapperOf(ctx, repo)
	if err != nil {
		s.log().Warn("the project's wrapper could not be found; its feature freeze is not read", "repository", repo.ID, "error", err)
	} else if wrapper != nil {
		if v, ok := s.readFreeze(ctx, *wrapper, projectSettings, func(doc map[string]any) any {
			rr, _ := doc["release_requests"].(map[string]any)
			return rr["feature_freeze"]
		}); ok {
			return Freeze{v, FromProject}
		}
	}
	return Freeze{DefaultFreeze, FromPlatform}
}

// wrapperOf is the project's wrapper: its repository of archetype PROJECT.
func (s *Service) wrapperOf(ctx context.Context, repo ownedRepository) (*githost.Repository, error) {
	rows, err := s.Githost.ProjectRepositories(ctx, repo.project())
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		if r.Archetype != nil && *r.Archetype == "PROJECT" {
			return &r, nil
		}
	}
	return nil, nil
}

func (s *Service) readFreeze(ctx context.Context, repo githost.Repository, path string, key func(map[string]any) any) (int, bool) {
	content, err := s.Githost.File(ctx, repo.ID, repo.Main(), path)
	if errors.Is(err, githost.ErrNotFound) {
		return 0, false
	}
	if err != nil {
		return s.freezeInFile(repo, path, repoSettingsFile{err: err}, key)
	}
	return s.freezeInFile(repo, path, repoSettingsFile{found: true, content: content}, key)
}

func (s *Service) freezeInFile(repo githost.Repository, path string, file repoSettingsFile, key func(map[string]any) any) (int, bool) {
	if file.err != nil {
		s.log().Warn("a feature freeze could not be read", "repository", repo.ID, "path", path, "error", file.err)
		return 0, false
	}
	if !file.found {
		return 0, false
	}
	v, ok, err := parseFreeze(file.content, key)
	if err != nil {
		s.log().Warn("a feature freeze does not parse", "repository", repo.ID, "path", path, "error", err)
		return 0, false
	}
	return v, ok
}

// parseFreeze reads the value key picks out of a YAML document: absent is
// not ok, an integer from 0 to 20 is the value, anything else an error.
func parseFreeze(content string, key func(map[string]any) any) (int, bool, error) {
	var doc map[string]any
	if err := yaml.Unmarshal([]byte(content), &doc); err != nil {
		return 0, false, err
	}
	v := key(doc)
	if v == nil {
		return 0, false, nil
	}
	n, ok := v.(int)
	if !ok || n < 0 || n > maxFreeze {
		return 0, false, fmt.Errorf("feature_freeze must be an integer from 0 to %d, not %v", maxFreeze, v)
	}
	return n, true, nil
}

// manualDeployFrom derives the initial deploy hold for a newly minted request
// from the already-fetched .config/qits/release-requests.yml at main (qits-5815).
// An unreadable, unparseable or invalid file never refuses the request: it
// starts the request held with a concise reason saying so.
func manualDeployFrom(file repoSettingsFile) initialDeployHold {
	if file.err != nil {
		return initialDeployHold{on: true, reason: holdReasonUnread, problem: file.err, unread: true}
	}
	if !file.found {
		return initialDeployHold{}
	}
	reason, on, err := parseManualDeploy(file.content)
	if err != nil {
		why := holdReasonInvalid
		if errors.Is(err, errSettingsUnparseable) {
			why = holdReasonUnparseable
		}
		return initialDeployHold{on: true, reason: why, problem: err}
	}
	return initialDeployHold{on: on, reason: reason}
}

// parseManualDeploy reads manual-deploy from .config/qits/release-requests.yml:
// absent, null or false is off; a non-empty single-line string of at most 120
// runes is on with that trimmed reason; broken YAML or any other value is an
// error.
func parseManualDeploy(content string) (string, bool, error) {
	var doc map[string]any
	if err := yaml.Unmarshal([]byte(content), &doc); err != nil {
		return "", false, fmt.Errorf("%w: %v", errSettingsUnparseable, err)
	}
	v, ok := doc["manual-deploy"]
	if !ok || v == nil {
		return "", false, nil
	}
	switch val := v.(type) {
	case bool:
		if !val {
			return "", false, nil
		}
		return "", false, errors.New("manual-deploy must be false or a single-line reason of at most 120 characters, not true")
	case string:
		reason := strings.TrimSpace(val)
		if reason == "" {
			return "", false, errors.New("manual-deploy must be a non-empty single-line reason of at most 120 characters")
		}
		if strings.ContainsAny(reason, "\r\n") || utf8.RuneCountInString(reason) > maxDeployHoldReason {
			return "", false, fmt.Errorf("manual-deploy must be one line of at most %d characters", maxDeployHoldReason)
		}
		return reason, true, nil
	default:
		return "", false, fmt.Errorf("manual-deploy must be false or a single-line reason of at most %d characters, not %T", maxDeployHoldReason, v)
	}
}
