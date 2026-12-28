package dsl

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeMvnw is the Maven wrapper as its script 3.3.4 behaves: any folder at
// the distribution's path is an installed Maven, and a new one is copied
// there file by file, bin/mvn last. The copy takes $COPY_SECONDS, which
// holds the window of qits-4767 open. It notes each installation.
const fakeMvnw = `#!/bin/sh
set -eu
home=$MAVEN_USER_HOME/wrapper/dists/apache-maven-3.9.12/6068d197
if [ ! -d "$home" ]; then
  echo installed >> "$NOTES"
  mkdir -p "$home/lib" "$home/bin"
  echo jar > "$home/lib/maven-core.jar"
  : > "$NOTES.copying"
  sleep "$COPY_SECONDS"
  printf '#!/bin/sh\necho "maven ran: $*"\n' > "$home/bin/mvn"
  chmod 755 "$home/bin/mvn"
fi
exec "$home/bin/mvn" "$@"
`

const mavenHome = "/cache/m2/wrapper/dists/apache-maven-3.9.12/6068d197"

// mavenVolume is a volume with two worktrees of one Maven repository.
func mavenVolume(t *testing.T) (root, notes string) {
	t.Helper()
	root = physicalTemp(t)
	for _, wt := range []string{"/fold", "/auto/openapi-1"} {
		write(t, root+wt+"/mvnw", fakeMvnw, 0o755)
		write(t, root+wt+"/.mvn/wrapper/maven-wrapper.properties", "distributionUrl=https://example.org/apache-maven-3.9.12-bin.zip\n", 0o644)
	}
	return root, physicalTemp(t) + "/notes"
}

func mavenStep() PlanStep {
	return PlanStep{Phase: Dependencies, Name: "maven dependencies", Owner: OwnerArchetype, Script: "./mvnw go-offline\n"}
}

type ranStep struct {
	out  string
	code int
}

func runMaven(t *testing.T, shell, root, worktree, notes, copySeconds string, env ...string) ranStep {
	t.Helper()
	text := strings.ReplaceAll(Render(mavenStep()), "/tmp/", physicalTemp(t)+"/")
	out, code := inShell(t, shell, text, append([]string{"QITS_DOMAIN=example.org", RootEnv + "=" + root,
		"QITS_WORKTREE=" + root + "/" + worktree, "NOTES=" + notes, "COPY_SECONDS=" + copySeconds}, env...)...)
	return ranStep{out, code}
}

func (r ranStep) wantMaven(t *testing.T, step string) {
	t.Helper()
	if r.code != 0 || !strings.Contains(r.out, "maven ran: go-offline") {
		t.Errorf("%s (%d):\n%s", step, r.code, r.out)
	}
}

func installations(t *testing.T, notes string) int {
	t.Helper()
	b, err := os.ReadFile(notes)
	mustDo(t, err)
	return strings.Count(string(b), "installed\n")
}

func awaitFile(t *testing.T, path string) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(path); err == nil {
			return
		}
	}
	t.Fatalf("%s never came", path)
}

// qits-4767: qmird-rr-30's fold and an automation started "maven
// dependencies" in one empty cache; the second found the folder without
// bin/mvn and ended with 127. Both pass, and Maven is installed once.
func TestTwoMavenStepsInAnEmptyCacheBothPass(t *testing.T) {
	t.Parallel()
	for _, shell := range shells {
		t.Run(shell, func(t *testing.T) {
			root, notes := mavenVolume(t)
			first := make(chan ranStep, 1)
			go func() { first <- runMaven(t, shell, root, "fold", notes, "2") }()
			awaitFile(t, notes+".copying")
			second := runMaven(t, shell, root, "auto/openapi-1", notes, "2")
			(<-first).wantMaven(t, "the fold's step")
			second.wantMaven(t, "the automation's step")
			if n := installations(t, notes); n != 1 {
				t.Errorf("Maven was installed %d times", n)
			}
			if !strings.Contains(second.out, "waiting for another step of this request, which installs the Maven wrapper's distribution") {
				t.Errorf("the second step does not say what it waits for:\n%s", second.out)
			}
		})
	}
}

