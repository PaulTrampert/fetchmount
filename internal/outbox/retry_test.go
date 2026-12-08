package outbox

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PaulTrampert/fetchmount/internal/activity"
	"github.com/PaulTrampert/fetchmount/internal/remote/remotetest"
	"github.com/PaulTrampert/fetchmount/internal/store"
)

// attempted waits until the op at the head of the outbox has failed at
// least n times, and returns it.
func (e *env) attempted(t *testing.T, n int) *store.Op {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		op, err := e.db.NextOp(context.Background())
		if err == nil && op.Attempts >= n && !op.Running {
			return op
		}
		if time.Now().After(deadline) {
			t.Fatalf("head of the outbox after 5 s: %+v, %v", op, err)
		}
		time.Sleep(time.Millisecond)
	}
}

// A change that fails for far longer than the old give-up point (#76) is
// kept, and goes through once the fault clears; an unrelated change queued
// behind it doesn't wait for it (#79). Every kind of op.
func TestNeverGivesUp(t *testing.T) {
	for _, tc := range []struct {
		name  string
		fault string
		fp    string // the path the fault hook sees
		op    func(*testing.T, *env) store.Op
		done  func(*env) bool
	}{
		{"upload", remotetest.OpPut, "new.txt",
			func(t *testing.T, e *env) store.Op {
				return store.Op{Kind: store.OpUpload, NodeID: e.file(t, "new.txt", "data"), Path: "new.txt"}
			},
			func(e *env) bool { c, _ := e.r.Content("new.txt"); return c == "data" }},
		{"mkdir", remotetest.OpMkdir, "d",
			func(*testing.T, *env) store.Op { return store.Op{Kind: store.OpMkdir, Path: "d"} },
			func(e *env) bool { return e.r.HasDir("d") }},
		{"delete", remotetest.OpDelete, "old.txt",
			func(*testing.T, *env) store.Op { return store.Op{Kind: store.OpDelete, Path: "old.txt"} },
			func(e *env) bool { _, ok := e.r.Content("old.txt"); return !ok }},
		{"move", remotetest.OpMove, "old.txt -> moved.txt",
			func(*testing.T, *env) store.Op {
				return store.Op{Kind: store.OpMove, Path: "old.txt", Path2: "moved.txt"}
			},
			func(e *env) bool { c, _ := e.r.Content("moved.txt"); return c == "old" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := setup(t)
			e.w.ReportAfter = 3
			var fail atomic.Bool
			fail.Store(true)
			e.r.SetFault(func(ctx context.Context, op, p string) error {
				if op == tc.fault && p == tc.fp && fail.Load() {
					return errors.New("permission denied")
				}
				return nil
			})
			e.run(t)
			e.enqueue(t, tc.op(t, e), store.Op{Kind: store.OpMkdir, Path: "after"})
			until(t, "the change behind the failing one ran", func() bool { return e.r.HasDir("after") })
			e.attempted(t, 10)
			if ops, _ := e.db.Outbox(context.Background()); len(ops) != 1 {
				t.Fatalf("queue %+v: a failing change was dropped", ops)
			}
			fail.Store(false)
			e.drained(t)
			if !tc.done(e) || !e.r.HasDir("after") {
				t.Errorf("done %v, after %v", tc.done(e), e.r.HasDir("after"))
			}
		})
	}
}

// After a long failure, the change waits long between tries; Sync Now
// tries it at once, and that clears the file's error.
func TestSyncNowAfterLongFailure(t *testing.T) {
	e := setup(t)
	act := activity.New()
	e.w.Activity = act
	e.w.ReportAfter = 3 // past the old give-up point
	e.w.Backoff = func(a int) time.Duration {
		if a < 3 {
			return 10 * time.Millisecond
		}
		return time.Hour
	}
	var fail atomic.Bool
	fail.Store(true)
	e.r.SetFault(func(ctx context.Context, op, p string) error {
		if op == remotetest.OpPut && fail.Load() {
			return errors.New("server error")
		}
		return nil
	})
	id := e.file(t, "new.txt", "data")
	e.run(t)
	e.enqueue(t, store.Op{Kind: store.OpUpload, NodeID: id, Path: "new.txt"})
	op := e.attempted(t, 3)
	if time.Until(op.NotBefore) < 30*time.Minute {
		t.Fatalf("next try at %v", op.NotBefore)
	}
	if _, ok := act.Failed(id); !ok {
		t.Error("not the file's error")
	}
	fail.Store(false)
	time.Sleep(50 * time.Millisecond)
	if _, ok := e.r.Content("new.txt"); ok {
		t.Fatal("tried again before its backoff was over")
	}
	// Done at all means done at once: the backoff left is about an hour.
	if err := e.w.RetryNow(context.Background()); err != nil {
		t.Fatal(err)
	}
	e.settled(t, act)
	if c, _ := e.r.Content("new.txt"); c != "data" {
		t.Errorf("remote %q", c)
	}
	if _, ok := act.Failed(id); ok {
		t.Error("the error stayed")
	}
}

