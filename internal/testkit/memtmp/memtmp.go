// Package memtmp puts the temporary files of a test package in memory.
package memtmp

import (
	"os"
	"path/filepath"
	"syscall"

	"qits.wohlben.eu/qits-release-service/internal/dsl"
)

// room is the free memory folder a package needs: the four that use it held
// 380 MB at once, and go builds there too (qits-5563).
const room = 1 << 30

// Use makes TMPDIR a directory in the memory folder of a release step, so that
// the tests' files are not written to disk: 1.4 GB per release (qits-5563). It
// changes nothing where there is no such folder, or too little room. The
// caller runs the returned function after the tests. What a killed run left
// goes with the step's own directory, which holds this one.
//
// Only a package whose files are small, or gone soon, uses it: they count as
// memory of the step.
func Use() (remove func()) { return use(room) }

func use(room uint64) (remove func()) {
	none := func() {}
	step := stepDir(os.Getenv)
	if step == "" || free(step) < room {
		return none
	}
	dir, err := os.MkdirTemp(step, "test-")
	if err != nil {
		return none
	}
	if err := os.Setenv("TMPDIR", dir); err != nil {
		_ = os.RemoveAll(dir)
		return none
	}
	return func() { _ = os.RemoveAll(dir) }
}

// stepDir is the step's own directory in the memory folder: the one of the
// settings file the step gave the go command. Empty for none.
func stepDir(getenv func(string) string) string {
	root, env := getenv(dsl.GoTmpEnv), getenv("GOENV")
	if root == "" || !filepath.IsAbs(env) || filepath.Dir(filepath.Dir(env)) != filepath.Clean(root) {
		return ""
	}
	return filepath.Dir(env)
}

func free(dir string) uint64 {
	var fs syscall.Statfs_t
	if err := syscall.Statfs(dir, &fs); err != nil {
		return 0
	}
	return fs.Bavail * uint64(fs.Bsize)
}
