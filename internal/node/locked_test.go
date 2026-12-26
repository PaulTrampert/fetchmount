package node

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/PaulTrampert/fetchmount/internal/remote"
	"github.com/PaulTrampert/fetchmount/internal/store"
)

var errLocked = errors.New("opens only online")

// lsetup has a folder "v" that was refused and is the link "v.glink", and
// records changes. The remote ignores case, as OneDrive does.
func lsetup(t *testing.T) (*env, *[]Change) {
	t.Helper()
	e, changes, _ := rsetup(t)
	e.m.Traits = func() remote.Traits { return remote.Traits{CaseInsensitive: true} }
	e.m.LockedBy = func(id string, err error) bool { return id == "V" && errors.Is(err, errLocked) }
	e.apply(t, "", idDir("v", "V"), idDir("d", "D"))
	*changes = nil
	if ok, err := e.m.ListRefused(context.Background(), e.id(t, "v"), errLocked); err != nil || !ok {
		t.Fatalf("ListRefused = %v, %v", ok, err)
	}
	return e, changes
}

func idDir(name, id string) store.Entry {
	e := dir(name)
	e.RemoteID = id
	return e
}

// isLink checks that p is the link of a locked folder called name on the
// remote, and nothing is there under that name.
func (e *env) isLink(t *testing.T, p, name string) {
	t.Helper()
	n := e.node(t, p)
	if !n.Locked || n.IsDir() || n.RemoteName != name || n.LinkExt != ".glink" || n.Mode != store.LinkMode {
		t.Errorf("%s: %+v; want the link of locked folder %s", p, n, name)
	}
	if e.exists(t, name) {
		t.Errorf("%s is still there, beside its link", name)
	}
	if _, err := os.Lstat(filepath.Join(e.root, name)); !os.IsNotExist(err) {
		t.Errorf("%s in the local directory: %v", name, err)
	}
	if ids, err := e.db.UnlistedDirs(context.Background()); err != nil || slices.Contains(ids, n.ID) {
		t.Errorf("directories to list: %v, %v", ids, err)
	}
}

func TestListRefusedLocks(t *testing.T) {
	ctx := context.Background()
	e, changes := lsetup(t)
	e.isLink(t, "v.glink", "v")
	if c := *changes; len(c) != 2 || !c[0].Gone || c[0].Path != "v" || !c[1].Added || c[1].Path != "v.glink" {
		t.Errorf("changes = %+v, want v gone and v.glink added", c)
	}
	n := e.node(t, "v.glink")
	if p, _ := e.db.RemotePath(ctx, n.ID); p != "v" {
		t.Errorf("remote path %q", p)
	}
	e.writeLink(t, n.ID)
	if c := e.read("v.glink"); !strings.HasPrefix(c, "[fetchmount Link]\n") || strings.Contains(c, "URL=") {
		t.Errorf("content %q: want a link without an address", c)
	}
	// The next listings of its parent leave it so, with a new time or not.
	*changes = nil
	e.apply(t, "", idDir("v", "V"), idDir("d", "D"))
	later := idDir("v", "V")
	later.MTime = mt.Add(1e10)
	e.apply(t, "", later, idDir("d", "D"))
	e.isLink(t, "v.glink", "v")
	if e.node(t, "v.glink").ID != n.ID || len(*changes) != 0 {
		t.Errorf("replaced by a listing: changes %+v", *changes)
	}
	if tr := e.trash(t); len(tr) != 0 {
		t.Errorf("trash: %v", tr)
	}
}

