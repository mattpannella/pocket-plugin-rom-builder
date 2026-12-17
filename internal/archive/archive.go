// Package archive fetches the files an MRA needs from a MAME ROM set hosted on
// archive.org.
//
// For each part it tries, in order:
//  1. the local cache (members by CRC, or a whole zip downloaded earlier);
//  2. a member fetch: archive.org serves one file from inside a zip at
//     /download/<item>/<path to zip>/<member>, so most parts cost a few KB;
//  3. the whole zip, downloaded in Range chunks and searched by CRC (for files
//     renamed between MAME versions), then by name.
//
// Zip paths come from the item's metadata (/metadata/<item>), since sets are
// often nested in folders inside the item.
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
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/mattpannella/pocket-plugin-rom-builder/internal/build"
	"github.com/mattpannella/pocket-plugin-rom-builder/internal/mra"
	"github.com/mattpannella/pocket-plugin-rom-builder/internal/wfs"
)

// DefaultBase is archive.org.
const DefaultBase = "https://archive.org"

// DefaultItem is a non-merged MAME set: every zip holds all of its game's
// files, so the zip an MRA names has each part under its plain name.
const DefaultItem = "mame-0.260-roms-non-merged"

// DefaultItems are the archives tried in order. The fallback is a merged set
// close to MAME 0.220, the version most MiSTer MRAs were written for: it has
// files that later versions renamed or dropped, and the merged layout some
// MRAs assume (clone files inside the parent's zip).
var DefaultItems = []string{DefaultItem, "MAME_0.224_ROMs_merged"}

// ErrNotFound is wrapped by Fetch errors that mean "this archive doesn't have
// the file" (as opposed to a network failure).
var ErrNotFound = errors.New("not found")

// DefaultChunk is the Range size for whole-zip downloads; hosts buffer
// responses in memory, so big files are fetched piecewise.
const DefaultChunk = 8 << 20

// Response is an HTTP response.
type Response struct {
	Status int
	Body   []byte
}

// HTTP performs GET requests (Extism's host HTTP in the plugin, net/http in tests).
type HTTP interface {
	Get(url string, headers map[string]string) (Response, error)
}

type entry struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
}

// Stats counts network traffic, for the summary.
type Stats struct {
	Requests  int
	Bytes     int64
	CacheHits int
	WholeZips int
}

// Client resolves parts against one archive.org item.
type Client struct {
	Base  string // default DefaultBase
	Item  string // default DefaultItem
	Cache string // guest dir for the cache ("" keeps everything in memory)
	HTTP  HTTP
	Log   func(string)
	Chunk int64 // default DefaultChunk
	// Sleep waits between retries (default time.Sleep).
	Sleep func(time.Duration)

	Stats Stats

	index map[string]entry // lower-case zip file name → location
	mem   map[string][]byte
}

func (c *Client) base() string {
	if c.Base == "" {
		return DefaultBase
	}
	return strings.TrimRight(c.Base, "/")
}

func (c *Client) item() string {
	if c.Item == "" {
		return DefaultItem
	}
	return c.Item
}

func (c *Client) log(format string, args ...any) {
	if c.Log != nil {
		c.Log(fmt.Sprintf(format, args...))
	}
}

// retryDelays are the waits before retrying a request archive.org refused for
// load (429, 502-504) or that failed outright (timeout, dropped connection). It rate-limits bursts of small requests.
var retryDelays = []time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second}

func (c *Client) get(u string, headers map[string]string) (Response, error) {
	sleep := c.Sleep
	if sleep == nil {
		sleep = time.Sleep
	}
	for attempt := 0; ; attempt++ {
		c.Stats.Requests++
		r, err := c.HTTP.Get(u, headers)
		if err == nil {
			c.Stats.Bytes += int64(len(r.Body))
		}
		// timeouts and dropped connections are retried like a busy server
		busy := err != nil || ((r.Status == 429 || r.Status == 502 || r.Status == 503 || r.Status == 504) && !memberMissing(r))
		if !busy || attempt >= len(retryDelays) {
			return r, err
		}
		if attempt == 0 {
			if err != nil {
				c.log("    archive.org didn't answer (%v); retrying...", err)
			} else {
				c.log("    archive.org is busy (%d); retrying...", r.Status)
			}
		}
		sleep(retryDelays[attempt])
	}
}

// --- cache -----------------------------------------------------------------

func (c *Client) cachePath(parts ...string) string {
	return c.Cache + "/" + strings.Join(parts, "/")
}

