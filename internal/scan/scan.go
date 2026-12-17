package scan

import (
	"cmp"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/mattpannella/pocket-plugin-rom-builder/internal/mra"
	"github.com/mattpannella/pocket-plugin-rom-builder/internal/wfs"
)

type Job struct {
	MRA       string
	Platform  string
	CommonDir string // where the ROM goes
}

// Find lists every .mra under <card>/Assets/*/common, at any depth, sorted.
// It also returns the folders it couldn't read, so their MRAs aren't skipped
// silently.
func Find(card string) (jobs []Job, unreadable []string, err error) {
	assets := card + "/Assets"
	platforms, err := wfs.ReadDir(assets)
	if err != nil {
		if !wfs.Exists(assets) {
			return nil, nil, nil
		}
		return nil, nil, err
	}
	for _, p := range platforms {
		if !p.IsDir() || hidden(p.Name()) {
			continue
		}
		common := assets + "/" + p.Name() + "/common"
		if !wfs.IsDir(common) {
			continue
		}
		unreadable = append(unreadable, walk(common, func(file string) {
			jobs = append(jobs, Job{MRA: file, Platform: p.Name(), CommonDir: common})
		})...)
	}
	slices.SortFunc(jobs, func(a, b Job) int { return cmp.Compare(strings.ToLower(a.MRA), strings.ToLower(b.MRA)) })
	return jobs, unreadable, nil
}

func walk(dir string, found func(string)) (unreadable []string) {
	entries, err := wfs.ReadDir(dir)
	if err != nil {
		return []string{fmt.Sprintf("%s: could not read the folder: %v", dir, err)}
	}
	for _, e := range entries {
		name := e.Name()
		if hidden(name) {
			continue
		}
		full := dir + "/" + name
		if e.IsDir() {
			unreadable = append(unreadable, walk(full, found)...)
		} else if strings.EqualFold(path.Ext(name), ".mra") {
			found(full)
		}
	}
	return unreadable
}

// hidden is true for dot files, which include macOS "._" resource files.
func hidden(name string) bool { return strings.HasPrefix(name, ".") }

// ROMName is the file name cores' instance JSONs expect for an MRA's ROM.
func ROMName(m *mra.MRA, mraPath string) string {
	base := m.SetName
	if base == "" {
		base = mra.BaseName(mraPath)
	}
	return dosCleanBaseName(base) + ".rom"
}

const dosUnfriendly = " /\\()[]{}.!@%^*~<>|:?'\""

// dosCleanBaseName makes the 8-character names cores use: longer names keep
// their first 5 and last 3 bytes, then only the first occurrence of each
// character DOS dislikes becomes '_', matching the names existing cores
// reference. Any slash left after that goes too, so the name can never reach
// into a folder.
func dosCleanBaseName(name string) string {
	b := []byte(name)
	if len(b) > 8 {
		b = append(append([]byte{}, b[:5]...), b[len(b)-3:]...)
	}
	for _, c := range []byte(dosUnfriendly) {
		if i := slices.Index(b, c); i >= 0 {
			b[i] = '_'
		}
	}
	for i, c := range b {
		if c == '/' || c == '\\' {
			b[i] = '_'
		}
	}
	return string(b)
}

func MD5(data []byte) string {
	sum := md5.Sum(data)
	return hex.EncodeToString(sum[:])
}

// Record remembers which ROMs the plugin built from which MRA, so a ROM whose
// md5 can't be compared with the MRA's (none given, or a patched ROM: MRA
// md5s are taken before patching) still counts as up to date.
type Record struct {
	path  string
	Built map[string]Entry `json:"built"`
}

type Entry struct {
	MRAMD5 string `json:"mra_md5"`
	ROMMD5 string `json:"rom_md5"`
}

// LoadRecord returns an empty record when the file is missing or unreadable;
// the md5 checks still work without it.
func LoadRecord(file string) *Record {
	r := &Record{path: file, Built: map[string]Entry{}}
	if data, err := wfs.ReadFile(file); err == nil {
		_ = json.Unmarshal(data, r)
		if r.Built == nil {
			r.Built = map[string]Entry{}
		}
	}
	return r
}

func (r *Record) Set(target string, mraData, rom []byte) {
	r.Built[target] = Entry{MRAMD5: MD5(mraData), ROMMD5: MD5(rom)}
}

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
	if slices.Contains(accepted, sum) {
		return true
	}
	if e, built := rec.Built[target]; built {
		return e.ROMMD5 == sum && e.MRAMD5 == MD5(mraData)
	}
	return len(accepted) == 0
}