// A profile from before #158 already has the folder, never listed, and
// maybe without an ID until a listing gives it one. One from a build
// before this (never released) has it as a locked folder. In both, it ends
// up as a link, without anything reaching the remote.
func TestListRefusedExistingProfile(t *testing.T) {
	ctx := context.Background()
	const to6 = `DROP INDEX nodes_external; ALTER TABLE nodes DROP COLUMN external;
		ALTER TABLE nodes DROP COLUMN folder_etag; ALTER TABLE nodes DROP COLUMN locked; PRAGMA user_version = 6`
	for _, c := range []struct{ id, downgrade string }{
		{"V", to6},
		{"", to6},
		{"V", `UPDATE nodes SET locked = 1, listed = 1 WHERE name = 'v'`},
	} {
		e, _, _ := rsetup(t)
		e.apply(t, "", idDir("v", c.id), idDir("d", "D"))

		file := filepath.Join(filepath.Dir(e.root), "meta.db")
		e.db.Close()
		old, err := sql.Open("sqlite", "file:"+file)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := old.Exec(c.downgrade); err != nil {
			t.Fatal(err)
		}
		old.Close()
		if e.db, err = store.Open(file); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { e.db.Close() })
		e.m = New(e.db, e.back, quiet)
		e.m.LockedBy = func(id string, err error) bool { return id == "V" && errors.Is(err, errLocked) }
		if err := e.m.Recover(ctx); err != nil {
			t.Fatal(err)
		}
		seen := idDir("v", "V")
		seen.ETag, seen.External = "e1", true // must not matter
		if e.exists(t, "v") {
			e.apply(t, "", seen, idDir("d", "D"))
			if ids, err := e.db.UnlistedDirs(ctx); err != nil || !slices.Contains(ids, e.id(t, "v")) {
				t.Errorf("%+v: directories to list: %v, %v; want v among them", c, ids, err)
			}
			if ok, err := e.m.ListRefused(ctx, e.id(t, "v"), errLocked); err != nil || !ok {
				t.Errorf("%+v: ListRefused = %v, %v", c, ok, err)
			}
		}
		e.isLink(t, "v.glink", "v")
		seen.ETag = "e2"
		e.apply(t, "", seen, idDir("d", "D"))
		e.isLink(t, "v.glink", "v")
		if err := e.m.Recover(ctx); err != nil { // the next start
			t.Fatal(err)
		}
		e.isLink(t, "v.glink", "v")
		if n, err := e.db.OutboxLen(ctx); err != nil || n != 0 {
			t.Errorf("%+v: %d ops queued, %v", c, n, err)
		}
	}
}

// A folder that can be listed is never locked, nor one refused for
// another reason.
func TestListRefusedLeavesOthers(t *testing.T) {
	ctx := context.Background()
	e, _, _ := rsetup(t)
	e.m.LockedBy = func(_ string, err error) bool { return errors.Is(err, errLocked) }
	e.apply(t, "", idDir("shared", "S"), idDir("empty", "E"), idDir("x", "X"), dir("noid"))
	e.apply(t, "shared", file("a.txt", 1, mt))
	e.apply(t, "empty")
	if _, err := e.m.Mkdir(ctx, e.id(t, "x"), "mine", 0o755); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"shared", "empty", "x", "noid"} {
		if ok, err := e.m.ListRefused(ctx, e.id(t, p), errLocked); ok || err != nil {
			t.Errorf("%s: %v, %v; want not locked", p, ok, err)
		}
	}
	e.apply(t, "", idDir("y", "Y"))
	if ok, err := e.m.ListRefused(ctx, e.id(t, "y"), errors.New("no route to host")); ok || err != nil {
		t.Errorf("another error: %v, %v", ok, err)
	}
	if ok, err := e.m.ListRefused(ctx, 12345, errLocked); ok || err != nil {
		t.Errorf("gone: %v, %v", ok, err)
	}
	e.m.LockedBy = nil
	if ok, err := e.m.ListRefused(ctx, e.id(t, "y"), errLocked); ok || err != nil {
		t.Errorf("a remote without locked folders: %v, %v", ok, err)
	}
}

