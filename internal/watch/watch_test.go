package watch

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PaulTrampert/fetchmount/internal/backing"
	"github.com/PaulTrampert/fetchmount/internal/conn"
	"github.com/PaulTrampert/fetchmount/internal/node"
	"github.com/PaulTrampert/fetchmount/internal/pause"
	"github.com/PaulTrampert/fetchmount/internal/remote"
	"github.com/PaulTrampert/fetchmount/internal/remote/remotetest"
	"github.com/PaulTrampert/fetchmount/internal/store"
)

type env struct {
	db    *store.DB
	r     *remotetest.Fake
	nodes *node.Manager
	w     *Watcher
	root  string
	stale atomic.Int32
	polls atomic.Int32
}

func setup(t *testing.T, o Options, mods ...func(*remotetest.Fake)) *env {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	db.EnsureRoot(ctx, time.Now())
	root := filepath.Join(dir, "local")
	os.Mkdir(root, 0o755)
	back, err := backing.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { back.Close() })
	e := &env{db: db, r: remotetest.New(), root: root}
	for _, m := range mods {
		m(e.r)
	}
	e.r.AddFile("a.txt", "a")
	e.r.AddFile("d/b.txt", "b")
	e.nodes = node.New(db, back, quietLog())
	e.nodes.OnStale = func(int64) { e.stale.Add(1) }
	if err := e.nodes.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	o.DB, o.R, o.Nodes = db, e.r, e.nodes
	if o.PollInterval == 0 {
		o.PollInterval = time.Hour
	}
	o.Settle = 10 * time.Millisecond
	o.AfterPoll = func(error) { e.polls.Add(1) }
	e.w = New(o)
	return e
}

func (e *env) run(t *testing.T) {
	t.Helper()
	stop := e.start()
	t.Cleanup(stop)
}

// start runs the watcher until the returned function is called.
func (e *env) start() (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	ready := make(chan struct{})
	close(ready)
	go func() { e.w.Run(ctx, ready); close(done) }()
	return func() { cancel(); <-done }
}

func (e *env) has(p string) bool {
	_, err := e.db.LookupPath(context.Background(), p)
	return err == nil
}

// firstListing waits for the first full listing to be complete.
func (e *env) firstListing(t *testing.T) {
	t.Helper()
	eventually(t, "first listing", func() bool { return e.polls.Load() > 0 && e.has("d/b.txt") })
}

func (e *env) isStub(p string) bool {
	b, err := os.Stat(filepath.Join(e.root, p))
	return err == nil && b.Mode().Perm() == 0 && b.Size() == 0
}

