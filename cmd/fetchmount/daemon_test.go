package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/PaulTrampert/fetchmount/internal/activity"
	"github.com/PaulTrampert/fetchmount/internal/dbusapi"
	"github.com/PaulTrampert/fetchmount/internal/dbustest"
	"github.com/PaulTrampert/fetchmount/internal/node"
	fstatus "github.com/PaulTrampert/fetchmount/internal/status"
	"github.com/PaulTrampert/fetchmount/internal/store"
)

// fakeDaemon answers the D-Bus API like a daemon would.
type fakeDaemon struct {
	mu        sync.Mutex
	conflicts []*store.Conflict
	resolved  string
	paused    *bool
	hydrated  []string
	refreshed bool
	pins      []string
	info      map[string]any // GetProfileInfo's answer, if set
	// iconResets counts ResetFolderIcon calls.
	iconResets int
}

func (f *fakeDaemon) Status(ctx context.Context, rel string) (string, fstatus.Flags, error) {
	return "", fstatus.Flags{}, store.ErrNotFound
}
func (f *fakeDaemon) Pin(ctx context.Context, rel string, pinned bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pins = append(f.pins, fmt.Sprintf("%s=%v", rel, pinned))
	return nil
}
func (f *fakeDaemon) Free(ctx context.Context, rel string, unpin bool) (node.FreeResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pins = append(f.pins, fmt.Sprintf("free %s unpin=%v", rel, unpin))
	if rel == "docs" && !unpin {
		return node.FreeResult{Files: 1, Bytes: 3 << 20, Kept: []node.Kept{{Path: "docs/p.txt", Reason: node.KeptPinned}}}, nil
	}
	return node.FreeResult{Files: 2, Bytes: 3<<20 + 2<<19}, nil
}
func (f *fakeDaemon) Hydrate(ctx context.Context, rel string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hydrated = append(f.hydrated, rel)
	return nil
}
func (f *fakeDaemon) Conflicts(ctx context.Context) ([]*store.Conflict, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.conflicts, nil
}
func (f *fakeDaemon) Resolve(ctx context.Context, id int64, keep string) error {
	if keep == "mine" {
		return errors.New(`can't keep "mine"`)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resolved = keep
	return nil
}
func (f *fakeDaemon) Refresh(ctx context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refreshed = true
	return nil
}

// get reads fields under the lock.
func (f *fakeDaemon) get() (resolved string, hydrated []string, refreshed bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.resolved, append([]string{}, f.hydrated...), f.refreshed
}
func (f *fakeDaemon) Pause(ctx context.Context, paused bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.paused = &paused
	return nil
}

func (f *fakeDaemon) FolderMetadataChanged(ctx context.Context) error { return nil }

func (f *fakeDaemon) WebURL(ctx context.Context, rel string) (string, error) {
	switch rel {
	case "docs/a.txt":
		return "https://example.invalid/view/a", nil
	case "docs/bad.txt":
		return "file:///etc/passwd", nil
	}
	return "", fmt.Errorf("%s: %w", rel, dbusapi.ErrNotOnRemote)
}

func (f *fakeDaemon) ResetFolderIcon(ctx context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.iconResets++
	return nil
}

func (f *fakeDaemon) Activity(ctx context.Context) ([]activity.Event, error) {
	return []activity.Event{{Time: time.Unix(1800000000, 0), Kind: activity.Download, Path: "docs/a.txt"}}, nil
}

func (f *fakeDaemon) Info(ctx context.Context) (map[string]any, error) {
	if f.info != nil {
		return f.info, nil
	}
	return map[string]any{"remote": "srv:data", "pending_ops": int64(2)}, nil
}

// cli sets up a config with profile "work" at a temporary directory, a
// private session bus with d serving it, and returns a function running
// fetchmount with arguments (in the profile's directory).
func cli(t *testing.T, d *fakeDaemon) (func(args ...string) (string, error), string) {
	t.Helper()
	addr := dbustest.Bus(t)
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", addr)
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "xdg-config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "xdg-state"))
	t.Setenv("FETCHMOUNT_REMOTES", filepath.Join(dir, "remotes.conf"))
	os.WriteFile(filepath.Join(dir, "remotes.conf"), []byte("[srv]\ntype = sftp\nhost = nas.lan\nuser = me\npass = secret\n"), 0o600)
	local := filepath.Join(dir, "Work")
	os.MkdirAll(filepath.Join(local, "docs"), 0o755)
	cfg := filepath.Join(dir, "config.toml")
	os.WriteFile(cfg, []byte("[profiles.work]\nlocal = \""+local+"\"\nremote = \"srv:data\"\n"), 0o600)
	if d != nil {
		if _, err := dbusapi.Serve(dbustest.Conn(t, addr), "work", local, d); err != nil {
			t.Fatal(err)
		}
	}
	wd, _ := os.Getwd()
	os.Chdir(local)
	t.Cleanup(func() { os.Chdir(wd) })
	return func(args ...string) (string, error) {
		root := rootCmd()
		var out bytes.Buffer
		root.SetOut(&out)
		root.SetErr(&out)
		root.SetArgs(append([]string{"--config", cfg}, args...))
		err := root.Execute()
		return out.String(), err
	}, local
}

func TestConflictsAndResolve(t *testing.T) {
	d := &fakeDaemon{}
	run, local := cli(t, d)
	out, err := run("conflicts")
	if err != nil || !strings.Contains(out, "No conflicts.") {
		t.Errorf("no conflicts: %q, %v", out, err)
	}
	d.mu.Lock()
	d.conflicts = []*store.Conflict{
		{ID: 1, Kind: store.ConflictBothChanged, Path: "docs/a.txt", CopyPath: "docs/a (conflict).txt", Created: time.Unix(1800000000, 0)},
		{ID: 2, Kind: store.ConflictLocalDeleted, Path: "b.txt", Created: time.Unix(1800000000, 0)},
	}
	d.mu.Unlock()
	out, err = run("conflicts", "docs")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"both-changed", filepath.Join(local, "docs/a.txt"), filepath.Join(local, "docs/a (conflict).txt"),
		"local-deleted", "the remote's change was kept"} {
		if !strings.Contains(out, want) {
			t.Errorf("conflicts output lacks %q:\n%s", want, out)
		}
	}
	out, err = run("resolve", "docs/a (conflict).txt", "--keep", "local")
	if r, _, _ := d.get(); err != nil || r != "local" || !strings.Contains(out, "Resolved") {
		t.Errorf("resolve: %q, %v", out, err)
	}
	if _, err := run("resolve", "docs/a.txt", "--keep", "mine"); err == nil || !strings.Contains(err.Error(), "mine") {
		t.Errorf("bad choice: %v", err)
	}
	if _, err := run("resolve", "docs/a.txt"); err == nil {
		t.Error("resolve without --keep accepted")
	}
}

