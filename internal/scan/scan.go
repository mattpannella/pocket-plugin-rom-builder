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

// Find lists every .mra under <card>/Assets/<platform>, at any depth, sorted.
// Cores ship them next to their instance JSONs; the ROMs go in common.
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
		platform := assets + "/" + p.Name()
		common := platform + "/common"
		unreadable = append(unreadable, walk(platform, func(file string) {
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

// Target is where an MRA's ROM goes: the .rom file named by the instance JSON
// next to the MRA (same name, .json), else ROMName, in commonDir.
func Target(commonDir, mraPath string, m *mra.MRA) string {
	if name, ok := instanceROM(strings.TrimSuffix(mraPath, path.Ext(mraPath)) + ".json"); ok {
		return commonDir + "/" + name
	}
	return commonDir + "/" + ROMName(m, mraPath)
}

// instanceROM returns the .rom data slot of an instance JSON, as a path under
// common. Anything that would leave common is ignored.
func instanceROM(file string) (string, bool) {
	data, err := wfs.ReadFile(file)
	if err != nil {
		return "", false
	}
	var doc struct {
		Instance struct {
			DataPath  string `json:"data_path"`
			DataSlots []struct {
				Filename string `json:"filename"`
			} `json:"data_slots"`
		} `json:"instance"`
	}
	if json.Unmarshal(data, &doc) != nil {
		return "", false
	}
	for _, s := range doc.Instance.DataSlots {
		if !strings.EqualFold(path.Ext(s.Filename), ".rom") {
			continue
		}
		name := path.Clean(strings.ReplaceAll(path.Join(doc.Instance.DataPath, s.Filename), "\\", "/"))
		if name == ".." || strings.HasPrefix(name, "../") || strings.HasPrefix(name, "/") {
			return "", false
		}
		return name, true
	}
	return "", false
}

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

// NeedsBuild reports whether the plugin should (re)build target. It only ever
// replaces its own builds: a file someone else put there, or one replaced
// since the plugin wrote it, is left alone. Otherwise the plugin and another
// updater (pupdate re-downloads files whose CRC doesn't match its archive)
// would overwrite each other's copy on every run.
func NeedsBuild(target string, mraData []byte, rec *Record) bool {
	e, built := rec.Built[target]
	if !built {
		return !wfs.Exists(target)
	}
	data, err := wfs.ReadFile(target)
	if err != nil {
		return true
	}
	return MD5(data) == e.ROMMD5 && MD5(mraData) != e.MRAMD5
}
