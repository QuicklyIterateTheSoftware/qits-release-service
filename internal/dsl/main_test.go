package dsl_test

import (
	"flag"
	"os"
	"runtime"
	"strconv"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/testkit/memtmp"
)

// testsAtOnce bounds the tests that run at once: each starts many programs, and
// the packages beside this one need the node too.
const testsAtOnce = 4

func TestMain(m *testing.M) {
	flag.Parse()
	given := false
	flag.Visit(func(f *flag.Flag) { given = given || f.Name == "test.parallel" })
	if !given {
		_ = flag.Set("test.parallel", strconv.Itoa(min(testsAtOnce, runtime.GOMAXPROCS(0))))
	}
	remove := memtmp.Use()
	code := m.Run()
	remove()
	os.Exit(code)
}