func eventually(t *testing.T, what string, f func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !f() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting: %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestPollAppliesChanges(t *testing.T) {
	e := setup(t, Options{})
	ctx := context.Background()
	e.run(t)
	// The first full listing runs at start.
	e.firstListing(t)
	if !e.isStub("d/b.txt") || e.w.Notifying() {
		t.Error("not a stub, or not polling")
	}
	e.r.AddFile("d/sub/new.txt", "n")
	e.r.Remove("a.txt")
	e.r.SetFile("d/b.txt", "changed", time.Unix(1800000000, 0))
	if err := e.w.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if !e.has("d/sub/new.txt") || !e.isStub("d/sub/new.txt") {
		t.Error("new nested file missing")
	}
	if e.has("a.txt") {
		t.Error("deleted file still there")
	}
	if n, _ := e.db.LookupPath(ctx, "d/b.txt"); n.Size != 7 {
		t.Errorf("changed stub size %d", n.Size)
	}
}

func TestPollsPeriodically(t *testing.T) {
	e := setup(t, Options{PollInterval: 30 * time.Millisecond})
	e.run(t)
	eventually(t, "first listing", func() bool { return e.has("a.txt") })
	e.r.AddFile("later.txt", "x")
	eventually(t, "change picked up by a poll", func() bool { return e.has("later.txt") })
}

func TestChangeNotifications(t *testing.T) {
	e := setup(t, Options{})
	e.r.Notify = true
	e.run(t)
	e.firstListing(t)
	if !e.w.Notifying() {
		t.Fatal("not using notifications")
	}
	polls := e.polls.Load()
	e.r.AddFile("x/y/z.txt", "deep")
	e.r.Remove("d/b.txt")
	eventually(t, "notified changes applied", func() bool { return e.has("x/y/z.txt") && !e.has("d/b.txt") })
	if e.polls.Load() != polls {
		t.Error("a notification caused a full listing")
	}
	if e.r.Calls(remotetest.OpList, "") < 2 || e.r.Calls(remotetest.OpList, "x/y") != 1 {
		t.Errorf("lists: root %d, x/y %d", e.r.Calls(remotetest.OpList, ""), e.r.Calls(remotetest.OpList, "x/y"))
	}
}

func TestOffline(t *testing.T) {
	var up atomic.Bool
	mon := conn.New(conn.Options{
		Probe: func(context.Context) error {
			if up.Load() {
				return nil
			}
			return errors.New("down")
		},
		MinBackoff: 5 * time.Millisecond, MaxBackoff: 5 * time.Millisecond,
	})
	e := setup(t, Options{Conn: mon})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go mon.Run(ctx)
	eventually(t, "offline", mon.Offline)
	e.run(t)
	if err := e.w.Refresh(ctx); !errors.Is(err, ErrOffline) {
		t.Errorf("Refresh while offline: %v", err)
	}
	time.Sleep(20 * time.Millisecond)
	if e.r.Calls(remotetest.OpList, "") != 0 {
		t.Error("listed while offline")
	}
	up.Store(true)
	mon.Kick()
	eventually(t, "the missed listing runs once back", func() bool { return e.has("d/b.txt") })
}

func TestListingFailure(t *testing.T) {
	e := setup(t, Options{})
	var fail atomic.Bool
	fail.Store(true)
	e.r.SetFault(func(ctx context.Context, op, p string) error {
		if op == remotetest.OpList && p == "" && fail.Load() {
			return errors.New("boom")
		}
		return nil
	})
	e.run(t)
	if err := e.w.Refresh(context.Background()); err == nil {
		t.Error("failure not reported")
	}
	fail.Store(false)
	if err := e.w.Refresh(context.Background()); err != nil || !e.has("d/b.txt") {
		t.Errorf("after recovery: %v", err)
	}
}

// A folder the remote never lets us list (a OneDrive Personal Vault) is
// skipped, keeping what is known of it, and the rest is listed (#50).
func TestPollSkipsUnlistableFolder(t *testing.T) {
	e := setup(t, Options{})
	ctx := context.Background()
	e.r.AddFile("e/c.txt", "c")
	e.run(t)
	e.firstListing(t)
	var fail atomic.Bool
	fail.Store(true)
	e.r.SetFault(func(ctx context.Context, op, p string) error {
		if op == remotetest.OpList && p == "d" && fail.Load() {
			return errors.New("access denied")
		}
		return nil
	})
	e.r.AddFile("d/sub/new.txt", "n")
	e.r.AddFile("e/new.txt", "n")
	e.r.AddFile("top.txt", "t")
	before := e.r.Calls(remotetest.OpList, "d")
	if err := e.w.Refresh(ctx); err != nil {
		t.Fatalf("a folder that can't be listed failed the poll: %v", err)
	}
	if !e.has("e/new.txt") || !e.has("top.txt") {
		t.Error("other folders not listed")
	}
	if !e.has("d/b.txt") {
		t.Error("the skipped folder's contents were dropped")
	}
	if e.has("d/sub") {
		t.Error("the skipped folder was listed")
	}
	if n := e.r.Calls(remotetest.OpList, "d") - before; n != 2 {
		t.Errorf("d listed %d times in one poll, want 2", n)
	}
	fail.Store(false)
	if err := e.w.Refresh(ctx); err != nil || !e.has("d/sub/new.txt") {
		t.Errorf("after recovery: %v", err)
	}
}

// A folder that failed for a moment is tried again before the poll ends.
func TestPollRetriesSkippedFolder(t *testing.T) {
	e := setup(t, Options{})
	var fails atomic.Int32
	fails.Store(1)
	e.r.SetFault(func(ctx context.Context, op, p string) error {
		if op == remotetest.OpList && p == "d" && fails.Add(-1) >= 0 {
			return errors.New("connection reset")
		}
		return nil
	})
	e.run(t)
	if err := e.w.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !e.has("d/b.txt") {
		t.Error("the folder wasn't listed on the second try")
	}
}

// If the remote stops answering during a poll, the folders that failed
// aren't skipped: the poll fails, to be tried again.
func TestPollFailsWhenRemoteStopsAnswering(t *testing.T) {
	e := setup(t, Options{})
	var down atomic.Bool
	e.r.SetFault(func(ctx context.Context, op, p string) error {
		if op != remotetest.OpList {
			return nil
		}
		if p == "" && e.r.Calls(remotetest.OpList, "") > 1 {
			down.Store(true)
		}
		if p == "d" || down.Load() {
			return errors.New("network down")
		}
		return nil
	})
	e.run(t)
	if err := e.w.Refresh(context.Background()); err == nil {
		t.Error("the poll succeeded while the remote wasn't answering")
	}
}

func TestWideTree(t *testing.T) {
	e := setup(t, Options{Workers: 4})
	for i := range 30 {
		for j := range 5 {
			e.r.AddFile(fmt.Sprintf("t%02d/s%d/f.txt", i, j), "x")
		}
	}
	e.run(t)
	if err := e.w.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	s, _ := e.db.Stats(context.Background())
	if s.Files != 152 || s.Unlisted != 0 {
		t.Errorf("stats %+v", s)
	}
}

func quietLog() *slog.Logger { return slog.New(slog.DiscardHandler) }

func TestPaused(t *testing.T) {
	g := pause.New(true)
	e := setup(t, Options{Pause: g})
	ctx := context.Background()
	e.run(t)
	if err := e.w.Refresh(ctx); !errors.Is(err, ErrPaused) {
		t.Errorf("Refresh while paused: %v", err)
	}
	time.Sleep(20 * time.Millisecond)
	if e.r.Calls(remotetest.OpList, "") != 0 {
		t.Error("listed while paused")
	}
	g.Set(false)
	eventually(t, "a listing on resume", func() bool { return e.has("d/b.txt") })
	if err := e.w.Refresh(ctx); err != nil {
		t.Errorf("Refresh after resume: %v", err)
	}
}

// A listing's timeout starts once it has a slot of the remote's limit on
// operations in flight (#109): one queued behind downloads doesn't fail.
func TestListTimeoutStartsWithSlot(t *testing.T) {
	e := setup(t, Options{ListTimeout: 50 * time.Millisecond})
	lim := remote.NewLimited(e.r, 1)
	e.w.o.R = lim
	_, release, err := remote.Hold(context.Background(), lim)
	if err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(200*time.Millisecond, release) // 4 timeouts
	es, err := e.w.list(context.Background(), "")
	if err != nil {
		t.Fatalf("listing queued for a slot: %v", err)
	}
	if len(es) != 2 {
		t.Errorf("listed %d entries, want 2", len(es))
	}
	if n := lim.InFlight(); n != 0 {
		t.Errorf("%d slots still taken", n)
	}

	// The timeout still applies to the listing itself.
	e.r.SetFault(func(ctx context.Context, op, p string) error {
		<-ctx.Done()
		return ctx.Err()
	})
	if _, err := e.w.list(context.Background(), ""); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("hung listing: %v, want a timeout", err)
	}
}

