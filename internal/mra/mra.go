// Package mra parses MiSTer ROM Recipes (MRA) into the model the builder uses
// from: the set name, and for every <rom index="0"> its zips, md5, parts,
// interleave groups and patches.
//
// Parsing rules, chosen so existing MRAs build the bytes cores expect:
//   - numbers use C strtoul rules (0x → hex, leading 0 → octal, stop at the
//     first invalid character); crc is always hex;
//   - a part's "length" may also be written "size";
//   - a "map" becomes a byte pattern read right to left plus a lane (map
//     index); group children stay in document order;
//   - a crc of 0 means "no crc";
//   - embedded hex data on a part that also has a name is dropped.
//
// Format: https://mister-devel.github.io/MkDocs_MiSTer/developer/mra/
package mra

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"path"
	"strings"
	"unicode/utf8"
)

// Part is a reference to an external file a ROM is made from.
type Part struct {
	Zips   []string // candidate zips, in lookup order
	Name   string   // file name inside the zip ("" when only the crc is known)
	CRC    uint32
	HasCRC bool
}

// String identifies the part in log messages.
func (p Part) String() string {
	s := strings.Join(p.Zips, "|") + ":" + p.Name
	if p.HasCRC {
		s += fmt.Sprintf(" (crc %08x)", p.CRC)
	}
	return s
}

// External reports whether the part refers to a file (by name or crc).
func (p Part) External() bool { return p.Name != "" || p.HasCRC }

// Item is one entry of a ROM recipe: a part or a group (interleave).
type Item struct {
	IsGroup bool

	// part
	Ref      Part   // file reference (Ref.External() is false for pure data)
	Data     []byte // embedded data, used when there is no file match
	Offset   uint32
	Length   uint32 // 0 = to the end
	Repeat   uint32 // copies written (0 = 1)
	Pattern  []int  // byte offsets read per value inside a group; nil = {0}
	MapIndex int    // byte lane inside a group (from map, else document position)

	// group
	Width       int // bits per value (default 8)
	GroupRepeat int
	Interleaved bool
	Children    []Item
}

// Patch overwrites bytes after the ROM is assembled.
type Patch struct {
	Offset uint32
	Data   []byte
}

// ROM is one <rom index="0"> recipe. Several may exist: later ones are md5 fallbacks.
type ROM struct {
	Zips []string
	// Types are the kinds of MAME set the recipe is written for, from the
	// optional type attribute: "merged", "nonmerged", "split". Empty = any.
	Types   []string
	MD5     string // lower-case hex, "" when absent or "none"
	Items   []Item
	Patches []Patch
}

// MRA is the parsed recipe.
type MRA struct {
	Name        string
	SetName     string
	MameVersion string
	ROMs        []ROM // index 0 only, in document order
}

type node struct {
	XMLName  xml.Name
	Attrs    []xml.Attr `xml:",any,attr"`
	Text     string     `xml:",chardata"`
	Children []node     `xml:",any"`
}

func (n *node) attr(name string) (string, bool) {
	for _, a := range n.Attrs {
		if a.Name.Local == name {
			return a.Value, true
		}
	}
	return "", false
}

// Parse reads an MRA document.
func Parse(data []byte) (*MRA, error) {
	dec := xml.NewDecoder(bytes.NewReader(data))
	dec.Strict = false
	dec.CharsetReader = charsetReader
	var root node
	if err := dec.Decode(&root); err != nil {
		return nil, fmt.Errorf("not a valid MRA: %w", err)
	}
	if root.XMLName.Local != "misterromdescription" {
		return nil, fmt.Errorf("not an MRA (root element is <%s>)", root.XMLName.Local)
	}
	m := &MRA{}
	for i := range root.Children {
		c := &root.Children[i]
		switch c.XMLName.Local {
		case "name":
			m.Name = strings.TrimSpace(c.Text)
		case "setname":
			m.SetName = strings.TrimSpace(c.Text)
		case "mameversion":
			m.MameVersion = strings.TrimSpace(c.Text)
		}
	}
	var walk func(n *node) error
	walk = func(n *node) error {
		for i := range n.Children {
			c := &n.Children[i]
			if c.XMLName.Local != "rom" {
				if err := walk(c); err != nil {
					return err
				}
				continue
			}
			idx, _ := c.attr("index")
			if atoi(idx) != 0 {
				continue
			}
			rom, err := readROM(c)
			if err != nil {
				return err
			}
			m.ROMs = append(m.ROMs, rom)
		}
		return nil
	}
	if err := walk(&root); err != nil {
		return nil, err
	}
	if len(m.ROMs) == 0 {
		return nil, fmt.Errorf("no <rom index=\"0\"> in MRA")
	}
	return m, nil
}