func (c *Client) cacheRead(key string) ([]byte, bool) {
	if c.Cache == "" {
		b, ok := c.mem[key]
		return b, ok
	}
	b, err := wfs.ReadFile(c.cachePath(key))
	return b, err == nil
}

func (c *Client) cacheWrite(key string, data []byte) {
	if c.Cache == "" {
		if c.mem == nil {
			c.mem = map[string][]byte{}
		}
		c.mem[key] = data
		return
	}
	if _, err := wfs.WriteFileAtomic(c.cachePath(key), data); err != nil {
		c.log("    (could not cache %s: %v)", key, err)
	}
}

// safe turns a zip or member name into one path segment.
func safe(name string) string {
	r := strings.NewReplacer("/", "_", "\\", "_", ":", "_", "*", "_", "?", "_", `"`, "_", "<", "_", ">", "_", "|", "_")
	s := r.Replace(name)
	if s == "." || s == ".." || s == "" {
		s = "_" + s
	}
	return s
}

func memberKey(zipName string, p mra.Part) string {
	if p.HasCRC {
		return "members/" + safe(strings.ToLower(zipName)) + "/" + fmt.Sprintf("%08x", p.CRC)
	}
	return "members/" + safe(strings.ToLower(zipName)) + "/name-" + safe(p.Name)
}

func zipKey(zipName string) string { return "zips/" + safe(strings.ToLower(zipName)) }

// --- index -----------------------------------------------------------------

// LoadIndex reads the item's file list (cached after the first run).
func (c *Client) LoadIndex() error {
	if c.index != nil {
		return nil
	}
	if data, ok := c.cacheRead("index.json"); ok {
		var idx map[string]entry
		if json.Unmarshal(data, &idx) == nil && len(idx) > 0 {
			c.index = idx
			return nil
		}
	}
	c.log("Reading the file list of archive.org item %s...", c.item())
	r, err := c.get(c.base()+"/metadata/"+url.PathEscape(c.item()), nil)
	if err != nil {
		return fmt.Errorf("could not reach archive.org: %w", err)
	}
	if r.Status != 200 {
		return fmt.Errorf("archive.org returned %d for the item %s", r.Status, c.item())
	}
	idx, err := parseMetadata(r.Body)
	if err != nil {
		return fmt.Errorf("item %s: %w", c.item(), err)
	}
	c.index = idx
	if data, err := json.Marshal(idx); err == nil {
		c.cacheWrite("index.json", data)
	}
	return nil
}

func parseMetadata(body []byte) (map[string]entry, error) {
	var meta struct {
		Files []struct {
			Name string `json:"name"`
			Size string `json:"size"`
		} `json:"files"`
	}
	if err := json.Unmarshal(body, &meta); err != nil {
		return nil, fmt.Errorf("unreadable metadata: %w", err)
	}
	idx := map[string]entry{}
	// Prefer the shallowest path when a zip name appears more than once.
	sort.SliceStable(meta.Files, func(i, j int) bool {
		return strings.Count(meta.Files[i].Name, "/") < strings.Count(meta.Files[j].Name, "/")
	})
	for _, f := range meta.Files {
		if !strings.EqualFold(path.Ext(f.Name), ".zip") {
			continue
		}
		key := strings.ToLower(path.Base(f.Name))
		if _, dup := idx[key]; dup {
			continue
		}
		size, _ := strconv.ParseInt(f.Size, 10, 64)
		idx[key] = entry{Path: f.Name, Size: size}
	}
	if len(idx) == 0 {
		return nil, fmt.Errorf("no zip files found (is it a MAME ROM set?)")
	}
	return idx, nil
}

