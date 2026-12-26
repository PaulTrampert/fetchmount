package hydrate

import (
	"context"
	"errors"
	"io"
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
	"github.com/PaulTrampert/fetchmount/internal/store"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

type env struct {
	db   *store.DB
	r    *remotetest.Fake
	back *backing.Dir
	m    *node.Manager
	h    *Hydrator
	dir  string // backing root
}

func setup(t *testing.T, timeout time.Duration) *env {
	t.Helper()
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	ctx := context.Background()
	db.EnsureRoot(ctx, time.Now())
	r := remotetest.New()
	r.AddFile("a.txt", "hello world")
	r.AddFile("d/b.bin", string(make([]byte, 100000)))
	for _, d := range []string{"", "d"} {
		es, _ := r.List(ctx, d)
		id := store.RootID
		if d != "" {
			n, _ := db.Lookup(ctx, store.RootID, d)
			id = n.ID
		}
		if err := db.ApplyListing(ctx, id, es); err != nil {
			t.Fatal(err)
		}
	}
	root := filepath.Join(dir, "local")
	os.Mkdir(root, 0o755)
	back, err := backing.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { back.Close() })
	m := node.New(db, back, quiet)
	if err := m.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	return &env{db: db, r: r, back: back, m: m, h: New(db, r, m, timeout, quiet), dir: root}
}

// content returns the local content of node id.
func (e *env) content(id int64) (string, error) {
	f, err := e.m.OpenContent(context.Background(), id, os.O_RDONLY)
	if err != nil {
		return "", err
	}
	defer f.Close()
	b, err := io.ReadAll(f)
	return string(b), err
}

// hasContent reports whether node id's local file has content (isn't a stub).
func (e *env) hasContent(t *testing.T, id int64) bool {
	t.Helper()
	p, _ := e.db.LocalPath(context.Background(), id)
	st, err := e.back.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	return !backing.IsStub(st)
}

func (e *env) id(t *testing.T, p string) int64 {
	t.Helper()
	ctx := context.Background()
	if p == "a.txt" {
		n, _ := e.db.Lookup(ctx, store.RootID, "a.txt")
		return n.ID
	}
	d, _ := e.db.Lookup(ctx, store.RootID, "d")
	n, _ := e.db.Lookup(ctx, d.ID, "b.bin")
	return n.ID
}

func (e *env) noTemps(t *testing.T) {
	t.Helper()
	// Waiters leave a stalled download before its goroutine has discarded
	// the temporary file, so wait for every download to finish first.
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		e.h.mu.Lock()
		n := len(e.h.inflight)
		e.h.mu.Unlock()
		if n == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d downloads still running", n)
		}
	}
	ents, _ := os.ReadDir(filepath.Join(e.dir, backing.TmpDir))
	if len(ents) != 0 {
		t.Errorf("temporary files left: %v", ents)
	}
}

func TestEnsureDownloads(t *testing.T) {
	e := setup(t, time.Second)
	ctx := context.Background()
	id := e.id(t, "a.txt")
	if err := e.h.Ensure(ctx, id); err != nil {
		t.Fatal(err)
	}
	b, err := e.content(id)
	if err != nil || b != "hello world" {
		t.Fatalf("content = %q, %v", b, err)
	}
	n, _ := e.db.Get(ctx, id)
	if n.State != store.StateClean || n.Base.Hash != remotetest.MD5("hello world") || n.Base.Size != 11 ||
		!n.Base.MTime.Equal(e.r.MTime()) {
		t.Errorf("node = %+v", n)
	}
	e.noTemps(t)

	// Hydrated files are served without touching the remote.
	e.r.Fault = func(context.Context, string, string) error { return errors.New("offline") }
	if err := e.h.Ensure(ctx, id); err != nil {
		t.Errorf("Ensure on hydrated file: %v", err)
	}
	if err := e.h.Ensure(ctx, store.RootID); !errors.Is(err, ErrNotFile) {
		t.Errorf("Ensure(dir) = %v", err)
	}
}

