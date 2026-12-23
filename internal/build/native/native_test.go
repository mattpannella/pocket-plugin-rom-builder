package native

import (
	"bytes"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mattpannella/pocket-plugin-rom-builder/internal/build"
	"github.com/mattpannella/pocket-plugin-rom-builder/internal/mra"
)

// files is a Source: zip name → file name → bytes, looked up CRC first.
type files map[string]map[string][]byte

func (f files) Fetch(p mra.Part) ([]byte, error) {
	for _, z := range p.Zips {
		for _, data := range f[z] {
			if p.HasCRC && crc32.ChecksumIEEE(data) == p.CRC {
				return data, nil
			}
		}
	}
	for _, z := range p.Zips {
		if data, ok := f[z][p.Name]; ok {
			return data, nil
		}
	}
	return nil, fmt.Errorf("%s: %w", p, build.ErrNotFound)
}

func crc(s string) string { return fmt.Sprintf("%08x", crc32.ChecksumIEEE([]byte(s))) }

func md5hex(b []byte) string {
	s := md5.Sum(b)
	return hex.EncodeToString(s[:])
}

func mustParse[T string | []byte](t *testing.T, doc T) *mra.MRA {
	t.Helper()
	m, err := mra.Parse([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func assemble(t *testing.T, rom string, src files) ([]byte, string) {
	t.Helper()
	doc := `<misterromdescription><setname>t</setname>` + rom + `</misterromdescription>`
	res, err := Builder{}.Build(mustParse(t, doc), src)
	if err != nil {
		t.Fatalf("%s: %v", rom, err)
	}
	return res.ROM, res.MD5
}

func TestParts(t *testing.T) {
	src := files{"g.zip": {"a.bin": []byte("0123456789"), "b.bin": []byte("xy")}}
	for _, c := range []struct{ rom, want string }{
		{`<part name="a.bin"/>`, "0123456789"},
		{`<part name="a.bin" offset="2" length="3"/>`, "234"},
		{`<part name="a.bin" offset="8" length="100"/>`, "89"},         // length clipped to the data
		{`<part name="a.bin" offset="0x8"/>`, "89"},                    // hex offset
		{`<part name="a.bin" offset="010"/>`, "89"},                    // octal offset, like strtoul
		{`<part name="b.bin" repeat="3"/>`, "xyxyxy"},                  // repeat is a count of copies
		{`<part name="a.bin" offset="12"/><part name="b.bin"/>`, "xy"}, // offset past the end: skipped
		{`<part>41 42</part><part repeat="3">2e</part>`, "AB..."},      // embedded data
		{`<part crc="` + crc("xy") + `" name="wrong.bin"/>`, "xy"},     // crc wins over name
		{`<part crc="12345678">5a</part>`, "Z"},                        // crc not found: embedded fallback
		{`<part></part>`, ""},                                          // empty part writes nothing
	} {
		t.Run(c.rom, func(t *testing.T) {
			got, _ := assemble(t, `<rom index="0" zip="g.zip">`+c.rom+`</rom>`, src)
			if string(got) != c.want {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
}

func TestInterleave(t *testing.T) {
	src := files{"g.zip": {
		"hi.bin": []byte("ABCD"), "lo.bin": []byte("abcd"),
		"w.bin": []byte("0123"),
		"p0":    []byte("00"), "p1": []byte("11"), "p2": []byte("22"), "p3": []byte("33"),
	}}
	for _, c := range []struct{ rom, want string }{
		// children are ordered by map index; each map digit d reads byte d-1
		{`<interleave output="16"><part name="hi.bin" map="10"/><part name="lo.bin" map="01"/></interleave>`, "aAbBcCdD"},
		{`<interleave output="16"><part name="lo.bin" map="01"/><part name="hi.bin" map="10"/></interleave>`, "aAbBcCdD"},
		// no map: document order, one byte each
		{`<interleave output="16"><part name="hi.bin"/><part name="lo.bin"/></interleave>`, "AaBbCcDd"},
		// one part, 16-bit: map 21 keeps byte order, map 12 swaps
		{`<interleave output="16"><part name="w.bin" map="21"/></interleave>`, "0123"},
		{`<interleave output="16"><part name="w.bin" map="12"/></interleave>`, "1032"},
		// explicit pattern attribute
		{`<group width="16"><part name="w.bin" pattern="10"/></group>`, "1032"},
		// 32-bit, four byte lanes
		{`<interleave output="32"><part name="p3" map="1000"/><part name="p1" map="0010"/><part name="p0" map="0001"/><part name="p2" map="0100"/></interleave>`, "01230123"},
		// parts with the same map share a lane, concatenated; repeat counts copies (MiSTer)
		{`<interleave output="16"><part name="lo.bin" map="01"/><part repeat="2" map="01">7a</part><part name="hi.bin" map="10" length="3"/><part map="10" repeat="3">5a</part></interleave>`, "aAbBcCdZzZzZ"},
		// offset/length on children, and a repeated group
		{`<interleave output="16" repeat="2"><part name="hi.bin" offset="2"/><part name="lo.bin" length="2"/></interleave>`, "CaDbCaDb"},
	} {
		t.Run(c.rom, func(t *testing.T) {
			got, _ := assemble(t, `<rom index="0" zip="g.zip">`+c.rom+`</rom>`, src)
			if string(got) != c.want {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
}

func TestInterleaveErrors(t *testing.T) {
	src := files{"g.zip": {"a": []byte("abcd"), "b": []byte("ab")}}
	for _, rom := range []string{
		`<interleave output="16"><part name="a"/><part name="b"/></interleave>`,                       // size mismatch
		`<interleave output="32"><part name="a"/><part name="a"/></interleave>`,                       // width ≠ patterns
		`<interleave output="16"><part name="a" offset="3" length="2"/><part name="a"/></interleave>`, // past the end
		`<interleave output="16"><part name="a" pattern="02"/></interleave>`,                          // pattern offset ≥ length
		`<group width="8" interleaved="0"><part name="a"/></group>`,                                   // not interleaved
		`<interleave output="16"><part name="missing"/><part name="a"/></interleave>`,
		`<part name="missing.bin"/>`,
	} {
		t.Run(rom, func(t *testing.T) {
			doc := `<misterromdescription><rom index="0" zip="g.zip">` + rom + `</rom></misterromdescription>`
			if _, err := (Builder{}).Build(mustParse(t, doc), src); err == nil {
				t.Error("expected an error")
			}
		})
	}
}

func TestSizeCap(t *testing.T) {
	src := files{"g.zip": {"a": []byte("ab")}}
	for _, rom := range []string{
		`<part repeat="-1">00</part>`,
		`<part name="a" repeat="0xFFFFFFFF"/>`,
		`<part>00</part><patch offset="0xFFFFFFF0">01</patch>`,
		`<interleave output="16" repeat="99999999999"><part name="a" map="01"/><part name="a" map="10"/></interleave>`,
		`<interleave output="16"><part name="a" map="01" repeat="0xFFFFFFFF"/><part name="a" map="10"/></interleave>`,
	} {
		t.Run(rom, func(t *testing.T) {
			doc := `<misterromdescription><rom index="0" zip="g.zip">` + rom + `</rom></misterromdescription>`
			if _, err := (Builder{}).Build(mustParse(t, doc), src); !errors.Is(err, errTooBig) {
				t.Errorf("got %v, want the size cap", err)
			}
		})
	}
}

type failing struct{ err error }

func (f failing) Fetch(mra.Part) ([]byte, error) { return nil, f.err }

func TestFallbackDataOnlyForMissingFiles(t *testing.T) {
	doc := []byte(`<misterromdescription><rom index="0" zip="g.zip"><part crc="12345678">5a</part></rom></misterromdescription>`)
	res, err := Builder{}.Build(mustParse(t, doc), failing{fmt.Errorf("x: %w", build.ErrNotFound)})
	if err != nil || string(res.ROM) != "Z" {
		t.Errorf("missing file: %q %v, want the embedded data", res.ROM, err)
	}
	down := errors.New("archive.org returned 503")
	if _, err := (Builder{}).Build(mustParse(t, doc), failing{down}); !errors.Is(err, down) {
		t.Errorf("server error: %v, want it returned rather than the embedded data", err)
	}
}

func TestNetworkErrorStopsRecipes(t *testing.T) {
	doc := []byte(`<misterromdescription>
		<rom index="0" zip="a.zip"><part name="x"/></rom>
		<rom index="0" zip="b.zip"><part name="x"/></rom>
	</misterromdescription>`)
	src := &counting{err: errors.New("connection reset")}
	if _, err := (Builder{}).Build(mustParse(t, doc), src); err == nil || src.n != 1 {
		t.Errorf("err %v after %d fetches, want the error after 1", err, src.n)
	}
}

type counting struct {
	err error
	n   int
}

func (c *counting) Fetch(mra.Part) ([]byte, error) { c.n++; return nil, c.err }

func TestPatchesAndMD5(t *testing.T) {
	src := files{"g.zip": {"a.bin": []byte("AAAA")}}
	rom, sum := assemble(t, `<rom index="0" zip="g.zip"><part name="a.bin"/><patch offset="1">42 43</patch><patch offset="6">44</patch></rom>`, src)
	// patches overwrite, and grow the ROM with zeros when they go past its end
	if string(rom) != "ABCA\x00\x00D" {
		t.Errorf("rom %q", rom)
	}
	// the md5 is of the data before patches, as MiSTer computes it
	if sum != md5hex([]byte("AAAA")) {
		t.Errorf("md5 %s", sum)
	}
}

func TestAsmMD5(t *testing.T) {
	src := files{"g.zip": {"hi": []byte("AB"), "lo": []byte("ab")}}
	recipe := func(asm string) string {
		return `<misterromdescription><rom index="0" zip="g.zip" md5="None" asm_md5="` + asm + `">` +
			`<interleave output="16"><part name="hi" map="10"/><part name="lo" map="01"/></interleave>` +
			`<patch offset="0">ff</patch></rom></misterromdescription>`
	}
	// asm_md5 is taken after interleaving and before patches
	want := md5hex([]byte("aAbB"))
	res, err := Builder{}.Build(mustParse(t, recipe(want)), src)
	if err != nil || res.AsmMD5 != want || string(res.ROM) != "\xffAbB" {
		t.Fatalf("%q %s %v", res.ROM, res.AsmMD5, err)
	}
	_, err = Builder{}.Build(mustParse(t, recipe(strings.Repeat("0", 32))), src)
	var mismatch *build.MD5MismatchError
	if !errors.As(err, &mismatch) || mismatch.Attr != "asm_md5" || mismatch.Got != want {
		t.Fatalf("got %v, want an asm_md5 mismatch", err)
	}
}

func TestInterleaveMD5IsMiSTers(t *testing.T) {
	src := files{"g.zip": {"hi.bin": []byte("ABCD"), "lo.bin": []byte("abcd")}}
	rom, sum := assemble(t, `<rom index="0" zip="g.zip"><part>2e</part><interleave output="16"><part name="hi.bin" map="10"/><part name="lo.bin" map="01"/></interleave></rom>`, src)
	if string(rom) != ".aAbBcCdD" {
		t.Errorf("rom %q", rom)
	}
	// MiSTer hashes parts as they are fed, in document order, before interleaving
	if want := md5hex([]byte(".ABCDabcd")); sum != want {
		t.Errorf("md5 %s, want %s", sum, want)
	}
}

func TestAlternativeRecipes(t *testing.T) {
	src := files{"new.zip": {"a.bin": []byte("new")}}
	good := md5hex([]byte("new"))
	doc := `<misterromdescription>
		<rom index="0" zip="old.zip" md5="` + good + `"><part name="a.bin"/></rom>
		<rom index="0" zip="new.zip" md5="` + good + `"><part name="a.bin"/></rom>
	</misterromdescription>`
	var warned []string
	res, err := Builder{Warn: func(s string) { warned = append(warned, s) }}.Build(mustParse(t, doc), src)
	if err != nil || string(res.ROM) != "new" || len(warned) != 1 {
		t.Fatalf("%q %v %v", res.ROM, err, warned)
	}

	doc = strings.ReplaceAll(doc, good, strings.Repeat("0", 32))
	_, err = Builder{}.Build(mustParse(t, doc), src)
	var mismatch *build.MD5MismatchError
	if !errors.As(err, &mismatch) || string(mismatch.Result.ROM) != "new" || mismatch.Result.MD5 != good {
		t.Fatalf("%v", err)
	}

	doc = `<misterromdescription>
		<rom index="0" zip="new.zip"><part name="a.bin"/></rom>
		<rom index="0" zip="new.zip" md5="` + strings.Repeat("0", 32) + `"><part name="a.bin"/></rom>
	</misterromdescription>`
	if _, err := (Builder{}).Build(mustParse(t, doc), src); !errors.As(err, &mismatch) {
		t.Fatalf("got %v, want a mismatch", err)
	}
}

// kindedFiles is a source whose archives have set kinds, like archive.Chain.
type kindedFiles struct {
	kinds   []string
	src     files
	fetched *[]string // types each fetch was made with
	types   []string
}

func (k kindedFiles) Kinds() []string { return k.kinds }
func (k kindedFiles) ForTypes(types []string) build.Source {
	k.types = types
	return k
}
func (k kindedFiles) Fetch(p mra.Part) ([]byte, error) {
	*k.fetched = append(*k.fetched, strings.Join(k.types, "|"))
	return k.src.Fetch(p)
}

func TestRecipesByType(t *testing.T) {
	src := files{"m.zip": {"a.bin": []byte("merged")}, "n.zip": {"a.bin": []byte("nonmerged")}}
	// no md5s: without types the first recipe would win
	doc := []byte(`<misterromdescription>
		<rom index="0" zip="m.zip" type="merged"><part name="a.bin"/></rom>
		<rom index="0" zip="n.zip" type="nonmerged"><part name="a.bin"/></rom>
	</misterromdescription>`)
	var fetched []string
	nonmergedFirst := kindedFiles{kinds: []string{"nonmerged", "merged"}, src: src, fetched: &fetched}
	res, err := Builder{}.Build(mustParse(t, doc), nonmergedFirst)
	if err != nil || string(res.ROM) != "nonmerged" || res.Recipe != 1 {
		t.Fatalf("%q recipe %d %v", res.ROM, res.Recipe, err)
	}
	if strings.Join(fetched, ",") != "nonmerged" {
		t.Errorf("fetched with types %v", fetched)
	}
	mergedFirst := kindedFiles{kinds: []string{"merged", "nonmerged"}, src: src, fetched: &fetched}
	if res, _ := (Builder{}).Build(mustParse(t, doc), mergedFirst); string(res.ROM) != "merged" || res.Recipe != 0 {
		t.Errorf("merged archive first: %q", res.ROM)
	}
	// a source without kinds keeps document order
	if res, _ := (Builder{}).Build(mustParse(t, doc), src); string(res.ROM) != "merged" {
		t.Errorf("plain source: %q", res.ROM)
	}
	// a lone typed recipe keeps the archives' order
	fetched = nil
	lone := []byte(`<misterromdescription><rom index="0" zip="m.zip" type="merged"><part name="a.bin"/></rom></misterromdescription>`)
	if _, err := (Builder{}).Build(mustParse(t, lone), nonmergedFirst); err != nil || strings.Join(fetched, ",") != "" {
		t.Errorf("lone recipe fetched with types %v (%v)", fetched, err)
	}
	// an untyped recipe suits any archive and keeps its place
	untyped := []byte(`<misterromdescription>
		<rom index="0" zip="m.zip"><part name="a.bin"/></rom>
		<rom index="0" zip="n.zip" type="nonmerged"><part name="a.bin"/></rom>
	</misterromdescription>`)
	if res, _ := (Builder{}).Build(mustParse(t, untyped), nonmergedFirst); string(res.ROM) != "merged" {
		t.Errorf("untyped: %q", res.ROM)
	}
}

// fuzzSource makes up part data; every fifth crc is missing.
type fuzzSource struct{}

func (fuzzSource) Fetch(p mra.Part) ([]byte, error) {
	if p.CRC%5 == 0 {
		return nil, fmt.Errorf("%s: %w", p, build.ErrNotFound)
	}
	return bytes.Repeat([]byte{byte(p.CRC), byte(len(p.Name))}, int(p.CRC%1024)+len(p.Name)), nil
}

func FuzzBuild(f *testing.F) {
	files, err := filepath.Glob(filepath.Join("..", "..", "mra", "testdata", "*.mra"))
	if err != nil {
		f.Fatal(err)
	}
	for _, name := range files {
		data, err := os.ReadFile(name)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(data)
	}
	f.Add([]byte(`<misterromdescription><rom index="0" zip="g.zip"><interleave output="16"><part name="a" crc="1" map="01"/><part name="b" crc="2" map="10"/></interleave><part repeat="3">ff</part><patch offset="9">01</patch></rom></misterromdescription>`))
	f.Fuzz(func(t *testing.T, data []byte) {
		m, err := mra.Parse(data)
		if err != nil {
			return
		}
		res, err := Builder{}.Build(m, fuzzSource{})
		var mismatch *build.MD5MismatchError
		if errors.As(err, &mismatch) {
			res, err = mismatch.Result, nil
		}
		if err == nil && len(res.ROM) > build.MaxROM {
			t.Fatalf("built %d bytes, over the cap", len(res.ROM))
		}
	})
}
