package targettest

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"time"
)

// Every command runs in a session of its own, whose id is its process's. What it starts stays in it,
// also in another process group, as `timeout` puts what it runs. A kill of the command's group alone
// leaves that behind, writing into the directories of a test that is over (qits-5528).

// kill is syscall.Kill, and killLimit how long killSessions waits for the end of what it killed.
var (
	kill      = syscall.Kill
	killLimit = 10 * time.Second
)

// member is a process of a session.
type member struct {
	pid         int
	name, state string
}

// members are the processes of the sessions sids that have not ended.
func members(sids map[int]bool) []member {
	stats, _ := filepath.Glob("/proc/[0-9]*/stat")
	var out []member
	for _, path := range stats {
		b, err := os.ReadFile(path)
		if err != nil {
			continue // it ended meanwhile
		}
		// pid (name) state ppid pgrp session …; the name can hold anything.
		open, end := bytes.IndexByte(b, '('), bytes.LastIndexByte(b, ')')
		if open < 0 || end < open {
			continue
		}
		fields := bytes.Fields(b[end+1:])
		if len(fields) < 4 || string(fields[0]) == "Z" || string(fields[0]) == "X" {
			continue
		}
		if sid, err := strconv.Atoi(string(fields[3])); err == nil && sids[sid] {
			if pid, err := strconv.Atoi(filepath.Base(filepath.Dir(path))); err == nil {
				out = append(out, member{pid, string(b[open+1 : end]), string(fields[0])})
			}
		}
	}
	return out
}

// killSessions kills the processes of the sessions sids, and returns once they have ended. It panics
// when one does not end: a fake has no test to fail, and nobody reads what a passing test prints.
func killSessions(sids map[int]bool) {
	if len(sids) == 0 {
		return
	}
	for deadline := time.Now().Add(killLimit); ; time.Sleep(2 * time.Millisecond) {
		left := members(sids)
		if len(left) == 0 {
			return
		}
		if time.Now().After(deadline) {
			panic(fmt.Sprintf("targettest: processes do not end %s after KILL (pid, name, state): %v", killLimit, left))
		}
		for _, m := range left {
			_ = kill(m.pid, syscall.SIGKILL)
		}
	}
}
