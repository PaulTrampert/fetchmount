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

// stuckCall starts a listing with a slot held for it that ignores
// cancellation until unstick is closed, and gives up on it (#136): its
// context is cancelled and its slot abandoned. It returns whether the
// slot was given back, and a channel closed once the call has returned
// and released its slot.
func stuckCall(t *testing.T, l *remote.Limited, entered <-chan struct{}) (abandoned bool, returned <-chan struct{}) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	ctx, release, err := remote.Hold(ctx, l)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer release()
		l.List(ctx, "d")
	}()
	<-entered
	if remote.Abandon(ctx) {
		t.Fatal("Abandon gave back the slot of a call whose context isn't done")
	}
	cancel()
	return remote.Abandon(ctx), done
}

// ignoringCtx blocks every call until unstick is closed, ignoring the
// call's context, as rclone's sftp stat does.
func ignoringCtx(entered chan struct{}, unstick chan struct{}) func(context.Context, string, string) error {
	return func(ctx context.Context, op, p string) error {
		entered <- struct{}{}
		<-unstick
		return nil
	}
}

// A call given up on gives its slot back, a new call runs meanwhile, and
// the stuck call's late return gives nothing back a second time.
func TestAbandonFreesSlot(t *testing.T) {
	f := remotetest.New()
	f.AddDir("d")
	entered, unstick := make(chan struct{}), make(chan struct{})
	f.SetFault(ignoringCtx(entered, unstick))
	l := remote.NewLimited(f, 1)

	abandoned, returned := stuckCall(t, l, entered)
	if !abandoned {
		t.Fatal("the stuck call's slot wasn't given back")
	}
	if n, s := l.InFlight(), l.Stuck(); n != 0 || s != 1 {
		t.Fatalf("after abandoning: %d in flight, %d stuck; want 0 and 1", n, s)
	}

	// A new call gets the slot while the stuck one lingers.
	f.SetFault(nil)
	if _, err := l.List(context.Background(), "d"); err != nil {
		t.Fatalf("a call after the stuck one was abandoned: %v", err)
	}

	// The late return frees no slot it no longer holds: with the slot
	// taken by someone else, it stays taken.
	_, release, err := remote.Hold(context.Background(), l)
	if err != nil {
		t.Fatal(err)
	}
	close(unstick)
	<-returned
	if n, s := l.InFlight(), l.Stuck(); n != 1 || s != 0 {
		t.Errorf("after the stuck call returned: %d in flight, %d stuck; want 1 and 0", n, s)
	}
	release()
	if n := l.InFlight(); n != 0 {
		t.Errorf("%d slots still taken", n)
	}
}

// At most the limit of abandoned calls are counted while they're stuck;
// past that, a stuck call keeps its slot until it returns.
func TestAbandonBounded(t *testing.T) {
	f := remotetest.New()
	f.AddDir("d")
	entered, unstick := make(chan struct{}), make(chan struct{})
	f.SetFault(ignoringCtx(entered, unstick))
	l := remote.NewLimited(f, 2)

	var returned []<-chan struct{}
	for i := range 2 {
		ok, r := stuckCall(t, l, entered)
		if !ok {
			t.Fatalf("stuck call %d: slot not given back", i+1)
		}
		returned = append(returned, r)
	}
	ok, r := stuckCall(t, l, entered)
	returned = append(returned, r)
	if ok {
		t.Error("a third stuck call's slot was given back past the bound of 2")
	}
	if n, s := l.InFlight(), l.Stuck(); n != 1 || s != 2 {
		t.Errorf("past the bound: %d in flight, %d stuck; want 1 and 2", n, s)
	}

	close(unstick)
	for _, r := range returned {
		<-r
	}
	if n, s := l.InFlight(), l.Stuck(); n != 0 || s != 0 {
		t.Errorf("after the stuck calls returned: %d in flight, %d stuck; want 0 and 0", n, s)
	}
}

// Abandon gives back nothing for a context without a slot, or for a call
// that has already returned.
func TestAbandonWithoutStuckCall(t *testing.T) {
	l := remote.NewLimited(remotetest.New(), 1)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if remote.Abandon(ctx) {
		t.Error("Abandon on a context without a slot")
	}

	ctx, cancel = context.WithCancel(context.Background())
	hctx, release, err := remote.Hold(ctx, l)
	if err != nil {
		t.Fatal(err)
	}
	release()
	cancel()
	if remote.Abandon(hctx) {
		t.Error("Abandon after the call returned")
	}
	if n, s := l.InFlight(), l.Stuck(); n != 0 || s != 0 {
		t.Errorf("%d in flight, %d stuck; want 0 and 0", n, s)
	}

	// Without a limit (max_remote_ops = 0), Hold takes no slot and there
	// is none to give back.
	ctx, cancel = context.WithCancel(context.Background())
	hctx, release, err = remote.Hold(ctx, remotetest.New())
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	if remote.Abandon(hctx) {
		t.Error("Abandon on an unlimited remote")
	}
	release()
}

// View Online is a click away: it doesn't wait for a slot behind downloads.
func TestLimitedWebURLTakesNoSlot(t *testing.T) {
	ctx := context.Background()
	f := remotetest.New()
	f.Feed, f.Web = true, true
	f.AddFile("a", "x")
	g := newGate()
	l := remote.NewLimited(f, 1)
	f.SetFault(func(ctx context.Context, op, p string) error {
		if op == remotetest.OpOpen {
			return g.hook(ctx, op, p)
		}
		return nil
	})
	done := make(chan struct{})
	go func() {
		defer close(done)
		if rc, _, err := l.Open(ctx, "a"); err == nil {
			rc.Close()
		}
	}()
	for l.InFlight() != 1 {
		time.Sleep(time.Millisecond)
	}
	u, err := l.WebURL(ctx, f.ID("a"))
	if err != nil || u != remotetest.WebBase+f.ID("a") {
		t.Errorf("WebURL = %q, %v", u, err)
	}
	close(g.release)
	<-done
	if !l.Traits().WebView {
		t.Error("the trait isn't passed on")
	}
	f.Web = false
	if _, err := l.WebURL(ctx, f.ID("a")); err == nil {
		t.Error("WebURL without a web interface")
	}
}
