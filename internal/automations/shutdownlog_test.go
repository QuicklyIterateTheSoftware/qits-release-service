package automations

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/githost"
)

// cancelledMidPass drives an automation whose start the cancellation
// interrupts, with the process's lifetime life, and answers what was
// logged.
func cancelledMidPass(t *testing.T, life context.Context) string {
	t.Helper()
	w := newWorld(t)
	w.gh.repos = []githost.Repository{{ID: "repo", Archetype: ptr("PROJECT")}}
	w.fold(sha1Fold, map[string]string{".gitmodules": "", "package.json": browser, "src/testing/browser/renderer.txt": "x"})
	if got := w.states(sha1Fold)["screenshot-baselines"]; got != Requested {
		t.Fatal(got)
	}
	var buf bytes.Buffer
	w.s.Log = slog.New(slog.NewTextHandler(&buf, nil))
	w.s.Lifetime = life
	w.run.runErr = fmt.Errorf("the lease was not asked: %w", context.Canceled)
	w.pass()
	return buf.String()
}

// An automation the shutdown interrupted mid-pass is the shutdown, logged
// at INFO: an ERROR opens an incident (qits-5238).
func TestAnAutomationTheShutdownInterruptedIsInfo(t *testing.T) {
	ended, end := context.WithCancel(context.Background())
	end()
	out := cancelledMidPass(t, ended)
	if strings.Contains(out, "level=ERROR") {
		t.Fatalf("the shutdown logged an ERROR:\n%s", out)
	}
	if !strings.Contains(out, `level=INFO msg="an automation could not be driven; the next pass tries again"`) || !strings.Contains(out, "reason=shutdown") {
		t.Fatalf("the interrupted automation was not logged at INFO:\n%s", out)
	}
}

// The same cancellation while the process lives stays an ERROR (qits-5238).
func TestAnAutomationCancelledWhileTheProcessLivesIsError(t *testing.T) {
	out := cancelledMidPass(t, context.Background())
	if !strings.Contains(out, `level=ERROR msg="an automation could not be driven; the next pass tries again"`) {
		t.Fatalf("the cancelled automation was not an ERROR:\n%s", out)
	}
}
