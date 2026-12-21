// Package archive fetches the files an MRA needs from MAME sets on archive.org.
// For each part it tries, in order:
//  1. the local cache;
//  2. archive.org's one-file download, /download/<item>/<path to zip>/<file>;
//  3. the zip's file list, read with Range requests and searched by CRC (for
//     files renamed between MAME versions), then only that file's bytes.
//
// Zip paths come from the item's metadata (/metadata/<item>), since sets are
// often nested in folders inside the item.
package archive

import (
	"archive/zip"
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mattpannella/pocket-plugin-rom-builder/internal/build"
	"github.com/mattpannella/pocket-plugin-rom-builder/internal/mra"
	"github.com/mattpannella/pocket-plugin-rom-builder/internal/wfs"
)

const DefaultBase = "https://archive.org"

// non-merged MAME set
const DefaultItem = "mame-0.260-roms-non-merged"

// a merged mame set
var DefaultItems = []string{DefaultItem, "MAME_0.224_ROMs_merged"}

var ErrNotFound = build.ErrNotFound

type Response struct {
	Status int
	Body   []byte
}

type HTTP interface {
	Get(url string, headers map[string]string) (Response, error)
}

type entry struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
}

type Stats struct {
	Requests  int
	Bytes     int64
	CacheHits int
}

func (s *Stats) Add(o Stats) {
	s.Requests += o.Requests
	s.Bytes += o.Bytes
	s.CacheHits += o.CacheHits
}

