package dsl

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/testkit/gitserver"
)

// The fetch of baselines sends the step's bearer to the registry from a
// header file: never on curl's command line, and, from a runner that hands
// secrets as files (qits-3510), in no process's environment either. The
// token is dropped before the blobs are written into the worktree.
func TestBaselinesAreFetchedWithTheTokenFromAFile(t *testing.T) {
	for name, files := range map[string]bool{"from the variable": false, "from a file": true} {
		t.Run(name, func(t *testing.T) {
			v := newVolume(t, gitserver.New(t))
			v.secretFiles = files
			bin, seen := t.TempDir(), t.TempDir()
			blob := "a baseline\n"
			sum := sha256.Sum256([]byte(blob))
			digest := hex.EncodeToString(sum[:])
			write(t, v.root+"/rel/1.0/.baselines/routes/app/shot.png.ref", "sha256:"+digest+"\n", 0o644)
			write(t, bin+"/curl", `#!/bin/bash
case "$*" in *`+gitserver.Token+`*) echo argv >> `+seen+`/leaks ;; esac
[ -z "${QITS_TOKEN:-}" ] || echo env >> `+seen+`/leaks
bearer=none
while [ $# -gt 0 ]; do
  case "$1" in
    -H) shift; h=$1
      case "$h" in @*) h=$(cat -- "${h#@}") ;; esac
      [ "$h" = "Authorization: Bearer `+gitserver.Token+`" ] && bearer=the-steps ;;
    -o) shift; printf '`+strings.TrimSuffix(blob, "\n")+`\n' > "$1" ;;
  esac
  shift
done
echo "$bearer" >> `+seen+`/bearer
`, 0o755)
			s := platformFileStep(Publish, FetchBaselinesStep, "baselines.sh", checkTimeout)
			s.Script = "export QITS_BASELINES_PREFIX=routes\n" + s.Script
			out, code := v.run(s, map[string]string{"PATH": bin + ":/usr/local/bin:/usr/bin:/bin", "QITS_WORKTREE": "/workspace/rel/1.0"})
			if code != 0 || !strings.Contains(out, "pulled 1 baseline file(s) under routes") {
				t.Fatalf("(%d):\n%s", code, out)
			}
			got, err := os.ReadFile(v.root + "/rel/1.0/routes/app/shot.png")
			if err != nil || string(got) != blob {
				t.Fatalf("%q %v", got, err)
			}
			bearer, _ := os.ReadFile(seen + "/bearer")
			leaks, _ := os.ReadFile(seen + "/leaks")
			if strings.TrimSpace(string(bearer)) != "the-steps" || strings.Contains(string(leaks), "argv") ||
				files && len(leaks) != 0 {
				t.Fatalf("bearer %q, leaks %q", bearer, leaks)
			}
			v.noToken()
		})
	}
}
