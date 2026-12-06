package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/PaulTrampert/fetchmount/internal/daemon"
	"github.com/PaulTrampert/fetchmount/internal/foldericon"
)

// fakeGIO puts a gio on PATH that keeps GVfs metadata in a directory:
// one file per path and key. It returns a function reading a key.
func fakeGIO(t *testing.T) (get func(path, key string) string, set func(path, key, v string)) {
	t.Helper()
	bin, store := t.TempDir(), t.TempDir()
	script := `#!/bin/sh
store=` + store + `
f() { printf '%s' "$1" | sed 's|/|_|g'; }
case $1 in
set) # set -t unset PATH KEY
  rm -f "$store/$(f "$4")@$5" ;;
info) # info -a K1,K2 PATH
  echo "attributes:"
  for k in $(echo "$3" | tr , ' '); do
    [ -f "$store/$(f "$4")@$k" ] && echo "  $k: $(cat "$store/$(f "$4")@$k")"
  done ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "gio"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	name := func(path, key string) string {
		return filepath.Join(store, strings.ReplaceAll(path, "/", "_")+"@"+key)
	}
	get = func(path, key string) string {
		b, _ := os.ReadFile(name(path, key))
		return string(b)
	}
	set = func(path, key, v string) { os.WriteFile(name(path, key), []byte(v), 0o644) }
	return get, set
}

func iconOf(t *testing.T, local string) string {
	t.Helper()
	b, _ := os.ReadFile(filepath.Join(local, ".directory"))
	for _, l := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(l, "Icon="); ok {
			return v
		}
	}
	return ""
}

// iconTheme makes KDE's theme one with folder-cloud only.
func iconTheme(t *testing.T, dir string) {
	t.Helper()
	data := filepath.Join(dir, "data")
	t.Setenv("XDG_DATA_HOME", data)
	t.Setenv("XDG_DATA_DIRS", filepath.Join(dir, "none"))
	t.Setenv("XDG_CONFIG_DIRS", filepath.Join(dir, "none"))
	th := filepath.Join(data, "icons", "cloudy")
	os.MkdirAll(filepath.Join(th, "places"), 0o755)
	os.WriteFile(filepath.Join(th, "index.theme"), []byte("[Icon Theme]\nDirectories=places\n\n[places]\nSize=64\n"), 0o644)
	os.WriteFile(filepath.Join(th, "places", "folder-cloud.svg"), nil, 0o644)
	cfg := os.Getenv("XDG_CONFIG_HOME")
	os.MkdirAll(cfg, 0o755)
	os.WriteFile(filepath.Join(cfg, "kdeglobals"), []byte("[Icons]\nTheme=cloudy\n"), 0o644)
}

// With the daemon stopped, reset rewrites .directory over the user's icon,
// and clears the GTK extension's metadata.
func TestFolderIconResetStopped(t *testing.T) {
	run, dir := setupCLI(t)
	mounted := false
	stubbed(t, &mounted)
	get, set := fakeGIO(t)
	local, _ := makeProfile(t, run, dir, "work")
	iconTheme(t, dir)
	os.WriteFile(filepath.Join(local, ".directory"), []byte("[Desktop Entry]\nIcon=folder-red\n"), 0o644)
	set(local, gvfsIcon, "folder-music")
	set(local, gvfsOurs, "folder-remote")
	attrib := watchAttrib(t, local)

	out, err := run("", "folder-icon", "reset", "work")
	if err != nil {
		t.Fatalf("reset: %v\n%s", err, out)
	}
	if !attrib() {
		t.Error("no IN_ATTRIB for the folder in its parent: GNOME Files would keep showing the old icon")
	}
	if !strings.Contains(out, "folder-cloud") {
		t.Errorf("output: %s", out)
	}
	if got := iconOf(t, local); got != "folder-cloud" {
		t.Errorf(".directory icon %q, want folder-cloud", got)
	}
	if get(local, gvfsIcon) != "" || get(local, gvfsOurs) != "" {
		t.Errorf("GVfs metadata left: %q %q", get(local, gvfsIcon), get(local, gvfsOurs))
	}
	// It's ours again: a theme change would now replace it.
	b, _ := os.ReadFile(filepath.Join(local, ".directory"))
	if data, write := foldericon.Directory(b, "folder-remote", false); !write || !strings.Contains(string(data), "Icon=folder-remote") {
		t.Errorf("not marked as fetchmount's:\n%s", b)
	}
}

// A profile never started has no .directory yet: reset leaves that to
// the daemon's first start.
func TestFolderIconResetNeverStarted(t *testing.T) {
	run, dir := setupCLI(t)
	mounted := false
	stubbed(t, &mounted)
	fakeGIO(t)
	local := filepath.Join(dir, "work")
	if out, err := run("", "init", "work", "--local", local, "--remote", "srv:x", "--no-check", "--no-start"); err != nil {
		t.Fatalf("init: %v %s", err, out)
	}
	if out, err := run("", "folder-icon", "reset"); err != nil {
		t.Fatalf("reset: %v\n%s", err, out)
	}
	if _, err := os.Lstat(filepath.Join(local, ".directory")); err == nil {
		t.Error(".directory written in a folder the daemon never used")
	}
}

// With the daemon running, reset goes through it.
func TestFolderIconResetRunning(t *testing.T) {
	d := &fakeDaemon{}
	run, local := cli(t, d)
	get, set := fakeGIO(t)
	set(local, gvfsIcon, "folder-music")
	if out, err := run("folder-icon", "reset", "work"); err != nil {
		t.Fatalf("reset: %v\n%s", err, out)
	}
	d.mu.Lock()
	n := d.iconResets
	d.mu.Unlock()
	if n != 1 {
		t.Errorf("ResetFolderIcon called %d times", n)
	}
	if get(local, gvfsIcon) != "" {
		t.Error("GVfs icon left")
	}
	if _, err := os.Lstat(filepath.Join(local, ".directory")); err == nil {
		t.Error(".directory written behind the daemon's back")
	}
}

// profile remove clears the GTK extension's icon if it's still its own,
// and its marker either way.
func TestProfileRemoveGTKFolderIcon(t *testing.T) {
	for _, tc := range []struct {
		name, icon, ours, wantIcon string
	}{
		{"ours", "folder-remote", "folder-remote", ""},
		{"the user's", "folder-music", "folder-remote", "folder-music"},
		{"never set", "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run, dir := setupCLI(t)
			mounted := false
			stubbed(t, &mounted)
			get, set := fakeGIO(t)
			local, _ := makeProfile(t, run, dir, "work")
			if tc.icon != "" {
				set(local, gvfsIcon, tc.icon)
				set(local, gvfsOurs, tc.ours)
			}
			if out, err := run("", "profile", "remove", "work"); err != nil {
				t.Fatalf("remove: %v\n%s", err, out)
			}
			if got := get(local, gvfsIcon); got != tc.wantIcon {
				t.Errorf("icon %q, want %q", got, tc.wantIcon)
			}
			if got := get(local, gvfsOurs); got != "" {
				t.Errorf("marker left: %q", got)
			}
		})
	}
}

// watchAttrib watches dir's parent; the function returned says whether
// an IN_ATTRIB event for dir came since.
func watchAttrib(t *testing.T, dir string) func() bool {
	t.Helper()
	in, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { unix.Close(in) })
	if _, err := unix.InotifyAddWatch(in, filepath.Dir(dir), unix.IN_ATTRIB); err != nil {
		t.Fatal(err)
	}
	return func() bool {
		buf := make([]byte, 64*1024)
		n, _ := unix.Read(in, buf)
		for off := 0; off+unix.SizeofInotifyEvent <= n; {
			ev := (*unix.InotifyEvent)(unsafe.Pointer(&buf[off]))
			name := buf[off+unix.SizeofInotifyEvent : off+unix.SizeofInotifyEvent+int(ev.Len)]
			if strings.TrimRight(string(name), "\x00") == filepath.Base(dir) {
				return true
			}
			off += unix.SizeofInotifyEvent + int(ev.Len)
		}
		return false
	}
}

// profile remove takes the folder out of KDE's Places, through
// fetchmount-places when it is installed; a failure is reported, but the
// profile is removed.
func TestProfileRemoveKDEPlace(t *testing.T) {
	for _, tc := range []struct {
		name, script, wantOut string
	}{
		{"removed", "echo removed", ""},
		{"failing", "echo broken >&2; exit 1", "Not removing the folder from KDE's Places"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run, dir := setupCLI(t)
			mounted := false
			stubbed(t, &mounted)
			bin := t.TempDir()
			logFile := filepath.Join(bin, "log")
			script := "#!/bin/sh\necho \"$*\" >> " + logFile + "\n" + tc.script + "\n"
			os.WriteFile(filepath.Join(bin, daemon.PlacesHelper), []byte(script), 0o755)
			t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
			local, _ := makeProfile(t, run, dir, "work")
			out, err := run("", "profile", "remove", "work")
			if err != nil {
				t.Fatalf("remove: %v\n%s", err, out)
			}
			if !strings.Contains(out, tc.wantOut) {
				t.Errorf("output %q, want %q", out, tc.wantOut)
			}
			b, _ := os.ReadFile(logFile)
			if got, want := strings.TrimSpace(string(b)), "remove --profile work --path "+local; got != want {
				t.Errorf("ran %q, want %q", got, want)
			}
		})
	}
}
