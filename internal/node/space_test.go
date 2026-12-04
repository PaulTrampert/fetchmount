package node

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"github.com/PaulTrampert/fetchmount/internal/store"
)

func (e *env) pinned(t *testing.T, p string) bool {
	t.Helper()
	v, err := e.db.Pinned(context.Background(), e.id(t, p))
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func (e *env) pin(t *testing.T, p string, on bool) {
	t.Helper()
	if err := e.m.Pin(context.Background(), e.id(t, p), on); err != nil {
		t.Fatal(err)
	}
}

// Pinning is inherited from the nearest marked ancestor, and marks are
// kept minimal (PLAN.md §8.8).
func TestPinInheritance(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.m.Recover(ctx)
	if e.pinned(t, "a.txt") || e.pinned(t, "d/b.txt") {
		t.Fatal("pinned from the start")
	}
	var changed []string
	e.m.OnChange = func(c Change) { changed = append(changed, c.Path) }
	spaced := 0
	e.m.OnSpace = func() { spaced++ }

	e.pin(t, "d", true)
	if !e.pinned(t, "d") || !e.pinned(t, "d/b.txt") || !e.pinned(t, "d/e") || e.pinned(t, "a.txt") {
		t.Error("pinning d didn't pin what's in it (only)")
	}
	sort.Strings(changed)
	// b.txt is a stub: its status doesn't change.
	if got := filepath.Join(changed...); got != "d/d/e" {
		t.Errorf("status changes for %v", changed)
	}
	if spaced != 1 {
		t.Errorf("OnSpace called %d times", spaced)
	}
	stubs, _ := e.db.PinnedStubs(ctx, 0)
	if len(stubs) != 1 || stubs[0].Name != "b.txt" {
		t.Errorf("pinned stubs %v", stubs)
	}

	// Unpinning inside a pinned folder marks just that file.
	e.pin(t, "d/b.txt", false)
	if e.pinned(t, "d/b.txt") || !e.pinned(t, "d/e") {
		t.Error("unpinning d/b.txt")
	}
	if n := e.node(t, "d/b.txt"); n.Pin != store.PinUnpinned {
		t.Errorf("mark %v", n.Pin)
	}
	// Pinning it again only removes its mark: it follows d.
	e.pin(t, "d/b.txt", true)
	if !e.pinned(t, "d/b.txt") {
		t.Error("pinning d/b.txt again")
	}
	if has, _ := e.db.HasPinsBelow(ctx, e.id(t, "d")); has {
		t.Error("a redundant pin mark below d")
	}
	// Unpinning d unpins everything in it; a pin set below survives
	// only until its folder is pinned or unpinned as a whole.
	e.pin(t, "d/e", true) // redundant: no mark
	e.pin(t, "d", false)
	if e.pinned(t, "d/b.txt") || e.pinned(t, "d/e") {
		t.Error("unpinning d left things pinned")
	}
	e.pin(t, "d/b.txt", true)
	if !e.pinned(t, "d/b.txt") || e.pinned(t, "d") {
		t.Error("pinning a file in an unpinned folder")
	}
	e.pin(t, "d", false)
	if e.pinned(t, "d/b.txt") {
		t.Error("unpinning d didn't clear the pin below it")
	}
	// The root can be pinned too.
	e.pin(t, "d", true)
	if err := e.m.Pin(ctx, store.RootID, true); err != nil {
		t.Fatal(err)
	}
	if !e.pinned(t, "a.txt") || !e.pinned(t, "d/b.txt") {
		t.Error("pinning the root")
	}
}

func TestFree(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.m.Recover(ctx)
	e.hydrate(t, "a.txt", "hello")
	e.hydrate(t, "d/b.txt", "bee")
	x := e.create(t, e.id(t, "d"), "x.txt", "new") // never uploaded
	e.m.CloseWriter(ctx, x, true)
	var contentChanged []string
	e.m.OnChange = func(c Change) {
		if c.Content {
			contentChanged = append(contentChanged, c.Path)
		}
	}

	// An open file is kept; so is one not uploaded yet.
	e.m.Opened(e.id(t, "a.txt"))
	res, err := e.m.Free(ctx, store.RootID, false)
	if err != nil {
		t.Fatal(err)
	}
	kept := map[string]string{}
	for _, k := range res.Kept {
		kept[k.Path] = k.Reason
	}
	if res.Files != 1 || res.Bytes != 3 || kept["a.txt"] != KeptOpen || kept["d/x.txt"] != KeptChanged || len(kept) != 2 {
		t.Errorf("free: %+v", res)
	}
	if e.state(t, "d/b.txt") != store.StateStub || !e.isStub("d/b.txt") {
		t.Error("d/b.txt not freed")
	}
	if len(contentChanged) != 1 || contentChanged[0] != "d/b.txt" {
		t.Errorf("content changes %v", contentChanged)
	}
	if n := e.node(t, "d/b.txt"); n.Size != 3 || n.Remote.Size != 3 {
		t.Errorf("stub size %+v", n)
	}
	if v, _ := e.db.GetMeta(ctx, metaJournal); v != "" {
		t.Errorf("journal not cleared: %q", v)
	}
	e.m.Closed(e.id(t, "a.txt"))

	// A pinned file is kept, unless unpin.
	e.pin(t, "a.txt", true)
	res, err = e.m.Free(ctx, e.id(t, "a.txt"), false)
	if err != nil || res.Files != 0 || len(res.Kept) != 1 || res.Kept[0].Reason != KeptPinned {
		t.Errorf("free pinned: %+v %v", res, err)
	}
	res, err = e.m.Free(ctx, e.id(t, "a.txt"), true)
	if err != nil || res.Files != 1 || e.pinned(t, "a.txt") || e.state(t, "a.txt") != store.StateStub {
		t.Errorf("free --unpin: %+v %v", res, err)
	}

	// Freeing a file in a pinned folder (from a menu: unpin) unpins just
	// that file.
	e.hydrate(t, "a.txt", "hello")
	e.hydrate(t, "d/b.txt", "bee")
	e.pin(t, "d", true)
	if _, err := e.m.Free(ctx, e.id(t, "d/b.txt"), true); err != nil {
		t.Fatal(err)
	}
	if e.pinned(t, "d/b.txt") || !e.pinned(t, "d") || e.state(t, "d/b.txt") != store.StateStub {
		t.Error("freeing a file in a pinned folder")
	}
	// Freeing an unpinned folder that holds a pinned file, with unpin.
	e.pin(t, "d", false)
	e.hydrate(t, "d/b.txt", "bee")
	e.pin(t, "d/b.txt", true)
	if res, _ := e.m.Free(ctx, e.id(t, "d"), true); res.Files != 1 || e.pinned(t, "d/b.txt") {
		t.Errorf("free folder with a pinned file: %+v", res)
	}
}

// A crash after a free is committed but before the stub replaces the
// content is finished by the journal replay, not taken for an edit.
func TestFreeJournalReplay(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.m.Recover(ctx)
	e.hydrate(t, "a.txt", "hello")
	id := e.id(t, "a.txt")
	err := e.db.Update(ctx, func(tx *store.Tx) error {
		if err := tx.MakeStub(id, store.Version{Size: 5, MTime: mt}); err != nil {
			return err
		}
		return tx.SetMeta(metaJournal, `{"op":"stub","from":"a.txt"}`)
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.m.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	if !e.isStub("a.txt") || e.state(t, "a.txt") != store.StateStub {
		t.Error("replay didn't make a stub")
	}
	if ops := e.ops(t); ops != "" {
		t.Errorf("queued %s", ops)
	}
}

func TestEvictAndAccessTimes(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.m.Recover(ctx)
	e.hydrate(t, "a.txt", "hello")
	e.hydrate(t, "d/b.txt", "bee")
	a, b := e.id(t, "a.txt"), e.id(t, "d/b.txt")
	// Just downloaded counts as used.
	if n := e.node(t, "a.txt"); time.Since(n.LastAccess) > time.Minute {
		t.Errorf("last access %v", n.LastAccess)
	}
	future := time.Now().Add(time.Hour)
	cands, _ := e.db.Evictable(ctx, future, 10)
	if len(cands) != 2 {
		t.Fatalf("evictable %v", cands)
	}
	// Opened (not yet written to the DB): too recent for the size limit.
	e.m.Opened(a)
	e.m.Closed(a)
	cutoff := time.Now().Add(-time.Second)
	if ok, _, err := e.m.Evict(ctx, a, cutoff); ok || err != nil {
		t.Errorf("evicted a recently used file (%v)", err)
	}
	// Written in a batch, a's time orders it after b.
	if err := e.m.FlushAccessTimes(ctx); err != nil {
		t.Fatal(err)
	}
	cands, _ = e.db.Evictable(ctx, future, 10)
	if len(cands) != 2 || cands[0].ID != b {
		t.Errorf("LRU order %v", cands)
	}
	// Pinned files are never candidates.
	e.pin(t, "d", true)
	cands, _ = e.db.Evictable(ctx, future, 10)
	if len(cands) != 1 || cands[0].ID != a {
		t.Errorf("evictable with d pinned: %v", cands)
	}
	if ok, size, err := e.m.Evict(ctx, b, time.Time{}.Add(1)); ok || err != nil || size != 0 {
		t.Errorf("evicted a pinned file: %v %v", ok, err)
	}
	// The DB says a was used within the last hour.
	if ok, size, err := e.m.Evict(ctx, a, time.Now().Add(-time.Hour)); ok || err != nil {
		t.Errorf("evicted a file used since the cutoff: %v %d %v", ok, size, err)
	}
	u, _ := e.db.Usage(ctx)
	if u.Local != 8 || u.Pinned != 3 || u.PinnedMissing != 0 {
		t.Errorf("usage %+v", u)
	}
	// With the in-memory times written and old enough, a goes.
	e.m.FlushAccessTimes(ctx)
	if ok, size, err := e.m.Evict(ctx, a, time.Now().Add(time.Second)); !ok || size != 5 || err != nil {
		t.Errorf("evict: %v %d %v", ok, size, err)
	}
	if b, _ := os.ReadFile(filepath.Join(e.root, "a.txt")); len(b) != 0 {
		t.Error("evicted content still there")
	}
}