// A listing that ignores its timeout is given up on at the timeout, and
// gives its slot back then (#136): the next listing runs meanwhile.
func TestStuckListingGivesSlotBack(t *testing.T) {
	e := setup(t, Options{ListTimeout: 50 * time.Millisecond})
	lim := remote.NewLimited(e.r, 1)
	e.w.o.R = lim
	unstick := make(chan struct{})
	var calls atomic.Int32
	e.r.SetFault(func(ctx context.Context, op, p string) error {
		if op == remotetest.OpList && calls.Add(1) == 1 {
			<-unstick // ignores ctx
		}
		return nil
	})
	start := time.Now()
	if _, err := e.w.list(context.Background(), ""); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("stuck listing: %v, want a timeout", err)
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("stuck listing took %v to give up", d)
	}
	if n, s := lim.InFlight(), lim.Stuck(); n != 0 || s != 1 {
		t.Errorf("after the timeout: %d in flight, %d stuck; want 0 and 1", n, s)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	es, err := e.w.list(ctx, "")
	if err != nil {
		close(unstick)
		t.Fatalf("a listing while the stuck one lingers: %v", err)
	}
	if len(es) != 2 {
		t.Errorf("listed %d entries, want 2", len(es))
	}
	close(unstick)
	deadline := time.Now().Add(5 * time.Second)
	for lim.Stuck() != 0 || lim.InFlight() != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("%d in flight, %d stuck after the stuck listing returned", lim.InFlight(), lim.Stuck())
		}
		time.Sleep(time.Millisecond)
	}
}

