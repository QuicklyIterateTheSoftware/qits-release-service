package config

import (
	"os"
	"strings"
	"testing"
	"time"
)

// set gives every required setting a value.
func set(t *testing.T) {
	t.Helper()
	for _, name := range Required {
		t.Setenv(name, "x")
	}
	t.Setenv("QITS_HTTP_ADDR", "")
	t.Setenv("QITS_RELEASE_DB_RETRY_DEADLINE", "")
	t.Setenv("QITS_RELEASE_FOLD_INTERVAL", "")
	t.Setenv("QITS_RELEASE_STEP_INTERVAL", "")
	t.Setenv("QITS_RELEASE_STEP_START_TIMEOUT", "")
	t.Setenv("QITS_RELEASE_SHADOW_HOLD", "")
	t.Setenv("QITS_RELEASE_RUNNER", "")
	t.Setenv("QITS_RELEASE_PREPARER_EXECS", "")
	t.Setenv("QITS_ARTIFACTS_CLI_PACKAGE", "")
	t.Setenv("QITS_ARTIFACTS_CLI_VERSION", "")
	t.Setenv("QITS_RELEASE_GITHOST_URL", "")
	t.Setenv("QITS_RELEASE_PROJECTS_URL", "")
	unset(t, "QITS_EVENTSTREAM_NAME_PREFIX")
	unset(t, "QITS_RELEASE_SHADOW_TRIGGER")
	t.Setenv("QITS_DOMAIN", "example.test")
}

// unset removes name for the test; t.Setenv puts the old value back after.
func unset(t *testing.T, name string) {
	t.Helper()
	t.Setenv(name, "")
	if err := os.Unsetenv(name); err != nil {
		t.Fatal(err)
	}
}

func TestLoadDefaults(t *testing.T) {
	set(t)
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.Addr != ":8080" || c.DBRetryDeadline != 15*time.Second || c.FoldInterval != 30*time.Second ||
		c.StepInterval != 10*time.Second || c.StepStartTimeout != 900*time.Second || c.ShadowHold != 2*time.Hour || c.Domain != "example.test" || c.CLIPackage != "" ||
		c.GithostURL != "https://githost.qits.example.test" || c.ProjectsURL != "https://projects.qits.example.test" || c.EventPrefix != ShadowPrefix || c.ShadowTrigger {
		t.Fatalf("defaults: %+v", c)
	}
}

func TestLoadReadsTheGithostAndThePrefix(t *testing.T) {
	set(t)
	t.Setenv("QITS_RELEASE_GITHOST_URL", "http://dev-qits-githost:8080/")
	t.Setenv("QITS_RELEASE_PROJECTS_URL", "http://dev-qits-projects:8080")
	t.Setenv("QITS_EVENTSTREAM_NAME_PREFIX", "shadow.")
	t.Setenv("QITS_RELEASE_FOLD_INTERVAL", "5s")
	t.Setenv("QITS_RELEASE_STEP_INTERVAL", "2s")
	t.Setenv("QITS_RELEASE_STEP_START_TIMEOUT", "10m")
	t.Setenv("QITS_RELEASE_SHADOW_HOLD", "30m")
	t.Setenv("QITS_RELEASE_RUNNER", "pipeline")
	t.Setenv("QITS_RELEASE_PREPARER_EXECS", "8")
	t.Setenv("QITS_ARTIFACTS_CLI_PACKAGE", "qits-cli")
	t.Setenv("QITS_ARTIFACTS_CLI_VERSION", "2026.1208.1")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.GithostURL != "http://dev-qits-githost:8080" || c.ProjectsURL != "http://dev-qits-projects:8080" || c.EventPrefix != "shadow." || c.FoldInterval != 5*time.Second ||
		c.StepInterval != 2*time.Second || c.StepStartTimeout != 10*time.Minute || c.ShadowHold != 30*time.Minute || c.CLIPackage != "qits-cli" || c.CLIVersion != "2026.1208.1" ||
		c.Runner != RunnerPipeline || c.PreparerExecs != 8 {
		t.Fatalf("%+v", c)
	}
}

