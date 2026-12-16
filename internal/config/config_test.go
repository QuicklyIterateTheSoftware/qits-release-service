package config

import (
	"os"
	"reflect"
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
	t.Setenv("QITS_RELEASE_PREPARER_EXECS", "")
	t.Setenv("QITS_ARTIFACTS_CLI_PACKAGE", "")
	t.Setenv("QITS_ARTIFACTS_CLI_VERSION", "")
	t.Setenv("QITS_RELEASE_GITHOST_URL", "")
	t.Setenv("QITS_RELEASE_PROJECTS_URL", "")
	t.Setenv("QITS_DOMAIN", "example.test")
}

func TestLoadDefaults(t *testing.T) {
	set(t)
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.Addr != ":8080" || c.DBRetryDeadline != 15*time.Second || c.FoldInterval != 30*time.Second ||
		c.StepInterval != 10*time.Second || c.StepStartTimeout != 900*time.Second || c.PreparerExecs != 4 || c.Domain != "example.test" || c.CLIPackage != "" ||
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
	t.Setenv("QITS_ARTIFACTS_CLI_PACKAGE", "qits-cli")
	t.Setenv("QITS_ARTIFACTS_CLI_VERSION", "2026.1208.1")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.GithostURL != "http://dev-qits-githost:8080" || c.ProjectsURL != "http://dev-qits-projects:8080" || c.FoldInterval != 5*time.Second ||
		c.StepInterval != 2*time.Second || c.StepStartTimeout != 10*time.Minute || c.CLIPackage != "qits-cli" || c.CLIVersion != "2026.1208.1" ||
		c.PreparerExecs != 8 {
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
		{"QITS_RELEASE_STEP_START_TIMEOUT", "-5s", "QITS_RELEASE_STEP_START_TIMEOUT"},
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

// qits-3959: own image builds are off unless the setting turns them on,
// until an own build is proven live.
func TestOwnImageBuildsAreOffByDefault(t *testing.T) {
	set(t)
	t.Setenv("QITS_RELEASE_OWN_IMAGE_BUILDS", "")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.OwnImageBuilds {
		t.Fatal("own image builds are on by default")
	}
	t.Setenv("QITS_RELEASE_OWN_IMAGE_BUILDS", "true")
	if c, err = Load(); err != nil || !c.OwnImageBuilds {
		t.Fatalf("QITS_RELEASE_OWN_IMAGE_BUILDS=true did not turn them on: %v", err)
	}
}

// qits-3959: one repository builds its own images by default, so an own
// build is proven live before the bool turns true.
func TestOwnImageBuildRepositories(t *testing.T) {
	set(t)
	const k = "QITS_RELEASE_OWN_IMAGE_BUILD_REPOSITORIES"
	for _, tc := range []struct {
		set  bool
		in   string
		want []string
	}{
		{false, "", []string{"qits-public-service"}},
		{true, " qits-a , qits-b,, ", []string{"qits-a", "qits-b"}},
		{true, "", []string{}},
	} {
		if tc.set {
			t.Setenv(k, tc.in)
		} else {
			t.Setenv(k, "")
			os.Unsetenv(k)
		}
		c, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(c.OwnImageBuildRepositories, tc.want) {
			t.Fatalf("set=%v %q: %#v, want %#v", tc.set, tc.in, c.OwnImageBuildRepositories, tc.want)
		}
	}
}
