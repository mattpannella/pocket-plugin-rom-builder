// Package build is the seam between the plugin and whatever assembles ROMs.
// To use another assembler, wrap it in a type implementing Builder and set it
// as the Runner's Builder in main.go. It must check the MRA's md5 and asm_md5,
// treat a missing part as an error, and fall back
// to a part's embedded data only when the Source's error wraps ErrNotFound.
package build

import (
	"errors"
	"fmt"
	"strings"

	"github.com/mattpannella/pocket-plugin-rom-builder/internal/mra"
)

// ErrNotFound is wrapped by Source errors that mean the file doesn't exist in
// any archive, as opposed to a failure to look (network, server errors).
// Builders fall back to a part's embedded data only on ErrNotFound.
var ErrNotFound = errors.New("not found")

// MaxROM is the largest ROM a builder makes, and the largest file worth
// fetching. MiSTer boards have at most 128 MiB of SDRAM, so no arcade ROM
// comes near it; the cap stops a broken or crafted MRA (repeat="-1", a patch
// at offset 0xFFFFFFF0) or a bad download from exhausting the plugin's memory.
const MaxROM = 256 << 20

type Source interface {
	Fetch(p mra.Part) ([]byte, error)
}

// SetKinds is implemented by sources that know which kind of MAME set
// ("merged", "nonmerged", "split") each of their archives is. A builder uses
// it to pick the recipe that suits the archives (MRAs may carry one recipe per
// kind of set, marked with the rom's type attribute) and to fetch a typed
// recipe's files from archives of its kind first.
type SetKinds interface {
	// Kinds lists the kind of each archive, in the order they are tried
	// ("" when unknown).
	Kinds() []string
	// ForTypes returns the same source, trying archives of these kinds first.
	ForTypes(types []string) Source
}

type Result struct {
	ROM []byte // patches applied
	// MD5 is what the MRA's md5 attribute is checked against: MiSTer hashes
	// the data before patches are applied, so for a patched ROM it differs
	// from the md5 of ROM.
	MD5 string
	// AsmMD5 is the md5 of the assembled ROM before patches, which JotEgo's
	// MRAs give as asm_md5.
	AsmMD5 string
	// Recipe is which <rom index="0"> was used (0 = the first in the file).
	Recipe int
}

type Builder interface {
	// Build tries the MRA's recipes in order of how well their type suits
	// the source's archives (see SetKinds) and returns the first whose md5
	// and asm_md5 match the MRA's. If recipes build but none matches, the
	// error is an *MD5MismatchError.
	Build(m *mra.MRA, src Source) (Result, error)
}

type MD5MismatchError struct {
	Result Result // the first recipe that built
	Attr   string // "md5" or "asm_md5"
	Got    string
	Want   []string
}

func (e *MD5MismatchError) Error() string {
	return fmt.Sprintf("built ROM %s %s doesn't match the MRA (%s)", e.Attr, e.Got, strings.Join(e.Want, " or "))
}
