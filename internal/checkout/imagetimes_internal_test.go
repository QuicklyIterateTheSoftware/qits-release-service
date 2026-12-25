package checkout

import (
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// qits-5243: an image that keeps its layers' file times is the same command
// with one variable more. Any other image's has no trace of the setting, so
// its command is what it was before the setting. Only the build that exports
// an image has it.
func TestOnlyAnImageThatKeepsItsTimesTellsItsCommand(t *testing.T) {
	plain, err := ownBuildLease(ownLease())
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := plain.Env[ownKeepTimes]; ok {
		t.Fatalf("a build without the setting is told %s=%q", ownKeepTimes, v)
	}
	l := ownLease()
	l.KeepTimestamps = true
	kept, err := ownBuildLease(l)
	if err != nil {
		t.Fatal(err)
	}
	want := maps.Clone(plain.Env)
	want[ownKeepTimes] = "1"
	if !maps.Equal(kept.Env, want) || kept.OwnerRef != plain.OwnerRef {
		t.Fatalf("%s %+v\nwant %s %+v", kept.OwnerRef, kept.Env, plain.OwnerRef, want)
	}
	l = ownLease()
	l.KeepTimestamps, l.ImageBuild.Push, l.ImageBuild.OutputDir = true, false, "out"
	if e, err := ownBuildLease(l); err != nil || e.Env[ownKeepTimes] != "" {
		t.Fatalf("an export that makes no image has %s=%q (%v)", ownKeepTimes, e.Env[ownKeepTimes], err)
	}
}

// qits-5243: the setting is no part of a build's key, as release.yml at the
// release commit fixes it: a build an older service started is found again.
func TestTheSettingIsNoPartOfABuildsKey(t *testing.T) {
	b := ImageBuild{RequestID: "r", Version: "1.2.3", Generation: 1, Name: "qits/x"}
	k := b
	k.KeepTimestamps = true
	if a, b := imageBuildOwnerRef(b), imageBuildOwnerRef(k); a != b {
		t.Fatalf("%s and %s", a, b)
	}
}

// qits-5243: the script hands buildctl rewrite-timestamp=true as before, and
// with the setting leaves out that alone: every other argument, the epoch
// among them, is the same.
func TestTheScriptLeavesOutOnlyTheRewrite(t *testing.T) {
	args := func(env ...string) string {
		t.Helper()
		file := filepath.Join(t.TempDir(), "args")
		// The stand-in buildctl drops its arguments before it runs its text,
		// so the text reads them from the shell that ran it.
		script := strings.Replace(OwnBuildScript, "build=(timeout ", `printf '%s\n' "${args[@]}" > "$ARGS"`+"\nbuild=(timeout ", 1)
		r := newOwnBuildRun(t, script, "echo built", append(env, "ARGS="+file)...)
		if err := r.cmd.Start(); err != nil {
			t.Fatal(err)
		}
		if code, log := r.end(t); code != 0 {
			t.Fatalf("exit %d:\n%s", code, log)
		}
		b, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		// The run's own directories differ.
		out := strings.ReplaceAll(string(b), strings.TrimSuffix(r.layout, ".qits-images/img-0123456789abcdef"), "ROOT/")
		out, _, ok := strings.Cut(out, "--metadata-file\n")
		if !ok {
			t.Fatalf("buildctl's arguments: %s", b)
		}
		return out
	}
	const want = "build\n--progress\nplain\n--frontend\ndockerfile.v0\n--local\ncontext=.\n--local\ndockerfile=docker\n--opt\nfilename=Dockerfile\n" +
		"--opt\nbuild-arg:SOURCE_DATE_EPOCH=0\n--output\ntype=oci,dest=ROOT/.qits-images/img-0123456789abcdef,tar=false"
	if got := args(); got != want+",rewrite-timestamp=true\n" {
		t.Errorf("without the setting buildctl gets\n%s", got)
	}
	if got := args(ownKeepTimes + "=1"); got != want+"\n" {
		t.Errorf("with the setting buildctl gets\n%s", got)
	}
}
