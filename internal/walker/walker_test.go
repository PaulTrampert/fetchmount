package walker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/PaulTrampert/fetchmount/internal/remote"
	"github.com/PaulTrampert/fetchmount/internal/remote/remotetest"
	"github.com/PaulTrampert/fetchmount/internal/store"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

func setup(t *testing.T) (*store.DB, *remotetest.Fake) {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.EnsureRoot(context.Background(), time.Now()); err != nil {
		t.Fatal(err)
	}
	r := remotetest.New()
	r.AddFile("a.txt", "a")
	r.AddFile("d1/b.txt", "bb")
	r.AddFile("d1/d2/c.txt", "ccc")
	r.AddDir("empty")
	for i := range 20 {
		r.AddFile(fmt.Sprintf("many/f%02d", i), "x")
	}
	return db, r
}

// newWalker returns a walker that has stopped using the DB before setup's
// cleanup closes it: a connection still in use is closed later, and could
// leave files in the test's directory as it is removed (#170). The test
// must cancel the context it starts the walker with as it returns (defer).
func newWalker(t *testing.T, db *store.DB, r remote.Remote, workers int) *Walker {
	t.Helper()
	w := New(db, r, workers, quiet)
	t.Cleanup(w.Wait)
	return w
}

func waitDone(t *testing.T, w *Walker) {
	t.Helper()
	select {
	case <-w.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("walk did not finish")
	}
}

// lookupPath resolves a slash path in the DB.
func lookupPath(t *testing.T, db *store.DB, p string) *store.Node {
	t.Helper()
	ctx := context.Background()
	n, err := db.Get(ctx, store.RootID)
	if err != nil {
		t.Fatal(err)
	}
	cur := n
	for _, name := range strings.Split(p, "/") {
		cur, err = db.Lookup(ctx, cur.ID, name)
		if err != nil {
			t.Fatalf("lookup %s: %v", p, err)
		}
	}
	return cur
}

func TestFullWalk(t *testing.T) {
	db, r := setup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w := newWalker(t, db, r, 4)
	if err := w.Start(ctx); err != nil {
		t.Fatal(err)
	}
	waitDone(t, w)

	st, _ := db.Stats(ctx)
	if st.Files != 23 || st.Dirs != 5 || st.Unlisted != 0 || st.Stubs != 23 {
		t.Errorf("stats = %+v", st)
	}
	c := lookupPath(t, db, "d1/d2/c.txt")
	if c.Size != 3 || c.State != store.StateStub || c.Remote.Hash != remotetest.MD5("ccc") {
		t.Errorf("c.txt = %+v", c)
	}
	if w.Failed() != 0 {
		t.Errorf("failed = %d", w.Failed())
	}
	// Completion is recorded in the background; Wait waits for that.
	cancel()
	w.Wait()
	if v, err := db.GetMeta(context.Background(), MetaWalkDone); v == "" {
		t.Errorf("walk completion not recorded (%v)", err)
	}
	// Each directory is listed exactly once.
	for _, d := range []string{"", "d1", "d1/d2", "empty", "many"} {
		if n := r.Calls(remotetest.OpList, d); n != 1 {
			t.Errorf("List(%q) called %d times", d, n)
		}
	}
}

func TestResumeListsOnlyUnlisted(t *testing.T) {
	db, r := setup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Simulate an interrupted walk: root listed, nothing else.
	es, _ := r.List(ctx, "")
	if err := db.ApplyListing(ctx, store.RootID, es); err != nil {
		t.Fatal(err)
	}
	w := newWalker(t, db, r, 2)
	w.Start(ctx)
	waitDone(t, w)
	if n := r.Calls(remotetest.OpList, ""); n != 1 {
		t.Errorf("root listed %d times (want only the setup call)", n)
	}
	lookupPath(t, db, "d1/d2/c.txt")
}

