package node

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/PaulTrampert/fetchmount/internal/store"
)

func TestConflictName(t *testing.T) {
	at := time.Date(2026, 11, 30, 14, 32, 5, 0, time.Local)
	for _, tc := range []struct {
		name, host string
		n          int
		want       string
	}{
		{"report.odt", "laptop", 1, "report (conflict laptop 2026-11-30 1432).odt"},
		{"archive.tar.gz", "laptop", 1, "archive.tar (conflict laptop 2026-11-30 1432).gz"},
		{"Makefile", "laptop", 1, "Makefile (conflict laptop 2026-11-30 1432)"},
		{".bashrc", "laptop", 1, ".bashrc (conflict laptop 2026-11-30 1432)"},
		{".config.json", "laptop", 1, ".config (conflict laptop 2026-11-30 1432).json"},
		{"a.txt", "", 1, "a (conflict 2026-11-30 1432).txt"},
		{"a.txt", "pc", 3, "a (conflict pc 2026-11-30 1432 3).txt"},
	} {
		if got := ConflictName(tc.name, tc.host, at, tc.n); got != tc.want {
			t.Errorf("ConflictName(%q) = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// csetup has a.txt downloaded ("hello", base version base) and changed
// locally to "mine", with its upload claimed by the outbox.
func csetup(t *testing.T) (*env, *store.Op, *[]*store.Conflict, *[]int64) {
	t.Helper()
	e, _, stale := rsetup(t)
	e.m.Host = "here"
	ctx := context.Background()
	e.hydrate(t, "a.txt", "hello")
	id := e.id(t, "a.txt")
	f, _ := e.m.OpenContent(ctx, id, 2 /* O_RDWR */)
	e.m.MarkDirty(ctx, id)
	f.WriteAt([]byte("mine!"), 0)
	f.Close()
	e.m.Written(ctx, id, 0)
	op, err := e.db.NextOp(ctx)
	if err != nil || op.Kind != store.OpUpload {
		t.Fatal(op, err)
	}
	e.db.ClaimOp(ctx, op)
	var cs []*store.Conflict
	e.m.OnConflict = func(c *store.Conflict) { cs = append(cs, c) }
	return e, op, &cs, stale
}

var rv = store.Version{Hash: "md5:theirs", Size: 6, MTime: mt.Add(time.Hour)}

func TestBothChangedKeepsBoth(t *testing.T) {
	e, op, cs, stale := csetup(t)
	ctx := context.Background()
	id := op.NodeID
	// A fixed clock: both conflicts below are in the same minute, however
	// long the test takes (#86).
	at := time.Date(2026, 11, 30, 14, 32, 5, 0, time.Local)
	e.m.now = func() time.Time { return at }
	c, err := e.m.BothChanged(ctx, op, rv)
	if err != nil {
		t.Fatal(err)
	}
	name := ConflictName("a.txt", "here", at, 1)
	if c.CopyPath != name || c.Path != "a.txt" || c.Kind != store.ConflictBothChanged || c.NodeID != id {
		t.Errorf("conflict %+v", c)
	}
	cp := e.node(t, name)
	if cp.State != store.StateDirty || cp.OnRemote || e.read(name) != "mine!" || cp.ID != c.CopyID {
		t.Errorf("copy %+v %q", cp, e.read(name))
	}
	n := e.node(t, "a.txt")
	if n.State != store.StateStub || !e.isStub("a.txt") || n.Size != 6 || n.Base.Hash != "md5:theirs" || n.Remote.Hash != "md5:theirs" {
		t.Errorf("original %+v", n)
	}
	if got := e.ops(t); got != "upload "+name {
		t.Errorf("ops = %s", got)
	}
	if len(*cs) != 1 || len(*stale) != 1 || (*stale)[0] != id {
		t.Errorf("reported %d conflicts, stale %v", len(*cs), *stale)
	}
	for _, x := range []int64{id, cp.ID} {
		if in, _ := e.db.InConflict(ctx, x); !in {
			t.Errorf("node %d not in conflict", x)
		}
	}
	// A second conflict on the same name in the same minute gets a counter.
	e.hydrate(t, "a.txt", "theirs")
	e.m.MarkDirty(ctx, id)
	e.m.Written(ctx, id, 0)
	op2, _ := e.db.NextOp(ctx)
	for op2.NodeID != id {
		e.db.FinishOp(ctx, op2.ID)
		op2, _ = e.db.NextOp(ctx)
	}
	c2, err := e.m.BothChanged(ctx, op2, rv)
	if err != nil || c2.CopyPath != ConflictName("a.txt", "here", at, 2) {
		t.Errorf("second conflict %+v, %v", c2, err)
	}
}

func TestBothChangedWaitsForWriters(t *testing.T) {
	e, op, _, _ := csetup(t)
	e.m.OpenWriter(op.NodeID)
	if _, err := e.m.BothChanged(context.Background(), op, rv); !errors.Is(err, ErrBusy) {
		t.Fatalf("err = %v", err)
	}
	if e.read("a.txt") != "mine!" {
		t.Error("content moved")
	}
}

// Keeping the copy while its own upload runs: what that upload sends is
// deleted, and it doesn't replace the version the copy takes over, which
// would make the copy's next upload a second conflict (#86).
func TestResolveKeepLocalWhileCopyUploads(t *testing.T) {
	ctx := context.Background()
	e, op, _, _ := csetup(t)
	c, err := e.m.BothChanged(ctx, op, rv)
	if err != nil {
		t.Fatal(err)
	}
	cop, err := e.db.NextOp(ctx)
	if err != nil || cop.NodeID != c.CopyID {
		t.Fatalf("copy's upload %+v, %v", cop, err)
	}
	if err := e.db.ClaimOp(ctx, cop); err != nil {
		t.Fatal(err)
	}
	e.hydrate(t, "a.txt", "theirs")
	if err := e.m.Resolve(ctx, c.ID, store.KeepLocal); err != nil {
		t.Fatal(err)
	}
	if err := e.m.UploadDone(ctx, cop, 1, store.Version{Hash: "md5:mine", Size: 5, MTime: mt}); err != nil {
		t.Fatal(err)
	}
	n := e.node(t, "a.txt")
	if n.ID != c.CopyID || n.State != store.StateDirty || n.Base.Size != 6 {
		t.Errorf("a.txt %+v: should be dirty, with the base of the version it replaces", n)
	}
	if got := e.ops(t); got != "delete "+c.CopyPath+", upload a.txt" {
		t.Errorf("ops = %s", got)
	}
}

func TestResolveBothChanged(t *testing.T) {
	ctx := context.Background()
	for _, keep := range []string{store.KeepLocal, store.KeepRemote, store.KeepBoth} {
		t.Run(keep, func(t *testing.T) {
			e, op, _, _ := csetup(t)
			id := op.NodeID
			c, err := e.m.BothChanged(ctx, op, rv)
			if err != nil {
				t.Fatal(err)
			}
			// The copy was uploaded, and the remote version downloaded.
			cop, _ := e.db.NextOp(ctx)
			e.m.UploadDone(ctx, cop, 1, store.Version{Hash: "md5:mine", Size: 5, MTime: mt})
			e.hydrate(t, "a.txt", "theirs")
			if err := e.m.Resolve(ctx, c.ID, keep); err != nil {
				t.Fatal(err)
			}
			switch keep {
			case store.KeepLocal:
				n := e.node(t, "a.txt")
				if e.read("a.txt") != "mine!" || n.ID != c.CopyID || n.State != store.StateDirty || !n.OnRemote ||
					n.Base.Size != 6 { // the base of the version it replaces
					t.Errorf("a.txt = %q, %+v", e.read("a.txt"), n)
				}
				if e.exists(t, c.CopyPath) {
					t.Error("copy still there")
				}
				if got := e.ops(t); got != "delete "+c.CopyPath+", upload a.txt" {
					t.Errorf("ops = %s", got)
				}
			case store.KeepRemote:
				if e.read("a.txt") != "theirs" || e.exists(t, c.CopyPath) {
					t.Error("copy not deleted")
				}
				if got := e.ops(t); got != "delete "+c.CopyPath {
					t.Errorf("ops = %s", got)
				}
			case store.KeepBoth:
				if e.read("a.txt") != "theirs" || e.read(c.CopyPath) != "mine!" || e.ops(t) != "" {
					t.Error("keep both changed something")
				}
			}
			got, _ := e.db.GetConflict(ctx, c.ID)
			if got.Resolution != keep || got.Resolved.IsZero() {
				t.Errorf("conflict %+v", got)
			}
			if in, _ := e.db.InConflict(ctx, id); in {
				t.Error("still in conflict")
			}
			if err := e.m.Resolve(ctx, c.ID, keep); !errors.Is(err, ErrResolved) {
				t.Errorf("resolving again: %v", err)
			}
		})
	}
}

func TestDeletingCopyResolves(t *testing.T) {
	e, op, _, _ := csetup(t)
	ctx := context.Background()
	c, _ := e.m.BothChanged(ctx, op, rv)
	if err := e.m.Unlink(ctx, store.RootID, c.CopyPath); err != nil {
		t.Fatal(err)
	}
	got, _ := e.db.GetConflict(ctx, c.ID)
	if got.Resolved.IsZero() || got.Resolution != store.ResolvedGone {
		t.Errorf("conflict %+v", got)
	}
	if err := e.m.Resolve(ctx, c.ID, store.KeepBoth); !errors.Is(err, ErrResolved) {
		t.Errorf("err = %v", err)
	}
	if err := e.m.Resolve(ctx, c.ID, "mine"); err == nil {
		t.Error("bad choice accepted")
	}
}

func TestRemoteDeleted(t *testing.T) {
	e, op, cs, _ := csetup(t)
	ctx := context.Background()
	c, err := e.m.RemoteDeleted(ctx, op)
	if err != nil || c.Kind != store.ConflictRemoteDeleted || c.Path != "a.txt" {
		t.Fatalf("%+v, %v", c, err)
	}
	// Reported once, however often the upload is retried.
	if c2, err := e.m.RemoteDeleted(ctx, op); c2 != nil || err != nil || len(*cs) != 1 {
		t.Errorf("second report %+v, %v", c2, err)
	}
	if e.read("a.txt") != "mine!" {
		t.Error("local version touched")
	}
	if err := e.m.Resolve(ctx, c.ID, store.KeepRemote); err != nil {
		t.Fatal(err)
	}
	if e.exists(t, "a.txt") {
		t.Error("keeping the remote side (deleted) didn't delete the file")
	}
}

func TestLocalDeleted(t *testing.T) {
	e, _, _ := rsetup(t)
	ctx := context.Background()
	var reported []*store.Conflict
	e.m.OnConflict = func(c *store.Conflict) { reported = append(reported, c) }
	if err := e.m.Unlink(ctx, store.RootID, "a.txt"); err != nil {
		t.Fatal(err)
	}
	op, _ := e.db.NextOp(ctx)
	if op.Kind != store.OpDelete || op.Expect == nil || op.Expect.Size != 5 {
		t.Fatalf("delete op %+v (a stub expects its listed version)", op)
	}
	c, err := e.m.LocalDeleted(ctx, op, rv)
	if err != nil || c.Path != "a.txt" || len(reported) != 1 {
		t.Fatalf("%+v, %v", c, err)
	}
	if e.ops(t) != "" {
		t.Error("delete op not finished")
	}
	// The next listing brings it back; keeping the local side deletes it again.
	e.apply(t, "", file("a.txt", 6, rv.MTime), dir("d"))
	if !e.exists(t, "a.txt") {
		t.Fatal("not back")
	}
	if err := e.m.Resolve(ctx, c.ID, store.KeepLocal); err != nil {
		t.Fatal(err)
	}
	if e.exists(t, "a.txt") || e.ops(t) != "delete a.txt" {
		t.Errorf("not deleted again: ops %s", e.ops(t))
	}
}
