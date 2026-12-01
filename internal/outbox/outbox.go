// Package outbox sends local changes to the remote (PLAN.md §8.5, §8.6).
//
// The outbox is a persistent queue in the metadata DB. One worker runs its
// ops strictly in order, so the remote goes through the same sequence of
// changes as the local directory. Nothing runs while the connectivity
// monitor says the remote is offline; failed ops are retried with backoff,
// and survive restarts. Every op is idempotent (a rename or delete whose
// source is already gone counts as done), because after a crash the op
// that was running runs again.
package outbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/PaulTrampert/cloud-fs/internal/conn"
	"github.com/PaulTrampert/cloud-fs/internal/node"
	"github.com/PaulTrampert/cloud-fs/internal/remote"
	"github.com/PaulTrampert/cloud-fs/internal/store"
)

// ErrStalled is returned for an op that made no progress for Timeout.
var ErrStalled = errors.New("outbox: remote operation made no progress")

// slowAfter is how long a remote call may go without progress before the
// connectivity monitor is asked to probe.
const slowAfter = 2 * time.Second

// Worker runs the outbox.
type Worker struct {
	db    *store.DB
	r     remote.Remote
	nodes *node.Manager
	conn  *conn.Monitor // may be nil
	log   *slog.Logger

	// Timeout aborts an op that makes no progress for this long.
	Timeout time.Duration
	// MaxAttempts is how often an op is tried while the remote is online
	// before it is given up (logged and dropped).
	MaxAttempts int
	// Backoff is the delay before retry number attempt (1, 2, …).
	Backoff func(attempt int) time.Duration

	wake chan struct{}
}

// New returns a worker; call Run to start it.
func New(db *store.DB, r remote.Remote, nodes *node.Manager, c *conn.Monitor, timeout time.Duration, log *slog.Logger) *Worker {
	return &Worker{
		db: db, r: r, nodes: nodes, conn: c, log: log,
		Timeout:     timeout,
		MaxAttempts: 10,
		Backoff: func(a int) time.Duration {
			return min(time.Second<<min(a-1, 10), time.Minute)
		},
		wake: make(chan struct{}, 1),
	}
}

