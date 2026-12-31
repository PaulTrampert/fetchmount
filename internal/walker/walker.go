// Package walker builds the stub tree: a parallel breadth-first listing of
// the remote written into the metadata DB (PLAN.md §8.1).
//
// Every directory has a "listed" flag in the DB, so the walk is resumable:
// on start-up all unlisted directories are queued again. Directories that a
// user looks into before the walk reaches them are moved to the front of the
// queue (WaitListed), so browsing works while the first sync is running.
package walker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/PaulTrampert/fetchmount/internal/remote"
	"github.com/PaulTrampert/fetchmount/internal/store"
)

// MetaWalkDone is the meta key set when the initial walk has completed.
const MetaWalkDone = "initial_walk_done"

// Walker lists remote directories into the DB.
type Walker struct {
	db      *store.DB
	r       remote.Remote
	workers int
	log     *slog.Logger

	// Retry policy for background listings that fail.
	MaxAttempts int
	Backoff     func(attempt int) time.Duration
	// MaxRetries is how many times Retry gives a directory that was given
	// up on a new round of attempts. Some directories can never be listed
	// (a OneDrive Personal Vault), and until a refusal can be told apart
	// from a lost connection, each of their failures can make the remote
	// look offline and come back, which calls Retry again.
	MaxRetries int
	// OnListed, if set, is called after each directory's listing is in the
	// DB (the node manager creates the new stubs in the local directory).
	OnListed func(ctx context.Context, dir int64) error
	// OnRefused, if set, is told why listing a directory failed, and
	// reports whether that is as it should be: the directory is locked
	// (node.Manager.ListRefused). It isn't tried again then.
	OnRefused func(ctx context.Context, dir int64, err error) (bool, error)

	mu       sync.Mutex
	cond     *sync.Cond
	urgent   []int64 // LIFO: most recent request first
	normal   []int64 // FIFO: breadth-first
	queued   map[int64]bool
	inflight map[int64]context.Context // each listing's context (remote.Raisable)
	attempts map[int64]int
	given    map[int64]bool // given up on (counted in failed)
	retries  map[int64]int  // rounds Retry has given a directory
	waiters  map[int64][]chan error
	pending  int // queued + in flight + waiting to retry
	failed   int
	done     chan struct{}
	doneSet  bool
	stopped  bool
	ctx      context.Context
	wg       sync.WaitGroup // every goroutine started (Wait)
}

// New returns a walker; call Start to begin.
func New(db *store.DB, r remote.Remote, workers int, log *slog.Logger) *Walker {
	if workers <= 0 {
		workers = 1
	}
	w := &Walker{
		db: db, r: r, workers: workers, log: log,
		MaxAttempts: 5,
		MaxRetries:  3,
		Backoff: func(a int) time.Duration {
			return min(time.Second<<a, time.Minute)
		},
		queued:   map[int64]bool{},
		inflight: map[int64]context.Context{},
		attempts: map[int64]int{},
		given:    map[int64]bool{},
		retries:  map[int64]int{},
		waiters:  map[int64][]chan error{},
		done:     make(chan struct{}),
	}
	w.cond = sync.NewCond(&w.mu)
	return w
}

// Start queues every unlisted directory and starts the workers. Workers run
// until ctx is cancelled; Done is closed once the queue first drains.
func (w *Walker) Start(ctx context.Context) error {
	ids, err := w.db.UnlistedDirs(ctx)
	if err != nil {
		return err
	}
	w.mu.Lock()
	w.ctx = ctx
	for _, id := range ids {
		w.enqueueLocked(id, false)
	}
	w.checkDoneLocked(ctx)
	w.mu.Unlock()
	w.log.Info("walk starting", "unlisted_dirs", len(ids))

	for range w.workers {
		w.wg.Go(func() { w.worker(ctx) })
	}
	w.wg.Go(func() {
		<-ctx.Done()
		w.mu.Lock()
		w.stopped = true
		for id, ws := range w.waiters {
			for _, c := range ws {
				c <- ctx.Err()
			}
			delete(w.waiters, id)
		}
		w.cond.Broadcast()
		w.mu.Unlock()
	})
	return nil
}