func TestPriorityBump(t *testing.T) {
	db, r := setup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// One worker; every listing except the root waits for a token.
	tokens := make(chan struct{})
	blocked := make(chan string, 10)
	var mu sync.Mutex
	var order []string
	r.Fault = func(ctx context.Context, op, p string) error {
		if op != remotetest.OpList {
			return nil
		}
		if p != "" {
			blocked <- p
			select {
			case <-tokens:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		mu.Lock()
		order = append(order, p)
		mu.Unlock()
		return nil
	}
	w := newWalker(t, db, r, 1)
	w.Start(ctx)

	// Wait until the worker is blocked on "d1" (first in BFS order), then
	// ask for "many" while it waits.
	if p := <-blocked; p != "d1" {
		t.Fatalf("first blocked listing = %q", p)
	}
	many, err := db.Lookup(ctx, store.RootID, "many")
	if err != nil {
		t.Fatal(err)
	}
	errc := make(chan error, 1)
	go func() { errc <- w.WaitListed(ctx, many.ID) }()
	for {
		w.mu.Lock()
		n := len(w.urgent)
		w.mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	tokens <- struct{}{} // d1
	tokens <- struct{}{} // next: must be "many"
	if err := <-errc; err != nil {
		t.Fatal(err)
	}
	close(tokens) // let the rest run
	waitDone(t, w)
	mu.Lock()
	defer mu.Unlock()
	if len(order) < 3 || order[2] != "many" {
		t.Errorf("listing order = %v, want many third", order)
	}
	if n, _ := db.Get(ctx, many.ID); !n.Listed {
		t.Error("many not listed")
	}
}

// A listing someone waits on is marked foreground, so it goes ahead of
// pinned downloads and uploads for a slot of the remote's limit; the
// background walk's listings aren't.
func TestWaitedListingIsForeground(t *testing.T) {
	db, r := setup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// One worker, held on "d1" until the test asks for "many".
	hold := make(chan struct{})
	blocked := make(chan struct{})
	var mu sync.Mutex
	fg := map[string]bool{}
	r.Fault = func(ctx context.Context, op, p string) error {
		if op != remotetest.OpList {
			return nil
		}
		mu.Lock()
		fg[p] = remote.IsForeground(ctx)
		mu.Unlock()
		if p == "d1" {
			close(blocked)
			select {
			case <-hold:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	}
	w := newWalker(t, db, r, 1)
	w.Start(ctx)

	<-blocked
	many, err := db.Lookup(ctx, store.RootID, "many")
	if err != nil {
		t.Fatal(err)
	}
	errc := make(chan error, 1)
	go func() { errc <- w.WaitListed(ctx, many.ID) }()
	for {
		w.mu.Lock()
		n := len(w.waiters[many.ID])
		w.mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	close(hold)
	if err := <-errc; err != nil {
		t.Fatal(err)
	}
	waitDone(t, w)
	mu.Lock()
	defer mu.Unlock()
	for _, p := range []string{"", "d1", "many", "d1/d2", "empty"} {
		if want := p == "many"; fg[p] != want {
			t.Errorf("listing %q foreground = %v, want %v (all: %v)", p, fg[p], want, fg)
		}
	}
}

// A background listing queued for the remote's only slot, joined by
// WaitListed, goes ahead of a background call queued before it (#163).
func TestWaitListedRaisesQueuedListing(t *testing.T) {
	db, r := setup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lim := remote.NewLimited(r, 1)
	_, release, err := remote.Hold(ctx, lim)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var calls []string
	r.SetFault(func(ctx context.Context, op, p string) error {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, op+" "+p)
		return nil
	})
	waitUntil := func(what string, cond func() bool) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); !cond(); time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s", what)
			}
		}
	}

	statc := make(chan error, 1)
	go func() {
		_, err := lim.Stat(ctx, "a.txt")
		statc <- err
	}()
	waitUntil("the other background call to queue", func() bool { return lim.Waiting() == 1 })
	w := New(db, lim, 1, quiet)
	if err := w.Start(ctx); err != nil {
		t.Fatal(err)
	}
	waitUntil("the walk's listing to queue", func() bool { return lim.Waiting() == 2 })
	listc := make(chan error, 1)
	go func() { listc <- w.WaitListed(ctx, store.RootID) }()
	waitUntil("WaitListed to join the listing", func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		return len(w.waiters[store.RootID]) == 1
	})
	release()
	if err := <-listc; err != nil {
		t.Error(err)
	}
	if err := <-statc; err != nil {
		t.Error(err)
	}
	waitDone(t, w)
	// Recorded just after Done closes: the test must not end, and close the
	// database, meanwhile.
	waitUntil("the walk to be recorded as done", func() bool {
		v, _ := db.GetMeta(ctx, MetaWalkDone)
		return v != ""
	})

	mu.Lock()
	defer mu.Unlock()
	want := []string{remotetest.OpList + " ", remotetest.OpStat + " a.txt"}
	if len(calls) < 2 || calls[0] != want[0] || calls[1] != want[1] {
		t.Errorf("remote calls = %q, want them to start with %q", calls, want)
	}
}

