package outbox

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PaulTrampert/fetchmount/internal/activity"
	"github.com/PaulTrampert/fetchmount/internal/backing"
	"github.com/PaulTrampert/fetchmount/internal/conn"
	"github.com/PaulTrampert/fetchmount/internal/node"
	"github.com/PaulTrampert/fetchmount/internal/pause"
	"github.com/PaulTrampert/fetchmount/internal/remote"
	"github.com/PaulTrampert/fetchmount/internal/remote/remotetest"
	"github.com/PaulTrampert/fetchmount/internal/service"
	"github.com/PaulTrampert/fetchmount/internal/store"
)

var quiet = slog.New(slog.DiscardHandler)

type env struct {
	db    *store.DB
	back  *backing.Dir
	nodes *node.Manager
	r     *remotetest.Fake
	w     *Worker
	root  string
}

func setup(t *testing.T) *env {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	db.EnsureRoot(ctx, time.Now())
	r := remotetest.New()
	r.AddFile("old.txt", "old")
	es, _ := r.List(ctx, "")
	db.ApplyListing(ctx, store.RootID, es)
	root := filepath.Join(dir, "local")
	os.Mkdir(root, 0o755)
	back, err := backing.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { back.Close() })
	nodes := node.New(db, back, quiet)
	if err := nodes.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	w := New(db, r, nodes, nil, 200*time.Millisecond, quiet)
	w.Backoff = func(int) time.Duration { return 10 * time.Millisecond }
	return &env{db: db, back: back, nodes: nodes, r: r, w: w, root: root}
}

