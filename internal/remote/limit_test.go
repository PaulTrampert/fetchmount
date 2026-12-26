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

// queueHold starts a Hold on l that waits for a slot, once the calls
// queued before it are waiting, and returns a channel that gets the
// Hold's release function once it has a slot.
func queueHold(t *testing.T, ctx context.Context, l *remote.Limited) <-chan func() {
	t.Helper()
	before := l.Waiting()
	got := make(chan func(), 1)
	go func() {
		_, release, err := remote.Hold(ctx, l)
		if err != nil {
			t.Errorf("Hold: %v", err)
			return
		}
		got <- release
	}()
	waitFor(t, "the call to wait for a slot", func() bool { return l.Waiting() == before+1 })
	return got
}

// next returns the release function of whichever queued Hold has a slot
// now, which must be exactly one of them.
func next(t *testing.T, names []string, qs ...<-chan func()) (string, func()) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		for i, q := range qs {
			select {
			case release := <-q:
				return names[i], release
			default:
			}
		}
		select {
		case <-deadline:
			t.Fatal("no waiting call got the slot")
		case <-time.After(time.Millisecond):
		}
	}
}

// A foreground call gets the next free slot ahead of background calls
// that have waited longer (#137); calls of the same kind keep their order.
func TestLimitedForegroundFirst(t *testing.T) {
	l := remote.NewLimited(remotetest.New(), 1)
	bg := context.Background()
	fg := remote.Foreground(bg)
	if remote.IsForeground(bg) || !remote.IsForeground(fg) {
		t.Fatal("Foreground doesn't mark the context")
	}
	_, release, err := remote.Hold(bg, l)
	if err != nil {
		t.Fatal(err)
	}
	names := []string{"background 1", "background 2", "foreground 1", "foreground 2"}
	qs := []<-chan func(){
		queueHold(t, bg, l),
		queueHold(t, bg, l),
		queueHold(t, fg, l),
		queueHold(t, fg, l),
	}
	want := []string{"foreground 1", "foreground 2", "background 1", "background 2"}
	for _, w := range want {
		release()
		var name string
		name, release = next(t, names, qs...)
		if name != w {
			t.Fatalf("%s got the slot, want %s", name, w)
		}
		if n := l.InFlight(); n != 1 {
			t.Fatalf("%d slots taken, want 1", n)
		}
	}
	release()
	if n, w := l.InFlight(), l.Waiting(); n != 0 || w != 0 {
		t.Fatalf("%d slots taken, %d waiting; want 0 and 0", n, w)
	}
}

// A background call raised while it waits gets the slot ahead of the other
// background calls, behind the foreground ones already waiting (#143).
func TestRaiseWaiting(t *testing.T) {
	l := remote.NewLimited(remotetest.New(), 1)
	bg := context.Background()
	_, release, err := remote.Hold(bg, l)
	if err != nil {
		t.Fatal(err)
	}
	raisable := remote.Raisable(bg)
	if remote.IsForeground(raisable) {
		t.Fatal("Raisable put the context in the foreground")
	}
	// Raise finds the call by a context derived from the raisable one too.
	derived, cancel := context.WithCancel(raisable)
	defer cancel()
	names := []string{"background 1", "raised", "background 2", "never raised", "foreground"}
	qs := []<-chan func(){
		queueHold(t, bg, l),
		queueHold(t, derived, l),
		queueHold(t, bg, l),
		queueHold(t, remote.Raisable(bg), l),
		queueHold(t, remote.Foreground(bg), l),
	}
	remote.Raise(raisable, l)
	remote.Raise(raisable, l) // a second time changes nothing
	if !remote.IsForeground(derived) {
		t.Error("the raised context isn't in the foreground")
	}
	if w := l.Waiting(); w != len(qs) {
		t.Fatalf("%d calls waiting after Raise, want %d", w, len(qs))
	}
	for _, w := range []string{"foreground", "raised", "background 1", "background 2", "never raised"} {
		release()
		var name string
		name, release = next(t, names, qs...)
		if name != w {
			t.Fatalf("%s got the slot, want %s", name, w)
		}
	}
	release()
	if n, w := l.InFlight(), l.Waiting(); n != 0 || w != 0 {
		t.Fatalf("%d slots taken, %d waiting; want 0 and 0", n, w)
	}
}

