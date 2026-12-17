//go:build wasip1

package main

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/extism/go-pdk"

	"github.com/mattpannella/pocket-plugin-rom-builder/internal/archive"
	"github.com/mattpannella/pocket-plugin-rom-builder/internal/build/native"
	"github.com/mattpannella/pocket-plugin-rom-builder/internal/protocol"
	"github.com/mattpannella/pocket-plugin-rom-builder/internal/runner"
	"github.com/mattpannella/pocket-plugin-rom-builder/internal/wfs"
)

const (
	card           = "pocket"
	settingsFile   = "pocket/Plugins/rom-builder/config.json"
	recordFile     = "pocket/Plugins/rom-builder/built.json"
	markerFile     = "pocket/Plugins/rom-builder/running"
	stateVar       = "state"
	continuePrompt = "continue"
	continueYes    = "Continue"
	continueNo     = "Stop"
	userAgent      = "pocket-plugin-rom-builder/0.1"
	defaultBudget  = 4 * time.Minute
)

//go:wasmimport extism:host/user print_msg
func printMsg(uint64) uint64

// println sends a line to the host's output. It deliberately shadows the
// builtin, which writes to stderr where hosts don't show it.
func println(msg string) {
	mem := pdk.AllocateString(msg + "\n")
	defer mem.Free()
	printMsg(mem.Offset())
}

type hostHTTP struct{}

var hasContacted bool

// The runtime ends the whole call when a request can't connect, before the
// plugin sees any error, so say what a failure here would mean first.
const contactNotice = "Contacting archive.org. If the plugin stops with an error now, " +
	"archive.org couldn't be reached: check your internet connection and run it again."

func (hostHTTP) Get(url string, headers map[string]string) (archive.Response, error) {
	if !hasContacted {
		hasContacted = true
		println(contactNotice)
	}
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

// config.json is created with the defaults so users can find and change them.
func archiveItems() []string {
	file, err := wfs.ReadFile(settingsFile)
	if err != nil {
		file = nil
		if !wfs.Exists(settingsFile) {
			_, _ = wfs.WriteFileAtomic(settingsFile, runner.DefaultSettingsFile())
		}
	}
	items, invalid := runner.ArchiveItems(file, pdk.GetConfig)
	if invalid {
		println("Ignoring " + strings.TrimPrefix(settingsFile, card+"/") + ": it is not valid JSON.")
	}
	return items
}

func newRunner() *runner.Runner {
	cfg := runner.Config{Card: card, Items: archiveItems(), Budget: defaultBudget, Record: recordFile}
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
	return &runner.Runner{Cfg: cfg, HTTP: hostHTTP{}, Builder: native.Builder{Warn: warn}, Log: println, Start: callStart}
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

var marker = runner.RunMarker(markerFile)

var callStart time.Time

// A call the runtime cuts off never gets here, so the run marker is left
// behind for the next run to find.
func output(msg []byte) int32 {
	marker.End()
	pdk.Output(msg)
	return 0
}

//go:wasmexport start
func start() int32 {
	callStart = time.Now()
	println("Arcade ROM Builder: building arcade ROMs from the MRA files on the SD card")
	if !wfs.Mounted(card) {
		println("The SD card isn't available to the plugin; nothing done.")
		return output(protocol.Exit())
	}
	if marker.Begin() {
		println(runner.InterruptedNotice)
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
	callStart = time.Now()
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
	marker.Begin()
	r := newRunner()
	keepGoing := !msg.Kill && msg.Name == continuePrompt && msg.Value == continueYes
	if !keepGoing {
		println(fmt.Sprintf("Stopped with %d ROM(s) left; run the plugin again to finish "+
			"(downloads so far are kept).", st.Remaining()))
		r.Summary(st, true)
		pdk.RemoveVar(stateVar)
		return output(protocol.Exit())
	}
	return output(step(r, st))
}

func main() {}
