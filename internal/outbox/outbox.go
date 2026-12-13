// Package outbox sends local changes to the remote (PLAN.md §8.5, §8.6).
//
// The outbox is a persistent queue in the metadata DB. One worker runs its
// ops one at a time, in order per path (store.ReadyOp): an op waits for
// every earlier op on its paths, their ancestors or descendants, so each
// path on the remote goes through the same sequence of changes as in the
// local directory, while a change the remote keeps refusing holds only the
// changes that depend on it. Nothing runs while the connectivity
// monitor says the remote is offline; failed ops are retried with backoff,
// and survive restarts. An op is never given up: dropping it would lose a
// local change without a trace, since the remote would never see it. Every
// op is idempotent (a rename or delete whose source is already gone counts
// as done), because after a crash the op that was running runs again.
package outbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path"
	"sync/atomic"
	"time"

	"github.com/PaulTrampert/fetchmount/internal/activity"
	"github.com/PaulTrampert/fetchmount/internal/conn"
	"github.com/PaulTrampert/fetchmount/internal/node"
	"github.com/PaulTrampert/fetchmount/internal/pause"
	"github.com/PaulTrampert/fetchmount/internal/remote"
	"github.com/PaulTrampert/fetchmount/internal/service"
	"github.com/PaulTrampert/fetchmount/internal/store"
)

// ErrStalled is returned for an op that made no progress for Timeout.
var ErrStalled = errors.New("outbox: remote operation made no progress")

// busyRetry is how soon a conflict on a file open for writing is retried.
var busyRetry = 5 * time.Second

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
	// ReportAfter is how many failures, while the remote is online, an op
	// may have before it is logged as an error (once). Before that each
	// failure is a warning, after it only an info line. The op is still
	// retried: ops are never given up.
	ReportAfter int
	// Backoff is the delay before retry number attempt (1, 2, …).
	Backoff func(attempt int) time.Duration
	// Activity, if set, records ops as they run (the syncing and error
	// statuses).
	Activity *activity.Tracker
	// Pause, if set, holds the queue while paused.
	Pause *pause.Gate
	// Relist, if set, asks for remote directory dir to be listed again
	// soon (a delete that was refused left the file there).
	Relist func(dir string)
	// FullRetry is how long an upload refused for a full account waits
	// before it is tried again (PLAN.md M7b); Sync Now tries at once.
	FullRetry time.Duration

	wake chan struct{}
	full atomic.Bool
	// slowUntil (Unix nanoseconds) is when the wait the remote last asked
	// for is over: no op runs before then.
	slowUntil atomic.Int64
	// syncNows counts Sync Now requests (RetryNow). An op that is running
	// when one comes isn't made due by it (it is not waiting yet), so the
	// op's failure is put back due at once instead of after its backoff
	// if the count changed while it ran (#139).
	syncNows atomic.Uint64
}

// Full reports whether the last upload was refused because the remote's
// account is full (until one succeeds).
func (w *Worker) Full() bool { return w.full.Load() }

// quotaFull reports whether err says the remote's account is full.
func (w *Worker) quotaFull(err error) bool {
	q, ok := w.r.(remote.QuotaReporter)
	return ok && q.QuotaFull(err)
}

// New returns a worker; call Run to start it.
func New(db *store.DB, r remote.Remote, nodes *node.Manager, c *conn.Monitor, timeout time.Duration, log *slog.Logger) *Worker {
	return &Worker{
		db: db, r: r, nodes: nodes, conn: c, log: log,
		Timeout:     timeout,
		ReportAfter: quickAttempts,
		FullRetry:   15 * time.Minute,
		Backoff:     DefaultBackoff,
		wake:        make(chan struct{}, 1),
	}
}

// quickAttempts is how many failures DefaultBackoff retries within a
// minute: about 4 minutes in all, which rides out a remote's short glitch.
const quickAttempts = 10

// MaxBackoff is the longest wait between two tries of a failing op.
const MaxBackoff = time.Hour

