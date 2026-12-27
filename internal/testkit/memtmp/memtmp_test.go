package memtmp

import (
	"os"
	"path/filepath"
	"testing"
)

func TestTheFilesGoToTheStepsMemoryFolder(t *testing.T) {
	root := t.TempDir()
	step := filepath.Join(root, "step.1")
	if err := os.Mkdir(step, 0o700); err != nil {
		t.Fatal(err)
	}
	before := os.TempDir()
	t.Setenv("TMPDIR", before)
	t.Setenv("QITS_GO_TMP", root)
	t.Setenv("GOENV", filepath.Join(step, "env"))
	use(1 << 62)()
	if got := os.TempDir(); got != before {
		t.Fatalf("TMPDIR is %s although there is too little room", got)
	}
	remove := use(1)
	dir := os.TempDir()
	if filepath.Dir(dir) != step {
		t.Fatalf("TMPDIR is %s, not below %s", dir, step)
	}
	remove()
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("%s is still there: %v", dir, err)
	}
}

func TestWithoutAMemoryFolderNothingChanges(t *testing.T) {
	for name, env := range map[string][2]string{
		"no folder":            {"", "/x/step.1/env"},
		"no settings file":     {"/x", ""},
		"settings file beside": {"/x", "/home/u/.config/go/env"},
		"relative":             {"/x", "off"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("TMPDIR", "/before")
			t.Setenv("QITS_GO_TMP", env[0])
			t.Setenv("GOENV", env[1])
			Use()()
			if got := os.Getenv("TMPDIR"); got != "/before" {
				t.Errorf("TMPDIR = %q", got)
			}
		})
	}
}
