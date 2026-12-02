// Package nohydrate decides which processes may not download cloud-only
// files (PLAN.md §8.3): file indexers and thumbnailers would otherwise
// download the whole tree as soon as a folder is shown or indexed.
//
// A pattern is matched against a process's names: /proc/<pid>/comm (which
// the kernel cuts to 15 bytes) and the base name of its argv[0]. A pattern
// containing "/" or a space is matched against the whole command line
// instead (arguments joined by spaces): that tells generic workers apart
// by what they run, without refusing an editor whose argument happens to
// match a name pattern. In a pattern, * matches any run of characters
// (including "/" and spaces) and ? one character; case matters.
package nohydrate

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Defaults are always refused. The entries are per desktop; the list is
// shared (PLAN.md §8.3, staging decided 2026-12-02).
var Defaults = []string{
	// KDE: Baloo's indexer and content extractor (also excluded from the
	// mount by configuration, see package indexers).
	"baloo_file*",
	// KDE: thumbnails are made by a kioworker running the thumbnail
	// plugin; kioworkers for other protocols are normal file access.
	"*/kio/thumbnail.so *",
	// GNOME: LocalSearch (Tracker 3) miners and extractors.
	"localsearch*",
	"tracker-miner-fs*",
	"tracker-extract*",
	// Thumbnailers run by gnome-desktop and others (gdk-pixbuf-thumbnailer,
	// totem-video-thumbnailer, ffmpegthumbnailer, evince-thumbnailer, …).
	"*thumbnailer*",
}

// Filter matches processes against patterns.
type Filter struct {
	res  []*regexp.Regexp
	pats []string
	cmd  []bool // matched against the command line
	// Proc is the proc filesystem's root (tests).
	Proc string
}

// New returns a filter for Defaults plus extra.
func New(extra []string) (*Filter, error) {
	f := &Filter{Proc: "/proc"}
	for _, p := range append(append([]string{}, Defaults...), extra...) {
		if strings.TrimSpace(p) == "" {
			return nil, fmt.Errorf("empty no-hydrate pattern")
		}
		f.res = append(f.res, compile(p))
		f.pats = append(f.pats, p)
		f.cmd = append(f.cmd, strings.ContainsAny(p, "/ "))
	}
	return f, nil
}

func compile(glob string) *regexp.Regexp {
	var b strings.Builder
	b.WriteString("^")
	for _, r := range glob {
		switch r {
		case '*':
			b.WriteString(".*")
		case '?':
			b.WriteString(".")
		default:
			b.WriteString(regexp.QuoteMeta(string(r)))
		}
	}
	b.WriteString("$")
	return regexp.MustCompile(b.String())
}

// Process describes a process for matching.
type Process struct {
	Comm    string // /proc/<pid>/comm
	Argv0   string // base name of argv[0]
	Cmdline string // argv joined by spaces
}

func (p Process) String() string {
	if p.Cmdline != "" {
		return p.Cmdline
	}
	return p.Comm
}

// Read describes process pid. A process that is gone has empty fields.
func (f *Filter) Read(pid uint32) Process {
	dir := filepath.Join(f.Proc, fmt.Sprint(pid))
	var p Process
	if b, err := os.ReadFile(filepath.Join(dir, "comm")); err == nil {
		p.Comm = strings.TrimRight(string(b), "\n")
	}
	if b, err := os.ReadFile(filepath.Join(dir, "cmdline")); err == nil && len(b) > 0 {
		args := bytes.Split(bytes.TrimRight(b, "\x00"), []byte{0})
		p.Argv0 = filepath.Base(string(args[0]))
		p.Cmdline = string(bytes.Join(args, []byte(" ")))
	}
	return p
}

// Match returns the first pattern p matches.
func (f *Filter) Match(p Process) (string, bool) {
	for i, re := range f.res {
		targets := []string{p.Comm, p.Argv0}
		if f.cmd[i] {
			targets = []string{p.Cmdline}
		}
		for _, s := range targets {
			if s != "" && re.MatchString(s) {
				return f.pats[i], true
			}
		}
	}
	return "", false
}

// Refused reports whether process pid may not download, and describes it.
// pid 0 (the kernel, or unknown) is never refused.
func (f *Filter) Refused(pid uint32) (Process, string, bool) {
	if f == nil || pid == 0 {
		return Process{}, "", false
	}
	p := f.Read(pid)
	pat, ok := f.Match(p)
	return p, pat, ok
}
