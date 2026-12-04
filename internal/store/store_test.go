package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func openTest(t *testing.T) *DB {
	t.Helper()
	d, err := Open(filepath.Join(t.TempDir(), "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	if err := d.EnsureRoot(context.Background(), time.Unix(100, 0)); err != nil {
		t.Fatal(err)
	}
	return d
}

func TestListingAndLookup(t *testing.T) {
	ctx := context.Background()
	d := openTest(t)
	mt := time.Unix(1700000000, 123)

	if err := d.ApplyListing(ctx, RootID, []Entry{
		{Name: "docs", Kind: KindDir, MTime: mt},
		{Name: "a.txt", Kind: KindFile, Size: 5, MTime: mt, RemoteID: "id-a", Hash: "md5:x"},
	}); err != nil {
		t.Fatal(err)
	}
	root, err := d.Get(ctx, RootID)
	if err != nil || !root.Listed || !root.IsDir() {
		t.Fatalf("root = %+v, %v", root, err)
	}
	a, err := d.Lookup(ctx, RootID, "a.txt")
	if err != nil {
		t.Fatal(err)
	}
	if a.State != StateStub || a.Size != 5 || !a.MTime.Equal(mt) || a.Mode != DefaultFileMode ||
		a.RemoteID != "id-a" || a.Remote.Hash != "md5:x" || a.Remote.Size != 5 {
		t.Errorf("a = %+v", a)
	}
	docs, _ := d.Lookup(ctx, RootID, "docs")
	if docs.Listed || docs.Mode != DefaultDirMode {
		t.Errorf("docs = %+v", docs)
	}
	if _, err := d.Lookup(ctx, RootID, "nope"); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing lookup err = %v", err)
	}

	un, _ := d.UnlistedDirs(ctx)
	if len(un) != 1 || un[0] != docs.ID {
		t.Errorf("unlisted = %v", un)
	}
	if err := d.ApplyListing(ctx, docs.ID, []Entry{{Name: "b.txt", Kind: KindFile, Size: 3}}); err != nil {
		t.Fatal(err)
	}
	if un, _ := d.UnlistedDirs(ctx); len(un) != 0 {
		t.Errorf("unlisted after = %v", un)
	}
	kids, _ := d.Children(ctx, RootID)
	if len(kids) != 2 || kids[0].Name != "a.txt" || kids[1].Name != "docs" {
		t.Errorf("children = %v", kids)
	}
	if err := d.ApplyListing(ctx, a.ID, nil); err == nil {
		t.Error("ApplyListing on a file succeeded")
	}
}

func TestRemotePath(t *testing.T) {
	ctx := context.Background()
	d := openTest(t)
	d.ApplyListing(ctx, RootID, []Entry{{Name: "x", Kind: KindDir}})
	x, _ := d.Lookup(ctx, RootID, "x")
	d.ApplyListing(ctx, x.ID, []Entry{{Name: "y", Kind: KindDir}})
	y, _ := d.Lookup(ctx, x.ID, "y")
	d.ApplyListing(ctx, y.ID, []Entry{{Name: "z z.txt", Kind: KindFile}})
	z, _ := d.Lookup(ctx, y.ID, "z z.txt")

	for id, want := range map[int64]string{RootID: "", x.ID: "x", z.ID: "x/y/z z.txt"} {
		got, err := d.RemotePath(ctx, id)
		if err != nil || got != want {
			t.Errorf("RemotePath(%d) = %q, %v; want %q", id, got, err, want)
		}
	}
	if _, err := d.RemotePath(ctx, 9999); !errors.Is(err, ErrNotFound) {
		t.Errorf("RemotePath(missing) err = %v", err)
	}
}