// Unset, the prefix is shadow.; set but empty (or blank), there is none.
func TestLoadTellsAnUnsetPrefixFromAnEmptyOne(t *testing.T) {
	for _, c := range []struct {
		value *string
		want  string
	}{{nil, "shadow."}, {ptr(""), ""}, {ptr("  "), ""}, {ptr("trial."), "trial."}} {
		set(t)
		if c.value != nil {
			t.Setenv("QITS_EVENTSTREAM_NAME_PREFIX", *c.value)
		}
		got, err := Load()
		if err != nil || got.EventPrefix != c.want {
			t.Errorf("%v: got %q, %v; want %q", c.value, got.EventPrefix, err, c.want)
		}
	}
}

func ptr(s string) *string { return &s }

// No githost address, a bad one and a bad prefix each stop the start.
func TestLoadRefusesABadGithostOrPrefix(t *testing.T) {
	for _, c := range []struct{ name, value, want string }{
		{"QITS_DOMAIN", "", "QITS_RELEASE_GITHOST_URL"},
		{"QITS_RELEASE_GITHOST_URL", "githost:8080", "QITS_RELEASE_GITHOST_URL"},
		{"QITS_RELEASE_GITHOST_URL", "https://githost/?x=1", "QITS_RELEASE_GITHOST_URL"},
		{"QITS_RELEASE_PROJECTS_URL", "projects:8080", "QITS_RELEASE_PROJECTS_URL"},
		{"QITS_EVENTSTREAM_NAME_PREFIX", "1shadow", "QITS_EVENTSTREAM_NAME_PREFIX"},
		{"QITS_EVENTSTREAM_NAME_PREFIX", "sha dow", "QITS_EVENTSTREAM_NAME_PREFIX"},
		{"QITS_RELEASE_FOLD_INTERVAL", "never", "QITS_RELEASE_FOLD_INTERVAL"},
		{"QITS_RELEASE_STEP_INTERVAL", "never", "QITS_RELEASE_STEP_INTERVAL"},
		{"QITS_RELEASE_STEP_START_TIMEOUT", "-5s", "QITS_RELEASE_STEP_START_TIMEOUT"},
		{"QITS_RELEASE_SHADOW_HOLD", "soon", "QITS_RELEASE_SHADOW_HOLD"},
		{"QITS_RELEASE_RUNNER", "docker", "QITS_RELEASE_RUNNER"},
		{"QITS_RELEASE_PREPARER_EXECS", "0", "QITS_RELEASE_PREPARER_EXECS"},
		{"QITS_RELEASE_PREPARER_EXECS", "many", "QITS_RELEASE_PREPARER_EXECS"},
	} {
		set(t)
		t.Setenv(c.name, c.value)
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s=%q: %v", c.name, c.value, err)
		}
	}
}

func TestLoadReadsSettings(t *testing.T) {
	set(t)
	t.Setenv("QITS_HTTP_ADDR", "127.0.0.1:9000")
	for in, want := range map[string]time.Duration{"20s": 20 * time.Second, "20S": 20 * time.Second, "PT1M": time.Minute} {
		t.Setenv("QITS_RELEASE_DB_RETRY_DEADLINE", in)
		c, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		if c.Addr != "127.0.0.1:9000" || c.DBRetryDeadline != want {
			t.Fatalf("%s: %+v", in, c)
		}
	}
}

// Each required setting that is missing or blank stops the start, and the
// error names it.
func TestLoadRefusesAMissingSetting(t *testing.T) {
	for _, name := range Required {
		for _, value := range []string{"", "  "} {
			t.Run(name+"="+value, func(t *testing.T) {
				set(t)
				t.Setenv(name, value)
				_, err := Load()
				if err == nil || !strings.Contains(err.Error(), name) {
					t.Fatalf("got %v, want an error naming %s", err, name)
				}
			})
		}
	}
}