func (e *env) run(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { e.w.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
}

// file creates a dirty local file (as a write through the mount would) and
// returns its node ID.
func (e *env) file(t *testing.T, name, content string) int64 {
	t.Helper()
	if err := os.WriteFile(filepath.Join(e.root, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	var id int64
	err := e.db.Update(context.Background(), func(tx *store.Tx) error {
		var err error
		id, err = tx.Insert(store.NewNode{Parent: store.RootID, Name: name, Kind: store.KindFile,
			State: store.StateDirty, Mode: 0o644, Size: int64(len(content))})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func (e *env) enqueue(t *testing.T, ops ...store.Op) {
	t.Helper()
	err := e.db.Update(context.Background(), func(tx *store.Tx) error {
		for _, o := range ops {
			if err := tx.Enqueue(o); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	e.w.Wake()
}

// drained waits until the outbox is empty.
func (e *env) drained(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		ops, _ := e.db.Outbox(context.Background())
		if len(ops) == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("outbox not drained: %+v", ops[0])
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// settled is drained, and also waits for the worker to record the last
// op's outcome in act: an op leaves the queue just before that (#86).
func (e *env) settled(t *testing.T, act *activity.Tracker) {
	t.Helper()
	e.drained(t)
	until(t, "the last op recorded", func() bool { n, _ := act.Counts(); return n == 0 })
}

func TestUploadAndStructuralOps(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.run(t)
	id := e.file(t, "new.txt", "fresh content")
	e.enqueue(t,
		store.Op{Kind: store.OpUpload, NodeID: id, Path: "new.txt"},
		store.Op{Kind: store.OpMkdir, Path: "dir"},
		store.Op{Kind: store.OpMove, Path: "new.txt", Path2: "dir/new.txt"},
		store.Op{Kind: store.OpMove, Path: "old.txt", Path2: "dir/old.txt"},
		store.Op{Kind: store.OpDelete, Path: "dir/old.txt"},
		store.Op{Kind: store.OpMkdir, Path: "gone"},
		store.Op{Kind: store.OpRmdir, Path: "gone"},
	)
	e.drained(t)
	if got := strings.Join(e.r.Paths(), " "); got != "dir/ dir/new.txt" {
		t.Errorf("remote = %s", got)
	}
	if c, _ := e.r.Content("dir/new.txt"); c != "fresh content" {
		t.Errorf("content = %q", c)
	}
	n, _ := e.db.Get(ctx, id)
	if n.State != store.StateClean || !n.OnRemote || n.Base.Hash != remotetest.MD5("fresh content") ||
		n.Base.Size != 13 || n.LocalSig == "" {
		t.Errorf("node after upload = %+v", n)
	}
}

// Ops whose effect is already there (a crash after the remote call) are
// done, not errors.
func TestIdempotent(t *testing.T) {
	e := setup(t)
	e.run(t)
	e.enqueue(t,
		store.Op{Kind: store.OpDelete, Path: "missing"},
		store.Op{Kind: store.OpMove, Path: "missing", Path2: "x"},
		store.Op{Kind: store.OpRmdir, Path: "nodir"},
		store.Op{Kind: store.OpMkdir, Path: "d"},
		store.Op{Kind: store.OpMkdir, Path: "d"},
		store.Op{Kind: store.OpUpload, NodeID: 999, Path: "deleted-locally"},
	)
	e.drained(t)
	if got := strings.Join(e.r.Paths(), " "); got != "d/ old.txt" {
		t.Errorf("remote = %s", got)
	}
}

func TestRetryThenSucceed(t *testing.T) {
	e := setup(t)
	var fails atomic.Int32
	fails.Store(2)
	e.r.SetFault(func(ctx context.Context, op, p string) error {
		if op == remotetest.OpPut && fails.Add(-1) >= 0 {
			return errors.New("connection reset")
		}
		return nil
	})
	e.run(t)
	id := e.file(t, "f", "x")
	e.enqueue(t, store.Op{Kind: store.OpUpload, NodeID: id, Path: "f"})
	e.drained(t)
	if c, ok := e.r.Content("f"); !ok || c != "x" {
		t.Errorf("content = %q", c)
	}
}

// A remote call that hangs and ignores cancellation is abandoned after the
// timeout, and the op is retried.
func TestStalledCallIsAbandoned(t *testing.T) {
	e := setup(t)
	release := make(chan struct{})
	var calls atomic.Int32
	e.r.SetFault(func(ctx context.Context, op, p string) error {
		if op == remotetest.OpMkdir && calls.Add(1) == 1 {
			<-release // ignores ctx
			return errors.New("too late")
		}
		return nil
	})
	defer close(release)
	e.run(t)
	start := time.Now()
	e.enqueue(t, store.Op{Kind: store.OpMkdir, Path: "d"})
	e.drained(t)
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("took %v", d)
	}
	if !e.r.HasDir("d") || calls.Load() < 2 {
		t.Errorf("dir %v after %d calls", e.r.HasDir("d"), calls.Load())
	}
}

// A file that changed after its snapshot stays dirty.
func TestChangedDuringUpload(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	id := e.file(t, "f", "v1")
	var once sync.Once
	e.r.SetFault(func(ctx context.Context, op, p string) error {
		if op == remotetest.OpPut {
			once.Do(func() {
				os.WriteFile(filepath.Join(e.root, "f"), []byte("v2"), 0o644)
				e.db.Update(context.Background(), func(tx *store.Tx) error { return tx.MarkDirty(id) })
			})
		}
		return nil
	})
	e.run(t)
	e.enqueue(t, store.Op{Kind: store.OpUpload, NodeID: id, Path: "f"})
	e.drained(t)
	n, _ := e.db.Get(ctx, id)
	if c, _ := e.r.Content("f"); c != "v1" || n.State != store.StateDirty {
		t.Errorf("remote %q, state %s", c, n.State)
	}
}

// Nothing runs while the monitor says offline; everything runs once it is
// back.
func TestWaitsWhileOffline(t *testing.T) {
	e := setup(t)
	var up atomic.Bool
	m := conn.New(conn.Options{
		Probe: func(context.Context) error {
			if up.Load() {
				return nil
			}
			return errors.New("no route to host")
		},
		MinBackoff: time.Hour, MaxBackoff: time.Hour,
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go m.Run(ctx)
	for m.State() != conn.Offline {
		time.Sleep(time.Millisecond)
	}
	e.w.conn = m
	e.run(t)
	e.enqueue(t, store.Op{Kind: store.OpMkdir, Path: "d"})
	time.Sleep(100 * time.Millisecond)
	if n := e.r.Calls(remotetest.OpMkdir, "d"); n != 0 {
		t.Errorf("mkdir tried %d times while offline", n)
	}
	up.Store(true)
	m.Kick()
	e.drained(t)
	if !e.r.HasDir("d") {
		t.Error("not run after reconnecting")
	}
}

// The debounce: an op isn't run before its not-before time.
func TestNotBefore(t *testing.T) {
	e := setup(t)
	e.run(t)
	start := time.Now()
	e.enqueue(t, store.Op{Kind: store.OpMkdir, Path: "d", NotBefore: start.Add(150 * time.Millisecond)})
	e.drained(t)
	if d := time.Since(start); d < 150*time.Millisecond {
		t.Errorf("ran after %v", d)
	}
}

func TestPaused(t *testing.T) {
	e := setup(t)
	g := pause.New(true)
	e.w.Pause = g
	e.run(t)
	e.enqueue(t, store.Op{Kind: store.OpDelete, Path: "old.txt"})
	time.Sleep(50 * time.Millisecond)
	if _, ok := e.r.Content("old.txt"); !ok {
		t.Fatal("an op ran while paused")
	}
	g.Set(false)
	e.drained(t)
	if _, ok := e.r.Content("old.txt"); ok {
		t.Error("op didn't run after resume")
	}
}

func TestActivity(t *testing.T) {
	e := setup(t)
	act := activity.New()
	e.w.Activity = act
	e.w.Backoff = func(int) time.Duration { return time.Hour } // one failure, then wait
	id := e.file(t, "new.txt", "content")
	var fail atomic.Bool
	fail.Store(true)
	e.r.SetFault(func(ctx context.Context, op, p string) error {
		if p == "new.txt" && fail.Load() && op != remotetest.OpStat {
			return errors.New("quota exceeded")
		}
		return nil
	})
	e.run(t)
	e.enqueue(t, store.Op{Kind: store.OpUpload, NodeID: id, Path: "new.txt"})
	e.attempted(t, 1)
	msg, ok := act.Failed(id)
	if !ok || !strings.Contains(msg, "quota exceeded") {
		t.Fatalf("Failed = %q, %v", msg, ok)
	}
	if evs := act.Events(); len(evs) != 1 || evs[0].Kind != activity.Upload || evs[0].Err == "" {
		t.Errorf("events %+v", evs)
	}
	fail.Store(false)
	// Another edit: folded into the failed upload, which no longer waits
	// out its backoff.
	e.enqueue(t, store.Op{Kind: store.OpUpload, NodeID: id, Path: "new.txt"},
		store.Op{Kind: store.OpMove, Path: "new.txt", Path2: "moved.txt"})
	e.settled(t, act)
	if _, ok := act.Failed(id); ok {
		t.Error("a successful upload didn't clear the error")
	}
	evs := act.Events()
	if evs[0].Kind != activity.Move || evs[0].To != "moved.txt" || evs[1].Kind != activity.Upload || evs[1].Err != "" {
		t.Errorf("events %+v", evs[:2])
	}
	if n, _ := act.Counts(); n != 0 {
		t.Errorf("%d transfers still counted", n)
	}
}

// A call that goes quiet while the remote is throttling (rclone waiting as
// it was asked) isn't abandoned as stalled.
func TestQuietWhileThrottledIsNotStalled(t *testing.T) {
	e := setup(t)
	m := conn.New(conn.Options{Probe: func(context.Context) error { return nil }, MinBackoff: time.Hour, MaxBackoff: time.Hour})
	e.w.conn = m
	m.Throttled(0)
	var calls atomic.Int32
	e.r.SetFault(func(ctx context.Context, op, p string) error {
		if op == remotetest.OpMkdir {
			calls.Add(1)
			time.Sleep(700 * time.Millisecond) // over 3 watchdog timeouts
		}
		return nil
	})
	e.run(t)
	e.enqueue(t, store.Op{Kind: store.OpMkdir, Path: "d"})
	e.drained(t)
	if !e.r.HasDir("d") || calls.Load() != 1 {
		t.Errorf("dir %v after %d calls: the quiet call was abandoned", e.r.HasDir("d"), calls.Load())
	}
}

// Time spent waiting for a slot of the remote's limit on operations in
// flight isn't the call going quiet (#109).
func TestQueuedForSlotIsNotStalled(t *testing.T) {
	e := setup(t)
	lim := remote.NewLimited(e.r, 1)
	e.w.r = lim
	_, release, err := remote.Hold(context.Background(), lim)
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	e.r.SetFault(func(ctx context.Context, op, p string) error {
		if op == remotetest.OpMkdir {
			calls.Add(1)
		}
		return nil
	})
	e.run(t)
	e.enqueue(t, store.Op{Kind: store.OpMkdir, Path: "d"})
	time.Sleep(700 * time.Millisecond) // over 3 watchdog timeouts
	if n := calls.Load(); n != 0 {
		t.Fatalf("%d calls reached the remote without a slot", n)
	}
	ops, _ := e.db.Outbox(context.Background())
	if len(ops) != 1 || ops[0].Attempts != 0 || ops[0].LastError != "" {
		t.Fatalf("while queued for a slot: %+v, want one op with no failed attempt", ops)
	}
	release()
	e.drained(t)
	if !e.r.HasDir("d") || calls.Load() != 1 {
		t.Errorf("dir %v after %d calls: the queued call was abandoned", e.r.HasDir("d"), calls.Load())
	}
	until(t, "the slot given back", func() bool { return lim.InFlight() == 0 })
}

// A call given up on as stalled gives its slot back (#136), so the op's
// retry runs while the stuck call lingers rather than queueing behind it.
func TestStalledCallGivesSlotBack(t *testing.T) {
	e := setup(t)
	lim := remote.NewLimited(e.r, 1)
	e.w.r = lim
	unstick := make(chan struct{})
	returned := make(chan struct{})
	var calls atomic.Int32
	e.r.SetFault(func(ctx context.Context, op, p string) error {
		if op == remotetest.OpMkdir && calls.Add(1) == 1 {
			defer close(returned)
			<-unstick // ignores ctx
			return errors.New("too late")
		}
		return nil
	})
	e.run(t)
	e.enqueue(t, store.Op{Kind: store.OpMkdir, Path: "d"})
	until(t, "the retry", func() bool { return calls.Load() >= 2 })
	e.drained(t)
	if !e.r.HasDir("d") {
		t.Error("the retry made no dir")
	}
	if n, s := lim.InFlight(), lim.Stuck(); n != 0 || s != 1 {
		t.Errorf("while the stuck call lingers: %d in flight, %d stuck; want 0 and 1", n, s)
	}
	close(unstick)
	<-returned
	until(t, "the stuck call no longer counted", func() bool { return lim.Stuck() == 0 && lim.InFlight() == 0 })
}

// A full account: the upload waits for space (not counted as a failure), is the file's error meanwhile, and goes once there's space
// and Sync Now is pressed.
func TestRemoteFull(t *testing.T) {
	e := setup(t)
	e.w.Activity = activity.New()
	e.w.FullRetry = time.Hour
	e.r.Full.Store(true)
	id := e.file(t, "new.txt", "data")
	e.run(t)
	e.enqueue(t, store.Op{Kind: store.OpUpload, NodeID: id, Path: "new.txt"})
	// Full is set just before the op is put back to wait: Sync Now in
	// between would be undone (#86).
	until(t, "the upload waits for space", func() bool {
		ops, _ := e.db.Outbox(context.Background())
		return e.w.Full() && len(ops) == 1 && !ops[0].Running && ops[0].LastError != ""
	})
	if ops, _ := e.db.Outbox(context.Background()); len(ops) != 1 || ops[0].Attempts != 0 {
		t.Fatalf("ops %+v: the upload was counted as failed", ops)
	}
	if failed := e.w.Activity.FailedIDs(); len(failed) != 1 || failed[0] != id {
		t.Errorf("failed %v: not the file's error", failed)
	}
	e.r.Full.Store(false)
	if err := e.w.RetryNow(context.Background()); err != nil {
		t.Fatal(err)
	}
	e.drained(t)
	if c, _ := e.r.Content("new.txt"); c != "data" || e.w.Full() {
		t.Errorf("remote %q, full %v", c, e.w.Full())
	}
}

// Throttled failures wait without counting against the change.
func TestThrottledIsNotCounted(t *testing.T) {
	e := setup(t)
	var calls atomic.Int32
	e.r.SetFault(func(ctx context.Context, op, p string) error {
		if op == remotetest.OpMkdir && calls.Add(1) <= 4 {
			return &service.ThrottledError{}
		}
		return nil
	})
	e.run(t)
	e.enqueue(t, store.Op{Kind: store.OpMkdir, Path: "d"})
	for calls.Load() < 4 {
		time.Sleep(time.Millisecond)
	}
	if op, err := e.db.NextOp(context.Background()); err == nil && op.Attempts != 0 {
		t.Errorf("throttled tries counted: %d attempts", op.Attempts)
	}
	e.drained(t)
	if !e.r.HasDir("d") || calls.Load() != 5 {
		t.Errorf("dir %v after %d calls", e.r.HasDir("d"), calls.Load())
	}
}