// Without a limit on remote operations (max_remote_ops = 0), a listing
// that ignores its context still ends at its timeout.
func TestStuckListingUnlimited(t *testing.T) {
	e := setup(t, Options{ListTimeout: 50 * time.Millisecond})
	unstick := make(chan struct{})
	defer close(unstick)
	e.r.SetFault(func(ctx context.Context, op, p string) error {
		if op == remotetest.OpList {
			<-unstick // ignores ctx
		}
		return nil
	})
	start := time.Now()
	if _, err := e.w.list(context.Background(), ""); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("stuck listing: %v, want a timeout", err)
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("stuck listing took %v to give up", d)
	}
}

// A locked folder (a OneDrive Personal Vault, #158) is recognised by a
// full listing, isn't listed by the next ones, and is tried again when the
// user asks for a listing.
func TestPollLockedFolder(t *testing.T) {
	locked := errors.New("opens only online")
	var fail atomic.Bool
	fail.Store(true)
	e := setup(t, Options{PollInterval: 20 * time.Millisecond}, func(r *remotetest.Fake) {
		r.Feed = true // for item IDs
		r.LockedErr = locked
		r.AddFile("vault/secret.txt", "s")
		r.SetFault(func(_ context.Context, op, p string) error {
			if op == remotetest.OpList && p == "vault" && fail.Load() {
				return locked
			}
			return nil
		})
	})
	e.nodes.LockedBy = e.r.Locked
	isLocked := func() bool {
		n, err := e.db.LookupPath(context.Background(), "vault.glink")
		return err == nil && n.Locked && !e.has("vault")
	}
	calls := func() int { return e.r.Calls(remotetest.OpList, "vault") }
	e.run(t)
	e.firstListing(t)
	eventually(t, "the folder is locked", isLocked)
	if n := calls(); n != 1 {
		t.Errorf("listed %d times, want once", n)
	}
	// Changes elsewhere, and in it, don't have it listed.
	e.r.AddFile("d/new.txt", "n")
	e.r.AddFile("vault/new.txt", "n")
	e.w.Relist("vault")
	e.w.Relist("d")
	eventually(t, "changes elsewhere", func() bool { return e.has("d/new.txt") })
	time.Sleep(50 * time.Millisecond)
	if n := calls(); n != 1 {
		t.Errorf("listed %d times after changes, want once", n)
	}
	if err := e.w.Refresh(context.Background()); err != nil {
		t.Errorf("refresh: %v", err)
	}
	if n := calls(); n != 2 || !isLocked() {
		t.Errorf("after a refresh: listed %d times (want 2), locked %v", n, isLocked())
	}
	fail.Store(false)
	if err := e.w.Refresh(context.Background()); err != nil || isLocked() || !e.has("vault/secret.txt") {
		t.Errorf("once it lists: %v, locked %v", err, isLocked())
	}
}