// Wake tells the worker the outbox changed.
func (w *Worker) Wake() {
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

// Run processes the outbox until ctx ends.
func (w *Worker) Run(ctx context.Context) {
	if err := w.db.ResetRunning(ctx); err != nil {
		w.log.Error("outbox: resetting running ops", "err", err)
	}
	for ctx.Err() == nil {
		if w.conn != nil {
			if st, changed := w.conn.Watch(); st == conn.Offline {
				select {
				case <-changed:
				case <-ctx.Done():
				}
				continue
			}
		}
		op, err := w.db.NextOp(ctx)
		if errors.Is(err, store.ErrNotFound) {
			w.sleep(ctx, -1)
			continue
		}
		if err != nil {
			w.log.Error("outbox: reading the queue", "err", err)
			w.sleep(ctx, time.Second)
			continue
		}
		if d := time.Until(op.NotBefore); d > 0 {
			w.sleep(ctx, d)
			continue
		}
		if err := w.db.ClaimOp(ctx, op.ID); err != nil {
			continue
		}
		w.process(ctx, op)
	}
}

// sleep waits for d (forever if negative), a wake-up, a connectivity
// change or ctx.
func (w *Worker) sleep(ctx context.Context, d time.Duration) {
	var timer <-chan time.Time
	if d >= 0 {
		t := time.NewTimer(d)
		defer t.Stop()
		timer = t.C
	}
	var changed <-chan struct{}
	if w.conn != nil {
		_, changed = w.conn.Watch()
	}
	select {
	case <-timer:
	case <-w.wake:
	case <-changed:
	case <-ctx.Done():
	}
}

// process runs one claimed op and records the outcome.
func (w *Worker) process(ctx context.Context, op *store.Op) {
	log := w.log.With("op", op.Kind, "path", op.Path)
	if op.Path2 != "" {
		log = log.With("to", op.Path2)
	}
	start := time.Now()
	err := w.run(ctx, op)
	if err == nil {
		log.Info("synced", "took", time.Since(start).Round(time.Millisecond))
		return
	}
	if ctx.Err() != nil {
		return // shutting down; the op runs again at the next start
	}
	attempts := op.Attempts + 1
	// Give up only on ops that fail while the remote is reachable: those
	// failures aren't about connectivity. (Reporting the failure makes the
	// monitor re-check, so look first.)
	online := w.conn == nil || w.conn.State() != conn.Offline
	if w.conn != nil {
		w.conn.Report(err)
	}
	if attempts >= w.MaxAttempts && online {
		log.Error("giving up on a change; it will not reach the remote", "attempts", attempts, "err", err)
		if err := w.db.FinishOp(ctx, op.ID); err != nil {
			log.Error("outbox: dropping op", "err", err)
		}
		return
	}
	d := w.Backoff(attempts)
	log.Warn("sync failed; will retry", "attempt", attempts, "in", d, "err", err)
	if err := w.db.RetryOp(ctx, op.ID, attempts, time.Now().Add(d), err.Error()); err != nil {
		log.Error("outbox: recording failure", "err", err)
	}
}

// run performs op on the remote and, on success, completes it.
func (w *Worker) run(ctx context.Context, op *store.Op) error {
	switch op.Kind {
	case store.OpUpload:
		return w.upload(ctx, op)
	case store.OpMkdir:
		if err := w.call(ctx, func(ctx context.Context, _ func()) error { return w.r.Mkdir(ctx, op.Path) }); err != nil {
			return err
		}
		w.report(nil)
		return w.nodes.MkdirDone(ctx, op)
	case store.OpMove, store.OpDelete, store.OpRmdir:
		err := w.call(ctx, func(ctx context.Context, _ func()) error {
			switch op.Kind {
			case store.OpMove:
				return w.r.Move(ctx, op.Path, op.Path2, op.IsDir)
			case store.OpDelete:
				return w.r.Delete(ctx, op.Path)
			default:
				return w.r.Rmdir(ctx, op.Path)
			}
		})
		if errors.Is(err, remote.ErrNotFound) {
			// Already done (we crashed after it), or gone for another
			// reason; either way there's nothing left to do.
			w.log.Info("nothing to do on the remote", "op", op.Kind, "path", op.Path, "err", err)
			err = nil
		}
		if err != nil {
			return err
		}
		w.report(nil)
		return w.db.FinishOp(ctx, op.ID)
	}
	return fmt.Errorf("outbox: unknown op %q", op.Kind)
}

func (w *Worker) upload(ctx context.Context, op *store.Op) error {
	snap, err := w.nodes.Snapshot(ctx, op.NodeID, w.r.HashType())
	if errors.Is(err, node.ErrNothingToUpload) {
		w.log.Debug("nothing to upload", "path", op.Path, "node", op.NodeID)
		return w.db.FinishOp(ctx, op.ID)
	}
	if err != nil {
		return err
	}
	var entry store.Entry
	err = w.call(ctx, func(ctx context.Context, progress func()) error {
		defer snap.Close()
		var err error
		entry, err = w.r.Put(ctx, op.Path, &progressReader{r: snap, progress: progress}, snap.Size, snap.MTime)
		return err
	})
	if err != nil {
		return err
	}
	w.report(nil)
	v := store.Version{Hash: snap.Hash, ETag: entry.RemoteID, Size: snap.Size, MTime: entry.MTime}
	if entry.Hash != "" {
		v.Hash = entry.Hash
	}
	if v.MTime.IsZero() {
		v.MTime = snap.MTime
	}
	return w.nodes.UploadDone(ctx, op, snap.Seq, v)
}

func (w *Worker) report(err error) {
	if w.conn != nil {
		w.conn.Report(err)
	}
}

// call runs fn, which talks to the remote, with a no-progress watchdog:
// fn calls progress whenever it gets anywhere. If the watchdog fires, call
// returns ErrStalled at once, even if fn ignores its context (rclone's sftp
// can hang for minutes on a dead connection); fn's eventual result is then
// discarded.
func (w *Worker) call(ctx context.Context, fn func(ctx context.Context, progress func()) error) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	wd := time.AfterFunc(w.Timeout, func() { cancel(ErrStalled) })
	defer wd.Stop()
	// A call that goes quiet asks for a probe, so a hung connection is
	// noticed long before the timeout.
	slow := time.AfterFunc(slowAfter, func() {
		if w.conn != nil {
			w.conn.Kick()
		}
	})
	defer slow.Stop()
	done := make(chan error, 1)
	go func() {
		done <- fn(ctx, func() {
			wd.Reset(w.Timeout)
			slow.Reset(slowAfter)
		})
	}()
	select {
	case err := <-done:
		if cause := context.Cause(ctx); err != nil && errors.Is(cause, ErrStalled) {
			return fmt.Errorf("%w (%v)", ErrStalled, err)
		}
		return err
	case <-ctx.Done():
		if cause := context.Cause(ctx); errors.Is(cause, ErrStalled) {
			return ErrStalled
		}
		return ctx.Err()
	}
}

// progressReader calls progress after every read that returns data.
type progressReader struct {
	r        io.Reader
	progress func()
}

func (p *progressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	if n > 0 {
		p.progress()
	}
	return n, err
}
