// Package mra parses MiSTer ROM Recipes. Parsing rules, chosen so existing
// MRAs build the bytes cores expect:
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
	"errors"
	"fmt"
	"io"
	"path"
	"strconv"
	"strings"
	"unicode/utf8"
)

type Part struct {
	Zips   []string // in lookup order
	Name   string   // "" when only the crc is known
	CRC    uint32
	HasCRC bool
}

func (p Part) String() string {
	s := strings.Join(p.Zips, "|") + ":" + p.Name
	if p.HasCRC {
		s += fmt.Sprintf(" (crc %08x)", p.CRC)
	}
	return s
}

func (p Part) IsExternal() bool { return p.Name != "" || p.HasCRC }

// Item is a part or a group (interleave).
type Item struct {
	IsGroup bool

	// part
	Ref      Part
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

type Patch struct {
	Offset uint32
	Data   []byte
}

// ROM is one <rom index="0"> recipe; later ones are md5 fallbacks.
type ROM struct {
	Zips []string
	// Types are the kinds of MAME set the recipe is written for, from the
	// optional type attribute: "merged", "nonmerged", "split". Empty = any.
	Types []string
	MD5   string // lower-case hex, "" when absent or "none"
	// AsmMD5 is JotEgo's asm_md5: the md5 of the assembled ROM before patches.
	AsmMD5 string
	// Slot is the instance JSON data slot id the recipe's file fills, from
	// the slot attribute. "" = none.
	Slot    string
	Items   []Item
	Patches []Patch
}

type MRA struct {
	Name        string
	SetName     string
	MAMEVersion string
	ROMs        []ROM // index 0 recipes without a slot, in document order
	// Outputs are set when the MRA's <rom> elements name data slots: one per
	// slot, in document order. An MRA with outputs builds them instead of
	// ROMs.
	Outputs []Output
}

type Output struct {
	Slot string
	ROMs []ROM // alternative recipes, in document order
}

// ForOutput is the MRA with only that output's recipes as its ROMs, for a
// builder.
func (m *MRA) ForOutput(o Output) *MRA {
	sub := *m
	sub.ROMs, sub.Outputs = o.ROMs, nil
	return &sub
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
			m.MAMEVersion = strings.TrimSpace(c.Text)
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
			slot, _ := c.attr("slot")
			slot = NormalizeSlot(slot)
			if slot == "" && atoi(idx) != 0 {
				continue
			}
			rom, err := readROM(c)
			if err != nil {
				return err
			}
			rom.Slot = slot
			if slot == "" {
				m.ROMs = append(m.ROMs, rom)
			} else {
				m.addOutput(rom)
			}
		}
		return nil
	}
	if err := walk(&root); err != nil {
		return nil, err
	}
	if len(m.ROMs) == 0 && len(m.Outputs) == 0 {
		return nil, errors.New(`no <rom index="0"> in MRA`)
	}
	return m, nil
}

// NormalizeSlot lets 1, "1", " 01" and "0x1" name the same data slot: ids
// are decimal unless they start with 0x.
func NormalizeSlot(id string) string {
	id = strings.TrimSpace(strings.Trim(strings.TrimSpace(id), `"`))
	digits, base := id, 10
	if len(id) > 2 && (id[:2] == "0x" || id[:2] == "0X") {
		digits, base = id[2:], 16
	}
	if n, err := strconv.ParseUint(digits, base, 32); err == nil {
		return strconv.FormatUint(n, 10)
	}
	return id
}

func (m *MRA) addOutput(rom ROM) {
	for i := range m.Outputs {
		if m.Outputs[i].Slot == rom.Slot {
			m.Outputs[i].ROMs = append(m.Outputs[i].ROMs, rom)
			return
		}
	}
	m.Outputs = append(m.Outputs, Output{Slot: rom.Slot, ROMs: []ROM{rom}})
}

