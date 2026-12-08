package config

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/PaulTrampert/fetchmount/internal/service"
)

func TestParseDefaultsAndExpansion(t *testing.T) {
	home, _ := os.UserHomeDir()
	c, err := Parse([]byte(`
[profiles.work]
local  = "~/Cloud/Work"
remote = "work-smb:projects"
poll_interval = "30m"

[profiles.od]
local = "/data/od/"
remote = "onedrive:"
gdocs_mode = "link"
`))
	if err != nil {
		t.Fatal(err)
	}
	w, err := c.Profile("work")
	if err != nil {
		t.Fatal(err)
	}
	if w.Name != "work" || w.Local != filepath.Join(home, "Cloud/Work") {
		t.Errorf("work = %+v", w)
	}
	if w.PollInterval.Duration != 30*time.Minute {
		t.Errorf("poll = %v", w.PollInterval)
	}
	od := c.Profiles["od"]
	if od.Local != "/data/od" || od.PollInterval.Duration != DefaultPollInterval ||
		od.HydrateTimeout.Duration != DefaultHydrateTimeout || od.ProbeTimeout.Duration != DefaultProbeTimeout || od.WalkWorkers != DefaultWalkWorkers {
		t.Errorf("od = %+v", od)
	}
	if len(c.Unknown) != 1 || c.Unknown[0] != "profiles.od.gdocs_mode" {
		t.Errorf("unknown = %v", c.Unknown)
	}
	if _, err := c.Profile("nope"); err == nil {
		t.Error("expected error for missing profile")
	}
}

func TestParseErrors(t *testing.T) {
	cases := map[string]string{
		"relative local": `[profiles.a]
local = "Cloud"
remote = "x:"`,
		"missing local": `[profiles.a]
remote = "x:"`,
		"bad remote": `[profiles.a]
local = "/a"
remote = "/plain/path"`,
		"bad name": `[profiles."a b"]
local = "/a"
remote = "x:"`,
		"negative max_remote_ops": `[profiles.a]
local = "/a"
remote = "x:"
max_remote_ops = -1`,
		"bad duration": `[profiles.a]
local = "/a"
remote = "x:"
poll_interval = "often"`,
		"blank no_hydrate": `[profiles.a]
local = "/a"
remote = "x:"
no_hydrate = ["rsync", ""]`,
		"blank main no_hydrate": `[profiles.a]
local = "/a"
remote = "x:"
no_hydrate = ["main:"]`,
		"nested": `[profiles.a]
local = "/c"
remote = "x:"
[profiles.b]
local = "/c/sub"
remote = "y:"`,
		"same": `[profiles.a]
local = "/c"
remote = "x:"
[profiles.b]
local = "/c/"
remote = "y:"`,
	}
	for name, in := range cases {
		if _, err := Parse([]byte(in)); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
	// Siblings with a shared prefix are not nested.
	if _, err := Parse([]byte(`[profiles.a]
local = "/c/one"
remote = "x:"
[profiles.b]
local = "/c/one-two"
remote = "y:"`)); err != nil {
		t.Errorf("siblings: %v", err)
	}
}

func TestAddProfileKeepsExistingContent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "config.toml")
	if err := AddProfile(path, Profile{Name: "a", Local: "/a", Remote: `r:with "quote"`}); err != nil {
		t.Fatal(err)
	}
	f, _ := os.ReadFile(path)
	if err := os.WriteFile(path, append(f, []byte("# keep me")...), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := AddProfile(path, Profile{Name: "b", Local: "/b", Remote: "s:"}); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	if !strings.Contains(string(data), "# keep me") {
		t.Errorf("comment lost:\n%s", data)
	}
	c, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if c.Profiles["a"].Remote != `r:with "quote"` || c.Profiles["b"].Local != "/b" {
		t.Errorf("profiles = %+v %+v", c.Profiles["a"], c.Profiles["b"])
	}
	// Duplicate and overlapping profiles are refused and leave the file alone.
	if err := AddProfile(path, Profile{Name: "a", Local: "/z", Remote: "s:"}); err == nil {
		t.Error("duplicate profile accepted")
	}
	if err := AddProfile(path, Profile{Name: "c", Local: "/a/in", Remote: "s:"}); err == nil {
		t.Error("nested profile accepted")
	}
	after, _ := os.ReadFile(path)
	if string(after) != string(data) {
		t.Error("file changed by a refused AddProfile")
	}
}