func readROM(n *node) (ROM, error) {
	var rom ROM
	if z, ok := n.attr("zip"); ok {
		rom.Zips = splitZips(z)
	}
	if t, ok := n.attr("type"); ok {
		for _, v := range strings.Split(t, "|") {
			if v = SetKind(v); v != "" {
				rom.Types = append(rom.Types, v)
			}
		}
	}
	if md5, ok := n.attr("md5"); ok {
		if md5 = strings.ToLower(strings.TrimSpace(md5)); md5 != "none" {
			rom.MD5 = md5
		}
	}
	for i := range n.Children {
		c := &n.Children[i]
		switch c.XMLName.Local {
		case "patch":
			p := Patch{}
			if v, ok := c.attr("offset"); ok {
				p.Offset = strtoul(v, 0)
			}
			p.Data = parseHex(c.Text)
			rom.Patches = append(rom.Patches, p)
		case "part", "group", "interleave":
			it, err := readItem(c, len(rom.Items), rom.Zips, false)
			if err != nil {
				return rom, err
			}
			rom.Items = append(rom.Items, it)
		}
	}
	return rom, nil
}

func readItem(n *node, index int, zips []string, inGroup bool) (Item, error) {
	if n.XMLName.Local == "part" {
		return readPart(n, index, zips)
	}
	if inGroup {
		return Item{}, fmt.Errorf("nested <%s> inside a group is not supported", n.XMLName.Local)
	}
	g := Item{IsGroup: true, Width: 8, Interleaved: true}
	for _, a := range n.Attrs {
		switch a.Name.Local {
		case "width", "output":
			g.Width = atoi(a.Value)
		case "repeat":
			g.GroupRepeat = atoi(a.Value)
		case "interleaved":
			g.Interleaved = atoi(a.Value) != 0
		}
	}
	for i := range n.Children {
		c := &n.Children[i]
		switch c.XMLName.Local {
		case "part", "group", "interleave":
			it, err := readItem(c, len(g.Children), zips, true)
			if err != nil {
				return g, err
			}
			g.Children = append(g.Children, it)
		}
	}
	return g, nil
}

func readPart(n *node, index int, zips []string) (Item, error) {
	it := Item{MapIndex: index, Ref: Part{Zips: zips}}
	for _, a := range n.Attrs {
		v := a.Value
		switch a.Name.Local {
		case "crc":
			if c := strtoul(v, 16); c != 0 {
				it.Ref.CRC, it.Ref.HasCRC = c, true
			}
		case "name":
			it.Ref.Name = strings.TrimSpace(v)
		case "zip":
			if z := splitZips(v); len(z) > 0 {
				it.Ref.Zips = z
			}
		case "repeat":
			it.Repeat = strtoul(v, 0)
		case "offset":
			it.Offset = strtoul(v, 0)
		case "length", "size":
			it.Length = strtoul(v, 0)
		case "pattern":
			it.Pattern = parsePattern(v)
		case "map":
			if p, idx := patternFromMap(v); len(p) > 0 {
				it.Pattern, it.MapIndex = p, idx
			}
		}
	}
	if it.Ref.Name == "" {
		if text := strings.TrimSpace(n.Text); text != "" {
			it.Data = parseHex(text)
		}
	}
	if it.Ref.External() && len(it.Ref.Zips) == 0 {
		return it, fmt.Errorf("part %s: no zip given", it.Ref.Name)
	}
	return it, nil
}

// patternFromMap converts a map ("0010", "21", ...) into a pattern: reading
// the map right to left, each non-zero digit d adds byte offset d-1; the map
// index is the position (from the right) of the first non-zero digit.
func patternFromMap(m string) ([]int, int) {
	var out []int
	idx := 0
	found := false
	for i := len(m) - 1; i >= 0; i-- {
		if m[i] != '0' {
			if !found {
				found = true
				idx = len(m) - i - 1
			}
			out = append(out, int(m[i])-'1')
		}
	}
	return out, idx
}

func parsePattern(p string) []int {
	out := make([]int, len(p))
	for i := 0; i < len(p); i++ {
		out[i] = int(p[i]) - '0'
	}
	return out
}

// MD5 is the expected md5 of the primary recipe ("" when the MRA gives none).
func (m *MRA) MD5() string { return m.ROMs[0].MD5 }

// AcceptedMD5s lists every md5 an index-0 recipe accepts.
func (m *MRA) AcceptedMD5s() []string {
	var out []string
	for _, r := range m.ROMs {
		if r.MD5 != "" {
			out = append(out, r.MD5)
		}
	}
	return out
}

// Parts lists the external file references of a recipe, in document order.
func (r ROM) Parts() []Part {
	var out []Part
	var add func(items []Item)
	add = func(items []Item) {
		for _, it := range items {
			if it.IsGroup {
				add(it.Children)
			} else if it.Ref.External() {
				out = append(out, it.Ref)
			}
		}
	}
	add(r.Items)
	return out
}