func TestRetryThenSucceed(t *testing.T) {
	db, r := setup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var mu sync.Mutex
	fails := 2
	r.Fault = func(ctx context.Context, op, p string) error {
		mu.Lock()
		defer mu.Unlock()
		if op == remotetest.OpList && p == "d1" && fails > 0 {
			fails--
			return errors.New("network down")
		}
		return nil
	}
	w := newWalker(t, db, r, 2)
	w.Backoff = func(int) time.Duration { return time.Millisecond }
	w.Start(ctx)
	waitDone(t, w)
	if w.Failed() != 0 {
		t.Errorf("failed = %d", w.Failed())
	}
	lookupPath(t, db, "d1/d2/c.txt")
	if n := r.Calls(remotetest.OpList, "d1"); n != 3 {
		t.Errorf("d1 listed %d times, want 3", n)
	}
}

func TestGiveUpThenOnDemand(t *testing.T) {
	db, r := setup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var mu sync.Mutex
	offline := true
	r.Fault = func(ctx context.Context, op, p string) error {
		mu.Lock()
		defer mu.Unlock()
		if op == remotetest.OpList && p == "d1" && offline {
			return errors.New("network down")
		}
		return nil
	}
	w := newWalker(t, db, r, 2)
	w.MaxAttempts = 2
	w.Backoff = func(int) time.Duration { return time.Millisecond }
	w.Start(ctx)
	waitDone(t, w)
	if w.Failed() != 1 {
		t.Errorf("failed = %d, want 1", w.Failed())
	}
	if v, _ := db.GetMeta(ctx, MetaWalkDone); v != "" {
		t.Error("walk recorded as complete despite a failure")
	}
	d1 := lookupPath(t, db, "d1")
	if err := w.WaitListed(ctx, d1.ID); err == nil {
		t.Error("WaitListed succeeded while offline")
	}
	mu.Lock()
	offline = false
	mu.Unlock()
	if err := w.WaitListed(ctx, d1.ID); err != nil {
		t.Fatal(err)
	}
	// d2 is picked up in the background after an on-demand listing.
	deadline := time.Now().Add(5 * time.Second)
	for {
		st, _ := db.Stats(ctx)
		if st.Unlisted == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("unlisted dirs remain: %+v", st)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestWaitListedTimeout(t *testing.T) {
	db, r := setup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.Fault = func(ctx context.Context, op, p string) error {
		if op == remotetest.OpList && p != "" {
			<-ctx.Done() // hang
			return ctx.Err()
		}
		return nil
	}
	w := newWalker(t, db, r, 1)
	w.Start(ctx)
	var d1 *store.Node
	for d1 == nil {
		d1, _ = db.Lookup(ctx, store.RootID, "d1")
		time.Sleep(time.Millisecond)
	}
	wctx, wcancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer wcancel()
	start := time.Now()
	if err := w.WaitListed(wctx, d1.ID); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Error("WaitListed did not honour its context")
	}
	// Listed directories return at once, even while the remote hangs.
	if err := w.WaitListed(ctx, store.RootID); err != nil {
		t.Error(err)
	}
}

// Directories given up on while offline are listed again on Retry (which
// the daemon calls when the remote comes back online).
func TestRetryAfterGivingUp(t *testing.T) {
	db, r := setup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w := newWalker(t, db, r, 2)
	w.Retry() // before Start: no-op
	var mu sync.Mutex
	offline := true
	r.Fault = func(ctx context.Context, op, p string) error {
		mu.Lock()
		defer mu.Unlock()
		if op == remotetest.OpList && p != "" && offline {
			return errors.New("network down")
		}
		return nil
	}
	w.MaxAttempts = 1
	w.Start(ctx)
	waitDone(t, w)
	if w.Failed() == 0 {
		t.Fatal("expected failures")
	}
	mu.Lock()
	offline = false
	mu.Unlock()
	w.Retry()
	deadline := time.Now().Add(5 * time.Second)
	for {
		st, _ := db.Stats(ctx)
		if st.Unlisted == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("unlisted dirs remain: %+v", st)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if w.Failed() != 0 {
		t.Errorf("failed = %d after retry", w.Failed())
	}
}

// waitIdle waits until nothing is queued, being listed or waiting to retry.
func waitIdle(t *testing.T, w *Walker) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		w.mu.Lock()
		p := w.pending
		w.mu.Unlock()
		if p == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("walker still busy: %d pending", p)
		}
		time.Sleep(time.Millisecond)
	}
}

