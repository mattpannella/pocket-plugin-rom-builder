// Package archive fetches the files an MRA needs from MAME sets on archive.org.
// Each request for the necessary files:
//   - a zip up to wholeLimit is downloaded once and cached
//   - a large zip is read with http range requests: file list, then the
//     files bytes, reading ahead in a non-merged set, which needs most of a
//     game's zip
//   - a zip archive.org gives no size one file at a time
//
// match files by crc first , then by name.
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
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mattpannella/pocket-plugin-rom-builder/internal/build"
	"github.com/mattpannella/pocket-plugin-rom-builder/internal/mra"
	"github.com/mattpannella/pocket-plugin-rom-builder/internal/wfs"
)

const DefaultBase = "https://archive.org"

const DefaultItem = "retroautomate"

const NonMergedItem = "mame-roms-non-merged"

var DefaultItems = []string{DefaultItem, NonMergedItem}

var PreviousDefaultItems = []string{"mame-0.260-roms-non-merged", "MAME_0.224_ROMs_merged"}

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
	WholeLimit  int64 // zips up to this size are downloaded whole; 0 = by kind of set
	MaxResponse int64 // the host's HTTP response limit; 0 = DefaultMaxResponse
	Sleep       func(time.Duration)

	Stats Stats

	index      map[string]entry // by lower-case zip name
	indexErr   error            // kept so a missing item is only asked about once
	indexFresh bool             // downloaded this run, not read from the cache
	mem        map[string][]byte
	open       *openZip    // the zip read with ranges last, kept to serve its other parts
	wholes     []*wholeZip // zips downloaded whole, most recently used first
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

func zipCacheKey(dir, key string, e entry) string {
	id := crc32.ChecksumIEEE([]byte(e.Path + "\x00" + strconv.FormatInt(e.Size, 10)))
	return fmt.Sprintf("%s/%08x-%s", dir, id, safe(key))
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
			stamp, _ := c.cacheRead("index-updated")
			if c.indexCurrent(string(stamp)) {
				c.index = idx
				return nil
			}
			c.log("The file list of archive.org item %s has changed.", c.item())
			if err := c.downloadIndex(); err != nil {
				c.log("    warning: %v; using the saved file list", err)
				c.index = idx
			}
			return nil
		}
	}
	return c.downloadIndex()
}

// indexCurrent reports whether the item is unchanged since its file list was
// cached, by its item_last_updated (a 20-byte answer). It is asked once,
// without retries: when it can't be had, offline say, the cached list is used.
func (c *Client) indexCurrent(stamp string) bool {
	if stamp == "" {
		return false
	}
	c.Stats.Requests++
	r, err := c.HTTP.Get(c.base()+"/metadata/"+url.PathEscape(c.item())+"/item_last_updated", nil)
	if err != nil || r.Status != 200 {
		return true
	}
	var v struct {
		Result *int64 `json:"result"`
	}
	if json.Unmarshal(r.Body, &v) != nil || v.Result == nil {
		return true
	}
	return strconv.FormatInt(*v.Result, 10) == stamp
}

// refreshIndex downloads a cached file list again, at most once a run, when a
// zip it names has gone: the item was reorganised since.
func (c *Client) refreshIndex() bool {
	if c.indexFresh {
		return false
	}
	c.log("    %s has moved files; downloading its file list again...", c.item())
	old := c.index
	if err := c.downloadIndex(); err != nil {
		c.log("    warning: %v; keeping the saved file list", err)
		c.index, c.indexFresh = old, true
		return false
	}
	c.open, c.wholes = nil, nil
	return true
}

