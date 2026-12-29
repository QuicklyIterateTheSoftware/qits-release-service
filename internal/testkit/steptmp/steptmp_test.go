package steptmp

import "testing"

func TestAPathOfTheTestStays(t *testing.T) {
	for name, c := range map[string]struct{ own, text, want string }{
		"a plain /tmp":          {"/tmp", "a /tmp/qits-x b", "a /t/qits-x b"},
		"a step's own":          {"/tmp/qits-step-1", "/tmp/qits-step-1/T/gate /tmp/qits-x", "/tmp/qits-step-1/T/gate /t/qits-x"},
		"a trailing slash":      {"/tmp/qits-step-1/", "/tmp/qits-step-1/gate", "/tmp/qits-step-1/gate"},
		"another step's":        {"/tmp/qits-step-1", "/tmp/qits-step-12/gate", "/t/qits-step-12/gate"},
		"a directory elsewhere": {"/var/tmp", "/var/tmp/a /tmp/qits-x", "/var/tmp/a /t/qits-x"},
	} {
		if got := replace(c.text, "/tmp/qits-", "/t/qits-", c.own); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}
