package contracts_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/contracts"

	"qits.wohlben.eu/qits-release-service/internal/events"
	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/publish"
	"qits.wohlben.eu/qits-release-service/internal/release"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// The events of the passes, which no request publishes (qits-5244): a
// release, a stall, a fold and a reading of the gates. Each scenario sets a
// request up as the states of flows_test.go do, then drives the pass itself.
// The listeners of other services build their pacts from what it published
// and from the events of the recorded requests, so between them those hold
// every field the listeners read.
//
// Two names of SoftwareRelease that listeners read are never sent: runId
// (qits-maintenance), qits-ci's, and eventId (qits-system).

// releaseClock is when the release scenarios stamp their version,
// 2026.1208.170000: a version is no instant, so it does not freeze.
var releaseClock = time.Date(2026, 12, 8, 17, 0, 0, 0, time.UTC)

// The platform's own wrapper, whose project.yml says what its delivery desk
// approves.
const (
	platformRepoID    = "00000000-0000-4000-8000-000000000006"
	platformProjectID = "00000000-0000-4000-8000-000000000007"
	deskApproves      = "front_desk:\n  delivery:\n    enabled: true\n    approves: [manual-review]\n"
)

// scenarios are the recordings of the events no request publishes.
func (s *states) scenarios() []contracts.EventScenario {
	return []contracts.EventScenario{
		// The request tagged, published and merged into main in one pass: its
		// states RELEASED and FINALIZED, its branch RELEASED and LIVE, both with
		// the version, and one SoftwareRelease per artifact.
		s.scenario("release", func() publishing {
			s.releasable("")
			return s.env.Deps.Requests.ReleasePass
		}, events.NameRelease, events.NameSoftwareRelease, events.NameStateChanged, events.NameBranchDeliveryChanged),
		// The same with its deploy held, which SCMRelease and SoftwareRelease say
		// in a field they leave out otherwise.
		s.scenario("release-with-its-deploy-held", func() publishing {
			s.releasable(heldReason)
			return s.env.Deps.Requests.ReleasePass
		}, events.NameRelease, events.NameSoftwareRelease),
		// A fold passed its build and waits for an approval the delivery desk may
		// give: the requirement OPEN, admitting "desk".
		s.scenario("approval-required", func() publishing {
			s.reviewed()
			s.env.Githost.AddRepository(testkit.Repo{ID: platformRepoID, ProjectID: platformProjectID, ProjectSlug: requests.PlatformProject,
				Name: "qits-qits", Archetype: "PROJECT"})
			s.env.Githost.SetFile(platformRepoID, ".config/qits/project.yml", deskApproves)
			id, sha := s.open(branchA)
			s.built(id, sha)
			return func(ctx context.Context) error { return s.env.Deps.Requests.Evaluate(ctx, id) }
		}, events.NameApprovalRequirementChanged),
		// A branch that conflicts when its request folds again.
		s.scenario("fold-conflicts", func() publishing {
			id, _ := s.opened(branchA)
			s.env.Githost.Conflict(repoID, branchA, true)
			return s.foldAgain(id)
		}, events.NameStateChanged, events.NameBranchDeliveryChanged),
		// A branch that is gone when its request folds again.
		s.scenario("fold-misses-a-branch", func() publishing {
			id, _ := s.opened(branchA)
			s.env.Githost.Delete(repoID, branchA)
			return s.foldAgain(id)
		}, events.NameStateChanged, events.NameBranchDeliveryChanged),
		// A request that has waited three hours for an approval.
		s.scenario("stall", func() publishing {
			s.reviewed()
			id, sha := s.open(branchA)
			s.passed(id, sha)
			s.exec(`update release_request set state_since = now() - interval '3 hours' where id = $1`, id)
			rs := s.env.Deps.Requests
			rs.StallPending, rs.StallReady, rs.StallReleased = 2*time.Hour, 2*time.Hour, 2*time.Hour
			return rs.StallPass
		}, events.NameStalled),
	}
}

