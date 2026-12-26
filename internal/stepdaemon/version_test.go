package stepdaemon

import (
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/buildinfo"
)

func TestVersionPrefersLinkTimeVersion(t *testing.T) {
	old := buildinfo.Version
	t.Cleanup(func() { buildinfo.Version = old })
	buildinfo.Version = "2026.1226.1"
	if got := version(); got != "2026.1226.1" {
		t.Fatalf("version() = %q, want the link-time version", got)
	}
}
