package mra

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func load(t *testing.T, name string) *MRA {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	m, err := Parse(data)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return m
}

func TestRealMRAs(t *testing.T) {
	cases := []struct {
		file, set, md5 string
		minParts       int
		zips           string
	}{
		{"Donkey Kong (US, Set 1).mra", "dkong", "d94da1763113e1716f141de5e6dca8b5", 10, "dkong.zip"},
		{"Ms. Pac-Man.mra", "mspacman", "6c75da1e5c32807fdff6eeb9f5a75ae3", 5, "mspacman.zip"},
		{"Galaga (Namco).mra", "galagao", "41f6ab9f65c1fa9a8349362de0642a00", 5, "galaga.zip|galagao.zip|namco51.zip|namco54.zip"},
		{"Gauntlet (rev 14).mra", "gauntlet", "", 10, ""},
	}
	for _, c := range cases {
		t.Run(c.file, func(t *testing.T) {
			m := load(t, c.file)
			if m.SetName != c.set {
				t.Errorf("setname %q", m.SetName)
			}
			if c.md5 != "" && m.ROMs[0].MD5 != c.md5 {
				t.Errorf("md5 %q", m.ROMs[0].MD5)
			}
			needs := m.Needs()
			if len(needs) < c.minParts {
				t.Errorf("only %d parts", len(needs))
			}
			for _, p := range needs {
				if p.Name == "" || len(p.Zips) == 0 || !p.HasCRC {
					t.Errorf("incomplete part %+v", p)
				}
			}
			if c.zips != "" && strings.Join(needs[0].Zips, "|") != c.zips {
				t.Errorf("zips %v", needs[0].Zips)
			}
		})
	}
}

func TestInterleavePartsAreIncluded(t *testing.T) {
	m := load(t, "Gauntlet (rev 14).mra")
	data, err := os.ReadFile(filepath.Join("testdata", "Gauntlet (rev 14).mra"))
	if err != nil {
		t.Fatal(err)
	}
	// every named part in rom index 0 must be listed, including those inside <interleave>
	if got, min := len(m.ROMs[0].Parts()), strings.Count(string(data), "<interleave"); got <= min {
		t.Fatalf("expected parts from interleaves, got %d", got)
	}
}

