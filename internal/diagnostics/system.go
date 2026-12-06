package diagnostics

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Dependency is a piece of the system fetchmount relies on but doesn't
// link in. One that isn't installed is reported as such: most systems
// have only one desktop, so a missing one is normal, not an error.
type Dependency struct {
	// Name identifies it (kernel, fusermount3, plasma, …). Title
	// describes it for people.
	Name      string `json:"name"`
	Title     string `json:"title"`
	Installed bool   `json:"installed"`
	Version   string `json:"version,omitempty"`
	// Path is the program or library the version came from.
	Path string `json:"path,omitempty"`
	// Error says why an installed one's version couldn't be read.
	Error string `json:"error,omitempty"`
}

// SystemOptions says where to look. Tests point them at a fake system.
type SystemOptions struct {
	// BinDirs are searched for programs (PATH).
	BinDirs []string
	// ExecDirs are searched for helper programs that aren't on PATH,
	// such as gvfsd (/usr/libexec, or /usr/lib on Arch).
	ExecDirs []string
	// LibDirs are searched for shared libraries, in order of preference.
	LibDirs []string
	// OSRelease is /etc/os-release, Kernel /proc/sys/kernel/osrelease.
	OSRelease, Kernel string
	// Getenv reads the session's environment (XDG_CURRENT_DESKTOP, …).
	Getenv func(string) string
}

// DefaultSystemOptions looks where distributions install things.
func DefaultSystemOptions() SystemOptions {
	libs := []string{"/usr/local/lib64", "/usr/local/lib"}
	// Debian's multiarch directory for this machine first: another
	// architecture's (i386) may be there too.
	if t, ok := map[string]string{"amd64": "x86_64-linux-gnu", "arm64": "aarch64-linux-gnu",
		"riscv64": "riscv64-linux-gnu", "ppc64le": "powerpc64le-linux-gnu", "s390x": "s390x-linux-gnu"}[runtime.GOARCH]; ok {
		libs = append(libs, "/usr/lib/"+t)
	}
	// Fedora's 64-bit directory before /usr/lib, which holds its 32-bit
	// libraries.
	libs = append(libs, "/usr/lib64", "/usr/lib")
	return SystemOptions{
		BinDirs:   filepath.SplitList(os.Getenv("PATH")),
		ExecDirs:  []string{"/usr/libexec", "/usr/local/libexec", "/usr/lib", "/usr/lib/gvfs"},
		LibDirs:   libs,
		OSRelease: "/etc/os-release",
		Kernel:    "/proc/sys/kernel/osrelease",
		Getenv:    os.Getenv,
	}
}

// probe works out one dependency.
type probe struct {
	name, title string
	// A program and its arguments, run to print its version. exec says
	// it's a helper found in ExecDirs rather than on PATH; qt that it is
	// a Qt program, which needs a display unless told otherwise.
	cmd      []string
	exec, qt bool
	// A shared library: its file name up to ".so". Its version is in
	// its real file name (libfuse3.so.3.16.2); glib converts GLib's
	// (libglib-2.0.so.0.8400.1).
	lib  string
	glib bool
	// Something else (os-release, the kernel, the session).
	read func(SystemOptions) Dependency
}

