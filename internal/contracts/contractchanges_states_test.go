package contracts_test

import (
	"net/http"

	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// The provider states of the contract changes (qits-5227), beside those of a
// request without contracts (stateOnRelease) and of no request.
const (
	stateContractsChanged = "a release request that changes the contracts of its repository"
	stateContractsSame    = "a release request that changes no contract of its repository"
	stateContractsInPart  = "a release request whose contract changes are compared in part"
)

const (
	statesIndex  = "golden-masters/index.json"
	bookingsPact = "pacts/contract-suite-app_bookings-service.json"
	calendarPact = "pacts/contract-suite-app_calendar-service.json"
	mailPact     = "pacts/contract-suite-app_mail-service.json"
)

func (s *states) contractChangeStates() map[string]func() params {
	pact := func(provider, interactions string) string {
		return `{"consumer": {"name": "contract-suite-app"}, "provider": {"name": "` + provider + `"}, "interactions": [` + interactions + `]}`
	}
	const (
		list   = `{"description": "list bookings", "providerStates": [{"name": "two bookings"}], "response": {"status": 200}}`
		cancel = `{"description": "cancel a booking", "providerStates": [{"name": "a booking"}], "response": {"status": 200}}`
		gone   = `{"description": "cancel a booking", "providerStates": [{"name": "a booking"}], "response": {"status": 204}}`
		book   = `{"description": "book a day", "providerStates": [{"name": "a free day"}], "response": {"status": 201}}`
		old    = `{"description": "book a week", "providerStates": [{"name": "a free week"}], "response": {"status": 201}}`
	)
	return map[string]func() params{stateContractsChanged: func() params {
		return s.contractsChanged(
			map[string]string{statesIndex: `{"states": [{"name": "a closed day"}, {"name": "an open day"}]}`, bookingsPact: pact("bookings-service", list+","+cancel+","+old), mailPact: pact("mail-service", list)},
			map[string]string{statesIndex: `{"states": [{"name": "an open day"}, {"name": "a holiday"}]}`, bookingsPact: pact("bookings-service", list+","+gone+","+book), calendarPact: pact("calendar-service", list+","+book)})
	}, stateContractsSame: func() params {
		return s.contractsChanged(map[string]string{bookingsPact: pact("bookings-service", list+","+cancel)}, map[string]string{bookingsPact: pact("bookings-service", cancel+","+list)})
	}, stateContractsInPart: func() params {
		return s.contractsChanged(map[string]string{bookingsPact: pact("bookings-service", list), mailPact: pact("mail-service", list)},
			map[string]string{bookingsPact: pact("bookings-service", list+","+book), mailPact: "<<<<<<< a merge nobody finished"})
	}}
}

// contractsChanged is a folded request on a released version that changes the
// contract files before of its repository to after.
func (s *states) contractsChanged(before, after map[string]string) params {
	s.merged()
	id, fold := s.open(branchB)
	gh := s.env.Githost
	base := gh.Head(repoID, "main")
	gh.SetFileAt(repoID, fold, dsl.ReleasePath, "contracts:\n  golden-masters: { from: golden-masters/, packages: [maven] }\n")
	var changes githost.Changes
	for _, path := range []string{statesIndex, bookingsPact, calendarPact, mailPact} {
		was, had := before[path]
		is, has := after[path]
		kind := "MODIFIED"
		switch {
		case !had && !has:
			continue
		case !had:
			kind = "ADDED"
		case !has:
			kind = "DELETED"
		}
		if had {
			gh.SetFileAt(repoID, base, path, was)
		}
		if has {
			gh.SetFileAt(repoID, fold, path, is)
		}
		changes.Files = append(changes.Files, githost.FileChange{Path: path, ChangeType: kind})
	}
	changes.Total = len(changes.Files)
	gh.Answer(testkit.ReadChanges, http.StatusOK, changes)
	return params{"projectId": projectID, "repoId": repoID, "requestId": id}
}