// Wait waits until the walker has stopped using the DB, after the context
// given to Start was cancelled (tests). Done isn't enough for that: it is
// closed before the walk's completion is recorded. A listing that ignores
// cancellation holds Wait up.
func (w *Walker) Wait() { w.wg.Wait() }

// Retry queues again every directory that is still unlisted, e.g. those
// that were given up on while the remote was offline. A directory that was
// given up on gets a fresh round of attempts, but only MaxRetries times:
// one that fails every round is left until the next start or until it is
// opened (WaitListed). The watcher's full listings still try it too. It
// does nothing before Start or after the walker stops.
func (w *Walker) Retry() {
	w.mu.Lock()
	ctx, stopped := w.ctx, w.stopped
	w.mu.Unlock()
	if ctx == nil || stopped {
		return
	}
	ids, err := w.db.UnlistedDirs(ctx)
	if err != nil {
		w.log.Error("finding unlisted directories", "err", err)
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	n, kept := 0, 0
	for _, id := range ids {
		if w.queued[id] || w.inflight[id] != nil {
			continue
		}
		if w.given[id] {
			if w.retries[id] >= w.MaxRetries {
				kept++
				continue
			}
			w.retries[id]++
			delete(w.given, id)
			delete(w.attempts, id)
			w.failed--
		}
		w.enqueueLocked(id, false)
		n++
	}
	if n > 0 {
		w.log.Info("retrying unlisted directories", "dirs", n, "still_given_up", kept)
	}
}

// Done is closed when the walk has gone through every directory it knows of
// (some may have failed; see Failed).
func (w *Walker) Done() <-chan struct{} { return w.done }

// Failed returns how many directories could not be listed in the background.
func (w *Walker) Failed() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.failed
}

// WaitListed makes sure directory id is listed, moving it to the front of
// the queue if necessary, and waits until it is or ctx ends.
func (w *Walker) WaitListed(ctx context.Context, id int64) error {
	n, err := w.db.Get(ctx, id)
	if err != nil {
		return err
	}
	if n.Listed {
		return nil
	}
	if !n.IsDir() {
		return fmt.Errorf("walker: node %d is not a directory", id)
	}
	c := make(chan error, 1)
	w.mu.Lock()
	if w.stopped {
		w.mu.Unlock()
		return errors.New("walker: stopped")
	}
	w.waiters[id] = append(w.waiters[id], c)
	if lctx := w.inflight[id]; lctx != nil {
		// The listing may have been started by the background walk and
		// still be queued for a slot of the remote's limit. Now someone
		// waits for it, so it goes ahead of other background work (#163).
		// It isn't moved back if they give up waiting.
		remote.Raise(lctx, w.r)
	} else {
		w.enqueueLocked(id, true)
	}
	w.mu.Unlock()

	select {
	case err := <-c:
		return err
	case <-ctx.Done():
		w.mu.Lock()
		ws := w.waiters[id]
		for i, x := range ws {
			if x == c {
				w.waiters[id] = append(ws[:i], ws[i+1:]...)
				break
			}
		}
		w.mu.Unlock()
		return ctx.Err()
	}
}

// enqueueLocked adds id to a queue. urgent requests jump the queue even if
// id is already queued normally.
func (w *Walker) enqueueLocked(id int64, urgent bool) {
	if urgent {
		w.urgent = append(w.urgent, id)
	} else {
		w.normal = append(w.normal, id)
	}
	if !w.queued[id] {
		w.queued[id] = true
		w.pending++
	}
	w.cond.Signal()
}

// nextLocked pops the next directory to list, skipping stale queue entries,
// and returns it with the context to list it with, derived from ctx.
func (w *Walker) nextLocked(ctx context.Context) (int64, context.Context, bool) {
	for {
		var id int64
		switch {
		case len(w.urgent) > 0:
			id = w.urgent[len(w.urgent)-1]
			w.urgent = w.urgent[:len(w.urgent)-1]
		case len(w.normal) > 0:
			id = w.normal[0]
			w.normal = w.normal[1:]
		default:
			return 0, nil, false
		}
		if w.queued[id] && w.inflight[id] == nil {
			delete(w.queued, id)
			// If someone waits on this listing already (WaitListed: a
			// program opening the folder through the mount), it goes ahead
			// of background calls for a slot of the remote's limit, like a
			// read's download (#137). If someone comes to wait on it later,
			// WaitListed raises it.
			lctx := ctx
			if len(w.waiters[id]) > 0 {
				lctx = remote.Foreground(lctx)
			}
			lctx = remote.Raisable(lctx)
			w.inflight[id] = lctx
			return id, lctx, true
		}
	}
}

