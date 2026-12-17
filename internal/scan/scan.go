// Package scan finds the MRAs openFPGA arcade cores ship on the SD card and
// decides where each built ROM goes and whether it is already up to date.
package scan

import (
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"path"
	"sort"
	"strings"

	"github.com/mattpannella/pocket-plugin-rom-builder/internal/wfs"
)

// Job is one MRA to build.
type Job struct {
	MRA       string // guest path of the .mra
	Platform  string // Assets/<Platform>
	CommonDir string // guest path of Assets/<Platform>/common, where the ROM goes
}

// Find lists every *.mra under <card>/Assets/*/common (any depth), sorted.
// Hidden and macOS "._" files are skipped; the extension match ignores case.
func Find(card string) ([]Job, error) {
	assets := card + "/Assets"
	platforms, err := wfs.ReadDir(assets)
	if err != nil {
		if !wfs.Exists(assets) {
			return nil, nil
		}
		return nil, err
	}
	var jobs []Job
	for _, p := range platforms {
		if !p.IsDir() || hidden(p.Name()) {
			continue
		}
		common := assets + "/" + p.Name() + "/common"
		if !wfs.IsDir(common) {
			continue
		}
		walk(common, func(file string) {
			jobs = append(jobs, Job{MRA: file, Platform: p.Name(), CommonDir: common})
		})
	}
	sort.Slice(jobs, func(i, j int) bool { return strings.ToLower(jobs[i].MRA) < strings.ToLower(jobs[j].MRA) })
	return jobs, nil
}

func walk(dir string, found func(string)) {
	entries, err := wfs.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		name := e.Name()
		if hidden(name) {
			continue
		}
		full := dir + "/" + name
		if e.IsDir() {
			walk(full, found)
		} else if strings.EqualFold(path.Ext(name), ".mra") {
			found(full)
		}
	}
}

func hidden(name string) bool { return strings.HasPrefix(name, ".") || strings.HasPrefix(name, "._") }

// MD5 is the lower-case hex md5 of data.
func MD5(data []byte) string {
	sum := md5.Sum(data)
	return hex.EncodeToString(sum[:])
}

// Record remembers which ROMs the plugin built, from which MRA. It is what
// lets a ROM count as up to date when its md5 can't be compared with the
// MRA's: the MRA has no md5, or the ROM is patched (MRA md5s are taken before
// patches are applied). It lives on the card, so it travels with the ROMs.
type Record struct {
	path  string
	Built map[string]Entry `json:"built"` // guest path of the ROM → entry
}

// Entry is one built ROM.
type Entry struct {
	MRA string `json:"mra_md5"` // md5 of the MRA file it was built from
	ROM string `json:"rom_md5"` // md5 of the file written
}

// LoadRecord reads the record at path (an empty one if it is missing or unreadable).
func LoadRecord(path string) *Record {
	r := &Record{path: path, Built: map[string]Entry{}}
	if data, err := wfs.ReadFile(path); err == nil {
		_ = json.Unmarshal(data, r)
		if r.Built == nil {
			r.Built = map[string]Entry{}
		}
	}
	return r
}

// Set notes that target was built from mraData.
func (r *Record) Set(target string, mraData, rom []byte) {
	r.Built[target] = Entry{MRA: MD5(mraData), ROM: MD5(rom)}
}

// Save writes the record.
func (r *Record) Save() error {
	if r.path == "" {
		return nil
	}
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	_, err = wfs.WriteFileAtomic(r.path, append(data, '\n'))
	return err
}

// UpToDate reports whether target already holds a good ROM for this MRA:
//   - its md5 is one the MRA accepts, or
//   - the record says the plugin built exactly this file from exactly this MRA, or
//   - the MRA has no md5 and the plugin didn't build the file: it was put
//     there some other way and can't be checked, so it is left alone.
func UpToDate(target string, mraData []byte, accepted []string, rec *Record) bool {
	data, err := wfs.ReadFile(target)
	if err != nil {
		return false
	}
	sum := MD5(data)
	for _, a := range accepted {
		if a == sum {
			return true
		}
	}
	e, built := rec.Built[target]
	if built {
		return e.ROM == sum && e.MRA == MD5(mraData)
	}
	return len(accepted) == 0
}