// Needs lists the distinct external files the primary recipe must fetch.
// Parts that carry embedded data as a fallback are left out: they don't have
// to be found.
func (m *MRA) Needs() []Part {
	seen := map[string]bool{}
	var out []Part
	var add func(items []Item)
	add = func(items []Item) {
		for _, it := range items {
			if it.IsGroup {
				add(it.Children)
				continue
			}
			if !it.Ref.External() || it.Data != nil {
				continue
			}
			if k := it.Ref.String(); !seen[k] {
				seen[k] = true
				out = append(out, it.Ref)
			}
		}
	}
	add(m.ROMs[0].Items)
	return out
}

func splitZips(s string) []string {
	var out []string
	for _, z := range strings.Split(s, "|") {
		if z = strings.TrimSpace(z); z != "" {
			out = append(out, z)
		}
	}
	return out
}

// strtoul parses like C strtoul: optional leading space and sign, then the
// longest valid prefix. base 0 picks hex for 0x, octal for a leading 0.
func strtoul(s string, base int) uint32 {
	s = strings.TrimLeft(s, " \t\r\n\v\f")
	neg := false
	if s != "" && (s[0] == '+' || s[0] == '-') {
		neg = s[0] == '-'
		s = s[1:]
	}
	switch {
	case (base == 0 || base == 16) && len(s) > 2 && s[0] == '0' && (s[1] == 'x' || s[1] == 'X') && digit(s[2]) < 16:
		s, base = s[2:], 16
	case base == 0 && strings.HasPrefix(s, "0"):
		base = 8
	case base == 0:
		base = 10
	}
	var v uint64
	for i := 0; i < len(s); i++ {
		d := digit(s[i])
		if d >= base {
			break
		}
		v = v*uint64(base) + uint64(d)
		if v > 0xffffffff {
			v = 0xffffffff
		}
	}
	if neg {
		return uint32(-int64(v))
	}
	return uint32(v)
}

func digit(c byte) int {
	switch {
	case c >= '0' && c <= '9':
		return int(c - '0')
	case c >= 'a' && c <= 'z':
		return int(c-'a') + 10
	case c >= 'A' && c <= 'Z':
		return int(c-'A') + 10
	}
	return 99
}

// atoi parses like C atoi (decimal prefix, 0 when none).
func atoi(s string) int {
	s = strings.TrimLeft(s, " \t\r\n\v\f")
	neg := false
	if s != "" && (s[0] == '+' || s[0] == '-') {
		neg = s[0] == '-'
		s = s[1:]
	}
	v := 0
	for i := 0; i < len(s) && s[i] >= '0' && s[i] <= '9'; i++ {
		v = v*10 + int(s[i]-'0')
	}
	if neg {
		return -v
	}
	return v
}

// parseHex decodes embedded data: pairs of hex digits form bytes,
// anything else separates them, and a lone digit is a byte of its own.
func parseHex(s string) []byte {
	var out []byte
	hi := -1
	for i := 0; i < len(s); i++ {
		d := digit(s[i])
		if d >= 16 {
			d = -1
		}
		if hi < 0 {
			hi = d
			continue
		}
		if d >= 0 {
			out = append(out, byte(hi<<4|d))
		} else {
			out = append(out, byte(hi))
		}
		hi = -1
	}
	if hi >= 0 {
		out = append(out, byte(hi))
	}
	return out
}

// BaseName is the MRA's file name without folder and extension.
func BaseName(mraPath string) string {
	b := path.Base(strings.ReplaceAll(mraPath, "\\", "/"))
	if i := strings.LastIndex(b, "."); i > 0 {
		b = b[:i]
	}
	return b
}

// charsetReader accepts the non-UTF-8 declarations some MRAs carry.
func charsetReader(charset string, input io.Reader) (io.Reader, error) {
	switch strings.ToLower(charset) {
	case "utf-8", "utf8", "us-ascii", "ascii":
		return input, nil
	case "iso-8859-1", "latin1", "latin-1", "windows-1252", "cp1252":
		data, err := io.ReadAll(input)
		if err != nil {
			return nil, err
		}
		if utf8.Valid(data) {
			return bytes.NewReader(data), nil
		}
		out := make([]rune, len(data))
		for i, b := range data {
			out[i] = rune(b)
		}
		return strings.NewReader(string(out)), nil
	}
	return nil, fmt.Errorf("unsupported charset %q", charset)
}

// SetKind normalises the name of a kind of MAME set ("non-merged", "Merged",
// "MAME 0.260 ROMs (non-merged)"...) to "merged", "nonmerged" or "split", or
// "" when it names none of them.
func SetKind(s string) string {
	s = strings.ToLower(s)
	s = strings.NewReplacer("-", "", "_", "", " ", "", ".", "").Replace(s)
	switch {
	case strings.Contains(s, "nonmerged"):
		return "nonmerged"
	case strings.Contains(s, "split"):
		return "split"
	case strings.Contains(s, "merged"):
		return "merged"
	}
	return ""
}
