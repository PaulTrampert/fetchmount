package node

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/PaulTrampert/fetchmount/internal/store"
)

// The root's .directory is fetchmount's (issue #64): never adopted or
// uploaded, and a remote one is hidden. A .directory anywhere else is the
// user's and syncs.
func TestFolderIconIsLocalOnlyAtTheRoot(t *testing.T) {
	e := wsetup(t)
	ctx := context.Background()
	e.clearOps(t)
	os.WriteFile(filepath.Join(e.root, ".directory"), []byte("[Desktop Entry]\nIcon=folder-cloud\n"), 0o644)
	os.WriteFile(filepath.Join(e.root, "d", ".directory"), []byte("[Desktop Entry]\nIcon=folder-red\n"), 0o644)
	m2 := New(e.db, e.back, quiet)
	m2.SetWriteOptions(e.m.wo)
	if err := m2.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	if got := e.ops(t); got != "upload d/.directory" {
		t.Errorf("ops = %s, want only the subfolder's .directory", got)
	}
	if e.exists(t, ".directory") {
		t.Error("the root's .directory adopted")
	}

	// A remote .directory at the root isn't shown; one in a subfolder is.
	e.apply(t, "", file("a.txt", 5, mt), dir("d"), file(".directory", 10, mt))
	if e.exists(t, ".directory") {
		t.Error("the remote's root .directory listed")
	}
	e.apply(t, "d/e", file(".directory", 10, mt))
	if !e.exists(t, "d/e/.directory") {
		t.Error("a subfolder's remote .directory not listed")
	}
	// Moving a file onto the name at the root is refused.
	if _, err := e.m.MoveRemote(ctx, e.id(t, "a.txt"), store.RootID, ".directory", e.m.Gen()); err != nil {
		t.Fatal(err)
	}
	if !e.exists(t, "a.txt") {
		t.Error("a.txt moved onto the root's .directory")
	}
}

// A root .directory synced before the name was reserved is forgotten at
// the next start: the file stays, and nothing goes to the remote.
func TestRecoverForgetsSyncedFolderIcon(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	err := e.db.Update(ctx, func(tx *store.Tx) error {
		_, err := tx.Insert(store.NewNode{Parent: store.RootID, Name: ".directory", Kind: store.KindFile,
			State: store.StateClean, Mode: 0o644, MTime: mt})
		return err
	})
	if err != nil || !e.exists(t, ".directory") {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(e.root, ".directory"), []byte("[Desktop Entry]\nIcon=folder-red\n"), 0o644)
	if err := e.m.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	if e.exists(t, ".directory") {
		t.Error("still in the DB")
	}
	if b, err := os.ReadFile(filepath.Join(e.root, ".directory")); err != nil || len(b) == 0 {
		t.Errorf("the file was touched: %q %v", b, err)
	}
	all, _ := e.db.Outbox(ctx)
	for _, o := range all {
		if o.Path == ".directory" {
			t.Errorf("queued: %+v", o)
		}
	}
}
