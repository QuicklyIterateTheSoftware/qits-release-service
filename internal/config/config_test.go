package config

import (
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
	t.Setenv("QITS_RELEASE_STALL_PENDING", "")
	t.Setenv("QITS_RELEASE_STALL_READY", "")
	t.Setenv("QITS_RELEASE_STALL_RELEASED", "")
	t.Setenv("QITS_RELEASE_STEP_START_TIMEOUT", "")
	t.Setenv("QITS_RELEASE_PREPARER_EXECS", "")
	t.Setenv("QITS_RELEASE_GITHOST_URL", "")
	t.Setenv("QITS_RELEASE_PROJECTS_URL", "")
	t.Setenv("QITS_RELEASE_SEALING_KEY", "")
	t.Setenv("QITS_RELEASE_CONTAINER_IDLE_CAP", "")
	t.Setenv("QITS_RELEASE_CONFINE_GIT", "")
	t.Setenv("QITS_RELEASE_STEP_DAEMON", "")
	t.Setenv("QITS_RELEASE_STEP_DAEMON_TARGETS", "")
	t.Setenv("QITS_DOMAIN", "example.test")
}

func TestLoadDefaults(t *testing.T) {
	set(t)
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.Addr != ":8080" || c.DBRetryDeadline != 15*time.Second || c.FoldInterval != 30*time.Second ||
		c.StepInterval != 10*time.Second || c.StepStartTimeout != 900*time.Second || c.PreparerExecs != 4 || c.ContainerIdleCap != time.Hour || !c.ConfineGit || c.StepDaemon || c.StepDaemonTargets != nil || c.Domain != "example.test" ||
		c.GithostURL != "https://githost.qits.example.test" || c.ProjectsURL != "https://projects.qits.example.test" {
		t.Fatalf("defaults: %+v", c)
	}
}

func TestLoadReadsTheGithostAndIntervals(t *testing.T) {
	set(t)
	t.Setenv("QITS_RELEASE_GITHOST_URL", "http://dev-qits-githost:8080/")
	t.Setenv("QITS_RELEASE_PROJECTS_URL", "http://dev-qits-projects:8080")
	t.Setenv("QITS_RELEASE_FOLD_INTERVAL", "5s")
	t.Setenv("QITS_RELEASE_STEP_INTERVAL", "2s")
	t.Setenv("QITS_RELEASE_STEP_START_TIMEOUT", "10m")
	t.Setenv("QITS_RELEASE_PREPARER_EXECS", "8")
	t.Setenv("QITS_RELEASE_CONTAINER_IDLE_CAP", "90m")
	t.Setenv("QITS_RELEASE_CONFINE_GIT", "false")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.GithostURL != "http://dev-qits-githost:8080" || c.ProjectsURL != "http://dev-qits-projects:8080" || c.FoldInterval != 5*time.Second ||
		c.StepInterval != 2*time.Second || c.StepStartTimeout != 10*time.Minute ||
		c.PreparerExecs != 8 || c.ContainerIdleCap != 90*time.Minute || c.ConfineGit {
		t.Fatalf("%+v", c)
	}
}

