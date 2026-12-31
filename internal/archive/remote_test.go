//go:build !wasip1

package archive

import (
	"archive/zip"
	"bytes"
	"hash/crc32"
	"strings"
	"testing"
	"time"

	"github.com/mattpannella/pocket-plugin-rom-builder/internal/build"
	"github.com/mattpannella/pocket-plugin-rom-builder/internal/mra"
)

func TestRenamedFileIsFoundByCRC(t *testing.T) {
	host(t)
	want := []byte("the real data")
	other := bytes.Repeat([]byte("other file "), 20000)
	fa := &fakeArchive{zips: map[string][]byte{
		// MAME renamed old.bin to new.bin; the MRA still says old.bin
		"game.zip": makeZip(t, map[string][]byte{"other.bin": other, "new.bin": want}),
	}}
	c := &Client{Item: NonMergedItem, HTTP: fa, Cache: CacheDir("host/cache", NonMergedItem), WholeLimit: 10, Sleep: func(time.Duration) { t.Fatal("a missing member must not be retried") }}
	got, err := c.Fetch(part("game.zip", "old.bin", want))
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("got %q, %v", got, err)
	}
	// the file list and the file come in at most two Range requests, not the whole zip
	if n := fa.count("bytes="); n == 0 || n > 2 {
		t.Errorf("%d range requests: %v", n, fa.log)
	}

	// the next run reads the zip's file list from the cache: only the file is fetched
	fa.log = nil
	var logs []string
	c2 := &Client{Item: NonMergedItem, HTTP: fa, Cache: CacheDir("host/cache", NonMergedItem), WholeLimit: 10, Log: func(s string) { logs = append(logs, s) }}
	if got, err := c2.Fetch(part("game.zip", "renamed.bin", other)); err != nil || !bytes.Equal(got, other) {
		t.Fatalf("renamed.bin: %v", err)
	}
	if n := fa.count("bytes="); n > 1 || strings.Contains(strings.Join(logs, "\n"), "file list") {
		t.Errorf("file list fetched again: %d range requests, log %v", n, logs)
	}
}

func TestBigZipIsReadWithRanges(t *testing.T) {
	host(t)
	a, b := []byte("AAAA"), bytes.Repeat([]byte("B"), 300)
	fa := &fakeArchive{zips: map[string][]byte{"big.zip": makeZip(t, map[string][]byte{"a.bin": a, "dir/b.bin": b})}}
	c := &Client{Item: NonMergedItem, HTTP: fa, Chunk: 64, WholeLimit: 10}
	if got, err := c.Fetch(part("big.zip", "a.bin", a)); err != nil || !bytes.Equal(got, a) {
		t.Fatalf("a.bin: %q %v", got, err)
	}
	// without a CRC the name is looked up in the file list, merged layout included
	if got, err := c.Fetch(mra.Part{Zips: []string{"big.zip"}, Name: "b.bin"}); err != nil || !bytes.Equal(got, b) {
		t.Fatalf("b.bin: %q %v", got, err)
	}
	if n := fa.count("/big.zip/"); n != 0 {
		t.Errorf("%d one-file downloads from a big zip: %v", n, fa.log)
	}
}

func TestServerIgnoringRange(t *testing.T) {
	host(t)
	want := []byte("payload")
	fa := &fakeArchive{noMembers: true, ignoreRange: true, zips: map[string][]byte{
		"g.zip": makeZip(t, map[string][]byte{"p.bin": want}),
	}}
	c := &Client{Item: NonMergedItem, HTTP: fa, Cache: CacheDir("host/cache", NonMergedItem), WholeLimit: 10}
	if got, err := c.Fetch(part("g.zip", "p.bin", want)); err != nil || !bytes.Equal(got, want) {
		t.Fatalf("got %q, %v", got, err)
	}
}

func incompressible(n int, seed byte) []byte {
	b := make([]byte, n)
	x := uint32(seed) + 1
	for i := range b {
		x = x*1664525 + 1013904223
		b[i] = byte(x >> 24)
	}
	return b
}

func TestBigZipIsReadAhead(t *testing.T) {
	files := map[string][]byte{}
	for i := range 4 {
		files[string(rune('a'+i))+".bin"] = incompressible(300<<10, byte(i))
	}
	z := makeZip(t, files)
	zr, err := zip.NewReader(bytes.NewReader(z), int64(len(z)))
	if err != nil {
		t.Fatal(err)
	}
	var order []string // as stored, which is how MAME zips and MRAs usually list them
	for _, f := range zr.File {
		order = append(order, f.Name)
	}
	fetch := func(c *Client, names []string) {
		t.Helper()
		for _, name := range names {
			if got, err := c.Fetch(part("big.zip", name, files[name])); err != nil || !bytes.Equal(got, files[name]) {
				t.Fatalf("%s: %v", name, err)
			}
		}
	}
	fa := &fakeArchive{zips: map[string][]byte{"big.zip": z}}
	fetch(&Client{Item: NonMergedItem, HTTP: fa, WholeLimit: 10}, order)
	// the file list, then one request reaching ahead over the rest
	if n := fa.count("bytes="); n != 2 {
		t.Errorf("%d range requests for 4 files, want 2: %v", n, fa.log)
	}

	// out of order, a file before the first one read costs one more
	fa.log = nil
	fetch(&Client{Item: NonMergedItem, HTTP: fa, WholeLimit: 10}, []string{order[2], order[3], order[0], order[1]})
	if n := fa.count("bytes="); n != 3 {
		t.Errorf("%d range requests out of order, want 3: %v", n, fa.log)
	}
}

func TestSpansAreNotFetchedTwice(t *testing.T) {
	data := incompressible(1000, 7)
	fa := &fakeArchive{zips: map[string][]byte{"z.zip": data}}
	c := &Client{Item: NonMergedItem, HTTP: fa}
	c.index = map[string]entry{"z.zip": {Path: folder + "/z.zip", Size: int64(len(data))}}
	rr := &rangeReader{c: c, name: "z.zip", url: c.zipURL(c.index["z.zip"]), size: int64(len(data))}
	if _, err := rr.bytes(100, 100, 0); err != nil {
		t.Fatal(err)
	}
	got, err := rr.bytes(150, 200, 0)
	if err != nil || !bytes.Equal(got, data[150:350]) {
		t.Fatalf("got %v", err)
	}
	if last := fa.log[len(fa.log)-1]; !strings.HasSuffix(last, "bytes=200-349") {
		t.Errorf("refetched held bytes: %s", last)
	}
}

func TestOversizedMemberIsRefused(t *testing.T) {
	data := []byte("tiny")
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	f, err := w.CreateRaw(&zip.FileHeader{
		Name: "a.bin", Method: zip.Store, CRC32: crc32.ChecksumIEEE(data),
		CompressedSize64: uint64(len(data)), UncompressedSize64: build.MaxROM + 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	fa := &fakeArchive{noMembers: true, zips: map[string][]byte{"g.zip": buf.Bytes()}}
	c := &Client{Item: NonMergedItem, HTTP: fa}
	if b, err := c.Fetch(part("g.zip", "a.bin", data)); err == nil {
		t.Fatalf("read %d bytes from a member claiming %d", len(b), build.MaxROM+1)
	}
}
