package checkout_test

import (
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/automations"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/testkit/gitserver"
)

// qits-5146: a request is readable while one of its automations runs.
func TestARequestIsReadWhileItsAutomationRuns(t *testing.T) {
	f := newFixture(t)
	f.sys.run = true
	f.s.Automations = rules{}
	gitserver.Git(t, f.repo.Bare(), "config", "http.receivepack", "true")
	k := automations.Kind{Name: "entity-exposure", Script: "sleep 1\nmkdir -p docs\necho '{\"a\":1}' > docs/entities.json\n", MemoryMB: 100, TimeoutSeconds: 60}
	f.s.AutomationSteps = func(string) ([]dsl.PlanStep, bool) { return automations.Steps(k, f.s.ToolsImage), true }
	r := f.open(requests.Pending)
	f.fold(r, requests.Folded, nil)
	if _, err := f.s.RunAutomation(f.ctx, r.ID, k.Name, f.mergedSha(r.ID)); err != nil {
		t.Fatal(err)
	}
	f.until("the automation runs", func() bool {
		return f.worktree(r.ID, apigen.ReleaseWorktreeKindAutomation.String()).State == apigen.ReleaseWorktreeDtoStateAutomation
	})
	body, err := json.Marshal(f.worktree(r.ID, apigen.ReleaseWorktreeKindAutomation.String()))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), `"state":"AUTOMATION"`) {
		t.Fatalf("%s", body)
	}
}

// qits-5146: the document's enum has every worktree state the code writes. The
// Go code writes the enum's own values; this holds the words in the SQL.
func TestTheDocumentHasEveryWorktreeStateTheSQLWrites(t *testing.T) {
	src, err := os.ReadFile("../store/queries/checkout.sql")
	if err != nil {
		t.Fatal(err)
	}
	write := regexp.MustCompile(`(?s)^\s*(update|insert into) release_worktree\b`)
	comment := regexp.MustCompile(`(?m)^--.*$`)
	word := regexp.MustCompile(`'([A-Z_]+)'`)
	written := map[string]bool{}
	for _, query := range strings.Split(string(src), "-- name: ")[1:] {
		_, sql, _ := strings.Cut(query, "\n")
		sql = comment.ReplaceAllString(sql, "")
		if !write.MatchString(sql) {
			continue
		}
		// What stands after "where" is read, not written.
		sql, _, _ = strings.Cut(sql, "\nwhere ")
		for _, m := range word.FindAllStringSubmatch(sql, -1) {
			written[m[1]] = true
			if _, err := apigen.ParseReleaseWorktreeDtoState(m[1]); err != nil {
				t.Errorf("%v: add it to docs/openapi.yml", err)
			}
		}
	}
	for _, want := range []string{checkout.Waiting, checkout.Lent} {
		if !written[want] {
			t.Errorf("no query writes %s any more: %v", want, written)
		}
	}
}