// No githost address, a bad one or a bad duration stops the start.
func TestLoadRefusesABadGithostOrInterval(t *testing.T) {
	for _, c := range []struct{ name, value, want string }{
		{"QITS_DOMAIN", "", "QITS_RELEASE_GITHOST_URL"},
		{"QITS_RELEASE_GITHOST_URL", "githost:8080", "QITS_RELEASE_GITHOST_URL"},
		{"QITS_RELEASE_GITHOST_URL", "https://githost/?x=1", "QITS_RELEASE_GITHOST_URL"},
		{"QITS_RELEASE_PROJECTS_URL", "projects:8080", "QITS_RELEASE_PROJECTS_URL"},
		{"QITS_RELEASE_FOLD_INTERVAL", "never", "QITS_RELEASE_FOLD_INTERVAL"},
		{"QITS_RELEASE_STEP_INTERVAL", "never", "QITS_RELEASE_STEP_INTERVAL"},
		{"QITS_RELEASE_STALL_READY", "never", "QITS_RELEASE_STALL_READY"},
		{"QITS_RELEASE_STALL_RELEASED", "-1h", "QITS_RELEASE_STALL_RELEASED"},
		{"QITS_RELEASE_STEP_START_TIMEOUT", "-5s", "QITS_RELEASE_STEP_START_TIMEOUT"},
		{"QITS_RELEASE_CONTAINER_IDLE_CAP", "0", "QITS_RELEASE_CONTAINER_IDLE_CAP"},
		{"QITS_RELEASE_CONFINE_GIT", "maybe", "QITS_RELEASE_CONFINE_GIT"},
		{"QITS_RELEASE_STEP_DAEMON", "true", "QITS_RELEASE_STEP_DAEMON"},
		{"QITS_RELEASE_STEP_DAEMON_TARGETS", "a,b c", "QITS_RELEASE_STEP_DAEMON_TARGETS"},
		{"QITS_RELEASE_STEP_DAEMON_TARGETS", "a,*", "QITS_RELEASE_STEP_DAEMON_TARGETS"},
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

// The stall thresholds default to 2h, 1h and 1h; zero turns one off.
func TestLoadReadsTheStallThresholds(t *testing.T) {
	set(t)
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.StallPending != 2*time.Hour || c.StallReady != time.Hour || c.StallReleased != time.Hour {
		t.Fatalf("defaults: %v %v %v", c.StallPending, c.StallReady, c.StallReleased)
	}
	t.Setenv("QITS_RELEASE_STALL_PENDING", "0")
	t.Setenv("QITS_RELEASE_STALL_READY", "30m")
	t.Setenv("QITS_RELEASE_STALL_RELEASED", "0s")
	if c, err = Load(); err != nil {
		t.Fatal(err)
	}
	if c.StallPending != 0 || c.StallReady != 30*time.Minute || c.StallReleased != 0 {
		t.Fatalf("set: %v %v %v", c.StallPending, c.StallReady, c.StallReleased)
	}
}

// The sealing key (qits-4180): absent is none, 32 bytes of base64 are
// read, anything else stops the start without naming the value.
func TestLoadReadsTheSealingKey(t *testing.T) {
	set(t)
	c, err := Load()
	if err != nil || c.SealingKey != nil {
		t.Fatalf("unset: %v, %v", c.SealingKey, err)
	}
	key := strings.Repeat("A", 43) + "="
	t.Setenv("QITS_RELEASE_SEALING_KEY", key)
	if c, err = Load(); err != nil || len(c.SealingKey) != 32 {
		t.Fatalf("set: %d bytes, %v", len(c.SealingKey), err)
	}
	t.Setenv("QITS_RELEASE_SEALING_KEY", strings.Repeat("A", 43))
	if c, err = Load(); err != nil || len(c.SealingKey) != 32 {
		t.Fatalf("unpadded: %d bytes, %v", len(c.SealingKey), err)
	}
	for _, bad := range []string{"c2hvcnQ=", "not base64!"} {
		t.Setenv("QITS_RELEASE_SEALING_KEY", bad)
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "QITS_RELEASE_SEALING_KEY") || strings.Contains(err.Error(), bad) {
			t.Fatalf("%q: %v", bad, err)
		}
	}
}

// The Go module prefix is the domain's unless it is set (qits-4823), and a
// value that could make foreign modules the platform's own stops the start.
func TestLoadGoModulePrefix(t *testing.T) {
	set(t)
	if c, err := Load(); err != nil || c.GoModulePrefix != "qits.example.test" {
		t.Fatalf("unset: %q %v", c.GoModulePrefix, err)
	}
	t.Setenv("QITS_GO_MODULE_PREFIX", "qits.example.org")
	if c, err := Load(); err != nil || c.GoModulePrefix != "qits.example.org" || c.Domain != "example.test" ||
		c.GithostURL != "https://githost.qits.example.test" {
		t.Fatalf("set: %+v %v", c, err)
	}
	for _, bad := range []string{"", " ", "github.com", "golang.org", "example.org", "https://qits.example.org", "qits.example.org/", "qits.example.org/x",
		"qits", "qits.", "qits.org", "qits..org", "qits.example.org.", "qits.Example.org", "qits.example.org:443", "qits.example.org,github.com", "qits.*.org"} {
		t.Setenv("QITS_GO_MODULE_PREFIX", bad)
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "QITS_GO_MODULE_PREFIX") {
			t.Errorf("%q: %v, want an error that names the setting", bad, err)
		}
	}
}

// The step daemon (qits-5338): off by default, on puts it into containers;
// its targets are a list of ids or names, or every target.
func TestLoadReadsTheStepDaemon(t *testing.T) {
	set(t)
	t.Setenv("QITS_RELEASE_STEP_DAEMON", "ON")
	t.Setenv("QITS_RELEASE_STEP_DAEMON_TARGETS", " workstation, 983a0438-1 ,")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if !c.StepDaemon || strings.Join(c.StepDaemonTargets, "|") != "workstation|983a0438-1" {
		t.Fatalf("%v %q", c.StepDaemon, c.StepDaemonTargets)
	}
	t.Setenv("QITS_RELEASE_STEP_DAEMON", "off")
	t.Setenv("QITS_RELEASE_STEP_DAEMON_TARGETS", "*")
	if c, err = Load(); err != nil || c.StepDaemon || strings.Join(c.StepDaemonTargets, "|") != "*" {
		t.Fatalf("%v %q %v", c.StepDaemon, c.StepDaemonTargets, err)
	}
}
