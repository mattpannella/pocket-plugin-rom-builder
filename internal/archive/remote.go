package archive

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"

	"github.com/mattpannella/pocket-plugin-rom-builder/internal/build"
)

const (
	// DefaultMaxResponse is extism's default http response size limit
	DefaultMaxResponse = 50 << 20
	// responseMargin keeps whole-zip downloads safely under the limit.
	responseMargin = 10 << 20
	// smallZip is downloaded whole from any kind of set.
	smallZip = 4 << 20
	// tailSize is read from the end of a zip to get its file list in one
	// request; MAME zips' lists are far smaller.
	tailSize = 256 << 10
	// readBlock is the least fetched for any other read, so the zip reader's
	// small reads (a file's local header, then its data) share a request.
	readBlock = 64 << 10
	// defaultChunk caps one Range response, below Extism's 50 MiB limit.
	defaultChunk = 8 << 20
)

// rangeReader reads a zip on archive.org through Range requests, keeping
// what it fetched.
type rangeReader struct {
	c     *Client
	name  string
	url   string
	size  int64
	ahead int // what reads fetch at least, beyond readBlock
	spans []span
	err   error // the first network error, which the zip reader can't pass on
}

type span struct {
	off int64
	b   []byte
}

func (r *rangeReader) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 || off >= r.size {
		return 0, io.EOF
	}
	n := int(min(int64(len(p)), r.size-off))
	b, err := r.bytes(off, n, max(readBlock, r.ahead))
	if err != nil {
		return 0, err
	}
	copy(p, b)
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

// bytes returns n bytes at off, fetching at least least bytes when they
// aren't held yet. What a held span already covers isn't fetched again.
func (r *rangeReader) bytes(off int64, n, least int) ([]byte, error) {
	end := off + int64(n)
	from := off
	var head []byte
	for _, s := range r.spans {
		sEnd := s.off + int64(len(s.b))
		if off >= s.off && end <= sEnd {
			return s.b[off-s.off : end-s.off], nil
		}
		if off >= s.off && off < sEnd && head == nil {
			head, from = s.b[off-s.off:], sEnd
		}
	}
	want := min(max(end-from, int64(least)), r.size-from)
	b, err := r.fetch(from, want)
	if err != nil {
		return nil, err
	}
	r.spans = append(r.spans, span{from, b})
	if head == nil {
		return b[:n], nil
	}
	out := make([]byte, 0, n)
	out = append(out, head...)
	return append(out, b[:end-from]...), nil
}

func (r *rangeReader) fetch(off, n int64) ([]byte, error) {
	chunk := r.c.chunk()
	out := make([]byte, 0, n)
	for done := int64(0); done < n; {
		size := min(chunk, n-done)
		from := off + done
		resp, err := r.c.get(r.url, map[string]string{"Range": fmt.Sprintf("bytes=%d-%d", from, from+size-1)})
		switch {
		case err != nil:
			r.err = fmt.Errorf("could not download %s: %w", r.name, err)
		case resp.Status == 206 && int64(len(resp.Body)) == size:
			out = append(out, resp.Body...)
			done += size
			continue
		case resp.Status == 200 && int64(len(resp.Body)) == r.size:
			// the server ignored Range and sent the whole file
			out = append(out[:0], resp.Body[off:off+n]...)
			return out, nil
		case resp.Status == 404:
			r.err = fmt.Errorf("%s: %w", r.name, errGone)
		default:
			r.err = fmt.Errorf("archive.org returned %d for part of %s", resp.Status, r.name)
		}
		return nil, r.err
	}
	return out, nil
}

var errSizeUnknown = errors.New("zip size unknown")

