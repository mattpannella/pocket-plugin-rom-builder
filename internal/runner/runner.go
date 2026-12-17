// Package runner drives one plugin run: find MRAs, skip ROMs that are already
// good, fetch what the rest need, build them and write them to the
// card. It has no Extism dependency, so the whole flow is testable natively.
package runner

import (
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/mattpannella/pocket-plugin-rom-builder/internal/archive"
	"github.com/mattpannella/pocket-plugin-rom-builder/internal/build"
	"github.com/mattpannella/pocket-plugin-rom-builder/internal/mra"
	"github.com/mattpannella/pocket-plugin-rom-builder/internal/scan"
	"github.com/mattpannella/pocket-plugin-rom-builder/internal/wfs"
)

// Config says where things are.
type Config struct {
	Card      string        // guest path of the SD card ("pocket")
	CacheRoot string        // guest path for the download cache ("host/cache"); "" = memory only
	Items     []string      // archive.org items, tried in order (nil = archive.DefaultItems)
	Base      string        // archive.org base URL ("" = archive.DefaultBase)
	Budget    time.Duration // work time per call before asking to continue (0 = unlimited)
	Record    string        // guest path of the built-ROMs record ("" = don't keep one)
}

// State survives between plugin calls (it is stored as an Extism var).
type State struct {
	Jobs     []scan.Job    `json:"jobs"` // ROMs still to build
	Next     int           `json:"next"`
	Total    int           `json:"total"` // MRAs found
	UpToDate int           `json:"up_to_date"`
	Built    int           `json:"built"`
	Failed   []string      `json:"failed"`
	Skipped  []string      `json:"skipped,omitempty"` // MRAs not built, and why
	Net      archive.Stats `json:"net"`               // network totals across calls
}

// Remaining is how many ROMs are left to build.
func (s *State) Remaining() int { return len(s.Jobs) - s.Next }

// Runner does the work.
type Runner struct {
	Cfg     Config
	HTTP    archive.HTTP
	Builder build.Builder
	Log     func(string)
	Now     func() time.Time

	chain  archive.Chain
	record *scan.Record
}

func (r *Runner) log(format string, args ...any) {
	if r.Log != nil {
		r.Log(fmt.Sprintf(format, args...))
	}
}

func (r *Runner) now() time.Time {
	if r.Now == nil {
		return time.Now()
	}
	return r.Now()
}

func (r *Runner) rec() *scan.Record {
	if r.record == nil {
		r.record = scan.LoadRecord(r.Cfg.Record)
	}
	return r.record
}

func (r *Runner) archive() archive.Chain {
	if r.chain == nil {
		items := r.Cfg.Items
		if len(items) == 0 {
			items = archive.DefaultItems
		}
		for _, item := range items {
			cache := ""
			if r.Cfg.CacheRoot != "" {
				cache = archive.CacheDir(r.Cfg.CacheRoot, item)
			}
			r.chain = append(r.chain, &archive.Client{Base: r.Cfg.Base, Item: item, Cache: cache, HTTP: r.HTTP, Log: r.Log})
		}
	}
	return r.chain
}

// Scan finds the MRAs and keeps those whose ROM is missing or wrong.
func (r *Runner) Scan() (*State, error) {
	jobs, err := scan.Find(r.Cfg.Card)
	if err != nil {
		return nil, fmt.Errorf("could not read the SD card: %w", err)
	}
	st := &State{Total: len(jobs)}
	platforms := map[string]bool{}
	// The 8-character ROM names can collide (Air Duel World and Japan both
	// make airdum72.rom): build one MRA per file, or each run would rebuild
	// the file from the other MRA.
	claimed := map[string]string{} // target → MRA that makes it
	for _, j := range jobs {
		platforms[j.Platform] = true
		data, err := wfs.ReadFile(j.MRA)
		var m *mra.MRA
		if err == nil {
			m, err = mra.Parse(data)
		}
		if err != nil {
			st.Failed = append(st.Failed, fmt.Sprintf("%s: %v", display(j.MRA), err))
			continue
		}
		target := r.target(j, m)
		if other, dup := claimed[target]; dup {
			st.Skipped = append(st.Skipped, fmt.Sprintf("%s: makes the same file as %s (%s); only that one is built",
				display(j.MRA), display(other), path.Base(target)))
			continue
		}
		claimed[target] = j.MRA
		if scan.UpToDate(target, data, m.AcceptedMD5s(), r.rec()) {
			st.UpToDate++
			continue
		}
		st.Jobs = append(st.Jobs, j)
	}
	if st.Total == 0 {
		r.log("No MRA files found under Assets/<platform>/common on the SD card; nothing to do.")
	} else {
		r.log("Found %d MRA file(s) for %d platform(s): %d up to date, %d to build.",
			st.Total, len(platforms), st.UpToDate, len(st.Jobs))
		for _, sk := range st.Skipped {
			r.log("  skipping %s", sk)
		}
	}
	return st, nil
}

