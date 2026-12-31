//go:build wasip1

package main

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/extism/go-pdk"

	"github.com/mattpannella/pocket-plugin-rom-builder/internal/archive"
	"github.com/mattpannella/pocket-plugin-rom-builder/internal/build/native"
	"github.com/mattpannella/pocket-plugin-rom-builder/internal/runner"
	"github.com/mattpannella/pocket-plugin-rom-builder/internal/wfs"
)

const (
	card         = "pocket"
	mameDir      = "mame"
	settingsFile = "pocket/Plugins/rom-builder/config.json"
	recordFile   = "pocket/Plugins/rom-builder/built.json"
	markerFile   = "pocket/Plugins/rom-builder/running"
	userAgent    = "pocket-plugin-rom-builder/0.1"
	exitMessage  = `"Exit"`
)

//go:wasmimport extism:host/user print_msg
func printMsg(uint64) uint64

// println sends a line to the host's output
func println(msg string) {
	mem := pdk.AllocateString(msg + "\n")
	defer mem.Free()
	printMsg(mem.Offset())
}

type hostHTTP struct{}

var hasContacted bool

// show an error if archive.org can't be reached
const contactNotice = "Contacting archive.org.\n" +
	"If the plugin stops with an error now, archive.org couldn't be reached:\n" +
	"check your internet connection and run it again."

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
	cfg := runner.Config{Card: card, Items: archiveItems(), Record: recordFile}
	if wfs.Mounted("host") {
		cfg.CacheRoot = "host/cache"
	} else {
		println("(No plugin folder on the computer was provided, so downloads won't be cached between runs.)")
	}
	if wfs.Mounted(mameDir) {
		cfg.MAMEDir = mameDir
		println("Using your MAME folder; anything it doesn't have is downloaded from archive.org.")
	}
	if v, ok := pdk.GetConfig("archive_base"); ok && v != "" {
		cfg.Base = v
	}
	// check host memory.max_http_response_bytes to allow bigger downloads
	if v, ok := pdk.GetConfig("max_http_response_bytes"); ok {
		if n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil && n > 0 {
			cfg.MaxResponse = n
		}
	}
	warn := func(s string) { println("    warning: " + s) }
	return &runner.Runner{Cfg: cfg, HTTP: hostHTTP{}, Builder: native.Builder{Warn: warn}, Log: println}
}

var marker = runner.RunMarker(markerFile)

// Every call that finishes normally returns through exit, which deletes the
// run marker. If the runtime kills a call partway through, exit never runs
// and the marker stays on the card, so the next run knows the last one was
// interrupted.
func exit() int32 {
	marker.End()
	pdk.OutputString(exitMessage)
	return 0
}

//go:wasmexport start
func start() int32 {
	println("Arcade ROM Builder: building arcade ROMs from the MRA files on the SD card")
	if !wfs.Mounted(card) {
		println("The SD card isn't available to the plugin; nothing done.")
		return exit()
	}
	if marker.Begin() {
		println(runner.InterruptedNotice)
	}
	r := newRunner()
	st, err := r.Scan()
	if err != nil {
		println("Error: " + err.Error())
		return exit()
	}
	r.Work(st)
	r.Summary(st)
	return exit()
}

//go:wasmexport handle_response
func handleResponse() int32 {
	return exit()
}

func main() {}