// remoteZip opens a zip's file list, from the cache or with one request for
// its tail.
func (c *Client) remoteZip(zipName string) (*zip.Reader, *rangeReader, error) {
	key := strings.ToLower(zipName)
	if c.open != nil && c.open.name == key {
		return c.open.zr, c.open.rr, nil
	}
	e := c.index[key]
	if e.Size <= 0 {
		return nil, nil, fmt.Errorf("%s: %w", zipName, errSizeUnknown)
	}
	rr := &rangeReader{c: c, name: zipName, url: c.zipURL(e), size: e.Size}
	if c.nonMerged() {
		// the game needs most of its zip: downloading all at once is faster than a bunch of small requests
		rr.ahead = int(c.chunk())
	}
	tailKey := zipCacheKey("tails", key, e)
	if b, ok := c.cacheRead(tailKey); ok && int64(len(b)) <= e.Size {
		rr.spans = append(rr.spans, span{e.Size - int64(len(b)), b})
	} else {
		c.log("    reading the file list of %s", zipName)
		n := min(int64(tailSize), e.Size)
		b, err := rr.fetch(e.Size-n, n)
		if err != nil {
			return nil, nil, err
		}
		rr.spans = append(rr.spans, span{e.Size - n, b})
		c.cacheWrite(tailKey, b)
	}
	zr, err := zip.NewReader(rr, e.Size)
	if rr.err != nil {
		return nil, nil, rr.err
	}
	if err != nil {
		return nil, nil, fmt.Errorf("%s on archive.org is not a readable zip: %w", zipName, err)
	}
	c.open = &openZip{name: key, zr: zr, rr: rr}
	return zr, rr, nil
}

type openZip struct {
	name string
	zr   *zip.Reader
	rr   *rangeReader
}

func findCRC(zr *zip.Reader, crc uint32) *zip.File {
	for _, f := range zr.File {
		if f.CRC32 == crc {
			return f
		}
	}
	return nil
}

// findName also accepts "<anything>/<name>": the merged-set layout.
func findName(zr *zip.Reader, name string) *zip.File {
	for _, f := range zr.File {
		if strings.EqualFold(f.Name, name) || strings.EqualFold(path.Base(f.Name), name) {
			return f
		}
	}
	return nil
}

// readFile fetches one file's compressed bytes and unpacks them.
func (c *Client) readFile(rr *rangeReader, f *zip.File) ([]byte, error) {
	if f.UncompressedSize64 > build.MaxROM || f.CompressedSize64 > build.MaxROM {
		return nil, fmt.Errorf("%s in %s is too big for an arcade ROM", f.Name, rr.name)
	}
	off, err := f.DataOffset()
	if err == nil && f.CompressedSize64 > 0 {
		if !rr.holds(off, int64(f.CompressedSize64)) {
			c.log("    downloading %s (%s)", f.Name, rr.name)
		}
		_, err = rr.bytes(off, int(f.CompressedSize64), rr.ahead)
	}
	if rr.err != nil {
		return nil, rr.err
	}
	if err != nil {
		return nil, fmt.Errorf("%s in %s: %w", f.Name, rr.name, err)
	}
	b, err := unpack(f, rr.name)
	if rr.err != nil {
		return nil, rr.err
	}
	return b, err
}

func (r *rangeReader) holds(off, n int64) bool {
	for _, s := range r.spans {
		if off >= s.off && off+n <= s.off+int64(len(s.b)) {
			return true
		}
	}
	return false
}

func (c *Client) chunk() int64 {
	if c.Chunk > 0 {
		return c.Chunk
	}
	return min(defaultChunk, c.safeResponse())
}

// unpack reads a file from a zip; the zip reader checks the CRC.
func unpack(f *zip.File, zipName string) ([]byte, error) {
	if f.UncompressedSize64 > build.MaxROM || f.CompressedSize64 > build.MaxROM {
		return nil, fmt.Errorf("%s in %s is too big for an arcade ROM", f.Name, zipName)
	}
	rc, err := f.Open()
	if err != nil {
		return nil, fmt.Errorf("%s in %s: %w", f.Name, zipName, err)
	}
	defer rc.Close()
	// the limit guards against a header that understates the real size
	b, err := io.ReadAll(io.LimitReader(rc, build.MaxROM+1))
	if err != nil {
		return nil, fmt.Errorf("%s in %s: %w", f.Name, zipName, err)
	}
	if len(b) > build.MaxROM {
		return nil, fmt.Errorf("%s in %s is too big for an arcade ROM", f.Name, zipName)
	}
	return b, nil
}
