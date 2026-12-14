package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/PaulTrampert/fetchmount/internal/config"
	"github.com/PaulTrampert/fetchmount/internal/daemon"
	"github.com/PaulTrampert/fetchmount/internal/foldericon"
	"github.com/PaulTrampert/fetchmount/internal/store"
	"github.com/PaulTrampert/fetchmount/internal/units"
)

// setupCLI runs fetchmount with a fresh config directory and state directory
// (and no rclone config), feeding it input.
func setupCLI(t *testing.T) (run func(in string, args ...string) (string, error), dir string) {
	t.Helper()
	dir = t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	t.Setenv("FETCHMOUNT_REMOTES", "")
	t.Setenv("RCLONE_CONFIG", filepath.Join(dir, "rclone.conf"))
	// Never the real session's daemons.
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path="+filepath.Join(dir, "no-bus"))
	// Nor the real session's GVfs metadata (profile remove).
	fakeGIO(t)
	return func(in string, args ...string) (string, error) {
		root := rootCmd()
		var out bytes.Buffer
		root.SetIn(strings.NewReader(in))
		root.SetOut(&out)
		root.SetErr(&out)
		root.SetArgs(args)
		err := root.Execute()
		return out.String(), err
	}, dir
}

func TestRemoteCommands(t *testing.T) {
	run, dir := setupCLI(t)
	remotes := filepath.Join(dir, "config", "fetchmount", "remotes.conf")
	if out, err := run("", "remote", "list"); err != nil || !strings.Contains(out, "No remotes") {
		t.Errorf("empty list: %q %v", out, err)
	}
	if _, err := os.Stat(remotes); err == nil {
		t.Error("listing created the file")
	}
	// The non-interactive form: nothing asked.
	out, err := run("", "remote", "add", "nas", "sftp", "host=nas.lan", "user=me", "pass=hunter2", "key_file=~/.ssh/k")
	if err != nil {
		t.Fatalf("add: %v\n%s", err, out)
	}
	b, _ := os.ReadFile(remotes)
	if !strings.Contains(string(b), "host = nas.lan") || strings.Contains(string(b), "hunter2") {
		t.Errorf("file:\n%s", b)
	}
	out, err = run("", "remote", "show", "nas")
	if err != nil || !strings.Contains(out, "host = nas.lan") || !strings.Contains(out, "pass = (hidden)") {
		t.Errorf("show: %q %v", out, err)
	}
	if _, err := run("", "remote", "add", "nas", "sftp", "host=x"); err == nil {
		t.Error("added a remote twice")
	}
	if _, err := run("", "remote", "add", "x", "sftp", "hots=typo"); err == nil || !strings.Contains(err.Error(), "hots") {
		t.Errorf("typo: %v", err)
	}
	if _, err := run("", "remote", "add", "x", "sftp", "novalue"); err == nil {
		t.Error("setting without = accepted")
	}

	// The wizard: name, type, then every question (answers as lines).
	answers := strings.Join([]string{"loc", "local", "n"}, "\n") + "\n"
	if out, err := run(answers, "remote", "add"); err != nil || !strings.Contains(out, `Remote "loc" added`) {
		t.Errorf("wizard: %v\n%s", err, out)
	}
	// Input that ends half way leaves nothing behind.
	if _, err := run("half\nsftp\n", "remote", "add"); err == nil || !strings.Contains(err.Error(), "host") {
		t.Errorf("ended input: %v", err)
	}

	if out, err := run("", "remote", "edit", "nas", "user=you", "key_file="); err != nil {
		t.Errorf("edit: %v %s", err, out)
	}
	b, _ = os.ReadFile(remotes)
	if !strings.Contains(string(b), "user = you") || strings.Contains(string(b), "key_file") {
		t.Errorf("after edit:\n%s", b)
	}

	// A remote in use by a profile can't be renamed or deleted.
	if out, err := run("", "init", "p", "--local", filepath.Join(dir, "P"), "--remote", "nas:x", "--no-check", "--no-start"); err != nil {
		t.Fatalf("init: %v %s", err, out)
	}
	if out, _ := run("", "remote", "list"); !regexp.MustCompile(`nas\s+sftp\s+p\n`).MatchString(out) {
		t.Errorf("list doesn't show the profile using nas:\n%s", out)
	}
	for _, args := range [][]string{{"rename", "nas", "nas2"}, {"delete", "nas"}} {
		if _, err := run("", append([]string{"remote"}, args...)...); err == nil || !strings.Contains(err.Error(), "profile p") {
			t.Errorf("%v: %v", args, err)
		}
	}
	if _, err := run("", "remote", "rename", "loc", "loc2"); err != nil {
		t.Error(err)
	}
	if _, err := run("", "remote", "delete", "loc2"); err != nil {
		t.Error(err)
	}
	out, _ = run("", "remote", "list")
	if strings.Contains(out, "loc") || strings.Contains(out, "half") {
		t.Errorf("list:\n%s", out)
	}
}