// What makes it a folder again: a listing that works, or another folder in
// its place. When the remote no longer has it, or it was renamed there, the
// link goes.
func TestUnlocked(t *testing.T) {
	ctx := context.Background()
	e, changes := lsetup(t)
	e.writeLink(t, e.id(t, "v.glink"))
	*changes = nil
	if err := e.m.Unlock(ctx, e.id(t, "v.glink")); err != nil {
		t.Fatal(err)
	}
	if n := e.node(t, "v"); n.Locked || !n.IsDir() || n.Listed || n.RemoteID != "V" || n.RemoteName != "" || e.exists(t, "v.glink") {
		t.Errorf("listed after all: %+v, link there: %v", n, e.exists(t, "v.glink"))
	}
	if c := *changes; len(c) != 2 || c[0].Path != "v.glink" || c[1].Path != "v" {
		t.Errorf("changes = %+v", c)
	}
	e.apply(t, "v", file("a.txt", 1, mt))

	for _, entries := range [][]store.Entry{
		{idDir("v", "OTHER"), idDir("d", "D")},
		{idDir("w", "V"), idDir("d", "D")},
		{idDir("d", "D")},
	} {
		e, _ := lsetup(t)
		id := e.id(t, "v.glink")
		e.writeLink(t, id)
		if entries[0].RemoteID == "V" {
			// The change feed says it was renamed: left to the listing.
			if moved, err := e.m.MoveRemote(ctx, id, store.RootID, "w", e.m.Gen()); moved || err != nil {
				t.Errorf("MoveRemote = %v, %v", moved, err)
			}
		}
		e.apply(t, "", entries...)
		if e.exists(t, "v.glink") {
			t.Errorf("%v: the link is still there", entries[0].Name)
		}
		if n := e.node(t, entries[0].Name); n.Locked || !n.IsDir() {
			t.Errorf("%+v", n)
		}
		if tr := e.trash(t); len(tr) != 0 {
			t.Errorf("%v: trash: %v", entries[0].Name, tr)
		}
	}
}

// Nothing done here reaches the folder on the remote: not to its link, and
// not under its real name, which can't be seen here.
func TestLockedRefusesChanges(t *testing.T) {
	ctx := context.Background()
	e, _ := lsetup(t)
	v, root := e.id(t, "v.glink"), store.RootID
	e.writeLink(t, v)
	e.apply(t, "d", file("f.txt", 1, mt))
	refused := func(what string, err error, want syscall.Errno) {
		t.Helper()
		if !errors.Is(err, want) {
			t.Errorf("%s: %v, want %v", what, err, want)
		}
	}
	refused("delete", e.m.Unlink(ctx, root, "v.glink"), syscall.EPERM)
	refused("rename", e.m.Rename(ctx, root, "v.glink", root, "w.glink", false), syscall.EPERM)
	refused("move", e.m.Rename(ctx, root, "v.glink", e.id(t, "d"), "v.glink", false), syscall.EPERM)
	refused("rename to an ignored name", e.m.Rename(ctx, root, "v.glink", root, "v.glink~", false), syscall.EPERM)
	refused("replace", e.m.Rename(ctx, e.id(t, "d"), "f.txt", root, "v.glink", false), syscall.EPERM)
	refused("write", e.m.MarkDirty(ctx, v), syscall.EACCES)
	refused("truncate", e.m.Truncate(ctx, v, 0), syscall.EACCES)
	refused("chmod", e.m.Chmod(ctx, v, 0o777), syscall.EPERM)
	for _, name := range []string{"v", "V"} {
		_, _, err := e.m.Create(ctx, root, name, 0o644, 0)
		refused("create "+name, err, syscall.EEXIST)
		_, err = e.m.Mkdir(ctx, root, name, 0o755)
		refused("mkdir "+name, err, syscall.EEXIST)
		refused("rename a folder to "+name, e.m.Rename(ctx, root, "d", root, name, false), syscall.EEXIST)
		refused("move a file to "+name, e.m.Rename(ctx, e.id(t, "d"), "f.txt", root, name, false), syscall.EEXIST)
	}
	if n, err := e.db.OutboxLen(ctx); err != nil || n != 0 {
		t.Errorf("%d ops queued, %v", n, err)
	}
	// The name is free elsewhere, and other names are here.
	if _, err := e.m.Mkdir(ctx, e.id(t, "d"), "v", 0o755); err != nil {
		t.Errorf("mkdir d/v: %v", err)
	}
	if _, err := e.m.Mkdir(ctx, root, "vv", 0o755); err != nil {
		t.Errorf("mkdir vv: %v", err)
	}
	// On a remote that minds case, V is another name; v is still taken.
	e.m.Traits = nil
	if _, err := e.m.Mkdir(ctx, root, "V", 0o755); err != nil {
		t.Errorf("mkdir V where case matters: %v", err)
	}
	_, err := e.m.Mkdir(ctx, root, "v", 0o755)
	refused("mkdir v where case matters", err, syscall.EEXIST)
}

