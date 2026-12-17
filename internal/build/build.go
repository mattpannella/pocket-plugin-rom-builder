// Package build is the seam between the plugin and whatever assembles ROMs.
//
// The plugin only talks to Builder. Two implementations are meant to fit it:
//
//   - internal/build/native: the plugin's own Go assembler. Used today.
//   - any other assembler: wrap it in a type with these two methods and
//     return it from newBuilder in the plugin's builder.go. Nothing else
//     changes.
package build

import "github.com/mattpannella/pocket-plugin-rom-builder/internal/mra"

// Source hands the builder the bytes of one external part. It looks in the
// part's zips in order, by CRC first and then by name, from the
// cache or archive.org.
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

// Result is a built ROM.
type Result struct {
	ROM []byte // the bytes to write, patches applied
	// MD5 is what the MRA's md5 attribute is checked against: MiSTer hashes
	// the data before patches are applied, so for a patched ROM it differs
	// from the md5 of ROM.
	MD5 string
	// Recipe is which <rom index="0"> was used (0 = the first in the file).
	Recipe int
}

// Builder assembles the ROM an MRA describes.
type Builder interface {
	// Build assembles the ROM. When the MRA has several <rom index="0">
	// recipes, it tries them in order of how well their type suits the
	// source's archives (see SetKinds; document order otherwise) and returns
	// the first whose md5 matches, or the first buildable one if none do. A part that can't be found is an
	// error.
	Build(mraXML []byte, mraPath string, src Source) (Result, error)

	// ROMName is the file name the built ROM is written under. It must be the
	// name cores' instance JSONs reference.
	ROMName(m *mra.MRA, mraPath string) string
}