func TestRemoteOps(t *testing.T) {
	c, err := Parse([]byte(`
[profiles.dflt]
local = "/a"
remote = "srv:data"

[profiles.set]
local = "/b"
remote = "srv:other"
max_remote_ops = 3

[profiles.unlimited]
local = "/c"
remote = "srv:third"
max_remote_ops = 0
`))
	if err != nil {
		t.Fatal(err)
	}
	d := c.Profiles["dflt"]
	for b, want := range map[string]int{
		"sftp": DefaultRemoteOpsLimited, "ftp": DefaultRemoteOpsLimited,
		"webdav": 0, "drive": 0, "": 0,
	} {
		if got := d.RemoteOps(b); got != want {
			t.Errorf("%q default = %d, want %d", b, got, want)
		}
	}
	for name, want := range map[string]int{"set": 3, "unlimited": 0} {
		p := c.Profiles[name]
		for _, b := range []string{"sftp", "drive"} {
			if got := p.RemoteOps(b); got != want {
				t.Errorf("%s on %s: %d, want %d", name, b, got, want)
			}
		}
	}
}

func TestStateDir(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", "/st")
	d, err := StateDir("p")
	if err != nil || d != "/st/fetchmount/p" {
		t.Errorf("StateDir = %q, %v", d, err)
	}
}

func TestFullReconcileInterval(t *testing.T) {
	c, err := Parse([]byte(`
[profiles.a]
local = "/a"
remote = "x:"
[profiles.b]
local = "/b"
remote = "x:"
full_reconcile_interval = "0"
[profiles.c]
local = "/c"
remote = "x:"
full_reconcile_interval = "6h"
`))
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]time.Duration{"a": DefaultFullReconcile, "b": 0, "c": 6 * time.Hour} {
		if got := c.Profiles[name].FullReconcileInterval.Duration; got != want {
			t.Errorf("%s: %v, want %v", name, got, want)
		}
	}
	if len(c.Unknown) != 0 {
		t.Errorf("unknown keys %v", c.Unknown)
	}
}

func TestProfileFor(t *testing.T) {
	c, err := Parse([]byte(`
[profiles.work]
local = "/home/u/Work"
remote = "x:"
[profiles.nas]
local = "/home/u/NAS"
remote = "y:"
`))
	if err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]string{"/home/u/Work": "work", "/home/u/Work/a/b.txt": "work", "/home/u/NAS/x": "nas"} {
		if got, err := c.ProfileFor(p); err != nil || got.Name != want {
			t.Errorf("ProfileFor(%s) = %v, %v", p, got, err)
		}
	}
	for _, p := range []string{"/home/u", "/home/u/Workshop/x", "/tmp"} {
		if got, err := c.ProfileFor(p); err == nil {
			t.Errorf("ProfileFor(%s) = %s", p, got.Name)
		}
	}
}

func TestRemoveProfile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	orig := `# my profiles
[profiles.a]
local = "/a"
remote = "r:a"
# a comment about b
[profiles.b]
local = "/b"
remote = "r:b"
upload_delay = "1s"

[ profiles."c" ]
local = "/c"
remote = "r:c"
`
	if err := os.WriteFile(path, []byte(orig), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := RemoveProfile(path, "b"); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(path)
	want := `# my profiles
[profiles.a]
local = "/a"
remote = "r:a"
[ profiles."c" ]
local = "/c"
remote = "r:c"
`
	if string(got) != want {
		t.Errorf("after removing b:\n%s\nwant:\n%s", got, want)
	}
	if err := RemoveProfile(path, "c"); err != nil {
		t.Fatal(err)
	}
	if err := RemoveProfile(path, "nope"); err == nil {
		t.Error("removed a missing profile")
	}
	c, err := Load(path)
	if err != nil || len(c.Profiles) != 1 || c.Profiles["a"] == nil {
		t.Errorf("left: %v %v", c, err)
	}
}