func TestRefreshHydrateInfo(t *testing.T) {
	d := &fakeDaemon{}
	run, local := cli(t, d)
	out, err := run("refresh", "work")
	if _, _, refreshed := d.get(); err != nil || !refreshed || !strings.Contains(out, "up to date") {
		t.Errorf("refresh: %q, %v", out, err)
	}
	_, err = run("hydrate", "docs", filepath.Join(local, "x.txt"))
	if _, h, _ := d.get(); err != nil || strings.Join(h, ",") != "docs,x.txt" {
		t.Errorf("hydrate: %v, %v", h, err)
	}
	out, err = run("info")
	if err != nil || !strings.Contains(out, "pending ops:") || !strings.Contains(out, "srv:data") {
		t.Errorf("info: %q, %v", out, err)
	}
	if _, err := run("info", "nope"); err == nil {
		t.Error("unknown profile accepted")
	}
}

func TestDaemonNotRunning(t *testing.T) {
	run, _ := cli(t, nil)
	_, err := run("conflicts")
	if !errors.Is(err, dbusapi.ErrNotRunning) {
		t.Errorf("err = %v", err)
	}
}

func TestOutsideAnyProfile(t *testing.T) {
	run, _ := cli(t, &fakeDaemon{})
	if _, err := run("conflicts", "/tmp"); err == nil || !strings.Contains(err.Error(), "not in any") {
		t.Errorf("err = %v", err)
	}
	// No path, outside the mount: the only profile is meant.
	os.Chdir(t.TempDir())
	if out, err := run("conflicts"); err != nil || !strings.Contains(out, "No conflicts.") {
		t.Errorf("only profile: %q, %v", out, err)
	}
}

