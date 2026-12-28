package scan

import (
	"cmp"
	"encoding/json"
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/mattpannella/pocket-plugin-rom-builder/internal/mra"
	"github.com/mattpannella/pocket-plugin-rom-builder/internal/wfs"
)

type Job struct {
	MRAPath   string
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
			jobs = append(jobs, Job{MRAPath: file, Platform: p.Name(), CommonDir: common})
		})...)
	}
	slices.SortFunc(jobs, func(a, b Job) int { return cmp.Compare(strings.ToLower(a.MRAPath), strings.ToLower(b.MRAPath)) })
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

// File is one file an MRA builds.
type File struct {
	Path string
	MD5  string   // from the instance JSON's data slot; "" = none
	MRA  *mra.MRA // the recipes that build it
}

// Files lists what an MRA builds. An MRA whose <rom> elements name data
// slots builds one file per slot, named by the instance JSON next to the MRA
// (same name, .json); any other builds one ROM, at Target.
func Files(commonDir, mraPath string, m *mra.MRA) ([]File, error) {
	if len(m.Outputs) == 0 {
		f := File{Path: commonDir + "/" + ROMName(m, mraPath), MRA: m}
		if s, ok := romSlot(instanceSlots(mraPath)); ok {
			f.Path, f.MD5 = commonDir+"/"+s.Path, s.MD5
		}
		return []File{f}, nil
	}
	slots := instanceSlots(mraPath)
	if slots == nil {
		return nil, fmt.Errorf("the MRA fills data slots, but %s is missing or invalid", path.Base(instanceFile(mraPath)))
	}
	var files []File
	seen := map[string]string{}
	for _, o := range m.Outputs {
		s, ok := findSlot(slots, o.Slot)
		if !ok {
			return nil, fmt.Errorf("data slot %s is not in %s, or its file is outside common", o.Slot, path.Base(instanceFile(mraPath)))
		}
		key := strings.ToLower(s.Path)
		if other, dup := seen[key]; dup {
			return nil, fmt.Errorf("data slots %s and %s both name %s", other, o.Slot, s.Path)
		}
		seen[key] = o.Slot
		files = append(files, File{Path: commonDir + "/" + s.Path, MD5: s.MD5, MRA: m.ForOutput(o)})
	}
	return files, nil
}

// Target is where a single-ROM MRA's ROM goes: the .rom file named by the
// instance JSON next to the MRA, else ROMName, in commonDir.
func Target(commonDir, mraPath string, m *mra.MRA) string {
	if s, ok := romSlot(instanceSlots(mraPath)); ok {
		return commonDir + "/" + s.Path
	}
	return commonDir + "/" + ROMName(m, mraPath)
}

type slot struct {
	ID   string
	Path string // under common; "" when it would leave common
	MD5  string
}

func instanceFile(mraPath string) string {
	return strings.TrimSuffix(mraPath, path.Ext(mraPath)) + ".json"
}

func instanceSlots(mraPath string) []slot {
	data, err := wfs.ReadFile(instanceFile(mraPath))
	if err != nil {
		return nil
	}
	return parseSlots(data)
}

// parseSlots reads an instance JSON's data slots; nil when it isn't valid.
func parseSlots(data []byte) []slot {
	var doc struct {
		Instance struct {
			DataPath  string `json:"data_path"`
			DataSlots []struct {
				ID       json.RawMessage `json:"id"`
				Filename string          `json:"filename"`
				MD5      string          `json:"md5"`
			} `json:"data_slots"`
		} `json:"instance"`
	}
	if json.Unmarshal(data, &doc) != nil {
		return nil
	}
	slots := []slot{}
	for _, s := range doc.Instance.DataSlots {
		name := path.Clean(strings.ReplaceAll(path.Join(doc.Instance.DataPath, s.Filename), "\\", "/"))
		if s.Filename == "" || name == ".." || strings.HasPrefix(name, "../") || strings.HasPrefix(name, "/") {
			name = ""
		}
		slots = append(slots, slot{
			ID:   mra.NormalizeSlot(string(s.ID)),
			Path: name,
			MD5:  strings.ToLower(strings.TrimSpace(s.MD5)),
		})
	}
	return slots
}

func findSlot(slots []slot, id string) (slot, bool) {
	id = mra.NormalizeSlot(id)
	for _, s := range slots {
		if s.ID == id && s.Path != "" {
			return s, true
		}
	}
	return slot{}, false
}

// romSlot is the first .rom data slot; a .rom slot whose file would leave
// common is ignored.
func romSlot(slots []slot) (slot, bool) {
	for _, s := range slots {
		if strings.EqualFold(path.Ext(s.Path), ".rom") {
			return s, true
		}
	}
	return slot{}, false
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
