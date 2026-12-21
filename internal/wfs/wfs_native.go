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

// Mount maps a mount name to a real directory, for tests. restore undoes it.
func Mount(name, dir string) (restore func()) {
	mu.Lock()
	defer mu.Unlock()
	old, had := mounts[name]
	mounts[name] = dir
	return func() {
		mu.Lock()
		defer mu.Unlock()
		if had {
			mounts[name] = old
		} else {
			delete(mounts, name)
		}
	}
}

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

func Open(path string) (*os.File, error) {
	p, err := resolve("open", path)
	if err != nil {
		return nil, err
	}
	return os.Open(p)
}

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

func Remove(path string) error {
	p, err := resolve("remove", path)
	if err != nil {
		return err
	}
	return os.Remove(p)
}