func TestRemoteImport(t *testing.T) {
	run, dir := setupCLI(t)
	os.WriteFile(filepath.Join(dir, "rclone.conf"), []byte("[a]\ntype = local\n\n[b]\ntype = sftp\nhost = h\n"), 0o600)
	out, err := run("", "remote", "import", "b")
	if err != nil || !strings.Contains(out, "Imported b.") {
		t.Errorf("import b: %q %v", out, err)
	}
	out, err = run("", "remote", "import")
	if err != nil || !strings.Contains(out, "Imported a.") || !strings.Contains(out, "Skipped b") {
		t.Errorf("import all: %q %v", out, err)
	}
	other := filepath.Join(dir, "other.conf")
	os.WriteFile(other, []byte("[b]\ntype = sftp\nhost = h2\n"), 0o600)
	if _, err := run("", "remote", "import", "--from", other, "--replace", "b"); err != nil {
		t.Fatal(err)
	}
	if out, _ := run("", "remote", "show", "b"); !strings.Contains(out, "host = h2") {
		t.Errorf("not replaced:\n%s", out)
	}
}

func TestRemotesEnvAndFlag(t *testing.T) {
	run, dir := setupCLI(t)
	env := filepath.Join(dir, "env.conf")
	t.Setenv("FETCHMOUNT_REMOTES", env)
	if _, err := run("", "remote", "add", "e", "local"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(env); !strings.Contains(string(b), "[e]") {
		t.Errorf("$FETCHMOUNT_REMOTES not used:\n%s", b)
	}
	flag := filepath.Join(dir, "flag.conf")
	if _, err := run("", "--rclone-config", flag, "remote", "add", "f", "local"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(flag); !strings.Contains(string(b), "[f]") {
		t.Errorf("--rclone-config not used:\n%s", b)
	}
}

func TestInitNeedsRemote(t *testing.T) {
	run, _ := setupCLI(t)
	// No terminal: no offer, but a hint.
	_, err := run("", "init", "p", "--local", "/tmp/x", "--remote", "nope:")
	if err == nil || !strings.Contains(err.Error(), "fetchmount remote add nope") {
		t.Errorf("err = %v", err)
	}
}

func TestInitOffersRemote(t *testing.T) {
	run, dir := setupCLI(t)
	old := isTerminal
	isTerminal = func(io.Reader) bool { return true }
	t.Cleanup(func() { isTerminal = old })
	local := filepath.Join(dir, "Mine")
	data := filepath.Join(dir, "data")
	os.MkdirAll(data, 0o755)
	os.WriteFile(filepath.Join(data, "f.txt"), []byte("x"), 0o644)

	// rclone has it: copy it.
	os.WriteFile(filepath.Join(dir, "rclone.conf"), []byte("[here]\ntype = local\n"), 0o600)
	out, err := run("y\n", "init", "p", "--local", local, "--remote", "here:"+data)
	if err != nil || !strings.Contains(out, "rclone has one (local") || !strings.Contains(out, "reachable (1 entries") {
		t.Errorf("import offer: %v\n%s", err, out)
	}
	// Nobody has it: set it up.
	out, err = run("y\nlocal\nn\n", "init", "q", "--local", filepath.Join(dir, "Q"), "--remote", "made:"+data)
	if err != nil || !strings.Contains(out, `Remote "made" added`) || !strings.Contains(out, `Profile "q" added`) {
		t.Errorf("set-up offer: %v\n%s", err, out)
	}
	// Declined.
	if _, err := run("n\n", "init", "r", "--local", filepath.Join(dir, "R"), "--remote", "nope:"); err == nil {
		t.Error("declined offer still made a profile")
	}
}

// fakeUnits stands in for the systemd user manager.
type fakeUnits struct {
	mu        sync.Mutex
	states    map[string]units.State
	calls     []string
	mounted   *bool
	startErr  error
	noUnmount bool // a stop that leaves the mount (a daemon run by hand)
}

func (f *fakeUnits) State(_ context.Context, p string) (units.State, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if st, ok := f.states[p]; ok {
		return st, nil
	}
	return units.State{Active: "inactive"}, nil
}
func (f *fakeUnits) record(c string) { f.mu.Lock(); f.calls = append(f.calls, c); f.mu.Unlock() }
func (f *fakeUnits) set(p string, st units.State) {
	f.mu.Lock()
	f.states[p] = st
	f.mu.Unlock()
}
func (f *fakeUnits) Start(_ context.Context, p string, enable bool) error {
	f.record(fmt.Sprintf("start %s enable=%v", p, enable))
	if f.startErr != nil {
		f.set(p, units.State{Active: "failed", Result: "exit-code", Enabled: enable})
		return f.startErr
	}
	f.set(p, units.State{Active: "active", Enabled: enable})
	*f.mounted = true
	return nil
}
func (f *fakeUnits) Stop(_ context.Context, p string, disable bool) error {
	f.record(fmt.Sprintf("stop %s disable=%v", p, disable))
	f.set(p, units.State{Active: "inactive"})
	if !f.noUnmount {
		*f.mounted = false
	}
	return nil
}
func (f *fakeUnits) Restart(_ context.Context, p string) error {
	f.record("restart " + p)
	return nil
}
func (f *fakeUnits) SetEnabled(_ context.Context, p string, on bool) error {
	f.record(fmt.Sprintf("enable %s %v", p, on))
	f.mu.Lock()
	st := f.states[p]
	st.Enabled = on
	f.states[p] = st
	f.mu.Unlock()
	return nil
}
func (f *fakeUnits) Close() {}
func (f *fakeUnits) log() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.calls, ";")
}

