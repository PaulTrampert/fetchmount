package daemon

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/PaulTrampert/fetchmount/internal/node"
	"github.com/PaulTrampert/fetchmount/internal/store"
)

// FolderMetadataChanged touches the store under the mount, once mounted;
// ResetFolderIcon does too, after the CLI cleared the GVfs icon.
func TestFolderMetadataChanged(t *testing.T) {
	ctx := context.Background()
	d := &desktop{log: quietLog()}
	if err := d.FolderMetadataChanged(ctx); err == nil {
		t.Error("touched before the mount")
	}
	touched, resets := 0, 0
	touch := func() error { touched++; return nil }
	reset := func() error { resets++; return nil }
	d.touchRoot.Store(&touch)
	d.resetIcon.Store(&reset)
	if err := d.FolderMetadataChanged(ctx); err != nil || touched != 1 {
		t.Errorf("FolderMetadataChanged: %v, touched %d times", err, touched)
	}
	if err := d.ResetFolderIcon(ctx); err != nil || resets != 1 || touched != 2 {
		t.Errorf("ResetFolderIcon: %v, reset %d, touched %d times", err, resets, touched)
	}
}

// Usage finds the node at a path in the mount and asks the manager.
func TestUsage(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(filepath.Join(t.TempDir(), "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mt := time.Unix(1700000000, 0)
	db.EnsureRoot(ctx, mt)
	db.ApplyListing(ctx, store.RootID, []store.Entry{{Name: "d", Kind: store.KindDir, MTime: mt}})
	dir, _ := db.Lookup(ctx, store.RootID, "d")
	db.ApplyListing(ctx, dir.ID, []store.Entry{{Name: "a.txt", Kind: store.KindFile, Size: 5, MTime: mt}})
	d := &desktop{log: quietLog(), db: db, nodes: node.New(db, nil, quietLog())}

	self, kids, err := d.Usage(ctx, "d", false)
	if err != nil || self.Name != "d" || self.Size != 5 || len(kids) != 1 || kids[0].Name != "a.txt" {
		t.Errorf("d: %+v %+v %v", self, kids, err)
	}
	if _, kids, err := d.Usage(ctx, "d", true); err != nil || len(kids) != 0 {
		t.Errorf("d, local only: %+v %v", kids, err)
	}
	if _, _, err := d.Usage(ctx, "d/nope", false); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("missing: %v", err)
	}
}
