// Package local reads the files an MRA needs from the user's own MAME set: a
// folder of zips the host mounts as mame/ when the user has picked one.
package local

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"

	"github.com/mattpannella/pocket-plugin-rom-builder/internal/build"
	"github.com/mattpannella/pocket-plugin-rom-builder/internal/mra"
	"github.com/mattpannella/pocket-plugin-rom-builder/internal/wfs"
)

// maxDepth is how deep zips are looked for: sets are often kept in a
// subfolder or two (roms/, MAME 0.260 ROMs (non-merged)/), and a limit keeps
// a folder picked by mistake, such as a home folder, from being walked whole.
const maxDepth = 3

// maxOpen zips stay open at a time
const maxOpen = 4

type Dir struct {
	Root string // a wfs path, such as "mame"
	Log  func(string)

	Hits int

	zips    map[string]string // lower-case zip name → path
	direct  bool              // cant get directory listing. zips are opened by name in it
	missing map[string]bool   // zips not there, in direct mode
	open    []*openZip        // most recently used first
}

type openZip struct {
	path string
	f    *os.File
	zr   *zip.Reader
}

func (d *Dir) log(format string, args ...any) {
	if d.Log != nil {
		d.Log(fmt.Sprintf(format, args...))
	}
}

func (d *Dir) index() {
	if d.zips != nil {
		return
	}
	d.zips = map[string]string{}
	// bug with windows network shares
	if _, err := wfs.ReadDir(d.Root); err != nil {
		d.direct, d.missing = true, map[string]bool{}
		d.log("    warning: could not list your MAME folder (%v); looking for each zip in it by name instead, "+
			"so pick the folder that holds the zips themselves", err)
		return
	}
	d.walk(d.Root, 0)
	d.log("Found %d zip(s) in your MAME folder.", len(d.zips))
}

func (d *Dir) lookup(zipName string) (string, bool) {
	key := strings.ToLower(zipName)
	if !d.direct {
		p, ok := d.zips[key]
		return p, ok
	}
	if d.missing[key] || zipName == "" || strings.ContainsAny(zipName, `/\`) || strings.HasPrefix(zipName, ".") {
		return "", false
	}
	return d.Root + "/" + zipName, true
}

func (d *Dir) walk(dir string, depth int) {
	entries, err := wfs.ReadDir(dir)
	if err != nil {
		d.log("    warning: could not read %s: %v", dir, err)
		return
	}
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		p := dir + "/" + name
		switch {
		case e.IsDir():
			if depth+1 < maxDepth {
				d.walk(p, depth+1)
			}
		case strings.EqualFold(path.Ext(name), ".zip"):
			key := strings.ToLower(name)
			if _, dup := d.zips[key]; !dup {
				d.zips[key] = p
			}
		}
	}
}

// Fetch only returns a file whose CRC matches (or, for a part without a CRC,
// whose name does); anything else wraps build.ErrNotFound so the next source
// is tried. A name written the merged-set way, "clone/file", is also looked
// for as "file" in "clone.zip".
func (d *Dir) Fetch(p mra.Part) ([]byte, error) {
	d.index()
	zips := p.Zips
	if dir, file, ok := strings.Cut(p.Name, "/"); ok && dir != "" && file != "" {
		zips = append([]string{dir + ".zip"}, zips...)
	}
	for _, z := range zips {
		zp, ok := d.lookup(z)
		if !ok {
			continue
		}
		zr, err := d.reader(zp)
		if d.direct && errors.Is(err, fs.ErrNotExist) {
			d.missing[strings.ToLower(z)] = true
			continue
		}
		if err != nil {
			d.log("    warning: could not read %s: %v", zp, err)
			continue
		}
		f := find(zr, p)
		if f == nil {
			continue
		}
		b, err := readFile(f)
		if err != nil {
			d.log("    warning: %s in %s: %v", f.Name, zp, err)
			continue
		}
		d.Hits++
		return b, nil
	}
	return nil, fmt.Errorf("%s: %w in your MAME folder", p, build.ErrNotFound)
}

func (d *Dir) reader(p string) (*zip.Reader, error) {
	for i, o := range d.open {
		if o.path == p {
			copy(d.open[1:i+1], d.open[:i])
			d.open[0] = o
			return o.zr, nil
		}
	}
	f, err := wfs.Open(p)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	zr, err := zip.NewReader(f, st.Size())
	if err != nil {
		f.Close()
		return nil, err
	}
	if len(d.open) == maxOpen {
		d.open[maxOpen-1].f.Close()
		d.open = d.open[:maxOpen-1]
	}
	d.open = append([]*openZip{{path: p, f: f, zr: zr}}, d.open...)
	return zr, nil
}

func (d *Dir) Close() {
	for _, o := range d.open {
		o.f.Close()
	}
	d.open = nil
}

func find(zr *zip.Reader, p mra.Part) *zip.File {
	if p.HasCRC {
		for _, f := range zr.File {
			if f.CRC32 == p.CRC {
				return f
			}
		}
		return nil
	}
	if p.Name == "" {
		return nil
	}
	base := path.Base(p.Name)
	for _, f := range zr.File {
		if strings.EqualFold(f.Name, p.Name) || strings.EqualFold(path.Base(f.Name), base) {
			return f
		}
	}
	return nil
}

// readFile relies on the zip reader to check the CRC.
func readFile(f *zip.File) ([]byte, error) {
	if f.UncompressedSize64 > build.MaxROM {
		return nil, errors.New("too big for an arcade ROM")
	}
	rc, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	b, err := io.ReadAll(io.LimitReader(rc, build.MaxROM+1))
	if err != nil {
		return nil, err
	}
	if len(b) > build.MaxROM {
		return nil, errors.New("too big for an arcade ROM")
	}
	return b, nil
}