func TestEnsureSharesOneDownload(t *testing.T) {
	e := setup(t, 5*time.Second)
	ctx := context.Background()
	id := e.id(t, "b")
	gate := make(chan struct{})
	e.r.Fault = func(ctx context.Context, op, p string) error {
		if op == remotetest.OpOpen {
			<-gate
		}
		return nil
	}
	e.r.ChunkSize = 1000
	var wg sync.WaitGroup
	errs := make(chan error, 10)
	for range 10 {
		wg.Go(func() { errs <- e.h.Ensure(ctx, id) })
	}
	// All ten wait for the download before it can finish: one that came
	// after would start a second one, rightly (#86).
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		e.h.mu.Lock()
		c := e.h.inflight[id]
		joined := c != nil && c.waiters == 10
		e.h.mu.Unlock()
		if joined {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the callers didn't all wait for one download")
		}
	}
	close(gate)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Error(err)
		}
	}
	if n := e.r.Calls(remotetest.OpOpen, "d/b.bin"); n != 1 {
		t.Errorf("Open called %d times", n)
	}
	if b, _ := e.content(id); len(b) != 100000 {
		t.Errorf("size = %d", len(b))
	}
}

func TestStallTimesOut(t *testing.T) {
	e := setup(t, 100*time.Millisecond)
	ctx := context.Background()
	id := e.id(t, "b")
	e.r.ChunkSize = 1000
	reads := 0
	e.r.Fault = func(ctx context.Context, op, p string) error {
		if op == remotetest.OpRead {
			reads++
			if reads > 5 { // some progress, then hang
				<-ctx.Done()
				return ctx.Err()
			}
			time.Sleep(30 * time.Millisecond) // slow but steady: not a stall
		}
		return nil
	}
	start := time.Now()
	err := e.h.Ensure(ctx, id)
	if !errors.Is(err, ErrStalled) {
		t.Fatalf("err = %v, want ErrStalled", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("took %v", d)
	}
	n, _ := e.db.Get(ctx, id)
	if n.State != store.StateStub || e.hasContent(t, id) {
		t.Errorf("after stall: state %s, has content %v", n.State, e.hasContent(t, id))
	}
	e.noTemps(t)

	// A hung open is a stall too.
	e.r.SetFault(func(ctx context.Context, op, p string) error {
		<-ctx.Done()
		return ctx.Err()
	})
	if err := e.h.Ensure(ctx, e.id(t, "a.txt")); !errors.Is(err, ErrStalled) {
		t.Errorf("hung open: err = %v", err)
	}
}

// Time spent waiting for a slot of the remote's limit on operations in
// flight isn't a stall (#109), and the download holds its slot until it
// ends.
func TestQueuedForSlotIsNotStalled(t *testing.T) {
	e := setup(t, 200*time.Millisecond)
	lim := remote.NewLimited(e.r, 1)
	e.h.r = lim
	ctx := context.Background()
	_, release, err := remote.Hold(ctx, lim)
	if err != nil {
		t.Fatal(err)
	}
	var opened atomic.Bool
	e.r.SetFault(func(ctx context.Context, op, p string) error {
		if op == remotetest.OpOpen {
			opened.Store(true)
		}
		return nil
	})
	done := make(chan error, 1)
	go func() { done <- e.h.Ensure(ctx, e.id(t, "a.txt")) }()
	select {
	case err := <-done:
		t.Fatalf("download ended (%v) while queued for a slot", err)
	case <-time.After(600 * time.Millisecond): // 3 timeouts
	}
	if opened.Load() {
		t.Fatal("the download reached the remote without a slot")
	}
	release()
	if err := <-done; err != nil {
		t.Fatalf("after waiting for a slot: %v", err)
	}
	if b, _ := e.content(e.id(t, "a.txt")); b != "hello world" {
		t.Errorf("content = %q", b)
	}
	if n := lim.InFlight(); n != 0 {
		t.Errorf("%d slots still taken after the download", n)
	}

	// The watchdog still applies once the download has its slot.
	e.r.SetFault(func(ctx context.Context, op, p string) error {
		<-ctx.Done()
		return ctx.Err()
	})
	if err := e.h.Ensure(ctx, e.id(t, "d/b.bin")); !errors.Is(err, ErrStalled) {
		t.Errorf("hung open with a slot: err = %v, want ErrStalled", err)
	}
	waitSlotsFree(t, lim)
}

// A stalled download stuck in a call that ignores cancellation gives its
// slot back (#136): other files can be read while it lingers.
func TestStalledDownloadGivesSlotBack(t *testing.T) {
	e := setup(t, 100*time.Millisecond)
	lim := remote.NewLimited(e.r, 1)
	e.h.r = lim
	ctx := context.Background()
	unstick := make(chan struct{})
	e.r.SetFault(func(ctx context.Context, op, p string) error {
		if op == remotetest.OpOpen && p == "a.txt" {
			<-unstick // ignores ctx
		}
		return nil
	})
	if err := e.h.Ensure(ctx, e.id(t, "a.txt")); !errors.Is(err, ErrStalled) {
		t.Fatalf("stuck download: err = %v, want ErrStalled", err)
	}
	if n, s := lim.InFlight(), lim.Stuck(); n != 0 || s != 1 {
		t.Errorf("after the stall: %d in flight, %d stuck; want 0 and 1", n, s)
	}
	rctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := e.h.Ensure(rctx, e.id(t, "d/b.bin")); err != nil {
		close(unstick)
		t.Fatalf("a read while the stalled one lingers: %v", err)
	}
	close(unstick)
	waitSlotsFree(t, lim)
	deadline := time.Now().Add(5 * time.Second)
	for lim.Stuck() != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("%d calls still counted as stuck", lim.Stuck())
		}
		time.Sleep(time.Millisecond)
	}
}

