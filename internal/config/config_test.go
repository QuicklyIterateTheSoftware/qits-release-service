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
	t.Setenv("QITS_RELEASE_GITHOST_URL", "")
	t.Setenv("QITS_EVENTSTREAM_NAME_PREFIX", "")
	t.Setenv("QITS_DOMAIN", "example.test")
}

func TestLoadDefaults(t *testing.T) {
	set(t)
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.Addr != ":8080" || c.DBRetryDeadline != 15*time.Second || c.FoldInterval != 30*time.Second ||
		c.GithostURL != "https://githost.qits.example.test" || c.EventPrefix != "" {
		t.Fatalf("defaults: %+v", c)
	}
}

func TestLoadReadsTheGithostAndThePrefix(t *testing.T) {
	set(t)
	t.Setenv("QITS_RELEASE_GITHOST_URL", "http://dev-qits-githost:8080/")
	t.Setenv("QITS_EVENTSTREAM_NAME_PREFIX", "shadow.")
	t.Setenv("QITS_RELEASE_FOLD_INTERVAL", "5s")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.GithostURL != "http://dev-qits-githost:8080" || c.EventPrefix != "shadow." || c.FoldInterval != 5*time.Second {
		t.Fatalf("%+v", c)
	}
}

// No githost address, a bad one and a bad prefix each stop the start.
func TestLoadRefusesABadGithostOrPrefix(t *testing.T) {
	for _, c := range []struct{ name, value, want string }{
		{"QITS_DOMAIN", "", "QITS_RELEASE_GITHOST_URL"},
		{"QITS_RELEASE_GITHOST_URL", "githost:8080", "QITS_RELEASE_GITHOST_URL"},
		{"QITS_RELEASE_GITHOST_URL", "https://githost/?x=1", "QITS_RELEASE_GITHOST_URL"},
		{"QITS_EVENTSTREAM_NAME_PREFIX", "1shadow", "QITS_EVENTSTREAM_NAME_PREFIX"},
		{"QITS_EVENTSTREAM_NAME_PREFIX", "sha dow", "QITS_EVENTSTREAM_NAME_PREFIX"},
		{"QITS_RELEASE_FOLD_INTERVAL", "never", "QITS_RELEASE_FOLD_INTERVAL"},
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
