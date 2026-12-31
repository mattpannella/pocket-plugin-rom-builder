package runner

import (
	"encoding/json"
	"slices"
	"strings"

	"github.com/mattpannella/pocket-plugin-rom-builder/internal/archive"
)

type Settings struct {
	ArchiveItems []string `json:"archive_items"`
	// ArchiveItem is the older single-item setting, still read.
	ArchiveItem string `json:"archive_item,omitempty"`
}

func DefaultSettingsFile() []byte {
	data, _ := json.MarshalIndent(Settings{ArchiveItems: archive.DefaultItems}, "", "  ")
	return append(data, '\n')
}

// ArchiveItems combines config.json (nil when there is none) with the host's
// config, whose comma-separated "archive_items" or "archive_item" override it.
// A file that isn't valid JSON is ignored and reported as invalid.
func ArchiveItems(file []byte, hostConfig func(key string) (string, bool)) (items []string, invalid bool) {
	items = archive.DefaultItems
	if file != nil {
		var s Settings
		if json.Unmarshal(file, &s) != nil {
			invalid = true
		} else if fromFile := fileItems(s); len(fromFile) > 0 {
			items = fromFile
		}
	}
	for _, key := range []string{"archive_items", "archive_item"} {
		if v, ok := hostConfig(key); ok {
			if over := archive.ParseItems(v); len(over) > 0 {
				items = over
			}
		}
	}
	return items, invalid
}

func fileItems(s Settings) []string {
	var items []string
	for _, v := range s.ArchiveItems {
		if v = strings.TrimSpace(v); v != "" {
			items = append(items, v)
		}
	}
	// a file from before archive_items that names only the old default gets
	// the new defaults
	if v := strings.TrimSpace(s.ArchiveItem); len(items) == 0 && v != "" && v != archive.PreviousDefaultItems[0] {
		items = []string{v}
	}
	// and one written with the defaults from before the main source gets it
	// too
	if slices.Equal(items, archive.PreviousDefaultItems) {
		return nil
	}
	return items
}