// probes are the dependencies the report lists, in its order: the
// system, FUSE and the session's plumbing, then each desktop with its
// libraries and file manager, then the tray's runtime.
var probes = []probe{
	{name: "distribution", title: "Distribution", read: readOSRelease},
	{name: "kernel", title: "Linux kernel", read: readKernel},
	{name: "session", title: "Desktop session", read: readSession},
	{name: "fusermount3", title: "FUSE mount helper", cmd: []string{"fusermount3", "--version"}},
	{name: "libfuse", title: "FUSE library", lib: "libfuse3"},
	{name: "systemd", title: "systemd", cmd: []string{"systemctl", "--version"}},
	{name: "dbus-broker", title: "D-Bus broker", cmd: []string{"dbus-broker", "--version"}},
	{name: "dbus-daemon", title: "D-Bus daemon", cmd: []string{"dbus-daemon", "--version"}},
	// Not plasmashell --version: without a display it crashes (Fedora
	// 43, Plasma 6.5), which leaves a core dump and a crash report.
	// libplasma is released with Plasma, under its version.
	{name: "plasma", title: "KDE Plasma", lib: "libPlasma"},
	{name: "kio", title: "KDE Frameworks (KIO)", lib: "libKF6KIOCore"},
	{name: "dolphin", title: "Dolphin", cmd: []string{"dolphin", "--version"}, qt: true},
	{name: "gnome-shell", title: "GNOME Shell", cmd: []string{"gnome-shell", "--version"}},
	{name: "nautilus", title: "GNOME Files (Nautilus)", cmd: []string{"nautilus", "--version"}},
	{name: "nemo", title: "Nemo", cmd: []string{"nemo", "--version"}},
	{name: "caja", title: "Caja", cmd: []string{"caja", "--version"}},
	{name: "glib", title: "GLib", lib: "libglib-2.0", glib: true},
	{name: "gvfs", title: "GVfs", cmd: []string{"gvfsd", "--version"}, exec: true},
	{name: "qt", title: "Qt", lib: "libQt6Core"},
	{name: "python", title: "Python", cmd: []string{"python3", "--version"}},
	{name: "pyside6", title: "PySide6", cmd: []string{"python3", "-c", "import PySide6; print(PySide6.__version__)"}},
}

// ProbeTimeout bounds each program asked for its version: a program
// that hangs (waiting for a display, say) mustn't hold up the report.
var ProbeTimeout = 5 * time.Second

// System works out the dependencies' versions. The programs run at
// once, each with ProbeTimeout.
func System(ctx context.Context, o SystemOptions) []Dependency {
	out := make([]Dependency, len(probes))
	var wg sync.WaitGroup
	for i, p := range probes {
		wg.Go(func() { out[i] = p.run(ctx, o) })
	}
	wg.Wait()
	return out
}

func (p probe) run(ctx context.Context, o SystemOptions) Dependency {
	var d Dependency
	switch {
	case p.read != nil:
		d = p.read(o)
	case p.lib != "":
		d = readLib(o.LibDirs, p.lib, p.glib)
	default:
		d = p.runCmd(ctx, o)
	}
	d.Name, d.Title = p.name, p.title
	return d
}

func (p probe) runCmd(ctx context.Context, o SystemOptions) Dependency {
	var d Dependency
	dirs := o.BinDirs
	if p.exec {
		dirs = o.ExecDirs
	}
	path := lookPath(dirs, p.cmd[0])
	if path == "" {
		return d
	}
	d.Installed, d.Path = true, path
	ctx, cancel := context.WithTimeout(ctx, ProbeTimeout)
	defer cancel()
	c := exec.CommandContext(ctx, path, p.cmd[1:]...)
	if p.qt {
		// --version needs no window: Qt's offscreen platform answers it
		// with no display, and nothing flashes up on one.
		c.Env = append(os.Environ(), "QT_QPA_PLATFORM=offscreen")
	}
	var stderr bytes.Buffer
	c.Stderr = &stderr
	b, err := c.Output()
	line := firstLine(b)
	if line == "" {
		line = firstLine(stderr.Bytes())
	}
	switch {
	case ctx.Err() != nil:
		d.Error = fmt.Sprintf("%s didn't answer in %s", strings.Join(p.cmd, " "), ProbeTimeout)
	case err != nil:
		d.Error = fmt.Sprintf("%s: %v", strings.Join(p.cmd, " "), err)
		if line != "" {
			d.Error += ": " + line
		}
	case line == "":
		d.Error = strings.Join(p.cmd, " ") + " printed nothing"
	default:
		d.Version = versionIn(line)
	}
	return d
}

func lookPath(dirs []string, name string) string {
	for _, dir := range dirs {
		if dir == "" || !filepath.IsAbs(dir) {
			continue
		}
		p := filepath.Join(dir, name)
		if st, err := os.Stat(p); err == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
			return p
		}
	}
	return ""
}

func firstLine(b []byte) string {
	s, _, _ := strings.Cut(strings.TrimSpace(string(b)), "\n")
	return strings.TrimSpace(s)
}