func (w *Walker) worker(ctx context.Context) {
	for {
		w.mu.Lock()
		var id int64
		var lctx context.Context
		var ok bool
		for !w.stopped {
			if id, lctx, ok = w.nextLocked(ctx); ok {
				break
			}
			w.cond.Wait()
		}
		if w.stopped {
			w.mu.Unlock()
			return
		}
		w.mu.Unlock()

		err := w.listDir(lctx, id)

		w.mu.Lock()
		delete(w.inflight, id)
		for _, c := range w.waiters[id] {
			c <- err
		}
		delete(w.waiters, id)
		switch {
		case err == nil, ctx.Err() != nil:
			delete(w.attempts, id)
			w.pending--
			if err == nil {
				delete(w.retries, id)
				if w.given[id] {
					delete(w.given, id)
					w.failed--
				}
			}
		default:
			w.attempts[id]++
			a := w.attempts[id]
			if a >= w.MaxAttempts || errors.Is(err, remote.ErrNotFound) || errors.Is(err, store.ErrNotFound) {
				w.log.Warn("listing failed; giving up until next start or access", "node", id, "attempts", a, "err", err)
				if !w.given[id] {
					w.given[id] = true
					w.failed++
				}
				w.pending--
			} else {
				d := w.Backoff(a)
				w.log.Info("listing failed; will retry", "node", id, "attempt", a, "in", d, "err", err)
				time.AfterFunc(d, func() {
					w.mu.Lock()
					defer w.mu.Unlock()
					w.pending-- // re-counted by enqueue (unless already queued)
					if !w.queued[id] && w.inflight[id] == nil {
						w.enqueueLocked(id, false)
					}
					w.checkDoneLocked(ctx)
				})
			}
		}
		w.checkDoneLocked(ctx)
		w.mu.Unlock()
	}
}

func (w *Walker) checkDoneLocked(ctx context.Context) {
	if w.pending > 0 || w.doneSet {
		return
	}
	w.doneSet = true
	// Not once stopped: a retry's timer can get here after the last
	// goroutine has ended, when Wait may have returned.
	if w.failed == 0 && ctx.Err() == nil && !w.stopped {
		// Recorded for status reporting; M2 stores the change token here too.
		w.wg.Go(func() {
			if err := w.db.SetMeta(context.WithoutCancel(ctx), MetaWalkDone, time.Now().UTC().Format(time.RFC3339)); err != nil {
				w.log.Error("recording walk completion", "err", err)
			}
		})
	}
	// After the above, so that a caller who cancels ctx once the walk is
	// done, and then calls Wait, finds its completion recorded.
	close(w.done)
	w.log.Info("walk finished", "failed_dirs", w.failed)
}

// listDir lists one directory and queues its unlisted subdirectories.
func (w *Walker) listDir(ctx context.Context, id int64) error {
	p, err := w.db.RemotePath(ctx, id)
	if err != nil {
		return err
	}
	entries, err := w.r.List(ctx, p)
	if err != nil {
		if w.OnRefused != nil && ctx.Err() == nil {
			if locked, lerr := w.OnRefused(ctx, id, err); lerr != nil || locked {
				return lerr
			}
		}
		return err
	}
	if err := w.db.ApplyListing(ctx, id, entries); err != nil {
		return err
	}
	if w.OnListed != nil {
		if err := w.OnListed(ctx, id); err != nil {
			return err
		}
	}
	kids, err := w.db.Children(ctx, id)
	if err != nil {
		return err
	}
	w.mu.Lock()
	for _, k := range kids {
		if k.IsDir() && !k.Listed && !w.queued[k.ID] && w.inflight[k.ID] == nil {
			w.enqueueLocked(k.ID, false)
		}
	}
	w.mu.Unlock()
	w.log.Debug("listed", "path", p, "entries", len(entries))
	return nil
}
