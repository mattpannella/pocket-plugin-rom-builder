//go:build !wasip1

package archive

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mattpannella/pocket-plugin-rom-builder/internal/build"
	"github.com/mattpannella/pocket-plugin-rom-builder/internal/mra"
	"github.com/mattpannella/pocket-plugin-rom-builder/internal/wfs"
)

const folder = "MAME 0.260 ROMs (non-merged)/MAME 0.260 ROMs (non-merged)"

type fakeArchive struct {
	zips        map[string][]byte // zip name → bytes
	noMembers   bool              // member fetches 404 (forces whole-zip downloads)
	ignoreRange bool
	always206   bool // answer 206 even without a Range header
	log         []string
}

func makeZip(t *testing.T, files map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for name, data := range files {
		f, err := w.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func (f *fakeArchive) Get(u string, headers map[string]string) (Response, error) {
	f.log = append(f.log, u+" "+headers["Range"])
	pu, err := url.Parse(u)
	if err != nil {
		return Response{}, err
	}
	p := pu.Path
	switch {
	case p == "/metadata/empty":
		return Response{200, []byte("{}")}, nil // archive.org's answer for an item that doesn't exist
	case p == "/metadata/"+DefaultItem:
		var files []map[string]string
		for name, data := range f.zips {
			files = append(files, map[string]string{"name": folder + "/" + name, "size": strconv.Itoa(len(data))})
		}
		files = append(files, map[string]string{"name": "readme.txt", "size": "3"})
		b, _ := json.Marshal(map[string]any{"files": files})
		return Response{200, b}, nil
	case strings.HasPrefix(p, "/download/"+DefaultItem+"/"+folder+"/"):
		rest := strings.TrimPrefix(p, "/download/"+DefaultItem+"/"+folder+"/")
		zipName, member, isMember := strings.Cut(rest, "/")
		data, ok := f.zips[zipName]
		if !ok {
			return Response{404, nil}, nil
		}
		if isMember {
			if f.noMembers {
				return Response{503, []byte("failed with exit status: 11")}, nil
			}
			zr, _ := zip.NewReader(bytes.NewReader(data), int64(len(data)))
			for _, zf := range zr.File {
				if zf.Name == member {
					rc, err := zf.Open()
					if err != nil {
						return Response{}, err
					}
					b, err := io.ReadAll(rc)
					if err != nil {
						return Response{}, err
					}
					return Response{200, b}, nil
				}
			}
			// archive.org's real answer for a file that isn't in the zip
			return Response{503, []byte("cmd: unzip -p 'x.zip' 'y' failed with exit status: 11")}, nil
		}
		if f.always206 && headers["Range"] == "" {
			return Response{206, data}, nil
		}
		if rg := headers["Range"]; rg != "" && !f.ignoreRange {
			var a, b int
			if _, err := fmt.Sscanf(rg, "bytes=%d-%d", &a, &b); err != nil {
				return Response{}, err
			}
			return Response{206, data[a : b+1]}, nil
		}
		return Response{200, data}, nil
	}
	return Response{404, nil}, nil
}

func (f *fakeArchive) count(substr string) int {
	n := 0
	for _, l := range f.log {
		if strings.Contains(l, substr) {
			n++
		}
	}
	return n
}

func part(zips, name string, data []byte) mra.Part {
	return mra.Part{Zips: strings.Split(zips, "|"), Name: name, CRC: crc32.ChecksumIEEE(data), HasCRC: true}
}

func host(t *testing.T) string {
	dir := t.TempDir()
	wfs.Mount("host", dir)
	t.Cleanup(func() { wfs.Unmount("host") })
	return dir
}

func TestMemberFetchAndCache(t *testing.T) {
	dir := host(t)
	a := []byte("AAAA")
	fa := &fakeArchive{zips: map[string][]byte{
		"dkong.zip":   makeZip(t, map[string][]byte{"a.bin": a}),
		"namco51.zip": makeZip(t, map[string][]byte{"n.bin": []byte("NN")}),
	}}
	c := &Client{HTTP: fa, Cache: CacheDir("host/cache", "")}
	got, err := c.Fetch(part("clone.zip|dkong.zip", "a.bin", a))
	if err != nil || string(got) != "AAAA" {
		t.Fatalf("got %q, %v", got, err)
	}
	if fa.count("/metadata/") != 1 || fa.count("/dkong.zip/a.bin") != 1 || fa.count("clone.zip") != 0 {
		t.Errorf("requests: %v", fa.log)
	}
	if !strings.Contains(fa.log[1], "MAME%200.260%20ROMs%20%28non-merged%29") && !strings.Contains(fa.log[1], "MAME%200.260%20ROMs%20(non-merged)") {
		t.Errorf("zip path not escaped: %s", fa.log[1])
	}

	// a second client (next run) is served from the disk cache, index included
	fa.log = nil
	c2 := &Client{HTTP: fa, Cache: CacheDir("host/cache", "")}
	got, err = c2.Fetch(part("clone.zip|dkong.zip", "a.bin", a))
	if err != nil || string(got) != "AAAA" || len(fa.log) != 0 || c2.Stats.CacheHits != 1 {
		t.Fatalf("cached fetch: %q %v requests=%v", got, err, fa.log)
	}
	if _, err := os.Stat(filepath.Join(dir, "cache", DefaultItem, "index.json")); err != nil {
		t.Error(err)
	}
}

func TestRenamedFileFallsBackToWholeZipByCRC(t *testing.T) {
	host(t)
	want := []byte("the real data")
	fa := &fakeArchive{zips: map[string][]byte{
		// MAME renamed old.bin to new.bin; the MRA still says old.bin
		"game.zip": makeZip(t, map[string][]byte{"new.bin": want, "other.bin": []byte("x")}),
	}}
	c := &Client{HTTP: fa, Cache: CacheDir("host/cache", ""), Chunk: 100, Sleep: func(time.Duration) { t.Fatal("a missing member must not be retried") }}
	got, err := c.Fetch(part("game.zip", "old.bin", want))
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("got %q, %v", got, err)
	}
	size := len(fa.zips["game.zip"])
	if wantChunks := (size + 99) / 100; fa.count("bytes=") != wantChunks {
		t.Errorf("expected %d range requests, log: %v", wantChunks, fa.log)
	}
	// the other file in that zip now comes from the cached zip
	fa.log = nil
	if _, err := c.Fetch(part("game.zip", "other.bin", []byte("x"))); err != nil || len(fa.log) != 0 {
		t.Errorf("expected cached zip use: %v %v", err, fa.log)
	}
}

func TestServerIgnoringRange(t *testing.T) {
	host(t)
	want := []byte("payload")
	fa := &fakeArchive{noMembers: true, ignoreRange: true, zips: map[string][]byte{
		"g.zip": makeZip(t, map[string][]byte{"p.bin": want}),
	}}
	c := &Client{HTTP: fa, Cache: CacheDir("host/cache", ""), Chunk: 10}
	if got, err := c.Fetch(part("g.zip", "p.bin", want)); err != nil || !bytes.Equal(got, want) {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestNameFallbackWhenCRCDiffers(t *testing.T) {
	host(t)
	fa := &fakeArchive{zips: map[string][]byte{"g.zip": makeZip(t, map[string][]byte{"p.bin": []byte("v2")})}}
	var logs []string
	c := &Client{HTTP: fa, Log: func(s string) { logs = append(logs, s) }}
	p := part("g.zip", "p.bin", []byte("v1"))
	got, err := c.Fetch(p)
	if err != nil || string(got) != "v2" {
		t.Fatalf("got %q, %v", got, err)
	}
	if !strings.Contains(strings.Join(logs, "\n"), "warning") {
		t.Errorf("expected a crc warning, got %v", logs)
	}
}

func TestMissing(t *testing.T) {
	fa := &fakeArchive{zips: map[string][]byte{"g.zip": makeZip(t, map[string][]byte{"p.bin": []byte("x")})}}
	c := &Client{HTTP: fa}
	if _, err := c.Fetch(part("nope.zip|other.zip", "p.bin", []byte("x"))); err == nil || !strings.Contains(err.Error(), "none of") {
		t.Errorf("unknown zips: %v", err)
	}
	if _, err := c.Fetch(part("g.zip", "q.bin", []byte("q"))); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Errorf("missing part: %v", err)
	}
}

func TestParseMetadataPrefersShallowPaths(t *testing.T) {
	idx, err := parseMetadata([]byte(`{"files":[
		{"name":"deep/x/a.zip","size":"2"},{"name":"top/A.ZIP","size":"1"},{"name":"notes.txt"}]}`))
	if err != nil || len(idx) != 1 || idx["a.zip"].Path != "top/A.ZIP" || idx["a.zip"].Size != 1 {
		t.Fatalf("%+v %v", idx, err)
	}
	if _, err := parseMetadata([]byte(`{"files":[{"name":"x.txt"}]}`)); err == nil {
		t.Error("expected an error for an item without zips")
	}
}

// busyHTTP answers the first n requests with 503.
type busyHTTP struct {
	inner HTTP
	n     int
}

func (b *busyHTTP) Get(u string, h map[string]string) (Response, error) {
	if b.n > 0 {
		b.n--
		return Response{Status: 503}, nil
	}
	return b.inner.Get(u, h)
}

func TestRetriesWhenBusy(t *testing.T) {
	a := []byte("AAAA")
	fa := &fakeArchive{zips: map[string][]byte{"g.zip": makeZip(t, map[string][]byte{"a.bin": a})}}
	var slept []time.Duration
	c := &Client{HTTP: &busyHTTP{inner: fa, n: 3}, Sleep: func(d time.Duration) { slept = append(slept, d) }}
	if got, err := c.Fetch(part("g.zip", "a.bin", a)); err != nil || string(got) != "AAAA" {
		t.Fatalf("got %q, %v", got, err)
	}
	if len(slept) != 3 {
		t.Errorf("slept %v", slept)
	}
	// gives up after the last delay
	c = &Client{HTTP: &busyHTTP{inner: fa, n: 100}, Sleep: func(time.Duration) {}}
	if _, err := c.Fetch(part("g.zip", "a.bin", a)); err == nil {
		t.Error("expected an error when archive.org stays busy")
	}
}

func TestMergedStyleNames(t *testing.T) {
	x := []byte("clone file")
	// non-merged set: "clone/x.bin" in parent.zip is x.bin in clone.zip
	fa := &fakeArchive{zips: map[string][]byte{
		"parent.zip": makeZip(t, map[string][]byte{"p.bin": []byte("parent")}),
		"clone.zip":  makeZip(t, map[string][]byte{"x.bin": x}),
	}}
	c := &Client{HTTP: fa}
	if got, err := c.Fetch(part("parent.zip", "clone/x.bin", x)); err != nil || !bytes.Equal(got, x) {
		t.Fatalf("non-merged: got %q, %v", got, err)
	}
	if c.Stats.WholeZips != 0 {
		t.Errorf("downloaded %d whole zips", c.Stats.WholeZips)
	}
	// merged set: the file really is in a folder of the parent's zip
	fa = &fakeArchive{zips: map[string][]byte{
		"parent.zip": makeZip(t, map[string][]byte{"p.bin": []byte("parent"), "clone/x.bin": x}),
	}}
	c = &Client{HTTP: fa}
	if got, err := c.Fetch(part("parent.zip", "clone/x.bin", x)); err != nil || !bytes.Equal(got, x) {
		t.Fatalf("merged: got %q, %v", got, err)
	}
}

type downHTTP struct{}

func (downHTTP) Get(string, map[string]string) (Response, error) {
	return Response{}, errors.New("connection refused")
}

func TestChain(t *testing.T) {
	a := []byte("AAAA")
	empty := &fakeArchive{zips: map[string][]byte{"g.zip": makeZip(t, map[string][]byte{"other.bin": []byte("zz")})}}
	full := &fakeArchive{zips: map[string][]byte{"g.zip": makeZip(t, map[string][]byte{"a.bin": a})}}
	ch := Chain{{HTTP: empty}, {HTTP: full}}
	if got, err := ch.Fetch(part("g.zip", "a.bin", a)); err != nil || !bytes.Equal(got, a) {
		t.Fatalf("got %q, %v", got, err)
	}
	if s := ch.TakeStats(); s.Requests == 0 {
		t.Error("no requests counted")
	}
	if s := ch.TakeStats(); s.Requests != 0 {
		t.Error("TakeStats did not reset")
	}

	// in no archive
	_, err := Chain{{HTTP: empty}, {HTTP: empty}}.Fetch(part("g.zip", "a.bin", a))
	if !errors.Is(err, ErrNotFound) {
		t.Errorf("want ErrNotFound, got %v", err)
	}
	// a network failure (after its retries) stops the chain instead of hiding behind later archives
	_, err = Chain{{HTTP: downHTTP{}, Sleep: noSleep}, {HTTP: full}}.Fetch(part("g.zip", "a.bin", a))
	if err == nil || errors.Is(err, ErrNotFound) {
		t.Errorf("want a network error, got %v", err)
	}
}

func TestParseItems(t *testing.T) {
	got := strings.Join(ParseItems(" a, b\tc,,"), "|")
	if got != "a|b|c" {
		t.Errorf("got %q", got)
	}
}

func TestChainKinds(t *testing.T) {
	n := &Client{Item: "mame-0.260-roms-non-merged"}
	m := &Client{Item: "MAME_0.224_ROMs_merged"}
	ch := Chain{n, m}
	if got := strings.Join(ch.Kinds(), ","); got != "nonmerged,merged" {
		t.Errorf("kinds %q", got)
	}
	re := ch.ForTypes([]string{"merged"}).(Chain)
	if re[0] != m || re[1] != n {
		t.Errorf("ForTypes(merged) did not put the merged archive first")
	}
	if re := ch.ForTypes([]string{"split"}).(Chain); re[0] != n || re[1] != m {
		t.Errorf("ForTypes(split) changed the order")
	}
}

func noSleep(time.Duration) {}

func TestMissingItemIsSkipped(t *testing.T) {
	for _, item := range []string{"nope", "empty"} { // 404, and 200 with "{}"
		t.Run(item, func(t *testing.T) {
			a, b := []byte("AAAA"), []byte("BB")
			fa := &fakeArchive{zips: map[string][]byte{"g.zip": makeZip(t, map[string][]byte{"a.bin": a, "b.bin": b})}}
			var logs []string
			logf := func(s string) { logs = append(logs, s) }
			ch := Chain{{Item: item, HTTP: fa, Log: logf, Sleep: noSleep}, {HTTP: fa, Log: logf, Sleep: noSleep}}
			for _, p := range []mra.Part{part("g.zip", "a.bin", a), part("g.zip", "b.bin", b)} {
				if got, err := ch.Fetch(p); err != nil || len(got) == 0 {
					t.Fatalf("%s: %q %v", p, got, err)
				}
			}
			if n := fa.count("/metadata/" + item); n != 1 {
				t.Errorf("the missing item's metadata was requested %d times, want 1", n)
			}
			warnings := 0
			for _, l := range logs {
				if strings.Contains(l, "warning") && strings.Contains(l, item) {
					warnings++
				}
			}
			if warnings != 1 {
				t.Errorf("%d warnings about the item, want 1: %v", warnings, logs)
			}
		})
	}
}

func TestZipTooBigIsNotDownloaded(t *testing.T) {
	fa := &fakeArchive{}
	c := &Client{HTTP: fa, index: map[string]entry{"big.zip": {Path: "big.zip", Size: maxZip + 1}}}
	if err := c.downloadZip("big.zip"); err == nil || len(fa.log) != 0 {
		t.Fatalf("err %v after %d requests, want an error and no requests", err, len(fa.log))
	}
}

func TestUnknownSizeZipIsOneRequest(t *testing.T) {
	data := makeZip(t, map[string][]byte{"a.bin": []byte("A")})
	fa := &fakeArchive{zips: map[string][]byte{"g.zip": data}, always206: true}
	c := &Client{HTTP: fa, index: map[string]entry{"g.zip": {Path: folder + "/g.zip"}}}
	if err := c.downloadZip("g.zip"); err == nil || len(fa.log) != 1 {
		t.Fatalf("err %v after %d requests, want an error after 1", err, len(fa.log))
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
	zr, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	if err != nil {
		t.Fatal(err)
	}
	c := &Client{open: &openZip{name: zipKey("g.zip"), zr: zr}}
	if b, ok := c.fromCachedZip("g.zip", part("g.zip", "a.bin", data), true); ok {
		t.Fatalf("read %d bytes from a member claiming %d", len(b), build.MaxROM+1)
	}
}
