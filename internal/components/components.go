// Package components works out which of fetchmount's components are
// installed, and which build each one is: its version and git short hash.
// `fetchmount components` prints it, as text or JSON (the tray's windows
// run it), and the About window, `fetchmount --info` and `fetchmount
// diagnostics` show it.
//
// Each component reports its own build, so that a component left over
// from another install, or a daemon still running an older binary, shows
// as it is:
//
//	fetchmount      the CLI itself (package version)
//	fetchmountd     the binary on disk: fetchmountd --build-info
//	running daemons over D-Bus (GetVersion), found by their bus names
//	tray            VERSION and COMMIT lines in fetchmount_tray/__init__.py
//	nautilus, nemo, caja
//	                the same lines in the installed extension
//	dolphin         the "@(#)fetchmount VERSION COMMIT" string in the plugin
//
// make writes the version and commit into the Python files and the
// plugins as it installs them. None of this asks the package manager: an
// install by make has none, and the components know better.
package components

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/godbus/dbus/v5"

	"github.com/PaulTrampert/fetchmount/internal/dbusapi"
)

// Component is one installable piece of fetchmount. Version and Commit
// are empty when unknown: a component installed before it carried its
// version, or one built without a commit.
type Component struct {
	// Name identifies it: fetchmount, fetchmountd, tray, dolphin,
	// nautilus, nemo or caja. Title describes it for people.
	Name      string `json:"name"`
	Title     string `json:"title"`
	Installed bool   `json:"installed"`
	// Path is the file the version was read from.
	Path    string `json:"path,omitempty"`
	Version string `json:"version,omitempty"`
	Commit  string `json:"commit,omitempty"`
	// Mismatch is set when the component is installed and was built
	// from another version than the CLI (Differs).
	Mismatch bool `json:"mismatch"`
	// Error says why the version couldn't be read.
	Error string `json:"error,omitempty"`
}

// Daemon is a running daemon's build, which can differ from the
// fetchmountd on disk until it restarts.
type Daemon struct {
	Profile  string `json:"profile"`
	Version  string `json:"version,omitempty"`
	Commit   string `json:"commit,omitempty"`
	Mismatch bool   `json:"mismatch"`
	Error    string `json:"error,omitempty"`
}

// Report is what Collect found. Version and Commit are the CLI's, which
// the others are compared with.
type Report struct {
	Version    string      `json:"version"`
	Commit     string      `json:"commit"`
	Components []Component `json:"components"`
	Daemons    []Daemon    `json:"daemons"`
}

// Locations says where to look for the components, each list in order of
// preference: the first one found is reported.
type Locations struct {
	// Self is the CLI's own path.
	Self string
	// BinDirs are searched for fetchmountd.
	BinDirs []string
	// DataDirs ($prefix/share) hold the tray and the GTK extensions.
	DataDirs []string
	// PluginDirs are Qt's plugin directories, for the Dolphin plugins.
	PluginDirs []string
}

// DefaultLocations looks where installs put the components: first the
// CLI's own prefix (make install's PREFIX, /usr for packages), then the
// usual places. The GTK extensions and the tray are looked for in the
// XDG data directories, as their file managers do.
func DefaultLocations() Locations {
	var l Locations
	if exe, err := os.Executable(); err == nil {
		if r, err := filepath.EvalSymlinks(exe); err == nil {
			exe = r
		}
		l.Self = exe
	}
	prefixes := []string{"/usr/local", "/usr"}
	if l.Self != "" {
		prefixes = append([]string{filepath.Dir(filepath.Dir(l.Self))}, prefixes...)
		l.BinDirs = append(l.BinDirs, filepath.Dir(l.Self))
	}
	l.BinDirs = append(l.BinDirs, filepath.SplitList(os.Getenv("PATH"))...)

	dataHome := os.Getenv("XDG_DATA_HOME")
	if dataHome == "" {
		if home, err := os.UserHomeDir(); err == nil {
			dataHome = filepath.Join(home, ".local/share")
		}
	}
	if dataHome != "" {
		l.DataDirs = append(l.DataDirs, dataHome)
	}
	l.DataDirs = append(l.DataDirs, filepath.Join(prefixes[0], "share"))
	dataDirs := os.Getenv("XDG_DATA_DIRS")
	if dataDirs == "" {
		dataDirs = "/usr/local/share:/usr/share"
	}
	l.DataDirs = append(l.DataDirs, filepath.SplitList(dataDirs)...)

	l.PluginDirs = filepath.SplitList(os.Getenv("QT_PLUGIN_PATH"))
	for _, p := range prefixes {
		// Arch's, Fedora's and Debian's (multiarch) layouts.
		l.PluginDirs = append(l.PluginDirs, filepath.Join(p, "lib/qt6/plugins"), filepath.Join(p, "lib64/qt6/plugins"))
		multi, _ := filepath.Glob(filepath.Join(p, "lib/*/qt6/plugins"))
		l.PluginDirs = append(l.PluginDirs, multi...)
	}
	l.BinDirs, l.DataDirs, l.PluginDirs = dedup(l.BinDirs), dedup(l.DataDirs), dedup(l.PluginDirs)
	return l
}

