package tool

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"syscall"
)

// NoBlock is what a tool opens a file of the volume with beside O_RDONLY:
// opening a named pipe nobody writes, which the repository's code may have
// put in a file's place, then answers at once instead of holding the step,
// and its place in the target's preparer, until its time limit (qits-4252).
// What was opened is looked at after: only a regular file is read.
const NoBlock = syscall.O_NONBLOCK

// Open opens the regular file name of root for reading. A link that stays
// in root is followed; a named pipe, a device, a socket or a directory is
// an error, and none of them blocks.
func Open(root *os.Root, name string) (*os.File, error) {
	return open(root, name, false)
}

// OpenDir opens the directory name of root, as Open does a file.
func OpenDir(root *os.Root, name string) (*os.File, error) {
	return root.OpenFile(name, os.O_RDONLY|NoBlock|syscall.O_DIRECTORY, 0)
}

// ReadDirNames lists the names in the directory name of root, sorted, as
// OpenDir opens it. A directory that is not there is no names and no error;
// a link out of root, or what is no directory, is an error.
func ReadDirNames(root *os.Root, name string) ([]string, error) {
	d, err := OpenDir(root, name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer d.Close()
	names, err := d.Readdirnames(-1)
	if err != nil {
		return nil, err
	}
	slices.Sort(names)
	return names, nil
}

func open(root *os.Root, name string, dirs bool) (*os.File, error) {
	f, err := root.OpenFile(name, os.O_RDONLY|NoBlock, 0)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err == nil && !info.Mode().IsRegular() && !(dirs && info.IsDir()) {
		err = fmt.Errorf("%s is not a file", name)
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

// FS is root as a file system that opens its files as Open does. Like
// root's own it follows no link out of root.
func FS(root *os.Root) fs.FS { return rootFS{root: root, fsys: root.FS()} }

type rootFS struct {
	root *os.Root
	fsys fs.FS
}

func (r rootFS) Open(name string) (fs.File, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrInvalid}
	}
	f, err := open(r.root, name, true)
	if err != nil {
		return nil, err // never a nil *os.File as an fs.File
	}
	return f, nil
}

func (r rootFS) Stat(name string) (fs.FileInfo, error)      { return fs.Stat(r.fsys, name) }
func (r rootFS) Lstat(name string) (fs.FileInfo, error)     { return fs.Lstat(r.fsys, name) }
func (r rootFS) ReadLink(name string) (string, error)       { return fs.ReadLink(r.fsys, name) }
func (r rootFS) ReadDir(name string) ([]fs.DirEntry, error) { return fs.ReadDir(r.fsys, name) }
