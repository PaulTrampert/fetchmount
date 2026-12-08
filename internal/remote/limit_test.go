package remote_test

import (
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PaulTrampert/fetchmount/internal/remote"
	"github.com/PaulTrampert/fetchmount/internal/remote/remotetest"
)

// gate blocks the fake's calls until released, counting how many run at once.
type gate struct {
	mu      sync.Mutex
	running int
	max     int
	release chan struct{}
}

func newGate() *gate { return &gate{release: make(chan struct{})} }

func (g *gate) hook(ctx context.Context, op, p string) error {
	g.mu.Lock()
	g.running++
	if g.running > g.max {
		g.max = g.running
	}
	g.mu.Unlock()
	defer func() {
		g.mu.Lock()
		g.running--
		g.mu.Unlock()
	}()
	select {
	case <-g.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (g *gate) peak() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.max
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestLimitedBoundsCallsInFlight(t *testing.T) {
	f := remotetest.New()
	f.AddDir("d")
	g := newGate()
	f.SetFault(g.hook)
	l := remote.NewLimited(f, 3)

	var wg sync.WaitGroup
	var errs atomic.Int32
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := l.List(context.Background(), "d"); err != nil {
				errs.Add(1)
			}
		}()
	}
	waitFor(t, "3 calls to start", func() bool { return l.InFlight() == 3 })
	time.Sleep(20 * time.Millisecond) // the others had a chance to start
	if p := g.peak(); p != 3 {
		t.Fatalf("%d calls ran at once, want 3", p)
	}
	close(g.release)
	wg.Wait()
	if errs.Load() != 0 {
		t.Fatalf("%d calls failed", errs.Load())
	}
	if p := g.peak(); p != 3 {
		t.Fatalf("%d calls ran at once, want 3", p)
	}
	if n := l.InFlight(); n != 0 {
		t.Fatalf("%d slots still taken", n)
	}
}

func TestLimitedDownloadHoldsSlotUntilClosed(t *testing.T) {
	f := remotetest.New()
	f.AddFile("a", "content")
	l := remote.NewLimited(f, 1)
	ctx := context.Background()

	rc, _, err := l.Open(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(rc); err != nil {
		t.Fatal(err)
	}
	// Read in full but not closed: the slot is still taken.
	sctx, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	_, err = l.Stat(sctx, "a")
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Stat while a download is open: %v, want it to wait for the slot", err)
	}
	rc.Close()
	rc.Close() // a second Close gives nothing back twice
	if n := l.InFlight(); n != 0 {
		t.Fatalf("%d slots taken after Close", n)
	}
	if _, err := l.Stat(ctx, "a"); err != nil {
		t.Fatal(err)
	}

	// A failed Open gives its slot back at once.
	if _, _, err := l.Open(ctx, "missing"); !errors.Is(err, remote.ErrNotFound) {
		t.Fatalf("Open missing: %v", err)
	}
	if n := l.InFlight(); n != 0 {
		t.Fatalf("%d slots taken after a failed Open", n)
	}

	// OpenID too.
	f.ByID = map[string]string{"x": "by id"}
	rc, err = l.OpenID(ctx, "x")
	if err != nil {
		t.Fatal(err)
	}
	if n := l.InFlight(); n != 1 {
		t.Fatalf("%d slots taken during OpenID's download, want 1", n)
	}
	rc.Close()
	if n := l.InFlight(); n != 0 {
		t.Fatalf("%d slots taken after OpenID's reader is closed", n)
	}
}

func TestHoldNestedCallsTakeNoSecondSlot(t *testing.T) {
	f := remotetest.New()
	f.AddFile("a", "content")
	l := remote.NewLimited(f, 1)

	ctx, release, err := remote.Hold(context.Background(), l)
	if err != nil {
		t.Fatal(err)
	}
	// With the only slot held, calls with the held context still run.
	done := make(chan error, 1)
	go func() {
		if _, err := l.Stat(ctx, "a"); err != nil {
			done <- err
			return
		}
		rc, _, err := l.Open(ctx, "a")
		if err != nil {
			done <- err
			return
		}
		io.ReadAll(rc)
		rc.Close() // gives back nothing: the slot is Hold's
		done <- nil
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a call made with a held context waited for a second slot")
	}
	if n := l.InFlight(); n != 1 {
		t.Fatalf("%d slots taken, want Hold's 1", n)
	}
	release()
	release()
	if n := l.InFlight(); n != 0 {
		t.Fatalf("%d slots taken after release", n)
	}

	// The context whose slot was given back takes a slot again.
	ctx2, release2, err := remote.Hold(ctx, l)
	if err != nil {
		t.Fatal(err)
	}
	if n := l.InFlight(); n != 1 {
		t.Fatalf("%d slots taken by a released context's Hold, want 1", n)
	}
	release2()
	_ = ctx2
}

func TestHoldWaitsAndCancels(t *testing.T) {
	l := remote.NewLimited(remotetest.New(), 1)
	_, release, err := remote.Hold(context.Background(), l)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	got := make(chan error, 1)
	go func() {
		_, _, err := remote.Hold(ctx, l)
		got <- err
	}()
	select {
	case err := <-got:
		t.Fatalf("Hold returned (%v) while the slot was taken", err)
	case <-time.After(20 * time.Millisecond):
	}
	cancel()
	if err := <-got; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled Hold: %v", err)
	}
	release()

	// A context that is already done gets no slot, even a free one.
	if _, _, err := remote.Hold(ctx, l); !errors.Is(err, context.Canceled) {
		t.Fatalf("Hold with a done context: %v", err)
	}
	if n := l.InFlight(); n != 0 {
		t.Fatalf("%d slots taken", n)
	}
}

func TestHoldUnlimitedRemote(t *testing.T) {
	f := remotetest.New()
	ctx := context.Background()
	got, release, err := remote.Hold(ctx, f)
	if err != nil || got != ctx {
		t.Fatalf("Hold on an unlimited remote: %v, same context %v", err, got == ctx)
	}
	release()
}

func TestLimitedChangeNotifyTakesNoSlot(t *testing.T) {
	f := remotetest.New()
	l := remote.NewLimited(f, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := make(chan struct{})
	go func() {
		close(started)
		l.ChangeNotify(ctx, func(string, bool) {}, time.Second)
	}()
	<-started
	time.Sleep(10 * time.Millisecond)
	if n := l.InFlight(); n != 0 {
		t.Fatalf("change notifications hold %d slots", n)
	}
	if _, err := l.ChangeFeed(ctx); err != nil {
		t.Fatal(err)
	}
	if n := l.InFlight(); n != 0 {
		t.Fatalf("the change feed holds %d slots", n)
	}
}
