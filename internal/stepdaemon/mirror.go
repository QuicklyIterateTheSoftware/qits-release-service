package stepdaemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/daemonproto"
)

// What the node's runner says of the node mirror (qits-5518), in files under
// Daemon.MirrorDir. The runner waits for the steps that run before it replaces
// the mirror, so none may start meanwhile, and one it was stopped under did
// not fail by itself. Runner and container share the node's clock. Without the
// directory (an older runner), or with a file that cannot be read, steps run
// as if the mirror stayed.

// MirrorReplaced is the detail of a step that failed after the node mirror was
// stopped under it: LOST, so that qits-release runs it again.
const MirrorReplaced = "the node mirror was replaced while it ran"

// maxMirrorFile bounds what is read of one of the files.
const maxMirrorFile = 4 << 10

// mirrorWaitsLocked is why no step may start now, "" when one may.
func (d *Daemon) mirrorWaitsLocked() string {
	b := d.mirrorFileLocked(daemonproto.FileReleaseWaits)
	if b == "" {
		return ""
	}
	var w daemonproto.ReleaseWaits
	err := json.Unmarshal([]byte(b), &w)
	if err == nil && w.Reason != "" && w.Until.IsZero() {
		err = errors.New("it names no until")
	}
	d.mirrorSaidLocked(daemonproto.FileReleaseWaits, err)
	if err != nil || strings.TrimSpace(w.Reason) == "" || !w.Until.After(time.Now()) {
		return ""
	}
	return daemonproto.MirrorWaits(w.Reason)
}

// mirrorStoppedLocked says whether the mirror was last stopped in [from, to].
func (d *Daemon) mirrorStoppedLocked(from, to time.Time) bool {
	b := d.mirrorFileLocked(daemonproto.FileMirrorStopped)
	if b == "" {
		return false
	}
	at, err := time.Parse(time.RFC3339Nano, b)
	d.mirrorSaidLocked(daemonproto.FileMirrorStopped, err)
	return err == nil && !at.Before(from) && !at.After(to)
}

// mirrorFileLocked is a file's trimmed content, "" when there is none.
func (d *Daemon) mirrorFileLocked(name string) string {
	b, err := readBounded(filepath.Join(d.MirrorDir, name))
	if errors.Is(err, fs.ErrNotExist) {
		if _, derr := os.Stat(d.MirrorDir); errors.Is(derr, fs.ErrNotExist) && !d.mirrorless {
			d.mirrorless = true
			d.Log.Info("step daemon: the node's runner does not say here when it replaces the node mirror", "dir", d.MirrorDir)
		}
		err = nil
	}
	d.mirrorSaidLocked(name, err)
	return strings.TrimSpace(string(b))
}

func readBounded(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxMirrorFile+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxMirrorFile {
		return nil, fmt.Errorf("it is longer than %d bytes", maxMirrorFile)
	}
	return b, nil
}

// mirrorSaidLocked logs why a file could not be used, once per file and cause.
func (d *Daemon) mirrorSaidLocked(name string, err error) {
	if err == nil {
		return
	}
	cause := name + ": " + err.Error()
	if d.mirrorSaid[cause] {
		return
	}
	if d.mirrorSaid == nil {
		d.mirrorSaid = map[string]bool{}
	}
	d.mirrorSaid[cause] = true
	d.Log.Warn("step daemon: cannot tell what the node mirror does; steps run as if it stayed", "file", name, "error", err)
}