// Sync Now while a change is being sent, which then fails, tries it again
// at once rather than after its backoff. Sync Now makes only waiting ops
// due, and this one was running: it used to wait its whole backoff, and a
// Sync Now the moment its error showed was lost the same way (#139).
func TestSyncNowWhileRunning(t *testing.T) {
	for _, full := range []bool{false, true} {
		name := map[bool]string{false: "error", true: "full"}[full]
		t.Run(name, func(t *testing.T) {
			e := setup(t)
			act := activity.New()
			e.w.Activity = act
			e.w.Backoff = func(int) time.Duration { return time.Hour }
			e.w.FullRetry = time.Hour
			e.r.Full.Store(full)
			started, release := make(chan struct{}), make(chan struct{})
			var calls atomic.Int32
			e.r.SetFault(func(ctx context.Context, op, p string) error {
				if op != remotetest.OpPut {
					return nil
				}
				if calls.Add(1) == 1 {
					close(started)
					<-release
					if !full {
						return errors.New("server error")
					}
					return nil // fails with ErrFull
				}
				e.r.Full.Store(false)
				return nil
			})
			id := e.file(t, "new.txt", "data")
			e.run(t)
			e.enqueue(t, store.Op{Kind: store.OpUpload, NodeID: id, Path: "new.txt"})
			<-started
			if err := e.w.RetryNow(context.Background()); err != nil {
				t.Fatal(err)
			}
			close(release)
			e.settled(t, act)
			if c, _ := e.r.Content("new.txt"); c != "data" || calls.Load() != 2 {
				t.Errorf("remote %q after %d tries", c, calls.Load())
			}
			if _, ok := act.Failed(id); ok {
				t.Error("the error stayed")
			}
		})
	}
}

// Sync Now the moment a failing change's error shows, before the change
// is put back with its backoff, tries it again at once. This is the window
// #139's flaky test hit: the status read "error", Sync Now found the op
// still running and skipped it, and the backoff was then written over it.
// Activity's OnEvent runs inside Finish, so Sync Now lands in exactly that
// window.
func TestSyncNowWhenErrorShows(t *testing.T) {
	for _, full := range []bool{false, true} {
		name := map[bool]string{false: "error", true: "full"}[full]
		t.Run(name, func(t *testing.T) {
			e := setup(t)
			act := activity.New()
			e.w.Activity = act
			e.w.Backoff = func(int) time.Duration { return time.Hour }
			e.w.FullRetry = time.Hour
			e.r.Full.Store(full)
			var calls atomic.Int32
			e.r.SetFault(func(ctx context.Context, op, p string) error {
				if op != remotetest.OpPut {
					return nil
				}
				if calls.Add(1) == 1 {
					if !full {
						return errors.New("server error")
					}
					return nil // fails with ErrFull
				}
				e.r.Full.Store(false)
				return nil
			})
			var once sync.Once
			syncNow := make(chan error, 1)
			act.OnEvent = func(ev activity.Event) {
				if ev.Err != "" {
					once.Do(func() { syncNow <- e.w.RetryNow(context.Background()) })
				}
			}
			id := e.file(t, "new.txt", "data")
			e.run(t)
			e.enqueue(t, store.Op{Kind: store.OpUpload, NodeID: id, Path: "new.txt"})
			select {
			case err := <-syncNow:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("no failure to Sync Now on")
			}
			e.settled(t, act)
			if c, _ := e.r.Content("new.txt"); c != "data" || calls.Load() != 2 {
				t.Errorf("remote %q after %d tries", c, calls.Load())
			}
			if _, ok := act.Failed(id); ok {
				t.Error("the error stayed")
			}
		})
	}
}

// A failure with no Sync Now since the try began still waits its backoff:
// an earlier Sync Now doesn't carry over to the next failure.
func TestSyncNowBeforeTryDoesNotCarryOver(t *testing.T) {
	e := setup(t)
	e.w.Backoff = func(int) time.Duration { return time.Hour }
	if err := e.w.RetryNow(context.Background()); err != nil {
		t.Fatal(err)
	}
	e.r.SetFault(func(ctx context.Context, op, p string) error {
		if op == remotetest.OpPut {
			return errors.New("server error")
		}
		return nil
	})
	id := e.file(t, "new.txt", "data")
	e.run(t)
	e.enqueue(t, store.Op{Kind: store.OpUpload, NodeID: id, Path: "new.txt"})
	if op := e.attempted(t, 1); time.Until(op.NotBefore) < 30*time.Minute {
		t.Errorf("next try at %v", op.NotBefore)
	}
}

