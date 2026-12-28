//go:build !wasip1

package local

import (
	"archive/zip"
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mattpannella/pocket-plugin-rom-builder/internal/build"
	"github.com/mattpannella/pocket-plugin-rom-builder/internal/mra"
	"github.com/mattpannella/pocket-plugin-rom-builder/internal/wfs"
)

func writeZip(t *testing.T, file string, files map[string]string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(file)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for name, body := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func part(zips []string, name, body string) mra.Part {
	return mra.Part{Zips: zips, Name: name, CRC: crc32.ChecksumIEEE([]byte(body)), HasCRC: true}
}

func TestFetch(t *testing.T) {
	dir := t.TempDir()
	t.Cleanup(wfs.Mount("mame", dir))
	writeZip(t, filepath.Join(dir, "roms", "Game.ZIP"), map[string]string{"a.bin": "AAAA", "renamed.bin": "BBBB"})
	writeZip(t, filepath.Join(dir, "parent.zip"), map[string]string{"p.bin": "PPPP"})
	writeZip(t, filepath.Join(dir, "merged.zip"), map[string]string{"clone/c.bin": "CCCC"})
	writeZip(t, filepath.Join(dir, "a", "b", "c", "deep.zip"), map[string]string{"d.bin": "DDDD"})
	if err := os.WriteFile(filepath.Join(dir, "._game.zip"), []byte("not a zip"), 0o644); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name string
		part mra.Part
		want string
	}{
		{"by name in a subfolder, zip name case ignored", part([]string{"game.zip"}, "a.bin", "AAAA"), "AAAA"},
		{"by crc when renamed", part([]string{"game.zip"}, "b.bin", "BBBB"), "BBBB"},
		{"from the parent zip", part([]string{"game.zip", "parent.zip"}, "p.bin", "PPPP"), "PPPP"},
		{"merged layout", part([]string{"merged.zip"}, "c.bin", "CCCC"), "CCCC"},
		{"by name without a crc", mra.Part{Zips: []string{"game.zip"}, Name: "A.BIN"}, "AAAA"},
		{"wrong crc", part([]string{"game.zip"}, "a.bin", "XXXX"), ""},
		{"zip not in the folder", part([]string{"other.zip"}, "a.bin", "AAAA"), ""},
		{"zip deeper than the limit", part([]string{"deep.zip"}, "d.bin", "DDDD"), ""},
	}
	d := &Dir{Root: "mame"}
	defer d.Close()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b, err := d.Fetch(tt.part)
			if tt.want == "" {
				if !errors.Is(err, build.ErrNotFound) {
					t.Fatalf("got %q %v, want ErrNotFound", b, err)
				}
				return
			}
			if err != nil || string(b) != tt.want {
				t.Fatalf("got %q %v, want %q", b, err, tt.want)
			}
		})
	}
	if d.Hits != 5 {
		t.Errorf("hits %d, want 5", d.Hits)
	}
}

func TestBrokenZipIsSkipped(t *testing.T) {
	dir := t.TempDir()
	t.Cleanup(wfs.Mount("mame", dir))
	if err := os.WriteFile(filepath.Join(dir, "game.zip"), []byte("not a zip"), 0o644); err != nil {
		t.Fatal(err)
	}
	var logs []string
	d := &Dir{Root: "mame", Log: func(s string) { logs = append(logs, s) }}
	if _, err := d.Fetch(part([]string{"game.zip"}, "a.bin", "AAAA")); !errors.Is(err, build.ErrNotFound) {
		t.Fatalf("got %v, want ErrNotFound", err)
	}
	if len(logs) < 2 {
		t.Errorf("no warning logged: %q", logs)
	}
}

// BenchmarkFetchClone fetches a clone's parts, most of which are in its
// parent zip: each part is looked for in the clone zip first.
func BenchmarkFetchClone(b *testing.B) {
	dir := b.TempDir()
	b.Cleanup(wfs.Mount("mame", dir))
	t := &testing.T{}
	parent := map[string]string{}
	for i := range 25 {
		parent[fmt.Sprintf("p%02d.bin", i)] = strings.Repeat(string(rune('a'+i)), 64<<10)
	}
	writeZip(t, filepath.Join(dir, "parent.zip"), parent)
	writeZip(t, filepath.Join(dir, "clone.zip"), map[string]string{"c.bin": "clone"})
	var parts []mra.Part
	for name, body := range parent {
		parts = append(parts, part([]string{"clone.zip", "parent.zip"}, name, body))
	}
	for b.Loop() {
		d := &Dir{Root: "mame"}
		for _, p := range parts {
			if _, err := d.Fetch(p); err != nil {
				b.Fatal(err)
			}
		}
		d.Close()
	}
}
