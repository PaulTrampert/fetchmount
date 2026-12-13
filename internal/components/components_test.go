package components

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/godbus/dbus/v5"

	"github.com/PaulTrampert/fetchmount/internal/activity"
	"github.com/PaulTrampert/fetchmount/internal/dbusapi"
	"github.com/PaulTrampert/fetchmount/internal/dbustest"
	"github.com/PaulTrampert/fetchmount/internal/node"
	"github.com/PaulTrampert/fetchmount/internal/status"
	"github.com/PaulTrampert/fetchmount/internal/store"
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

// py is a Python component as make installs it.
func py(version, commit string) string {
	return "\"\"\"A module.\"\"\"\nimport sys\n\nVERSION = \"" + version + "\"\nCOMMIT = \"" + commit + "\"\n\nsys.path.insert(0, \"x\")\n"
}

// so is a Dolphin plugin: the stamp somewhere among other bytes.
func so(stamp string) string {
	return "\x7fELF\x02\x01\x01\x00junk\x00Iface\x00" + stamp + "\x00more\x00@(#)other 1 2\x00"
}

func byName(r Report) map[string]Component {
	m := map[string]Component{}
	for _, c := range r.Components {
		m[c.Name] = c
	}
	return m
}

// A fake install: two prefixes, the user's and /usr's, with components
// from several builds. The first location wins; old components that
// don't say their version differ from the CLI.
func TestCollect(t *testing.T) {
	root := t.TempDir()
	user, local, usr := filepath.Join(root, "home/.local/share"), filepath.Join(root, "usr/local"), filepath.Join(root, "usr")
	// The tray in /usr/local shadows the one in /usr; the user's own
	// nautilus extension shadows the system's.
	write(t, filepath.Join(local, "share/fetchmount/tray/fetchmount_tray/__init__.py"), py("0.0.4", "abc1234"), 0o644)
	write(t, filepath.Join(usr, "share/fetchmount/tray/fetchmount_tray/__init__.py"), py("0.0.1", "0000000"), 0o644)
	write(t, filepath.Join(user, "nautilus-python/extensions/fetchmount.py"), py("0.0.4", "def5678"), 0o644)
	write(t, filepath.Join(usr, "share/nautilus-python/extensions/fetchmount.py"), py("0.0.4", "abc1234"), 0o644)
	// Nemo's from before extensions said their version.
	write(t, filepath.Join(usr, "share/nemo-python/extensions/fetchmount.py"), "import sys\n", 0o644)
	// Only the Dolphin actions plugin, in Fedora's directory.
	write(t, filepath.Join(usr, "lib64/qt6/plugins/kf6/kfileitemaction/fetchmountactions.so"),
		so("@(#)fetchmount 0.0.4 abc1234"), 0o755)
	write(t, filepath.Join(usr, "bin/fetchmountd"), "", 0o755)
	// A directory where a file should be doesn't count.
	if err := os.MkdirAll(filepath.Join(local, "share/caja-python/extensions/fetchmount.py"), 0o755); err != nil {
		t.Fatal(err)
	}

	var asked string
	o := Options{
		Locations: Locations{
			Self:     filepath.Join(local, "bin/fetchmount"),
			BinDirs:  []string{filepath.Join(local, "bin"), filepath.Join(usr, "bin")},
			DataDirs: []string{user, filepath.Join(local, "share"), filepath.Join(usr, "share")},
			PluginDirs: []string{filepath.Join(usr, "lib/qt6/plugins"), filepath.Join(usr, "lib64/qt6/plugins"),
				filepath.Join(usr, "lib/x86_64-linux-gnu/qt6/plugins")},
		},
		Version: "0.0.4", Commit: "abc1234",
		BuildInfo: func(ctx context.Context, path string) (string, string, error) {
			asked = path
			return "0.0.3", "9999999", nil
		},
	}
	r := Collect(context.Background(), o)
	if asked != filepath.Join(usr, "bin/fetchmountd") {
		t.Errorf("asked %q for its build", asked)
	}
	want := map[string]Component{
		"fetchmount": {Installed: true, Path: o.Self, Version: "0.0.4", Commit: "abc1234"},
		"fetchmountd": {Installed: true, Path: filepath.Join(usr, "bin/fetchmountd"), Version: "0.0.3", Commit: "9999999",
			Mismatch: true},
		"tray": {Installed: true, Path: filepath.Join(local, "share/fetchmount/tray/fetchmount_tray/__init__.py"),
			Version: "0.0.4", Commit: "abc1234"},
		"dolphin": {Installed: true, Path: filepath.Join(usr, "lib64/qt6/plugins/kf6/kfileitemaction/fetchmountactions.so"),
			Version: "0.0.4", Commit: "abc1234"},
		// Same version, another commit: a different build.
		"nautilus": {Installed: true, Path: filepath.Join(user, "nautilus-python/extensions/fetchmount.py"),
			Version: "0.0.4", Commit: "def5678", Mismatch: true},
		"nemo": {Installed: true, Path: filepath.Join(usr, "share/nemo-python/extensions/fetchmount.py"), Mismatch: true},
		"caja": {},
	}
	got := byName(r)
	if len(r.Components) != len(want) {
		t.Errorf("%d components, want %d: %+v", len(r.Components), len(want), r.Components)
	}
	for name, w := range want {
		g := got[name]
		if g.Title == "" {
			t.Errorf("%s has no title", name)
		}
		g.Name, g.Title = "", ""
		if g != w {
			t.Errorf("%s = %+v\n want %+v", name, g, w)
		}
	}
	if r.Version != "0.0.4" || r.Commit != "abc1234" || r.Daemons == nil || len(r.Daemons) != 0 {
		t.Errorf("report %q %q daemons %v", r.Version, r.Commit, r.Daemons)
	}
}