func escapePath(p string) string {
	segs := strings.Split(p, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return strings.Join(segs, "/")
}

func (c *Client) zipURL(e entry) string {
	return c.base() + "/download/" + url.PathEscape(c.item()) + "/" + escapePath(e.Path)
}

// --- fetching --------------------------------------------------------------

// Fetch returns the bytes of one part. It looks in the part's zips in order,
// matching by CRC first and by name only when no zip has the CRC.
//
// A name written the merged-set way, "clone/file" (the clone's file kept in a
// folder of the parent's zip), is first looked for as "file" in "clone.zip",
// where non-merged and split sets keep it.
func (c *Client) Fetch(p mra.Part) ([]byte, error) {
	if dir, file, ok := strings.Cut(p.Name, "/"); ok && dir != "" && file != "" && !strings.Contains(file, "/") {
		alt := p
		alt.Zips, alt.Name = []string{dir + ".zip"}, file
		if b, err := c.fetch(alt); err == nil {
			return b, nil
		} else if !errors.Is(err, ErrNotFound) {
			return nil, err
		}
	}
	return c.fetch(p)
}

func (c *Client) fetch(p mra.Part) ([]byte, error) {
	if err := c.LoadIndex(); err != nil {
		return nil, err
	}
	var known []string
	for _, z := range p.Zips {
		if _, ok := c.index[strings.ToLower(z)]; ok {
			known = append(known, z)
		}
	}
	if len(known) == 0 {
		return nil, fmt.Errorf("%s: none of %s is in %s: %w", p.Name, strings.Join(p.Zips, ", "), c.item(), ErrNotFound)
	}

	// 1. cache
	for _, z := range known {
		if b, ok := c.cacheRead(memberKey(z, p)); ok && matches(b, p) {
			c.Stats.CacheHits++
			return b, nil
		}
	}
	for _, z := range known {
		if b, ok := c.fromCachedZip(z, p, true); ok {
			c.Stats.CacheHits++
			c.cacheWrite(memberKey(z, p), b)
			return b, nil
		}
	}

	// 2. member fetch by name
	var byName []byte
	for _, z := range known {
		if p.Name == "" {
			break
		}
		b, err := c.fetchMember(z, p.Name)
		if err != nil {
			return nil, err
		}
		if b == nil {
			continue
		}
		if matches(b, p) {
			c.cacheWrite(memberKey(z, p), b)
			return b, nil
		}
		if byName == nil {
			byName = b
		}
	}

	// 3. whole zips, by CRC
	if p.HasCRC {
		for _, z := range known {
			if err := c.downloadZip(z); err != nil {
				return nil, err
			}
			if b, ok := c.fromCachedZip(z, p, false); ok {
				c.cacheWrite(memberKey(z, p), b)
				return b, nil
			}
		}
	}

	// 4. Name fallback: a file with the right name but another CRC
	if byName != nil {
		c.log("    warning: %s has crc %08x, not %08x as the MRA expects; using it anyway", p.Name, crc32.ChecksumIEEE(byName), p.CRC)
		return byName, nil
	}
	for _, z := range known {
		if b, ok := c.fromCachedZip(z, mra.Part{Name: p.Name}, true); ok {
			return b, nil
		}
	}
	return nil, fmt.Errorf("%s: %w in %s", p, ErrNotFound, c.item())
}

func matches(b []byte, p mra.Part) bool {
	return !p.HasCRC || crc32.ChecksumIEEE(b) == p.CRC
}

// memberMissing recognises archive.org's answer for a file that isn't in the
// zip: a 503 (not a 404) whose body reports unzip's "no matching files" exit
// status, 11. It must not be retried like a real 503.
func memberMissing(r Response) bool {
	return r.Status == 503 && bytes.Contains(r.Body, []byte("exit status: 11"))
}

// fetchMember gets one file out of a zip on archive.org; nil, nil means "not there".
func (c *Client) fetchMember(zipName, member string) ([]byte, error) {
	e := c.index[strings.ToLower(zipName)]
	r, err := c.get(c.zipURL(e)+"/"+url.PathEscape(member), nil)
	if err != nil {
		return nil, fmt.Errorf("could not download %s/%s: %w", zipName, member, err)
	}
	switch {
	case r.Status == 200:
		return r.Body, nil
	case memberMissing(r) || r.Status == 404:
		return nil, nil
	default:
		return nil, fmt.Errorf("archive.org returned %d for %s/%s", r.Status, zipName, member)
	}
}

// downloadZip stores a whole zip in the cache, fetched in Range chunks.
func (c *Client) downloadZip(zipName string) error {
	key := zipKey(zipName)
	if c.Cache == "" {
		if _, ok := c.mem[key]; ok {
			return nil
		}
	} else if wfs.Exists(c.cachePath(key)) {
		return nil
	}
	e := c.index[strings.ToLower(zipName)]
	chunk := c.Chunk
	if chunk <= 0 {
		chunk = DefaultChunk
	}
	c.Stats.WholeZips++
	c.log("    downloading %s (%s)...", zipName, mib(e.Size))

	var buf bytes.Buffer
	for off := int64(0); e.Size == 0 || off < e.Size; {
		var headers map[string]string
		if e.Size > 0 {
			end := min(off+chunk, e.Size) - 1
			headers = map[string]string{"Range": fmt.Sprintf("bytes=%d-%d", off, end)}
		}
		r, err := c.get(c.zipURL(e), headers)
		if err != nil {
			return fmt.Errorf("could not download %s: %w", zipName, err)
		}
		if r.Status == 200 && off == 0 {
			buf.Write(r.Body) // server ignored Range: we have it all
			break
		}
		if r.Status != 206 || len(r.Body) == 0 {
			return fmt.Errorf("archive.org returned %d for %s", r.Status, zipName)
		}
		buf.Write(r.Body)
		off += int64(len(r.Body))
		if e.Size > chunk {
			c.log("    %s: %s of %s", zipName, mib(off), mib(e.Size))
		}
	}
	if e.Size > 0 && int64(buf.Len()) != e.Size {
		return fmt.Errorf("%s: got %d bytes, expected %d", zipName, buf.Len(), e.Size)
	}
	if _, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len())); err != nil {
		return fmt.Errorf("%s: downloaded file is not a valid zip: %w", zipName, err)
	}
	c.cacheWrite(key, buf.Bytes())
	return nil
}