func (c *Client) downloadIndex() error {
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
	c.index, c.indexFresh = idx, true
	if data, err := json.Marshal(idx); err == nil {
		c.cacheWrite("index.json", data)
		var meta struct {
			Updated int64 `json:"item_last_updated"`
		}
		_ = json.Unmarshal(r.Body, &meta)
		// "0" when unknown, so a later run keeps the list instead of
		// downloading it every time
		c.cacheWrite("index-updated", []byte(strconv.FormatInt(meta.Updated, 10)))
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
	// when a zip name appears more than once, prefer MAME's over HBMAME's,
	// then the newest update, then the shallowest path
	slices.SortStableFunc(meta.Files, func(a, b metaFile) int {
		if c := cmp.Compare(isHBMAME(a.Name), isHBMAME(b.Name)); c != 0 {
			return c
		}
		if c := cmp.Compare(updateRank(b.Name), updateRank(a.Name)); c != 0 {
			return c
		}
		return cmp.Compare(strings.Count(a.Name, "/"), strings.Count(b.Name, "/"))
	})
	for _, f := range meta.Files {
		if !strings.EqualFold(path.Ext(f.Name), ".zip") {
			continue
		}
		size, _ := strconv.ParseInt(f.Size, 10, 64)
		e := entry{Path: f.Name, Size: size}
		base := strings.ToLower(path.Base(f.Name))
		if _, dup := idx[base]; !dup {
			idx[base] = e
		}
		// MRAs name HBMAME zips as "hbmame/x.zip"
		if isHBMAME(f.Name) == 1 {
			if _, dup := idx["hbmame/"+base]; !dup {
				idx["hbmame/"+base] = e
			}
		}
	}
	if len(idx) == 0 {
		// archive.org answers 200 with "{}" for an item that doesn't exist
		return nil, fmt.Errorf("no zip files found (check archive_items in config.json): %w", ErrNotFound)
	}
	return idx, nil
}

var updateFolder = regexp.MustCompile(`\(v\d+\.\d+ to v(\d+)\.(\d+)\) - Update`)

// updateRank is the MAME version a zip in a folder like "MAME ROMs
// (non-merged) (v0.288 to v0.289) - Update" brings the set to (289), or 0
// outside one. Such an item's main folder holds an older set: a zip that
// changed since is newer in the latest update that has it (MAME 0.289 fixed
// 315-5711.bin, which only the 0.289 update's swa.zip has).
func updateRank(name string) int {
	m := updateFolder.FindStringSubmatch(path.Dir(name))
	if m == nil {
		return 0
	}
	major, _ := strconv.Atoi(m[1])
	minor, _ := strconv.Atoi(m[2])
	return major*1000 + minor
}

// isHBMAME is 1 for a zip in an hbmame folder, else 0 (sorted MAME first).
func isHBMAME(name string) int {
	for _, seg := range strings.Split(strings.ToLower(path.Dir(name)), "/") {
		if seg == "hbmame" {
			return 1
		}
	}
	return 0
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
	b, err := c.fetchAny(p)
	if errors.Is(err, errGone) && c.refreshIndex() {
		return c.fetchAny(p)
	}
	return b, err
}

// errGone is a zip the cached file list names that archive.org no longer has.
// It is ErrNotFound, so the next archive is tried when the refreshed file
// list doesn't help.
var errGone = fmt.Errorf("no longer there: %w", ErrNotFound)

func (c *Client) fetchAny(p mra.Part) ([]byte, error) {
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

	// files cached one by one, by range reads and by older versions
	for _, z := range known {
		if b, ok := c.cacheRead(memberKey(z, p)); ok && matches(b, p) {
			c.Stats.CacheHits++
			return b, nil
		}
	}

	var byName []byte
	for _, z := range known {
		b, named, err := c.fromZip(z, p)
		if err != nil {
			return nil, err
		}
		if b != nil {
			return b, nil
		}
		if byName == nil {
			byName = named
		}
	}

	// last resort: a file with the right name but another CRC
	if byName != nil {
		c.log("    warning: %s has crc %08x, not %08x as the MRA expects; using it anyway",
			p.Name, crc32.ChecksumIEEE(byName), p.CRC)
		return byName, nil
	}
	return nil, fmt.Errorf("%s: %w in %s", p, ErrNotFound, c.item())
}

// fromZip returns the part from one zip, or else a file there with the
// part's name but another CRC (named), or neither.
func (c *Client) fromZip(z string, p mra.Part) (match, named []byte, err error) {
	size := c.index[strings.ToLower(z)].Size
	switch {
	case size <= 0:
		// no size: no Range requests, and it may be too big to download whole
		if p.Name == "" {
			return nil, nil, nil
		}
		c.log("    downloading %s (%s)", p.Name, z)
		b, err := c.fetchMember(z, p.Name)
		if errors.Is(err, ErrNotFound) {
			return nil, nil, nil
		}
		if err != nil {
			return nil, nil, err
		}
		if !matches(b, p) {
			return nil, b, nil
		}
		c.cacheWrite(memberKey(z, p), b)
		return b, nil, nil
	case size <= c.wholeLimit():
		w, err := c.wholeZip(z, size)
		if err != nil {
			return nil, nil, err
		}
		match, named, err = pick(w.zr, p, func(f *zip.File) ([]byte, error) { return unpack(f, z) })
		if match != nil && w.cached {
			c.Stats.CacheHits++
		}
		return match, named, err
	default:
		zr, rr, err := c.remoteZip(z)
		if err != nil {
			return nil, nil, err
		}
		match, named, err = pick(zr, p, func(f *zip.File) ([]byte, error) { return c.readFile(rr, f) })
		if match != nil {
			c.cacheWrite(memberKey(z, p), match)
		}
		return match, named, err
	}
}

// pick finds the part in a zip by CRC, or by name when the CRC isn't there.
func pick(zr *zip.Reader, p mra.Part, read func(*zip.File) ([]byte, error)) (match, named []byte, err error) {
	if p.HasCRC {
		if f := findCRC(zr, p.CRC); f != nil {
			b, err := read(f)
			return b, nil, err
		}
	}
	if p.Name == "" {
		return nil, nil, nil
	}
	f := findName(zr, p.Name)
	if f == nil {
		return nil, nil, nil
	}
	b, err := read(f)
	if err != nil {
		return nil, nil, err
	}
	if matches(b, p) {
		return b, nil, nil
	}
	return nil, b, nil
}

// wholeLimit is the largest zip downloaded whole. A non-merged zip holds just
// one game, which needs nearly all of it. The main source's zips are merged, but
// one game's Range requests still cost more: Street Fighter II took 53
// requests and about a minute, against 10 s for all 30 MB of sf2.zip. A zip
// from another set may hold many games, so only small ones come whole.
func (c *Client) wholeLimit() int64 {
	switch {
	case c.WholeLimit > 0:
		return c.WholeLimit
	case c.isMain() || c.nonMerged():
		return c.safeResponse()
	default:
		return min(smallZip, c.safeResponse())
	}
}

// safeResponse is the biggest response asked for: the host's limit less a
// margin (at most half of it), so a low limit is never exceeded.
func (c *Client) safeResponse() int64 {
	m := c.maxResponse()
	return max(m-responseMargin, m/2)
}

func (c *Client) maxResponse() int64 {
	if c.MaxResponse > 0 {
		return c.MaxResponse
	}
	return DefaultMaxResponse
}

func (c *Client) isMain() bool {
	return strings.EqualFold(c.item(), DefaultItem)
}

func (c *Client) nonMerged() bool {
	return mra.NormalizeSetKind(c.item()) == "nonmerged"
}

type wholeZip struct {
	name   string
	zr     *zip.Reader
	cached bool // read from the cache, not downloaded this run
}

// maxWholes zips stay in memory: a game's own and, say, a BIOS zip.
const maxWholes = 2

func (c *Client) wholeZip(zipName string, size int64) (*wholeZip, error) {
	key := strings.ToLower(zipName)
	for i, w := range c.wholes {
		if w.name == key {
			copy(c.wholes[1:i+1], c.wholes[:i])
			c.wholes[0] = w
			return w, nil
		}
	}
	cacheKey := zipCacheKey("zips", key, c.index[key])
	b, cached := c.cacheRead(cacheKey)
	if !cached || int64(len(b)) != size {
		cached = false
		c.log("    downloading %s (%d KiB)", zipName, (size+1023)/1024)
		r, err := c.get(c.zipURL(c.index[key]), nil)
		if err != nil {
			return nil, fmt.Errorf("could not download %s: %w", zipName, err)
		}
		if r.Status == 404 {
			return nil, fmt.Errorf("%s: %w", zipName, errGone)
		}
		if r.Status != 200 || int64(len(r.Body)) != size {
			return nil, fmt.Errorf("archive.org returned %d (%d bytes, expected %d) for %s", r.Status, len(r.Body), size, zipName)
		}
		b = r.Body
		c.cacheWrite(cacheKey, b)
	}
	zr, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	if err != nil {
		return nil, fmt.Errorf("%s from archive.org is not a readable zip: %w", zipName, err)
	}
	w := &wholeZip{name: key, zr: zr, cached: cached}
	if len(c.wholes) == maxWholes {
		c.wholes = c.wholes[:maxWholes-1]
	}
	c.wholes = append([]*wholeZip{w}, c.wholes...)
	return w, nil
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
		if c.isMain() {
			out[i] = "merged"
		}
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
		// the main source holds the zips the MRA was made for, whatever its type
		if c.isMain() || want[mra.NormalizeSetKind(c.item())] {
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
