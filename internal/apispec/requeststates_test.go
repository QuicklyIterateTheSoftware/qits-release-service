package apispec

import (
	"slices"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/requests"
)

// TestRequestStatesMatchTheDocument holds the enum ReleaseRequestState to
// AllStates, in both directions (qits-5217): the web app's client is generated
// from it, and a state it does not list is one the app does not know. The
// state parameters stay strings, as they also take "all"; their descriptions
// name the same states.
func TestRequestStatesMatchTheDocument(t *testing.T) {
	spec := loadSpec(t)
	schemas := spec["components"].(schema)["schemas"].(schema)
	var listed []string
	for _, v := range schemas["ReleaseRequestState"].(schema)["enum"].([]any) {
		listed = append(listed, v.(string))
	}
	for _, s := range requests.AllStates {
		if !slices.Contains(listed, s) {
			t.Errorf("the state %s of requests.AllStates is not in the enum ReleaseRequestState of docs/openapi.yml", s)
		}
	}
	for _, s := range listed {
		if !slices.Contains(requests.AllStates, s) {
			t.Errorf("the state %s of the enum ReleaseRequestState in docs/openapi.yml is not in requests.AllStates", s)
		}
	}

	const ref = "#/components/schemas/ReleaseRequestState"
	for name, field := range map[string]string{"ReleaseRequestDto": "state", "ReleaseProjectStepRunDto": "requestState"} {
		if got := schemas[name].(schema)["properties"].(schema)[field].(schema)["$ref"]; got != ref {
			t.Errorf("%s.%s is %v, want %s", name, field, got, ref)
		}
	}

	want := "Only this state (" + strings.Join(requests.AllStates, ", ") + "), or all"
	found := 0
	for path, item := range spec["paths"].(schema) {
		get, _ := item.(schema)["get"].(schema)
		if id := get["operationId"]; id != "listProjectReleaseRequests" && id != "listRepositoryReleaseRequests" {
			continue
		}
		for _, p := range get["parameters"].([]any) {
			if p := p.(schema); p["name"] == "state" {
				found++
				if got, _ := p["description"].(string); !strings.HasPrefix(got, want) {
					t.Errorf("GET %s: state is described as %q, want it to begin %q", path, got, want)
				}
			}
		}
	}
	if found != 2 {
		t.Errorf("%d state parameters found, want 2", found)
	}
}