// versionIn takes the version from a program's --version line: the line
// from its first word that starts with a digit, so that "GNOME Shell
// 49.1" gives "49.1" and "systemd 257 (257.5-1-arch)" gives "257
// (257.5-1-arch)". A line with no such word is kept whole.
func versionIn(line string) string {
	f := strings.Fields(line)
	for i, w := range f {
		if w[0] >= '0' && w[0] <= '9' {
			return strings.Join(f[i:], " ")
		}
	}
	return line
}

// readLib finds a shared library's real file (base.so.X.Y.Z, which its
// SONAME links point to) and takes the version from its name. Within a
// directory the newest is reported; the first directory with one wins.
func readLib(dirs []string, base string, glib bool) Dependency {
	for _, dir := range dirs {
		names, _ := filepath.Glob(filepath.Join(dir, base+".so.*"))
		var best []int
		var bestPath string
		for _, n := range names {
			v := parseVersion(strings.TrimPrefix(filepath.Base(n), base+".so."))
			if len(v) < 3 {
				continue // a SONAME link (libfoo.so.3), or not a version
			}
			if st, err := os.Lstat(n); err != nil || !st.Mode().IsRegular() {
				continue
			}
			if best == nil || slices.Compare(v, best) > 0 {
				best, bestPath = v, n
			}
		}
		if best == nil {
			continue
		}
		if glib {
			// GLib names its library 0.(binary age - interface age).
			// (interface age), where the binary age is 100 * minor +
			// micro: 2.84.1 is libglib-2.0.so.0.8400.1, and 2.83.2, a
			// development release, 0.8302.0.
			age := best[1] + best[2]
			best = []int{2, age / 100, age % 100}
		}
		s := make([]string, len(best))
		for i, n := range best {
			s[i] = strconv.Itoa(n)
		}
		return Dependency{Installed: true, Path: bestPath, Version: strings.Join(s, ".")}
	}
	return Dependency{}
}

// parseVersion parses "3.16.2"; nil if any part isn't a number.
func parseVersion(s string) []int {
	var v []int
	for _, p := range strings.Split(s, ".") {
		n, err := strconv.Atoi(p)
		if err != nil {
			return nil
		}
		v = append(v, n)
	}
	return v
}

// readOSRelease gives the distribution's PRETTY_NAME (else NAME and
// VERSION_ID) from os-release.
func readOSRelease(o SystemOptions) Dependency {
	f, err := os.Open(o.OSRelease)
	if err != nil {
		if os.IsNotExist(err) {
			return Dependency{}
		}
		return Dependency{Installed: true, Path: o.OSRelease, Error: err.Error()}
	}
	defer f.Close()
	vals := map[string]string{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		k, v, ok := strings.Cut(strings.TrimSpace(sc.Text()), "=")
		if !ok || strings.HasPrefix(k, "#") {
			continue
		}
		if u, err := strconv.Unquote(v); err == nil {
			v = u
		} else {
			v = strings.Trim(v, `"'`)
		}
		vals[k] = v
	}
	d := Dependency{Installed: true, Path: o.OSRelease, Version: vals["PRETTY_NAME"]}
	if d.Version == "" {
		d.Version = strings.TrimSpace(vals["NAME"] + " " + vals["VERSION_ID"])
	}
	return d
}

func readKernel(o SystemOptions) Dependency {
	b, err := os.ReadFile(o.Kernel)
	if err != nil {
		return Dependency{Installed: true, Error: err.Error()}
	}
	return Dependency{Installed: true, Version: strings.TrimSpace(string(b))}
}

// readSession says which desktop the command runs in, and whether it is
// Wayland or X11: both change how the tray and the file managers behave.
func readSession(o SystemOptions) Dependency {
	getenv := o.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	var parts []string
	for _, k := range []string{"XDG_CURRENT_DESKTOP", "XDG_SESSION_TYPE"} {
		if v := getenv(k); v != "" {
			parts = append(parts, v)
		}
	}
	if len(parts) == 0 {
		return Dependency{}
	}
	return Dependency{Installed: true, Version: strings.Join(parts, ", ")}
}