func dedup(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if s == "" || !filepath.IsAbs(s) {
			continue
		}
		s = filepath.Clean(s)
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// Options is what Collect needs.
type Options struct {
	Locations
	// Version and Commit are the CLI's (package version).
	Version, Commit string
	// BuildInfo asks a fetchmountd binary which build it is. Nil runs
	// it with --build-info (RunBuildInfo).
	BuildInfo func(ctx context.Context, path string) (version, commit string, err error)
	// Bus is the session bus, for the running daemons; nil lists none.
	Bus *dbus.Conn
}

// DaemonTimeout bounds each running daemon's answer: a daemon stuck on
// something else mustn't hold up a report meant to diagnose it.
var DaemonTimeout = 2 * time.Second

// Collect works out which components are installed and their builds.
func Collect(ctx context.Context, o Options) Report {
	r := Report{Version: o.Version, Commit: o.Commit, Daemons: []Daemon{}}
	cli := Component{Name: "fetchmount", Title: "Command-line tool", Installed: true, Path: o.Self,
		Version: o.Version, Commit: o.Commit}
	r.Components = append(r.Components, cli)

	d := Component{Name: "fetchmountd", Title: "Daemon"}
	if p := find(o.BinDirs, "fetchmountd"); p != "" {
		d.Installed, d.Path = true, p
		bi := o.BuildInfo
		if bi == nil {
			bi = RunBuildInfo
		}
		var err error
		if d.Version, d.Commit, err = bi(ctx, p); err != nil {
			d.Error = err.Error()
		}
	}
	r.Components = append(r.Components, d)

	r.Components = append(r.Components,
		fileComponent("tray", "Tray and app", o.DataDirs, readPython, "fetchmount/tray/fetchmount_tray/__init__.py"),
		fileComponent("dolphin", "Dolphin plugins", o.PluginDirs, readStamp,
			"kf6/overlayicon/fetchmountoverlay.so", "kf6/kfileitemaction/fetchmountactions.so"),
		fileComponent("nautilus", "GNOME Files extension", o.DataDirs, readPython, "nautilus-python/extensions/fetchmount.py"),
		fileComponent("nemo", "Nemo extension", o.DataDirs, readPython, "nemo-python/extensions/fetchmount.py"),
		fileComponent("caja", "Caja extension", o.DataDirs, readPython, "caja-python/extensions/fetchmount.py"),
	)
	for i := range r.Components {
		c := &r.Components[i]
		c.Mismatch = c.Installed && Differs(c.Version, c.Commit, o.Version, o.Commit)
	}

	if o.Bus != nil {
		profiles, err := dbusapi.Running(ctx, o.Bus)
		if err == nil {
			for _, p := range profiles {
				dm := Daemon{Profile: p}
				dctx, cancel := context.WithTimeout(ctx, DaemonTimeout)
				var err error
				if dm.Version, dm.Commit, err = dbusapi.NewClient(o.Bus, p).Version(dctx); err != nil {
					dm.Error = err.Error()
				}
				cancel()
				dm.Mismatch = Differs(dm.Version, dm.Commit, o.Version, o.Commit)
				r.Daemons = append(r.Daemons, dm)
			}
		}
	}
	return r
}

// Differs says whether a build (version, commit) is another one than
// the CLI's (cliVersion, cliCommit). An unknown version differs: the
// component predates reporting it. Commits are compared only when both
// are known.
func Differs(version, commit, cliVersion, cliCommit string) bool {
	return version != cliVersion || commit != "" && cliCommit != "" && commit != cliCommit
}

// find returns the first dir/name that exists, for any of names.
func find(dirs []string, names ...string) string {
	for _, d := range dirs {
		for _, n := range names {
			p := filepath.Join(d, n)
			if st, err := os.Stat(p); err == nil && !st.IsDir() {
				return p
			}
		}
	}
	return ""
}

// fileComponent is a component installed as a file found under one of
// dirs, which says its version.
func fileComponent(name, title string, dirs []string, read func(string) (string, string, error), files ...string) Component {
	c := Component{Name: name, Title: title}
	if p := find(dirs, files...); p != "" {
		c.Installed, c.Path = true, p
		var err error
		if c.Version, c.Commit, err = read(p); err != nil {
			c.Error = err.Error()
		}
	}
	return c
}

var (
	pyVersion = regexp.MustCompile(`(?m)^VERSION = "([^"\n]*)"`)
	pyCommit  = regexp.MustCompile(`(?m)^COMMIT = "([^"\n]*)"`)
)

// readPython reads the VERSION and COMMIT lines make writes into the
// tray's package and the GTK extensions. A file without them is from
// before they were added: no version, and no error.
func readPython(path string) (version, commit string, err error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", "", err
	}
	if m := pyVersion.FindSubmatch(b); m != nil {
		version = string(m[1])
	}
	if m := pyCommit.FindSubmatch(b); m != nil {
		commit = string(m[1])
	}
	return version, commit, nil
}