// DefaultBackoff is the delay before retry number attempt of a failing op.
// The first quickAttempts retries wait 1 s, doubling to 1 minute, as most
// failures are short. After that the change is likely to keep failing
// (rejected by the remote until someone fixes something), so the wait keeps
// doubling, from 2 minutes up to MaxBackoff: a change the remote never takes
// costs it one try an hour, which is about as long as a fix (freeing space,
// a permission) may take to be noticed without Sync Now.
func DefaultBackoff(attempt int) time.Duration {
	if attempt <= quickAttempts {
		return min(time.Second<<max(attempt-1, 0), time.Minute)
	}
	return min(time.Minute<<min(attempt-quickAttempts, 7), MaxBackoff)
}

// Wake tells the worker the outbox changed.
func (w *Worker) Wake() {
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

// RetryNow tries waiting ops at once (Sync Now): after a failure, however
// long it has been failing, or while the remote is full.
func (w *Worker) RetryNow(ctx context.Context) error {
	// Counted before the queue is made due: an op that is running now
	// isn't, and retryOp sees the count when it puts that op back.
	w.syncNows.Add(1)
	w.slowUntil.Store(0)
	if err := w.db.RetryAllNow(ctx); err != nil {
		return err
	}
	w.Wake()
	return nil
}

// Run processes the outbox until ctx ends.
func (w *Worker) Run(ctx context.Context) {
	if err := w.db.ResetRunning(ctx); err != nil {
		w.log.Error("outbox: resetting running ops", "err", err)
	}
	// A restart is often how a user tries to fix things: like Sync Now, it
	// tries failed ops again at once rather than when their backoff says.
	if err := w.db.RetryFailedNow(ctx); err != nil {
		w.log.Error("outbox: making ops due", "err", err)
	}
	for ctx.Err() == nil {
		if paused, changed := w.Pause.Watch(); paused {
			select {
			case <-changed:
			case <-ctx.Done():
			}
			continue
		}
		if w.conn != nil {
			if st, changed := w.conn.Watch(); st.Down() {
				select {
				case <-changed:
				case <-ctx.Done():
				}
				continue
			}
		}
		// The remote asked the whole client to slow down, not just the op
		// it refused: the others would be refused the same way, so none
		// runs until the wait is over (as when ops ran strictly in order).
		if d := time.Until(time.Unix(0, w.slowUntil.Load())); d > 0 {
			w.sleep(ctx, d)
			continue
		}
		// Ops still run one at a time: per-path order lets a later op
		// overtake a failing one, not run beside it, so the remote never
		// sees two of our writes at once.
		op, err := w.db.ReadyOp(ctx, time.Now(), store.Order{
			FoldCase:    w.r.Traits().CaseInsensitive,
			HoldUploads: w.Full(),
		})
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
		if err := w.db.ClaimOp(ctx, op); err != nil {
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
	syncNows := w.syncNows.Load()
	w.Activity.Start(op.NodeID)
	err := w.run(ctx, op)
	ev := activity.Event{Kind: eventKind(op.Kind), Path: op.Path, To: op.Path2}
	if err == nil {
		w.Activity.Finish(op.NodeID, ev, false)
		if op.Attempts > 0 {
			log = log.With("failures", op.Attempts)
		}
		log.Info("synced", "took", time.Since(start).Round(time.Millisecond))
		return
	}
	if ctx.Err() != nil || errors.Is(err, node.ErrBusy) {
		w.Activity.Abandon(op.NodeID)
	}
	if ctx.Err() != nil {
		return // shutting down; the op runs again at the next start
	}
	if errors.Is(err, node.ErrBusy) {
		// A conflict, but the file is open for writing: not a failure.
		log.Info("conflict waits for the file to be closed")
		if err := w.db.RetryOp(ctx, op.ID, op.Attempts, time.Now().Add(busyRetry), err.Error()); err != nil {
			log.Error("outbox: recording failure", "err", err)
		}
		// Closing the file makes the op due (CloseWriter). If it was
		// closed before the op was put back, nothing did (#86).
		if !w.nodes.Writing(op.NodeID) {
			if err := w.db.RetryBusyNow(ctx, op.NodeID, node.ErrBusy.Error()); err != nil {
				log.Error("outbox: recording failure", "err", err)
			}
		}
		return
	}
	if d, ok := remote.ThrottleOf(err); ok {
		// The remote asked to slow down: wait as asked (or as the backoff
		// says), without counting it against the change. Not the file's
		// error either: the app shows the remote as throttled.
		w.report(err)
		w.Activity.Abandon(op.NodeID)
		d = max(d, w.Backoff(op.Attempts+1))
		w.slowUntil.Store(time.Now().Add(d).UnixNano())
		log.Info("the remote asked to slow down; will retry", "in", d)
		if err := w.db.RetryOp(ctx, op.ID, op.Attempts, time.Now().Add(d), err.Error()); err != nil {
			log.Error("outbox: recording failure", "err", err)
		}
		return
	}
	if w.quotaFull(err) {
		// Not the change's fault, and not counted against it: it waits
		// for space, and is the file's error meanwhile. While full, the
		// other uploads wait behind it (they would fail the same way), but
		// deletes and other ops still run (store.Order.HoldUploads). The
		// remote answered: it's online.
		if !w.Full() {
			log.Warn("the remote is full; uploads wait for space", "err", err)
		}
		w.full.Store(true)
		w.report(nil)
		ev.Err = "the remote is full: " + err.Error()
		w.Activity.Finish(op.NodeID, ev, true)
		w.retryOp(ctx, log, op, op.Attempts, time.Now().Add(w.FullRetry), err, syncNows)
		return
	}
	// Only failures while the remote is reachable count against the
	// change: those aren't about connectivity. (Reporting the failure makes
	// the monitor re-check, so look first.) A refused sign-in isn't about
	// the change either: the monitor turns it into AuthFailed. Counting
	// the others would make the change wait longer once the remote is back.
	online := (w.conn == nil || !w.conn.State().Down()) && !remote.IsAuthError(err)
	if w.conn != nil {
		w.conn.Report(err)
	}
	attempts := op.Attempts
	if online {
		attempts++
		// A failure while offline is shown as being offline.
		ev.Err = err.Error()
		w.Activity.Finish(op.NodeID, ev, true)
	} else {
		w.Activity.Abandon(op.NodeID)
	}
	// Never given up, however often it fails: the op stays queued, holding
	// the later ops on its paths (keeping their order) but not the others.
	// It is retried with its own backoff, which keeps a change the remote
	// always refuses down to one try per MaxBackoff: n changes failing
	// independently cost the remote n tries an hour. The file shows the
	// error meanwhile, and Sync Now or a restart tries them all at once.
	d := w.Backoff(max(attempts, 1))
	switch {
	case online && attempts == w.ReportAfter:
		log.Error("a change keeps failing; it waits in the queue and is retried less often (Sync Now retries it at once)",
			"attempts", attempts, "in", d, "err", err)
	case attempts >= w.ReportAfter:
		log.Info("sync still failing; will retry", "attempt", attempts, "in", d, "err", err)
	default:
		log.Warn("sync failed; will retry", "attempt", attempts, "in", d, "err", err)
	}
	w.retryOp(ctx, log, op, attempts, time.Now().Add(d), err, syncNows)
}

// retryOp puts failed op back in the queue, to run again after notBefore,
// or at once if Sync Now was asked for since syncNows was read, when the op
// was about to run. Sync Now makes only waiting ops due, and the op was
// running then: without this, a Sync Now that came while it ran (or just
// after its error showed, which is before this) did nothing for it, and it
// waited its whole backoff, up to MaxBackoff (#139).
//
// The count is read again after the op is put back: RetryNow counts before
// it makes the waiting ops due, so a Sync Now either finds the op waiting
// or has been counted by then.
func (w *Worker) retryOp(ctx context.Context, log *slog.Logger, op *store.Op, attempts int, notBefore time.Time, cause error, syncNows uint64) {
	if w.syncNows.Load() != syncNows {
		notBefore = time.Time{}
	}
	if err := w.db.RetryOp(ctx, op.ID, attempts, notBefore, cause.Error()); err != nil {
		log.Error("outbox: recording failure", "err", err)
		return
	}
	if !notBefore.IsZero() && w.syncNows.Load() != syncNows {
		if err := w.db.RetryOp(ctx, op.ID, attempts, time.Time{}, cause.Error()); err != nil {
			log.Error("outbox: recording failure", "err", err)
		}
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
		if op.Kind == store.OpDelete {
			if done, err := w.checkDelete(ctx, op); done || err != nil {
				return err
			}
		}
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
		return w.nodes.OpDone(ctx, op)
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
	if !op.Touched {
		if done, err := w.checkUpload(ctx, op, snap); done || err != nil {
			snap.Close()
			return err
		}
		// From here on, the remote may hold part of this upload.
		if err := w.db.TouchOp(ctx, op.ID); err != nil {
			snap.Close()
			return err
		}
	}
	var entry store.Entry
	err = w.call(ctx, func(ctx context.Context, progress func()) error {
		defer snap.Close()
		in := &progressReader{r: snap, progress: progress}
		if cr, ok := w.r.(remote.ConditionalRemote); ok {
			if base, ok := uploadBase(snap); ok {
				var err error
				entry, err = cr.PutIf(ctx, service.Upload{
					Path: op.Path, Content: in, Size: snap.Size, MTime: snap.MTime,
					Hash: snap.Hash, Base: base,
				})
				if !errors.Is(err, service.ErrNotSupported) {
					return err
				}
				if _, err := snap.Seek(0, io.SeekStart); err != nil {
					return err
				}
			}
		}
		var err error
		entry, err = w.r.Put(ctx, op.Path, in, snap.Size, snap.MTime)
		return err
	})
	if errors.Is(err, service.ErrChanged) {
		// Someone changed the file between the check and the upload,
		// and the remote refused it: check again, which makes it a
		// conflict (or finds it done).
		w.log.Info("the remote file changed during the upload; checking again", "path", op.Path)
		w.report(nil)
		return w.recheckUpload(ctx, op)
	}
	if err != nil {
		return err
	}
	w.report(nil)
	w.full.Store(false)
	v := store.Version{Hash: snap.Hash, ETag: entry.RemoteID, Size: snap.Size, MTime: entry.MTime}
	if entry.Hash != "" {
		v.Hash = entry.Hash
	}
	if v.MTime.IsZero() {
		v.MTime = snap.MTime
	}
	return w.nodes.UploadDone(ctx, op, snap.Seq, v)
}

// uploadBase returns the condition for uploading snap (see
// remote.ConditionalRemote): the version its content was based on, or ""
// for a new file. It reports false if that isn't known by hash.
func uploadBase(snap *node.Snapshot) (string, bool) {
	switch {
	case !snap.OnRemote:
		return "", true
	case snap.Expect != nil && snap.Expect.Hash != "":
		return snap.Expect.Hash, true
	}
	return "", false
}

// recheckUpload runs checkUpload for op again, after a conditional upload
// found the remote file changed. If that finds nothing to do about it
// (the change was undone meanwhile), the upload is tried again later.
func (w *Worker) recheckUpload(ctx context.Context, op *store.Op) error {
	snap, err := w.nodes.Snapshot(ctx, op.NodeID, w.r.HashType())
	if errors.Is(err, node.ErrNothingToUpload) {
		return w.db.FinishOp(ctx, op.ID)
	}
	if err != nil {
		return err
	}
	defer snap.Close()
	done, err := w.checkUpload(ctx, op, snap)
	if err != nil || done {
		return err
	}
	return fmt.Errorf("outbox: %w; trying again", service.ErrChanged)
}

// stat looks at the remote path p.
func (w *Worker) stat(ctx context.Context, p string) (store.Entry, error) {
	var e store.Entry
	err := w.call(ctx, func(ctx context.Context, _ func()) error {
		var err error
		e, err = w.r.Stat(ctx, p)
		return err
	})
	if err == nil || errors.Is(err, remote.ErrNotFound) {
		w.report(nil)
	}
	return e, err
}

// checkUpload looks for a conflict before upload op sends snap (PLAN.md
// §9): the remote should still have the version the local content was
// based on, or nothing if it never had the file. It reports done if the
// op needs no upload: the remote already has this content (an earlier
// attempt got through before a crash), or a conflict was resolved by
// keeping both versions.
//
// A retry of an upload that may have started writing (Touched) isn't
// checked: it can't tell its own partial write from someone else's.
func (w *Worker) checkUpload(ctx context.Context, op *store.Op, snap *node.Snapshot) (bool, error) {
	cur, err := w.stat(ctx, op.Path)
	if errors.Is(err, remote.ErrNotFound) {
		if !snap.OnRemote {
			return false, nil
		}
		// Changed here, deleted there: the change wins and is uploaded
		// again, into its directory, which may be gone too.
		if _, err := w.nodes.RemoteDeleted(ctx, op); err != nil {
			return false, err
		}
		if dir := path.Dir(op.Path); dir != "." {
			return false, w.call(ctx, func(ctx context.Context, _ func()) error { return w.r.Mkdir(ctx, dir) })
		}
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if cur.Kind != store.KindFile {
		return false, fmt.Errorf("outbox: a %s is in the way on the remote", cur.Kind)
	}
	prec := w.r.Precision()
	rv := cur.Version()
	switch {
	case rv.Same(snap.Version(), prec):
		w.log.Info("the remote already has this content", "path", op.Path)
		v := rv
		if v.Hash == "" {
			v.Hash = snap.Hash
		}
		return true, w.nodes.UploadDone(ctx, op, snap.Seq, v)
	case snap.OnRemote && (snap.Expect == nil || rv.Same(*snap.Expect, prec)):
		return false, nil
	}
	// Changed on both sides (or created on both sides): keep both.
	if _, err := w.nodes.BothChanged(ctx, op, rv); err != nil {
		return false, err
	}
	return true, nil
}

// checkDelete looks for a conflict before delete op runs: if someone
// changed the file on the remote since the local copy was deleted, it
// isn't deleted (PLAN.md §9). It reports done if the op needs nothing
// more.
func (w *Worker) checkDelete(ctx context.Context, op *store.Op) (bool, error) {
	if op.Expect == nil {
		return false, nil
	}
	cur, err := w.stat(ctx, op.Path)
	if errors.Is(err, remote.ErrNotFound) {
		w.log.Info("nothing to do on the remote", "op", op.Kind, "path", op.Path)
		return true, w.nodes.OpDone(ctx, op)
	}
	if err != nil {
		return false, err
	}
	rv := cur.Version()
	if cur.Kind != store.KindFile || rv.Same(*op.Expect, w.r.Precision()) {
		return false, nil
	}
	if _, err := w.nodes.LocalDeleted(ctx, op, rv); err != nil {
		return false, err
	}
	if w.Relist != nil {
		dir := path.Dir(op.Path)
		if dir == "." {
			dir = ""
		}
		w.Relist(dir)
	}
	return true, nil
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
	// The slot of the remote's limit on operations in flight (#109) comes
	// first: time spent waiting for one isn't the call going quiet. It is
	// given back when fn returns, or as soon as the call is given up on
	// (#136), so that a call stuck in rclone doesn't keep it.
	ctx, release, err := remote.Hold(ctx, w.r)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var wd *time.Timer
	wd = time.AfterFunc(time.Hour, func() {
		if w.conn != nil && w.conn.State() == conn.Throttled {
			// rclone waiting as the remote asked: not stuck.
			wd.Reset(w.Timeout)
			return
		}
		cancel(ErrStalled)
		remote.Abandon(ctx)
	})
	wd.Reset(w.Timeout) // armed once wd is set, which the func reads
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
		defer release()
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

// Seek lets a conditional upload resume (service.Reader).
func (p *progressReader) Seek(offset int64, whence int) (int64, error) {
	s, ok := p.r.(io.Seeker)
	if !ok {
		return 0, errors.New("outbox: content can't seek")
	}
	return s.Seek(offset, whence)
}

// eventKind names op kind k in activity events.
func eventKind(k store.OpKind) activity.Kind {
	switch k {
	case store.OpUpload:
		return activity.Upload
	case store.OpMkdir:
		return activity.Mkdir
	case store.OpMove:
		return activity.Move
	default:
		return activity.Delete
	}
}
