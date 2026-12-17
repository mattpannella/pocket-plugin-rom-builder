package main

import (
	"github.com/mattpannella/pocket-plugin-rom-builder/internal/build"
	"github.com/mattpannella/pocket-plugin-rom-builder/internal/build/native"
)

// newBuilder picks the ROM assembler. This is the only place to change to use
// a different one:
//
//  1. add its module;
//  2. write a small type with build.Builder's Build method that calls it:
//     parse the MRA, serve the assembler's file lookups from src.Fetch
//     (zip names + file name + crc → mra.Part), and return the ROM with its
//     md5 (before patches). A part that can't be found must come back as an
//     error; fall back to a part's embedded data only when src.Fetch's error
//     wraps build.ErrNotFound.
//  3. return it here.
func newBuilder(warn func(string)) build.Builder {
	return native.Builder{Warn: warn}
}
