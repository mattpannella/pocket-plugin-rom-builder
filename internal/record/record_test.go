//go:build !wasip1

package record

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mattpannella/pocket-plugin-rom-builder/internal/wfs"
)

const recordFile = "pocket/Plugins/rom-builder/built.json"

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

func load(t *testing.T, file string) *Record {
	t.Helper()
	r, err := Load(file)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestLoad(t *testing.T) {
	card(t, map[string]string{"Plugins/rom-builder/built.json": "{not json"})
	r, err := Load(recordFile)
	if err == nil || !strings.Contains(err.Error(), "not valid JSON") {
		t.Errorf("a corrupt record must be reported, got %v", err)
	}
	if r == nil || r.Built == nil {
		t.Fatal("a corrupt record must still give a usable empty one")
	}
	r.Set("x", nil, nil)

	if r := load(t, "pocket/Plugins/none.json"); len(r.Built) != 0 {
		t.Errorf("a missing record is empty, got %v", r.Built)
	}
	if r := load(t, ""); r.Save() != nil {
		t.Error("an in-memory record saves to nowhere")
	}
}

func TestNeedsBuild(t *testing.T) {
	card(t, map[string]string{"Assets/a/common/x.rom": "rom"})
	target := "pocket/Assets/a/common/x.rom"
	mraV1, mraV2 := []byte("<mra v1/>"), []byte("<mra v2/>")
	empty := load(t, "")

	if empty.NeedsBuild(target, mraV1) {
		t.Error("a ROM the plugin didn't build is left alone")
	}
	if !empty.NeedsBuild("pocket/Assets/a/common/missing.rom", mraV1) {
		t.Error("a missing ROM must be built")
	}

	rec := load(t, recordFile)
	rec.Set(target, mraV1, []byte("rom"))
	if err := rec.Save(); err != nil {
		t.Fatal(err)
	}
	rec = load(t, recordFile)
	if rec.NeedsBuild(target, mraV1) {
		t.Error("the plugin's own build of this MRA is up to date")
	}
	if !rec.NeedsBuild(target, mraV2) {
		t.Error("the plugin's own build of a changed MRA must be rebuilt")
	}
	rec.Set(target, mraV1, []byte("other"))
	if rec.NeedsBuild(target, mraV2) {
		t.Error("a ROM replaced since the plugin built it is left alone")
	}
	rec.Set("pocket/Assets/a/common/gone.rom", mraV1, []byte("rom"))
	if !rec.NeedsBuild("pocket/Assets/a/common/gone.rom", mraV1) {
		t.Error("a deleted ROM the plugin built must be rebuilt")
	}
}

// BenchmarkNeedsBuildUpToDate is the check every run makes for every built
// game whose MRA hasn't changed.
func BenchmarkNeedsBuildUpToDate(b *testing.B) {
	dir := b.TempDir()
	b.Cleanup(wfs.Mount("pocket", dir))
	rom := make([]byte, 32<<20)
	if err := os.WriteFile(filepath.Join(dir, "g.rom"), rom, 0o644); err != nil {
		b.Fatal(err)
	}
	mra := []byte("<misterromdescription/>")
	r := &Record{Built: map[string]Entry{}}
	r.Set("pocket/g.rom", mra, rom)
	for b.Loop() {
		if r.NeedsBuild("pocket/g.rom", mra) {
			b.Fatal("an up-to-date ROM needs building")
		}
	}
}

// BenchmarkSave is the save after each game, with a full jotego set built.
func BenchmarkSave(b *testing.B) {
	dir := b.TempDir()
	b.Cleanup(wfs.Mount("pocket", dir))
	r := &Record{path: recordFile, Built: map[string]Entry{}}
	for i := range 1400 {
		r.Set(fmt.Sprintf("pocket/Assets/jtcps2/common/game%04d.rom", i), []byte{byte(i)}, []byte{byte(i >> 8)})
	}
	n := 0
	for b.Loop() {
		// a real save always holds a newly built game
		n++
		r.Set("pocket/Assets/jtcps2/common/game0000.rom", []byte{byte(n)}, []byte{byte(n >> 8)})
		if err := r.Save(); err != nil {
			b.Fatal(err)
		}
	}
	st, err := os.Stat(filepath.Join(dir, filepath.FromSlash(strings.TrimPrefix(recordFile, "pocket/"))))
	if err != nil {
		b.Fatal(err)
	}
	b.ReportMetric(float64(st.Size()), "file-bytes")
}