func TestDiffers(t *testing.T) {
	for _, c := range []struct {
		v, c, cliV, cliC string
		want             bool
	}{
		{"0.0.4", "abc", "0.0.4", "abc", false},
		{"0.0.4", "", "0.0.4", "abc", false}, // built without a commit
		{"0.0.4", "abc", "0.0.4", "", false},
		{"0.0.4", "def", "0.0.4", "abc", true},
		{"0.0.3", "abc", "0.0.4", "abc", true},
		{"", "", "0.0.4", "abc", true}, // too old to say
		{"dev", "", "dev", "", false},
	} {
		if got := Differs(c.v, c.c, c.cliV, c.cliC); got != c.want {
			t.Errorf("Differs(%q, %q, %q, %q) = %v", c.v, c.c, c.cliV, c.cliC, got)
		}
	}
}

func TestReadStamp(t *testing.T) {
	dir := t.TempDir()
	for content, want := range map[string][2]string{
		so("@(#)fetchmount 0.0.4 abc1234"): {"0.0.4", "abc1234"},
		so("@(#)fetchmount dev "):          {"dev", ""}, // built without make
		so("no stamp here"):                {"", ""},
		"@(#)fetchmount 0.0.4":             {"0.0.4", ""}, // at the very end
	} {
		p := filepath.Join(dir, "p.so")
		write(t, p, content, 0o644)
		v, c, err := readStamp(p)
		if err != nil || v != want[0] || c != want[1] {
			t.Errorf("readStamp(%q) = %q, %q, %v; want %q", content, v, c, err, want)
		}
	}
	if _, _, err := readStamp(filepath.Join(dir, "missing.so")); err == nil {
		t.Error("no error for a missing file")
	}
}

// fetchmountd --build-info, and --version from one that predates it.
func TestRunBuildInfo(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	cur := filepath.Join(dir, "cur")
	write(t, cur, "#!/bin/sh\n[ \"$1\" = --build-info ] && echo '{\"version\":\"0.0.4\",\"commit\":\"abc1234\"}'\n", 0o755)
	if v, c, err := RunBuildInfo(ctx, cur); err != nil || v != "0.0.4" || c != "abc1234" {
		t.Errorf("current: %q %q %v", v, c, err)
	}
	old := filepath.Join(dir, "old")
	write(t, old, "#!/bin/sh\ncase $1 in --version) echo 0.0.2;; *) echo \"flag provided but not defined: $1\" >&2; exit 2;; esac\n", 0o755)
	if v, c, err := RunBuildInfo(ctx, old); err != nil || v != "0.0.2" || c != "" {
		t.Errorf("old: %q %q %v", v, c, err)
	}
	older := filepath.Join(dir, "older")
	write(t, older, "#!/bin/sh\nexit 2\n", 0o755)
	if _, _, err := RunBuildInfo(ctx, older); err == nil {
		t.Error("no error from a fetchmountd that says nothing")
	}
}

// daemon is enough of a Backend for dbusapi.Serve: GetVersion doesn't use
// it.
type daemon struct{}

func (daemon) Status(context.Context, string) (string, status.Flags, error) {
	return "", status.Flags{}, store.ErrNotFound
}
func (daemon) Hydrate(context.Context, string) error   { return nil }
func (daemon) Pin(context.Context, string, bool) error { return nil }
func (daemon) Free(context.Context, string, bool) (node.FreeResult, error) {
	return node.FreeResult{}, nil
}
func (daemon) Usage(context.Context, string, bool) (store.UsageEntry, []store.UsageEntry, error) {
	return store.UsageEntry{}, nil, store.ErrNotFound
}
func (daemon) Conflicts(context.Context) ([]*store.Conflict, error) { return nil, nil }
func (daemon) Resolve(context.Context, int64, string) error         { return nil }
func (daemon) Refresh(context.Context) error                        { return nil }
func (daemon) Info(context.Context) (map[string]any, error)         { return nil, nil }
func (daemon) Pause(context.Context, bool) error                    { return nil }
func (daemon) Activity(context.Context) ([]activity.Event, error)   { return nil, nil }
func (daemon) ResetFolderIcon(context.Context) error                { return nil }
func (daemon) FolderMetadataChanged(context.Context) error          { return nil }
func (daemon) WebURL(context.Context, string) (string, error)       { return "", nil }

// oldDaemon is a daemon's API from before GetVersion.
type oldDaemon struct{}