// stubbed puts a fake systemd and mount check in place for a test.
func stubbed(t *testing.T, mounted *bool) *fakeUnits {
	f := &fakeUnits{states: map[string]units.State{}, mounted: mounted}
	oldC, oldM, oldW, oldJ := connectUnits, mountedAt, unmountWait, journal
	connectUnits = func(context.Context) (unitManager, error) { return f, nil }
	mountedAt = func(string) bool { return *mounted }
	unmountWait = time.Second
	journal = func(context.Context, string, int) string { return "level=ERROR msg=\"the last words\"" }
	t.Cleanup(func() { connectUnits, mountedAt, unmountWait, journal = oldC, oldM, oldW, oldJ })
	return f
}

// makeProfile adds profile p with a database and a local folder holding a
// downloaded file, a stub, a folder of stubs and a trashed file.
func makeProfile(t *testing.T, run func(string, ...string) (string, error), dir, name string) (local, state string) {
	t.Helper()
	local = filepath.Join(dir, name)
	if out, err := run("", "init", name, "--local", local, "--remote", "srv:x", "--no-check", "--no-start"); err != nil {
		t.Fatalf("init: %v %s", err, out)
	}
	state, _ = config.StateDir(name)
	for _, d := range []string{"docs", "cloudonly/deeper", ".fetchmount/trash", ".fetchmount/tmp"} {
		os.MkdirAll(filepath.Join(local, d), 0o755)
	}
	os.WriteFile(filepath.Join(local, "docs/kept.txt"), []byte("mine"), 0o644)
	os.WriteFile(filepath.Join(local, "docs/empty.txt"), nil, 0o644) // empty, not a stub
	for _, s := range []string{"docs/stub.txt", "cloudonly/a", "cloudonly/deeper/b"} {
		os.WriteFile(filepath.Join(local, s), nil, 0o000)
		os.Chmod(filepath.Join(local, s), 0)
	}
	os.WriteFile(filepath.Join(local, ".fetchmount/trash/123-old.txt"), []byte("old"), 0o644)
	return local, state
}

