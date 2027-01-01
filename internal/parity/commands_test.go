package parity

import (
	"os"
	"slices"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
)

const jobsSpec = `openapi: 3.1.0
info: { title: jobs, version: "1" }
paths:
  /jobs/api/jobs:
    parameters: []
    get:
      operationId: listJobs
      x-qits-action: { version: 1, command: jobs list, summary: Every job }
      responses:
        200: { description: The jobs, content: { application/json: { schema: { type: array, items: { type: object } } } } }
    post:
      operationId: createJob
      x-qits-action: { version: 99, command: jobs create }
      responses: { 201: { description: Created } }
  /jobs/api/jobs/{jobId}:
    get:
      operationId: getJob
      responses: { 200: { description: The job } }
    delete:
      operationId: deleteJob
      x-qits-no-action: " Only a page deletes a job. "
      responses: { 204: { description: Deleted } }
    patch:
      operationId: renameJob
      x-qits-no-action: ""
      responses: { 204: { description: Renamed } }
`

const cliCommands = "# Commands\n\n" +
	"| `jobs show` | `GET /jobs/api/jobs/{id}?full=true`; POST ...`/waits` | - | hand-written | a picker |\n" +
	"| `jobs rename` | `PATCH /jobs/api/jobs/{jobId}` | - | change S | a parameter |\n" +
	"| `jobs create` | `POST /jobs/api/jobs` | - | generated | - |\n" +
	"| `jobs purge` | `DELETE /jobs/api/jobs/{jobId}` | leaves qits | qits-release-cli |\n" +
	"`PUT /jobs/api/text` is hand-written\n"

func TestReadSpec(t *testing.T) {
	spec, err := ReadSpec([]byte(jobsSpec))
	if err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]SpecOperation{
		"listJobs":  {Method: "GET", Path: "/jobs/api/jobs", Command: true},
		"createJob": {Method: "POST", Path: "/jobs/api/jobs"}, // a version the CLI does not know
		"getJob":    {Method: "GET", Path: "/jobs/api/jobs/{jobId}"},
		"deleteJob": {Method: "DELETE", Path: "/jobs/api/jobs/{jobId}", NoAction: "Only a page deletes a job."},
		"renameJob": {Method: "PATCH", Path: "/jobs/api/jobs/{jobId}"},
	} {
		if spec[id] != want {
			t.Errorf("%s: %+v, want %+v", id, spec[id], want)
		}
	}
	if len(spec) != 5 {
		t.Errorf("%d operations: %+v", len(spec), spec)
	}
	for _, broken := range []string{"paths: [", "paths: [a]"} {
		if _, err := ReadSpec([]byte(broken)); err == nil {
			t.Errorf("%q is read as a spec", broken)
		}
	}
}

func TestReadHandWritten(t *testing.T) {
	got := ReadHandWritten([]byte(cliCommands))
	if len(got) != 2 || !got["GET /jobs/api/jobs/{}"] || !got["PATCH /jobs/api/jobs/{}"] {
		t.Errorf("%v", got)
	}
}

// Only what the CLI lacks is covered: by a command of the spec, by a
// hand-written one, or by the spec's reason, which replaces the exclusion's.
func TestCover(t *testing.T) {
	const app, provider = "qits-landing-app", "qits-jobs-service"
	lacks := func(who, provider, op string) Entry {
		e := Entry{Provider: provider, OperationID: op, MadeBy: app, LackedBy: who, Status: apigen.ParityStatusUnmatched.String()}
		if who == app {
			e.MadeBy = CLI
		}
		return e
	}
	excluded := lacks(CLI, provider, "deleteJob")
	excluded.Status, excluded.Reason = apigen.ParityStatusIgnored.String(), "the exclusion's reason"
	r := Report{Entries: []Entry{
		lacks(CLI, provider, "listJobs"), lacks(CLI, provider, "getJob"), lacks(CLI, provider, "renameJob"),
		lacks(CLI, provider, "createJob"), excluded, lacks(app, provider, "listJobs"),
		lacks(CLI, provider, "notInTheSpec"), lacks(CLI, "qits-other-service", "listJobs"),
	}}
	if got := r.CLILacks(); !slices.Equal(got, []string{provider, "qits-other-service"}) {
		t.Errorf("the providers: %v", got)
	}
	spec, err := ReadSpec([]byte(jobsSpec))
	if err != nil {
		t.Fatal(err)
	}
	r.Cover(map[string]map[string]SpecOperation{provider: spec}, ReadHandWritten([]byte(cliCommands)))
	var got []string
	for _, e := range r.Entries {
		got = append(got, strings.Join([]string{e.Provider, e.OperationID, e.LackedBy, e.Status, e.Reason}, "|"))
	}
	want := []string{
		provider + "|createJob|" + CLI + "|unmatched|",
		provider + "|deleteJob|" + CLI + "|ignored|Only a page deletes a job.",
		provider + "|listJobs|" + app + "|unmatched|",
		provider + "|notInTheSpec|" + CLI + "|unmatched|",
		"qits-other-service|listJobs|" + CLI + "|unmatched|",
	}
	if !slices.Equal(got, want) {
		t.Errorf("got  %q\nwant %q", got, want)
	}
}

func TestSizeReportActionIsValid(t *testing.T) {
	raw, err := os.ReadFile("../../docs/openapi.yml")
	if err != nil {
		t.Fatal(err)
	}
	spec, err := ReadSpec(raw)
	if err != nil {
		t.Fatal(err)
	}
	op, ok := spec["getReleaseRequestSizeReport"]
	if !ok || !op.Command {
		t.Fatalf("getReleaseRequestSizeReport not recognized as CLI action: found=%v op=%+v", ok, op)
	}
}
