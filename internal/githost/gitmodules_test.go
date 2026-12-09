package githost_test

import (
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/githost"
)

// A .gitmodules maps each path to its first section; the name is the url's
// last segment without .git, else the path's.
func TestParseGitmodules(t *testing.T) {
	got := githost.ParseGitmodules("[submodule \"a\"]\n\tpath = x/webui\n\turl = ../qits-webui.git\n" +
		"[submodule \"b\"]\n\tPATH = x/webui\n\turl = ../other.git\n" +
		"[core]\n\tpath = ignored\n" +
		"[submodule \"c\"]\n\tpath = lib/tools\n\turl = \n" +
		"[submodule \"d\"]\n\turl = ../no-path.git\n")
	if len(got) != 2 || got["x/webui"].Name() != "qits-webui" || got["lib/tools"].Name() != "tools" {
		t.Fatalf("%+v", got)
	}
}
