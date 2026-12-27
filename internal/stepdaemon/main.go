package stepdaemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"

	"qits.wohlben.eu/qits-release-service/internal/buildinfo"
	"qits.wohlben.eu/qits-release-service/internal/daemonproto"
)

// EnvTokenFD names the pipe the daemon hands its door and token to itself
// through when it re-executes without them in its environment. It is the
// daemon's own, and reaches no step.
const EnvTokenFD = "QITS_RELEASE_DAEMON_TOKEN_FD"

// own is the environment of the daemon itself, none of which a step gets.
var own = []string{daemonproto.EnvURL, daemonproto.EnvToken, daemonproto.EnvState, daemonproto.EnvPreparerSpec, EnvTokenFD}

// prSetDumpable is prctl's PR_SET_DUMPABLE.
const prSetDumpable = 4

// maxCredentials bounds what is read from the pipe (and written to it: a
// pipe holds 64 KiB before a write blocks).
const maxCredentials = 32 << 10

// Main runs the step daemon until ctx ends: 0 then, 2 when its environment
// names no door or no token.
func Main(ctx context.Context, getenv func(string) string) int {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	url, token, err := credentials(getenv, log)
	if err != nil {
		fmt.Fprintln(os.Stderr, "qits-release step-daemon: "+err.Error())
		return 2
	}
	// Same-uid processes (every step) cannot read this one's memory or its
	// /proc files from here on.
	if _, _, errno := syscall.RawSyscall(syscall.SYS_PRCTL, prSetDumpable, 0, 0); errno != 0 {
		log.Warn("step daemon: prctl(PR_SET_DUMPABLE, 0) failed", "error", errno.Error())
	}
	d := New(url, token)
	d.Log = log
	d.LeaseID, d.TargetID = getenv(daemonproto.EnvLeaseID), getenv(daemonproto.EnvTargetID)
	d.Version, d.Spec = version(), getenv(daemonproto.EnvPreparerSpec)
	if st := getenv(daemonproto.EnvState); st != "" {
		d.State = st
	}
	d.Environ = Scrub(os.Environ())
	log.Info("step daemon: starting", "lease", d.LeaseID, "target", d.TargetID, "state", d.State, "version", d.Version)
	if err := d.Serve(ctx); err != nil {
		log.Error("step daemon: stopped", "error", err)
		return 1
	}
	return 0
}

// credentials are the door and the token: from the pipe of a re-executed
// daemon, else from the environment. A daemon whose process environment
// still holds the token re-executes itself without it (Reexec), so no
// /proc/<pid>/environ holds it; when that fails it runs on, with a warning.
func credentials(getenv func(string) string, log *slog.Logger) (url, token string, err error) {
	if fd := getenv(EnvTokenFD); fd != "" {
		os.Unsetenv(EnvTokenFD)
		url, token, err = readCredentials(fd)
		if err != nil {
			return "", "", err
		}
	} else {
		url, token = getenv(daemonproto.EnvURL), getenv(daemonproto.EnvToken)
		if url != "" && token != "" && os.Getenv(daemonproto.EnvToken) != "" {
			err := Reexec(url, token)
			log.Warn("step daemon: could not re-execute without its token in the environment", "error", err)
		}
	}
	switch {
	case url == "":
		return "", "", errors.New(daemonproto.EnvURL + " is not set")
	case token == "":
		return "", "", errors.New(daemonproto.EnvToken + " is not set")
	}
	return url, token, nil
}

// Reexec executes /proc/self/exe again with the same arguments and the
// environment without the door and the token; the door and the token go
// through an inherited pipe EnvTokenFD names; the others stay, as no secrets.
// It returns only on failure.
func Reexec(url, token string) error {
	payload := Encode(url, token)
	if len(payload) > maxCredentials {
		return errors.New("the door and token are too long for the pipe")
	}
	var p [2]int
	// syscall.Pipe is pipe2(p, 0): no close-on-exec, so the read end is
	// inherited.
	if err := syscall.Pipe(p[:]); err != nil {
		return err
	}
	if _, err := syscall.Write(p[1], payload); err != nil {
		syscall.Close(p[0])
		syscall.Close(p[1])
		return err
	}
	syscall.Close(p[1])
	env := append(dropEnv(os.Environ(), []string{daemonproto.EnvToken, daemonproto.EnvURL, EnvTokenFD}),
		EnvTokenFD+"="+strconv.Itoa(p[0]))
	err := syscall.Exec("/proc/self/exe", os.Args, env)
	syscall.Close(p[0])
	return err
}

// Encode is the pipe's payload: the door, a newline, the token.
func Encode(url, token string) []byte { return []byte(url + "\n" + token) }

// Decode reads the pipe's payload back.
func Decode(b []byte) (url, token string, err error) {
	url, token, ok := strings.Cut(string(b), "\n")
	if !ok || url == "" || token == "" {
		return "", "", errors.New("the credentials pipe holds no door and token")
	}
	return url, token, nil
}

func readCredentials(fd string) (string, string, error) {
	n, err := strconv.Atoi(fd)
	if err != nil || n < 3 {
		return "", "", fmt.Errorf("%s=%q is not a file descriptor", EnvTokenFD, fd)
	}
	f := os.NewFile(uintptr(n), "credentials")
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxCredentials+1))
	if err != nil {
		return "", "", fmt.Errorf("the credentials pipe: %w", err)
	}
	return Decode(b)
}

// Scrub is env without the daemon's own variables.
func Scrub(env []string) []string { return dropEnv(env, own) }

// version is the version stamped in at link time (buildinfo.Version), else the
// binary's module version, else its revision, "" without any.
func version() string {
	if buildinfo.Version != "" {
		return buildinfo.Version
	}
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return ""
	}
	if v := bi.Main.Version; v != "" && v != "(devel)" {
		return v
	}
	for _, s := range bi.Settings {
		if s.Key == "vcs.revision" {
			return s.Value
		}
	}
	return ""
}