// A context raised before its call asks for a slot queues in the
// foreground, whether or not the remote it was raised for is limited.
func TestRaiseBeforeWaiting(t *testing.T) {
	bg := context.Background()
	l := remote.NewLimited(remotetest.New(), 1)
	for _, r := range []remote.Remote{l, remotetest.New()} {
		_, release, err := remote.Hold(bg, l)
		if err != nil {
			t.Fatal(err)
		}
		ctx := remote.Raisable(bg)
		remote.Raise(ctx, r)
		b := queueHold(t, bg, l)
		f := queueHold(t, ctx, l)
		release()
		name, release := next(t, []string{"background", "raised"}, b, f)
		if name != "raised" {
			t.Fatalf("%s got the slot, want raised", name)
		}
		release()
		(<-b)()
	}
	remote.Raise(bg, l) // not raisable: nothing happens
	if remote.IsForeground(bg) {
		t.Error("Raise put a context that isn't raisable in the foreground")
	}
	if !remote.IsForeground(remote.Raisable(remote.Foreground(bg))) {
		t.Error("Raisable took a context out of the foreground")
	}
}

// A raised call that gives up waiting leaves the queue it was moved to.
func TestRaisedCallGivesUp(t *testing.T) {
	l := remote.NewLimited(remotetest.New(), 1)
	bg := context.Background()
	_, release, err := remote.Hold(bg, l)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(remote.Raisable(bg))
	gaveUp := make(chan error, 1)
	go func() {
		_, _, err := remote.Hold(ctx, l)
		gaveUp <- err
	}()
	waitFor(t, "the call to wait", func() bool { return l.Waiting() == 1 })
	b := queueHold(t, bg, l)
	remote.Raise(ctx, l)
	cancel()
	if err := <-gaveUp; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled Hold: %v", err)
	}
	if w := l.Waiting(); w != 1 {
		t.Fatalf("%d calls waiting, want 1", w)
	}
	release()
	(<-b)()
	if n, w := l.InFlight(), l.Waiting(); n != 0 || w != 0 {
		t.Fatalf("%d slots taken, %d waiting; want 0 and 0", n, w)
	}
}

// Background calls run when no foreground call is waiting, including
// when the only foreground call gave up waiting.
func TestLimitedBackgroundRunsWithoutForeground(t *testing.T) {
	l := remote.NewLimited(remotetest.New(), 1)
	bg := context.Background()
	_, release, err := remote.Hold(bg, l)
	if err != nil {
		t.Fatal(err)
	}
	b := queueHold(t, bg, l)
	fctx, cancel := context.WithCancel(remote.Foreground(bg))
	gaveUp := make(chan error, 1)
	go func() {
		_, _, err := remote.Hold(fctx, l)
		gaveUp <- err
	}()
	waitFor(t, "the foreground call to wait", func() bool { return l.Waiting() == 2 })
	cancel()
	if err := <-gaveUp; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled foreground Hold: %v", err)
	}
	if w := l.Waiting(); w != 1 {
		t.Fatalf("%d calls waiting after the foreground one gave up, want 1", w)
	}
	release()
	_, release = next(t, []string{"background"}, b)
	release()
	if n, w := l.InFlight(), l.Waiting(); n != 0 || w != 0 {
		t.Fatalf("%d slots taken, %d waiting; want 0 and 0", n, w)
	}

	// With no slot taken, a background call doesn't wait at all.
	if _, err := l.Stat(bg, "missing"); !errors.Is(err, remote.ErrNotFound) {
		t.Fatalf("Stat: %v", err)
	}
}

// Many callers of both kinds, some giving up or raised at any moment,
// never take more than the limit and leave no slot taken (run with -race).
func TestLimitedPriorityStress(t *testing.T) {
	f := remotetest.New()
	f.AddDir("d")
	g := newGate()
	f.SetFault(g.hook)
	l := remote.NewLimited(f, 3)
	close(g.release)
	var wg sync.WaitGroup
	for i := range 200 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx := context.Background()
			if i%2 == 0 {
				ctx = remote.Foreground(ctx)
			}
			if i%5 == 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, time.Duration(i%3)*time.Microsecond)
				defer cancel()
			}
			if i%3 == 0 {
				ctx = remote.Raisable(ctx)
				wg.Go(func() { remote.Raise(ctx, l) })
			}
			l.List(ctx, "d")
		}()
	}
	wg.Wait()
	if p := g.peak(); p > 3 {
		t.Fatalf("%d calls ran at once, limit 3", p)
	}
	if n, w := l.InFlight(), l.Waiting(); n != 0 || w != 0 {
		t.Fatalf("%d slots taken, %d waiting; want 0 and 0", n, w)
	}
}
