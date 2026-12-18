package apkversion

import (
	"testing"
	"time"
)

func TestFromCalver(t *testing.T) {
	for _, tc := range []struct {
		version string
		want    int64
	}{
		// 351 days, 16 h, 25 min (the 26 s do not make a minute).
		{"2026.1218.162526", 351*1440 + 16*60 + 25},
		{"2026.101.100", 1},
		{"2026.101.59", 0},
		{"2026.919.40352", int64(time.Date(2026, 9, 19, 4, 3, 52, 0, time.UTC).Sub(Epoch) / time.Minute)},
		{"2027.101.0", 365 * 1440},
	} {
		got, err := FromCalver(tc.version)
		if tc.want == 0 {
			if err == nil {
				t.Errorf("%s: %d, want an error (no positive code)", tc.version, got)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("%s: %d %v, want %d", tc.version, got, err, tc.want)
		}
	}
	if got, _ := FromCalver("2026.1218.162526"); got != 506425 {
		t.Errorf("2026.1218.162526 is %d minutes, want 506425", got)
	}
	for _, bad := range []string{"", "2026.1218", "2026.1318.0", "2026.1232.0", "2026.0101.0", "2026.1218.246000", "2026.1218.016000", "2025.1218.0", "v0.20261218.162526", "2026.230.0"} {
		if got, err := FromCalver(bad); err == nil {
			t.Errorf("%q: %d, want an error", bad, got)
		}
	}
}

func TestOf(t *testing.T) {
	env := map[string]string{}
	getenv := func(k string) string { return env[k] }
	if got, err := Of(getenv, "2026.1218.162526"); err != nil || got != 506425 {
		t.Errorf("fallback: %d %v", got, err)
	}
	env[Env] = "42"
	if got, err := Of(getenv, "2026.1218.162526"); err != nil || got != 42 {
		t.Errorf("from %s: %d %v", Env, got, err)
	}
	for _, bad := range []string{"0", "-1", "007", "x", "2100000001", "99999999999"} {
		env[Env] = bad
		if got, err := Of(getenv, "2026.1218.162526"); err == nil {
			t.Errorf("%s=%q: %d, want an error", Env, bad, got)
		}
	}
}