// fromCachedZip finds a part in a downloaded zip: by CRC, or by name when
// byName is set (also accepting "<anything>/<name>", the merged-set layout).
func (c *Client) fromCachedZip(zipName string, p mra.Part, byName bool) ([]byte, bool) {
	data, ok := c.cacheRead(zipKey(zipName))
	if !ok {
		return nil, false
	}
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, false
	}
	var pick *zip.File
	for _, f := range zr.File {
		if p.HasCRC && f.CRC32 == p.CRC {
			pick = f
			break
		}
	}
	if pick == nil && byName {
		for _, f := range zr.File {
			if strings.EqualFold(f.Name, p.Name) || strings.EqualFold(path.Base(f.Name), p.Name) {
				pick = f
				break
			}
		}
	}
	if pick == nil {
		return nil, false
	}
	rc, err := pick.Open()
	if err != nil {
		return nil, false
	}
	defer rc.Close()
	b, err := io.ReadAll(rc)
	if err != nil {
		return nil, false
	}
	return b, true
}

func mib(n int64) string {
	if n <= 0 {
		return "size unknown"
	}
	if n < 1<<20 {
		return fmt.Sprintf("%d KiB", (n+1023)/1024)
	}
	return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
}

// CacheDir is the cache folder for an item under root (e.g. "host/cache").
func CacheDir(root, item string) string {
	if item == "" {
		item = DefaultItem
	}
	return root + "/" + safe(item)
}

// Chain tries several archives in order: a part comes from the first archive
// that has it. Files are matched by CRC, so which archive a file came from
// doesn't matter. Only "not found" moves on to the next archive; any other
// error (network, archive.org down) is returned as is.
type Chain []*Client

// Fetch implements build.Source.
func (ch Chain) Fetch(p mra.Part) ([]byte, error) {
	var first error
	for _, c := range ch {
		b, err := c.Fetch(p)
		if err == nil {
			return b, nil
		}
		if !errors.Is(err, ErrNotFound) {
			return nil, err
		}
		if first == nil {
			first = err
		}
	}
	if first == nil {
		return nil, fmt.Errorf("%s: no archives configured: %w", p, ErrNotFound)
	}
	if len(ch) > 1 {
		return nil, fmt.Errorf("%s: %w in any of the %d archives", p, ErrNotFound, len(ch))
	}
	return nil, first
}

// Kinds implements build.SetKinds: each archive's kind, from its item name.
func (ch Chain) Kinds() []string {
	out := make([]string, len(ch))
	for i, c := range ch {
		out[i] = mra.SetKind(c.item())
	}
	return out
}

// ForTypes implements build.SetKinds: the same archives (sharing caches and
// counters), those of the given kinds first.
func (ch Chain) ForTypes(types []string) build.Source {
	want := map[string]bool{}
	for _, t := range types {
		want[t] = true
	}
	var first, rest Chain
	for _, c := range ch {
		if want[mra.SetKind(c.item())] {
			first = append(first, c)
		} else {
			rest = append(rest, c)
		}
	}
	return append(first, rest...)
}

// TakeStats returns the traffic of every archive since the last call.
func (ch Chain) TakeStats() Stats {
	var s Stats
	for _, c := range ch {
		s.Requests += c.Stats.Requests
		s.Bytes += c.Stats.Bytes
		s.CacheHits += c.Stats.CacheHits
		s.WholeZips += c.Stats.WholeZips
		c.Stats = Stats{}
	}
	return s
}

// ParseItems reads an archive list: comma- or whitespace-separated item names.
func ParseItems(s string) []string {
	var out []string
	for _, f := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' || r == '\n' }) {
		out = append(out, f)
	}
	return out
}
