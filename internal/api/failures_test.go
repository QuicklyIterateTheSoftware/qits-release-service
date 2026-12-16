package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/failures"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// qits-4026: what failed in the step that turned the build red is served on
// the request's build gate, its build verdict and the step run; every other
// gate and step answers an empty list.
func TestTheFailuresOfARedBuildAreServed(t *testing.T) {
	env := testkit.Start(t)
	env.Githost.AddRepository(testkit.Repo{ID: "r1", ProjectID: "p1", ProjectSlug: "qits", Name: "qits-ci-service", ShortSlug: "ci"})
	env.Githost.Push("r1", "ticket/qits-1")
	sys := client{t, env, env.Idp.Mint(t, "qits:system")}
	code, body := sys.do("POST", base, `{"branch":"ticket/qits-1"}`)
	if code != http.StatusOK {
		t.Fatalf("open: %d %v", code, body)
	}
	id, sha := field(body, "request", "id").(string), field(body, "request", "mergedSha").(string)

	// qargs-rr-27's build and test step, as the checkout stored it.
	raw, err := os.ReadFile("../failures/testdata/gotestsum.log")
	if err != nil {
		t.Fatal(err)
	}
	stored, err := json.Marshal(failures.Summarize(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	q := store.New(env.Deps.DB)
	run := stepRun(t, env, id, "FAILED", "")
	if err := q.SetStepFailures(ctx, store.SetStepFailuresParams{ID: run, Failures: stored}); err != nil {
		t.Fatal(err)
	}
	passed := stepRun(t, env, id, "SUCCEEDED", "")
	if err := q.SetStepFailures(ctx, store.SetStepFailuresParams{ID: passed, Failures: stored}); err != nil {
		t.Fatal(err)
	}
	reason, detail := "STEP_FAILED", "build/build failed: it exited with 1; 2 tests failed: …"
	if _, err := q.UpsertVerdict(ctx, store.UpsertVerdictParams{RequestID: id, Sha: sha, State: "RED", Reason: &reason,
		StepRunID: &run, Detail: &detail, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := env.Deps.Requests.Evaluate(ctx, id); err != nil {
		t.Fatal(err)
	}

	names := func(list any) []string {
		var out []string
		for _, f := range list.([]any) {
			out = append(out, f.(map[string]any)["name"].(string))
		}
		return out
	}
	want := []string{
		"internal/contracts TestConsumerPacts/daemons/qits-landing-app/download-artifact-daemon:_getDaemon/Provider_pact_verification",
		"internal/httpkit TestSendFileStallTimeout",
	}
	same := func(got []string) bool { return len(got) == 2 && got[0] == want[0] && got[1] == want[1] }

	code, body = sys.do("GET", base+"/ci-rr-1", "")
	if code != http.StatusOK {
		t.Fatalf("%d %v", code, body)
	}
	if got := names(field(body, "request", "buildVerdict", "failures")); !same(got) {
		t.Fatalf("verdict failures: %v", got)
	}
	gates, _ := field(body, "request", "qualityGates").([]any)
	seen := false
	for _, g := range gates {
		gate := g.(map[string]any)
		got := names(gate["failures"])
		switch gate["kind"] {
		case "ci":
			seen = true
			if gate["state"] != "FAILED" || !same(got) {
				t.Fatalf("build gate: %v %v", gate["state"], got)
			}
			first := gate["failures"].([]any)[0].(map[string]any)
			if first["kind"] != "TEST" || len(first["lines"].([]any)) != 1 {
				t.Fatalf("%v", first)
			}
		default:
			if len(got) != 0 {
				t.Fatalf("gate %v: %v", gate["kind"], got)
			}
		}
	}
	if !seen {
		t.Fatalf("no build gate: %v", gates)
	}

	code, body = sys.do("GET", base+"/ci-rr-1/steps", "")
	if code != http.StatusOK {
		t.Fatalf("%d %v", code, body)
	}
	for _, s := range field(body, "steps").([]any) {
		step := s.(map[string]any)
		got := names(step["failures"])
		switch int64(step["id"].(float64)) {
		case run:
			if !same(got) {
				t.Fatalf("failed step: %v", got)
			}
		case passed:
			// Only a FAILED step shows failures.
			if len(got) != 0 {
				t.Fatalf("passed step: %v", got)
			}
		}
	}
}
