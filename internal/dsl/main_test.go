package dsl_test

import (
	"os"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/testkit/memtmp"
)

func TestMain(m *testing.M) {
	remove := memtmp.Use()
	code := m.Run()
	remove()
	os.Exit(code)
}
