package about

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/godbus/dbus/v5"

	"github.com/PaulTrampert/fetchmount/internal/components"
	"github.com/PaulTrampert/fetchmount/internal/dbusapi"
	"github.com/PaulTrampert/fetchmount/internal/dbustest"
)

func noBuildInfo(context.Context, string) (string, string, error) { return "", "", errors.New("unused") }

func writeConfig(t *testing.T, dir string, profiles ...string) string {
	t.Helper()
	var b strings.Builder
	for _, p := range profiles {
		b.WriteString("[profiles." + p + "]\nlocal = \"" + filepath.Join(dir, p) + "\"\nremote = \"srv:" + p + "\"\n\n")
	}
	path := filepath.Join(dir, "fetchmount", "config.toml")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// Profiles come from the config, and running ones from the bus: a daemon
// whose profile has been removed from the config still shows.
func TestCollect(t *testing.T) {
	dir := t.TempDir()
	cfg := writeConfig(t, dir, "work", "home")
	addr := dbustest.Bus(t)
	for _, p := range []string{"work", "gone"} {
		if _, err := dbustest.Conn(t, addr).RequestName(dbusapi.BusName(p), dbus.NameFlagDoNotQueue); err != nil {
			t.Fatal(err)
		}
	}
	in := Collect(context.Background(), Options{
		Components: components.Options{Version: "0.0.4", Commit: "abc1234", BuildInfo: noBuildInfo,
			Bus: dbustest.Conn(t, addr)},
		ConfigFile: cfg, RemotesFile: "/r/remotes.conf", DataDir: "/d/fetchmount",
	})
	want := []Profile{{"home", true, false}, {"work", true, true}, {"gone", false, true}}
	if len(in.Profiles) != len(want) {
		t.Fatalf("profiles %+v, want %+v", in.Profiles, want)
	}
	for i := range want {
		if in.Profiles[i] != want[i] {
			t.Errorf("profile %d: %+v, want %+v", i, in.Profiles[i], want[i])
		}
	}
	if in.ConfigDir != filepath.Dir(cfg) || in.DaemonsUnknown || in.ProfilesError != "" {
		t.Errorf("config dir %q, daemons unknown %v, error %q", in.ConfigDir, in.DaemonsUnknown, in.ProfilesError)
	}
	if in.Version != "0.0.4" || in.Commit != "abc1234" || in.Components.Version != "0.0.4" {
		t.Errorf("version %q %q, components' %q", in.Version, in.Commit, in.Components.Version)
	}
	if in.Copyright != "Copyright (c) 2026 Paul Trampert" || !strings.HasPrefix(in.LicenseText, "MIT License") {
		t.Errorf("copyright %q, license %.20q", in.Copyright, in.LicenseText)
	}
}

// No config yet is no profiles, not an error; a broken one says why.
// Without a bus, whether a daemon runs is unknown.
func TestCollectWithoutConfigOrBus(t *testing.T) {
	dir := t.TempDir()
	o := Options{Components: components.Options{Version: "dev", BuildInfo: noBuildInfo},
		ConfigFile: filepath.Join(dir, "none.toml")}
	in := Collect(context.Background(), o)
	if len(in.Profiles) != 0 || in.ProfilesError != "" || !in.DaemonsUnknown {
		t.Errorf("profiles %+v, error %q, daemons unknown %v", in.Profiles, in.ProfilesError, in.DaemonsUnknown)
	}
	o.ConfigFile = writeConfig(t, dir, "work")
	in = Collect(context.Background(), o)
	var b bytes.Buffer
	in.WriteText(&b)
	if !strings.Contains(b.String(), "work  unknown (no session bus)") {
		t.Errorf("text without a bus:\n%s", b.String())
	}
	os.WriteFile(o.ConfigFile, []byte("[profiles.x\n"), 0o600)
	in = Collect(context.Background(), o)
	if in.ProfilesError == "" || len(in.Profiles) != 0 {
		t.Errorf("broken config: profiles %+v, error %q", in.Profiles, in.ProfilesError)
	}
}

func sample() Info {
	return Info{Name: Name, Description: Description, Version: "0.0.4", Commit: "abc1234", URL: URL, BugsURL: BugsURL,
		License: License, Copyright: "Copyright (c) 2026 Paul Trampert",
		ThirdParty: []Module{{"github.com/hanwen/go-fuse/v2", "v2.11.0", "BSD-3-Clause"},
			{"github.com/rclone/rclone", "v1.73.0", "MIT"}, {"golang.org/x/sys", "v0.49.0", "BSD-3-Clause"}},
		Components: components.Report{Version: "0.0.4", Commit: "abc1234", Components: []components.Component{
			{Name: "fetchmount", Installed: true, Path: "/usr/bin/fetchmount", Version: "0.0.4", Commit: "abc1234"},
			{Name: "nemo"},
		}, Daemons: []components.Daemon{{Profile: "work", Version: "0.0.3", Mismatch: true}}},
		ConfigFile: "/home/u/.config/fetchmount/config.toml", ConfigDir: "/home/u/.config/fetchmount",
		RemotesFile: "/home/u/.config/fetchmount/remotes.conf", DataDir: "/home/u/.local/state/fetchmount",
		Profiles: []Profile{{"home", true, false}, {"work", true, true}, {"gone", false, true}},
	}
}

func TestWriteText(t *testing.T) {
	var b bytes.Buffer
	if err := sample().WriteText(&b); err != nil {
		t.Fatal(err)
	}
	want := `fetchmount 0.0.4 (abc1234)
` + Description + `

Website:      https://github.com/PaulTrampert/fetchmount
Report bugs:  https://github.com/PaulTrampert/fetchmount/issues

Components:
  COMPONENT    VERSION  COMMIT   WHERE
  fetchmount   0.0.4    abc1234  /usr/bin/fetchmount
  nemo         -        -        not installed
  fetchmountd  0.0.3    -        running, profile work  (differs from fetchmount 0.0.4)

This computer:
  Config   /home/u/.config/fetchmount
  Remotes  /home/u/.config/fetchmount/remotes.conf
  Data     /home/u/.local/state/fetchmount

Profiles:
  home  not running
  work  running
  gone  running, not in the config

License: MIT. Copyright (c) 2026 Paul Trampert
It includes rclone, go-fuse and 1 other Go module, each under its own license: see 'fetchmount about --licenses'.
`
	if b.String() != want {
		t.Errorf("got:\n%s\nwant:\n%s", b.String(), want)
	}

	in := sample()
	in.Profiles, in.ProfilesError = nil, "toml: line 1: bad"
	b.Reset()
	in.WriteText(&b)
	if !strings.Contains(b.String(), "Profiles:\n  can't read /home/u/.config/fetchmount/config.toml: toml: line 1: bad\n") {
		t.Errorf("config error:\n%s", b.String())
	}
	in.ProfilesError = ""
	b.Reset()
	in.WriteText(&b)
	if !strings.Contains(b.String(), "Profiles:\n  none\n") {
		t.Errorf("no profiles:\n%s", b.String())
	}
}

func TestIncludes(t *testing.T) {
	m := func(paths ...string) []Module {
		var out []Module
		for _, p := range paths {
			out = append(out, Module{Path: p})
		}
		return out
	}
	for _, c := range []struct {
		mods []Module
		want string
	}{
		{m("github.com/rclone/rclone", "github.com/hanwen/go-fuse/v2"), "rclone and go-fuse"},
		{m("github.com/rclone/rclone", "a", "b"), "rclone and 2 other Go modules"},
		{m("a", "b"), "2 third-party Go modules"},
	} {
		if got := (Info{ThirdParty: c.mods}).includes(); got != c.want {
			t.Errorf("%v: %q, want %q", c.mods, got, c.want)
		}
	}
}

// The JSON carries the text form, for the window's Copy button.
func TestWriteJSON(t *testing.T) {
	var b, text bytes.Buffer
	in := sample()
	if err := in.WriteJSON(&b); err != nil {
		t.Fatal(err)
	}
	in.WriteText(&text)
	var got map[string]any
	if err := json.Unmarshal(b.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got["text"] != text.String() {
		t.Errorf("text %q, want %q", got["text"], text.String())
	}
	for _, k := range []string{"name", "description", "version", "commit", "url", "bugs_url", "license", "copyright",
		"license_text", "third_party", "components", "config_dir", "remotes_file", "data_dir", "profiles"} {
		if _, ok := got[k]; !ok {
			t.Errorf("no %q in %s", k, b.String())
		}
	}
}

func TestModules(t *testing.T) {
	mods := Modules(ThirdParty)
	byPath := map[string]Module{}
	for _, m := range mods {
		byPath[m.Path] = m
	}
	for path, lic := range map[string]string{"github.com/rclone/rclone": "MIT", "github.com/hanwen/go-fuse/v2": "BSD-3-Clause",
		"github.com/spf13/cobra": "Apache-2.0"} {
		if m, ok := byPath[path]; !ok || m.License != lic || m.Version == "" {
			t.Errorf("%s: %+v, want license %s", path, m, lic)
		}
	}
	for _, m := range mods {
		if m.License == "see text" {
			t.Errorf("%s %s: license not recognised", m.Path, m.Version)
		}
	}
	// Each module's text is in the file, under its name and version.
	for _, m := range mods {
		if !strings.Contains(ThirdParty, "\n"+m.Path+" "+m.Version+"\n") {
			t.Errorf("no license text for %s %s", m.Path, m.Version)
		}
	}
}

func TestWriteLicenses(t *testing.T) {
	var b bytes.Buffer
	WriteLicenses(&b)
	if !strings.HasPrefix(b.String(), "fetchmount\n==========\n\nMIT License\n") || !strings.HasSuffix(b.String(), ThirdParty) {
		t.Errorf("licenses start %.80q", b.String())
	}
}

// third_party.txt lists the modules the binaries link, with their
// license texts: regenerate it (go generate ./internal/about) when the
// dependencies change.
func TestNoticesAreCurrent(t *testing.T) {
	if testing.Short() {
		t.Skip("runs go list")
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("no go command")
	}
	out := filepath.Join(t.TempDir(), "third_party.txt")
	cmd := exec.Command("go", "run", "./gennotices", "-o", out)
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("gennotices: %v\n%s", err, b)
	}
	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != ThirdParty {
		t.Error("third_party.txt is out of date: run go generate ./internal/about")
	}
}