func TestPauseResumeLog(t *testing.T) {
	d := &fakeDaemon{}
	run, local := cli(t, d)
	out, err := run("pause")
	d.mu.Lock()
	p := d.paused
	d.mu.Unlock()
	if err != nil || p == nil || !*p || !strings.Contains(out, local+" is paused") {
		t.Errorf("pause: %q, %v", out, err)
	}
	out, err = run("resume", "work")
	d.mu.Lock()
	p = d.paused
	d.mu.Unlock()
	if err != nil || *p || !strings.Contains(out, "resumed") {
		t.Errorf("resume: %q, %v", out, err)
	}
	out, err = run("log")
	if err != nil || !strings.Contains(out, "download") || !strings.Contains(out, filepath.Join(local, "docs/a.txt")) ||
		!strings.Contains(out, "ok") {
		t.Errorf("log: %q, %v", out, err)
	}
}

// A daemon whose remote refused the sign-in says so in info and in the
// profile list, which tell how to sign in again.
func TestNeedsSignIn(t *testing.T) {
	d := &fakeDaemon{info: map[string]any{"remote": "srv:data", "connectivity": "auth",
		"auth_error": "ssh: unable to authenticate", "paused": false}}
	run, local := cli(t, d)
	out, err := run("info")
	if err != nil || !strings.Contains(out, "auth error:") || !strings.Contains(out, "fetchmount remote reconnect srv") {
		t.Errorf("info: %q, %v", out, err)
	}
	out, err = run("profile", "list")
	if err != nil || !strings.Contains(out, "stopped, needs sign-in") || !strings.Contains(out, "fetchmount remote reconnect srv") {
		t.Errorf("profile list: %q, %v", out, err)
	}
	out, err = run("profile", "list", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var rows []profileRow
	if err := json.Unmarshal([]byte(out), &rows); err != nil || len(rows) != 1 {
		t.Fatalf("%q: %v", out, err)
	}
	r := rows[0]
	if r.Name != "work" || r.Local != local || r.RemoteName != "srv" || r.RemoteType != "sftp" || r.Server != "nas.lan" ||
		r.User != "me" || r.Daemon["connectivity"] != "auth" || r.Systemd {
		t.Errorf("row %+v", r)
	}
	if strings.Contains(out, "secret") {
		t.Errorf("a password in the listing: %s", out)
	}
}

func TestPinUnpinFree(t *testing.T) {
	d := &fakeDaemon{}
	run, _ := cli(t, d)
	out, err := run("pin", "docs")
	if err != nil || !strings.Contains(out, "Pinned.") {
		t.Fatalf("pin: %q %v", out, err)
	}
	if out, err = run("unpin", "docs"); err != nil || !strings.Contains(out, "Unpinned.") {
		t.Fatalf("unpin: %q %v", out, err)
	}
	out, err = run("free", "docs")
	if err == nil || !strings.Contains(out, "Freed 3 MiB.") || !strings.Contains(out, "p.txt: it is pinned") ||
		!strings.Contains(out, "--unpin") {
		t.Errorf("free with a pinned file: %q %v", out, err)
	}
	if out, err = run("free", "--unpin", "docs"); err != nil || !strings.Contains(out, "Freed 4 MiB.") {
		t.Errorf("free --unpin: %q %v", out, err)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if got := strings.Join(d.pins, ","); got != "docs=true,docs=false,free docs unpin=false,free docs unpin=true" {
		t.Errorf("calls %s", got)
	}
}

func TestOpenOnline(t *testing.T) {
	run, local := cli(t, &fakeDaemon{})
	var opened []string
	old := openURL
	openURL = func(_ *cobra.Command, u string) error { opened = append(opened, u); return nil }
	t.Cleanup(func() { openURL = old })

	if out, err := run("open-online", "docs/a.txt", "--print"); err != nil || strings.TrimSpace(out) != "https://example.invalid/view/a" {
		t.Errorf("--print: %q, %v", out, err)
	}
	if _, err := run("open-online", filepath.Join(local, "docs/a.txt")); err != nil || len(opened) != 1 || opened[0] != "https://example.invalid/view/a" {
		t.Errorf("open: %v, opened %v", err, opened)
	}
	if _, err := run("open-online", "docs/new.txt"); err == nil || !strings.Contains(err.Error(), "isn't in the cloud yet") {
		t.Errorf("a new file: %v", err)
	}
	if _, err := run("open-online", "docs/bad.txt"); err == nil {
		t.Error("a file address was accepted")
	}
	if len(opened) != 1 {
		t.Errorf("opened %v", opened)
	}
}
