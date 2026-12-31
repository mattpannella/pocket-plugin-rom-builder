// Package runner is the plugin's flow, kept free of Extism so it can be tested
// natively.
package runner

import (
	"errors"
	"fmt"
	"path"
	"strings"

	"github.com/mattpannella/pocket-plugin-rom-builder/internal/archive"
	"github.com/mattpannella/pocket-plugin-rom-builder/internal/build"
	"github.com/mattpannella/pocket-plugin-rom-builder/internal/local"
	"github.com/mattpannella/pocket-plugin-rom-builder/internal/mra"
	"github.com/mattpannella/pocket-plugin-rom-builder/internal/record"
	"github.com/mattpannella/pocket-plugin-rom-builder/internal/scan"
	"github.com/mattpannella/pocket-plugin-rom-builder/internal/wfs"
)

type Config struct {
	Card      string
	CacheRoot string   // "" keeps downloads in memory
	Items     []string // nil = archive.DefaultItems
	Base      string   // "" = archive.DefaultBase
	// MaxResponse is the host's HTTP response limit; 0 = Extism's default
	MaxResponse int64
	Record      string // "" = don't keep a record of built ROMs
	MAMEDir     string // the user's own MAME set, tried before archive.org; "" = none
}

type State struct {
	Jobs     []scan.Job
	Total    int
	UpToDate int
	Built    int
	Failed   []string
	Skipped  []string
	Net      archive.Stats
	Local    int // files read from the user's MAME folder
}

type Runner struct {
	Cfg     Config
	HTTP    archive.HTTP
	Builder build.Builder
	Log     func(string)

	chain  archive.Chain
	local  *local.Dir
	record *record.Record
}

func (r *Runner) log(format string, args ...any) {
	if r.Log != nil {
		r.Log(fmt.Sprintf(format, args...))
	}
}

func (r *Runner) rec() *record.Record {
	if r.record == nil {
		var err error
		if r.record, err = record.Load(r.Cfg.Record); err != nil {
			r.log("Warning: %v; ignoring %s.", err, display(r.Cfg.Record))
		}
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
			r.chain = append(r.chain, &archive.Client{Base: r.Cfg.Base, Item: item, Cache: cache, HTTP: r.HTTP, Log: r.Log, MaxResponse: r.Cfg.MaxResponse})
		}
	}
	return r.chain
}

// source tries the user's MAME folder, if any, before archive.org.
func (r *Runner) source() build.Source {
	if r.Cfg.MAMEDir != "" && r.local == nil {
		r.local = &local.Dir{Root: r.Cfg.MAMEDir, Log: r.Log}
	}
	if r.local == nil {
		return r.archive()
	}
	return layered{r.local, r.archive()}
}

type layered struct {
	local *local.Dir
	chain archive.Chain
}

func (l layered) Fetch(p mra.Part) ([]byte, error) {
	b, err := l.local.Fetch(p)
	if !errors.Is(err, build.ErrNotFound) {
		return b, err
	}
	return l.chain.Fetch(p)
}

// Kinds leaves out the MAME folder: its kind is unknown, and it is tried
// first whatever the recipe.
func (l layered) Kinds() []string { return l.chain.Kinds() }

func (l layered) ForTypes(types []string) build.Source {
	ch, ok := l.chain.ForTypes(types).(archive.Chain)
	if !ok {
		return l
	}
	return layered{l.local, ch}
}

// Scan finds the MRAs and keeps those whose ROM is missing or wrong.
func (r *Runner) Scan() (*State, error) {
	jobs, unreadable, err := scan.Find(r.Cfg.Card)
	if err != nil {
		return nil, fmt.Errorf("could not read the SD card: %w", err)
	}
	st := &State{Total: len(jobs)}
	for _, u := range unreadable {
		st.Failed = append(st.Failed, display(u))
	}
	platforms := map[string]bool{}
	// The 8-character ROM names can collide (Air Duel World and Japan both
	// make airdum72.rom): build one MRA per file, or each run would rebuild
	// the file from the other MRA.
	claimed := map[string]string{}
	for _, j := range jobs {
		platforms[j.Platform] = true
		data, m, err := readMRA(j.MRAPath)
		if err != nil {
			st.Failed = append(st.Failed, fmt.Sprintf("%s: %v", display(j.MRAPath), err))
			continue
		}
		files, err := scan.Files(j.CommonDir, j.MRAPath, m)
		if err != nil {
			st.Failed = append(st.Failed, fmt.Sprintf("%s: %v", display(j.MRAPath), err))
			continue
		}
		if f, other := firstClaimed(claimed, files); other != "" {
			st.Skipped = append(st.Skipped, fmt.Sprintf("%s: makes the same file as %s (%s); only that one is built",
				display(j.MRAPath), display(other), path.Base(f)))
			continue
		}
		needed := false
		for _, f := range files {
			claimed[f.Path] = j.MRAPath
			needed = needed || r.rec().NeedsBuild(f.Path, data)
		}
		if !needed {
			st.UpToDate++
			continue
		}
		st.Jobs = append(st.Jobs, j)
	}
	if st.Total == 0 {
		r.log("No MRA files found under Assets on the SD card; nothing to do.")
	} else {
		r.log("Found %d MRA file(s) for %d platform(s): %d up to date, %d to build.",
			st.Total, len(platforms), st.UpToDate, len(st.Jobs))
		for _, sk := range st.Skipped {
			r.log("  skipping %s", sk)
		}
	}
	return st, nil
}

