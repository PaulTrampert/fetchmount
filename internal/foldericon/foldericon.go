// Package foldericon picks the icon for a profile's local folder (the
// mount root) from the user's icon theme (issue #18): a branded folder
// for the profile's provider if the theme has one, else a cloud folder,
// else a remote folder, else nothing (the plain folder). We ship no
// folder icon of our own; these names belong to icon themes.
package foldericon

import (
	"bufio"
	"os"
	"path/filepath"
	"strings"
)

// Generic names, tried after a branded one.
const (
	Cloud  = "folder-cloud"
	Remote = "folder-remote"
)

// branded maps an rclone backend type to the theme name of its folder.
// webdav is branded by its vendor (see Candidates).
var branded = map[string]string{
	"onedrive": "folder-onedrive",
	"drive":    "folder-gdrive",
	"dropbox":  "folder-dropbox",
}

var brandedWebDAV = map[string]string{
	"owncloud":  "folder-owncloud",
	"nextcloud": "folder-nextcloud",
}

// Candidates returns the icon names to try for a profile whose remote has
// backend type typ (and, for webdav, vendor), best first. A wrapping
// backend (crypt, alias, union) has no branded name: typ is that of the
// remote the profile names.
func Candidates(typ, vendor string) []string {
	var out []string
	if n, ok := branded[typ]; ok {
		out = append(out, n)
	} else if typ == "webdav" {
		if n, ok := brandedWebDAV[vendor]; ok {
			out = append(out, n)
		}
	}
	return append(out, Cloud, Remote)
}

// Theme looks icon names up in an icon theme and the themes it inherits
// from, following the freedesktop icon theme specification, but without
// its fallback of stripping a name's last dash-separated part: that would
// turn folder-onedrive into folder and skip the generic names.
type Theme struct {
	// Dirs are the base directories that hold themes, in order
	// (BaseDirs by default).
	Dirs []string
}

// BaseDirs returns the icon base directories of the specification:
// $HOME/.icons, $XDG_DATA_HOME/icons, then $XDG_DATA_DIRS/icons.
func BaseDirs() []string {
	home, _ := os.UserHomeDir()
	var out []string
	if home != "" {
		out = append(out, filepath.Join(home, ".icons"))
	}
	dataHome := os.Getenv("XDG_DATA_HOME")
	if dataHome == "" && home != "" {
		dataHome = filepath.Join(home, ".local", "share")
	}
	if dataHome != "" {
		out = append(out, filepath.Join(dataHome, "icons"))
	}
	dataDirs := os.Getenv("XDG_DATA_DIRS")
	if dataDirs == "" {
		dataDirs = "/usr/local/share:/usr/share"
	}
	for _, d := range strings.Split(dataDirs, ":") {
		if d != "" {
			out = append(out, filepath.Join(d, "icons"))
		}
	}
	return out
}

// Resolve returns the first of names that theme (or a theme it inherits
// from, down to hicolor) has, or "" if it has none of them.
func (t Theme) Resolve(theme string, names []string) string {
	chain := t.chain(theme)
	for _, n := range names {
		for _, th := range chain {
			if t.has(th, n) {
				return n
			}
		}
	}
	return ""
}

// chain returns theme and the themes it inherits from, depth first as the
// specification looks them up, each once, ending with hicolor.
func (t Theme) chain(theme string) []string {
	var out []string
	seen := map[string]bool{}
	var walk func(string)
	walk = func(name string) {
		if name == "" || seen[name] {
			return
		}
		seen[name] = true
		out = append(out, name)
		for _, p := range t.index(name).inherits {
			walk(p)
		}
	}
	walk(theme)
	if !seen["hicolor"] {
		out = append(out, "hicolor")
	}
	return out
}

type index struct {
	dirs     []string // Directories and ScaledDirectories
	inherits []string
}

// index reads a theme's index.theme from the first base directory that
// has it.
func (t Theme) index(theme string) index {
	for _, base := range t.Dirs {
		f, err := os.Open(filepath.Join(base, theme, "index.theme"))
		if err != nil {
			continue
		}
		defer f.Close()
		var ix index
		inTheme := false
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if strings.HasPrefix(line, "[") {
				inTheme = line == "[Icon Theme]"
				continue
			}
			k, v, ok := strings.Cut(line, "=")
			if !inTheme || !ok {
				continue
			}
			switch strings.TrimSpace(k) {
			case "Directories", "ScaledDirectories":
				ix.dirs = append(ix.dirs, list(v)...)
			case "Inherits":
				ix.inherits = list(v)
			}
		}
		return ix
	}
	return index{}
}

func list(v string) []string {
	var out []string
	for _, s := range strings.Split(v, ",") {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// has reports whether theme itself has an icon called name, in any of the
// directories its index lists, in any base directory.
func (t Theme) has(theme, name string) bool {
	ix := t.index(theme)
	for _, base := range t.Dirs {
		for _, d := range ix.dirs {
			for _, ext := range []string{".svg", ".png", ".xpm", ".svgz"} {
				if _, err := os.Stat(filepath.Join(base, theme, d, name+ext)); err == nil {
					return true
				}
			}
		}
	}
	return false
}

// KDETheme returns the icon theme KDE uses: [Icons] Theme in the first
// kdeglobals that sets it ($XDG_CONFIG_HOME, then $XDG_CONFIG_DIRS), else
// breeze.
func KDETheme() string {
	var dirs []string
	if d := os.Getenv("XDG_CONFIG_HOME"); d != "" {
		dirs = append(dirs, d)
	} else if home, err := os.UserHomeDir(); err == nil {
		dirs = append(dirs, filepath.Join(home, ".config"))
	}
	cfgDirs := os.Getenv("XDG_CONFIG_DIRS")
	if cfgDirs == "" {
		cfgDirs = "/etc/xdg"
	}
	dirs = append(dirs, strings.Split(cfgDirs, ":")...)
	for _, d := range dirs {
		if d == "" {
			continue
		}
		if th := kdeglobalsTheme(filepath.Join(d, "kdeglobals")); th != "" {
			return th
		}
	}
	return "breeze"
}

func kdeglobalsTheme(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	in := false
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(line, "[") {
			in = line == "[Icons]"
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		// Keys may carry KConfig flags such as Theme[$e].
		if in && ok && (strings.TrimSpace(k) == "Theme" || strings.HasPrefix(strings.TrimSpace(k), "Theme[")) {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
