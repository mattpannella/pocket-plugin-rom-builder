// Package wfs is the plugin's file access. Paths are guest paths whose first
// segment names a mount: "pocket/Assets/..." (the SD card) or "host/..." (the
// plugin's private folder on the computer).
//
// It exists because Go's os package can't reach Extism's mounts on wasip1:
// Extism names its preopened directories "pocket" and "host" (no leading
// slash), Go makes the first one the working directory, and os.Open then joins
// relative paths with it twice ("pocket/pocket/x"), while nothing reaches the
// second mount at all. So on wasip1 every call resolves the mount itself and
// works relative to that directory's descriptor (wfs_wasip1.go). Natively, for
// tests, mounts map to real directories (wfs_native.go).
package wfs

import (
	"errors"
	"io"
	"io/fs"
	"strings"
)

// split returns the mount name and the path inside it ("." for the mount itself).
func split(path string) (mount, rel string) {
	path = strings.TrimPrefix(strings.ReplaceAll(path, "\\", "/"), "/")
	mount, rel, _ = strings.Cut(path, "/")
	rel = strings.Trim(rel, "/")
	if rel == "" {
		rel = "."
	}
	return mount, rel
}

func pathErr(op, path string, err error) error {
	return &fs.PathError{Op: op, Path: path, Err: err}
}

// ReadFile reads a whole file.
func ReadFile(path string) ([]byte, error) {
	f, err := Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(f)
}

// WriteFile creates or truncates path and writes data.
func WriteFile(path string, data []byte) error {
	f, err := Create(path)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// ReadDir lists a directory.
func ReadDir(path string) ([]fs.DirEntry, error) {
	f, err := Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return f.ReadDir(-1)
}

// Stat describes path.
func Stat(path string) (fs.FileInfo, error) {
	f, err := Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return f.Stat()
}

// Exists reports whether path exists.
func Exists(path string) bool {
	_, err := Stat(path)
	return err == nil
}

// IsDir reports whether path is a directory.
func IsDir(path string) bool {
	st, err := Stat(path)
	return err == nil && st.IsDir()
}

// MkdirAll creates path and any missing parents inside its mount.
func MkdirAll(path string) error {
	mount, rel := split(path)
	if rel == "." {
		return nil
	}
	cur := mount
	for _, seg := range strings.Split(rel, "/") {
		cur += "/" + seg
		if err := mkdir(cur); err != nil && !errors.Is(err, fs.ErrExist) {
			if IsDir(cur) {
				continue
			}
			return err
		}
	}
	return nil
}

// WriteFileAtomic writes data next to path as path+".part" and renames it into
// place, so an interrupted run never leaves a half-written file under the real
// name. It returns false without writing if path already holds exactly data.
func WriteFileAtomic(path string, data []byte) (bool, error) {
	if old, err := ReadFile(path); err == nil && string(old) == string(data) {
		return false, nil
	}
	if i := strings.LastIndex(path, "/"); i > 0 {
		if err := MkdirAll(path[:i]); err != nil {
			return false, err
		}
	}
	part := path + ".part"
	if err := WriteFile(part, data); err != nil {
		_ = Remove(part)
		return false, err
	}
	if err := Rename(part, path); err != nil {
		// Some hosts (Windows) refuse to rename over an existing file.
		_ = Remove(path)
		if err := Rename(part, path); err != nil {
			_ = Remove(part)
			return false, err
		}
	}
	return true, nil
}
