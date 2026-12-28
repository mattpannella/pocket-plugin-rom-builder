// Package record keeps built.json: which ROMs the plugin built, from which MRA.
package record

import (
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"fmt"

	"github.com/mattpannella/pocket-plugin-rom-builder/internal/wfs"
)

type Record struct {
	path  string
	Built map[string]Entry `json:"built"`
}

type Entry struct {
	MRAMD5 string `json:"mra_md5"`
	ROMMD5 string `json:"rom_md5"`
}

// Load always returns a usable record, empty when the file is missing or
// can't be used; the error says why it couldn't be used.
func Load(file string) (*Record, error) {
	r := &Record{path: file, Built: map[string]Entry{}}
	if file == "" || !wfs.Exists(file) {
		return r, nil
	}
	data, err := wfs.ReadFile(file)
	if err != nil {
		return r, fmt.Errorf("could not read the record of built ROMs: %w", err)
	}
	if err := json.Unmarshal(data, r); err != nil {
		r.Built = map[string]Entry{}
		return r, fmt.Errorf("the record of built ROMs is not valid JSON: %w", err)
	}
	if r.Built == nil {
		r.Built = map[string]Entry{}
	}
	return r, nil
}

func (r *Record) Set(target string, mraData, rom []byte) {
	r.Built[target] = Entry{MRAMD5: MD5(mraData), ROMMD5: MD5(rom)}
}

func (r *Record) Save() error {
	if r.path == "" {
		return nil
	}
	// saved after every game without reading the old copy back to cut down on sd card io
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return wfs.ReplaceFile(r.path, append(data, '\n'))
}

// NeedsBuild only ever replaces the plugin's own builds. A file someone else
// put there is left alone, or the plugin and pupdate would overwrite each
// other's copy on every run.
func (r *Record) NeedsBuild(target string, mraData []byte) bool {
	e, built := r.Built[target]
	if !built || MD5(mraData) == e.MRAMD5 {
		// reading the ROM only matters when its MRA changed: checking every
		// ROM on every run read gigabytes from the SD card
		return !wfs.Exists(target)
	}
	data, err := wfs.ReadFile(target)
	if err != nil {
		return true
	}
	return MD5(data) == e.ROMMD5
}

func MD5(data []byte) string {
	sum := md5.Sum(data)
	return hex.EncodeToString(sum[:])
}