func readROM(n *node) (ROM, error) {
	var rom ROM
	if z, ok := n.attr("zip"); ok {
		rom.Zips = splitZips(z)
	}
	if t, ok := n.attr("type"); ok {
		for _, v := range strings.Split(t, "|") {
			if v = NormalizeSetKind(v); v != "" {
				rom.Types = append(rom.Types, v)
			}
		}
	}
	rom.MD5 = md5Attr(n, "md5")
	rom.AsmMD5 = md5Attr(n, "asm_md5")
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

func md5Attr(n *node, name string) string {
	v, _ := n.attr(name)
	if v = strings.ToLower(strings.TrimSpace(v)); v == "none" {
		return ""
	}
	return v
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
	if it.Ref.IsExternal() && len(it.Ref.Zips) == 0 {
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
	for i := range len(p) {
		out[i] = int(p[i]) - '0'
	}
	return out
}

func (m *MRA) AcceptedMD5s() []string {
	var out []string
	for _, r := range m.ROMs {
		if r.MD5 != "" {
			out = append(out, r.MD5)
		}
	}
	return out
}

func (r ROM) Parts() []Part {
	var out []Part
	var add func(items []Item)
	add = func(items []Item) {
		for _, it := range items {
			if it.IsGroup {
				add(it.Children)
			} else if it.Ref.IsExternal() {
				out = append(out, it.Ref)
			}
		}
	}
	add(r.Items)
	return out
}

// Needs lists the distinct files the primary recipe (of each output) must
// fetch. Parts with
// embedded data as a fallback are left out: they don't have to be found.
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
			if !it.Ref.IsExternal() || it.Data != nil {
				continue
			}
			if k := it.Ref.String(); !seen[k] {
				seen[k] = true
				out = append(out, it.Ref)
			}
		}
	}
	if len(m.Outputs) == 0 {
		add(m.ROMs[0].Items)
	}
	for _, o := range m.Outputs {
		add(o.ROMs[0].Items)
	}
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

// strtoul parses like C strtoul: base 0 picks hex for 0x and octal for a
// leading 0, and parsing stops at the first invalid character.
func strtoul(s string, base int) uint32 {
	s = strings.TrimLeft(s, " \t\r\n\v\f")
	neg := false
	if s != "" && (s[0] == '+' || s[0] == '-') {
		neg = s[0] == '-'
		s = s[1:]
	}
	hasHexPrefix := len(s) > 2 && s[0] == '0' && (s[1] == 'x' || s[1] == 'X') && digit(s[2]) < 16
	switch {
	case (base == 0 || base == 16) && hasHexPrefix:
		s, base = s[2:], 16
	case base == 0 && strings.HasPrefix(s, "0"):
		base = 8
	case base == 0:
		base = 10
	}
	var v uint64
	for i := range len(s) {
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

// maxAtoi is far above any real attribute value; atoi saturates there so a
// crafted value can't wrap around.
const maxAtoi = 1 << 30

// atoi parses like C atoi.
func atoi(s string) int {
	s = strings.TrimLeft(s, " \t\r\n\v\f")
	neg := false
	if s != "" && (s[0] == '+' || s[0] == '-') {
		neg = s[0] == '-'
		s = s[1:]
	}
	v := 0
	for i := 0; i < len(s) && s[i] >= '0' && s[i] <= '9'; i++ {
		v = min(v*10+int(s[i]-'0'), maxAtoi)
	}
	if neg {
		return -v
	}
	return v
}

// parseHex: pairs of hex digits form bytes, anything else separates them, and
// a lone digit is a byte of its own.
func parseHex(s string) []byte {
	var out []byte
	hi := -1
	for i := range len(s) {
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

var setKindSeparators = strings.NewReplacer("-", "", "_", "", " ", "", ".", "")

// NormalizeSetKind maps names like "non-merged" or "MAME 0.260 ROMs
// (non-merged)" to "merged", "nonmerged" or "split", or "" for none.
func NormalizeSetKind(s string) string {
	s = setKindSeparators.Replace(strings.ToLower(s))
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
