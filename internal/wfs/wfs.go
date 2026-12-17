// Package wfs is the plugin's file access; a path's first segment names the
// mount ("pocket/Assets/..."). It exists because Go's os package can't reach
// Extism's mounts on wasip1: Extism names them "pocket" and "host" with no
// leading slash, Go makes the first the working directory and joins relative
// paths with it twice ("pocket/pocket/x"), and nothing reaches the second. So
// every call resolves the mount and works from its directory descriptor.
package wfs

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"strings"
)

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

func ReadFile(path string) ([]byte, error) {
	f, err := Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(f)
}

// WriteFile syncs before closing, so a file renamed into place afterwards is
// complete even if the SD card is pulled or power is lost.
func WriteFile(path string, data []byte) error {
	f, err := Create(path)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func ReadDir(path string) ([]fs.DirEntry, error) {
	f, err := Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return f.ReadDir(-1)
}

func Stat(path string) (fs.FileInfo, error) {
	f, err := Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return f.Stat()
}

func Exists(path string) bool {
	_, err := Stat(path)
	return err == nil
}

func IsDir(path string) bool {
	st, err := Stat(path)
	return err == nil && st.IsDir()
}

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

// WriteFileAtomic skips the write when path already holds data, and reports
// whether it wrote.
func WriteFileAtomic(path string, data []byte) (bool, error) {
	if old, err := ReadFile(path); err == nil && bytes.Equal(old, data) {
		return false, nil
	}
	return true, ReplaceFile(path, data)
}

// ReplaceFile writes path+".part" and renames it into place, so an
// interrupted run never leaves a half-written file under the real name.
func ReplaceFile(path string, data []byte) error {
	if i := strings.LastIndex(path, "/"); i > 0 {
		if err := MkdirAll(path[:i]); err != nil {
			return err
		}
	}
	part := path + ".part"
	if err := WriteFile(part, data); err != nil {
		_ = Remove(part)
		return err
	}
	if err := Rename(part, path); err == nil {
		return nil
	}
	// some hosts (Windows) refuse to rename over an existing file
	_ = Remove(path)
	if err := Rename(part, path); err != nil {
		// the new data is still complete in the .part file; keep it
		return fmt.Errorf("%w (the new file was left as %s)", err, part)
	}
	return nil
}
