package consistency

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

// ReleaseRequestsPath is the repository's release-request settings file,
// relative to the worktree.
const ReleaseRequestsPath = ".config/qits/release-requests.yml"

// MaxManualDeployReason is the maximum length in runes of a manual-deploy
// reason, matching release_request.deploy_hold_reason varchar(120).
const MaxManualDeployReason = 120

// ReleaseRequestsRefusal validates .config/qits/release-requests.yml in the
// fold worktree (qits-5815). It refuses broken YAML or a non-mapping root,
// and validates manual-deploy when present: absent, null or false passes; a
// non-empty single-line string of at most 120 runes passes; anything else
// (including true, blank, multiline, over 120 runes, or another YAML type) is
// refused.
func ReleaseRequestsRefusal(raw []byte) string {
	var doc map[string]any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return fmt.Sprintf("%s does not parse as a YAML mapping: %v", ReleaseRequestsPath, err)
	}
	v, ok := doc["manual-deploy"]
	if !ok || v == nil {
		return ""
	}
	switch val := v.(type) {
	case bool:
		if !val {
			return ""
		}
		return ReleaseRequestsPath + "'s `manual-deploy` cannot be `true`: write a single-line reason of at most 120 characters saying why its deploy is held, or `false` to turn it off"
	case string:
		reason := strings.TrimSpace(val)
		if reason == "" {
			return ReleaseRequestsPath + "'s `manual-deploy` cannot be blank: write a single-line reason of at most 120 characters saying why its deploy is held, or `false` to turn it off"
		}
		if strings.ContainsAny(reason, "\r\n") {
			return fmt.Sprintf("%s's `manual-deploy` must be one line of at most %d characters (no line breaks)", ReleaseRequestsPath, MaxManualDeployReason)
		}
		if n := utf8.RuneCountInString(reason); n > MaxManualDeployReason {
			return fmt.Sprintf("%s's `manual-deploy` is %d characters, past the limit of %d characters", ReleaseRequestsPath, n, MaxManualDeployReason)
		}
		return ""
	default:
		return fmt.Sprintf("%s's `manual-deploy` must be `false` or a single-line string of at most %d characters, not %T", ReleaseRequestsPath, MaxManualDeployReason, v)
	}
}
