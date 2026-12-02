package node

import (
	"fmt"
	"path"
)

// DefaultIgnore lists editor and office temporary files that are never
// synced (PLAN.md §8.5). They exist only in the local directory.
var DefaultIgnore = []string{
	"*.swp", "*.swo", "*.swx", "*.swpx", // vim swap files (.name.swp)
	"4913",       // vim's "can I write here" probe
	"*~",         // vim/emacs/gedit backups
	"#*#", ".#*", // emacs autosave and lock files
	".~lock.*#",              // LibreOffice lock files
	"~$*",                    // Microsoft Office lock files
	".goutputstream-*",       // GTK (gedit, …) save temporaries
	".*.kate-swp",            // Kate swap files
	".nfs*", ".fuse_hidden*", // files deleted while open on network filesystems
}

// Ignore matches file names against glob patterns (path.Match syntax,
// applied to the base name only).
type Ignore struct {
	patterns []string
}

// NewIgnore returns a matcher for DefaultIgnore plus extra.
func NewIgnore(extra []string) (*Ignore, error) {
	all := append(append([]string{}, DefaultIgnore...), extra...)
	for _, p := range all {
		if _, err := path.Match(p, ""); err != nil {
			return nil, fmt.Errorf("ignore pattern %q: %w", p, err)
		}
	}
	return &Ignore{patterns: all}, nil
}

// Match reports whether a file called name is local-only.
func (i *Ignore) Match(name string) bool {
	if i == nil {
		return false
	}
	for _, p := range i.patterns {
		if ok, _ := path.Match(p, name); ok {
			return true
		}
	}
	return false
}