// With nothing set, the error names every required setting at once.
func TestLoadNamesEveryMissingSetting(t *testing.T) {
	for _, name := range Required {
		t.Setenv(name, "")
	}
	_, err := Load()
	if err == nil {
		t.Fatal("started without settings")
	}
	for _, name := range Required {
		if !strings.Contains(err.Error(), name) {
			t.Fatalf("%v does not name %s", err, name)
		}
	}
}

func TestLoadRefusesABadDuration(t *testing.T) {
	for _, v := range []string{"soon", "-5s", "0s"} {
		set(t)
		t.Setenv("QITS_RELEASE_DB_RETRY_DEADLINE", v)
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "QITS_RELEASE_DB_RETRY_DEADLINE") {
			t.Fatalf("%q: %v", v, err)
		}
	}
}

// The tools image is release-tools:latest unless set; when set it is a
// build image with a tag or a digest.
func TestToolsImage(t *testing.T) {
	set(t)
	for v, ok := range map[string]bool{
		"": true, "qits/build-images/release-tools:2026.1208.1": true,
		"qits/build-images/release-tools@sha256:" + strings.Repeat("a", 64): true,
		"qits/qits-release:latest": false, "qits/build-images/release-tools": false, "qits/build-images/x:$(id)": false,
	} {
		t.Setenv("QITS_RELEASE_TOOLS_IMAGE", v)
		c, err := Load()
		want := v
		if v == "" {
			want = DefaultToolsImage
		}
		if (err == nil) != ok || err == nil && c.ToolsImage != want {
			t.Errorf("%q: %v %q", v, err, c.ToolsImage)
		}
	}
}

// The shadow trigger is on or off; unset or blank is off, and any other
// word stops the start, naming the setting.
func TestShadowTrigger(t *testing.T) {
	for v, want := range map[string]bool{"": false, " ": false, "off": false, "on": true, "ON": true, " Off ": false} {
		set(t)
		t.Setenv("QITS_RELEASE_SHADOW_TRIGGER", v)
		c, err := Load()
		if err != nil || c.ShadowTrigger != want {
			t.Errorf("%q: %v %v", v, err, c.ShadowTrigger)
		}
	}
	for _, v := range []string{"yes", "true", "1", "of"} {
		set(t)
		t.Setenv("QITS_RELEASE_SHADOW_TRIGGER", v)
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "QITS_RELEASE_SHADOW_TRIGGER") {
			t.Errorf("%q: %v", v, err)
		}
	}
}

// Direct ingress (qits-3260): on by default, each part a setting; a value
// that is not a boolean refuses to start.
func TestTheIngressSettings(t *testing.T) {
	set(t)
	names := []string{"QITS_INGRESS_TLS_ENABLED", "QITS_INGRESS_AUTH_ENABLED", "QITS_INGRESS_CORS_ENABLED"}
	for _, k := range append(names, "QITS_HTTPS_ADDR") {
		t.Setenv(k, "")
	}
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.Addr != ":8080" || c.TLSAddr != ":443" || c.Ingress != (Ingress{TLS: true, Gate: true, CORS: true}) {
		t.Fatalf("%+v %+v", c.TLSAddr, c.Ingress)
	}
	t.Setenv("QITS_HTTPS_ADDR", ":9443")
	for _, k := range names {
		t.Setenv(k, "false")
	}
	if c, err := Load(); err != nil || c.TLSAddr != ":9443" || c.Ingress != (Ingress{}) {
		t.Fatalf("%+v %v", c.Ingress, err)
	}
	for _, k := range names {
		t.Setenv(k, "off-ish")
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), k) {
			t.Fatalf("%s: %v", k, err)
		}
		t.Setenv(k, "")
	}
}
