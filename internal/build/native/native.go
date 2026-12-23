// Package native builds ROMs the way MiSTer's MRA loader does. The md5 it
// reports is MiSTer's, which is what MRA md5 attributes hold: the md5 of every
// part's bytes in document order as they are fed in, before interleaving and
// patches.
package native

import (
	"bytes"
	"cmp"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"slices"

	"github.com/mattpannella/pocket-plugin-rom-builder/internal/build"
	"github.com/mattpannella/pocket-plugin-rom-builder/internal/mra"
)

var errTooBig = fmt.Errorf("the MRA describes a ROM over %d MiB; no arcade ROM is that big", build.MaxROM>>20)

// fits checks have + size*n against build.MaxROM without overflowing.
func fits(have, size, n int) bool {
	if size == 0 || n == 0 {
		return have <= build.MaxROM
	}
	return have <= build.MaxROM && size <= (build.MaxROM-have)/n
}

type Builder struct {
	Warn func(string) // receives non-fatal notes such as skipped parts
}

var _ build.Builder = Builder{}

func (b Builder) warn(format string, args ...any) {
	if b.Warn != nil {
		b.Warn(fmt.Sprintf(format, args...))
	}
}

func (b Builder) Build(m *mra.MRA, src build.Source) (build.Result, error) {
	if len(m.ROMs) == 0 {
		return build.Result{}, errors.New(`no <rom index="0"> in MRA`)
	}
	accepted := m.AcceptedMD5s()
	var mismatch *build.MD5MismatchError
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
			// only a missing file is worth trying another recipe for; a
			// network failure would just fail again, costing time
			if !errors.Is(err, build.ErrNotFound) {
				return build.Result{}, err
			}
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		res.Recipe = i
		bad := verify(res, accepted, rom.AsmMD5)
		if bad == nil {
			if n > 0 {
				b.warn("using alternative recipe #%d (an earlier one failed or its md5 didn't match)", i+1)
			}
			return res, nil
		}
		if mismatch == nil {
			mismatch = bad
		}
	}
	if mismatch != nil {
		return build.Result{}, mismatch
	}
	return build.Result{}, firstErr
}

func verify(res build.Result, accepted []string, asm string) *build.MD5MismatchError {
	if len(accepted) > 0 && !slices.Contains(accepted, res.MD5) {
		return &build.MD5MismatchError{Result: res, Attr: "md5", Got: res.MD5, Want: accepted}
	}
	if asm != "" && res.AsmMD5 != asm {
		return &build.MD5MismatchError{Result: res, Attr: "asm_md5", Got: res.AsmMD5, Want: []string{asm}}
	}
	return nil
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
	asm := md5.Sum(out)
	res := build.Result{MD5: hex.EncodeToString(h.Sum(nil)), AsmMD5: hex.EncodeToString(asm[:])}
	// patches go on top of the assembled data, after the md5 (as MiSTer does);
	// writing past the end grows the ROM, zero-filling any gap
	for _, p := range rom.Patches {
		end := int(p.Offset) + len(p.Data)
		if !fits(end, 0, 0) {
			return build.Result{}, errTooBig
		}
		if end > len(out) {
			out = append(out, make([]byte, end-len(out))...)
		}
		copy(out[p.Offset:], p.Data)
	}
	res.ROM = out
	return res, nil
}

// partData falls back to a part's embedded data only when its file doesn't
// exist, so a temporary network failure never produces a ROM built from the
// fallback.
func partData(it mra.Item, src build.Source) ([]byte, error) {
	if !it.Ref.IsExternal() {
		return it.Data, nil
	}
	data, err := src.Fetch(it.Ref)
	if err == nil {
		return data, nil
	}
	if it.Data != nil && errors.Is(err, build.ErrNotFound) {
		return it.Data, nil
	}
	return nil, err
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
		b.warn("part %s: offset %d is past its size (%d); part skipped",
			it.Ref.Name, it.Offset, len(data))
		return out, nil
	}
	length := len(data) - int(it.Offset)
	if it.Length != 0 && int(it.Length) < length {
		length = int(it.Length)
	}
	chunk := data[it.Offset : int(it.Offset)+length]
	copies := max(1, int(it.Repeat))
	if !fits(len(out), len(chunk), copies) {
		return nil, errTooBig
	}
	for range copies {
		out = append(out, chunk...)
		h.Write(chunk)
	}
	return out, nil
}

func (b Builder) writeGroup(out []byte, h hash.Hash, g mra.Item, src build.Source) ([]byte, error) {
	if !g.Interleaved {
		return nil, errors.New("non-interleaved groups are not supported")
	}
	if len(g.Children) == 0 {
		b.warn("empty group skipped")
		return out, nil
	}
	// children are fed (and hashed) in document order; each map index is a
	// lane, and parts sharing a lane follow each other in it
	children := g.Children
	fed := make([][]byte, len(children))
	for i, c := range children {
		d, err := partData(c, src)
		if err != nil {
			return nil, err
		}
		if int(c.Offset)+int(c.Length) > len(d) {
			return nil, fmt.Errorf("interleaved part %s: offset+length (%d+%d) exceeds its size (%d)",
				c.Ref.Name, c.Offset, c.Length, len(d))
		}
		d = d[c.Offset:]
		if c.Length != 0 {
			d = d[:c.Length]
		}
		if c.Repeat > 1 {
			if !fits(0, len(d), int(c.Repeat)) {
				return nil, errTooBig
			}
			d = bytes.Repeat(d, int(c.Repeat))
		}
		fed[i] = d
	}
	order := identity(len(children))
	slices.SortStableFunc(order, func(x, y int) int { return cmp.Compare(children[x].MapIndex, children[y].MapIndex) })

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
			if !slices.Equal(patterns[last], p) {
				return nil, errors.New("interleaved parts sharing a lane have different maps")
			}
			data[last] = append(data[last], d...)
			continue
		}
		data = append(data, slices.Clone(d))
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
		return nil, fmt.Errorf("interleave output width %d doesn't match its parts' patterns (%d bytes)",
			g.Width, bytesPerValue)
	}

	buf := make([]byte, 0, values*bytesPerValue)
	for v := range values {
		for j, p := range patterns {
			base := v * len(p)
			for _, off := range p {
				buf = append(buf, data[j][base+off])
			}
		}
	}
	copies := max(1, g.GroupRepeat)
	if !fits(len(out), len(buf), copies) {
		return nil, errTooBig
	}
	for range copies {
		out = append(out, buf...)
		for _, d := range fed {
			h.Write(d)
		}
	}
	return out, nil
}

func identity(n int) []int {
	out := make([]int, n)
	for i := range out {
		out[i] = i
	}
	return out
}

// recipeOrder ranks the <rom index="0"> recipes. A recipe with a type
// attribute ranks by the first archive of a matching kind (a "nonmerged"
// recipe comes first when the first archive is non-merged); a recipe without
// one suits any archive. Ties keep document order.
func recipeOrder(roms []mra.ROM, src build.Source) []int {
	order := identity(len(roms))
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
			if slices.Contains(r.Types, kind) {
				return k
			}
		}
		return len(kinds)
	}
	slices.SortStableFunc(order, func(x, y int) int { return cmp.Compare(rank(roms[x]), rank(roms[y])) })
	return order
}