func TestRelistKeepsStateAndIDs(t *testing.T) {
	ctx := context.Background()
	d := openTest(t)
	t1, t2 := time.Unix(1, 0), time.Unix(2, 0)
	d.ApplyListing(ctx, RootID, []Entry{{Name: "f", Kind: KindFile, Size: 1, MTime: t1}, {Name: "s", Kind: KindFile, Size: 1, MTime: t1}})
	f, _ := d.Lookup(ctx, RootID, "f")
	if err := d.MarkHydrated(ctx, f.ID, Version{Size: 1, MTime: t1, Hash: "h"}); err != nil {
		t.Fatal(err)
	}
	d.ApplyListing(ctx, RootID, []Entry{{Name: "f", Kind: KindFile, Size: 9, MTime: t2}, {Name: "s", Kind: KindFile, Size: 9, MTime: t2}})

	f2, _ := d.Lookup(ctx, RootID, "f")
	if f2.ID != f.ID || f2.State != StateClean || f2.Size != 1 || !f2.MTime.Equal(t1) ||
		f2.Base.Hash != "h" || f2.Remote.Size != 9 {
		t.Errorf("hydrated file after relist = %+v", f2)
	}
	s, _ := d.Lookup(ctx, RootID, "s")
	if s.State != StateStub || s.Size != 9 || !s.MTime.Equal(t2) {
		t.Errorf("stub after relist = %+v", s)
	}
	ids, _ := d.FilesInState(ctx, StateClean)
	if len(ids) != 1 || ids[0] != f.ID {
		t.Errorf("clean = %v", ids)
	}
	if err := d.MarkStub(ctx, f.ID); err != nil {
		t.Fatal(err)
	}
	st, _ := d.Stats(ctx)
	if st.Files != 2 || st.Dirs != 1 || st.Stubs != 2 || st.Hydrated != 0 || st.TotalSize != 10 {
		t.Errorf("stats = %+v", st)
	}
}

func TestMetaAndReopen(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "meta.db")
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := d.GetMeta(ctx, "k"); v != "" {
		t.Errorf("missing meta = %q", v)
	}
	d.SetMeta(ctx, "k", "1")
	d.SetMeta(ctx, "k", "2")
	d.Close()

	d, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if v, _ := d.GetMeta(ctx, "k"); v != "2" {
		t.Errorf("meta after reopen = %q", v)
	}
}

func TestMarkHydratedMissing(t *testing.T) {
	d := openTest(t)
	if err := d.MarkHydrated(context.Background(), 42, Version{}); !errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v", err)
	}
}

func TestLookupPath(t *testing.T) {
	ctx := context.Background()
	d := openTest(t)
	d.ApplyListing(ctx, RootID, []Entry{{Name: "docs", Kind: KindDir}})
	docs, _ := d.Lookup(ctx, RootID, "docs")
	d.ApplyListing(ctx, docs.ID, []Entry{{Name: "a b.txt", Kind: KindFile}})
	for p, want := range map[string]string{"": "", "docs": "docs", "docs/a b.txt": "a b.txt", "docs/": "docs", "./docs//a b.txt": "a b.txt"} {
		n, err := d.LookupPath(ctx, p)
		if err != nil || n.Name != want {
			t.Errorf("LookupPath(%q) = %v, %v", p, n, err)
		}
	}
	if _, err := d.LookupPath(ctx, "docs/nope"); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing: %v", err)
	}
}

func TestByRemoteID(t *testing.T) {
	ctx := context.Background()
	d := openTest(t)
	if err := d.ApplyListing(ctx, RootID, []Entry{
		{Name: "a", Kind: KindFile, RemoteID: "X"},
		{Name: "b", Kind: KindDir, RemoteID: "Y"},
		{Name: "c", Kind: KindFile},
	}); err != nil {
		t.Fatal(err)
	}
	got, err := d.ByRemoteID(ctx, "X")
	if err != nil || len(got) != 1 || got[0].Name != "a" {
		t.Fatalf("ByRemoteID(X) = %v, %v", got, err)
	}
	if got, err := d.ByRemoteID(ctx, ""); err != nil || len(got) != 0 {
		t.Fatalf("ByRemoteID(\"\") = %v, %v", got, err)
	}
	if err := d.SetRemoteID(ctx, RootID, "R"); err != nil {
		t.Fatal(err)
	}
	if got, err := d.ByRemoteID(ctx, "R"); err != nil || len(got) != 1 || got[0].ID != RootID {
		t.Fatalf("ByRemoteID(R) = %v, %v", got, err)
	}
}
