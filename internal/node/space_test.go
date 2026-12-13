package node

import (
	"context"
	"errors"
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

// UsageOf adds up a folder and each of its children: what is local, what
// of that is pinned, and what Free would release (issue #129).
func TestUsageOf(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.db.ApplyListing(ctx, store.RootID, []store.Entry{
		{Name: "a.txt", Kind: store.KindFile, Size: 5, MTime: mt},
		{Name: "c", Kind: store.KindDir, MTime: mt},
		{Name: "d", Kind: store.KindDir, MTime: mt},
		{Name: "f", Kind: store.KindDir, MTime: mt},
	})
	e.db.ApplyListing(ctx, e.id(t, "c"), []store.Entry{{Name: "big.bin", Kind: store.KindFile, Size: 100, MTime: mt}})
	e.db.ApplyListing(ctx, e.id(t, "d/e"), []store.Entry{{Name: "z.txt", Kind: store.KindFile, Size: 2, MTime: mt}})
	e.db.ApplyListing(ctx, e.id(t, "f"), []store.Entry{{Name: "g.txt", Kind: store.KindFile, Size: 4, MTime: mt}})
	if err := e.m.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	ig, _ := NewIgnore(nil)
	e.m.SetWriteOptions(WriteOptions{Debounce: time.Second, MaxDirtyAge: time.Minute, Ignore: ig})

	e.hydrate(t, "a.txt", "hello")
	e.hydrate(t, "d/b.txt", "bee")
	e.hydrate(t, "d/e/z.txt", "zz")
	e.hydrate(t, "f/g.txt", "gggg")
	e.create(t, e.id(t, "d"), "x.txt", "new")      // never uploaded
	e.create(t, e.id(t, "d/e"), ".y.swp", "swap!") // local-only
	if err := e.m.Rename(ctx, e.id(t, "f"), "g.txt", e.id(t, "f"), "h.txt", false); err != nil {
		t.Fatal(err) // a move waiting in the outbox
	}
	e.pin(t, "d", true)
	e.pin(t, "d/e", false)      // an unpin inside a pinned folder
	e.pin(t, "c/big.bin", true) // pinned, not downloaded yet
	if n := e.node(t, "d/e/.y.swp"); !n.LocalOnly {
		t.Fatal(".y.swp isn't local-only")
	}

	// Last uses: what the DB has, then a use not written yet.
	if err := e.m.FlushAccessTimes(ctx); err != nil {
		t.Fatal(err)
	}
	at := func(s int64) time.Time { return time.Unix(1700000000+s, 0) }
	sec := func(s int64) int64 { return at(s).Unix() }
	e.db.SetAccessTimes(ctx, map[int64]time.Time{
		e.id(t, "a.txt"): at(1), e.id(t, "d/b.txt"): at(10), e.id(t, "d/x.txt"): at(11),
		e.id(t, "d/e/z.txt"): at(15), e.id(t, "d/e/.y.swp"): at(12), e.id(t, "f/h.txt"): at(3),
		e.id(t, "c/big.bin"): at(99), // a stub: no use counts
	})
	type row struct {
		name                                                      string
		dir                                                       bool
		size, local, pinned, freeable, missing, files, localFiles int64
		access                                                    int64 // Unix seconds, 0: none
	}
	conv := func(u store.UsageEntry) row {
		var access int64
		if !u.LastAccess.IsZero() {
			access = u.LastAccess.Unix()
		}
		return row{u.Name, u.Dir, u.Size, u.Local, u.Pinned, u.Freeable, u.PinnedMissing, u.Files, u.LocalFiles, access}
	}
	check := func(what string, got store.UsageEntry, want row) {
		t.Helper()
		if g := conv(got); g != want {
			t.Errorf("%s:\n got %+v\nwant %+v", what, g, want)
		}
	}

	self, kids, err := e.m.UsageOf(ctx, store.RootID, false)
	if err != nil {
		t.Fatal(err)
	}
	check("root", self, row{"", true, 122, 22, 6, 7, 100, 7, 6, sec(15)})
	if len(kids) != 4 {
		t.Fatalf("children %+v", kids)
	}
	// Most local bytes first.
	check("d", kids[0], row{"d", true, 13, 13, 6, 2, 0, 4, 4, sec(15)})
	check("a.txt", kids[1], row{"a.txt", false, 5, 5, 0, 5, 0, 1, 1, sec(1)})
	check("f", kids[2], row{"f", true, 4, 4, 0, 0, 0, 1, 1, sec(3)})
	check("c", kids[3], row{"c", true, 100, 0, 0, 0, 100, 1, 0, 0})

	// Children with nothing local left out; the totals stay whole.
	self2, kids, err := e.m.UsageOf(ctx, store.RootID, true)
	if err != nil {
		t.Fatal(err)
	}
	if conv(self2) != conv(self) || len(kids) != 3 || kids[2].Name != "f" {
		t.Errorf("local only: %+v %+v", self2, kids)
	}

	// A folder below the root: its pin comes from above.
	self, kids, err = e.m.UsageOf(ctx, e.id(t, "d"), false)
	if err != nil {
		t.Fatal(err)
	}
	check("d itself", self, row{"d", true, 13, 13, 6, 2, 0, 4, 4, sec(15)})
	if len(kids) != 3 {
		t.Fatalf("children of d %+v", kids)
	}
	check("d/e", kids[0], row{"e", true, 7, 7, 0, 2, 0, 2, 2, sec(15)})
	check("d/b.txt", kids[1], row{"b.txt", false, 3, 3, 3, 0, 0, 1, 1, sec(10)})
	check("d/x.txt", kids[2], row{"x.txt", false, 3, 3, 3, 0, 0, 1, 1, sec(11)})

	// A file, and a use not written to the DB yet.
	e.m.Opened(e.id(t, "a.txt"))
	e.m.Closed(e.id(t, "a.txt"))
	self, kids, err = e.m.UsageOf(ctx, e.id(t, "a.txt"), false)
	if err != nil || len(kids) != 0 {
		t.Fatalf("a.txt: %v %+v", err, kids)
	}
	if time.Since(self.LastAccess) > time.Minute {
		t.Errorf("a.txt last used %v: the unwritten use is missing", self.LastAccess)
	}
	self.LastAccess = time.Time{}
	check("a.txt itself", self, row{"a.txt", false, 5, 5, 0, 5, 0, 1, 1, 0})
	if self, _, _ = e.m.UsageOf(ctx, store.RootID, false); time.Since(self.LastAccess) > time.Minute {
		t.Errorf("root last used %v", self.LastAccess)
	}

	if _, _, err := e.m.UsageOf(ctx, 9999, false); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("no such node: %v", err)
	}

	// Free releases what freeable said.
	res, err := e.m.Free(ctx, store.RootID, false)
	if err != nil || res.Bytes != 7 {
		t.Errorf("free: %+v %v", res, err)
	}
}

// A use stays visible while FlushAccessTimes writes it: taken out of
// touched, not yet in the DB.
func TestUsageOfDuringFlush(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.db.ApplyListing(ctx, store.RootID, []store.Entry{{Name: "a.txt", Kind: store.KindFile, Size: 5, MTime: mt}})
	e.hydrate(t, "a.txt", "hello")
	id := e.id(t, "a.txt")
	used := time.Now().Add(time.Hour).Truncate(time.Second) // after hydrate's own use
	e.m.amu.Lock()
	e.m.flushing = map[int64]time.Time{id: used}
	e.m.amu.Unlock()

	self, _, err := e.m.UsageOf(ctx, store.RootID, false)
	if err != nil || !self.LastAccess.Equal(used) {
		t.Errorf("last use %v, %v; want %v", self.LastAccess, err, used)
	}
	if _, since := e.m.use(id, used.Add(-time.Second)); !since {
		t.Error("the size limit misses the use being flushed")
	}
}
