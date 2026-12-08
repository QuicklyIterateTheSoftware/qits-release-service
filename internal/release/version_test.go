package release_test

import (
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/release"
)

// The stamp is Java's: UTC, each part a number with no leading zero.
func TestStamp(t *testing.T) {
	for at, want := range map[time.Time]string{
		time.Date(2026, 7, 31, 9, 30, 59, 0, time.UTC):                    "2026.731.93059",
		time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC):                       "2026.101.0",
		time.Date(2026, 12, 4, 8, 16, 32, 0, time.UTC):                    "2026.1204.81632",
		time.Date(2026, 12, 5, 1, 0, 0, 0, time.FixedZone("CET", 2*3600)): "2026.1204.230000",
	} {
		if got := release.Stamp(at); got != want {
			t.Errorf("Stamp(%v) = %s, want %s", at, got, want)
		}
	}
}

// A Go module's version: v0.YYYYMMDD.HMMSS (owner ruling 2026-12-04).
func TestGoVersion(t *testing.T) {
	for in, want := range map[string]string{"2026.1204.81632": "v0.20261204.81632", "2026.101.0": "v0.20260101.0", "2026.919.40352": "v0.20260919.40352"} {
		if got, err := release.GoVersion(in); err != nil || got != want {
			t.Errorf("GoVersion(%s) = %s %v, want %s", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "2026.0101.0", "2026.1301.0", "2026.100.0", "2026.1204.081632", "v2026.1204.1", "2026.1232.0"} {
		if got, err := release.GoVersion(bad); err == nil {
			t.Errorf("GoVersion(%q) = %s, want an error", bad, got)
		}
	}
}

// TimeOf is Stamp's inverse; a version of no real moment is none.
func TestTimeOf(t *testing.T) {
	at := time.Date(2026, 7, 31, 9, 30, 59, 0, time.UTC)
	if got, ok := release.TimeOf(release.Stamp(at)); !ok || !got.Equal(at) {
		t.Fatal(got, ok)
	}
	for _, v := range []string{"2026.1332.0", "2026.231.0", "2026.101.250000", "1.2", "2026.101.06"} {
		if _, ok := release.TimeOf(v); ok {
			t.Error(v)
		}
	}
}