func firstClaimed(claimed map[string]string, files []scan.File) (file, by string) {
	for _, f := range files {
		if other, ok := claimed[f.Path]; ok {
			return f.Path, other
		}
	}
	return "", ""
}

// Work builds every queued ROM.
func (r *Runner) Work(st *State) {
	defer r.collectStats(st)
	defer r.closeLocal()
	for i, j := range st.Jobs {
		r.buildOne(st, j, i+1, len(st.Jobs))
	}
}

func (r *Runner) collectStats(st *State) {
	st.Net.Add(r.chain.TakeStats())
	if r.local != nil {
		st.Local += r.local.Hits
		r.local.Hits = 0
	}
}

func (r *Runner) closeLocal() {
	if r.local != nil {
		r.local.Close()
	}
}

func (r *Runner) buildOne(st *State, j scan.Job, n, of int) {
	label := fmt.Sprintf("[%d/%d] %s", n, of, display(j.MRAPath))
	fail := func(format string, args ...any) {
		msg := fmt.Sprintf(format, args...)
		r.log("%s: %s", label, msg)
		st.Failed = append(st.Failed, display(j.MRAPath)+": "+msg)
	}
	data, m, err := readMRA(j.MRAPath)
	if err != nil {
		fail("%v", err)
		return
	}
	all, err := scan.Files(j.CommonDir, j.MRAPath, m)
	if err != nil {
		fail("%v", err)
		return
	}
	// only the files that need it: one another tool put there stays as it is
	rec := r.rec()
	var files []scan.File
	needs := map[string]bool{}
	for _, f := range all {
		if rec.NeedsBuild(f.Path, data) {
			files = append(files, f)
			for _, p := range f.MRA.Needs() {
				needs[p.String()] = true
			}
		}
	}
	if len(files) == 0 {
		st.UpToDate++
		return
	}
	r.log("%s: fetching %d file(s)...", label, len(needs))
	// build every file before writing any, so a game is never half built
	results := make([]build.Result, len(files))
	for i, f := range files {
		name := ""
		if len(all) > 1 {
			name = path.Base(f.Path) + ": "
		}
		res, err := r.Builder.Build(f.MRA, r.source())
		var mismatch *build.MD5MismatchError
		if errors.As(err, &mismatch) {
			fail("%s%v; nothing written", name, err)
			return
		}
		if err != nil {
			fail("%s%v", name, err)
			return
		}
		if got := record.MD5(res.ROM); f.MD5 != "" && got != f.MD5 {
			fail("%sbuilt file md5 %s doesn't match the instance JSON (%s); nothing written", name, got, f.MD5)
			return
		}
		results[i] = res
	}
	for i, f := range files {
		if err := wfs.ReplaceFile(f.Path, results[i].ROM); err != nil {
			fail("could not write %s: %v", display(f.Path), err)
			return
		}
		rec.Set(f.Path, data, results[i].ROM)
		r.log("%s: built %s (%d bytes, %s)", label, strings.TrimPrefix(f.Path, j.CommonDir+"/"), len(results[i].ROM), checks(f, results[i]))
	}
	if err := rec.Save(); err != nil {
		r.log("    (could not update the record of built ROMs: %v)", err)
	}
	st.Built++
}

func checks(f scan.File, res build.Result) string {
	var ok []string
	switch {
	case len(f.MRA.AcceptedMD5s()) > 0:
		ok = append(ok, "md5 ok")
	case f.MRA.ROMs[res.Recipe].AsmMD5 != "":
		ok = append(ok, "asm_md5 ok")
	}
	if f.MD5 != "" {
		ok = append(ok, "instance md5 ok")
	}
	if len(ok) == 0 {
		return "no md5 in MRA"
	}
	return strings.Join(ok, ", ")
}

// Summary prints the end-of-run report.
func (r *Runner) Summary(st *State) {
	if st.Total == 0 {
		return
	}
	r.log("")
	r.log("Done: %d built, %d already up to date, %d failed.", st.Built, st.UpToDate, len(st.Failed))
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
	if st.Local > 0 {
		r.log("%d file(s) came from your MAME folder.", st.Local)
	}
	if n := st.Net; n.Requests > 0 || n.CacheHits > 0 {
		r.log("Downloaded %.1f MiB in %d request(s); %d file(s) came from the cache.",
			float64(n.Bytes)/(1<<20), n.Requests, n.CacheHits)
	}
}

func readMRA(file string) ([]byte, *mra.MRA, error) {
	data, err := wfs.ReadFile(file)
	if err != nil {
		return nil, nil, fmt.Errorf("could not read the MRA: %w", err)
	}
	m, err := mra.Parse(data)
	if err != nil {
		return nil, nil, err
	}
	return data, m, nil
}

func display(p string) string {
	if _, rest, ok := strings.Cut(p, "/"); ok {
		return rest
	}
	return p
}
