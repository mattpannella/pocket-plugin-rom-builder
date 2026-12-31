//go:build !wasip1

package runner

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/mattpannella/pocket-plugin-rom-builder/internal/archive"
	"github.com/mattpannella/pocket-plugin-rom-builder/internal/build/native"
	"github.com/mattpannella/pocket-plugin-rom-builder/internal/record"
	"github.com/mattpannella/pocket-plugin-rom-builder/internal/wfs"
)

// fakeHTTP serves zips at the item root: metadata and whole zips.
type fakeHTTP struct {
	zips     map[string]map[string][]byte
	requests int
}

func zipOf(files map[string][]byte) []byte {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, data := range files {
		w, err := zw.Create(name)
		if err != nil {
			panic(err)
		}
		if _, err := w.Write(data); err != nil {
			panic(err)
		}
	}
	if err := zw.Close(); err != nil {
		panic(err)
	}
	return buf.Bytes()
}

func (f *fakeHTTP) Get(u string, _ map[string]string) (archive.Response, error) {
	f.requests++
	pu, _ := url.Parse(u)
	if pu.Path == "/metadata/"+archive.NonMergedItem {
		var files []map[string]string
		for z, members := range f.zips {
			files = append(files, map[string]string{"name": z, "size": strconv.Itoa(len(zipOf(members)))})
		}
		b, _ := json.Marshal(map[string]any{"files": files})
		return archive.Response{Status: 200, Body: b}, nil
	}
	z := strings.TrimPrefix(pu.Path, "/download/"+archive.NonMergedItem+"/")
	if members, ok := f.zips[z]; ok {
		return archive.Response{Status: 200, Body: zipOf(members)}, nil
	}
	return archive.Response{Status: 404}, nil
}

func mraDoc(set, zipName, md5 string, parts map[string][]byte, order []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "<misterromdescription><setname>%s</setname><rom index=\"0\" zip=\"%s\" md5=\"%s\">", set, zipName, md5)
	for _, name := range order {
		fmt.Fprintf(&b, `<part crc="%08x" name="%s"/>`, crc32.ChecksumIEEE(parts[name]), name)
	}
	b.WriteString("</rom></misterromdescription>")
	return b.String()
}

type env struct {
	card, host string
	http       *fakeHTTP
	logs       []string
}

func setup(t *testing.T) *env {
	t.Helper()
	e := &env{card: t.TempDir(), host: t.TempDir(), http: &fakeHTTP{zips: map[string]map[string][]byte{}}}
	t.Cleanup(wfs.Mount("pocket", e.card))
	t.Cleanup(wfs.Mount("host", e.host))
	return e
}