func TestProfileListAndRemove(t *testing.T) {
	run, dir := setupCLI(t)
	mounted := true
	fu := stubbed(t, &mounted)
	local, state := makeProfile(t, run, dir, "work")
	fu.set("work", units.State{Active: "active", Enabled: true})
	if out, _ := run("", "profile", "list"); !regexp.MustCompile(`work .* running +yes`).MatchString(out) {
		t.Errorf("list:\n%s", out)
	}
	out, err := run("", "profile", "remove", "work")
	if err != nil {
		t.Fatalf("remove: %v\n%s", err, out)
	}
	if fu.log() != "stop work disable=true" {
		t.Errorf("systemd calls: %v", fu.log())
	}
	for _, gone := range []string{"docs/stub.txt", "cloudonly", ".fetchmount"} {
		if _, err := os.Lstat(filepath.Join(local, gone)); err == nil {
			t.Errorf("%s left behind", gone)
		}
	}
	for _, kept := range []string{"docs/kept.txt", "docs/empty.txt", ".fetchmount-trash/123-old.txt"} {
		if _, err := os.Lstat(filepath.Join(local, kept)); err != nil {
			t.Errorf("%s not kept: %v", kept, err)
		}
	}
	if _, err := os.Stat(state); err == nil {
		t.Error("state directory left behind")
	}
	if out, _ := run("", "profile", "list"); strings.Contains(out, "work") {
		t.Errorf("still listed:\n%s", out)
	}
}

// profile remove takes fetchmount's folder icon away (issue #64), and
// keeps one the user set.
func TestProfileRemoveFolderIcon(t *testing.T) {
	for _, tc := range []struct {
		name, content, want string
	}{
		{"ours", "", ""},
		{"ours among other settings", "[Dolphin]\nViewMode=1\n", "[Desktop Entry]\n\n[Dolphin]\nViewMode=1\n"},
		{"the user's", "[Desktop Entry]\nIcon=folder-red\n", "[Desktop Entry]\nIcon=folder-red\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run, dir := setupCLI(t)
			mounted := false
			stubbed(t, &mounted)
			local, _ := makeProfile(t, run, dir, "work")
			content := []byte(tc.content)
			if data, ok := foldericon.Directory(content, "folder-cloud", false); ok {
				content = data
			}
			os.WriteFile(filepath.Join(local, ".directory"), content, 0o644)
			if out, err := run("", "profile", "remove", "work"); err != nil {
				t.Fatalf("remove: %v\n%s", err, out)
			}
			got, err := os.ReadFile(filepath.Join(local, ".directory"))
			if tc.want == "" {
				if err == nil {
					t.Errorf(".directory left behind:\n%s", got)
				}
				return
			}
			if string(got) != tc.want {
				t.Errorf(".directory:\n%s\nwant:\n%s", got, tc.want)
			}
		})
	}
}

// profile remove takes the folder out of KDE's network_mounts if the
// daemon put it there (issue #140); an entry the user added stays.
func TestProfileRemoveNetworkMount(t *testing.T) {
	for _, tc := range []struct {
		name string
		ours bool
		want string
	}{
		{"ours", true, "[General]\nNfsPaths=/mnt/nfs/\n"},
		{"the user's", false, "[General]\nNfsPaths=/mnt/nfs/, %s/\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run, dir := setupCLI(t)
			mounted := false
			stubbed(t, &mounted)
			local, state := makeProfile(t, run, dir, "work")
			ctx := context.Background()
			db, err := daemon.OpenDB(ctx, state, &config.Profile{Name: "work", Local: local, Remote: "srv:x"})
			if err != nil {
				t.Fatal(err)
			}
			if tc.ours {
				db.SetMeta(ctx, daemon.MetaNetworkMount, "1")
			}
			db.Close()
			file := filepath.Join(dir, "config", "network_mounts")
			os.WriteFile(file, fmt.Appendf(nil, "[General]\nNfsPaths=/mnt/nfs/, %s/\n", local), 0o600)
			if out, err := run("", "profile", "remove", "work"); err != nil || strings.Contains(out, "network_mounts") {
				t.Fatalf("remove: %v\n%s", err, out)
			}
			want := tc.want
			if strings.Contains(want, "%s") {
				want = fmt.Sprintf(want, local)
			}
			if got, _ := os.ReadFile(file); string(got) != want {
				t.Errorf("network_mounts %q, want %q", got, want)
			}
		})
	}
}