func TestSyntheticFeatures(t *testing.T) {
	const doc = `<?xml version="1.0" encoding="ISO-8859-1"?>
<misterromdescription>
  <name>Caf` + "\xe9" + ` Test</name>
  <setname>clone</setname>
  <rom index="1"><part>00</part></rom>
  <rom index="0" zip="clone.zip | parent.zip" md5="NONE">
    <part crc="0xDEADBEEF" name="a.bin" offset="0x10" length="020" repeat="2"/>
    <part repeat="16">FF</part>
    <interleave output="16">
      <part crc="00000001" name="hi.bin" map="10"/>
      <part crc="00000002" name="lo.bin" zip="other.zip" map="01"/>
    </interleave>
    <part crc="deadbeef" name="a.bin" size="4"/>
    <part crc="0" name="named.bin">AA BB</part>
    <part crc="cafef00d">0102</part>
    <patch offset="0x10">00 01</patch>
  </rom>
  <rom index="0" zip="clone.zip" md5="ABCDEF"><part name="b.bin"/></rom>
</misterromdescription>`
	m, err := Parse([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	if m.Name != "Café Test" || m.SetName != "clone" {
		t.Errorf("name %q set %q", m.Name, m.SetName)
	}
	if len(m.ROMs) != 2 || m.ROMs[0].MD5 != "" || strings.Join(m.AcceptedMD5s(), ",") != "abcdef" {
		t.Errorf("roms %d md5 %q accepted %v", len(m.ROMs), m.ROMs[0].MD5, m.AcceptedMD5s())
	}
	items := m.ROMs[0].Items
	if len(items) != 6 {
		t.Fatalf("items: %d", len(items))
	}
	if a := items[0]; a.Offset != 16 || a.Length != 16 || a.Repeat != 2 { // 020 is octal
		t.Errorf("offset/length/repeat: %+v", a)
	}
	if f := items[1]; f.Ref.IsExternal() || string(f.Data) != "\xff" || f.Repeat != 16 {
		t.Errorf("embedded: %+v", f)
	}
	g := items[2]
	if !g.IsGroup || g.Width != 16 || len(g.Children) != 2 {
		t.Fatalf("group: %+v", g)
	}
	// document order is kept; the lane comes from the map
	if c := g.Children; c[0].Ref.Name != "hi.bin" || c[0].MapIndex != 1 || c[1].Ref.Name != "lo.bin" || c[1].MapIndex != 0 {
		t.Errorf("group children: %+v", c)
	}
	if items[3].Length != 4 {
		t.Errorf("size= is length: %+v", items[3])
	}
	if n := items[4]; n.Ref.HasCRC || n.Data != nil {
		t.Errorf("crc 0 is no crc, and data next to a name is dropped: %+v", n)
	}
	if c := items[5]; !c.Ref.HasCRC || string(c.Data) != "\x01\x02" {
		t.Errorf("crc-only part keeps its data fallback: %+v", c)
	}
	if p := m.ROMs[0].Patches; len(p) != 1 || p[0].Offset != 16 || string(p[0].Data) != "\x00\x01" {
		t.Errorf("patches: %+v", p)
	}
	got := []string{}
	for _, p := range m.Needs() {
		got = append(got, p.String())
	}
	want := []string{
		"clone.zip|parent.zip:a.bin (crc deadbeef)",
		"clone.zip|parent.zip:hi.bin (crc 00000001)",
		"other.zip:lo.bin (crc 00000002)",
		"clone.zip|parent.zip:named.bin",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("needs:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestPatternFromMap(t *testing.T) {
	for _, c := range []struct {
		m       string
		pattern []int
		index   int
	}{
		{"0001", []int{0}, 0},
		{"0010", []int{0}, 1},
		{"1000", []int{0}, 3},
		{"21", []int{0, 1}, 0},
		{"12", []int{1, 0}, 0},
		{"0021", []int{0, 1}, 0},
		{"2100", []int{0, 1}, 2},
	} {
		p, idx := patternFromMap(c.m)
		if fmt.Sprint(p) != fmt.Sprint(c.pattern) || idx != c.index {
			t.Errorf("map %s: pattern %v index %d, want %v %d", c.m, p, idx, c.pattern, c.index)
		}
	}
}

func TestCNumbers(t *testing.T) {
	for _, c := range []struct {
		s    string
		base int
		want uint32
	}{
		{"1024", 0, 1024}, {"0x400", 0, 1024}, {"0X400", 0, 1024}, {"0400", 0, 256},
		{" 12abc", 0, 12}, {"", 0, 0}, {"zz", 0, 0}, {"0x", 0, 0}, {"08", 0, 0},
		{"deadbeef", 16, 0xdeadbeef}, {"0xDEADBEEF", 16, 0xdeadbeef}, {"1ffffffff", 16, 0xffffffff},
	} {
		if got := strtoul(c.s, c.base); got != c.want {
			t.Errorf("strtoul(%q, %d) = %#x, want %#x", c.s, c.base, got, c.want)
		}
	}
	if atoi("32bits") != 32 || atoi("x") != 0 || atoi(" -1") != -1 {
		t.Error("atoi")
	}
	if atoi("99999999999999999999999") != maxAtoi || atoi("-99999999999999999999999") != -maxAtoi {
		t.Error("atoi must saturate, not wrap")
	}
}

func TestParseHex(t *testing.T) {
	for in, want := range map[string]string{
		"00 01 FF":      "\x00\x01\xff",
		"0001ff":        "\x00\x01\xff",
		"\n  aB\tC  \n": "\xab\x0c",
		"F 0":           "\x0f\x00",
		"":              "",
	} {
		if got := string(parseHex(in)); got != want {
			t.Errorf("parseHex(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestBaseName(t *testing.T) {
	if got := BaseName("pocket/Assets/x/common/Ms. Pac-Man.mra"); got != "Ms. Pac-Man" {
		t.Error(got)
	}
}

func TestErrors(t *testing.T) {
	for _, doc := range []string{
		`not xml`,
		`<misterromdescription><rom index="1"/></misterromdescription>`,
		`<misterromdescription><rom index="0"><part name="x.bin"/></rom></misterromdescription>`,
		`<notanmra><rom index="0" zip="a.zip"><part name="x"/></rom></notanmra>`,
		`<misterromdescription><rom index="0" zip="a.zip"><interleave><interleave/></interleave></rom></misterromdescription>`,
	} {
		if _, err := Parse([]byte(doc)); err == nil {
			t.Errorf("expected an error for %q", doc)
		}
	}
}

func TestSetKindsAndTypes(t *testing.T) {
	for in, want := range map[string]string{
		"merged": "merged", "nonmerged": "nonmerged", "non-merged": "nonmerged", "Split": "split",
		"mame-0.260-roms-non-merged": "nonmerged", "MAME_0.224_ROMs_merged": "merged",
		"mame-0.260-roms-split_202310": "split", "mame251": "",
	} {
		if got := NormalizeSetKind(in); got != want {
			t.Errorf("NormalizeSetKind(%q) = %q, want %q", in, got, want)
		}
	}
	m, err := Parse([]byte(`<misterromdescription><rom index="0" zip="a.zip" type="merged|nonmerged|bogus"><part name="x"/></rom></misterromdescription>`))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(m.ROMs[0].Types, "|"); got != "merged|nonmerged" {
		t.Errorf("types %q", got)
	}
}

func addSeeds(f *testing.F) {
	f.Helper()
	files, err := filepath.Glob(filepath.Join("testdata", "*.mra"))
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
	f.Add([]byte(`<misterromdescription><rom index="0" zip="a.zip|b.zip" md5="none"><part name="x" crc="0x1" offset="010" length="0x10" repeat="2"/><patch offset="4">01 2</patch></rom></misterromdescription>`))
	f.Add([]byte(`<misterromdescription><rom index="0" zip="a.zip"><interleave output="16"><part name="a" map="01"/><part name="b" map="10"/></interleave></rom></misterromdescription>`))
}

func FuzzParse(f *testing.F) {
	addSeeds(f)
	f.Fuzz(func(t *testing.T, data []byte) {
		m, err := Parse(data)
		if err != nil {
			return
		}
		if len(m.ROMs) == 0 {
			t.Fatal("parsed an MRA with no recipe")
		}
		m.Needs()
		m.AcceptedMD5s()
		for _, r := range m.ROMs {
			r.Parts()
		}
	})
}

func TestAsmMD5(t *testing.T) {
	m, err := Parse([]byte(`<misterromdescription>
		<rom index="0" zip="a.zip" md5="None" asm_md5="9A13 "><part name="a"/></rom>
		<rom index="0" zip="a.zip" asm_md5="NONE"><part name="a"/></rom>
	</misterromdescription>`))
	if err != nil {
		t.Fatal(err)
	}
	if m.ROMs[0].AsmMD5 != "9a13" || m.ROMs[1].AsmMD5 != "" || len(m.AcceptedMD5s()) != 0 {
		t.Errorf("asm_md5 %q %q, accepted %v", m.ROMs[0].AsmMD5, m.ROMs[1].AsmMD5, m.AcceptedMD5s())
	}
}

func TestSlotOutputs(t *testing.T) {
	m, err := Parse([]byte(`<misterromdescription><setname>t3</setname>
		<rom index="0" zip="t3.zip" slot="1" md5="AA"><part name="p0"/></rom>
		<rom index="1" slot="2"><part>14 00 00 00</part></rom>
		<rom index="0" zip="t3.zip" slot="1" asm_md5="BB"><part name="p0b"/></rom>
		<rom index="3" zip="t3.zip" slot=" 5 "><part name="g"/></rom>
		<rom index="0" zip="t3.zip" slot="0x1"><part name="p0c"/></rom>
		<rom index="2" zip="t3.zip"><part name="ignored"/></rom>
	</misterromdescription>`))
	if err != nil {
		t.Fatal(err)
	}
	if len(m.ROMs) != 0 || len(m.Outputs) != 3 {
		t.Fatalf("roms %d outputs %+v", len(m.ROMs), m.Outputs)
	}
	if o := m.Outputs[0]; o.Slot != "1" || len(o.ROMs) != 3 || o.ROMs[1].AsmMD5 != "bb" {
		t.Errorf("slot 1: %+v", o)
	}
	if m.Outputs[1].Slot != "2" || m.Outputs[2].Slot != "5" {
		t.Errorf("slots %q %q", m.Outputs[1].Slot, m.Outputs[2].Slot)
	}
	sub := m.ForOutput(m.Outputs[0])
	if sub.SetName != "t3" || len(sub.ROMs) != 3 || sub.Outputs != nil || strings.Join(sub.AcceptedMD5s(), ",") != "aa" {
		t.Errorf("ForOutput: %+v", sub)
	}
	var names []string
	for _, p := range m.Needs() {
		names = append(names, p.Name)
	}
	if strings.Join(names, ",") != "p0,g" {
		t.Errorf("needs %v, want the first recipe of each output", names)
	}
}

func TestNormalizeSlot(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"1", "1"}, {` "1" `, "1"}, {"01", "1"}, {"010", "10"}, {"0x1F", "31"}, {"abc", "abc"}, {"", ""},
	} {
		if got := NormalizeSlot(c.in); got != c.want {
			t.Errorf("NormalizeSlot(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}
