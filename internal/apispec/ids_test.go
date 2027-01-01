package apispec

import (
	"encoding/json"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// onlyID are, by name, the fields with the id of a thing that has no other name.
var onlyID = map[string]string{
	"agentId": "an agent", "actorAgentId": "an agent", "addedByAgentId": "an agent", "approvedByAgentId": "an agent", "approverAgentId": "an agent",
	"authorAgentId": "an agent", "deployHoldByAgentId": "an agent", "movedByAgentId": "an agent", "resolvedByAgentId": "an agent", "revokedByAgentId": "an agent", "startedByAgentId": "an agent",
	"stepId": "a step run", "stepRunId": "a step run", "runId": "a run", "runIds": "runs",
	"jobId": "a job", "worktreeId": "a worktree", "leaseId": "a lease", "containerId": "a container's lease", "bumpId": "a bump at qits-maintenance",
	"operationId": "the name of an API's operation", "eligibleRequirementIds": "words, as APPROVAL_REQUIRED",
}

// ownID are the answers of things whose own id is the only one they have.
var ownID = []string{"ApprovalRequirementDto", "AutomationRun", "ReleaseCheckoutJobDto", "ReleaseCheckoutPipelineDto", "ReleaseFoldPipelineDto",
	"ReleaseProjectStepRunDto", "ReleaseRequestApprovalDto", "ReleaseStepRunDto", "ReleaseThreadCommentDto", "ReleaseThreadDto", "ReleaseWorktreeDto"}

// kept are the technical ids that stay beside a readable one, and why.
var kept = map[string]string{
	"FamilyDelivery.projectId":        "an old row has no projectSlug, and qits-projects then finds the project by its id",
	"RepositoryBuildMemoryDto.repoId": "release_step_memory is keyed by repository catalog id and qits-maintenance joins by catalog_id",
}

// An answer names a thing by its readable id and has no technical one beside it,
// as an event does (qits-4928, internal/events). A field called id, …Id or …Ids
// is one, unless it is a qualified id or the only id there is: a new one is
// refused here until it is in one of the lists above.
func TestNoAnswerNamesAThingByItsTechnicalID(t *testing.T) {
	unused := map[string]bool{}
	for _, names := range [][]string{slices.Collect(maps.Keys(onlyID)), ownID, slices.Collect(maps.Keys(kept))} {
		for _, name := range names {
			unused[name] = true
		}
	}
	for _, f := range answeredIDs(loadSpec(t)) {
		of, field, _ := strings.Cut(f, ".")
		switch {
		case kept[f] != "":
			delete(unused, f)
		case field == "id" && slices.Contains(ownID, of):
			delete(unused, of)
		case onlyID[field] != "":
			delete(unused, field)
		default:
			t.Errorf("%s of docs/openapi.yml is a technical id: name the thing by its readable one", f)
		}
	}
	for name := range unused {
		t.Errorf("no answer has the id of %s any more; take it off the list", name)
	}
}

var uuid = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)

// Nor is there a technical id under a name that does not say so: queuedBehind
// was one. The recorded answers show it; the events have a test of their own.
func TestNoRecordedAnswerHidesATechnicalID(t *testing.T) {
	read := 0
	err := filepath.WalkDir(mastersDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || strings.Count(d.Name(), ".") != 1 || !strings.HasSuffix(path, ".json") || d.Name() == "index.json" {
			return err
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		var v any
		if err := json.Unmarshal(raw, &v); err != nil {
			return err
		}
		read++
		var walk func(field string, v any)
		walk = func(field string, v any) {
			switch v := v.(type) {
			case map[string]any:
				for f, v := range v {
					walk(f, v)
				}
			case []any:
				for _, v := range v {
					walk(field, v)
				}
			case string:
				if uuid.MatchString(v) && !isID(field) {
					t.Errorf("%s: %s is a technical id: name the thing by its readable one", path, field)
				}
			}
		}
		walk("", v)
		return nil
	})
	if err != nil || read == 0 {
		t.Fatalf("%d recorded answers read: %v", read, err)
	}
}

func isID(field string) bool {
	return field == "id" || strings.HasSuffix(field, "Id") || strings.HasSuffix(field, "Ids")
}

// answeredIDs are the ids, but the qualified ones, in the bodies of all answers,
// as <schema>.<field>.
func answeredIDs(spec schema) []string {
	w, found, seen := walker{spec: spec}, map[string]bool{}, map[string]bool{}
	var walk func(name string, s schema)
	walk = func(name string, s schema) {
		if ref, ok := s["$ref"].(string); ok && !seen[ref] {
			seen[ref] = true
			walk(ref[strings.LastIndex(ref, "/")+1:], w.deref(ref))
		}
		for _, key := range []string{"oneOf", "anyOf", "allOf"} {
			for _, one := range subschemas(s, key) {
				walk(name, one)
			}
		}
		for _, key := range []string{"items", "additionalProperties"} {
			if one, ok := s[key].(schema); ok {
				walk(name, one)
			}
		}
		properties, _ := s["properties"].(schema)
		for field, one := range properties {
			if isID(field) && !strings.HasSuffix(field, "ualifiedId") {
				found[name+"."+field] = true
			}
			if one, ok := one.(schema); ok {
				walk(name, one)
			}
		}
	}
	for id, op := range operations(spec) {
		responses, _ := op["responses"].(schema)
		for _, r := range responses {
			response, _ := r.(schema)
			content, _ := response["content"].(schema)
			for _, m := range content {
				media, _ := m.(schema)
				if s, ok := media["schema"].(schema); ok {
					walk(id, s)
				}
			}
		}
	}
	return slices.Sorted(maps.Keys(found))
}
