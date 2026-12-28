package checkout

import (
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/dsl"
)

// The runner tells from a step's command line, which holds its script, whether
// the step builds or pushes an image, or publishes: a reset of the node mirror
// waits for such a step, and interrupts any other at once (qits-5511,
// qits-5338). The words are personWords and publishWords of internal/leases/steps.go
// in qits-system-runner-godaemon: change them there first.
func TestTheRunnerFindsItsWordsInTheScripts(t *testing.T) {
	for word, script := range map[string]string{
		"QITS_IMAGE_BUILD_LAYOUT":                OwnBuildScript,
		"QITS_IMAGE_PUSH_LAYOUT":                 ImagePushScript,
		"qits-release-service publish-artifacts": dsl.ToolExec + dsl.BuiltinPublishArtifacts,
		"qits-release-service stage-artifacts":   dsl.ToolExec + dsl.BuiltinStageArtifacts,
	} {
		if !strings.Contains(Measured(script), word) {
			t.Errorf("no %q in the script: a reset of the node mirror interrupts the step", word)
		}
	}
}