// A directory the remote never lets us list (a OneDrive Personal Vault) is
// given a bounded number of rounds, however often the remote comes back
// online (each failure can make it look offline, issue #50). Opening it
// still tries a listing.
func TestUnlistableDirBoundedAcrossReconnects(t *testing.T) {
	db, r := setup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.Fault = func(ctx context.Context, op, p string) error {
		if op == remotetest.OpList && p == "d1" {
			return errors.New("access denied")
		}
		return nil
	}
	w := newWalker(t, db, r, 2)
	w.MaxAttempts = 2
	w.MaxRetries = 3
	w.Backoff = func(int) time.Duration { return time.Millisecond }
	w.Start(ctx)
	waitDone(t, w)
	for range 10 {
		w.Retry()
		waitIdle(t, w)
	}
	want := w.MaxAttempts * (1 + w.MaxRetries)
	if n := r.Calls(remotetest.OpList, "d1"); n != want {
		t.Errorf("d1 listed %d times, want %d", n, want)
	}
	if w.Failed() != 1 {
		t.Errorf("failed = %d, want 1", w.Failed())
	}
	// The rest of the tree was listed.
	lookupPath(t, db, "many/f00")
	d1 := lookupPath(t, db, "d1")
	if err := w.WaitListed(ctx, d1.ID); err == nil {
		t.Error("WaitListed succeeded")
	}
	waitIdle(t, w)
	if n := r.Calls(remotetest.OpList, "d1"); n != want+1 {
		t.Errorf("d1 listed %d times after opening it, want %d", n, want+1)
	}
	if w.Failed() != 1 {
		t.Errorf("failed = %d after opening, want 1", w.Failed())
	}
}

// A directory that failed only because the remote was down is listed once
// it is back, even after reconnects that didn't last.
func TestRetryAfterSeveralOutages(t *testing.T) {
	db, r := setup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var mu sync.Mutex
	offline := true
	r.Fault = func(ctx context.Context, op, p string) error {
		mu.Lock()
		defer mu.Unlock()
		if op == remotetest.OpList && p != "" && offline {
			return errors.New("network down")
		}
		return nil
	}
	w := newWalker(t, db, r, 2)
	w.MaxAttempts = 2
	w.Backoff = func(int) time.Duration { return time.Millisecond }
	w.Start(ctx)
	waitDone(t, w)
	// Back online for a moment, but down again before anything lists.
	for range w.MaxRetries - 1 {
		w.Retry()
		waitIdle(t, w)
	}
	if w.Failed() == 0 {
		t.Fatal("expected failures")
	}
	mu.Lock()
	offline = false
	mu.Unlock()
	w.Retry()
	waitIdle(t, w)
	if st, _ := db.Stats(ctx); st.Unlisted != 0 {
		t.Errorf("unlisted dirs remain: %+v", st)
	}
	if w.Failed() != 0 {
		t.Errorf("failed = %d", w.Failed())
	}
}

// A directory that is locked (OnRefused) counts as listed: one try, and
// neither a retry nor a failure. Another kind of failure is retried.
func TestLockedDirectory(t *testing.T) {
	db, r := setup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	locked := errors.New("locked")
	r.SetFault(func(_ context.Context, op, p string) error {
		if op == remotetest.OpList && p == "empty" {
			return locked
		}
		return nil
	})
	w := newWalker(t, db, r, 4)
	w.OnRefused = func(ctx context.Context, id int64, err error) (bool, error) {
		if !errors.Is(err, locked) {
			return false, nil
		}
		var link int64
		err = db.Update(ctx, func(tx *store.Tx) (err error) { link, err = tx.Lock(id, "empty.glink", ".glink", []byte("x")); return })
		return link != 0, err
	}
	if err := w.Start(ctx); err != nil {
		t.Fatal(err)
	}
	waitDone(t, w)
	n := lookupPath(t, db, "empty.glink")
	if !n.Locked || w.Failed() != 0 {
		t.Errorf("locked %v, %d failed", n.Locked, w.Failed())
	}
	// A new connection doesn't list it again.
	w.Retry()
	time.Sleep(50 * time.Millisecond)
	if c := r.Calls(remotetest.OpList, "empty"); c != 1 {
		t.Errorf("listed %d times, want once", c)
	}
}
