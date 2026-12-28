//go:build !wasip1

package scan

import (
	"os"
	"path"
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
	t.Cleanup(wfs.Mount("pocket", dir))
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

func TestFiles(t *testing.T) {
	const slots = `{"instance":{"data_path":"","data_slots":[
		{"id":1,"filename":"t3/rom_0.bin","md5":"AABB"},
		{"id":"2","filename":"t3/rom_1.bin"},
		{"id":"0x5","filename":"t3/rom_3b.bin"},
		{"id":9,"filename":"../../evil.bin"},
		{"id":10,"filename":"T3/ROM_0.bin"}]}}`
	card(t, map[string]string{
		"Assets/p/core/T3.json":     slots,
		"Assets/p/core/Legacy.json": `{"instance":{"data_slots":[{"id":0,"filename":"game.rom","md5":"CC"}]}}`,
	})
	common := "pocket/Assets/p/common"
	multi := func(ids ...string) *mra.MRA {
		m := &mra.MRA{SetName: "t3"}
		for _, id := range ids {
			m.Outputs = append(m.Outputs, mra.Output{Slot: id, ROMs: []mra.ROM{{Slot: id}}})
		}
		return m
	}

	files, err := Files(common, "pocket/Assets/p/core/T3.mra", multi("1", "2", "5"))
	if err != nil || len(files) != 3 {
		t.Fatalf("%+v %v", files, err)
	}
	for i, want := range []File{
		{Path: common + "/t3/rom_0.bin", MD5: "aabb"},
		{Path: common + "/t3/rom_1.bin"},
		{Path: common + "/t3/rom_3b.bin"},
	} {
		if files[i].Path != want.Path || files[i].MD5 != want.MD5 || len(files[i].MRA.ROMs) != 1 {
			t.Errorf("file %d: %+v, want %+v", i, files[i], want)
		}
	}

	for _, c := range []struct{ name, mra, slot string }{
		{"slot not in the json", "T3", "3"},
		{"slot file leaves common", "T3", "9"},
		{"no instance json", "None", "1"},
		{"two slots naming one file", "T3", "1,10"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if _, err := Files(common, "pocket/Assets/p/core/"+c.mra+".mra", multi(strings.Split(c.slot, ",")...)); err == nil {
				t.Error("no error")
			}
		})
	}

	files, err = Files(common, "pocket/Assets/p/core/Legacy.mra", &mra.MRA{SetName: "x", ROMs: []mra.ROM{{}}})
	if err != nil || len(files) != 1 || files[0].Path != common+"/game.rom" || files[0].MD5 != "cc" {
		t.Errorf("single ROM: %+v %v", files, err)
	}
}

func FuzzParseSlots(f *testing.F) {
	for _, s := range []string{
		`{"instance":{"data_path":"","data_slots":[{"filename":"game.rom"}]}}`,
		`{"instance":{"data_path":"arcade/","data_slots":[{"filename":"sub.rom"}]}}`,
		`{"instance":{"data_path":"../../","data_slots":[{"filename":"evil.rom"}]}}`,
		`{"instance":{"data_path":"a\\..\\..","data_slots":[{"filename":"x.ROM"}]}}`,
		`{"instance":{"data_path":"/abs","data_slots":[{"filename":"x.rom"}]}}`,
		`{"instance":{"data_slots":[{"id":1,"filename":"t3/rom_0.bin","md5":"AB"},{"id":"0x2","filename":"../x.bin"}]}}`,
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		for _, s := range parseSlots(data) {
			name := s.Path
			if name == "" {
				continue
			}
			if name == ".." || strings.HasPrefix(name, "../") || strings.HasPrefix(name, "/") ||
				strings.Contains(name, "\\") || path.Clean(name) != name {
				t.Fatalf("slot %s gave %q, which can leave common", s.ID, name)
			}
		}
	})
}

func FuzzROMName(f *testing.F) {
	for _, s := range []string{"dkong", "airduelm72", "a/b", `..\..\x`, "", "........"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, set string) {
		name := ROMName(&mra.MRA{SetName: set}, "x.mra")
		if strings.ContainsAny(name, `/\`) || !strings.HasSuffix(name, ".rom") {
			t.Fatalf("ROMName(%q) = %q", set, name)
		}
	})
}