func TestProfileRemoveDeleteFiles(t *testing.T) {
	run, dir := setupCLI(t)
	mounted := false
	stubbed(t, &mounted)
	local, _ := makeProfile(t, run, dir, "work")
	if _, err := run("", "profile", "remove", "work", "--delete-files"); err == nil {
		t.Error("deleted files without a yes")
	}
	if _, err := run("n\n", "profile", "remove", "work", "--delete-files"); err == nil {
		t.Error("deleted files after a no")
	}
	if _, err := os.Stat(local); err != nil {
		t.Fatal("folder deleted without a yes")
	}
	if out, err := run("y\n", "profile", "remove", "work", "--delete-files"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if _, err := os.Stat(local); err == nil {
		t.Error("folder not deleted")
	}
}

func TestProfileRemoveRefusesPendingChanges(t *testing.T) {
	run, dir := setupCLI(t)
	mounted := false
	fu := stubbed(t, &mounted)
	local, state := makeProfile(t, run, dir, "work")
	cfg, _ := config.Load(filepath.Join(dir, "config", "fetchmount", "config.toml"))
	db, err := daemon.OpenDB(context.Background(), state, cfg.Profiles["work"])
	if err != nil {
		t.Fatal(err)
	}
	err = db.Update(context.Background(), func(tx *store.Tx) error {
		id, err := tx.Insert(store.NewNode{Parent: store.RootID, Name: "new.txt", Kind: store.KindFile, State: store.StateDirty, Mode: 0o644})
		if err != nil {
			return err
		}
		return tx.Enqueue(store.Op{Kind: store.OpUpload, NodeID: id, Path: "new.txt"})
	})
	db.Close()
	if err != nil {
		t.Fatal(err)
	}
	_, err = run("", "profile", "remove", "work")
	if err == nil || !strings.Contains(err.Error(), "1 change(s)") {
		t.Errorf("err = %v", err)
	}
	if fu.log() != "" {
		t.Errorf("daemon touched before refusing: %v", fu.log())
	}
	if _, err := os.Stat(filepath.Join(local, "docs/stub.txt")); err != nil {
		t.Error("files touched before refusing")
	}
	if out, err := run("", "profile", "remove", "work", "--force"); err != nil {
		t.Errorf("--force: %v\n%s", err, out)
	}
}

func TestProfileRemoveStillMounted(t *testing.T) {
	run, dir := setupCLI(t)
	mounted := true
	stubbed(t, &mounted).noUnmount = true
	makeProfile(t, run, dir, "work")
	if _, err := run("", "profile", "remove", "work"); err == nil || !strings.Contains(err.Error(), "still mounted") {
		t.Errorf("err = %v", err)
	}
	if out, _ := run("", "profile", "list"); !strings.Contains(out, "work") {
		t.Error("profile removed while mounted")
	}
}

func TestUnescapeMount(t *testing.T) {
	if got := unescapeMount(`/home/a\040b`); got != "/home/a b" {
		t.Errorf("got %q", got)
	}
}

// No test may reach the real systemd user manager: by default there is none.
func TestMain(m *testing.M) {
	connectUnits = func(context.Context) (unitManager, error) { return nil, units.ErrNoSystemd }
	journal = func(context.Context, string, int) string { return "" }
	// Never the real session's KDE Places (profile remove): a name that
	// isn't on PATH, unless a test puts it there.
	daemon.PlacesHelper = "fetchmount-places-test"
	os.Exit(m.Run())
}

func TestInitStarts(t *testing.T) {
	run, dir := setupCLI(t)
	mounted := false
	fu := stubbed(t, &mounted)
	out, err := run("", "init", "p", "--local", filepath.Join(dir, "P"), "--remote", "srv:x", "--no-check")
	if err != nil || !strings.Contains(out, "p is running") || fu.log() != "start p enable=true" {
		t.Errorf("init: %v %q calls %q", err, out, fu.log())
	}
	fu.startErr = &units.JobError{Unit: "fetchmountd@q.service", What: "start", Result: "failed"}
	_, err = run("", "init", "q", "--local", filepath.Join(dir, "Q"), "--remote", "srv:x", "--no-check")
	for _, want := range []string{"start of fetchmountd@q.service failed", "the last words", "fetchmount start q"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("failed start: error lacks %q: %v", want, err)
		}
	}
	if out, _ := run("", "profile", "list"); !regexp.MustCompile(`q .* failed \(exit-code\) +yes`).MatchString(out) {
		t.Errorf("list:\n%s", out)
	}
}

