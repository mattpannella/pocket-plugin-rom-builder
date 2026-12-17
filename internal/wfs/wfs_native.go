//go:build !wasip1

package wfs

import (
	"os"
	"path/filepath"
	"sync"
	"syscall"
)

var (
	mu     sync.RWMutex
	mounts = map[string]string{}
)

// Mount maps a mount name ("pocket", "host") to a real directory. Native
// builds only, for tests and tools.
func Mount(name, dir string) {
	mu.Lock()
	defer mu.Unlock()
	mounts[name] = dir
}

// Unmount removes a mount.
func Unmount(name string) {
	mu.Lock()
	defer mu.Unlock()
	delete(mounts, name)
}

// Mounted reports whether the named mount exists.
func Mounted(name string) bool {
	mu.RLock()
	defer mu.RUnlock()
	_, ok := mounts[name]
	return ok
}

func resolve(op, path string) (string, error) {
	mount, rel := split(path)
	mu.RLock()
	dir, ok := mounts[mount]
	mu.RUnlock()
	if !ok {
		return "", pathErr(op, path, syscall.ENOENT)
	}
	return filepath.Join(dir, filepath.FromSlash(rel)), nil
}

// Open opens path for reading (files and directories).
func Open(path string) (*os.File, error) {
	p, err := resolve("open", path)
	if err != nil {
		return nil, err
	}
	return os.Open(p)
}

// Create creates or truncates path for writing.
func Create(path string) (*os.File, error) {
	p, err := resolve("open", path)
	if err != nil {
		return nil, err
	}
	return os.Create(p)
}

func mkdir(path string) error {
	p, err := resolve("mkdir", path)
	if err != nil {
		return err
	}
	return os.Mkdir(p, 0o755)
}

// Rename moves oldPath to newPath.
func Rename(oldPath, newPath string) error {
	o, err := resolve("rename", oldPath)
	if err != nil {
		return err
	}
	n, err := resolve("rename", newPath)
	if err != nil {
		return err
	}
	return os.Rename(o, n)
}

// Remove deletes a file.
func Remove(path string) error {
	p, err := resolve("remove", path)
	if err != nil {
		return err
	}
	return os.Remove(p)
}
