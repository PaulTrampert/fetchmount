package daemon

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/PaulTrampert/fetchmount/internal/backing"
	"github.com/PaulTrampert/fetchmount/internal/conn"
	"github.com/PaulTrampert/fetchmount/internal/node"
	"github.com/PaulTrampert/fetchmount/internal/remote"
	"github.com/PaulTrampert/fetchmount/internal/remote/remotetest"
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

// badWeb is a remote whose service answers with an address that isn't a
// web page.
type badWeb struct{ *remotetest.Fake }

func (badWeb) WebURL(context.Context, string) (string, error) { return "file:///etc/passwd", nil }

// WebURL asks the remote for an item on it, by ID, ahead of background
// work; not for one that isn't on the remote, nor while offline, nor
// without a service that has a web view.
func TestWebURL(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(filepath.Join(t.TempDir(), "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	r := remotetest.New()
	r.Feed = true
	r.T.WebView = true
	r.AddFile("a.txt", "a")
	mt := time.Unix(1700000000, 0)
	db.EnsureRoot(ctx, mt)
	db.ApplyListing(ctx, store.RootID, []store.Entry{
		{Name: "a.txt", Kind: store.KindFile, Size: 1, MTime: mt, RemoteID: r.ID("a.txt")},
		{Name: "new.txt", Kind: store.KindFile, Size: 1, MTime: mt},
	})
	nodes := node.New(db, nil, quietLog())
	nodes.Traits = r.Traits
	var fg []bool
	r.Fault = func(ctx context.Context, op, p string) error {
		if op == remotetest.OpWebURL {
			fg = append(fg, remote.IsForeground(ctx))
		}
		return nil
	}
	mon := conn.New(conn.Options{Probe: func(context.Context) error { return nil }, Log: quietLog()})
	d := &desktop{log: quietLog(), db: db, nodes: nodes, mon: mon, r: remote.NewLimited(r, 1)}

	u, err := d.WebURL(ctx, "a.txt")
	if err != nil || u != remotetest.WebURLPrefix+r.ID("a.txt") {
		t.Errorf("a.txt: %q, %v", u, err)
	}
	if len(fg) != 1 || !fg[0] {
		t.Errorf("asked in the foreground: %v", fg)
	}
	if _, err := d.WebURL(ctx, "new.txt"); !errors.Is(err, node.ErrNotUploaded) {
		t.Errorf("not uploaded: %v", err)
	}
	if _, err := d.WebURL(ctx, "nope.txt"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("missing: %v", err)
	}
	d.r = badWeb{r}
	if u, err := d.WebURL(ctx, "a.txt"); err == nil {
		t.Errorf("not a web page: %q, no error", u)
	}
	r.T.WebView = false
	d.r = r
	if _, err := d.WebURL(ctx, "a.txt"); !errors.Is(err, node.ErrNoWebView) {
		t.Errorf("no web view: %v", err)
	}
}

// The address of a locked folder is asked for by path, since the service
// refuses its ID (#158).
func TestWebURLLocked(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(filepath.Join(t.TempDir(), "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	r := remotetest.New()
	r.T.WebView = true
	r.LockedErr = errors.New("opens only online")
	mt := time.Unix(1700000000, 0)
	db.EnsureRoot(ctx, mt)
	db.ApplyListing(ctx, store.RootID, []store.Entry{{Name: "Vault", Kind: store.KindDir, MTime: mt, RemoteID: "V"}})
	back, err := backing.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer back.Close()
	nodes := node.New(db, back, quietLog())
	nodes.Traits, nodes.LockedBy = r.Traits, r.Locked
	d := &desktop{log: quietLog(), db: db, nodes: nodes, r: remote.NewLimited(r, 1)}
	if u, err := d.WebURL(ctx, "Vault"); err == nil {
		t.Errorf("not locked yet: %q; its ID should have been asked for", u)
	}
	n, _ := db.LookupPath(ctx, "Vault")
	if ok, err := nodes.ListRefused(ctx, n.ID, r.LockedErr); !ok || err != nil {
		t.Fatalf("ListRefused = %v, %v", ok, err)
	}
	if u, err := d.WebURL(ctx, "Vault.glink"); err != nil || u != remotetest.LockedURLPrefix+"Vault" {
		t.Errorf("locked: %q, %v", u, err)
	}
	if st, _, err := d.Status(ctx, "Vault.glink"); err != nil || st != "locked" {
		t.Errorf("status %q, %v", st, err)
	}
	r.LockedErr = nil
	if _, err := d.WebURL(ctx, "Vault.glink"); !errors.Is(err, node.ErrNoWebView) {
		t.Errorf("a remote without locked folders: %v", err)
	}
}
