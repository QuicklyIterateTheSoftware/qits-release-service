package publish

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
)

// The bounds of an archive this service reads: a package bigger than this
// is refused, not read in part.
const (
	maxEntries      = 100000
	maxUnpackedSize = 1 << 30
)

// readZip reads every entry of a zip (a jar or a Go module zip), in
// archive order. Each name must be a clean relative path: no absolute
// path, no "..", no backslash, no entry twice.
func readZip(data []byte) ([]entry, error) {
	r, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, fmt.Errorf("it is not a readable zip: %v", err)
	}
	if len(r.File) > maxEntries {
		return nil, fmt.Errorf("it holds more than %d entries", maxEntries)
	}
	var out []entry
	var total int64
	seen := map[string]bool{}
	for _, f := range r.File {
		dir := strings.HasSuffix(f.Name, "/")
		if err := safeName(strings.TrimSuffix(f.Name, "/")); err != nil {
			return nil, fmt.Errorf("the entry %q %v", f.Name, err)
		}
		if seen[f.Name] {
			return nil, fmt.Errorf("the entry %q is there twice", f.Name)
		}
		seen[f.Name] = true
		mode := f.Mode()
		if !dir && !mode.IsRegular() || dir && !mode.IsDir() {
			return nil, fmt.Errorf("the entry %q is no file and no directory", f.Name)
		}
		e := entry{name: f.Name, dir: dir}
		if !dir {
			rc, err := f.Open()
			if err != nil {
				return nil, fmt.Errorf("the entry %q cannot be read: %v", f.Name, err)
			}
			e.data, err = io.ReadAll(io.LimitReader(rc, maxUnpackedSize-total+1))
			_ = rc.Close()
			if err != nil {
				return nil, fmt.Errorf("the entry %q cannot be read: %v", f.Name, err)
			}
			total += int64(len(e.data))
			if total > maxUnpackedSize {
				return nil, errors.New("it unpacks to more than 1 GiB")
			}
		}
		out = append(out, e)
	}
	return out, nil
}

// readTarGz reads every entry of a gzipped tar: regular files and
// directories only, each name a clean relative path.
func readTarGz(data []byte) ([]entry, error) {
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("it is not gzip: %v", err)
	}
	t := tar.NewReader(gz)
	var out []entry
	var total int64
	seen := map[string]bool{}
	for {
		h, err := t.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("it is not a readable tarball: %v", err)
		}
		if len(out) == maxEntries {
			return nil, fmt.Errorf("it holds more than %d entries", maxEntries)
		}
		name := strings.TrimSuffix(h.Name, "/")
		if err := safeName(name); err != nil {
			return nil, fmt.Errorf("the entry %q %v", h.Name, err)
		}
		if seen[name] {
			return nil, fmt.Errorf("the entry %q is there twice", h.Name)
		}
		seen[name] = true
		switch h.Typeflag {
		case tar.TypeDir:
			out = append(out, entry{name: name, dir: true})
		case tar.TypeReg:
			b, err := io.ReadAll(io.LimitReader(t, maxUnpackedSize-total+1))
			if err != nil {
				return nil, fmt.Errorf("the entry %q cannot be read: %v", h.Name, err)
			}
			total += int64(len(b))
			if total > maxUnpackedSize {
				return nil, errors.New("it unpacks to more than 1 GiB")
			}
			out = append(out, entry{name: name, data: b})
		default:
			return nil, fmt.Errorf("the entry %q is no file and no directory (a link or a device)", h.Name)
		}
	}
	return out, nil
}

// safeName refuses a name that leaves the archive's root.
func safeName(name string) error {
	switch {
	case name == "" || strings.HasPrefix(name, "/") || strings.Contains(name, "\\") || strings.ContainsRune(name, 0):
		return errors.New("is no relative path")
	case path.Clean(name) != name || name == ".." || strings.HasPrefix(name, "../") || strings.Contains(name, "/../"):
		return errors.New("leaves the archive's root or is not clean")
	}
	return nil
}
