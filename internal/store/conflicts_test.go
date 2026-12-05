package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestVersionSame(t *testing.T) {
	t0 := time.Unix(1700000000, 0)
	for _, tc := range []struct {
		name string
		a, b Version
		want bool
	}{
		{"same hash", Version{Hash: "md5:aa", Size: 1, MTime: t0}, Version{Hash: "md5:aa", Size: 2, MTime: t0.Add(time.Hour)}, true},
		{"different hash", Version{Hash: "md5:aa", Size: 1, MTime: t0}, Version{Hash: "md5:bb", Size: 1, MTime: t0}, false},
		{"hash types differ: size+mtime", Version{Hash: "md5:aa", Size: 1, MTime: t0}, Version{Hash: "sha1:bb", Size: 1, MTime: t0}, true},
		{"one hash missing: size+mtime", Version{Hash: "md5:aa", Size: 1, MTime: t0}, Version{Size: 1, MTime: t0.Add(500 * time.Millisecond)}, true},
		{"size differs", Version{Size: 1, MTime: t0}, Version{Size: 2, MTime: t0}, false},
		{"mtime within precision", Version{Size: 1, MTime: t0.Add(999 * time.Millisecond)}, Version{Size: 1, MTime: t0}, true},
		{"mtime beyond precision", Version{Size: 1, MTime: t0.Add(2 * time.Second)}, Version{Size: 1, MTime: t0}, false},
		{"ETag ignored", Version{ETag: "x", Size: 1, MTime: t0}, Version{ETag: "y", Size: 1, MTime: t0}, true},
	} {
		if got := tc.a.Same(tc.b, time.Second); got != tc.want {
			t.Errorf("%s: Same = %v", tc.name, got)
		}
		if got := tc.b.Same(tc.a, time.Second); got != tc.want {
			t.Errorf("%s: not symmetric", tc.name)
		}
	}
	if !(Version{}).IsZero() || (Version{Size: 1}).IsZero() {
		t.Error("IsZero")
	}
}

func TestOpExpectAndTouched(t *testing.T) {
	ctx := context.Background()
	d := openTest(t)
	mt := time.Unix(1700000000, 42)
	enqueue(t, d, Op{Kind: OpDelete, Path: "a", Expect: &Version{Hash: "md5:x", Size: 0, MTime: mt}})
	enqueue(t, d, Op{Kind: OpDelete, Path: "b"})
	all, err := d.Outbox(ctx)
	if err != nil || len(all) != 2 {
		t.Fatal(all, err)
	}
	if e := all[0].Expect; e == nil || e.Hash != "md5:x" || e.Size != 0 || !e.MTime.Equal(mt) {
		t.Errorf("expect = %+v", e)
	}
	if all[1].Expect != nil {
		t.Errorf("no expectation stored as %+v", all[1].Expect)
	}
	if all[0].Touched {
		t.Error("new op touched")
	}
	d.TouchOp(ctx, all[0].ID)
	d.RetryOp(ctx, all[0].ID, 1, time.Now(), "boom")
	d.ResetRunning(ctx)
	if o, _ := d.NextOp(ctx); !o.Touched {
		t.Error("touched not kept across retry and restart")
	}
}

func TestTouching(t *testing.T) {
	d := openTest(t)
	enqueue(t, d, Op{Kind: OpMove, Path: "a/b", Path2: "c/d"})
	for p, want := range map[string]bool{
		"a": true, "a/b": true, "a/b/x": true, "c": true, "c/d/e": true,
		"a/bb": false, "c/x": false, "z": false,
	} {
		var got bool
		d.Update(context.Background(), func(tx *Tx) error {
			var err error
			got, err = tx.Touching(p)
			return err
		})
		if got != want {
			t.Errorf("Touching(%q) = %v", p, got)
		}
	}
}

func TestConflicts(t *testing.T) {
	ctx := context.Background()
	d := openTest(t)
	rv := Version{Hash: "md5:r", Size: 3, MTime: time.Unix(1700000000, 0)}
	var id1, id2 int64
	err := d.Update(ctx, func(tx *Tx) error {
		var err error
		if id1, err = tx.AddConflict(Conflict{Kind: ConflictBothChanged, NodeID: 7, CopyID: 8,
			Path: "a.txt", CopyPath: "a (conflict).txt", Remote: rv}); err != nil {
			return err
		}
		id2, err = tx.AddConflict(Conflict{Kind: ConflictLocalDeleted, Path: "b.txt"})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	c, err := d.GetConflict(ctx, id1)
	if err != nil || c.Kind != ConflictBothChanged || c.CopyPath != "a (conflict).txt" ||
		c.Remote.Hash != "md5:r" || !c.Remote.MTime.Equal(rv.MTime) || c.Created.IsZero() || !c.Resolved.IsZero() {
		t.Fatalf("got %+v, %v", c, err)
	}
	for _, id := range []int64{7, 8} {
		if in, _ := d.InConflict(ctx, id); !in {
			t.Errorf("node %d not in conflict", id)
		}
	}
	if in, _ := d.InConflict(ctx, 9); in {
		t.Error("node 9 in conflict")
	}

	if err := d.Update(ctx, func(tx *Tx) error { return tx.ResolveConflict(id2, KeepRemote) }); err != nil {
		t.Fatal(err)
	}
	err = d.Update(ctx, func(tx *Tx) error { return tx.ResolveConflict(99, KeepLocal) })
	if !errors.Is(err, ErrNotFound) {
		t.Errorf("resolving a missing conflict: %v", err)
	}
	open, _ := d.Conflicts(ctx, false)
	all, _ := d.Conflicts(ctx, true)
	if len(open) != 1 || open[0].ID != id1 || len(all) != 2 {
		t.Errorf("open %d, all %d", len(open), len(all))
	}
	if n, err := d.ConflictCount(ctx); n != 1 || err != nil {
		t.Errorf("ConflictCount = %d, %v", n, err)
	}

	// Deleting the copy settles it.
	d.Update(ctx, func(tx *Tx) error { return tx.ResolveConflictsOf(8) })
	if in, _ := d.InConflict(ctx, 7); in {
		t.Error("still in conflict after its copy went")
	}
	c, _ = d.GetConflict(ctx, id1)
	if c.Resolution != ResolvedGone {
		t.Errorf("resolution %q", c.Resolution)
	}
}
