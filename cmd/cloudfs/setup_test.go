package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/PaulTrampert/cloud-fs/internal/config"
	"github.com/PaulTrampert/cloud-fs/internal/daemon"
	"github.com/PaulTrampert/cloud-fs/internal/store"
)

// setupCLI runs cloudfs with a fresh config directory and state directory
// (and no rclone config), feeding it input.
func setupCLI(t *testing.T) (run func(in string, args ...string) (string, error), dir string) {
	t.Helper()
	dir = t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	t.Setenv("CLOUDFS_REMOTES", "")
	t.Setenv("RCLONE_CONFIG", filepath.Join(dir, "rclone.conf"))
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
	remotes := filepath.Join(dir, "config", "cloudfs", "remotes.conf")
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
	if out, err := run("", "init", "p", "--local", filepath.Join(dir, "P"), "--remote", "nas:x", "--no-check"); err != nil {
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
	t.Setenv("CLOUDFS_REMOTES", env)
	if _, err := run("", "remote", "add", "e", "local"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(env); !strings.Contains(string(b), "[e]") {
		t.Errorf("$CLOUDFS_REMOTES not used:\n%s", b)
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
	if err == nil || !strings.Contains(err.Error(), "cloudfs remote add nope") {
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

// stubbed replaces systemctl and the mount check for a test.
func stubbed(t *testing.T, mounted *bool) *[]string {
	var calls []string
	oldS, oldM, oldW := systemctl, mountedAt, unmountWait
	systemctl = func(args ...string) (string, error) {
		calls = append(calls, strings.Join(args, " "))
		if args[0] == "disable" {
			*mounted = false
		}
		if args[0] == "is-active" {
			return "active", nil
		}
		return "", nil
	}
	mountedAt = func(string) bool { return *mounted }
	unmountWait = time.Second
	t.Cleanup(func() { systemctl, mountedAt, unmountWait = oldS, oldM, oldW })
	return &calls
}

// makeProfile adds profile p with a database and a local folder holding a
// downloaded file, a stub, a folder of stubs and a trashed file.
func makeProfile(t *testing.T, run func(string, ...string) (string, error), dir, name string) (local, state string) {
	t.Helper()
	local = filepath.Join(dir, name)
	if out, err := run("", "init", name, "--local", local, "--remote", "srv:x", "--no-check"); err != nil {
		t.Fatalf("init: %v %s", err, out)
	}
	state, _ = config.StateDir(name)
	for _, d := range []string{"docs", "cloudonly/deeper", ".cloudfs/trash", ".cloudfs/tmp"} {
		os.MkdirAll(filepath.Join(local, d), 0o755)
	}
	os.WriteFile(filepath.Join(local, "docs/kept.txt"), []byte("mine"), 0o644)
	os.WriteFile(filepath.Join(local, "docs/empty.txt"), nil, 0o644) // empty, not a stub
	for _, s := range []string{"docs/stub.txt", "cloudonly/a", "cloudonly/deeper/b"} {
		os.WriteFile(filepath.Join(local, s), nil, 0o000)
		os.Chmod(filepath.Join(local, s), 0)
	}
	os.WriteFile(filepath.Join(local, ".cloudfs/trash/123-old.txt"), []byte("old"), 0o644)
	return local, state
}

func TestProfileListAndRemove(t *testing.T) {
	run, dir := setupCLI(t)
	mounted := true
	calls := stubbed(t, &mounted)
	local, state := makeProfile(t, run, dir, "work")
	if out, _ := run("", "profile", "list"); !strings.Contains(out, "work") || !strings.Contains(out, "running") {
		t.Errorf("list:\n%s", out)
	}
	out, err := run("", "profile", "remove", "work")
	if err != nil {
		t.Fatalf("remove: %v\n%s", err, out)
	}
	if !strings.Contains(strings.Join(*calls, ";"), "disable --now cloudfsd@work") {
		t.Errorf("systemctl calls: %v", *calls)
	}
	for _, gone := range []string{"docs/stub.txt", "cloudonly", ".cloudfs"} {
		if _, err := os.Lstat(filepath.Join(local, gone)); err == nil {
			t.Errorf("%s left behind", gone)
		}
	}
	for _, kept := range []string{"docs/kept.txt", "docs/empty.txt", ".cloudfs-trash/123-old.txt"} {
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
	calls := stubbed(t, &mounted)
	local, state := makeProfile(t, run, dir, "work")
	cfg, _ := config.Load(filepath.Join(dir, "config", "cloudfs", "config.toml"))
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
	if len(*calls) != 0 {
		t.Errorf("daemon touched before refusing: %v", *calls)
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
	stubbed(t, &mounted)
	systemctl = func(args ...string) (string, error) { return "", nil } // stops nothing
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
