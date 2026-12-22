package checkout

import (
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-release-service/internal/target"
)

// A command that ended without an exit code says why in the target's words,
// and never that its container ended, which nobody looked at (qits-4727).
func TestALostCommandGivesTheTargetsReason(t *testing.T) {
	for reason, want := range map[string]string{
		"its shell ended without an exit code": "its command ended without a result: its shell ended without an exit code",
		"":                                     "its command ended without a result",
	} {
		l := leaseOf("step-1-1", "t1", target.ExecState{ID: "e1", State: "FAILED", Detail: reason})
		if l.State != system.Failed || l.Detail != want {
			t.Errorf("%q: %+v", reason, l)
		}
	}
}
