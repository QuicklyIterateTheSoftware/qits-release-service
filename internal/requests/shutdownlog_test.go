package requests_test

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// readyCancelled hands a request over at READY on an already cancelled
// call context, and answers what was logged.
func readyCancelled(t *testing.T, life context.Context) string {
	t.Helper()
	_, s, gh := setup(t)
	s.Releases = githost.New(gh.URL, testkit.Tokens("service-bearer"))
	var buf bytes.Buffer
	s.Log = slog.New(slog.NewTextHandler(&buf, nil))
	s.Lifetime = life
	c, cancel := context.WithCancel(context.Background())
	cancel()
	s.ReadyNow(c)
	return buf.String()
}

// A release pass the shutdown cancelled is the shutdown, logged at INFO:
// an ERROR opens an incident (qits-5238).
func TestReadyPassCancelledByTheShutdownIsInfo(t *testing.T) {
	ended, end := context.WithCancel(context.Background())
	end()
	out := readyCancelled(t, ended)
	if strings.Contains(out, "level=ERROR") {
		t.Fatalf("the shutdown logged an ERROR:\n%s", out)
	}
	if !strings.Contains(out, `level=INFO msg="a release pass failed; the next one tries again"`) || !strings.Contains(out, "reason=shutdown") {
		t.Fatalf("the shutdown's pass was not logged at INFO:\n%s", out)
	}
}

// A cancelled pass while the process lives is no shutdown (a client gone
// away), and stays an ERROR (qits-5238).
func TestReadyPassCancelledWhileTheProcessLivesIsError(t *testing.T) {
	out := readyCancelled(t, context.Background())
	if !strings.Contains(out, `level=ERROR msg="a release pass failed; the next one tries again"`) {
		t.Fatalf("a cancelled pass while the process lives was not an ERROR:\n%s", out)
	}
}
