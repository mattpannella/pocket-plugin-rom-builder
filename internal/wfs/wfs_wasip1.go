//go:build wasip1

package wfs

import (
	"os"
	"structs"
	"sync"
	"syscall"
	"unsafe"
)

type prestat struct {
	_       structs.HostLayout
	typ     uint8
	nameLen uint32
}

//go:wasmimport wasi_snapshot_preview1 fd_prestat_get
//go:noescape
func fdPrestatGet(fd int32, p *prestat) syscall.Errno

//go:wasmimport wasi_snapshot_preview1 fd_prestat_dir_name
//go:noescape
func fdPrestatDirName(fd int32, path *byte, pathLen uint32) syscall.Errno

//go:wasmimport wasi_snapshot_preview1 path_create_directory
//go:noescape
func pathCreateDirectory(fd int32, path *byte, pathLen uint32) syscall.Errno

//go:wasmimport wasi_snapshot_preview1 path_rename
//go:noescape
func pathRename(oldFd int32, oldPath *byte, oldLen uint32, newFd int32, newPath *byte, newLen uint32) syscall.Errno

//go:wasmimport wasi_snapshot_preview1 path_unlink_file
//go:noescape
func pathUnlinkFile(fd int32, path *byte, pathLen uint32) syscall.Errno

var (
	mountsOnce sync.Once
	mounts     map[string]int32
)

// loadMounts lists the preopened directories, which start at fd 3.
func loadMounts() {
	mounts = map[string]int32{}
	for fd := int32(3); ; fd++ {
		var p prestat
		if fdPrestatGet(fd, &p) != 0 || p.typ != 0 {
			return
		}
		name := make([]byte, p.nameLen)
		if p.nameLen > 0 && fdPrestatDirName(fd, &name[0], p.nameLen) != 0 {
			return
		}
		n := string(name)
		for len(n) > 0 && (n[0] == '/' || n[0] == '.') {
			n = n[1:]
		}
		for len(n) > 0 && n[len(n)-1] == '/' {
			n = n[:len(n)-1]
		}
		if _, dup := mounts[n]; !dup {
			mounts[n] = fd
		}
	}
}

// Mounted reports whether the host exposed the named mount ("pocket", "host").
func Mounted(name string) bool {
	mountsOnce.Do(loadMounts)
	_, ok := mounts[name]
	return ok
}

func resolve(op, path string) (int32, string, error) {
	mountsOnce.Do(loadMounts)
	mount, rel := split(path)
	fd, ok := mounts[mount]
	if !ok {
		return -1, "", pathErr(op, path, syscall.ENOENT)
	}
	return fd, rel, nil
}

func strPtr(s string) (*byte, uint32) {
	return unsafe.StringData(s), uint32(len(s))
}

func openFlags(path string, flags int, perm uint32) (*os.File, error) {
	dir, rel, err := resolve("open", path)
	if err != nil {
		return nil, err
	}
	fd, err := syscall.Openat(int(dir), rel, flags, perm)
	if err != nil {
		return nil, pathErr("open", path, err)
	}
	return os.NewFile(uintptr(fd), path), nil
}

// Open opens path for reading (files and directories).
func Open(path string) (*os.File, error) {
	return openFlags(path, syscall.O_RDONLY, 0)
}

// Create creates or truncates path for writing.
func Create(path string) (*os.File, error) {
	return openFlags(path, syscall.O_WRONLY|syscall.O_CREAT|syscall.O_TRUNC, 0o644)
}

func mkdir(path string) error {
	dir, rel, err := resolve("mkdir", path)
	if err != nil {
		return err
	}
	p, n := strPtr(rel)
	if e := pathCreateDirectory(dir, p, n); e != 0 {
		return pathErr("mkdir", path, e)
	}
	return nil
}

// Rename moves oldPath to newPath (both may be in different mounts only if the host allows it).
func Rename(oldPath, newPath string) error {
	od, orel, err := resolve("rename", oldPath)
	if err != nil {
		return err
	}
	nd, nrel, err := resolve("rename", newPath)
	if err != nil {
		return err
	}
	op, on := strPtr(orel)
	np, nn := strPtr(nrel)
	if e := pathRename(od, op, on, nd, np, nn); e != 0 {
		return pathErr("rename", oldPath, e)
	}
	return nil
}

// Remove deletes a file.
func Remove(path string) error {
	dir, rel, err := resolve("remove", path)
	if err != nil {
		return err
	}
	p, n := strPtr(rel)
	if e := pathUnlinkFile(dir, p, n); e != 0 {
		return pathErr("remove", path, e)
	}
	return nil
}
