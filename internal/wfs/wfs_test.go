//go:build !wasip1

package wfs

import (
	"os"
	"path/filepath"
	"testing"
)

func mount(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	Mount("pocket", dir)
	t.Cleanup(func() { Unmount("pocket") })
	return dir
}

func TestWriteFileAtomic(t *testing.T) {
	dir := mount(t)
	path := "pocket/a/b/x.rom"

	wrote, err := WriteFileAtomic(path, []byte("one"))
	if err != nil || !wrote {
		t.Fatalf("first write: %v %v", wrote, err)
	}
	if wrote, err := WriteFileAtomic(path, []byte("one")); err != nil || wrote {
		t.Fatalf("same data: wrote=%v %v, want it skipped", wrote, err)
	}
	if wrote, err := WriteFileAtomic(path, []byte("two")); err != nil || !wrote {
		t.Fatalf("new data: %v %v", wrote, err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "a", "b", "x.rom"))
	if err != nil || string(got) != "two" {
		t.Fatalf("file holds %q %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "a", "b", "x.rom.part")); !os.IsNotExist(err) {
		t.Error("the .part file was left behind")
	}
}

func TestPathsStayInTheirMount(t *testing.T) {
	mount(t)
	if Mounted("host") || !Mounted("pocket") {
		t.Fatal("Mounted")
	}
	if _, err := ReadFile("host/x"); err == nil {
		t.Error("a path in a mount that doesn't exist was read")
	}
	if mount, rel := split(`\pocket\a\b\`); mount != "pocket" || rel != "a/b" {
		t.Errorf("split: %q %q", mount, rel)
	}
	if err := MkdirAll("pocket/x/y/z"); err != nil || !IsDir("pocket/x/y/z") {
		t.Errorf("MkdirAll: %v", err)
	}
	if err := MkdirAll("pocket/x/y/z"); err != nil {
		t.Errorf("MkdirAll on an existing folder: %v", err)
	}
}
