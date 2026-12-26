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
//
// A pattern starting with "main:" matches only a process's main thread
// (FUSE reports the calling thread). That is the GUI thread of a Qt or GTK
// program: a download there freezes the window until it completes, so a
// file manager's main thread never downloads, while its worker threads
// (copies, KIO's in-process file worker) still do.
//
// A pattern starting with "tree:" also matches the programs a matching
// process starts, and those they start: a thumbnailer can leave the reading
// to a helper whose name says nothing (gs, which the user runs too). It is
// only for programs that never start one for the user: a file manager's
// children include every document's editor.
package nohydrate

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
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
	// Some plugins have another program read the file: gsthumbnail.so runs
	// gs for PDFs (#174), djvuthumbnail.so ddjvu, comicbookthumbnail.so unrar.
	"tree:*/kio/thumbnail.so *",
	// GNOME: LocalSearch (Tracker 3) miners and extractors.
	"localsearch*",
	"tracker-miner-fs*",
	"tracker-extract*",
	// Thumbnailers run by gnome-desktop and others (gdk-pixbuf-thumbnailer,
	// totem-video-thumbnailer, ffmpegthumbnailer, evince-thumbnailer, …).
	"*thumbnailer*",
	// Dolphin's GUI thread: context menu plugins sniff file content while
	// the menu is built (Ark's Extract action reads every file right-clicked).
	"main:dolphin",
}

// Filter matches processes against patterns.
type Filter struct {
	res  []*regexp.Regexp
	pats []string
	cmd  []bool // matched against the command line
	main []bool // only a process's main thread
	tree []bool // the programs it starts too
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
		glob, main := strings.CutPrefix(p, "main:")
		tree := false
		if !main {
			glob, tree = strings.CutPrefix(p, "tree:")
		}
		if strings.TrimSpace(glob) == "" {
			return nil, fmt.Errorf("empty no-hydrate pattern %q", p)
		}
		f.res = append(f.res, compile(glob))
		f.pats = append(f.pats, p)
		f.cmd = append(f.cmd, strings.ContainsAny(glob, "/ "))
		f.main = append(f.main, main)
		f.tree = append(f.tree, tree)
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

// Process describes a process (one of its threads) for matching.
type Process struct {
	Comm    string // /proc/<pid>/comm (a thread's name, for a thread)
	Argv0   string // base name of argv[0]
	Cmdline string // argv joined by spaces
	Main    bool   // the process's main thread
	Parent  uint32 // the parent's process ID; 0 if none or unknown
}

func (p Process) String() string {
	if p.Cmdline != "" {
		return p.Cmdline
	}
	return p.Comm
}

// Read describes thread pid (a process ID is its main thread's). A
// thread that is gone has empty fields.
func (f *Filter) Read(pid uint32) Process {
	dir := filepath.Join(f.Proc, fmt.Sprint(pid))
	var p Process
	if b, err := os.ReadFile(filepath.Join(dir, "status")); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			if v, ok := strings.CutPrefix(line, "Tgid:"); ok {
				p.Main = strings.TrimSpace(v) == fmt.Sprint(pid)
			} else if v, ok := strings.CutPrefix(line, "PPid:"); ok {
				n, _ := strconv.ParseUint(strings.TrimSpace(v), 10, 32)
				p.Parent = uint32(n)
				break // the kernel writes it after Tgid
			}
		}
	}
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
	return f.match(p, false)
}

// match is Match; with started, only for the patterns that cover the
// programs p starts.
func (f *Filter) match(p Process, started bool) (string, bool) {
	for i, re := range f.res {
		if f.main[i] && !p.Main || started && !f.tree[i] {
			continue
		}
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

// maxParents limits how far up Refused looks. A thumbnailer's helper is its
// child, or a grandchild when a shell script wraps it.
const maxParents = 2

// Refused reports whether process pid may not download, and describes it.
// pid 0 (the kernel, or unknown) is never refused. Nor is a program for its
// parents' sake when they can't be read: a parent can exit at any time, and
// its child then belongs to init or the systemd user manager.
func (f *Filter) Refused(pid uint32) (Process, string, bool) {
	if f == nil || pid == 0 {
		return Process{}, "", false
	}
	p := f.Read(pid)
	if pat, ok := f.Match(p); ok {
		return p, pat, true
	}
	parent := p.Parent
	for i := 0; i < maxParents && parent > 1; i++ {
		pp := f.Read(parent)
		if pat, ok := f.match(pp, true); ok {
			return p, pat, true
		}
		parent = pp.Parent
	}
	return p, "", false
}
