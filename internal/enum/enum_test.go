package enum_test

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/enum"
)

// qits-5146: a stored word the document lacks is no value, and the log names it.
func TestAWordTheDocumentLacksIsLogged(t *testing.T) {
	var out bytes.Buffer
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&out, nil)))
	t.Cleanup(func() { slog.SetDefault(before) })

	if got := enum.Of(apigen.ParseReleaseWorktreeDtoState, "READY"); got != apigen.ReleaseWorktreeDtoStateReady || out.Len() != 0 {
		t.Fatalf("%v, logged %q", got, out.String())
	}
	if got := enum.Of(apigen.ParseReleaseWorktreeDtoState, "NAPPING"); !got.IsZero() {
		t.Fatalf("%v", got)
	}
	if !strings.Contains(out.String(), "NAPPING") || !strings.Contains(out.String(), "ReleaseWorktreeDtoState") {
		t.Fatalf("logged %q", out.String())
	}
}