// A read's download is tagged as foreground and a pin's isn't (#137):
// queued for the remote's only slot, the read's goes first, though the
// pin's asked earlier.
func TestReadDownloadGoesFirst(t *testing.T) {
	e := setup(t, 10*time.Second)
	lim := remote.NewLimited(e.r, 1)
	e.h.r = lim
	ctx := context.Background()
	_, release, err := remote.Hold(ctx, lim)
	if err != nil {
		t.Fatal(err)
	}
	type open struct {
		path string
		fg   bool
	}
	var mu sync.Mutex
	var opens []open
	e.r.SetFault(func(ctx context.Context, op, p string) error {
		if op == remotetest.OpOpen {
			mu.Lock()
			opens = append(opens, open{p, remote.IsForeground(ctx)})
			mu.Unlock()
		}
		return nil
	})
	waiting := func(n int) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); lim.Waiting() != n; time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("%d downloads waiting for a slot, want %d", lim.Waiting(), n)
			}
		}
	}
	pin := make(chan error, 1)
	go func() { pin <- e.h.Ensure(ctx, e.id(t, "d/b.bin")) }() // as space's keeper does
	waiting(1)
	read := make(chan error, 1)
	go func() { read <- e.h.Ensure(remote.Foreground(ctx), e.id(t, "a.txt")) }() // as the mount does
	waiting(2)
	release()
	if err := <-read; err != nil {
		t.Fatalf("read: %v", err)
	}
	if err := <-pin; err != nil {
		t.Fatalf("pin: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	want := []open{{"a.txt", true}, {"d/b.bin", false}}
	if len(opens) != len(want) || opens[0] != want[0] || opens[1] != want[1] {
		t.Errorf("downloads (path, foreground) = %v, want %v", opens, want)
	}
	waitSlotsFree(t, lim)
}

// A pin's download queued for the remote's only slot, joined by a read,
// goes ahead of a background download queued before it (#143).
func TestReadRaisesQueuedDownload(t *testing.T) {
	e := setup(t, 10*time.Second)
	lim := remote.NewLimited(e.r, 1)
	e.h.r = lim
	ctx := context.Background()
	_, release, err := remote.Hold(ctx, lim)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var opens []string
	e.r.SetFault(func(ctx context.Context, op, p string) error {
		if op == remotetest.OpOpen {
			mu.Lock()
			opens = append(opens, p)
			mu.Unlock()
		}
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
	aID, bID := e.id(t, "a.txt"), e.id(t, "d/b.bin")
	errs := make(chan error, 3)
	go func() { errs <- e.h.Ensure(ctx, bID) }()
	waitUntil("the first download to queue", func() bool { return lim.Waiting() == 1 })
	go func() { errs <- e.h.Ensure(ctx, aID) }() // the pin
	waitUntil("the pin's download to queue", func() bool { return lim.Waiting() == 2 })
	go func() { errs <- e.h.Ensure(remote.Foreground(ctx), aID) }() // the read
	waitUntil("the read to join the pin's download", func() bool {
		e.h.mu.Lock()
		defer e.h.mu.Unlock()
		return e.h.inflight[aID].waiters == 2
	})
	release()
	for range 3 {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(opens) != 2 || opens[0] != "a.txt" || opens[1] != "d/b.bin" {
		t.Errorf("downloads = %v, want a.txt (joined by a read), then d/b.bin", opens)
	}
	waitSlotsFree(t, lim)
}

func waitSlotsFree(t *testing.T, lim *remote.Limited) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for lim.InFlight() != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("%d slots still taken", lim.InFlight())
		}
		time.Sleep(time.Millisecond)
	}
}

func TestCallerCancelAbortsAndRetryWorks(t *testing.T) {
	e := setup(t, 10*time.Second)
	id := e.id(t, "a.txt")
	var mu sync.Mutex
	hang := true
	aborted := make(chan struct{})
	e.r.Fault = func(ctx context.Context, op, p string) error {
		mu.Lock()
		h := hang
		mu.Unlock()
		if h && op == remotetest.OpOpen {
			<-ctx.Done()
			close(aborted)
			return ctx.Err()
		}
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := e.h.Ensure(ctx, id); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v", err)
	}
	select {
	case <-aborted:
	case <-time.After(2 * time.Second):
		t.Fatal("download not cancelled after its only waiter left")
	}
	mu.Lock()
	hang = false
	mu.Unlock()
	if err := e.h.Ensure(context.Background(), id); err != nil {
		t.Fatalf("retry: %v", err)
	}
}

func TestRemoteChangedSinceListing(t *testing.T) {
	e := setup(t, time.Second)
	ctx := context.Background()
	id := e.id(t, "a.txt")
	e.r.AddFile("a.txt", "new and longer content")
	if err := e.h.Ensure(ctx, id); err != nil {
		t.Fatal(err)
	}
	n, _ := e.db.Get(ctx, id)
	if n.Size != 22 || n.Base.Hash != remotetest.MD5("new and longer content") {
		t.Errorf("node = %+v", n)
	}
}

// lying wraps the fake so Open reports a wrong size.
type lying struct{ *remotetest.Fake }

func (l lying) Open(ctx context.Context, p string) (io.ReadCloser, store.Entry, error) {
	rc, en, err := l.Fake.Open(ctx, p)
	en.Size++
	return rc, en, err
}

func TestMismatchRejected(t *testing.T) {
	e := setup(t, time.Second)
	ctx := context.Background()
	h := New(e.db, lying{e.r}, e.m, time.Second, quiet)
	id := e.id(t, "a.txt")
	if err := h.Ensure(ctx, id); !errors.Is(err, ErrMismatch) {
		t.Fatalf("size mismatch err = %v", err)
	}

	// Listed hash disagrees with the content (same size and mtime).
	es := []store.Entry{{Name: "a.txt", Kind: store.KindFile, Size: 11, MTime: e.r.MTime(), Hash: remotetest.MD5("HELLO WORLD")}}
	e.db.ApplyListing(ctx, store.RootID, es)
	noHash := hashless{e.r}
	h = New(e.db, noHash, e.m, time.Second, quiet)
	if err := h.Ensure(ctx, id); !errors.Is(err, ErrMismatch) {
		t.Fatalf("hash mismatch err = %v", err)
	}
	if n, _ := e.db.Get(ctx, id); n.State != store.StateStub {
		t.Errorf("state = %s", n.State)
	}
	e.noTemps(t)
}

// hashless wraps the fake so Open reports no hash (like slow-hash backends).
type hashless struct{ *remotetest.Fake }

func (l hashless) Open(ctx context.Context, p string) (io.ReadCloser, store.Entry, error) {
	rc, en, err := l.Fake.Open(ctx, p)
	en.Hash = ""
	return rc, en, err
}

// A backend call that ignores cancellation must not hold readers past the
// timeout; while it is stuck, further reads of the file fail at once.
func TestStallWithUncancellableBackend(t *testing.T) {
	e := setup(t, 100*time.Millisecond)
	ctx := context.Background()
	release := make(chan struct{})
	e.r.Fault = func(ctx context.Context, op, p string) error {
		if op == remotetest.OpOpen {
			<-release // ignores ctx
		}
		return nil
	}
	id := e.id(t, "a.txt")
	start := time.Now()
	if err := e.h.Ensure(ctx, id); !errors.Is(err, ErrStalled) {
		t.Fatalf("err = %v", err)
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("first read took %v", d)
	}
	start = time.Now()
	if err := e.h.Ensure(ctx, id); !errors.Is(err, ErrStalled) {
		t.Fatalf("second err = %v", err)
	}
	if d := time.Since(start); d > 50*time.Millisecond {
		t.Errorf("second read took %v; want immediate failure", d)
	}
	close(release)
	// Once the stuck call returns, a new attempt works.
	deadline := time.Now().Add(2 * time.Second)
	for {
		err := e.h.Ensure(ctx, id)
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no recovery: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// monitor returns a running connectivity monitor whose probe follows *up.
func monitor(t *testing.T, up *atomic.Bool) *conn.Monitor {
	t.Helper()
	m := conn.New(conn.Options{
		Probe: func(ctx context.Context) error {
			if up.Load() {
				return nil
			}
			<-ctx.Done() // a blackholed remote: the probe times out
			return ctx.Err()
		},
		ProbeTimeout: 100 * time.Millisecond,
		MinBackoff:   time.Hour, MaxBackoff: time.Hour,
		Log: quiet,
	})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go m.Run(ctx)
	return m
}

func waitState(t *testing.T, m *conn.Monitor, want conn.State) {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for {
		st, ch := m.Watch()
		if st == want {
			return
		}
		select {
		case <-ch:
		case <-deadline:
			t.Fatalf("monitor state %v, want %v", st, want)
		}
	}
}

// Once the monitor knows the remote is down, reads of stubs fail at once
// without touching the remote; a read already waiting gives up as soon as
// the monitor finds out, well before the hydrate timeout.
func TestOffline(t *testing.T) {
	e := setup(t, 10*time.Second)
	ctx := context.Background()
	var up atomic.Bool
	up.Store(true)
	e.h.Conn = monitor(t, &up)
	waitState(t, e.h.Conn, conn.Online)

	// The remote starts hanging; the first read is waiting when it does.
	up.Store(false)
	e.r.SetFault(func(ctx context.Context, op, p string) error {
		<-ctx.Done()
		return ctx.Err()
	})
	start := time.Now()
	errc := make(chan error, 1)
	go func() { errc <- e.h.Ensure(ctx, e.id(t, "a.txt")) }()
	time.Sleep(20 * time.Millisecond)
	e.h.Conn.Report(errors.New("a request to the remote failed")) // e.g. the walker or uploader
	if err := <-errc; !errors.Is(err, conn.ErrOffline) {
		t.Errorf("waiting read: %v, want ErrOffline", err)
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("waiting read took %v", d)
	}

	opens := e.r.Calls(remotetest.OpOpen, "d/b.bin")
	start = time.Now()
	if err := e.h.Ensure(ctx, e.id(t, "b")); !errors.Is(err, conn.ErrOffline) {
		t.Errorf("read while offline: %v", err)
	}
	if d := time.Since(start); d > 50*time.Millisecond {
		t.Errorf("read while offline took %v", d)
	}
	if e.r.Calls(remotetest.OpOpen, "d/b.bin") != opens {
		t.Error("read while offline touched the remote")
	}

	// Back online: reads work again, first time.
	e.r.SetFault(nil)
	up.Store(true)
	e.h.Conn.Kick()
	waitState(t, e.h.Conn, conn.Online)
	if err := e.h.Ensure(ctx, e.id(t, "b")); err != nil {
		t.Errorf("read after reconnect: %v", err)
	}
}

// A stalled download tells the monitor, which then probes.
func TestStallReported(t *testing.T) {
	e := setup(t, 100*time.Millisecond)
	var up atomic.Bool
	e.h.Conn = monitor(t, &up)
	waitState(t, e.h.Conn, conn.Offline) // the initial probe fails
	e.h.Conn.Report(nil)                 // pretend a request got through
	e.r.SetFault(func(ctx context.Context, op, p string) error {
		<-ctx.Done()
		return ctx.Err()
	})
	err := e.h.Ensure(context.Background(), e.id(t, "a.txt"))
	if !errors.Is(err, ErrStalled) && !errors.Is(err, conn.ErrOffline) {
		t.Errorf("err = %v", err)
	}
	waitState(t, e.h.Conn, conn.Offline)
}

// A download that hangs (without failing) asks the monitor for a probe
// after SlowAfter, so the read fails long before the hydrate timeout.
func TestHangKicksProbe(t *testing.T) {
	e := setup(t, 10*time.Second)
	var up atomic.Bool
	up.Store(true)
	e.h.Conn = monitor(t, &up)
	e.h.SlowAfter = 50 * time.Millisecond
	waitState(t, e.h.Conn, conn.Online)
	up.Store(false)
	e.r.SetFault(func(ctx context.Context, op, p string) error {
		<-ctx.Done()
		return ctx.Err()
	})
	start := time.Now()
	err := e.h.Ensure(context.Background(), e.id(t, "a.txt"))
	if !errors.Is(err, conn.ErrOffline) {
		t.Errorf("err = %v", err)
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("hung read took %v", d)
	}
}

// refreshed changes a.txt on the remote and records it, as a poll would.
func (e *env) remoteChange(t *testing.T, content string) {
	t.Helper()
	ctx := context.Background()
	e.r.SetFile("a.txt", content, time.Unix(1800000000, 0))
	es, _ := e.r.List(ctx, "")
	if _, err := e.m.ApplyRemote(ctx, store.RootID, es, e.m.Gen(), time.Second); err != nil {
		t.Fatal(err)
	}
}

func TestRefresh(t *testing.T) {
	e := setup(t, time.Second)
	ctx := context.Background()
	id := e.id(t, "a.txt")
	if err := e.h.Ensure(ctx, id); err != nil {
		t.Fatal(err)
	}
	var stale []int64
	var changes []node.Change
	e.m.OnStale = func(id int64) { stale = append(stale, id) }
	e.m.OnChange = func(c node.Change) { changes = append(changes, c) }
	e.remoteChange(t, "new remote content")
	if len(stale) != 1 {
		t.Fatalf("stale = %v", stale)
	}
	// An open reader keeps the old content.
	old, _ := e.m.OpenContent(ctx, id, os.O_RDONLY)
	defer old.Close()

	e.h.Refresh(id)
	e.h.Wait()
	if c, _ := e.content(id); c != "new remote content" {
		t.Errorf("content after refresh %q", c)
	}
	n, _ := e.db.Get(ctx, id)
	if n.State != store.StateClean || n.Base.Hash != remotetest.MD5("new remote content") || n.Size != 18 {
		t.Errorf("node after refresh %+v", n)
	}
	if b, _ := io.ReadAll(old); string(b) != "hello world" {
		t.Errorf("open reader saw %q", b)
	}
	if len(changes) != 1 || !changes[0].Content || changes[0].ID != id {
		t.Errorf("changes %+v", changes)
	}
	e.noTemps(t)
	// Now up to date: the next poll has nothing to do.
	stale = nil
	es, _ := e.r.List(ctx, "")
	e.m.ApplyRemote(ctx, store.RootID, es, e.m.Gen(), time.Second)
	if len(stale) != 0 {
		t.Errorf("still stale after refresh")
	}
}

func TestRefreshLosesToLocalChanges(t *testing.T) {
	e := setup(t, time.Second)
	ctx := context.Background()
	id := e.id(t, "a.txt")
	e.h.Ensure(ctx, id)
	e.remoteChange(t, "remote edit")

	// Open for writing: not swapped, or a write would be lost.
	e.m.OpenWriter(id)
	e.h.Refresh(id)
	e.h.Wait()
	if c, _ := e.content(id); c != "hello world" {
		t.Errorf("swapped under a writer: %q", c)
	}
	// Written while the download ran: not swapped.
	block := make(chan struct{})
	e.r.SetFault(func(ctx context.Context, op, p string) error {
		if op == remotetest.OpRead {
			<-block
		}
		return nil
	})
	e.m.CloseWriter(ctx, id, false)
	e.h.Refresh(id)
	e.m.MarkDirty(ctx, id)
	close(block)
	e.h.Wait()
	if c, _ := e.content(id); c != "hello world" {
		t.Errorf("swapped over a local change: %q", c)
	}
	if n, _ := e.db.Get(ctx, id); n.State != store.StateDirty {
		t.Errorf("state %s", n.State)
	}
	e.noTemps(t)
}

func TestRefreshSkipsWhileOffline(t *testing.T) {
	e := setup(t, time.Second)
	ctx := context.Background()
	id := e.id(t, "a.txt")
	e.h.Ensure(ctx, id)
	e.remoteChange(t, "remote edit")
	mon := conn.New(conn.Options{Probe: func(context.Context) error { return errors.New("down") }})
	mctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go mon.Run(mctx)
	for !mon.Offline() {
		time.Sleep(time.Millisecond)
	}
	e.h.Conn = mon
	e.h.Refresh(id)
	e.h.Wait()
	if e.r.Calls(remotetest.OpOpen, "a.txt") != 1 {
		t.Error("refresh tried the network while offline")
	}
	// A stub is simply downloaded.
	e.h.Conn = nil
	e.h.Refresh(e.id(t, "d/b.bin"))
	e.h.Wait()
	if !e.hasContent(t, e.id(t, "d/b.bin")) {
		t.Error("stub not downloaded")
	}
}

func TestActivity(t *testing.T) {
	e := setup(t, time.Second)
	ctx := context.Background()
	act := activity.New()
	e.h.Activity = act
	id := e.id(t, "a.txt")

	// Syncing while the download runs.
	block := make(chan struct{})
	e.r.SetFault(func(ctx context.Context, op, p string) error {
		if op == remotetest.OpRead {
			select {
			case <-block:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	})
	done := make(chan error)
	go func() { done <- e.h.Ensure(ctx, id) }()
	for !act.Syncing(id) {
		time.Sleep(time.Millisecond)
	}
	close(block)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if act.Syncing(id) {
		t.Error("still syncing")
	}
	evs := act.Events()
	if len(evs) != 1 || evs[0].Kind != activity.Download || evs[0].Path != "a.txt" || evs[0].Err != "" {
		t.Errorf("events %+v", evs)
	}

	// A caller that gives up leaves no trace.
	bid := e.id(t, "d/b.bin")
	block = make(chan struct{})
	defer close(block)
	cctx, cancel := context.WithCancel(ctx)
	go func() {
		for !act.Syncing(bid) {
			time.Sleep(time.Millisecond)
		}
		cancel()
	}()
	if err := e.h.Ensure(cctx, bid); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled Ensure: %v", err)
	}
	for act.Syncing(bid) {
		time.Sleep(time.Millisecond)
	}
	if len(act.Events()) != 1 {
		t.Errorf("cancelled download recorded: %+v", act.Events()[0])
	}
	if _, ok := act.Failed(bid); ok {
		t.Error("cancelled download marked as failed")
	}

	// A failure marks the file; the next success clears it.
	e.r.SetFault(nil)
	h := New(e.db, lying{e.r}, e.m, time.Second, quiet)
	h.Activity = act
	if err := h.Ensure(ctx, bid); !errors.Is(err, ErrMismatch) {
		t.Fatal(err)
	}
	if msg, ok := act.Failed(bid); !ok || !strings.Contains(msg, "does not match") {
		t.Errorf("Failed = %q, %v", msg, ok)
	}
	if err := e.h.Ensure(ctx, bid); err != nil {
		t.Fatal(err)
	}
	if _, ok := act.Failed(bid); ok {
		t.Error("success didn't clear the error")
	}
}

func TestPauseStopsRefresh(t *testing.T) {
	e := setup(t, time.Second)
	ctx := context.Background()
	id := e.id(t, "a.txt")
	e.h.Ensure(ctx, id)
	e.remoteChange(t, "remote edit")
	g := pause.New(true)
	e.h.Pause = g
	e.h.Refresh(id)
	e.h.Wait()
	if e.r.Calls(remotetest.OpOpen, "a.txt") != 1 {
		t.Error("refresh downloaded while paused")
	}
	// Opening a file still downloads it.
	if err := e.h.Ensure(ctx, e.id(t, "d/b.bin")); err != nil {
		t.Fatalf("Ensure while paused: %v", err)
	}
	g.Set(false)
	e.h.Refresh(id)
	e.h.Wait()
	if c, _ := e.content(id); c != "remote edit" {
		t.Errorf("after resume %q", c)
	}
}

// A file gone from the remote without the listings noticing yet: its
// folder is listed again, so the stale entry goes.
func TestGoneFileRelistsItsFolder(t *testing.T) {
	e := setup(t, time.Minute)
	var relisted []string
	e.h.Relist = func(dir string) { relisted = append(relisted, dir) }
	e.r.Remove("d/b.bin")
	if err := e.h.Ensure(context.Background(), e.id(t, "d/b.bin")); !errors.Is(err, remote.ErrNotFound) {
		t.Fatalf("Ensure: %v", err)
	}
	if len(relisted) != 1 || relisted[0] != "d" {
		t.Errorf("relisted %q, want [d]", relisted)
	}
}

// A duplicate name is read by its item ID, not by the path, which would
// give the other file (PLAN.md §6).
func TestDuplicateReadByID(t *testing.T) {
	e := setup(t, time.Minute)
	ctx := context.Background()
	other := "the other a.txt"
	e.r.ByID = map[string]string{"dup-id": other}
	es, _ := e.r.List(ctx, "")
	es = append(es, store.Entry{Name: "a.txt", LocalName: "a (2).txt", Kind: store.KindFile, RemoteID: "dup-id",
		Size: int64(len(other)), MTime: e.r.MTime(), Hash: remotetest.MD5(other)})
	if err := e.db.ApplyListing(ctx, store.RootID, es); err != nil {
		t.Fatal(err)
	}
	n, err := e.db.Lookup(ctx, store.RootID, "a (2).txt")
	if err != nil {
		t.Fatal(err)
	}
	id := n.ID
	if !n.Duplicate() || n.Mode != store.LinkMode {
		t.Fatalf("node %+v: not a read-only duplicate", n)
	}
	if err := e.h.Ensure(ctx, id); err != nil {
		t.Fatal(err)
	}
	if c, _ := e.content(id); c != other {
		t.Errorf("content %q", c)
	}
	if e.r.Calls(remotetest.OpOpen, "a.txt") != 0 {
		t.Error("read by path")
	}
}