func TestInitWithoutSystemd(t *testing.T) {
	run, dir := setupCLI(t)
	out, err := run("", "init", "p", "--local", filepath.Join(dir, "P"), "--remote", "srv:x", "--no-check")
	if err != nil || !strings.Contains(out, "fetchmountd p") {
		t.Errorf("init: %v %q", err, out)
	}
}

func TestStartStopRestart(t *testing.T) {
	run, dir := setupCLI(t)
	mounted := false
	fu := stubbed(t, &mounted)
	run("", "init", "p", "--local", filepath.Join(dir, "P"), "--remote", "srv:x", "--no-check", "--no-start")
	for _, c := range [][2]string{
		{"start", "p is running"}, {"restart", "p restarted"}, {"stop", "won't start at login"},
	} {
		// The only profile: no name needed.
		if out, err := run("", c[0]); err != nil || !strings.Contains(out, c[1]) {
			t.Errorf("%s: %v %q", c[0], err, out)
		}
	}
	if want := "start p enable=true;restart p;stop p disable=true"; fu.log() != want {
		t.Errorf("calls %q, want %q", fu.log(), want)
	}
	if _, err := run("", "start", "nope"); err == nil {
		t.Error("started a missing profile")
	}
}

func TestWhyNotRunning(t *testing.T) {
	mounted := false
	fu := stubbed(t, &mounted)
	if got := whyNotRunning("p"); got != "Start it with: fetchmount start p" {
		t.Errorf("stopped: %q", got)
	}
	fu.set("p", units.State{Active: "failed", Result: "exit-code"})
	got := whyNotRunning("p")
	for _, want := range []string{"failed (exit-code)", "the last words", "fetchmount start p"} {
		if !strings.Contains(got, want) {
			t.Errorf("failed: %q lacks %q", got, want)
		}
	}
}

func TestEditOffersRestart(t *testing.T) {
	run, dir := setupCLI(t)
	mounted := false
	fu := stubbed(t, &mounted)
	run("", "remote", "add", "srv", "sftp", "host=h")
	run("", "init", "p", "--local", filepath.Join(dir, "P"), "--remote", "srv:x", "--no-check")
	// No terminal: a hint.
	if out, _ := run("", "remote", "edit", "srv", "user=u"); !strings.Contains(out, "fetchmount restart p") {
		t.Errorf("no hint:\n%s", out)
	}
	old := isTerminal
	isTerminal = func(io.Reader) bool { return true }
	t.Cleanup(func() { isTerminal = old })
	if out, _ := run("y\n", "remote", "edit", "srv", "user=v"); !strings.Contains(out, "p restarted") {
		t.Errorf("not restarted:\n%s", out)
	}
	if !strings.HasSuffix(fu.log(), "restart p") {
		t.Errorf("calls %q", fu.log())
	}
	// Stopped profiles aren't offered one.
	fu.set("p", units.State{Active: "inactive"})
	if out, _ := run("", "remote", "edit", "srv", "user=w"); strings.Contains(out, "Restart") {
		t.Errorf("offered for a stopped profile:\n%s", out)
	}
}

func TestConnectWithoutSystemd(t *testing.T) {
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path=/nonexistent")
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	m, err := connectSystemd(context.Background())
	if !errors.Is(err, units.ErrNoSystemd) || m != nil {
		t.Errorf("connect = %#v, %v; want a nil manager and ErrNoSystemd", m, err)
	}
}