func TestRemoveProfileOtherForms(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	orig := "[profiles]\na = { local = \"/a\", remote = \"r:a\" }\n"
	os.WriteFile(path, []byte(orig), 0o600)
	if err := RemoveProfile(path, "a"); err == nil {
		t.Error("removed an inline profile by guessing")
	}
	if got, _ := os.ReadFile(path); string(got) != orig {
		t.Errorf("file changed:\n%s", got)
	}
}

func TestCacheSettings(t *testing.T) {
	c, err := Parse([]byte(`
[profiles.a]
local = "/a"
remote = "r:"
cache.max_size = "10G"
cache.min_free = 1048576

[profiles.b]
local = "/b"
remote = "r:"
[profiles.b.cache]
max_size = "1.5 MiB"
keep_recent = "5s"
`))
	if err != nil {
		t.Fatal(err)
	}
	a, b := c.Profiles["a"].Cache, c.Profiles["b"].Cache
	if a.MaxSize != 10<<30 || a.MinFree != 1<<20 || a.KeepRecent.Duration != DefaultKeepRecent {
		t.Errorf("a: %+v", a)
	}
	if b.MaxSize != 3<<19 || b.MinFree != 0 || b.KeepRecent.Duration != 5*time.Second {
		t.Errorf("b: %+v", b)
	}
	if _, err := Parse([]byte("[profiles.a]\nlocal = \"/a\"\nremote = \"r:\"\ncache.max_size = \"lots\"\n")); err == nil {
		t.Error("bad size accepted")
	}
}

func TestParseSize(t *testing.T) {
	for in, want := range map[string]Size{
		"0": 0, "512": 512, "10K": 10 << 10, "10kb": 10 << 10, "3 MiB": 3 << 20, "2G": 2 << 30, "1T": 1 << 40, "0.5G": 1 << 29,
	} {
		if got, err := ParseSize(in); err != nil || got != want {
			t.Errorf("ParseSize(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"", "G", "-1", "10X", "1.2.3M"} {
		if _, err := ParseSize(in); err == nil {
			t.Errorf("ParseSize(%q) accepted", in)
		}
	}
	if s := Size(3 << 29).String(); s != "1.5G" {
		t.Errorf("String = %s", s)
	}
}

func init() {
	service.Register(service.Registration{
		Name: "configtest", Keys: []string{"test_mode"}, Backend: "none",
		Open: func(context.Context, service.Env) (service.Service, error) { return nil, nil },
		Options: func(set func(string) (string, bool)) (map[string]string, error) {
			if v, _ := set("test_mode"); v == "bad" {
				return nil, errors.New("test_mode: bad")
			}
			return nil, nil
		},
	})
}

func TestServiceSettings(t *testing.T) {
	c, err := Parse([]byte(`
[profiles.a]
local = "/tmp/a"
remote = "r:a"
test_mode = "on"
other_key = 1
`))
	if err != nil {
		t.Fatal(err)
	}
	p := c.Profiles["a"]
	if v, ok := p.Setting("test_mode"); !ok || v != "on" {
		t.Errorf("test_mode = %q, %v", v, ok)
	}
	if len(c.Unknown) != 1 || c.Unknown[0] != "profiles.a.other_key" {
		t.Errorf("unknown keys: %v", c.Unknown)
	}
	for _, bad := range []string{`test_mode = "bad"`, `test_mode = 3`} {
		if _, err := Parse([]byte("[profiles.a]\nlocal = \"/tmp/a\"\nremote = \"r:a\"\n" + bad + "\n")); err == nil {
			t.Errorf("%s accepted", bad)
		}
	}
}
