package outbox

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PaulTrampert/fetchmount/internal/remote"
	"github.com/PaulTrampert/fetchmount/internal/remote/remotetest"
	"github.com/PaulTrampert/fetchmount/internal/service"
	"github.com/PaulTrampert/fetchmount/internal/store"
)

// The outbox runs in order per path (#79): a change the remote keeps
// refusing holds the changes on its paths, and no others.

// refuse makes the fake refuse every call of op on p while the returned
// flag is set.
func (e *env) refuse(faults map[[2]string]bool) *atomic.Bool {
	var on atomic.Bool
	on.Store(true)
	e.r.SetFault(func(ctx context.Context, op, p string) error {
		if on.Load() && faults[[2]string{op, p}] {
			return errors.New("permission denied")
		}
		return nil
	})
	return &on
}

// until waits up to 5 s for cond.
func until(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("after 5 s: %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

// failedOp returns the queued op on p once it has failed n times.
func (e *env) failedOp(t *testing.T, p string, n int) *store.Op {
	t.Helper()
	var found *store.Op
	until(t, p+" failing", func() bool {
		ops, _ := e.db.Outbox(context.Background())
		for _, o := range ops {
			if o.Path == p && o.Attempts >= n && !o.Running {
				found = o
				return true
			}
		}
		return false
	})
	return found
}

func (e *env) uploaded(p, content string) func() bool {
	return func() bool { c, ok := e.r.Content(p); return ok && c == content }
}

// A failing upload of one file doesn't hold an upload of another, but
// holds a move of the same file; a failing mkdir holds an upload inside
// the folder. All of them go once the remote takes them.
func TestFailingOpHoldsOnlyItsPaths(t *testing.T) {
	e := setup(t)
	refusing := e.refuse(map[[2]string]bool{{remotetest.OpPut, "bad.txt"}: true, {remotetest.OpMkdir, "d"}: true})
	bad := e.file(t, "bad.txt", "bad")
	in := e.file(t, "f", "inside")
	ok := e.file(t, "ok.txt", "ok")
	e.run(t)
	e.enqueue(t,
		store.Op{Kind: store.OpUpload, NodeID: bad, Path: "bad.txt"},
		store.Op{Kind: store.OpMkdir, Path: "d"},
		store.Op{Kind: store.OpMove, Path: "bad.txt", Path2: "moved.txt"},
		store.Op{Kind: store.OpUpload, NodeID: in, Path: "d/f"},
		store.Op{Kind: store.OpUpload, NodeID: ok, Path: "ok.txt"},
	)
	until(t, "the unrelated upload ran", e.uploaded("ok.txt", "ok"))
	e.failedOp(t, "bad.txt", 3)
	e.failedOp(t, "d", 3)
	if n := e.r.Calls(remotetest.OpMove, "bad.txt -> moved.txt"); n != 0 {
		t.Errorf("the move ran before the upload of its file (%d calls)", n)
	}
	if n := e.r.Calls(remotetest.OpPut, "d/f"); n != 0 {
		t.Errorf("the upload into d ran before d's mkdir (%d calls)", n)
	}
	refusing.Store(false)
	e.drained(t)
	if c, _ := e.r.Content("moved.txt"); c != "bad" || !e.uploaded("d/f", "inside")() {
		t.Errorf("moved.txt %q, d/f %v", c, e.uploaded("d/f", "inside")())
	}
}

// On a case-insensitive remote, paths that differ only in case are the
// same path, so they keep their order.
func TestCaseInsensitivePathsKeepOrder(t *testing.T) {
	for _, insensitive := range []bool{false, true} {
		name := "case-sensitive"
		if insensitive {
			name = "case-insensitive"
		}
		t.Run(name, func(t *testing.T) {
			e := setup(t)
			e.r.T = remote.Traits{CaseInsensitive: insensitive}
			refusing := e.refuse(map[[2]string]bool{{remotetest.OpPut, "Bad.txt"}: true})
			upper := e.file(t, "Bad.txt", "upper")
			lower := e.file(t, "bad.txt", "lower")
			ok := e.file(t, "ok.txt", "ok")
			e.run(t)
			e.enqueue(t,
				store.Op{Kind: store.OpUpload, NodeID: upper, Path: "Bad.txt"},
				store.Op{Kind: store.OpUpload, NodeID: lower, Path: "bad.txt"},
				store.Op{Kind: store.OpUpload, NodeID: ok, Path: "ok.txt"},
			)
			until(t, "the unrelated upload ran", e.uploaded("ok.txt", "ok"))
			e.failedOp(t, "Bad.txt", 3)
			if ran := e.r.Calls(remotetest.OpPut, "bad.txt") > 0; ran == insensitive {
				t.Errorf("bad.txt uploaded %v while Bad.txt failed", ran)
			}
			refusing.Store(false)
			e.drained(t)
		})
	}
}

// A full account holds the other uploads (they would fail the same way),
// but lets a delete through: it frees space.
func TestFullHoldsUploadsNotDeletes(t *testing.T) {
	e := setup(t)
	e.w.FullRetry = time.Hour
	e.r.Full.Store(true)
	a := e.file(t, "a.txt", "a")
	b := e.file(t, "b.txt", "b")
	e.run(t)
	e.enqueue(t,
		store.Op{Kind: store.OpUpload, NodeID: a, Path: "a.txt"},
		store.Op{Kind: store.OpUpload, NodeID: b, Path: "b.txt"},
		store.Op{Kind: store.OpDelete, Path: "old.txt"},
	)
	until(t, "the delete ran", func() bool { _, ok := e.r.Content("old.txt"); return !ok })
	if !e.w.Full() {
		t.Error("not marked full")
	}
	time.Sleep(50 * time.Millisecond) // time for a wrong upload to start
	if na, nb := e.r.Calls(remotetest.OpPut, "a.txt"), e.r.Calls(remotetest.OpPut, "b.txt"); na != 1 || nb != 0 {
		t.Errorf("uploads tried while full: a.txt %d, b.txt %d; want 1 and 0", na, nb)
	}
	e.r.Full.Store(false)
	if err := e.w.RetryNow(context.Background()); err != nil {
		t.Fatal(err)
	}
	e.drained(t)
	if !e.uploaded("a.txt", "a")() || !e.uploaded("b.txt", "b")() || e.w.Full() {
		t.Errorf("a %v, b %v, full %v", e.uploaded("a.txt", "a")(), e.uploaded("b.txt", "b")(), e.w.Full())
	}
}

// A request to slow down is about the whole client, not one change: no
// other op runs until the wait is over, even on unrelated paths.
func TestThrottleHoldsEveryOp(t *testing.T) {
	e := setup(t)
	const wait = 300 * time.Millisecond
	var asked, other atomic.Int64 // when "a" was refused, when "b" ran
	e.r.SetFault(func(ctx context.Context, op, p string) error {
		switch {
		case op == remotetest.OpMkdir && p == "a" && asked.Load() == 0:
			asked.Store(time.Now().UnixNano())
			return &service.ThrottledError{RetryAfter: wait}
		case op == remotetest.OpMkdir && p == "b":
			other.CompareAndSwap(0, time.Now().UnixNano())
		}
		return nil
	})
	e.run(t)
	e.enqueue(t, store.Op{Kind: store.OpMkdir, Path: "a"}, store.Op{Kind: store.OpMkdir, Path: "b"})
	e.drained(t)
	if d := time.Duration(other.Load() - asked.Load()); d < wait-50*time.Millisecond {
		t.Errorf("b ran %v after the remote asked to wait %v", d, wait)
	}
}

// Each failing op has its own backoff: one that has failed for long (and
// waits long) doesn't slow down the tries of a newer one, nor is tried
// more often because of it. Sync Now tries them all at once.
func TestFailingOpsBackOffIndependently(t *testing.T) {
	e := setup(t)
	e.w.Backoff = func(a int) time.Duration {
		if a < 3 {
			return 10 * time.Millisecond
		}
		return time.Hour
	}
	refusing := e.refuse(map[[2]string]bool{{remotetest.OpMkdir, "a"}: true, {remotetest.OpMkdir, "b"}: true})
	e.run(t)
	e.enqueue(t, store.Op{Kind: store.OpMkdir, Path: "a"})
	if op := e.failedOp(t, "a", 3); time.Until(op.NotBefore) < 30*time.Minute {
		t.Fatalf("a: next try at %v", op.NotBefore)
	}
	e.enqueue(t, store.Op{Kind: store.OpMkdir, Path: "b"})
	if op := e.failedOp(t, "b", 3); time.Until(op.NotBefore) < 30*time.Minute {
		t.Fatalf("b: next try at %v", op.NotBefore)
	}
	if n := e.r.Calls(remotetest.OpMkdir, "a"); n != 3 {
		t.Errorf("a tried %d times, want 3: b's tries changed its backoff", n)
	}
	refusing.Store(false)
	start := time.Now()
	if err := e.w.RetryNow(context.Background()); err != nil {
		t.Fatal(err)
	}
	e.drained(t)
	if !e.r.HasDir("a") || !e.r.HasDir("b") {
		t.Errorf("a %v, b %v", e.r.HasDir("a"), e.r.HasDir("b"))
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("took %v after Sync Now", d)
	}
}
