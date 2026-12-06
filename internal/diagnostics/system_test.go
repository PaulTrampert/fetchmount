package diagnostics

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func write(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

func link(t *testing.T, target, path string) {
	t.Helper()
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
}

func byName(ds []Dependency) map[string]Dependency {
	m := map[string]Dependency{}
	for _, d := range ds {
		m[d.Name] = d
	}
	return m
}

// A fake Plasma system on Fedora's layout: some programs, some
// libraries, the GNOME parts missing.
func TestSystem(t *testing.T) {
	root := t.TempDir()
	bin, libexec, lib64, lib := filepath.Join(root, "bin"), filepath.Join(root, "libexec"),
		filepath.Join(root, "lib64"), filepath.Join(root, "lib")
	script := func(name, body string) { write(t, filepath.Join(bin, name), "#!/bin/sh\n"+body+"\n", 0o755) }
	script("fusermount3", `echo "fusermount3 version: 3.16.2"`)
	script("systemctl", `echo "systemd 257 (257.5-1.fc43)"; echo "+PAM +AUDIT"`)
	script("dbus-broker", `echo "dbus-broker 36"; echo "Enabled features: -"`)
	// Qt programs are told to use the offscreen platform. Some say their
	// version on stderr.
	script("dolphin", `[ "$QT_QPA_PLATFORM" = offscreen ] || exit 3; echo "dolphin 24.12.3" >&2`)
	script("python3", `if [ "$1" = --version ]; then echo "Python 3.13.2"; else echo "Traceback: no module named PySide6" >&2; exit 1; fi`)
	// A program that fails: it's installed, with an error.
	script("nemo", `echo "cannot open display" >&2; exit 1`)
	// Not executable: not found.
	write(t, filepath.Join(bin, "caja"), "#!/bin/sh\necho caja 1.28.0\n", 0o644)
	write(t, filepath.Join(libexec, "gvfsd"), "#!/bin/sh\necho gvfsd 1.56.1\n", 0o755)

	write(t, filepath.Join(lib64, "libfuse3.so.3.16.2"), "", 0o755)
	link(t, "libfuse3.so.3.16.2", filepath.Join(lib64, "libfuse3.so.3"))
	// An older one left behind doesn't count; nor does the 32-bit one in
	// lib, which comes later.
	write(t, filepath.Join(lib64, "libfuse3.so.3.9.10"), "", 0o755)
	write(t, filepath.Join(lib, "libfuse3.so.3.17.0"), "", 0o755)
	write(t, filepath.Join(lib64, "libglib-2.0.so.0.8400.1"), "", 0o755)
	write(t, filepath.Join(lib64, "libQt6Core.so.6.9.0"), "", 0o755)
	write(t, filepath.Join(lib64, "libPlasma.so.6.3.4"), "", 0o755)
	link(t, "libPlasma.so.6.3.4", filepath.Join(lib64, "libPlasma.so.7"))
	write(t, filepath.Join(lib, "libKF6KIOCore.so.6.12.0"), "", 0o755)
	// Only a link: not a library's real name.
	link(t, "libKF6KIOCore.so.6.12.0", filepath.Join(lib64, "libKF6KIOCore.so.6"))

	write(t, filepath.Join(root, "os-release"), "NAME=\"Fedora Linux\"\nVERSION_ID=43\n"+
		"PRETTY_NAME=\"Fedora Linux 43 (KDE Plasma Desktop Edition)\"\n# a comment\n", 0o644)
	write(t, filepath.Join(root, "osrelease"), "6.17.1-300.fc43.x86_64\n", 0o644)
	env := map[string]string{"XDG_CURRENT_DESKTOP": "KDE", "XDG_SESSION_TYPE": "wayland"}

	ds := System(context.Background(), SystemOptions{
		BinDirs: []string{bin}, ExecDirs: []string{libexec}, LibDirs: []string{lib64, lib},
		OSRelease: filepath.Join(root, "os-release"), Kernel: filepath.Join(root, "osrelease"),
		Getenv: func(k string) string { return env[k] },
	})
	if len(ds) != len(probes) {
		t.Fatalf("%d dependencies, want %d", len(ds), len(probes))
	}
	got := byName(ds)
	want := map[string]string{
		"distribution": "Fedora Linux 43 (KDE Plasma Desktop Edition)",
		"kernel":       "6.17.1-300.fc43.x86_64",
		"session":      "KDE, wayland",
		"fusermount3":  "3.16.2",
		"libfuse":      "3.16.2",
		"systemd":      "257 (257.5-1.fc43)",
		"dbus-broker":  "36",
		"plasma":       "6.3.4",
		"kio":          "6.12.0",
		"dolphin":      "24.12.3",
		"glib":         "2.84.1",
		"gvfs":         "1.56.1",
		"qt":           "6.9.0",
		"python":       "3.13.2",
	}
	for name, v := range want {
		d := got[name]
		if !d.Installed || d.Version != v || d.Error != "" {
			t.Errorf("%s = %+v, want version %q", name, d, v)
		}
	}
	if p := got["libfuse"].Path; p != filepath.Join(lib64, "libfuse3.so.3.16.2") {
		t.Errorf("libfuse read from %s", p)
	}
	for _, name := range []string{"dbus-daemon", "gnome-shell", "nautilus", "caja"} {
		if d := got[name]; d.Installed || d.Error != "" {
			t.Errorf("%s = %+v, want missing", name, d)
		}
	}
	for name, msg := range map[string]string{"nemo": "cannot open display", "pyside6": "no module named PySide6"} {
		if d := got[name]; !d.Installed || d.Version != "" || !strings.Contains(d.Error, msg) {
			t.Errorf("%s = %+v, want an error with %q", name, d, msg)
		}
	}
	for _, d := range ds {
		if d.Title == "" {
			t.Errorf("%s has no title", d.Name)
		}
	}
}

// Nothing there at all: everything missing, nothing an error.
func TestSystemEmpty(t *testing.T) {
	root := t.TempDir()
	ds := System(context.Background(), SystemOptions{
		BinDirs: []string{root}, ExecDirs: []string{root}, LibDirs: []string{root},
		OSRelease: filepath.Join(root, "none"), Kernel: filepath.Join(root, "osrelease"),
		Getenv: func(string) string { return "" },
	})
	for _, d := range ds {
		if d.Name == "kernel" {
			// The kernel is always there: a file that can't be read is
			// an error.
			if !d.Installed || d.Error == "" {
				t.Errorf("kernel = %+v", d)
			}
			continue
		}
		if d.Installed || d.Error != "" {
			t.Errorf("%s = %+v, want missing", d.Name, d)
		}
	}
}

func TestProbeTimeout(t *testing.T) {
	bin := t.TempDir()
	write(t, filepath.Join(bin, "gnome-shell"), "#!/bin/sh\nexec sleep 10\n", 0o755)
	old := ProbeTimeout
	ProbeTimeout = 200 * time.Millisecond
	defer func() { ProbeTimeout = old }()
	start := time.Now()
	d := byName(System(context.Background(), SystemOptions{BinDirs: []string{bin}}))["gnome-shell"]
	if !d.Installed || !strings.Contains(d.Error, "didn't answer") {
		t.Errorf("gnome-shell = %+v", d)
	}
	if time.Since(start) > 5*time.Second {
		t.Errorf("took %s", time.Since(start))
	}
}

func TestVersionIn(t *testing.T) {
	for line, want := range map[string]string{
		"GNOME Shell 49.1":                "49.1",
		"D-Bus Message Bus Daemon 1.16.2": "1.16.2",
		"MATE caja 1.28.0":                "1.28.0",
		"6.9.0":                           "6.9.0",
		"something else":                  "something else",
	} {
		if got := versionIn(line); got != want {
			t.Errorf("versionIn(%q) = %q, want %q", line, got, want)
		}
	}
}

func TestGLibVersions(t *testing.T) {
	for file, want := range map[string]string{
		"libglib-2.0.so.0.8400.1": "2.84.1",
		"libglib-2.0.so.0.8302.0": "2.83.2", // a development release
		"libglib-2.0.so.0.9000.2": "2.90.2",
	} {
		dir := t.TempDir()
		write(t, filepath.Join(dir, file), "", 0o755)
		if d := readLib([]string{dir}, "libglib-2.0", true); d.Version != want {
			t.Errorf("%s: %+v, want %s", file, d, want)
		}
	}
}