// Its link's name may be taken.
func TestLockedLinkName(t *testing.T) {
	e, _, _ := rsetup(t)
	e.m.LockedBy = func(string, error) bool { return true }
	e.apply(t, "", idDir("v", "V"), file("V.glink", 3, mt))
	if ok, err := e.m.ListRefused(context.Background(), e.id(t, "v"), errLocked); err != nil || !ok {
		t.Fatalf("ListRefused = %v, %v", ok, err)
	}
	e.isLink(t, "v (2).glink", "v")
	e.apply(t, "", idDir("v", "V"), file("V.glink", 3, mt))
	e.isLink(t, "v (2).glink", "v")
	if n := e.node(t, "V.glink"); n.Locked || n.Link != nil {
		t.Errorf("the file with the name: %+v", n)
	}
}

// What was made under the folder's name while the daemon was down gets a
// name of its own: under its own, it would be uploaded into the folder.
func TestAdoptedOverLocked(t *testing.T) {
	ctx := context.Background()
	e, _ := lsetup(t)
	e.writeLink(t, e.id(t, "v.glink"))
	os.Mkdir(filepath.Join(e.root, "V"), 0o755)
	os.WriteFile(filepath.Join(e.root, "V", "mine.txt"), []byte("x"), 0o644)
	if err := e.m.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	e.isLink(t, "v.glink", "v")
	if !e.exists(t, "V (2)/mine.txt") || e.read("V (2)/mine.txt") != "x" {
		t.Errorf("V (2)/mine.txt isn't there")
	}
	if ops := e.ops(t); ops != "mkdir V (2), upload V (2)/mine.txt" {
		t.Errorf("queued: %s", ops)
	}

	// An empty one is of no use to anyone; a changed or deleted link comes
	// back.
	e, _ = lsetup(t)
	e.writeLink(t, e.id(t, "v.glink"))
	os.Mkdir(filepath.Join(e.root, "v"), 0o755)
	os.Remove(filepath.Join(e.root, "v.glink"))
	if err := e.m.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	e.isLink(t, "v.glink", "v")
	if ops := e.ops(t); ops != "" {
		t.Errorf("queued: %s", ops)
	}
}

// A folder that has something in the local directory that isn't in the DB
// stays one, so nothing is lost.
func TestLockKeepsLocalFiles(t *testing.T) {
	e, _, _ := rsetup(t)
	e.m.LockedBy = func(string, error) bool { return true }
	e.apply(t, "", idDir("v", "V"))
	os.WriteFile(filepath.Join(e.root, "v", "mine.txt"), []byte("x"), 0o644)
	if ok, err := e.m.ListRefused(context.Background(), e.id(t, "v"), errLocked); err != nil || ok {
		t.Errorf("ListRefused = %v, %v; want it left alone", ok, err)
	}
	if e.read("v/mine.txt") != "x" {
		t.Error("the file is gone")
	}
}

// A locked folder counts as applied, although it is never listed: it must
// not keep its parent's ETag from being recorded (#162).
func TestApplyRemoteLockedIsComplete(t *testing.T) {
	e, _ := lsetup(t)
	seen, d := idDir("v", "V"), idDir("d", "D")
	if !e.apply(t, "", seen, d) {
		t.Error("incomplete before the link is written")
	}
	id := e.node(t, "v.glink").ID
	e.writeLink(t, id)
	if !e.apply(t, "", seen, d) {
		t.Error("incomplete once the link is written")
	}
	// Something changed in it, so the link is written again with the new
	// time. That holds up its parent for one more listing, no longer.
	seen.MTime = mt.Add(1e10)
	if e.apply(t, "", seen, d) {
		t.Error("complete before the link has the new time")
	}
	e.isLink(t, "v.glink", "v")
	e.writeLink(t, id)
	if !e.apply(t, "", seen, d) {
		t.Error("incomplete after a change in the folder")
	}
}