func (oldDaemon) Refresh() *dbus.Error { return nil }

// Running daemons on a private bus: this test binary's build (dev, no
// commit), and one from before GetVersion, which differs.
func TestDaemons(t *testing.T) {
	addr := dbustest.Bus(t)
	if _, err := dbusapi.Serve(dbustest.Conn(t, addr), "work", "/home/u/Cloud", daemon{}); err != nil {
		t.Fatal(err)
	}
	old := dbustest.Conn(t, addr)
	if err := old.Export(oldDaemon{}, dbusapi.Path, dbusapi.Iface); err != nil {
		t.Fatal(err)
	}
	if _, err := old.RequestName(dbusapi.BusName("old one"), dbus.NameFlagDoNotQueue); err != nil {
		t.Fatal(err)
	}
	r := Collect(context.Background(), Options{Version: "dev", Bus: dbustest.Conn(t, addr),
		BuildInfo: func(context.Context, string) (string, string, error) { return "", "", errors.New("unused") }})
	want := []Daemon{{Profile: "old one", Mismatch: true}, {Profile: "work", Version: "dev"}}
	if len(r.Daemons) != len(want) || r.Daemons[0] != want[0] || r.Daemons[1] != want[1] {
		t.Errorf("daemons %+v, want %+v", r.Daemons, want)
	}
}

func TestWrite(t *testing.T) {
	r := Report{Version: "0.0.4", Commit: "abc1234", Components: []Component{
		{Name: "fetchmount", Installed: true, Path: "/usr/bin/fetchmount", Version: "0.0.4", Commit: "abc1234"},
		{Name: "fetchmountd", Installed: true, Path: "/usr/bin/fetchmountd", Error: "it says nothing", Mismatch: true},
		{Name: "tray"},
	}, Daemons: []Daemon{{Profile: "work", Version: "0.0.3", Commit: "1234567", Mismatch: true}}}
	var b bytes.Buffer
	if err := r.WriteText(&b); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(b.String()), "\n")
	for i, want := range []string{
		"COMPONENT VERSION COMMIT WHERE",
		"fetchmount 0.0.4 abc1234 /usr/bin/fetchmount",
		"fetchmountd unknown - /usr/bin/fetchmountd (differs from fetchmount 0.0.4; it says nothing)",
		"tray - - not installed",
		"fetchmountd 0.0.3 1234567 running, profile work (differs from fetchmount 0.0.4)",
	} {
		if i >= len(lines) || strings.Join(strings.Fields(lines[i]), " ") != want {
			t.Errorf("line %d: want %q in\n%s", i, want, b.String())
		}
	}

	b.Reset()
	if err := r.WriteJSON(&b); err != nil {
		t.Fatal(err)
	}
	var back Report
	if err := json.Unmarshal(b.Bytes(), &back); err != nil || len(back.Components) != 3 || back.Daemons[0].Profile != "work" {
		t.Errorf("JSON %s: %v", b.String(), err)
	}
	// The keys the tray reads.
	for _, k := range []string{`"name": "tray"`, `"installed": false`, `"mismatch": true`, `"profile": "work"`} {
		if !strings.Contains(b.String(), k) {
			t.Errorf("JSON lacks %s:\n%s", k, b.String())
		}
	}
}

func TestDefaultLocations(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", "/home/u/.local/share")
	t.Setenv("XDG_DATA_DIRS", "/usr/share:relative:/opt/share/")
	t.Setenv("QT_PLUGIN_PATH", "/opt/plugins")
	t.Setenv("PATH", "/usr/bin:/bin")
	l := DefaultLocations()
	exe, _ := os.Executable()
	exe, _ = filepath.EvalSymlinks(exe)
	prefix := filepath.Dir(filepath.Dir(exe))
	if l.Self != exe {
		t.Errorf("Self = %q, want %q", l.Self, exe)
	}
	// The CLI's own directory and prefix first, then the usual places;
	// relative entries are ignored.
	if want := []string{filepath.Dir(exe), "/usr/bin", "/bin"}; strings.Join(l.BinDirs, ":") != strings.Join(want, ":") {
		t.Errorf("BinDirs = %v, want %v", l.BinDirs, want)
	}
	if want := []string{"/home/u/.local/share", filepath.Join(prefix, "share"), "/usr/share", "/opt/share"}; strings.Join(l.DataDirs, ":") != strings.Join(want, ":") {
		t.Errorf("DataDirs = %v, want %v", l.DataDirs, want)
	}
	if len(l.PluginDirs) < 7 || l.PluginDirs[0] != "/opt/plugins" || l.PluginDirs[1] != filepath.Join(prefix, "lib/qt6/plugins") {
		t.Errorf("PluginDirs = %v", l.PluginDirs)
	}
	for _, d := range []string{"/usr/lib/qt6/plugins", "/usr/lib64/qt6/plugins", "/usr/local/lib/qt6/plugins"} {
		if !strings.Contains(strings.Join(l.PluginDirs, ":"), d) {
			t.Errorf("PluginDirs lack %s: %v", d, l.PluginDirs)
		}
	}
}
