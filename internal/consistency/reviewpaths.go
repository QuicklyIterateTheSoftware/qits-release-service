package consistency

import (
	"fmt"
	"os"

	"qits.wohlben.eu/qits-release-service/internal/reviewpaths"
	"qits.wohlben.eu/qits-release-service/internal/tool"
)

// ReleaseRequestsPath is the repository-relative path of the release-requests
// settings file validated by check-application-consistency (qits-6232).
const ReleaseRequestsPath = reviewpaths.FilePath

// releaseRequestsOf reads .config/qits/release-requests.yml from root when
// present and validates it with the shared reviewpaths parser. It returns
// whether valid review-paths were configured, any refusal sentence, and any
// read error.
func releaseRequestsOf(root *os.Root) (bool, string, error) {
	raw, err := tool.ReadFile(root, ReleaseRequestsPath, maxFile)
	if err != nil {
		return false, "", err
	}
	if raw == nil {
		return false, "", nil
	}
	hasPaths, refusal := ReleaseRequestsRefusal(raw)
	return hasPaths, refusal, nil
}

// ReleaseRequestsRefusal validates raw bytes of .config/qits/release-requests.yml.
// It returns (true, "") when valid non-empty review-paths are configured,
// (false, "") when the file is valid with no review-paths, and (false, reason)
// when the YAML is malformed or review-paths is invalid.
func ReleaseRequestsRefusal(raw []byte) (bool, string) {
	res := reviewpaths.Parse(raw)
	if res.ParseErr != nil {
		return false, fmt.Sprintf("%s does not parse: %v", ReleaseRequestsPath, res.ParseErr)
	}
	if res.ReviewPathsErr != nil {
		return false, fmt.Sprintf("%s: %v", ReleaseRequestsPath, res.ReviewPathsErr)
	}
	return len(res.ReviewPaths) > 0, ""
}