func (e *env) write(t *testing.T, rel, body string) {
	t.Helper()
	p := filepath.Join(e.card, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (e *env) runner() *Runner {
	return &Runner{
		Cfg:     Config{Card: "pocket", CacheRoot: "host/cache", Record: "pocket/Plugins/rom-builder/built.json", Items: []string{archive.NonMergedItem}},
		HTTP:    e.http,
		Builder: native.Builder{},
		Log:     func(s string) { e.logs = append(e.logs, s) },
	}
}

// game adds a zip with parts to the fake archive and an MRA for it to the card.
func (e *env) game(t *testing.T, platform, set string, goodMD5 bool) []byte {
	t.Helper()
	parts := map[string][]byte{"a.bin": []byte(set + "-A"), "b.bin": []byte(set + "-B")}
	e.http.zips[set+".zip"] = parts
	rom := append(append([]byte{}, parts["a.bin"]...), parts["b.bin"]...)
	md5 := record.MD5(rom)
	if !goodMD5 {
		md5 = strings.Repeat("0", 32)
	}
	e.write(t, "Assets/"+platform+"/common/"+set+".mra", mraDoc(set, set+".zip", md5, parts, []string{"a.bin", "b.bin"}))
	return rom
}

func run(r *Runner) *State {
	st, err := r.Scan()
	if err != nil {
		panic(err)
	}
	r.Work(st)
	r.Summary(st)
	return st
}

func TestBuildsThenSkips(t *testing.T) {
	e := setup(t)
	dk := e.game(t, "dkong", "dkong", true)
	gal := e.game(t, "galaga", "galaga", true)

	st := run(e.runner())
	if st.Built != 2 || len(st.Failed) != 0 {
		t.Fatalf("state %+v\n%s", st, strings.Join(e.logs, "\n"))
	}
	for path, want := range map[string][]byte{"Assets/dkong/common/dkong.rom": dk, "Assets/galaga/common/galaga.rom": gal} {
		got, err := os.ReadFile(filepath.Join(e.card, path))
		if err != nil || !bytes.Equal(got, want) {
			t.Errorf("%s: %q %v", path, got, err)
		}
	}

	// second run: everything up to date, no network at all
	e.http.requests = 0
	st = run(e.runner())
	if st.UpToDate != 2 || st.Built != 0 || e.http.requests != 0 {
		t.Fatalf("second run: %+v requests=%d", st, e.http.requests)
	}
}

func TestRebuildAfterROMIsDeletedUsesCache(t *testing.T) {
	e := setup(t)
	e.game(t, "dkong", "dkong", true)
	run(e.runner())
	if err := os.Remove(filepath.Join(e.card, "Assets/dkong/common/dkong.rom")); err != nil {
		t.Fatal(err)
	}
	e.http.requests = 0
	st := run(e.runner())
	// one request: whether the archive.org item changed since its file list was cached
	if st.Built != 1 || e.http.requests != 1 {
		t.Fatalf("%+v requests=%d", st, e.http.requests)
	}
}

func TestMD5MismatchIsNotWritten(t *testing.T) {
	e := setup(t)
	e.game(t, "dkong", "dkong", false)
	st := run(e.runner())
	if st.Built != 0 || len(st.Failed) != 1 || !strings.Contains(st.Failed[0], "md5") {
		t.Fatalf("%+v", st)
	}
	if _, err := os.Stat(filepath.Join(e.card, "Assets/dkong/common/dkong.rom")); err == nil {
		t.Error("a ROM with the wrong md5 was written")
	}
}

func TestMissingFileFailsOnlyThatGame(t *testing.T) {
	e := setup(t)
	e.game(t, "dkong", "dkong", true)
	e.write(t, "Assets/x/common/lost.mra", `<misterromdescription><setname>lost</setname><rom index="0" zip="lost.zip"><part crc="12345678" name="z.bin"/></rom></misterromdescription>`)
	e.write(t, "Assets/x/common/broken.mra", `not xml`)
	st := run(e.runner())
	if st.Built != 1 || len(st.Failed) != 2 {
		t.Fatalf("%+v\n%s", st, strings.Join(e.logs, "\n"))
	}
}

func TestPatchedROMIsNotRebuiltEveryRun(t *testing.T) {
	e := setup(t)
	parts := map[string][]byte{"a.bin": []byte("AAAA")}
	e.http.zips["p.zip"] = parts
	doc := mraDoc("p", "p.zip", record.MD5([]byte("AAAA")), parts, []string{"a.bin"})
	doc = strings.Replace(doc, "</rom>", `<patch offset="1">42</patch></rom>`, 1)
	e.write(t, "Assets/x/common/p.mra", doc)

	st := run(e.runner())
	got, _ := os.ReadFile(filepath.Join(e.card, "Assets/x/common/p.rom"))
	if st.Built != 1 || string(got) != "ABAA" {
		t.Fatalf("%+v %q\n%s", st, got, strings.Join(e.logs, "\n"))
	}
	// the file's md5 never equals the MRA's (that one is pre-patch); the record covers it
	st = run(e.runner())
	if st.UpToDate != 1 || st.Built != 0 {
		t.Fatalf("second run: %+v", st)
	}
	// editing the MRA triggers a rebuild
	e.write(t, "Assets/x/common/p.mra", strings.Replace(doc, `offset="1">42`, `offset="2">43`, 1))
	st = run(e.runner())
	got, _ = os.ReadFile(filepath.Join(e.card, "Assets/x/common/p.rom"))
	if st.Built != 1 || string(got) != "AACA" {
		t.Fatalf("after MRA change: %+v %q", st, got)
	}
}

func TestNoMRAs(t *testing.T) {
	e := setup(t)
	st := run(e.runner())
	if st.Total != 0 || !strings.Contains(e.logs[0], "No MRA") {
		t.Fatalf("%+v %v", st, e.logs)
	}
}

func TestSameFileFromTwoMRAsIsBuiltOnce(t *testing.T) {
	e := setup(t)
	world := e.game(t, "m72", "airduel", true)
	// a second MRA (another region) that makes the same file name
	jp := map[string][]byte{"a.bin": []byte("jp-A")}
	e.http.zips["airduelj.zip"] = jp
	e.write(t, "Assets/m72/common/zz Air Duel (Japan).mra", mraDoc("airduel", "airduelj.zip", record.MD5(jp["a.bin"]), jp, []string{"a.bin"}))

	for i := range 2 {
		st := run(e.runner())
		if st.Built+st.UpToDate != 1 || len(st.Skipped) != 1 || len(st.Failed) != 0 {
			t.Fatalf("run %d: %+v\n%s", i+1, st, strings.Join(e.logs, "\n"))
		}
		if i == 1 && st.UpToDate != 1 {
			t.Fatalf("second run rebuilt the file: %+v", st)
		}
	}
	got, _ := os.ReadFile(filepath.Join(e.card, "Assets/m72/common/airduel.rom"))
	if !bytes.Equal(got, world) {
		t.Errorf("rom %q, want the first MRA's", got)
	}
}

func TestROMsFromElsewhereAreLeftAlone(t *testing.T) {
	e := setup(t)
	e.game(t, "dkong", "dkong", true)
	e.game(t, "galaga", "galaga", true)
	e.write(t, "Assets/dkong/common/dkong.rom", "from another updater")

	st := run(e.runner())
	got, _ := os.ReadFile(filepath.Join(e.card, "Assets/dkong/common/dkong.rom"))
	if st.Built != 1 || st.UpToDate != 1 || string(got) != "from another updater" {
		t.Fatalf("%+v %q", st, got)
	}

	// another updater replaces a ROM the plugin built: it is theirs now
	e.write(t, "Assets/galaga/common/galaga.rom", "replaced")
	st = run(e.runner())
	got, _ = os.ReadFile(filepath.Join(e.card, "Assets/galaga/common/galaga.rom"))
	if st.Built != 0 || string(got) != "replaced" {
		t.Fatalf("second run: %+v %q", st, got)
	}
}

func TestAsmMD5IsChecked(t *testing.T) {
	e := setup(t)
	parts := map[string][]byte{"a.bin": []byte("AAAA")}
	e.http.zips["jt.zip"] = parts
	doc := mraDoc("jt", "jt.zip", "None", parts, []string{"a.bin"})
	good := strings.Replace(doc, `md5="None"`, `md5="None" asm_md5="`+record.MD5(parts["a.bin"])+`"`, 1)
	e.write(t, "Assets/x/common/jt.mra", good)
	st := run(e.runner())
	if st.Built != 1 || !strings.Contains(strings.Join(e.logs, "\n"), "asm_md5 ok") {
		t.Fatalf("%+v\n%s", st, strings.Join(e.logs, "\n"))
	}

	e.write(t, "Assets/x/common/jt.mra", strings.Replace(doc, `md5="None"`, `md5="None" asm_md5="`+strings.Repeat("0", 32)+`"`, 1))
	if err := os.Remove(filepath.Join(e.card, "Assets/x/common/jt.rom")); err != nil {
		t.Fatal(err)
	}
	st = run(e.runner())
	if st.Built != 0 || len(st.Failed) != 1 || !strings.Contains(st.Failed[0], "asm_md5") {
		t.Fatalf("%+v", st)
	}
	if _, err := os.Stat(filepath.Join(e.card, "Assets/x/common/jt.rom")); err == nil {
		t.Error("a ROM with the wrong asm_md5 was written")
	}
}

func TestMAMEFolderIsTriedFirst(t *testing.T) {
	e := setup(t)
	mame := t.TempDir()
	t.Cleanup(wfs.Mount("mame", mame))
	rom := e.game(t, "x", "game", true)
	// the folder has only a.bin; b.bin must come from archive.org
	f, err := os.Create(filepath.Join(mame, "game.zip"))
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	w, err := zw.Create("a.bin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(e.http.zips["game.zip"]["a.bin"]); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	e.http.zips["game.zip"]["a.bin"] = []byte("wrong")

	r := e.runner()
	r.Cfg.MAMEDir = "mame"
	st := run(r)
	if st.Built != 1 || st.Local != 1 || st.Net.Requests != 2 {
		t.Fatalf("%+v\n%s", st, strings.Join(e.logs, "\n"))
	}
	got, err := os.ReadFile(filepath.Join(e.card, "Assets/x/common/game.rom"))
	if err != nil || !bytes.Equal(got, rom) {
		t.Fatalf("rom %q %v", got, err)
	}
}

func TestOneFilePerDataSlot(t *testing.T) {
	e := setup(t)
	lo, hi, snd := []byte("ACEG"), []byte("BDFH"), []byte("12345678")
	e.http.zips["t3.zip"] = map[string][]byte{"lo": lo, "hi": hi, "snd": snd}
	crc := func(b []byte) string { return fmt.Sprintf("%08x", crc32.ChecksumIEEE(b)) }
	prog, cfg, sound := []byte("ABCDEFGH"), []byte{0x14, 0, 0, 0}, []byte("2143")
	e.write(t, "Assets/t3/core/T3.mra", `<misterromdescription><setname>t3</setname>
		<rom index="0" zip="t3.zip" slot="1" md5="None" asm_md5="`+record.MD5(prog)+`">
			<interleave output="16"><part name="lo" crc="`+crc(lo)+`" map="01"/><part name="hi" crc="`+crc(hi)+`" map="10"/></interleave>
		</rom>
		<rom index="1" slot="2"><part>14 00 00 00</part></rom>
		<rom index="6" zip="t3.zip" slot="6">
			<interleave output="16"><part name="snd" crc="`+crc(snd)+`" length="4" map="12"/></interleave>
		</rom>
	</misterromdescription>`)
	inst := func(cfgMD5 string) string {
		return `{"instance":{"data_path":"","data_slots":[
			{"id":1,"filename":"t3/rom_0.bin"},
			{"id":2,"filename":"t3/rom_1.bin","md5":"` + cfgMD5 + `"},
			{"id":6,"filename":"t3/rom_6.bin"}]}}`
	}
	e.write(t, "Assets/t3/core/T3.json", inst(record.MD5(cfg)))

	st := run(e.runner())
	if st.Built != 1 || len(st.Failed) != 0 {
		t.Fatalf("%+v\n%s", st, strings.Join(e.logs, "\n"))
	}
	files := map[string][]byte{"rom_0.bin": prog, "rom_1.bin": cfg, "rom_6.bin": sound}
	for name, want := range files {
		got, err := os.ReadFile(filepath.Join(e.card, "Assets/t3/common/t3", name))
		if err != nil || !bytes.Equal(got, want) {
			t.Errorf("%s: %q %v, want %q", name, got, err, want)
		}
	}
	if logs := strings.Join(e.logs, "\n"); !strings.Contains(logs, "t3/rom_0.bin (8 bytes, asm_md5 ok)") ||
		!strings.Contains(logs, "t3/rom_1.bin (4 bytes, instance md5 ok)") {
		t.Errorf("logs:\n%s", logs)
	}

	if st := run(e.runner()); st.UpToDate != 1 || st.Built != 0 {
		t.Fatalf("second run: %+v", st)
	}

	// one file gone: the game is built again
	if err := os.Remove(filepath.Join(e.card, "Assets/t3/common/t3/rom_6.bin")); err != nil {
		t.Fatal(err)
	}
	if st := run(e.runner()); st.Built != 1 {
		t.Fatalf("after a file was deleted: %+v", st)
	}

	// a slot md5 that doesn't match: nothing is written
	if err := os.RemoveAll(filepath.Join(e.card, "Assets/t3/common/t3")); err != nil {
		t.Fatal(err)
	}
	e.write(t, "Assets/t3/core/T3.json", inst(strings.Repeat("0", 32)))
	st = run(e.runner())
	if st.Built != 0 || len(st.Failed) != 1 || !strings.Contains(st.Failed[0], "rom_1.bin: built file md5") {
		t.Fatalf("%+v", st)
	}
	if _, err := os.Stat(filepath.Join(e.card, "Assets/t3/common/t3")); err == nil {
		t.Error("files were written for a game that failed")
	}
}

func TestOnlyMissingSlotFilesAreWritten(t *testing.T) {
	e := setup(t)
	e.write(t, "Assets/x/core/G.mra", `<misterromdescription><setname>g</setname>
		<rom index="0" slot="1"><part>01 02</part></rom>
		<rom index="1" slot="2"><part>03 04</part></rom>
	</misterromdescription>`)
	e.write(t, "Assets/x/core/G.json", `{"instance":{"data_slots":[{"id":1,"filename":"g/a.bin"},{"id":2,"filename":"g/b.bin"}]}}`)
	// another tool's copy of a.bin, which the plugin must leave alone
	e.write(t, "Assets/x/common/g/a.bin", "theirs")

	st := run(e.runner())
	if st.Built != 1 || len(st.Failed) != 0 {
		t.Fatalf("%+v\n%s", st, strings.Join(e.logs, "\n"))
	}
	if got, _ := os.ReadFile(filepath.Join(e.card, "Assets/x/common/g/a.bin")); string(got) != "theirs" {
		t.Errorf("a.bin was replaced: %q", got)
	}
	if got, _ := os.ReadFile(filepath.Join(e.card, "Assets/x/common/g/b.bin")); !bytes.Equal(got, []byte{3, 4}) {
		t.Errorf("b.bin: %q", got)
	}
	if st := run(e.runner()); st.UpToDate != 1 || st.Built != 0 {
		t.Fatalf("second run: %+v", st)
	}
}
