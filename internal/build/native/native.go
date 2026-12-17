// Package native is the plugin's own ROM assembler. It implements
// build.Builder and builds ROMs the way MiSTer's MRA loader does.
//
// The md5 it reports is MiSTer's, which is what MRA md5 attributes hold: the
// md5 of every part's bytes in document order as they are fed in, before
// interleaving and patches.
//
// Behaviour worth knowing:
//   - a part that can't be found is an error, never a shorter ROM;
//   - a part's own zip attribute is honoured;
//   - when an MRA has several <rom index="0">, later ones are tried if the
//     first one's md5 doesn't match, as MiSTer does;
//   - a group part with an offset but no length uses the data after the
//     offset;
//   - inside a group, parts with the same map share a byte lane and are
//     concatenated in document order, and a part's repeat counts copies, as
//     in MiSTer.
package native

import (
	"bytes"
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"hash"
	"sort"

	"github.com/mattpannella/pocket-plugin-rom-builder/internal/build"
	"github.com/mattpannella/pocket-plugin-rom-builder/internal/mra"
)

// Builder is the native assembler. Warn, when set, receives non-fatal notes
// (missing optional data, odd sizes and the like).
type Builder struct {
	Warn func(string)
}

var _ build.Builder = Builder{}

func (b Builder) warn(format string, args ...any) {
	if b.Warn != nil {
		b.Warn(fmt.Sprintf(format, args...))
	}
}

// ROMName is the output name Pocket cores use: the set name (or the MRA's file name),
// shortened and cleaned DOS-style, plus ".rom".
func (Builder) ROMName(m *mra.MRA, mraPath string) string {
	base := m.SetName
	if base == "" {
		base = mra.BaseName(mraPath)
	}
	return DOSCleanBasename(base) + ".rom"
}

// DOSCleanBasename makes the 8-character names Pocket cores' instance JSONs
// use: names longer than 8 bytes keep their first 5 and last 3 bytes, then
// the first occurrence of each character DOS dislikes is replaced with '_'
// (only the first occurrence, to match existing cores).
func DOSCleanBasename(name string) string {
	b := []byte(name)
	if len(b) > 8 {
		b = append(append([]byte{}, b[:5]...), b[len(b)-3:]...)
	}
	for _, c := range []byte(" /\\()[]{}.!@%^*~<>|:?'\"") {
		for i := range b {
			if b[i] == c {
				b[i] = '_'
				break
			}
		}
	}
	return string(b)
}

// Build assembles the ROM an MRA describes.
func (b Builder) Build(mraXML []byte, mraPath string, src build.Source) (build.Result, error) {
	m, err := mra.Parse(mraXML)
	if err != nil {
		return build.Result{}, err
	}
	var first *build.Result
	var firstErr error
	for n, i := range recipeOrder(m.ROMs, src) {
		rom := m.ROMs[i]
		// Only an MRA with a recipe per kind of set has its typed recipes
		// fetch from archives of their kind first. A lone recipe marked
		// "merged" still builds from a non-merged set (the zips it names hold
		// the same files), and the first archive is the better source.
		s := src
		if sk, ok := src.(build.SetKinds); ok && len(rom.Types) > 0 && len(m.ROMs) > 1 {
			s = sk.ForTypes(rom.Types)
		}
		res, err := b.assemble(rom, s)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		res.Recipe = i
		if rom.MD5 == "" || res.MD5 == rom.MD5 {
			if n > 0 {
				b.warn("using alternative recipe #%d (an earlier one failed or its md5 didn't match)", i+1)
			}
			return res, nil
		}
		if first == nil {
			first = &res
		}
	}
	if first != nil {
		return *first, nil // md5 mismatch: the caller decides what to do
	}
	return build.Result{}, firstErr
}

func (b Builder) assemble(rom mra.ROM, src build.Source) (build.Result, error) {
	var out []byte
	h := md5.New()
	for _, it := range rom.Items {
		var err error
		if it.IsGroup {
			out, err = b.writeGroup(out, h, it, src)
		} else {
			out, err = b.writePart(out, h, it, src)
		}
		if err != nil {
			return build.Result{}, err
		}
	}
	res := build.Result{MD5: hex.EncodeToString(h.Sum(nil))}
	// patches go on top of the assembled data, after the md5 (as MiSTer does);
	// writing past the end grows the ROM, zero-filling any gap
	for _, p := range rom.Patches {
		if end := int(p.Offset) + len(p.Data); end > len(out) {
			out = append(out, make([]byte, end-len(out))...)
		}
		copy(out[p.Offset:], p.Data)
	}
	res.ROM = out
	return res, nil
}

