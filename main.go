//go:build wasip1

// Command plugin is the Arcade ROM Builder Pocket plugin (Extism, wasip1).
// Everything that isn't Extism glue lives in internal/ and is tested natively.
package main

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/extism/go-pdk"

	"github.com/mattpannella/pocket-plugin-rom-builder/internal/archive"
	"github.com/mattpannella/pocket-plugin-rom-builder/internal/protocol"
	"github.com/mattpannella/pocket-plugin-rom-builder/internal/runner"
	"github.com/mattpannella/pocket-plugin-rom-builder/internal/wfs"
)

const (
	card           = "pocket"
	settingsFile   = "pocket/Plugins/rom-builder/config.json"
	recordFile     = "pocket/Plugins/rom-builder/built.json"
	stateVar       = "state"
	continuePrompt = "continue"
	continueYes    = "Continue"
	continueNo     = "Stop"
	userAgent      = "pocket-plugin-rom-builder/0.1"
	// pupdate stops a plugin call after 5 minutes; stop starting new ROMs after this.
	defaultBudget = 4 * time.Minute
)

//go:wasmimport extism:host/user print_msg
func printMsg(uint64) uint64

func println(msg string) {
	mem := pdk.AllocateString(msg + "\n")
	defer mem.Free()
	printMsg(mem.Offset())
}

// hostHTTP sends requests through the Extism host (allowed_hosts applies).
type hostHTTP struct{}

func (hostHTTP) Get(url string, headers map[string]string) (archive.Response, error) {
	req := pdk.NewHTTPRequest(pdk.MethodGet, url)
	req.SetHeader("User-Agent", userAgent)
	for k, v := range headers {
		req.SetHeader(k, v)
	}
	res := req.Send()
	if res.Status() == 0 {
		return archive.Response{}, fmt.Errorf("no response from %s", url)
	}
	return archive.Response{Status: int(res.Status()), Body: res.Body()}, nil
}

// settings are the user's options, kept on the card so they travel with it.
type settings struct {
	// ArchiveItems are the archive.org items to fetch from, in order.
	ArchiveItems []string `json:"archive_items"`
	// ArchiveItem is the older single-item setting, still read.
	ArchiveItem string `json:"archive_item,omitempty"`
}

func loadSettings() settings {
	s := settings{ArchiveItems: archive.DefaultItems}
	if data, err := wfs.ReadFile(settingsFile); err == nil {
		var onCard settings
		if json.Unmarshal(data, &onCard) == nil {
			var items []string
			for _, v := range onCard.ArchiveItems {
				if v = strings.TrimSpace(v); v != "" {
					items = append(items, v)
				}
			}
			// an old file naming only the default item gets the new defaults
			if v := strings.TrimSpace(onCard.ArchiveItem); len(items) == 0 && v != "" && v != archive.DefaultItem {
				items = []string{v}
			}
			if len(items) > 0 {
				s.ArchiveItems = items
			}
		} else {
			println("Ignoring " + strings.TrimPrefix(settingsFile, card+"/") + ": it is not valid JSON.")
		}
	} else if !wfs.Exists(settingsFile) {
		// write the defaults so users can find and change them
		if data, err := json.MarshalIndent(s, "", "  "); err == nil {
			_, _ = wfs.WriteFileAtomic(settingsFile, append(data, '\n'))
		}
	}
	// host/test overrides (comma-separated)
	for _, key := range []string{"archive_items", "archive_item"} {
		if v, ok := pdk.GetConfig(key); ok {
			if items := archive.ParseItems(v); len(items) > 0 {
				s.ArchiveItems = items
			}
		}
	}
	return s
}

func newRunner() *runner.Runner {
	s := loadSettings()
	cfg := runner.Config{Card: card, Items: s.ArchiveItems, Budget: defaultBudget, Record: recordFile}
	if wfs.Mounted("host") {
		cfg.CacheRoot = "host/cache"
	} else {
		println("(No plugin folder on the computer was provided, so downloads won't be cached between runs.)")
	}
	if v, ok := pdk.GetConfig("archive_base"); ok && v != "" {
		cfg.Base = v
	}
	if v, ok := pdk.GetConfig("time_budget_seconds"); ok {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			cfg.Budget = time.Duration(n) * time.Second
		}
	}
	warn := func(s string) { println("    warning: " + s) }
	return &runner.Runner{Cfg: cfg, HTTP: hostHTTP{}, Builder: newBuilder(warn), Log: println}
}

func saveState(st *runner.State) {
	data, _ := json.Marshal(st)
	pdk.SetVar(stateVar, data)
}

func loadState() *runner.State {
	data := pdk.GetVar(stateVar)
	if len(data) == 0 {
		return nil
	}
	var st runner.State
	if json.Unmarshal(data, &st) != nil {
		return nil
	}
	return &st
}

// step works through the queue and either finishes or asks to continue.
func step(r *runner.Runner, st *runner.State) []byte {
	if r.Work(st) {
		r.Summary(st, false)
		pdk.RemoveVar(stateVar)
		return protocol.Exit()
	}
	saveState(st)
	return protocol.Choice(continuePrompt,
		fmt.Sprintf("Built %d ROM(s) so far; %d left. Keep going?", st.Built, st.Remaining()),
		[]string{continueYes, continueNo})
}

func output(msg []byte) int32 {
	pdk.Output(msg)
	return 0
}

//go:wasmexport start
func start() int32 {
	println("Arcade ROM Builder: building arcade ROMs from the MRA files on the SD card")
	if !wfs.Mounted(card) {
		println("The SD card isn't available to the plugin; nothing done.")
		return output(protocol.Exit())
	}
	r := newRunner()
	st, err := r.Scan()
	if err != nil {
		println("Error: " + err.Error())
		return output(protocol.Exit())
	}
	return output(step(r, st))
}

//go:wasmexport handle_response
func handleResponse() int32 {
	msg, err := protocol.ParseHostMessage(pdk.Input())
	if err != nil {
		pdk.SetError(err)
		return 1
	}
	st := loadState()
	if st == nil {
		println("Nothing in progress; run the plugin again.")
		return output(protocol.Exit())
	}
	r := newRunner()
	if msg.Kill || msg.Name != continuePrompt || msg.Value != continueYes {
		println(fmt.Sprintf("Stopped with %d ROM(s) left; run the plugin again to finish (downloads so far are kept).", st.Remaining()))
		r.Summary(st, true)
		pdk.RemoveVar(stateVar)
		return output(protocol.Exit())
	}
	return output(step(r, st))
}

func main() {}
