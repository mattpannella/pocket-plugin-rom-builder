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
	c := &Client{HTTP: fa, Cache: CacheDir("host/cache", ""), Sleep: func(time.Duration) { t.Fatal("a missing member must not be retried") }}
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
	c2 := &Client{HTTP: fa, Cache: CacheDir("host/cache", ""), Log: func(s string) { logs = append(logs, s) }}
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
	c := &Client{HTTP: fa, Chunk: 64, DirectLimit: 10}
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
	c := &Client{HTTP: fa, Cache: CacheDir("host/cache", "")}
	if got, err := c.Fetch(part("g.zip", "p.bin", want)); err != nil || !bytes.Equal(got, want) {
		t.Fatalf("got %q, %v", got, err)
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
	c := &Client{HTTP: fa}
	if b, err := c.Fetch(part("g.zip", "a.bin", data)); err == nil {
		t.Fatalf("read %d bytes from a member claiming %d", len(b), build.MaxROM+1)
	}
}
