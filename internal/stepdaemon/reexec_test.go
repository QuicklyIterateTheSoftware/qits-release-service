package stepdaemon

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"testing"

	dp "qits.wohlben.eu/qits-release-service/internal/daemonproto"
)

// reexecChild makes the test binary the daemon's re-execution: it reads its
// credentials as Main does and says what its environment holds.
const reexecChild = "STEPDAEMON_TEST_REEXEC"

func TestReexecHidesTheToken(t *testing.T) {
	if os.Getenv(reexecChild) != "" {
		reexecHelper()
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestReexecHidesTheToken$", "-test.count=1")
	cmd.Env = append(os.Environ(), reexecChild+"=1", dp.EnvToken+"="+testToken, dp.EnvURL+"=ws://door"+dp.Path, dp.EnvState+"=/state/kept", dp.EnvPreparerSpec+"=mark-1")
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		t.Fatalf("the child: %v\n%s\n%s", err, out.String(), errb.String())
	}
	var got map[string]any
	line := out.String()
	if i := strings.Index(line, "{"); i >= 0 {
		line = line[i : strings.Index(line, "}")+1]
	}
	if err := json.Unmarshal([]byte(line), &got); err != nil {
		t.Fatalf("the child said %q: %v", out.String(), err)
	}
	if got["token"] != true || got["url"] != "ws://door"+dp.Path || got["environHasToken"] != false ||
		got["environHasURL"] != false || got["environHasFD"] != false || got["reexecuted"] != true || got["state"] != "/state/kept" || got["spec"] != "mark-1" {
		t.Fatalf("the child = %v", got)
	}
}

func reexecHelper() {
	reexecuted := os.Getenv(EnvTokenFD) != ""
	url, token, err := credentials(os.Getenv, slog.New(slog.NewTextHandler(io.Discard, nil)))
	environ, _ := os.ReadFile("/proc/self/environ")
	res := map[string]any{
		"reexecuted":      reexecuted,
		"token":           err == nil && token == testToken,
		"url":             url,
		"environHasToken": bytes.Contains(environ, []byte(testToken)),
		"environHasURL":   bytes.Contains(environ, []byte(dp.EnvURL)),
		"environHasFD":    os.Getenv(EnvTokenFD) != "",
		"state":           os.Getenv(dp.EnvState),
		"spec":            os.Getenv(dp.EnvPreparerSpec),
	}
	b, _ := json.Marshal(res)
	fmt.Println(string(b))
	os.Exit(0)
}
