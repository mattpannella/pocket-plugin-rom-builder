//go:build !wasip1

package runner

import (
	"bytes"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mattpannella/pocket-plugin-rom-builder/internal/archive"
	"github.com/mattpannella/pocket-plugin-rom-builder/internal/build"
	"github.com/mattpannella/pocket-plugin-rom-builder/internal/mra"
	"github.com/mattpannella/pocket-plugin-rom-builder/internal/scan"
	"github.com/mattpannella/pocket-plugin-rom-builder/internal/wfs"
)

// fakeHTTP serves zips at the item root (metadata + member fetch only).
type fakeHTTP struct {
	zips     map[string]map[string][]byte
	requests int
}

func (f *fakeHTTP) Get(u string, _ map[string]string) (archive.Response, error) {
	f.requests++
	pu, _ := url.Parse(u)
	if pu.Path == "/metadata/"+archive.DefaultItem {
		var files []map[string]string
		for z := range f.zips {
			files = append(files, map[string]string{"name": z, "size": "1"})
		}
		b, _ := json.Marshal(map[string]any{"files": files})
		return archive.Response{Status: 200, Body: b}, nil
	}
	rest := strings.TrimPrefix(pu.Path, "/download/"+archive.DefaultItem+"/")
	z, member, _ := strings.Cut(rest, "/")
	if data, ok := f.zips[z][member]; ok {
		return archive.Response{Status: 200, Body: data}, nil
	}
	return archive.Response{Status: 404}, nil
}

// concat is a stand-in builder: the ROM is the parts, in order.
type concat struct{}

// An optional trailing <patch> is applied after the md5, as MiSTer does.
func (concat) Build(xml []byte, src build.Source) (build.Result, error) {
	m, err := mra.Parse(xml)
	if err != nil {
		return build.Result{}, err
	}
	var out []byte
	for _, p := range m.ROMs[0].Parts() {
		b, err := src.Fetch(p)
		if err != nil {
			return build.Result{}, err
		}
		out = append(out, b...)
	}
	res := build.Result{MD5: scan.MD5(out)}
	for _, p := range m.ROMs[0].Patches {
		copy(out[p.Offset:], p.Data)
	}
	res.ROM = out
	return res, nil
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
	wfs.Mount("pocket", e.card)
	wfs.Mount("host", e.host)
	t.Cleanup(func() { wfs.Unmount("pocket"); wfs.Unmount("host") })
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
		Cfg:     Config{Card: "pocket", CacheRoot: "host/cache", Record: "pocket/Plugins/rom-builder/built.json"},
		HTTP:    e.http,
		Builder: concat{},
		Log:     func(s string) { e.logs = append(e.logs, s) },
	}
}

// game adds a zip with parts to the fake archive and an MRA for it to the card.
func (e *env) game(t *testing.T, platform, set string, goodMD5 bool) []byte {
	parts := map[string][]byte{"a.bin": []byte(set + "-A"), "b.bin": []byte(set + "-B")}
	e.http.zips[set+".zip"] = parts
	rom := append(append([]byte{}, parts["a.bin"]...), parts["b.bin"]...)
	md5 := scan.MD5(rom)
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
	for !r.Work(st) {
	}
	r.Summary(st, false)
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
	if st.Built != 1 || e.http.requests != 0 {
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

func TestBudgetPausesAndResumes(t *testing.T) {
	e := setup(t)
	for _, s := range []string{"a", "b", "c"} {
		e.game(t, "p", s, true)
	}
	clock := time.Unix(0, 0)
	r := e.runner()
	r.Cfg.Budget = time.Minute
	r.Now = func() time.Time { clock = clock.Add(40 * time.Second); return clock }
	st, _ := r.Scan()
	if r.Work(st) {
		t.Fatal("expected a pause before the queue was empty")
	}
	if st.Remaining() == 0 || st.Built == 0 {
		t.Fatalf("after first slice: %+v", st)
	}
	// the plugin keeps the state as JSON between calls and builds a new Runner
	data, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	var resumed State
	if err := json.Unmarshal(data, &resumed); err != nil {
		t.Fatal(err)
	}
	r = e.runner()
	for !r.Work(&resumed) {
	}
	if resumed.Net.Requests == 0 {
		t.Error("network totals were lost across the pause")
	}
	if resumed.Built != 3 || resumed.Remaining() != 0 {
		t.Fatalf("after resume: %+v", resumed)
	}
}

func TestPatchedROMIsNotRebuiltEveryRun(t *testing.T) {
	e := setup(t)
	parts := map[string][]byte{"a.bin": []byte("AAAA")}
	e.http.zips["p.zip"] = parts
	doc := mraDoc("p", "p.zip", scan.MD5([]byte("AAAA")), parts, []string{"a.bin"})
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
	e.write(t, "Assets/m72/common/zz Air Duel (Japan).mra", mraDoc("airduel", "airduelj.zip", scan.MD5(jp["a.bin"]), jp, []string{"a.bin"}))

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

func TestBudgetCountsFromCallStart(t *testing.T) {
	e := setup(t)
	for _, s := range []string{"a", "b"} {
		e.game(t, "p", s, true)
	}
	start := time.Unix(0, 0)
	later := start.Add(2 * time.Minute) // e.g. scanning a big card took that long
	r := e.runner()
	r.Cfg.Budget = time.Minute
	r.Now = func() time.Time { return later }
	r.Start = start
	st, err := r.Scan()
	if err != nil {
		t.Fatal(err)
	}
	if r.Work(st) || st.Built != 1 {
		t.Fatalf("a call already past its budget should stop after one ROM: %+v", st)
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
