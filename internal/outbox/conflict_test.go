package outbox

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/PaulTrampert/fetchmount/internal/node"
	"github.com/PaulTrampert/fetchmount/internal/remote/remotetest"
	"github.com/PaulTrampert/fetchmount/internal/store"
)

var later = time.Unix(1800000000, 0)

// editStub overwrites stub old.txt locally (no download, as O_TRUNC does)
// and returns its node ID; nothing is queued yet.
func (e *env) editStub(t *testing.T, content string) int64 {
	t.Helper()
	ctx := context.Background()
	n, _ := e.db.Lookup(ctx, store.RootID, "old.txt")
	if err := e.nodes.Truncate(ctx, n.ID, 0); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(e.root, "old.txt"), []byte(content), 0o644)
	e.clearQueue(t)
	return n.ID
}

func (e *env) clearQueue(t *testing.T) {
	ctx := context.Background()
	for o, err := e.db.NextOp(ctx); err == nil; o, err = e.db.NextOp(ctx) {
		e.db.FinishOp(ctx, o.ID)
	}
}

func (e *env) local(name string) string {
	b, err := os.ReadFile(filepath.Join(e.root, name))
	if err != nil {
		return "<" + err.Error() + ">"
	}
	return string(b)
}

func (e *env) conflicts(t *testing.T) []*store.Conflict {
	t.Helper()
	cs, err := e.db.Conflicts(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	return cs
}

// wired makes the manager wake the worker, with a short debounce.
func (e *env) wired() *env {
	ig, _ := node.NewIgnore(nil)
	e.nodes.SetWriteOptions(node.WriteOptions{Debounce: 10 * time.Millisecond, MaxDirtyAge: time.Minute, Ignore: ig})
	e.nodes.OnEnqueue = e.w.Wake
	return e
}

// copyName returns the name of name's conflict copy: named after the
// minute the conflict was found, which needn't be this one (#86).
func (e *env) copyName(t *testing.T, name string) string {
	t.Helper()
	cs, err := e.db.Conflicts(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cs {
		if c.Path == name {
			return node.ConflictName(name, "test", c.Created, 1)
		}
	}
	t.Fatalf("no conflict on %s", name)
	return ""
}

func TestUploadConflictKeepsBoth(t *testing.T) {
	e := setup(t)
	e.nodes.Host = "test"
	ctx := context.Background()
	id := e.editStub(t, "mine")
	e.r.SetFile("old.txt", "theirs", later) // someone else's edit
	e.run(t)
	e.enqueue(t, store.Op{Kind: store.OpUpload, NodeID: id, Path: "old.txt"})
	e.drained(t)

	cp := e.copyName(t, "old.txt")
	if c, _ := e.r.Content("old.txt"); c != "theirs" {
		t.Errorf("remote old.txt = %q: their version was overwritten", c)
	}
	if c, _ := e.r.Content(cp); c != "mine" {
		t.Errorf("remote %s = %q", cp, c)
	}
	if e.local(cp) != "mine" {
		t.Errorf("local copy %q", e.local(cp))
	}
	n, _ := e.db.Get(ctx, id)
	if n.State != store.StateStub || n.Size != 6 {
		t.Errorf("original %+v", n)
	}
	if cs := e.conflicts(t); len(cs) != 1 || cs[0].Kind != store.ConflictBothChanged || cs[0].CopyPath != cp {
		t.Errorf("conflicts %+v", cs)
	}
}

func TestUploadWithoutConflict(t *testing.T) {
	e := setup(t).wired()
	id := e.editStub(t, "mine")
	e.run(t)
	e.enqueue(t, store.Op{Kind: store.OpUpload, NodeID: id, Path: "old.txt"})
	e.drained(t)
	if c, _ := e.r.Content("old.txt"); c != "mine" {
		t.Errorf("remote %q", c)
	}
	if len(e.conflicts(t)) != 0 || len(e.r.Paths()) != 1 {
		t.Errorf("spurious conflict: %v", e.r.Paths())
	}
	// And again: the remote now has what the local file is based on.
	os.WriteFile(filepath.Join(e.root, "old.txt"), []byte("mine 2"), 0o644)
	e.nodes.Written(context.Background(), id, 0)
	e.drained(t)
	if c, _ := e.r.Content("old.txt"); c != "mine 2" || len(e.conflicts(t)) != 0 {
		t.Errorf("remote %q, conflicts %d", c, len(e.conflicts(t)))
	}
}

// After a crash between the upload and recording it, the retry finds its
// own content there: no conflict, and no second upload.
func TestUploadAlreadyOnRemote(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	id := e.file(t, "new.txt", "v1")
	e.r.AddFile("new.txt", "v1")
	e.run(t)
	e.enqueue(t, store.Op{Kind: store.OpUpload, NodeID: id, Path: "new.txt"})
	e.drained(t)
	if e.r.Calls(remotetest.OpPut, "new.txt") != 0 || len(e.conflicts(t)) != 0 {
		t.Errorf("puts %d, conflicts %d", e.r.Calls(remotetest.OpPut, "new.txt"), len(e.conflicts(t)))
	}
	if n, _ := e.db.Get(ctx, id); n.State != store.StateClean || !n.OnRemote {
		t.Errorf("node %+v", n)
	}
}

func TestUploadBothCreated(t *testing.T) {
	e := setup(t)
	e.nodes.Host = "test"
	id := e.file(t, "new.txt", "mine")
	e.r.AddFile("new.txt", "theirs")
	e.run(t)
	e.enqueue(t, store.Op{Kind: store.OpUpload, NodeID: id, Path: "new.txt"})
	e.drained(t)
	if c, _ := e.r.Content("new.txt"); c != "theirs" {
		t.Errorf("remote new.txt = %q", c)
	}
	if c, _ := e.r.Content(e.copyName(t, "new.txt")); c != "mine" {
		t.Errorf("remote copy = %q", c)
	}
}

// A retry of an upload that may have written part of the file can't tell
// that from someone else's change, so it doesn't look.
func TestTouchedUploadIsNotChecked(t *testing.T) {
	e := setup(t)
	id := e.editStub(t, "mine")
	e.r.SetFile("old.txt", "mi", later) // our own partial write
	e.enqueue(t, store.Op{Kind: store.OpUpload, NodeID: id, Path: "old.txt"})
	op, _ := e.db.NextOp(context.Background())
	e.db.TouchOp(context.Background(), op.ID)
	e.run(t)
	e.drained(t)
	if c, _ := e.r.Content("old.txt"); c != "mine" || len(e.conflicts(t)) != 0 {
		t.Errorf("remote %q, conflicts %d", c, len(e.conflicts(t)))
	}
}

func TestUploadAfterRemoteDelete(t *testing.T) {
	e := setup(t).wired()
	ctx := context.Background()
	id := e.editStub(t, "mine")
	e.r.AddFile("d/keep.txt", "x")
	e.r.Remove("old.txt")
	e.run(t)
	e.enqueue(t, store.Op{Kind: store.OpUpload, NodeID: id, Path: "old.txt"})
	e.drained(t)
	if c, _ := e.r.Content("old.txt"); c != "mine" {
		t.Errorf("local change not uploaded again: %q", c)
	}
	cs := e.conflicts(t)
	if len(cs) != 1 || cs[0].Kind != store.ConflictRemoteDeleted {
		t.Errorf("conflicts %+v", cs)
	}

	// The same, inside a directory that was deleted too.
	sub, _ := e.nodes.Mkdir(ctx, store.RootID, "sub", 0o755)
	f, fh, err := e.nodes.Create(ctx, sub.ID, "f.txt", 0o644, 0)
	if err != nil {
		t.Fatal(err)
	}
	fh.WriteString("in sub")
	fh.Close()
	e.nodes.CloseWriter(ctx, f.ID, true)
	e.drained(t)
	e.r.Remove("sub")
	os.WriteFile(filepath.Join(e.root, "sub", "f.txt"), []byte("changed"), 0o644)
	e.nodes.Written(ctx, f.ID, 0)
	e.drained(t)
	if c, _ := e.r.Content("sub/f.txt"); c != "changed" {
		t.Errorf("sub/f.txt = %q", c)
	}
}

func TestDeleteRefusedWhenRemoteChanged(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	var mu sync.Mutex
	var relisted []string
	e.w.Relist = func(d string) { mu.Lock(); relisted = append(relisted, d); mu.Unlock() }
	if err := e.nodes.Unlink(ctx, store.RootID, "old.txt"); err != nil {
		t.Fatal(err)
	}
	e.r.SetFile("old.txt", "theirs", later)
	op, _ := e.db.NextOp(ctx)
	e.db.RetryOp(ctx, op.ID, 0, time.Now(), "") // skip the debounce
	e.run(t)
	e.w.Wake()
	e.drained(t)
	if c, ok := e.r.Content("old.txt"); !ok || c != "theirs" {
		t.Errorf("their change was deleted: %q, %v", c, ok)
	}
	cs := e.conflicts(t)
	if len(cs) != 1 || cs[0].Kind != store.ConflictLocalDeleted || cs[0].Path != "old.txt" {
		t.Errorf("conflicts %+v", cs)
	}
	// The relist comes after the op has left the queue (#86).
	until(t, "relisted", func() bool { mu.Lock(); defer mu.Unlock(); return len(relisted) > 0 })
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(relisted, ",") != "" || len(relisted) != 1 {
		t.Errorf("relisted %q", relisted)
	}
}

func TestDeleteWithoutConflict(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.nodes.Unlink(ctx, store.RootID, "old.txt")
	op, _ := e.db.NextOp(ctx)
	e.db.RetryOp(ctx, op.ID, 0, time.Now(), "")
	e.run(t)
	e.w.Wake()
	e.drained(t)
	if _, ok := e.r.Content("old.txt"); ok || len(e.conflicts(t)) != 0 {
		t.Error("not deleted")
	}
}

// A conflict on a file that is open for writing waits until it's closed,
// however long that takes: it isn't a failure. Closing it tries again at
// once, not when the wait is over (#86).
func TestConflictWaitsForWriter(t *testing.T) {
	e := setup(t).wired() // closing wakes the worker, as in the daemon
	e.nodes.Host = "test"
	busyRetry = time.Hour
	defer func() { busyRetry = 5 * time.Second }()
	id := e.editStub(t, "mine")
	e.r.SetFile("old.txt", "theirs", later)
	e.nodes.OpenWriter(id)
	e.run(t)
	e.enqueue(t, store.Op{Kind: store.OpUpload, NodeID: id, Path: "old.txt"})
	until(t, "the conflict waiting", func() bool {
		ops, _ := e.db.Outbox(context.Background())
		return len(ops) == 1 && !ops[0].Running && ops[0].LastError != ""
	})
	if ops, _ := e.db.Outbox(context.Background()); len(ops) != 1 || ops[0].Attempts != 0 {
		t.Fatalf("ops %+v", ops)
	}
	e.nodes.CloseWriter(context.Background(), id, false)
	e.drained(t)
	if c, _ := e.r.Content(e.copyName(t, "old.txt")); c != "mine" {
		t.Errorf("copy %q", c)
	}
}

// Someone changes the file after the check but before the upload lands:
// a conditional upload is refused, and the change becomes a conflict
// instead of overwriting theirs.
func TestConditionalUploadRace(t *testing.T) {
	e := setup(t)
	e.nodes.Host = "test"
	e.r.Conditional = true
	id := e.editStub(t, "mine")
	e.r.SetFault(func(ctx context.Context, op, p string) error {
		if op == remotetest.OpPutIf && p == "old.txt" {
			e.r.SetFault(nil)
			e.r.SetFile("old.txt", "theirs", later) // just after the check
		}
		return nil
	})
	e.run(t)
	e.enqueue(t, store.Op{Kind: store.OpUpload, NodeID: id, Path: "old.txt"})
	e.drained(t)
	if c, _ := e.r.Content("old.txt"); c != "theirs" {
		t.Errorf("remote old.txt = %q: their version was overwritten", c)
	}
	if c, _ := e.r.Content(e.copyName(t, "old.txt")); c != "mine" {
		t.Errorf("remote copy = %q", c)
	}
	if cs := e.conflicts(t); len(cs) != 1 || cs[0].Kind != store.ConflictBothChanged {
		t.Errorf("conflicts %+v", cs)
	}
}

// Without a race, a conditional upload goes through, new file or not.
func TestConditionalUpload(t *testing.T) {
	e := setup(t).wired()
	e.r.Conditional = true
	id := e.editStub(t, "mine")
	e.run(t)
	e.enqueue(t, store.Op{Kind: store.OpUpload, NodeID: id, Path: "old.txt"})
	e.drained(t)
	nid := e.file(t, "new.txt", "fresh")
	e.enqueue(t, store.Op{Kind: store.OpUpload, NodeID: nid, Path: "new.txt"})
	e.drained(t)
	for p, want := range map[string]string{"old.txt": "mine", "new.txt": "fresh"} {
		if c, _ := e.r.Content(p); c != want {
			t.Errorf("remote %s = %q", p, c)
		}
	}
	if e.r.Calls(remotetest.OpPutIf, "old.txt") != 1 || e.r.Calls(remotetest.OpPutIf, "new.txt") != 1 || len(e.conflicts(t)) != 0 {
		t.Errorf("putif calls %d/%d, conflicts %d", e.r.Calls(remotetest.OpPutIf, "old.txt"), e.r.Calls(remotetest.OpPutIf, "new.txt"), len(e.conflicts(t)))
	}
}