type Client struct {
	Base        string
	Item        string
	Cache       string // "" keeps everything in memory
	HTTP        HTTP
	Log         func(string)
	Chunk       int64
	DirectLimit int64 // 0 = defaultDirectLimit
	Sleep       func(time.Duration)

	Stats Stats

	index    map[string]entry // by lower-case zip name
	indexErr error            // kept so a missing item is only asked about once
	mem      map[string][]byte
	open     *openZip // the zip read last, kept to serve its other parts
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
// load (429, 502-504) or that failed outright (timeout, dropped connection).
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

		serverBusy := (r.Status == 429 || r.Status == 502 || r.Status == 503 || r.Status == 504) && !memberMissing(r)
		busy := err != nil || serverBusy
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

var unsafeChars = strings.NewReplacer(
	"/", "_", "\\", "_", ":", "_", "*", "_", "?", "_", `"`, "_", "<", "_", ">", "_", "|", "_")

func safe(name string) string {
	s := unsafeChars.Replace(name)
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

// LoadIndex treats an item that doesn't exist or holds no zips as having none
// of the files (ErrNotFound), so a Chain moves on to the next archive.
func (c *Client) LoadIndex() error {
	if c.index != nil || c.indexErr != nil {
		return c.indexErr
	}
	c.indexErr = c.loadIndex()
	if errors.Is(c.indexErr, ErrNotFound) {
		c.log("    warning: %v; skipping it", c.indexErr)
	}
	return c.indexErr
}

func (c *Client) loadIndex() error {
	if data, ok := c.cacheRead("index.json"); ok {
		var idx map[string]entry
		if json.Unmarshal(data, &idx) == nil && len(idx) > 0 {
			c.index = idx
			return nil
		}
	}
	c.log("Downloading the file list of archive.org item %s...", c.item())
	if c.Cache != "" {
		c.log("    (it's large, so this can take a minute; it is saved for later runs)")
	}
	r, err := c.get(c.base()+"/metadata/"+url.PathEscape(c.item()), nil)
	if err != nil {
		return fmt.Errorf("could not reach archive.org: %w", err)
	}
	if r.Status == 404 {
		return fmt.Errorf("archive.org has no item %s (check archive_items in config.json): %w", c.item(), ErrNotFound)
	}
	if r.Status != 200 {
		return fmt.Errorf("archive.org returned %d for the item %s", r.Status, c.item())
	}
	idx, err := parseMetadata(r.Body)
	if err != nil {
		return fmt.Errorf("archive.org item %s: %w", c.item(), err)
	}
	c.index = idx
	if data, err := json.Marshal(idx); err == nil {
		c.cacheWrite("index.json", data)
	}
	return nil
}

type metaFile struct {
	Name string `json:"name"`
	Size string `json:"size"`
}

func parseMetadata(body []byte) (map[string]entry, error) {
	var meta struct {
		Files []metaFile `json:"files"`
	}
	if err := json.Unmarshal(body, &meta); err != nil {
		return nil, fmt.Errorf("unreadable metadata: %w", err)
	}
	idx := map[string]entry{}
	// prefer the shallowest path when a zip name appears more than once
	slices.SortStableFunc(meta.Files, func(a, b metaFile) int {
		return cmp.Compare(strings.Count(a.Name, "/"), strings.Count(b.Name, "/"))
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
		// archive.org answers 200 with "{}" for an item that doesn't exist
		return nil, fmt.Errorf("no zip files found (check archive_items in config.json): %w", ErrNotFound)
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

// Fetch matches by CRC first and by name only when no zip has the CRC. A name
// written the merged-set way, "clone/file", is first looked for as "file" in
// "clone.zip", where non-merged and split sets keep it.
func (c *Client) Fetch(p mra.Part) ([]byte, error) {
	dir, file, ok := strings.Cut(p.Name, "/")
	mergedName := ok && dir != "" && file != "" && !strings.Contains(file, "/")
	if mergedName {
		alt := p
		alt.Zips, alt.Name = []string{dir + ".zip"}, file
		b, err := c.fetch(alt)
		if err == nil {
			return b, nil
		}
		if !errors.Is(err, ErrNotFound) {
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

	for _, z := range known {
		if b, ok := c.cacheRead(memberKey(z, p)); ok && matches(b, p) {
			c.Stats.CacheHits++
			return b, nil
		}
	}

	var byName []byte
	for _, z := range known {
		if p.Name == "" || !c.direct(z) {
			continue
		}
		c.log("    downloading %s (%s)", p.Name, z)
		b, err := c.fetchMember(z, p.Name)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if matches(b, p) {
			c.cacheWrite(memberKey(z, p), b)
			return b, nil
		}
		if byName == nil {
			byName = b
		}
	}

	for _, z := range known {
		direct := c.direct(z)
		if direct && !p.HasCRC {
			continue
		}
		zr, rr, err := c.remoteZip(z)
		if errors.Is(err, errSizeUnknown) {
			continue
		}
		if err != nil {
			return nil, err
		}
		var f *zip.File
		if p.HasCRC {
			f = findCRC(zr, p.CRC)
		}
		if f == nil && !direct && byName == nil && p.Name != "" {
			f = findName(zr, p.Name)
		}
		if f == nil {
			continue
		}
		b, err := c.readFile(rr, f)
		if err != nil {
			return nil, err
		}
		if matches(b, p) {
			c.cacheWrite(memberKey(z, p), b)
			return b, nil
		}
		byName = b
	}

	// last resort: a file with the right name but another CRC
	if byName != nil {
		c.log("    warning: %s has crc %08x, not %08x as the MRA expects; using it anyway",
			p.Name, crc32.ChecksumIEEE(byName), p.CRC)
		return byName, nil
	}
	return nil, fmt.Errorf("%s: %w in %s", p, ErrNotFound, c.item())
}

// direct reports whether a zip's files can come from archive.org's one-file
// download. A zip of unknown size can't be read with Range requests, so it
// is tried this way too.
func (c *Client) direct(zipName string) bool {
	limit := c.DirectLimit
	if limit <= 0 {
		limit = defaultDirectLimit
	}
	return c.index[strings.ToLower(zipName)].Size <= limit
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
		return nil, fmt.Errorf("%s is not in %s: %w", member, zipName, ErrNotFound)
	default:
		return nil, fmt.Errorf("archive.org returned %d for %s/%s", r.Status, zipName, member)
	}
}

func CacheDir(root, item string) string {
	if item == "" {
		item = DefaultItem
	}
	return root + "/" + safe(item)
}

// Chain tries archives in order. Only "not found" moves on to the next one; a
// network error is returned as is.
type Chain []*Client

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

// Kinds reads each archive's kind from its item name.
func (ch Chain) Kinds() []string {
	out := make([]string, len(ch))
	for i, c := range ch {
		out[i] = mra.NormalizeSetKind(c.item())
	}
	return out
}

// ForTypes shares the same clients, so caches and counters are shared too.
func (ch Chain) ForTypes(types []string) build.Source {
	want := map[string]bool{}
	for _, t := range types {
		want[t] = true
	}
	var first, rest Chain
	for _, c := range ch {
		if want[mra.NormalizeSetKind(c.item())] {
			first = append(first, c)
		} else {
			rest = append(rest, c)
		}
	}
	return append(first, rest...)
}

// TakeStats returns the traffic since the last call.
func (ch Chain) TakeStats() Stats {
	var s Stats
	for _, c := range ch {
		s.Add(c.Stats)
		c.Stats = Stats{}
	}
	return s
}

func ParseItems(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' || r == '\n' })
}
