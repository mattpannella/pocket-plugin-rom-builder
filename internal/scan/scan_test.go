//go:build !wasip1

package scan

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mattpannella/pocket-plugin-rom-builder/internal/mra"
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

func mountDir(t *testing.T) string {
	t.Helper()
	f, err := wfs.Open("pocket")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	return f.Name()
}

func TestFind(t *testing.T) {
	card(t, map[string]string{
		"Assets/dkong/common/Donkey Kong.mra":           "",
		"Assets/dkong/common/mra/alt/Donkey Kong 2.MRA": "",
		"Assets/dkong/common/._Donkey Kong.mra":         "",
		"Assets/dkong/common/.hidden/x.mra":             "",
		"Assets/dkong/common/notes.txt":                 "",
		"Assets/dkong/Mazamars.dkong/x.mra":             "",
		"Assets/galaga/common/Galaga.mra":               "",
		"Assets/empty/README":                           "",
	})
	jobs, unreadable, err := Find("pocket")
	if err != nil || len(unreadable) != 0 {
		t.Fatal(err, unreadable)
	}
	want := []Job{
		{"pocket/Assets/dkong/common/Donkey Kong.mra", "dkong", "pocket/Assets/dkong/common"},
		{"pocket/Assets/dkong/common/mra/alt/Donkey Kong 2.MRA", "dkong", "pocket/Assets/dkong/common"},
		{"pocket/Assets/dkong/Mazamars.dkong/x.mra", "dkong", "pocket/Assets/dkong/common"},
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
	jobs, _, err := Find("pocket")
	if err != nil || len(jobs) != 0 {
		t.Fatalf("got %v, %v", jobs, err)
	}
}

func TestFindReportsUnreadableFolders(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root can read any folder")
	}
	card(t, map[string]string{
		"Assets/a/common/ok.mra":       "",
		"Assets/a/common/locked/x.mra": "",
	})
	locked := filepath.Join(mountDir(t), "Assets", "a", "common", "locked")
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
	jobs, unreadable, err := Find("pocket")
	if err != nil || len(jobs) != 1 || len(unreadable) != 1 || !strings.Contains(unreadable[0], "locked") {
		t.Fatalf("jobs %v unreadable %v err %v", jobs, unreadable, err)
	}
}

func TestROMName(t *testing.T) {
	for _, c := range []struct{ set, mra, want string }{
		{"dkong", "x/Donkey Kong.mra", "dkong.rom"},
		{"galagao", "x/Galaga.mra", "galagao.rom"},
		{"mspacman", "x.mra", "mspacman.rom"},     // 8: kept
		{"spinlbrkj", "x.mra", "spinlrkj.rom"},    // >8: first 5 + last 3
		{"", "x/Ms. Pac-Man.mra", "Ms__PMan.rom"}, // "Ms. PMan", first ' ' and first '.' replaced
		{"a.b.c", "x.mra", "a_b.c.rom"},           // only the first '.'
		{"x(1)", "x.mra", "x_1_.rom"},
		{"x/./../y", "x.mra", "x___.._y.rom"}, // never a path: every slash goes
		{`a\b\c`, "x.mra", "a_b_c.rom"},
	} {
		t.Run(c.want, func(t *testing.T) {
			got := ROMName(&mra.MRA{SetName: c.set}, c.mra)
			if got != c.want {
				t.Errorf("ROMName(%q, %q) = %q, want %q", c.set, c.mra, got, c.want)
			}
		})
	}
}

func TestNeedsBuild(t *testing.T) {
	card(t, map[string]string{"Assets/a/common/x.rom": "rom"})
	target := "pocket/Assets/a/common/x.rom"
	mraV1, mraV2 := []byte("<mra v1/>"), []byte("<mra v2/>")
	empty := LoadRecord("")

	if NeedsBuild(target, mraV1, empty) {
		t.Error("a ROM the plugin didn't build is left alone")
	}
	if !NeedsBuild("pocket/Assets/a/common/missing.rom", mraV1, empty) {
		t.Error("a missing ROM must be built")
	}

	rec := LoadRecord("pocket/Plugins/rom-builder/built.json")
	rec.Set(target, mraV1, []byte("rom"))
	if err := rec.Save(); err != nil {
		t.Fatal(err)
	}
	rec = LoadRecord("pocket/Plugins/rom-builder/built.json")
	if NeedsBuild(target, mraV1, rec) {
		t.Error("the plugin's own build of this MRA is up to date")
	}
	if !NeedsBuild(target, mraV2, rec) {
		t.Error("the plugin's own build of a changed MRA must be rebuilt")
	}
	rec.Set(target, mraV1, []byte("other"))
	if NeedsBuild(target, mraV2, rec) {
		t.Error("a ROM replaced since the plugin built it is left alone")
	}
	rec.Set("pocket/Assets/a/common/gone.rom", mraV1, []byte("rom"))
	if !NeedsBuild("pocket/Assets/a/common/gone.rom", mraV1, rec) {
		t.Error("a deleted ROM the plugin built must be rebuilt")
	}
}

func TestTargetFromInstanceJSON(t *testing.T) {
	inst := func(dataPath, file string) string {
		return `{"instance":{"data_path":"` + dataPath + `","data_slots":[{"id":0,"filename":"x.bin"},{"id":1,"filename":"` + file + `"}]}}`
	}
	card(t, map[string]string{
		"Assets/p/core/Game.mra":    "",
		"Assets/p/core/Game.json":   inst("", "game.rom"),
		"Assets/p/core/Sub.mra":     "",
		"Assets/p/core/Sub.json":    inst("arcade/", "sub.rom"),
		"Assets/p/core/Escape.mra":  "",
		"Assets/p/core/Escape.json": inst("../../", "evil.rom"),
		"Assets/p/core/NoJSON.mra":  "",
	})
	m := &mra.MRA{SetName: "setname"}
	common := "pocket/Assets/p/common"
	for mraPath, want := range map[string]string{
		"pocket/Assets/p/core/Game.mra":   common + "/game.rom",
		"pocket/Assets/p/core/Sub.mra":    common + "/arcade/sub.rom",
		"pocket/Assets/p/core/Escape.mra": common + "/setname.rom",
		"pocket/Assets/p/core/NoJSON.mra": common + "/setname.rom",
	} {
		if got := Target(common, mraPath, m); got != want {
			t.Errorf("Target(%s) = %s, want %s", mraPath, got, want)
		}
	}
	jobs, _, err := Find("pocket")
	if err != nil || len(jobs) != 4 || jobs[0].CommonDir != common {
		t.Fatalf("Find: %+v %v", jobs, err)
	}
}
