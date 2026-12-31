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
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mattpannella/pocket-plugin-rom-builder/internal/mra"
	"github.com/mattpannella/pocket-plugin-rom-builder/internal/wfs"
)

const folder = "MAME 0.260 ROMs (non-merged)/MAME 0.260 ROMs (non-merged)"

type fakeArchive struct {
	zips        map[string][]byte // zip name → bytes
	noMembers   bool              // archive.org can't find any file by name
	ignoreRange bool
	updated     int64 // item_last_updated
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
	case p == "/metadata/"+NonMergedItem+"/item_last_updated":
		return Response{200, []byte(fmt.Sprintf(`{"result":%d}`, f.updated))}, nil
	case p == "/metadata/empty":
		return Response{200, []byte("{}")}, nil // archive.org's answer for an item that doesn't exist
	case p == "/metadata/"+NonMergedItem:
		var files []map[string]string
		for name, data := range f.zips {
			files = append(files, map[string]string{"name": folder + "/" + name, "size": strconv.Itoa(len(data))})
		}
		files = append(files, map[string]string{"name": "readme.txt", "size": "3"})
		b, _ := json.Marshal(map[string]any{"files": files, "item_last_updated": f.updated})
		return Response{200, b}, nil
	case strings.HasPrefix(p, "/download/"+NonMergedItem+"/"+folder+"/"):
		rest := strings.TrimPrefix(p, "/download/"+NonMergedItem+"/"+folder+"/")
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
	t.Helper()
	dir := t.TempDir()
	t.Cleanup(wfs.Mount("host", dir))
	return dir
}

func TestMemberFetchAndCache(t *testing.T) {
	dir := host(t)
	a := []byte("AAAA")
	fa := &fakeArchive{zips: map[string][]byte{
		"dkong.zip":   makeZip(t, map[string][]byte{"a.bin": a}),
		"namco51.zip": makeZip(t, map[string][]byte{"n.bin": []byte("NN")}),
	}}
	c := &Client{Item: NonMergedItem, HTTP: fa, Cache: CacheDir("host/cache", NonMergedItem)}
	got, err := c.Fetch(part("clone.zip|dkong.zip", "a.bin", a))
	if err != nil || string(got) != "AAAA" {
		t.Fatalf("got %q, %v", got, err)
	}
	// a small zip comes whole, in one request
	if fa.count("/metadata/") != 1 || fa.count("/dkong.zip") != 1 || fa.count("/dkong.zip/") != 0 || fa.count("clone.zip") != 0 {
		t.Errorf("requests: %v", fa.log)
	}
	if !strings.Contains(fa.log[1], "MAME%200.260%20ROMs%20%28non-merged%29") && !strings.Contains(fa.log[1], "MAME%200.260%20ROMs%20(non-merged)") {
		t.Errorf("zip path not escaped: %s", fa.log[1])
	}

	// a second client (next run) is served from the disk cache, index
	// included: the only request asks whether the item has changed
	fa.log = nil
	c2 := &Client{Item: NonMergedItem, HTTP: fa, Cache: CacheDir("host/cache", NonMergedItem)}
	got, err = c2.Fetch(part("clone.zip|dkong.zip", "a.bin", a))
	if err != nil || string(got) != "AAAA" || len(fa.log) != 1 || !strings.Contains(fa.log[0], "/item_last_updated") || c2.Stats.CacheHits != 1 {
		t.Fatalf("cached fetch: %q %v requests=%v", got, err, fa.log)
	}
	for _, f := range []string{"index.json", "zips/*-dkong.zip"} {
		if m, _ := filepath.Glob(filepath.Join(dir, "cache", NonMergedItem, filepath.FromSlash(f))); len(m) != 1 {
			t.Errorf("%s not cached: %v", f, m)
		}
	}
}