// A folder whose copy was cut off, with or without bin/mvn, and the stage
// of a step that was killed break no later step; a complete folder that an
// unguarded mvnw left stays, as a running Maven may use it.
func TestAnIncompleteMavenIsReplaced(t *testing.T) {
	t.Parallel()
	for _, shell := range shells {
		for name, c := range map[string]struct {
			lib, bin string
			replaced bool
		}{
			"empty":       {replaced: true},
			"no launcher": {lib: "jar\n", replaced: true},
			"no library":  {bin: "#!/bin/sh\necho \"maven ran: $*\"\n", replaced: true},
			"complete":    {lib: "jar\n", bin: "#!/bin/sh\necho \"maven ran: $*\"\n"},
		} {
			t.Run(shell+"/"+name, func(t *testing.T) {
				root, notes := mavenVolume(t)
				home := root + mavenHome
				write(t, home+"/apache-maven-3.9.12/nested", "a second mvnw's folder\n", 0o644)
				if c.lib != "" {
					write(t, home+"/lib/maven-core.jar", c.lib, 0o644)
				}
				if c.bin != "" {
					write(t, home+"/bin/mvn", c.bin, 0o755)
				}
				stale := root + "/cache/m2/wrapper/qits/stage.killed"
				write(t, stale+"/wrapper/x", "", 0o644)
				runMaven(t, shell, root, "fold", notes, "0").wantMaven(t, "the step")
				if _, err := os.Stat(home + "/apache-maven-3.9.12/nested"); (err != nil) != c.replaced {
					t.Errorf("the folder was replaced: %v, want %v", err != nil, c.replaced)
				}
				if _, err := os.Stat(home + "/lib/maven-core.jar"); err != nil {
					t.Error("the distribution is incomplete: ", err)
				}
				if left, _ := filepath.Glob(root + "/cache/m2/wrapper/qits/stage.*"); len(left) != 0 {
					t.Errorf("left behind: %v", left)
				}
				runMaven(t, shell, root, "auto/openapi-1", notes, "0").wantMaven(t, "a later step")
				if n := installations(t, notes); n != 1 {
					t.Errorf("Maven was installed %d times", n)
				}
			})
		}
	}
}

// The wait for the lock is bounded and names the lock.
func TestTheWaitForTheMavenWrapperEnds(t *testing.T) {
	t.Parallel()
	root, notes := mavenVolume(t)
	first := make(chan ranStep, 1)
	go func() { first <- runMaven(t, "bash", root, "fold", notes, "5") }()
	awaitFile(t, notes+".copying")
	second := runMaven(t, "bash", root, "auto/openapi-1", notes, "0", "QITS_MAVEN_WRAPPER_WAIT_SECONDS=1")
	if second.code == 0 || !strings.Contains(second.out, "it holds the lock on "+root+"/cache/m2/wrapper/qits); this step gives up") {
		t.Errorf("(%d):\n%s", second.code, second.out)
	}
	(<-first).wantMaven(t, "the fold's step")
}

// Only a step that runs ./mvnw anyway installs it, and no checkout step,
// which holds a token.
func TestOnlyMavenStepsRunTheWrapper(t *testing.T) {
	t.Parallel()
	s := mavenStep()
	if !strings.Contains(Render(s), "qits_maven_wrapper || exit\n") {
		t.Error("a Maven step does not install the wrapper's distribution")
	}
	s.Phase = Checkout
	if strings.Contains(Render(s), "qits_maven_wrapper") {
		t.Error("a checkout step runs mvnw")
	}
	s = mavenStep()
	s.Script = "npm ci\n"
	if strings.Contains(Render(s), "qits_maven_wrapper") {
		t.Error("a step without mvnw runs it")
	}
}