// publishing is the step of the service a scenario records.
type publishing func(ctx context.Context) error

// scenario is one recording: setUp answers the step that publishes, and what
// it publishes itself is forgotten. The step must publish each of names, since
// an empty recording would pass.
func (s *states) scenario(name string, setUp func() publishing, names ...string) contracts.EventScenario {
	return contracts.EventScenario{Name: name, Run: func(ctx context.Context) (err error) {
		// A scenario is given no testing.T, and the one of the state before it is
		// over: what fails the set-up is the scenario's error instead.
		s.t = scenarioT{TB: s.t}
		defer func() {
			switch p := recover().(type) {
			case nil:
			case setUpFailed:
				err = p.error
			default:
				panic(p)
			}
		}()
		s.reset()
		publish := setUp()
		s.env.Bus.Reset()
		if err := publish(ctx); err != nil {
			return err
		}
		published := s.env.Bus.Names()
		for _, want := range names {
			if !slices.Contains(published, want) {
				return fmt.Errorf("the scenario %s published %v, and no %s", name, published, want)
			}
		}
		return nil
	}}
}

// scenarioT fails a scenario's set-up by a panic that scenario turns into
// its error.
type scenarioT struct{ testing.TB }

type setUpFailed struct{ error }

func (scenarioT) Helper()                   {}
func (scenarioT) Fatal(args ...any)         { panic(setUpFailed{errors.New(fmt.Sprint(args...))}) }
func (scenarioT) Fatalf(f string, a ...any) { panic(setUpFailed{fmt.Errorf(f, a...)}) }

// releasable is a READY request of a repository with a pom to stamp and two
// artifacts, its deploy held for hold when there is one, and the service
// ready to release it at releaseClock.
func (s *states) releasable(hold string) {
	s.repository(shortSlug)
	s.env.Githost.SetFile(repoID, "pom.xml", "<project>\n  <groupId>eu.wohlben.qits</groupId>\n  <artifactId>"+repoName+"</artifactId>\n  <version>0-SNAPSHOT</version>\n</project>\n")
	s.env.Githost.SetFile(repoID, ".config/qits/release.yml", "artifacts:\n  - { type: docker, name: qits/"+repoName+" }\n  - { type: npm, name: \"@qits/"+repoName+"\" }\n")
	id, sha := s.open(branchA)
	if hold != "" {
		s.call("PUT", requestPath(id)+"/deploy-hold", `{"hold":true,"reason":"`+hold+`"}`)
	}
	s.passed(id, sha)
	// Set after the gates passed, which would release at once otherwise.
	rs := s.env.Deps.Requests
	rs.Releases = githost.New(s.env.Githost.URL, testkit.Tokens("service-bearer"))
	rs.Publish = everythingPublished{}
	rs.Clock = func() time.Time { return releaseClock }
}

// everythingPublished is a publish phase that published each artifact of the
// plan: the real one runs its steps in containers.
type everythingPublished struct{}

func (everythingPublished) Publish(_ context.Context, _ store.ReleaseRequest, rel store.ReleaseRelease, plan release.Plan) (requests.PublishOutcome, error) {
	out := requests.PublishOutcome{State: requests.PhasePassed, Detail: "Published."}
	for _, a := range plan.Artifacts {
		out.Published = append(out.Published, publish.Published{Type: a.Type, Name: a.Name, Version: rel.Version, Outcome: publish.OutcomePublished})
	}
	return out, nil
}

// foldAgain is the fold of a request after its branch moved.
func (s *states) foldAgain(id string) publishing {
	rs := s.env.Deps.Requests
	if err := rs.BranchMoved(context.Background(), repoID, branchA); err != nil {
		s.t.Fatal(err)
	}
	return func(ctx context.Context) error {
		_, err := rs.Fold(ctx, id)
		return err
	}
}