// A restart tries a failing change at once, like Sync Now.
func TestRestartRetriesAtOnce(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.enqueue(t, store.Op{Kind: store.OpMkdir, Path: "d"})
	op, _ := e.db.NextOp(ctx)
	e.db.RetryOp(ctx, op.ID, 20, time.Now().Add(time.Hour), "permission denied")
	e.run(t)
	e.drained(t)
	if !e.r.HasDir("d") {
		t.Error("not run")
	}
}

// A refused sign-in isn't the change's fault: not counted against it, so
// it isn't made to wait longer once the sign-in is fixed.
func TestAuthFailureIsNotCounted(t *testing.T) {
	e := setup(t)
	var calls atomic.Int32
	e.r.SetFault(func(ctx context.Context, op, p string) error {
		if op == remotetest.OpMkdir && calls.Add(1) <= 3 {
			return errors.New("ssh: unable to authenticate")
		}
		return nil
	})
	e.run(t)
	e.enqueue(t, store.Op{Kind: store.OpMkdir, Path: "d"})
	for calls.Load() < 3 {
		time.Sleep(time.Millisecond)
	}
	if op, err := e.db.NextOp(context.Background()); err == nil && op.Attempts != 0 {
		t.Errorf("%d attempts counted", op.Attempts)
	}
	e.drained(t)
}

func TestDefaultBackoff(t *testing.T) {
	if d := DefaultBackoff(1); d != time.Second {
		t.Errorf("first retry after %v", d)
	}
	var total time.Duration
	prev := time.Duration(0)
	for a := 1; a <= 1000; a++ {
		d := DefaultBackoff(a)
		if d < prev || d > MaxBackoff {
			t.Fatalf("attempt %d: %v after %v", a, d, prev)
		}
		if a <= quickAttempts {
			total += d
			if d > time.Minute {
				t.Errorf("attempt %d: %v, over a minute while it may be a glitch", a, d)
			}
		}
		prev = d
	}
	if prev != MaxBackoff {
		t.Errorf("never reaches the ceiling: %v", prev)
	}
	if DefaultBackoff(quickAttempts+6) != MaxBackoff {
		t.Errorf("attempt %d: %v", quickAttempts+6, DefaultBackoff(quickAttempts+6))
	}
	if total > 6*time.Minute {
		t.Errorf("quick retries take %v", total)
	}
}

// A change the remote always refuses is tried no more often than the
// backoff's ceiling allows, and stays queued.
func TestFailingChangeLoadIsBounded(t *testing.T) {
	e := setup(t)
	const ceiling = 80 * time.Millisecond
	ramp := []time.Duration{10 * time.Millisecond, 20 * time.Millisecond, 40 * time.Millisecond}
	e.w.Backoff = func(a int) time.Duration {
		if a <= len(ramp) {
			return ramp[a-1]
		}
		return ceiling
	}
	e.r.SetFault(func(ctx context.Context, op, p string) error {
		if op == remotetest.OpMkdir {
			return errors.New("permission denied")
		}
		return nil
	})
	start := time.Now()
	e.run(t)
	e.enqueue(t, store.Op{Kind: store.OpMkdir, Path: "d"})
	until(t, "the ramp tried", func() bool { return e.r.Calls(remotetest.OpMkdir, "d") >= 1+len(ramp) })
	time.Sleep(10 * ceiling)
	n := e.r.Calls(remotetest.OpMkdir, "d")
	elapsed := time.Since(start)
	// The first try, one per ramp step, then at most one per ceiling.
	if most := 1 + len(ramp) + int(elapsed/ceiling); n > most {
		t.Errorf("%d calls in %v, want at most %d", n, elapsed, most)
	}
	if ops, _ := e.db.Outbox(context.Background()); len(ops) != 1 {
		t.Errorf("queue %+v", ops)
	}
}

// levels counts log records by level.
type levels struct {
	mu sync.Mutex
	n  map[slog.Level]int
}

func (l *levels) Enabled(context.Context, slog.Level) bool { return true }
func (l *levels) Handle(_ context.Context, r slog.Record) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.n[r.Level]++
	return nil
}
func (l *levels) WithAttrs([]slog.Attr) slog.Handler { return l }
func (l *levels) WithGroup(string) slog.Handler      { return l }

func (l *levels) count(lv slog.Level) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.n[lv]
}

// A change that keeps failing is logged as an error once, not on every
// try.
func TestFailingChangeLogsErrorOnce(t *testing.T) {
	e := setup(t)
	h := &levels{n: map[slog.Level]int{}}
	e.w.log = slog.New(h)
	e.w.ReportAfter = 3
	e.r.SetFault(func(ctx context.Context, op, p string) error {
		if op == remotetest.OpMkdir {
			return errors.New("permission denied")
		}
		return nil
	})
	e.run(t)
	e.enqueue(t, store.Op{Kind: store.OpMkdir, Path: "d"})
	e.attempted(t, 10)
	if w, e := h.count(slog.LevelWarn), h.count(slog.LevelError); w != 2 || e != 1 {
		t.Errorf("%d warnings, %d errors; want 2 and 1", w, e)
	}
}