// Work builds ROMs until the queue is empty (true) or the time budget is spent (false).
func (r *Runner) Work(st *State) bool {
	var deadline time.Time
	if r.Cfg.Budget > 0 {
		deadline = r.now().Add(r.Cfg.Budget)
	}
	defer r.collectStats(st)
	for st.Next < len(st.Jobs) {
		r.buildOne(st, st.Jobs[st.Next], st.Next+1, len(st.Jobs))
		st.Next++
		if !deadline.IsZero() && st.Next < len(st.Jobs) && !r.now().Before(deadline) {
			return false
		}
	}
	return true
}

// collectStats moves this call's network counters into the saved state.
func (r *Runner) collectStats(st *State) {
	s := r.chain.TakeStats()
	st.Net.Requests += s.Requests
	st.Net.Bytes += s.Bytes
	st.Net.CacheHits += s.CacheHits
	st.Net.WholeZips += s.WholeZips
}

func (r *Runner) buildOne(st *State, j scan.Job, n, of int) {
	label := fmt.Sprintf("[%d/%d] %s", n, of, display(j.MRA))
	fail := func(format string, args ...any) {
		msg := fmt.Sprintf(format, args...)
		r.log("%s: %s", label, msg)
		st.Failed = append(st.Failed, display(j.MRA)+": "+msg)
	}
	data, err := wfs.ReadFile(j.MRA)
	if err != nil {
		fail("could not read the MRA: %v", err)
		return
	}
	m, err := mra.Parse(data)
	if err != nil {
		fail("%v", err)
		return
	}
	r.log("%s: fetching %d file(s)...", label, len(m.Needs()))
	// the builder fetches what the recipe it picks needs
	res, err := r.Builder.Build(data, j.MRA, r.archive())
	if err != nil {
		fail("%v", err)
		return
	}
	rom := res.ROM
	if accepted := m.AcceptedMD5s(); len(accepted) > 0 && !contains(accepted, res.MD5) {
		fail("built ROM md5 %s doesn't match the MRA (%s); not written", res.MD5, strings.Join(accepted, " or "))
		return
	}
	dest := r.target(j, m)
	if _, err := wfs.WriteFileAtomic(dest, rom); err != nil {
		fail("could not write %s: %v", display(dest), err)
		return
	}
	rec := r.rec()
	rec.Set(dest, data, rom)
	if err := rec.Save(); err != nil {
		r.log("    (could not update the record of built ROMs: %v)", err)
	}
	st.Built++
	check := "md5 ok"
	if len(m.AcceptedMD5s()) == 0 {
		check = "no md5 in MRA"
	}
	r.log("%s: built %s (%d bytes, %s)", label, path.Base(dest), len(rom), check)
}

// Summary prints the end-of-run report; stopped means the user ended the run early.
func (r *Runner) Summary(st *State, stopped bool) {
	if st.Total == 0 {
		return
	}
	r.log("")
	head := "Done"
	if stopped {
		head = "Stopped"
	}
	r.log("%s: %d built, %d already up to date, %d failed.", head, st.Built, st.UpToDate, len(st.Failed))
	if len(st.Failed) > 0 {
		r.log("Failed:")
		for _, f := range st.Failed {
			r.log("  - %s", f)
		}
	}
	if len(st.Skipped) > 0 {
		r.log("Skipped:")
		for _, f := range st.Skipped {
			r.log("  - %s", f)
		}
	}
	if n := st.Net; n.Requests > 0 || n.CacheHits > 0 {
		r.log("Downloaded %.1f MiB in %d request(s); %d file(s) came from the cache.", float64(n.Bytes)/(1<<20), n.Requests, n.CacheHits)
	}
}

func (r *Runner) target(j scan.Job, m *mra.MRA) string {
	return j.CommonDir + "/" + r.Builder.ROMName(m, j.MRA)
}

// display shortens a guest path for messages: "Assets/dkong/common/x.mra".
func display(p string) string {
	if i := strings.Index(p, "/"); i >= 0 {
		return p[i+1:]
	}
	return p
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
