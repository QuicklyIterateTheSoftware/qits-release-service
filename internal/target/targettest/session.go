package targettest

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"time"
)

// Every command runs in a session of its own, whose id is its process's. What it starts stays in it,
// also in another process group, as `timeout` puts what it runs. A kill of the command's group alone
// leaves that behind, writing into the directories of a test that is over (qits-5528).

// members are the processes of the sessions sids that have not ended.
func members(sids map[int]bool) []int {
	stats, _ := filepath.Glob("/proc/[0-9]*/stat")
	var out []int
	for _, path := range stats {
		b, err := os.ReadFile(path)
		if err != nil {
			continue // it ended meanwhile
		}
		// pid (name) state ppid pgrp session …; the name can hold anything.
		fields := bytes.Fields(b[bytes.LastIndexByte(b, ')')+1:])
		if len(fields) < 4 || string(fields[0]) == "Z" || string(fields[0]) == "X" {
			continue
		}
		if sid, err := strconv.Atoi(string(fields[3])); err == nil && sids[sid] {
			if pid, err := strconv.Atoi(filepath.Base(filepath.Dir(path))); err == nil {
				out = append(out, pid)
			}
		}
	}
	return out
}

// killSessions kills the processes of the sessions sids, and returns once they have ended.
func killSessions(sids map[int]bool) {
	if len(sids) == 0 {
		return
	}
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(2 * time.Millisecond) {
		left := members(sids)
		if len(left) == 0 {
			return
		}
		for _, pid := range left {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}
}