func TestSmallZipServesAllItsFiles(t *testing.T) {
	files := map[string][]byte{}
	for i := range 25 {
		files[fmt.Sprintf("p%02d.bin", i)] = []byte(strings.Repeat(string(rune('a'+i)), 100))
	}
	fa := &fakeArchive{zips: map[string][]byte{"game.zip": makeZip(t, files)}}
	c := &Client{Item: NonMergedItem, HTTP: fa}
	for name, data := range files {
		if got, err := c.Fetch(part("game.zip", name, data)); err != nil || !bytes.Equal(got, data) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if len(fa.log) != 2 {
		t.Errorf("%d requests for 25 files, want the file list and the zip: %v", len(fa.log), fa.log)
	}
}

func TestZipOfUnknownSizeComesFileByFile(t *testing.T) {
	a := []byte("AAAA")
	fa := &fakeArchive{zips: map[string][]byte{"g.zip": makeZip(t, map[string][]byte{"a.bin": a})}}
	c := &Client{Item: NonMergedItem, HTTP: fa}
	c.index = map[string]entry{"g.zip": {Path: folder + "/g.zip"}}
	if got, err := c.Fetch(part("g.zip", "a.bin", a)); err != nil || !bytes.Equal(got, a) {
		t.Fatalf("got %q %v", got, err)
	}
	if fa.count("/g.zip/a.bin") != 1 || fa.count("bytes=") != 0 {
		t.Errorf("requests: %v", fa.log)
	}
}

func TestWholeLimitByKindOfSet(t *testing.T) {
	for _, c := range []struct {
		item string
		want int64
	}{
		{"", DefaultMaxResponse - responseMargin},
		{"mame-0.260-roms-non-merged", DefaultMaxResponse - responseMargin},
		{DefaultItem, DefaultMaxResponse - responseMargin},
		{"MAME_0.224_ROMs_merged", smallZip},
		{"some-other-item", smallZip},
	} {
		if got := (&Client{Item: c.item}).wholeLimit(); got != c.want {
			t.Errorf("%q: %d, want %d", c.item, got, c.want)
		}
	}
	// a host allowing bigger responses gets bigger whole downloads
	if got := (&Client{Item: DefaultItem, MaxResponse: 100 << 20}).wholeLimit(); got != 90<<20 {
		t.Errorf("100 MiB host limit: %d", got)
	}
	if got := (&Client{Item: "MAME_0.224_ROMs_merged", MaxResponse: 100 << 20}).wholeLimit(); got != smallZip {
		t.Errorf("merged set with a 100 MiB host limit: %d", got)
	}
	// a low host limit is never exceeded, by whole zips or range requests
	for _, limit := range []int64{12 << 20, 6 << 20, 2 << 20} {
		for _, item := range []string{DefaultItem, NonMergedItem, "some-other-item"} {
			c := &Client{Item: item, MaxResponse: limit}
			if w, ch := c.wholeLimit(), c.chunk(); w > limit || ch > limit || w <= 0 || ch <= 0 {
				t.Errorf("%s, %d byte host limit: whole %d, chunk %d", item, limit, w, ch)
			}
		}
	}
}

func TestFileListIsRefreshedWhenTheItemChanges(t *testing.T) {
	host(t)
	a := []byte("AAAA")
	fa := &fakeArchive{updated: 100, zips: map[string][]byte{"g.zip": makeZip(t, map[string][]byte{"a.bin": a})}}
	newClient := func() *Client {
		return &Client{Item: NonMergedItem, HTTP: fa, Cache: CacheDir("host/cache", NonMergedItem)}
	}
	if _, err := newClient().Fetch(part("g.zip", "a.bin", a)); err != nil {
		t.Fatal(err)
	}

	// a zip added to the item later is found once the item says it changed
	b := []byte("BBBB")
	fa.zips["new.zip"] = makeZip(t, map[string][]byte{"b.bin": b})
	if _, err := newClient().Fetch(part("new.zip", "b.bin", b)); err == nil {
		t.Fatal("found a zip the unchanged item's cached list doesn't have")
	}
	fa.updated = 200
	fa.log = nil
	if got, err := newClient().Fetch(part("new.zip", "b.bin", b)); err != nil || !bytes.Equal(got, b) {
		t.Fatalf("after the item changed: %q %v", got, err)
	}
	if fa.count("/metadata/"+NonMergedItem+" ") != 1 {
		t.Errorf("file list not downloaded again: %v", fa.log)
	}

	// offline, the cached list is still used
	c := newClient()
	c.HTTP = downHTTP{}
	if err := c.LoadIndex(); err != nil || c.index["new.zip"].Size == 0 {
		t.Errorf("offline: %v", err)
	}
}

func TestFailedRefreshKeepsTheSavedFileList(t *testing.T) {
	host(t)
	a := []byte("AAAA")
	fa := &fakeArchive{updated: 100, zips: map[string][]byte{"g.zip": makeZip(t, map[string][]byte{"a.bin": a})}}
	if err := (&Client{Item: NonMergedItem, HTTP: fa, Cache: CacheDir("host/cache", NonMergedItem)}).LoadIndex(); err != nil {
		t.Fatal(err)
	}
	// the item changed, but its file list can't be downloaded
	fa.updated = 200
	c := &Client{Item: NonMergedItem, HTTP: &failMetadata{fa}, Cache: CacheDir("host/cache", NonMergedItem), Sleep: func(time.Duration) {}}
	if got, err := c.Fetch(part("g.zip", "a.bin", a)); err != nil || !bytes.Equal(got, a) {
		t.Fatalf("changed item, failed download: %q %v", got, err)
	}

	// a moved zip whose refresh fails is not found, so the next archive is tried
	stale := fmt.Sprintf(`{"g.zip":{"path":"old folder/g.zip","size":%d}}`, len(fa.zips["g.zip"]))
	if err := wfs.WriteFile("host/cache/"+NonMergedItem+"/index.json", []byte(stale)); err != nil {
		t.Fatal(err)
	}
	c = &Client{Item: NonMergedItem, HTTP: &failMetadata{fa}, Cache: CacheDir("host/cache", NonMergedItem), Sleep: func(time.Duration) {}}
	if _, err := c.Fetch(part("g.zip", "a.bin", a)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("moved zip, failed refresh: %v", err)
	}
	if err := c.LoadIndex(); err != nil {
		t.Errorf("the failed refresh broke the archive: %v", err)
	}
}

// failMetadata fails every full file-list download.
type failMetadata struct{ inner *fakeArchive }

func (f *failMetadata) Get(u string, h map[string]string) (Response, error) {
	if strings.HasSuffix(u, "/metadata/"+NonMergedItem) {
		return Response{Status: 503, Body: []byte("busy")}, nil
	}
	return f.inner.Get(u, h)
}

func TestChangedZipIsNotReadFromAnOldCache(t *testing.T) {
	host(t)
	a, b := []byte("AAAA"), []byte("BBBB")
	fa := &fakeArchive{updated: 100, zips: map[string][]byte{"g.zip": makeZip(t, map[string][]byte{"a.bin": a})}}
	newClient := func() *Client {
		return &Client{Item: NonMergedItem, HTTP: fa, Cache: CacheDir("host/cache", NonMergedItem), WholeLimit: 1}
	}
	if _, err := newClient().Fetch(part("g.zip", "a.bin", a)); err != nil {
		t.Fatal(err)
	}
	// the item now has a different g.zip; its saved tail must not be used
	fa.zips["g.zip"] = makeZip(t, map[string][]byte{"a.bin": b, "padding.bin": bytes.Repeat([]byte("x"), 300)})
	fa.updated = 200
	if got, err := newClient().Fetch(part("g.zip", "a.bin", b)); err != nil || !bytes.Equal(got, b) {
		t.Fatalf("changed zip: %q %v", got, err)
	}
}

func TestMovedZipRefreshesTheFileList(t *testing.T) {
	host(t)
	a := []byte("AAAA")
	fa := &fakeArchive{updated: 100, zips: map[string][]byte{"g.zip": makeZip(t, map[string][]byte{"a.bin": a})}}
	newClient := func() *Client {
		return &Client{Item: NonMergedItem, HTTP: fa, Cache: CacheDir("host/cache", NonMergedItem)}
	}
	if err := newClient().LoadIndex(); err != nil {
		t.Fatal(err)
	}
	// the cached list still names the zip's old folder
	stale := fmt.Sprintf(`{"g.zip":{"path":"old folder/g.zip","size":%d}}`, len(fa.zips["g.zip"]))
	if err := wfs.WriteFile("host/cache/"+NonMergedItem+"/index.json", []byte(stale)); err != nil {
		t.Fatal(err)
	}
	fa.log = nil
	if got, err := newClient().Fetch(part("g.zip", "a.bin", a)); err != nil || !bytes.Equal(got, a) {
		t.Fatalf("got %q %v; requests %v", got, err, fa.log)
	}
	if fa.count("/metadata/"+NonMergedItem+" ") != 1 {
		t.Errorf("file list not downloaded again once: %v", fa.log)
	}
}

func TestNameFallbackWhenCRCDiffers(t *testing.T) {
	host(t)
	fa := &fakeArchive{zips: map[string][]byte{"g.zip": makeZip(t, map[string][]byte{"p.bin": []byte("v2")})}}
	var logs []string
	c := &Client{Item: NonMergedItem, HTTP: fa, Log: func(s string) { logs = append(logs, s) }}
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
	c := &Client{Item: NonMergedItem, HTTP: fa}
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
	c := &Client{Item: NonMergedItem, HTTP: &busyHTTP{inner: fa, n: 3}, Sleep: func(d time.Duration) { slept = append(slept, d) }}
	if got, err := c.Fetch(part("g.zip", "a.bin", a)); err != nil || string(got) != "AAAA" {
		t.Fatalf("got %q, %v", got, err)
	}
	if len(slept) != 3 {
		t.Errorf("slept %v", slept)
	}
	// gives up after the last delay
	c = &Client{Item: NonMergedItem, HTTP: &busyHTTP{inner: fa, n: 100}, Sleep: func(time.Duration) {}}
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
	c := &Client{Item: NonMergedItem, HTTP: fa}
	if got, err := c.Fetch(part("parent.zip", "clone/x.bin", x)); err != nil || !bytes.Equal(got, x) {
		t.Fatalf("non-merged: got %q, %v", got, err)
	}
	if n := fa.count("bytes="); n != 0 {
		t.Errorf("%d range requests: %v", n, fa.log)
	}
	// merged set: the file really is in a folder of the parent's zip
	fa = &fakeArchive{zips: map[string][]byte{
		"parent.zip": makeZip(t, map[string][]byte{"p.bin": []byte("parent"), "clone/x.bin": x}),
	}}
	c = &Client{Item: NonMergedItem, HTTP: fa}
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
	ch := Chain{{Item: NonMergedItem, HTTP: empty}, {Item: NonMergedItem, HTTP: full}}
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
	// the main source is merged, though its name doesn't say so
	if got := strings.Join((Chain{{Item: DefaultItem}, {Item: NonMergedItem}}).Kinds(), ","); got != "merged,nonmerged" {
		t.Errorf("default kinds %q", got)
	}
	n := &Client{Item: "mame-0.260-roms-non-merged"}
	m := &Client{Item: "MAME_0.224_ROMs_merged"}
	ch := Chain{n, m}
	if got := strings.Join(ch.Kinds(), ","); got != "nonmerged,merged" {
		t.Errorf("kinds %q", got)
	}
	if re, ok := ch.ForTypes([]string{"merged"}).(Chain); !ok || re[0] != m || re[1] != n {
		t.Errorf("ForTypes(merged) did not put the merged archive first")
	}
	if re, ok := ch.ForTypes([]string{"split"}).(Chain); !ok || re[0] != n || re[1] != m {
		t.Errorf("ForTypes(split) changed the order")
	}

	main := &Client{Item: DefaultItem}
	ch = Chain{main, n, m}
	for _, types := range [][]string{{"merged"}, {"nonmerged"}, {"split"}} {
		if re, ok := ch.ForTypes(types).(Chain); !ok || re[0] != main {
			t.Errorf("ForTypes(%v) moved the main source from first place", types)
		}
	}
}

func TestParseMetadataPrefersNewestUpdate(t *testing.T) {
	idx, err := parseMetadata([]byte(`{"files":[
		{"name":"MAME ROMs (non-merged)/swa.zip","size":"1"},
		{"name":"MAME ROMs (non-merged) (v0.288 to v0.289) - Update/swa.zip","size":"2"},
		{"name":"MAME ROMs (non-merged) (v0.281 to v0.282) - Update/swa.zip","size":"3"},
		{"name":"MAME ROMs (non-merged) (v0.281 to v0.282) - Update/old.zip","size":"4"},
		{"name":"MAME ROMs (non-merged)/old.zip","size":"5"},
		{"name":"MAME ROMs (non-merged)/same.zip","size":"6"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]int64{"swa.zip": 2, "old.zip": 4, "same.zip": 6} {
		if got := idx[key].Size; got != want {
			t.Errorf("%s: took the copy of size %d, want %d (%s)", key, got, want, idx[key].Path)
		}
	}
}

func TestParseMetadataHBMAME(t *testing.T) {
	idx, err := parseMetadata([]byte(`{"files":[
		{"name":"hbmame/asteroid.zip","size":"1"},
		{"name":"mame/asteroid.zip","size":"2"},
		{"name":"hbmame/only.zip","size":"3"},
		{"name":"cameltry.zip","size":"4"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{
		"asteroid.zip":        "mame/asteroid.zip",
		"hbmame/asteroid.zip": "hbmame/asteroid.zip",
		"only.zip":            "hbmame/only.zip",
		"hbmame/only.zip":     "hbmame/only.zip",
		"cameltry.zip":        "cameltry.zip",
	} {
		if got := idx[key].Path; got != want {
			t.Errorf("%s: %q, want %q", key, got, want)
		}
	}
	if _, ok := idx["hbmame/cameltry.zip"]; ok {
		t.Error("a MAME zip was listed as HBMAME")
	}
}

// mainHTTP serves the main source's layout: zips under mame/ and hbmame/.
type mainHTTP struct {
	zips map[string][]byte // path in the item → zip
	log  []string
}

func (m *mainHTTP) Get(u string, _ map[string]string) (Response, error) {
	m.log = append(m.log, u)
	pu, err := url.Parse(u)
	if err != nil {
		return Response{}, err
	}
	if pu.Path == "/metadata/"+DefaultItem {
		var files []map[string]string
		for p, data := range m.zips {
			files = append(files, map[string]string{"name": p, "size": strconv.Itoa(len(data))})
		}
		b, _ := json.Marshal(map[string]any{"files": files})
		return Response{200, b}, nil
	}
	if data, ok := m.zips[strings.TrimPrefix(pu.Path, "/download/"+DefaultItem+"/")]; ok {
		return Response{200, data}, nil
	}
	return Response{404, nil}, nil
}

func TestMainSourceFirstThenFullSet(t *testing.T) {
	mameData, hbData, onlyFull := []byte("mame build"), []byte("hbmame build"), []byte("pocket only")
	main := &mainHTTP{zips: map[string][]byte{
		"mame/game.zip":   makeZip(t, map[string][]byte{"p.bin": mameData}),
		"hbmame/game.zip": makeZip(t, map[string][]byte{"p.bin": hbData}),
	}}
	full := &fakeArchive{zips: map[string][]byte{"pocket.zip": makeZip(t, map[string][]byte{"q.bin": onlyFull})}}
	ch := Chain{&Client{Item: DefaultItem, HTTP: main}, &Client{Item: NonMergedItem, HTTP: full}}

	if got, err := ch.Fetch(part("game.zip", "p.bin", mameData)); err != nil || !bytes.Equal(got, mameData) {
		t.Errorf("mame zip: %q %v", got, err)
	}
	if got, err := ch.Fetch(part("hbmame/game.zip", "p.bin", hbData)); err != nil || !bytes.Equal(got, hbData) {
		t.Errorf("hbmame zip: %q %v", got, err)
	}
	if len(full.log) != 0 {
		t.Errorf("the full set was asked for zips the main source has: %v", full.log)
	}
	if got, err := ch.Fetch(part("pocket.zip", "q.bin", onlyFull)); err != nil || !bytes.Equal(got, onlyFull) {
		t.Errorf("fallback: %q %v", got, err)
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
			ch := Chain{{Item: item, HTTP: fa, Log: logf, Sleep: noSleep}, {Item: NonMergedItem, HTTP: fa, Log: logf, Sleep: noSleep}}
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
