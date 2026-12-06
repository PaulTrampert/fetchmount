package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func ops(t *testing.T, d *DB) string {
	t.Helper()
	all, err := d.Outbox(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var s []string
	for _, o := range all {
		x := fmt.Sprintf("%s %s", o.Kind, o.Path)
		if o.Path2 != "" {
			x += "->" + o.Path2
		}
		s = append(s, x)
	}
	return strings.Join(s, ", ")
}

func enqueue(t *testing.T, d *DB, o Op) {
	t.Helper()
	if err := d.Update(context.Background(), func(tx *Tx) error { return tx.Enqueue(o) }); err != nil {
		t.Fatal(err)
	}
}

func TestEnqueueMerges(t *testing.T) {
	ctx := context.Background()
	d := openTest(t)
	now := time.Now()
	enqueue(t, d, Op{Kind: OpUpload, NodeID: 5, Path: "a", NotBefore: now})
	enqueue(t, d, Op{Kind: OpUpload, NodeID: 5, Path: "a", NotBefore: now.Add(time.Second)})
	if got := ops(t, d); got != "upload a" {
		t.Errorf("repeated upload: %s", got)
	}
	head, _ := d.NextOp(ctx)
	if !head.NotBefore.Equal(now.Add(time.Second)) {
		t.Errorf("debounce not extended: %v", head.NotBefore)
	}
	// Not folded once it is running, or when something else came after.
	d.ClaimOp(ctx, head)
	enqueue(t, d, Op{Kind: OpUpload, NodeID: 5, Path: "a"})
	enqueue(t, d, Op{Kind: OpMove, Path: "a", Path2: "b"})
	enqueue(t, d, Op{Kind: OpUpload, NodeID: 5, Path: "b"})
	if got := ops(t, d); got != "upload a, upload a, move a->b, upload b" {
		t.Errorf("got %s", got)
	}
}

// An edit of a file whose upload is failing is tried after its own
// debounce, not when the failed upload's backoff ends; the attempts stay.
func TestEditRetriesFailedUpload(t *testing.T) {
	ctx := context.Background()
	d := openTest(t)
	enqueue(t, d, Op{Kind: OpUpload, NodeID: 5, Path: "a"})
	head := mustHead(t, d)
	d.RetryOp(ctx, head.ID, 12, time.Now().Add(time.Hour), "refused")
	soon := time.Now().Add(3 * time.Second)
	enqueue(t, d, Op{Kind: OpUpload, NodeID: 5, Path: "a", NotBefore: soon})
	head = mustHead(t, d)
	if got := ops(t, d); got != "upload a" {
		t.Errorf("got %s", got)
	}
	if !head.NotBefore.Equal(soon) || head.Attempts != 12 {
		t.Errorf("not before %v, attempts %d", head.NotBefore, head.Attempts)
	}
}

// At start-up, failed ops are due at once; ops waiting for their debounce
// still wait.
func TestRetryFailedNow(t *testing.T) {
	ctx := context.Background()
	d := openTest(t)
	later := time.Now().Add(time.Hour)
	enqueue(t, d, Op{Kind: OpMkdir, Path: "failed"})
	d.RetryOp(ctx, mustHead(t, d).ID, 12, later, "refused")
	enqueue(t, d, Op{Kind: OpMkdir, Path: "debounced", NotBefore: later})
	if err := d.RetryFailedNow(ctx); err != nil {
		t.Fatal(err)
	}
	all, _ := d.Outbox(ctx)
	if !all[0].NotBefore.IsZero() || all[0].Attempts != 12 || !all[1].NotBefore.Equal(later) {
		t.Errorf("failed %v (%d attempts), debounced %v", all[0].NotBefore, all[0].Attempts, all[1].NotBefore)
	}
}

func TestDeleteThenCreateIsUpdate(t *testing.T) {
	ctx := context.Background()
	d := openTest(t)
	var id int64
	d.Update(ctx, func(tx *Tx) error {
		var err error
		id, err = tx.Insert(NewNode{Parent: RootID, Name: "f", Kind: KindFile, State: StateDirty, Mode: 0o644})
		return err
	})
	enqueue(t, d, Op{Kind: OpDelete, Path: "dir/f"})
	enqueue(t, d, Op{Kind: OpUpload, NodeID: id, Path: "dir/f"})
	if got := ops(t, d); got != "upload dir/f" {
		t.Errorf("delete+upload: %s", got)
	}
	if n, _ := d.Get(ctx, id); !n.OnRemote {
		t.Error("node not marked on remote after cancelling the delete")
	}
	// Not when something in between touches the path (here: its parent).
	d.FinishOp(ctx, mustHead(t, d).ID)
	enqueue(t, d, Op{Kind: OpDelete, Path: "dir/f"})
	enqueue(t, d, Op{Kind: OpMove, Path: "dir", Path2: "dir2", IsDir: true})
	enqueue(t, d, Op{Kind: OpMkdir, Path: "dir"})
	enqueue(t, d, Op{Kind: OpUpload, NodeID: 9, Path: "dir/f"})
	if got := ops(t, d); got != "delete dir/f, move dir->dir2, mkdir dir, upload dir/f" {
		t.Errorf("got %s", got)
	}
	// rmdir then mkdir: nothing to do.
	for o, _ := d.NextOp(ctx); o != nil; o, _ = d.NextOp(ctx) {
		d.FinishOp(ctx, o.ID)
	}
	enqueue(t, d, Op{Kind: OpRmdir, Path: "x"})
	enqueue(t, d, Op{Kind: OpMkdir, Path: "x"})
	if got := ops(t, d); got != "" {
		t.Errorf("rmdir+mkdir: %s", got)
	}
	// A running delete is not cancelled.
	enqueue(t, d, Op{Kind: OpDelete, Path: "g"})
	d.ClaimOp(ctx, mustHead(t, d))
	enqueue(t, d, Op{Kind: OpUpload, NodeID: 9, Path: "g"})
	if got := ops(t, d); got != "delete g, upload g" {
		t.Errorf("running delete: %s", got)
	}
}

// Names with LIKE wildcards don't confuse the "touching" test.
func TestTouchingIsLiteral(t *testing.T) {
	d := openTest(t)
	enqueue(t, d, Op{Kind: OpDelete, Path: "a_b"})
	enqueue(t, d, Op{Kind: OpMkdir, Path: "a%"})
	enqueue(t, d, Op{Kind: OpUpload, NodeID: 1, Path: "a_b"})
	if got := ops(t, d); got != "mkdir a%, upload a_b" {
		t.Errorf("got %s", got)
	}
}

func mustHead(t *testing.T, d *DB) *Op {
	t.Helper()
	o, err := d.NextOp(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return o
}

func TestOutboxLifecycle(t *testing.T) {
	ctx := context.Background()
	d := openTest(t)
	if _, err := d.NextOp(ctx); !errors.Is(err, ErrNotFound) {
		t.Errorf("empty outbox: %v", err)
	}
	enqueue(t, d, Op{Kind: OpMkdir, NodeID: 3, Path: "d"})
	enqueue(t, d, Op{Kind: OpUpload, NodeID: 4, Path: "d/f"})
	if n, err := d.OutboxLen(ctx); n != 2 || err != nil {
		t.Errorf("OutboxLen = %d, %v", n, err)
	}
	o := mustHead(t, d)
	if o.Kind != OpMkdir || o.NodeID != 3 || o.Running {
		t.Errorf("head = %+v", o)
	}
	d.ClaimOp(ctx, o)
	var running bool
	d.Update(ctx, func(tx *Tx) error { running, _ = tx.HasRunning(3); return nil })
	if !running {
		t.Error("claimed op not running")
	}
	nb := time.Unix(2000000000, 0)
	d.RetryOp(ctx, o.ID, 1, nb, "boom")
	o = mustHead(t, d)
	if o.Running || o.Attempts != 1 || !o.NotBefore.Equal(nb) || o.LastError != "boom" {
		t.Errorf("after retry = %+v", o)
	}
	d.ClaimOp(ctx, o)
	d.ResetRunning(ctx)
	if o = mustHead(t, d); o.Running {
		t.Error("ResetRunning")
	}
	if ok, _ := d.HasUpload(ctx, 4); !ok {
		t.Error("HasUpload")
	}
	d.Update(ctx, func(tx *Tx) error { return tx.DropPending(4) })
	if got := ops(t, d); got != "mkdir d" {
		t.Errorf("after DropPending: %s", got)
	}
}

func TestNodeMutations(t *testing.T) {
	ctx := context.Background()
	d := openTest(t)
	mt := time.Unix(1700000000, 0)
	d.ApplyListing(ctx, RootID, []Entry{
		{Name: "old", Kind: KindFile, Size: 3, MTime: mt, RemoteID: "rid", Hash: "md5:o"},
		{Name: ReservedName, Kind: KindDir},
		{Name: FolderIconName, Kind: KindFile, Size: 3},
	})
	for _, name := range []string{ReservedName, FolderIconName} {
		if _, err := d.Lookup(ctx, RootID, name); !errors.Is(err, ErrNotFound) {
			t.Errorf("reserved name %s listed at the root", name)
		}
	}
	old, _ := d.Lookup(ctx, RootID, "old")
	if !old.OnRemote || old.LocalOnly {
		t.Errorf("listed node = %+v", old)
	}
	var dir, f int64
	err := d.Update(ctx, func(tx *Tx) error {
		var err error
		if dir, err = tx.Insert(NewNode{Parent: RootID, Name: "d", Kind: KindDir, State: StateClean, Mode: 0o755}); err != nil {
			return err
		}
		if f, err = tx.Insert(NewNode{Parent: dir, Name: ".f.swp", Kind: KindFile, State: StateClean, Mode: 0o600, LocalOnly: true}); err != nil {
			return err
		}
		if _, err := tx.Insert(NewNode{Parent: dir, Name: ".f.swp", Kind: KindFile}); err == nil {
			return errors.New("duplicate name accepted")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	dn, _ := d.Get(ctx, dir)
	fn, _ := d.Get(ctx, f)
	if !dn.Listed || dn.OnRemote || !fn.LocalOnly || fn.Mode != 0o600 {
		t.Errorf("inserted: %+v %+v", dn, fn)
	}
	// Editor save: the temp file is renamed over "old" and takes its identity.
	err = d.Update(ctx, func(tx *Tx) error {
		if err := tx.InheritRemote(f, old.ID); err != nil {
			return err
		}
		if err := tx.Delete(old.ID); err != nil {
			return err
		}
		if err := tx.Move(f, RootID, "old"); err != nil {
			return err
		}
		if err := tx.SetLocalOnly(f, false); err != nil {
			return err
		}
		return tx.MarkDirty(f)
	})
	if err != nil {
		t.Fatal(err)
	}
	n, _ := d.Lookup(ctx, RootID, "old")
	if n.ID != f || n.RemoteID != "rid" || !n.OnRemote || n.LocalOnly || n.State != StateDirty || n.LocalSeq != 2 {
		t.Errorf("after save = %+v", n)
	}
	if p, _ := d.LocalPath(ctx, f); p != "old" {
		t.Errorf("LocalPath = %q", p)
	}
	if ds, _ := d.Dirty(ctx); len(ds) != 1 || ds[0].ID != f {
		t.Errorf("Dirty = %v", ds)
	}

	// Upload completion: clean only if nothing changed since.
	v := Version{Size: 7, MTime: mt, Hash: "md5:n"}
	var clean bool
	d.Update(ctx, func(tx *Tx) error { clean, err = tx.MarkUploaded(f, 1, v, "sig", true); return err })
	if n, _ := d.Get(ctx, f); clean || n.State != StateDirty || n.Base.Hash != "md5:n" {
		t.Errorf("stale upload made it clean: %v %+v", clean, n)
	}
	d.Update(ctx, func(tx *Tx) error { clean, err = tx.MarkUploaded(f, 2, v, "sig", true); return err })
	if n, _ := d.Get(ctx, f); !clean || n.State != StateClean || n.LocalSig != "sig" {
		t.Errorf("upload not recorded: %v %+v", clean, n)
	}
	// Deleting a directory deletes its subtree.
	d.Update(ctx, func(tx *Tx) error { return tx.Move(f, dir, "x") })
	d.Update(ctx, func(tx *Tx) error { return tx.Delete(dir) })
	if _, err := d.Get(ctx, f); !errors.Is(err, ErrNotFound) {
		t.Errorf("child survived: %v", err)
	}
	if err := d.Update(ctx, func(tx *Tx) error { return tx.MarkDirty(f) }); !errors.Is(err, ErrNotFound) {
		t.Errorf("MarkDirty(missing) = %v", err)
	}
}

// ReadyOp runs ops in order per path (#79): an op waits for every earlier
// op on its path or destination, an ancestor or a descendant, and nothing
// else.
func TestReadyOpOrderPerPath(t *testing.T) {
	now := time.Now()
	type q struct {
		kind  OpKind
		p, p2 string
		wait  time.Duration // until it is due (0: due now)
	}
	const late = time.Hour // a failing op waiting for its next try
	for _, tc := range []struct {
		name  string
		ops   []q
		order Order
		want  int // index of the op ReadyOp returns
	}{
		{"head due", []q{{OpUpload, "a", "", 0}, {OpUpload, "b", "", 0}}, Order{}, 0},
		{"unrelated file", []q{{OpUpload, "a", "", late}, {OpUpload, "b", "", 0}}, Order{}, 1},
		{"same file", []q{{OpUpload, "a", "", late}, {OpDelete, "a", "", 0}}, Order{}, 0},
		{"move from it", []q{{OpUpload, "a", "", late}, {OpMove, "a", "c", 0}}, Order{}, 0},
		{"move onto it", []q{{OpUpload, "c", "", late}, {OpMove, "a", "c", 0}}, Order{}, 0},
		{"inside a failing mkdir", []q{{OpMkdir, "d", "", late}, {OpUpload, "d/e/f", "", 0}}, Order{}, 0},
		{"rmdir above it", []q{{OpUpload, "d/f", "", late}, {OpRmdir, "d", "", 0}}, Order{}, 0},
		{"move of a folder above it", []q{{OpUpload, "d/f", "", late}, {OpMove, "x", "d", 0}}, Order{}, 0},
		{"after a move out of a failing folder", []q{{OpMkdir, "d", "", late}, {OpMove, "d/f", "g", 0}, {OpUpload, "g", "", 0}}, Order{}, 0},
		{"through a held op", []q{{OpUpload, "a", "", late}, {OpMove, "a", "b", 0}, {OpUpload, "b", "", 0}, {OpUpload, "c", "", 0}}, Order{}, 3},
		{"a name that starts the same", []q{{OpMkdir, "d", "", late}, {OpUpload, "d.txt", "", 0}, {OpUpload, "dd/f", "", 0}}, Order{}, 1},
		{"case-sensitive remote", []q{{OpUpload, "A.txt", "", late}, {OpUpload, "a.txt", "", 0}}, Order{}, 1},
		{"case-insensitive remote", []q{{OpUpload, "A.txt", "", late}, {OpUpload, "a.txt", "", 0}}, Order{FoldCase: true}, 0},
		{"case-insensitive folder", []q{{OpMkdir, "Docs", "", late}, {OpUpload, "docs/f", "", 0}, {OpUpload, "e", "", 0}}, Order{FoldCase: true}, 2},
		{"full: uploads wait", []q{{OpUpload, "a", "", late}, {OpUpload, "b", "", 0}, {OpDelete, "c", "", 0}}, Order{HoldUploads: true}, 2},
		{"full: the first free upload goes", []q{{OpMkdir, "d", "", late}, {OpUpload, "d/f", "", 0}, {OpUpload, "g", "", 0}}, Order{HoldUploads: true}, 2},
		{"full: nothing else to do", []q{{OpUpload, "a", "", late}, {OpUpload, "b", "", 0}}, Order{HoldUploads: true}, 0},
		{"none due: the soonest free one", []q{{OpUpload, "a", "", 2 * late}, {OpMove, "a", "c", time.Minute}, {OpUpload, "b", "", late}}, Order{}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			d := openTest(t)
			var ids []int64
			for _, o := range tc.ops {
				// Inserted as is: Enqueue would merge some of these.
				res, err := d.db.ExecContext(ctx, `INSERT INTO outbox(op, path, path2, not_before, created_at) VALUES(?, ?, ?, ?, 0)`,
					o.kind, o.p, o.p2, timeToDB(now.Add(o.wait)))
				if err != nil {
					t.Fatal(err)
				}
				id, _ := res.LastInsertId()
				ids = append(ids, id)
			}
			got, err := d.ReadyOp(ctx, now, tc.order)
			if err != nil {
				t.Fatal(err)
			}
			if got.ID != ids[tc.want] {
				t.Errorf("got %s %s (id %d), want op %d of %s", got.Kind, got.Path, got.ID, tc.want, ops(t, d))
			}
		})
	}
	if _, err := openTest(t).ReadyOp(context.Background(), now, Order{}); !errors.Is(err, ErrNotFound) {
		t.Errorf("empty outbox: %v", err)
	}
}

// A claim is of the op the worker read, not of whatever row has its ID
// now. An editor's save cancels a queued delete with the new file's upload,
// which SQLite stores under the delete's ID (the last row's ID is reused):
// a worker that read the delete just before must not claim the upload as
// the delete (#86).
func TestClaimOpChecksTheOp(t *testing.T) {
	d := openTest(t)
	ctx := context.Background()
	enqueue(t, d, Op{Kind: OpDelete, Path: "notes.md"})
	del := mustHead(t, d)
	enqueue(t, d, Op{Kind: OpUpload, NodeID: 1, Path: "notes.md"})
	up := mustHead(t, d)
	if up.Kind != OpUpload || up.ID != del.ID {
		t.Fatalf("queue %s, IDs %d and %d: not the case this tests", ops(t, d), del.ID, up.ID)
	}
	if err := d.ClaimOp(ctx, del); !errors.Is(err, ErrNotFound) {
		t.Errorf("claiming the cancelled delete: %v", err)
	}
	if up = mustHead(t, d); up.Running {
		t.Error("the upload was claimed as the delete")
	}
	if err := d.ClaimOp(ctx, up); err != nil {
		t.Errorf("claiming the upload: %v", err)
	}
	if err := d.ClaimOp(ctx, up); !errors.Is(err, ErrNotFound) {
		t.Errorf("claiming it twice: %v", err)
	}
}
