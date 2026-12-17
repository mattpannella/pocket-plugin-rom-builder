package main

import (
	"github.com/mattpannella/pocket-plugin-rom-builder/internal/build"
	"github.com/mattpannella/pocket-plugin-rom-builder/internal/build/native"
)

// newBuilder picks the ROM assembler. This is the only place to change to use
// a different one:
//
//  1. add its module;
//  2. write a small type with build.Builder's two methods that calls it.
//     Build parses the MRA, serves the assembler's file lookups from src.Fetch
//     (zip names + file name + crc → mra.Part), and returns the ROM with its
//     md5 (before patches). ROMName returns the output name. A part that
//     can't be found must come back as an error.
//  3. return it here.
func newBuilder(warn func(string)) build.Builder {
	return native.Builder{Warn: warn}
}