// partData returns a part's bytes: the file it names, else its embedded data.
// nil, nil means an empty part (nothing to write).
func partData(it mra.Item, src build.Source) ([]byte, error) {
	if it.Ref.External() {
		data, err := src.Fetch(it.Ref)
		if err == nil {
			return data, nil
		}
		if it.Data != nil {
			return it.Data, nil
		}
		return nil, err
	}
	return it.Data, nil
}

func (b Builder) writePart(out []byte, h hash.Hash, it mra.Item, src build.Source) ([]byte, error) {
	data, err := partData(it, src)
	if err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return out, nil
	}
	if int(it.Offset) >= len(data) {
		b.warn("part %s: offset %d is past its size (%d); part skipped", it.Ref.Name, it.Offset, len(data))
		return out, nil
	}
	length := len(data) - int(it.Offset)
	if it.Length != 0 && int(it.Length) < length {
		length = int(it.Length)
	}
	chunk := data[it.Offset : int(it.Offset)+length]
	for range max(1, int(it.Repeat)) {
		out = append(out, chunk...)
		h.Write(chunk)
	}
	return out, nil
}

func (b Builder) writeGroup(out []byte, h hash.Hash, g mra.Item, src build.Source) ([]byte, error) {
	if !g.Interleaved {
		return nil, fmt.Errorf("non-interleaved groups are not supported")
	}
	if len(g.Children) == 0 {
		b.warn("empty group skipped")
		return out, nil
	}
	// children are fed (and hashed) in document order; each map index is a
	// lane, and parts sharing a lane follow each other in it
	children := append([]mra.Item(nil), g.Children...)
	fed := make([][]byte, len(children))
	for i, c := range children {
		d, err := partData(c, src)
		if err != nil {
			return nil, err
		}
		if int(c.Offset)+int(c.Length) > len(d) {
			return nil, fmt.Errorf("interleaved part %s: offset+length (%d+%d) exceeds its size (%d)", c.Ref.Name, c.Offset, c.Length, len(d))
		}
		d = d[c.Offset:]
		if c.Length != 0 {
			d = d[:c.Length]
		}
		if c.Repeat > 1 {
			d = bytes.Repeat(d, int(c.Repeat))
		}
		fed[i] = d
	}
	order := make([]int, len(children))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(x, y int) bool { return children[order[x]].MapIndex < children[order[y]].MapIndex })

	var data [][]byte
	var patterns [][]int
	for k, i := range order {
		c, d := children[i], fed[i]
		p := c.Pattern
		if len(p) == 0 {
			p = []int{0}
		}
		for _, off := range p {
			if off < 0 || off >= len(p) {
				return nil, fmt.Errorf("interleaved part %s: invalid pattern/map", c.Ref.Name)
			}
		}
		if k > 0 && c.MapIndex == children[order[k-1]].MapIndex {
			last := len(data) - 1
			if !equalInts(patterns[last], p) {
				return nil, fmt.Errorf("interleaved parts sharing a lane have different maps")
			}
			data[last] = append(data[last], d...)
			continue
		}
		data = append(data, append([]byte(nil), d...))
		patterns = append(patterns, p)
	}

	values := len(data[0]) / len(patterns[0])
	bytesPerValue := 0
	for i := range data {
		if n := len(data[i]) / len(patterns[i]); n != values {
			return nil, fmt.Errorf("interleaved part size mismatch (%d vs. %d values)", values, n)
		}
		bytesPerValue += len(patterns[i])
	}
	if bytesPerValue != g.Width/8 {
		return nil, fmt.Errorf("interleave output width %d doesn't match its parts' patterns (%d bytes)", g.Width, bytesPerValue)
	}

	buf := make([]byte, 0, values*bytesPerValue)
	for v := 0; v < values; v++ {
		for j, p := range patterns {
			base := v * len(p)
			for _, off := range p {
				buf = append(buf, data[j][base+off])
			}
		}
	}
	for range max(1, g.GroupRepeat) {
		out = append(out, buf...)
		for _, d := range fed {
			h.Write(d)
		}
	}
	return out, nil
}

func equalInts(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// recipeOrder ranks the <rom index="0"> recipes. A recipe with a type
// attribute ranks by the first archive of a matching kind (a "nonmerged"
// recipe comes first when the first archive is non-merged); a recipe without
// one suits any archive. Ties keep document order.
func recipeOrder(roms []mra.ROM, src build.Source) []int {
	order := make([]int, len(roms))
	for i := range order {
		order[i] = i
	}
	sk, ok := src.(build.SetKinds)
	if !ok || len(roms) < 2 {
		return order
	}
	kinds := sk.Kinds()
	rank := func(r mra.ROM) int {
		if len(r.Types) == 0 {
			return 0
		}
		for k, kind := range kinds {
			for _, t := range r.Types {
				if kind == t {
					return k
				}
			}
		}
		return len(kinds)
	}
	sort.SliceStable(order, func(x, y int) bool { return rank(roms[order[x]]) < rank(roms[order[y]]) })
	return order
}
