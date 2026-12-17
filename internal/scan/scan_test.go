//go:build !wasip1

package scan

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/mattpannella/pocket-plugin-rom-builder/internal/wfs"
)

func card(t *testing.T, files map[string]string) {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	wfs.Mount("pocket", dir)
	t.Cleanup(func() { wfs.Unmount("pocket") })
}

func TestFind(t *testing.T) {
	card(t, map[string]string{
		"Assets/dkong/common/Donkey Kong.mra":           "",
		"Assets/dkong/common/mra/alt/Donkey Kong 2.MRA": "",
		"Assets/dkong/common/._Donkey Kong.mra":         "",
		"Assets/dkong/common/.hidden/x.mra":             "",
		"Assets/dkong/common/notes.txt":                 "",
		"Assets/dkong/Mazamars.dkong/x.mra":             "", // not under common
		"Assets/galaga/common/Galaga.mra":               "",
		"Assets/empty/README":                           "",
	})
	jobs, err := Find("pocket")
	if err != nil {
		t.Fatal(err)
	}
	want := []Job{
		{"pocket/Assets/dkong/common/Donkey Kong.mra", "dkong", "pocket/Assets/dkong/common"},
		{"pocket/Assets/dkong/common/mra/alt/Donkey Kong 2.MRA", "dkong", "pocket/Assets/dkong/common"},
		{"pocket/Assets/galaga/common/Galaga.mra", "galaga", "pocket/Assets/galaga/common"},
	}
	if len(jobs) != len(want) {
		t.Fatalf("got %+v", jobs)
	}
	for i := range want {
		if jobs[i] != want[i] {
			t.Errorf("job %d: got %+v want %+v", i, jobs[i], want[i])
		}
	}
}

func TestFindWithoutAssets(t *testing.T) {
	card(t, map[string]string{"README": ""})
	jobs, err := Find("pocket")
	if err != nil || len(jobs) != 0 {
		t.Fatalf("got %v, %v", jobs, err)
	}
}

func TestUpToDate(t *testing.T) {
	card(t, map[string]string{"Assets/a/common/x.rom": "rom"})
	target := "pocket/Assets/a/common/x.rom"
	mraV1, mraV2 := []byte("<mra v1/>"), []byte("<mra v2/>")
	good := MD5([]byte("rom"))
	empty := LoadRecord("")

	if !UpToDate(target, mraV1, []string{"bad", good}, empty) {
		t.Error("a ROM matching the MRA md5 is up to date")
	}
	if UpToDate(target, mraV1, []string{"bad"}, empty) {
		t.Error("a ROM with the wrong md5 must be rebuilt")
	}
	if !UpToDate(target, mraV1, nil, empty) {
		t.Error("an unverifiable ROM the plugin didn't build is left alone")
	}
	if UpToDate("pocket/Assets/a/common/missing.rom", mraV1, nil, empty) {
		t.Error("a missing ROM must be built")
	}

	// a patched ROM never matches the MRA md5; the record vouches for it
	rec := LoadRecord("pocket/Plugins/rom-builder/built.json")
	rec.Set(target, mraV1, []byte("rom"))
	if err := rec.Save(); err != nil {
		t.Fatal(err)
	}
	rec = LoadRecord("pocket/Plugins/rom-builder/built.json")
	if !UpToDate(target, mraV1, []string{"pre-patch-md5"}, rec) {
		t.Error("the plugin's own build of this MRA is up to date")
	}
	if UpToDate(target, mraV2, []string{"pre-patch-md5"}, rec) || UpToDate(target, mraV2, nil, rec) {
		t.Error("a changed MRA must be rebuilt")
	}
	rec.Set(target, mraV1, []byte("other"))
	if UpToDate(target, mraV1, nil, rec) {
		t.Error("a ROM changed since the plugin built it must be rebuilt")
	}
}
