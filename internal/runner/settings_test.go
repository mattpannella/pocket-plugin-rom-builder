//go:build !wasip1

package runner

import (
	"strings"
	"testing"

	"github.com/mattpannella/pocket-plugin-rom-builder/internal/archive"
)

func TestArchiveItems(t *testing.T) {
	defaults := strings.Join(archive.DefaultItems, ",")
	cases := []struct {
		name, file  string
		noFile      bool
		host        map[string]string
		want        string
		wantInvalid bool
	}{
		{name: "no file", noFile: true, want: defaults},
		{name: "default file", file: string(DefaultSettingsFile()), want: defaults},
		{name: "list", file: `{"archive_items":[" a ","","b"]}`, want: "a,b"},
		{name: "empty list", file: `{"archive_items":[]}`, want: defaults},
		{name: "old single item", file: `{"archive_item":"old"}`, want: "old"},
		{name: "old default item", file: `{"archive_item":"` + archive.PreviousDefaultItems[0] + `"}`, want: defaults},
		{name: "defaults from before the main source", file: `{"archive_items":["` + strings.Join(archive.PreviousDefaultItems, `","`) + `"]}`, want: defaults},
		{name: "list beats old item", file: `{"archive_items":["a"],"archive_item":"old"}`, want: "a"},
		{name: "invalid json", file: `{`, want: defaults, wantInvalid: true},
		{name: "host list", file: `{"archive_items":["a"]}`, host: map[string]string{"archive_items": "x, y"}, want: "x,y"},
		{name: "host single", noFile: true, host: map[string]string{"archive_item": "z"}, want: "z"},
		{name: "empty host value", file: `{"archive_items":["a"]}`, host: map[string]string{"archive_items": " , "}, want: "a"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var file []byte
			if !c.noFile {
				file = []byte(c.file)
			}
			host := func(k string) (string, bool) { v, ok := c.host[k]; return v, ok }
			items, invalid := ArchiveItems(file, host)
			if got := strings.Join(items, ","); got != c.want || invalid != c.wantInvalid {
				t.Errorf("got %q invalid=%v, want %q invalid=%v", got, invalid, c.want, c.wantInvalid)
			}
		})
	}
}
