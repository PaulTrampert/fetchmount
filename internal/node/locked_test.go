package node

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"

	"github.com/PaulTrampert/fetchmount/internal/store"
)

var errLocked = errors.New("opens only online")

// lsetup has a folder "v" that was refused and is locked, and records
// changes.
func lsetup(t *testing.T) (*env, *[]Change) {
	t.Helper()
	e, changes, _ := rsetup(t)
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

func (e *env) locked(t *testing.T, p string) (locked, listed bool) {
	t.Helper()
	n, err := e.db.Get(context.Background(), e.id(t, p))
	if err != nil {
		t.Fatal(err)
	}
	return n.Locked, n.Listed
}

func TestListRefusedLocks(t *testing.T) {
	ctx := context.Background()
	e, changes := lsetup(t)
	if l, listed := e.locked(t, "v"); !l || !listed {
		t.Errorf("locked %v, listed %v; want both", l, listed)
	}
	if len(*changes) != 1 || (*changes)[0].Path != "v" {
		t.Errorf("changes = %+v, want one of v", *changes)
	}
	if ids, err := e.db.UnlistedDirs(ctx); err != nil || slices.Contains(ids, e.id(t, "v")) {
		t.Errorf("directories to list: %v, %v; v is locked", ids, err)
	}
	// Refused again: still locked, nothing new to say.
	if ok, err := e.m.ListRefused(ctx, e.id(t, "v"), errLocked); err != nil || !ok || len(*changes) != 1 {
		t.Errorf("again: %v, %v, %d changes", ok, err, len(*changes))
	}
	// The next listing of its parent leaves it so.
	e.apply(t, "", idDir("v", "V"), idDir("d", "D"))
	if l, listed := e.locked(t, "v"); !l || !listed {
		t.Errorf("after a listing: locked %v, listed %v", l, listed)
	}
}

// A profile from before #158 already has the folder, never listed. Its
// database is migrated, the listings that show the folder again change
// nothing, and the first refusal locks it. It may also be stored without an
// ID, until a listing gives it one.
func TestListRefusedExistingProfile(t *testing.T) {
	ctx := context.Background()
	for _, stored := range []string{"V", ""} {
		e, _, _ := rsetup(t)
		e.apply(t, "", idDir("v", stored), idDir("d", "D"))

		file := filepath.Join(filepath.Dir(e.root), "meta.db")
		e.db.Close()
		old, err := sql.Open("sqlite", "file:"+file)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := old.Exec(`ALTER TABLE nodes DROP COLUMN locked; PRAGMA user_version = 6`); err != nil {
			t.Fatal(err)
		}
		old.Close()
		if e.db, err = store.Open(file); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { e.db.Close() })
		e.m = New(e.db, e.back, quiet)
		e.m.LockedBy = func(id string, err error) bool { return id == "V" && errors.Is(err, errLocked) }

		if l, listed := e.locked(t, "v"); l || listed {
			t.Errorf("stored as %q, migrated: locked %v, listed %v; want neither", stored, l, listed)
		}
		seen := idDir("v", "V")
		seen.ETag, seen.External = "e1", true // must not matter
		e.apply(t, "", seen, idDir("d", "D"))
		if ids, err := e.db.UnlistedDirs(ctx); err != nil || !slices.Contains(ids, e.id(t, "v")) {
			t.Errorf("stored as %q: directories to list: %v, %v; want v among them", stored, ids, err)
		}
		if ok, err := e.m.ListRefused(ctx, e.id(t, "v"), errLocked); err != nil || !ok {
			t.Errorf("stored as %q: ListRefused = %v, %v", stored, ok, err)
		}
		seen.ETag = "e2"
		e.apply(t, "", seen, idDir("d", "D"))
		if l, listed := e.locked(t, "v"); !l || !listed {
			t.Errorf("stored as %q, listed again: locked %v, listed %v; want both", stored, l, listed)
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

// What clears the mark: a listing that works, and another folder in its
// place.
func TestUnlocked(t *testing.T) {
	e, changes := lsetup(t)
	*changes = nil
	e.apply(t, "v", file("a.txt", 1, mt))
	if l, listed := e.locked(t, "v"); l || !listed {
		t.Errorf("listed after all: locked %v, listed %v", l, listed)
	}
	if len(*changes) == 0 || (*changes)[0].Path != "v" {
		t.Errorf("changes = %+v, want v's status first", *changes)
	}

	e, changes = lsetup(t)
	*changes = nil
	e.apply(t, "", idDir("v", "OTHER"), idDir("d", "D"))
	if l, listed := e.locked(t, "v"); l || listed {
		t.Errorf("another folder: locked %v, listed %v; want neither", l, listed)
	}
	if len(*changes) != 1 || (*changes)[0].Path != "v" {
		t.Errorf("changes = %+v, want one of v", *changes)
	}
}

// Nothing local reaches a locked folder: it looks empty, so removing or
// replacing it would seem harmless.
func TestLockedRefusesChanges(t *testing.T) {
	ctx := context.Background()
	e, _ := lsetup(t)
	v, root := e.id(t, "v"), store.RootID
	if _, _, err := e.m.Create(ctx, v, "a.txt", 0o644, 0); !errors.Is(err, syscall.EACCES) {
		t.Errorf("create: %v", err)
	}
	if _, err := e.m.Mkdir(ctx, v, "sub", 0o755); !errors.Is(err, syscall.EACCES) {
		t.Errorf("mkdir: %v", err)
	}
	if err := e.m.Rename(ctx, root, "d", v, "d", false); !errors.Is(err, syscall.EACCES) {
		t.Errorf("move into it: %v", err)
	}
	if err := e.m.Rmdir(ctx, root, "v"); !errors.Is(err, syscall.EPERM) {
		t.Errorf("rmdir: %v", err)
	}
	if err := e.m.Rename(ctx, root, "v", root, "w", false); !errors.Is(err, syscall.EPERM) {
		t.Errorf("rename: %v", err)
	}
	if err := e.m.Rename(ctx, root, "d", root, "v", false); !errors.Is(err, syscall.EPERM) {
		t.Errorf("replace: %v", err)
	}
	if err := e.m.Chmod(ctx, v, 0o777); !errors.Is(err, syscall.EPERM) {
		t.Errorf("chmod: %v", err)
	}
	if n, err := e.db.OutboxLen(ctx); err != nil || n != 0 {
		t.Errorf("%d ops queued, %v", n, err)
	}
}

// Files put in the folder while the daemon was down are shown, not hidden
// behind a folder that looks empty.
func TestAdoptedIntoLocked(t *testing.T) {
	e, _ := lsetup(t)
	if err := os.WriteFile(filepath.Join(e.root, "v", "mine.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := e.m.Recover(context.Background()); err != nil {
		t.Fatal(err)
	}
	if l, _ := e.locked(t, "v"); l || !e.exists(t, "v/mine.txt") {
		t.Errorf("locked %v, mine.txt shown %v", l, e.exists(t, "v/mine.txt"))
	}
}
