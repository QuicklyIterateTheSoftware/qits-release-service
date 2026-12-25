package contracts_test

import (
	"strings"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
)

// The provider state of the report step's upload (qits-5225): the caller has
// no token, only the nonce of its running step.
const stateReporting = "a mirrored release request whose report step runs"

func (s *states) stepReportStates() map[string]func() params {
	return map[string]func() params{stateReporting: func() params {
		s.building(apigen.ReleaseStepStateRunning.String(), 2048, true)
		nonce := strings.Repeat("5", 32)
		s.exec(`update release_step_run set state = $1, nonce = $2 where id = 105`, apigen.ReleaseStepStateRunning.String(), nonce)
		return params{"projectId": projectID, "repoId": repoID, "requestId": requestID, "stepNonce": nonce}
	}}
}