// stampPrefix starts the string the Dolphin plugins carry
// (desktop/dolphin/fetchmount.h): what(1)'s "@(#)" marker, so it can't be
// mistaken for other text in the binary.
var stampPrefix = []byte("@(#)fetchmount ")

// readStamp finds "@(#)fetchmount VERSION COMMIT" in a binary. A plugin
// without one is from before it was added: no version, and no error.
func readStamp(path string) (version, commit string, err error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", "", err
	}
	i := bytes.Index(b, stampPrefix)
	if i < 0 {
		return "", "", nil
	}
	rest := b[i+len(stampPrefix):]
	if end := bytes.IndexByte(rest, 0); end >= 0 {
		rest = rest[:end]
	}
	f := strings.Fields(string(rest))
	if len(f) > 0 {
		version = f[0]
	}
	if len(f) > 1 {
		commit = f[1]
	}
	return version, commit, nil
}

// RunBuildInfo runs fetchmountd --build-info. A fetchmountd from before
// that flag only has --version, which gives the version alone.
func RunBuildInfo(ctx context.Context, path string) (version, commit string, err error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, path, "--build-info").Output()
	if err == nil {
		var v struct{ Version, Commit string }
		if err := json.Unmarshal(out, &v); err != nil {
			return "", "", fmt.Errorf("%s --build-info: %w", path, err)
		}
		return v.Version, v.Commit, nil
	}
	if ctx.Err() != nil {
		return "", "", fmt.Errorf("%s --build-info: %w", path, ctx.Err())
	}
	out, verr := exec.CommandContext(ctx, path, "--version").Output()
	if verr != nil {
		return "", "", fmt.Errorf("%s says neither its build (%v) nor its version (%v)", path, err, verr)
	}
	return strings.TrimSpace(string(out)), "", nil
}

// WriteText writes the report as a table, for people: a row per
// component and per running daemon, with the ones built from another
// version than the CLI marked.
func (r Report) WriteText(w io.Writer) error {
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "COMPONENT\tVERSION\tCOMMIT\tWHERE")
	or := func(s, def string) string {
		if s == "" {
			return def
		}
		return s
	}
	note := func(mismatch bool, errText string) string {
		var n []string
		if mismatch {
			n = append(n, "differs from fetchmount "+or(r.Version, "(unknown)"))
		}
		if errText != "" {
			n = append(n, errText)
		}
		if len(n) == 0 {
			return ""
		}
		return "  (" + strings.Join(n, "; ") + ")"
	}
	for _, c := range r.Components {
		if !c.Installed {
			fmt.Fprintf(tw, "%s\t-\t-\tnot installed\n", c.Name)
			continue
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s%s\n", c.Name, or(c.Version, "unknown"), or(c.Commit, "-"), c.Path,
			note(c.Mismatch, c.Error))
	}
	for _, d := range r.Daemons {
		fmt.Fprintf(tw, "fetchmountd\t%s\t%s\trunning, profile %s%s\n", or(d.Version, "unknown"), or(d.Commit, "-"),
			d.Profile, note(d.Mismatch, d.Error))
	}
	return tw.Flush()
}

// WriteJSON writes the report as one JSON object.
func (r Report) WriteJSON(w io.Writer) error {
	e := json.NewEncoder(w)
	e.SetIndent("", "  ")
	return e.Encode(r)
}
