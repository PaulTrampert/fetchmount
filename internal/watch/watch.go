// Package watch is the remote watcher (PLAN.md §8.7): it finds changes made
// on the remote by others and has the node manager apply them.
//
// Backends with change notifications (Drive, OneDrive, …) are watched
// through them: each notification re-lists the directory it concerns, and
// a full listing runs only every FullInterval as a safety net. Other
// backends (SMB, SFTP, …) are polled with a full listing every
// PollInterval; those whose folder ETags show changes (Nextcloud, ownCloud)
// are polled by listing only the folders with a new ETag (etag.go), and in
// full every FullInterval. Either way a full listing runs at start-up, to
// catch up with changes made while the daemon was down, and a poll whenever
// the remote comes back after one was missed.
//
// A full listing walks the remote tree breadth-first and applies each
// directory as soon as it is listed. Listings never block anyone: they
// run in the background, and the manager applies each one in a single
// short transaction.
package watch

import (
	"context"
	"errors"
	"log/slog"
	"path"
	"sync"
	"sync/atomic"
	"time"

	"github.com/PaulTrampert/fetchmount/internal/conn"
	"github.com/PaulTrampert/fetchmount/internal/node"
	"github.com/PaulTrampert/fetchmount/internal/pause"
	"github.com/PaulTrampert/fetchmount/internal/remote"
	"github.com/PaulTrampert/fetchmount/internal/service"
	"github.com/PaulTrampert/fetchmount/internal/store"
)

// Applier applies remote listings (the node manager).
type Applier interface {
	Gen() uint64
	ApplyRemote(ctx context.Context, dir int64, entries []store.Entry, gen uint64, precision time.Duration) (bool, error)
	// MoveRemote follows a move made on the remote, found by item ID.
	MoveRemote(ctx context.Context, id, parent int64, name string, gen uint64) (bool, error)
	// ListRefused is told why listing directory id failed, and reports
	// whether the directory is now a locked folder's link
	// (store.Node.Locked): that is no failure then.
	ListRefused(ctx context.Context, id int64, cause error) (bool, error)
	// Unlock makes a locked folder an ordinary one, to be listed.
	Unlock(ctx context.Context, id int64) error
}

// Errors returned by Refresh.
var (
	ErrOffline = errors.New("watch: remote is offline")
	ErrPaused  = errors.New("watch: syncing is paused")
)

// Options configures a Watcher.
type Options struct {
	DB    *store.DB
	R     remote.Remote
	Nodes Applier
	// Conn, if set, is the connectivity monitor: nothing is listed while
	// it says offline.
	Conn *conn.Monitor
	// Pause, if set, stops all listing while paused; a full listing runs
	// on resume.
	Pause *pause.Gate
	Log   *slog.Logger
	// PollInterval is how often a backend without change notifications
	// is polled.
	PollInterval time.Duration
	// FullInterval is how often a backend with change notifications, or
	// one polled by folder ETag, is listed in full anyway (0: never, after
	// the first).
	FullInterval time.Duration
	// NotifyInterval is how often rclone checks a backend's change feed.
	NotifyInterval time.Duration
	// Workers is the number of directories listed at once.
	Workers int
	// ListTimeout bounds one directory listing.
	ListTimeout time.Duration
	// Settle is how long change notifications are collected before the
	// directories they name are listed.
	Settle time.Duration
	// RetryDelay is the first delay before a failed full listing is tried
	// again (default 1s); it doubles up to PollInterval (or a minute).
	RetryDelay time.Duration
	// AfterPoll, if set, is called after every poll.
	AfterPoll func(err error)
}

// Watcher watches one remote.
type Watcher struct {
	o Options

	refresh chan chan error
	relist  chan string

	mu     sync.Mutex
	notify bool // the backend's change notifications are in use
	feed   bool // the backend's change feed is in use

	cursor string // the change feed's position (Run's goroutine only)

	// For polling by folder ETag (etag.go); Run's goroutine only, but for
	// lost.
	full     bool            // the next poll must list everything
	lastFull time.Time       // when everything was last listed
	lost     atomic.Bool     // a Relist was dropped
	refused  map[string]bool // folders the last ETag poll couldn't list
}

// New returns a watcher; call Run to start it.
func New(o Options) *Watcher {
	if o.Workers <= 0 {
		o.Workers = 4
	}
	if o.ListTimeout <= 0 {
		o.ListTimeout = time.Minute
	}
	if o.Settle <= 0 {
		o.Settle = 500 * time.Millisecond
	}
	if o.RetryDelay <= 0 {
		o.RetryDelay = time.Second
	}
	if o.NotifyInterval <= 0 {
		o.NotifyInterval = time.Minute
	}
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	return &Watcher{o: o, refresh: make(chan chan error), relist: make(chan string, 64), full: true}
}

// Notifying reports whether the backend's change notifications are used
// (rather than polling).
func (w *Watcher) Notifying() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.notify
}

// Refresh lists the whole remote now and waits until the changes are
// applied (fetchmount refresh). It fails at once while the remote is offline.
func (w *Watcher) Refresh(ctx context.Context) error {
	if w.o.Pause.Paused() {
		return ErrPaused
	}
	if w.offline() {
		return ErrOffline
	}
	done := make(chan error, 1)
	select {
	case w.refresh <- done:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Relist asks for remote directory dir ("" is the root) to be listed again
// soon. It never blocks.
func (w *Watcher) Relist(dir string) {
	select {
	case w.relist <- dir:
	default: // the queue is full: the next poll lists everything
		w.lost.Store(true)
		w.o.Log.Debug("relist queue full; dropping", "dir", dir)
	}
}

func (w *Watcher) offline() bool { return w.o.Conn != nil && w.o.Conn.Offline() }

// Run watches until ctx ends. It starts once ready is closed (the first
// walk is complete).
func (w *Watcher) Run(ctx context.Context, ready <-chan struct{}) {
	select {
	case <-ready:
	case <-ctx.Done():
		return
	}
	// A full listing is due at start-up, unless a change feed's stored
	// cursor says where to resume.
	w.cursor = w.storedCursor(ctx)
	pending := w.cursor == ""

	// Whether the backend has a feed or can notify is only known once
	// connected.
	notifySet := false
	var feedTick <-chan time.Time
	// For a feed that can wait for changes (service.Waiter): once the feed
	// has been read up to a cursor, arm starts a wait from it, and woken
	// says the wait ended. Only the latest cursor counts, so arming again
	// ends the wait before; so do pausing and going offline (disarm),
	// rather than leaving a request open on the remote until it times
	// out. The read on resuming, or on coming back online, arms it again.
	var (
		waiter     service.Waiter
		woken      = make(chan struct{}, 1)
		cancelWait context.CancelFunc
	)
	disarm := func() {
		if cancelWait != nil {
			cancelWait()
			cancelWait = nil
		}
	}
	defer disarm()
	arm := func(cursor string) {
		disarm()
		if waiter == nil || cursor == "" || w.o.Pause.Paused() || w.offline() {
			return
		}
		wctx, cancel := context.WithCancel(ctx)
		cancelWait = cancel
		go w.wait(wctx, waiter, cursor, woken)
	}
	tryNotify := func() {
		if notifySet || w.offline() {
			return
		}
		cf, err := w.changeFeed(ctx)
		if err != nil {
			w.o.Log.Debug("change feed not set up yet", "err", err)
			return
		}
		if cf != nil {
			notifySet = true
			w.mu.Lock()
			w.notify, w.feed = true, true
			w.mu.Unlock()
			t := time.NewTicker(w.o.NotifyInterval)
			context.AfterFunc(ctx, t.Stop)
			feedTick = t.C
			if wt, ok := cf.(service.Waiter); ok {
				waiter = wt
				w.o.Log.Info("waiting on the remote's change feed", "reading it at least every", w.o.NotifyInterval)
				arm(w.cursor)
				return
			}
			w.o.Log.Info("reading the remote's change feed", "every", w.o.NotifyInterval)
			return
		}
		if w.cursor != "" {
			// The remote no longer has a feed: list it after all.
			w.cursor = ""
			pending = true
		}
		n, ok := w.o.R.(remote.Notifier)
		if !ok {
			notifySet = true
			return
		}
		on, err := n.ChangeNotify(ctx, func(p string, dir bool) {
			parent := path.Dir(p)
			if parent == "." {
				parent = ""
			}
			w.Relist(parent)
			if dir {
				w.Relist(p)
			}
		}, w.o.NotifyInterval)
		if err != nil {
			w.o.Log.Debug("change notifications not set up yet", "err", err)
			return
		}
		notifySet = true
		w.mu.Lock()
		w.notify = on
		w.mu.Unlock()
		if on {
			w.o.Log.Info("watching the remote's change notifications")
		} else {
			w.o.Log.Info("polling the remote", "every", w.o.PollInterval)
		}
	}
	tryNotify()

	failures := 0
	var next <-chan time.Time
	schedule := func(err error) {
		if err != nil {
			// Try again later, or as soon as the remote is back.
			failures++
			limit := w.o.PollInterval
			if limit <= 0 || limit > time.Minute {
				limit = time.Minute
			}
			next = time.After(min(w.o.RetryDelay<<min(failures-1, 16), limit))
			return
		}
		failures = 0
		d := w.o.PollInterval
		if w.Notifying() {
			d = w.o.FullInterval
		}
		if d <= 0 {
			next = nil
			return
		}
		next = time.After(d)
	}
	if !pending {
		schedule(nil)
	}
	feedDue := w.cursor != "" // read the feed at once on resuming
	dirs := map[string]bool{}
	var settle <-chan time.Time
	for ctx.Err() == nil {
		var connChanged <-chan struct{}
		if w.o.Conn != nil {
			_, connChanged = w.o.Conn.Watch()
		}
		paused, pauseChanged := w.o.Pause.Watch()
		if pending && !w.offline() && !paused {
			pending, feedDue = false, false
			err := w.nextPoll(ctx)
			if err == nil {
				arm(w.cursor)
			}
			schedule(err)
			continue
		}
		if feedDue && w.isFeed() && !w.offline() && !paused {
			feedDue = false
			if err := w.checkFeed(ctx); errors.Is(err, service.ErrExpired) {
				w.o.Log.Info("the change feed can't resume; listing the remote")
				pending = true
			} else if err != nil {
				w.o.Log.Warn("reading the change feed failed; will try again", "err", err)
			} else {
				arm(w.cursor)
			}
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-next:
			pending = true
		case <-feedTick:
			feedDue = true
		case <-woken:
			feedDue = true
		case done := <-w.refresh:
			if w.o.Pause.Paused() {
				done <- ErrPaused
				continue
			}
			err := w.poll(ctx, true)
			pending = false
			if err == nil {
				arm(w.cursor)
			}
			schedule(err)
			done <- err
		case d := <-w.relist:
			dirs[d] = true
			if settle == nil {
				settle = time.After(w.o.Settle)
			}
		case <-pauseChanged:
			if w.o.Pause.Paused() {
				disarm()
			} else {
				// Catch up with what changed meanwhile.
				if w.isFeed() && w.cursor != "" {
					feedDue = true
				} else {
					pending = true
				}
			}
		case <-settle:
			settle = nil
			if w.offline() || w.o.Pause.Paused() {
				pending, w.full = true, true // the notifications are lost: catch up later
				dirs = map[string]bool{}
				continue
			}
			for d := range dirs {
				if err := w.listFrom(ctx, d); err != nil {
					w.o.Log.Warn("listing a changed directory failed", "dir", d, "err", err)
					pending, w.full = true, true
				}
			}
			dirs = map[string]bool{}
		case <-connChanged:
			if w.offline() {
				disarm()
			}
			tryNotify()
			if w.o.Conn.State() == conn.Online {
				if failures > 0 {
					pending = true
				}
				feedDue = w.isFeed() && w.cursor != ""
			}
		}
	}
}

// waitTimeout is how long one wait on a service.Waiter feed lasts at
// most: the longest Dropbox allows. The feed is read when it ends either
// way, so it is also a slow heartbeat.
const waitTimeout = 8 * time.Minute

// wait waits once on feed wt for changes after cursor (the feed has been
// read up to it), and tells Run on woken when the wait ends, unless ctx
// ended it first: Run ends a wait when it pauses, goes offline, or starts
// a newer one. A wait that fails is not tried again until Run arms one
// after the next read of the feed (at the check interval at the latest),
// so a service that fails at once can't make the watcher spin. Likewise a
// wait that ends at once because the feed has changes Run hasn't read
// yet: Settle passes before Run is told, so a burst of changes is read
// together.
func (w *Watcher) wait(ctx context.Context, wt service.Waiter, cursor string, woken chan<- struct{}) {
	if err := wt.Wait(ctx, cursor, waitTimeout); err != nil {
		if ctx.Err() == nil {
			w.o.Log.Debug("waiting for remote changes failed; reading the feed at the check interval", "err", err)
		}
		return
	}
	t := time.NewTimer(w.o.Settle)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return
	case <-t.C:
	}
	select {
	case woken <- struct{}{}:
	default: // Run will read the feed anyway
	}
}

// isFeed reports whether the remote's change feed is in use.
func (w *Watcher) isFeed() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.feed
}

// nextPoll polls the remote: by folder ETag if it has them and nothing asks
// for a full listing, else in full.
func (w *Watcher) nextPoll(ctx context.Context) error {
	if w.o.FullInterval > 0 && time.Since(w.lastFull) >= w.o.FullInterval || w.lost.Load() {
		w.full = true
	}
	if w.full || !w.hasETags() {
		return w.poll(ctx, false)
	}
	start := time.Now()
	run := w.newETagRun(true)
	n, skipped, err := w.checkETags(ctx, run, false)
	w.finish(ctx, run)
	switch {
	case err != nil:
		w.o.Log.Warn("polling the remote failed; will try again", "dirs", n, "err", err)
	case n > 1 || skipped > 0:
		w.o.Log.Info("remote polled by folder ETag", "dirs", n, "skipped", skipped, "took", time.Since(start).Round(time.Millisecond))
	default:
		w.o.Log.Debug("remote polled by folder ETag", "dirs", n)
	}
	if w.o.AfterPoll != nil {
		w.o.AfterPoll(err)
	}
	return err
}

// poll lists the whole remote. With a change feed, the feed's cursor is
// taken first and stored once the listing is complete.
//
// A folder that can't be listed (a OneDrive Personal Vault refuses every
// listing) is skipped: it and everything below it keep what is known of
// them, and the rest of the remote is listed. At the end, the folders
// skipped are tried once more, in case the connection only dropped for a
// moment. If one still fails, the remote root is listed again. If that
// fails too, the remote isn't answering: the poll fails as a whole, and is
// tried again later. Otherwise the folders were refused on their own, and
// the poll is complete.
//
// The feed's cursor is stored even when folders were skipped. Not storing
// it would stop the feed from being read at all for as long as one folder
// refuses to be listed, which can be forever: changes everywhere else
// would wait for the next full listing (a day, by default). The cost is
// that changes made in a skipped folder before the cursor was taken are
// seen only once that folder is listed again: when the feed reports a
// later change in it, at the next full listing, or at the next start.
//
// With folder ETags, an ETag poll goes first, because a full listing alone
// can't tell a move from a delete and a create; and the ETags of the
// folders listed are recorded.
//
// A locked folder (store.Node.Locked) is a link file, and isn't listed. If
// recheck is set, when the user asked for the listing, it is tried again
// first: one locked by mistake, or that the service lists by now, becomes
// an ordinary folder.
func (w *Watcher) poll(ctx context.Context, recheck bool) error {
	start := time.Now()
	var cursor string
	var err error
	if w.isFeed() {
		cursor, err = w.feedStart(ctx)
	}
	lost := w.lost.Swap(false)
	w.full = true // until it is done: ETags don't show what it leaves undone
	n := 0
	if err == nil && recheck {
		err = w.recheckLocked(ctx)
	}
	if err == nil && w.hasETags() {
		moves := w.newETagRun(true)
		n, _, err = w.checkETags(ctx, moves, true)
		w.finish(ctx, moves)
	}
	var run *etagRun
	if w.hasETags() {
		run = w.newETagRun(false)
	}
	var skipped []int64
	all := func(*store.Node) bool { return true }
	if err == nil {
		n, skipped, err = w.walk(ctx, store.RootID, all, run)
	}
	if err == nil && len(skipped) > 0 {
		n, skipped, err = w.retrySkipped(ctx, n, skipped, all, run)
	}
	w.finish(ctx, run)
	if err == nil && cursor != "" {
		err = w.storeCursor(ctx, cursor)
	}
	if err == nil {
		w.full, w.lastFull = false, time.Now()
	} else if lost {
		w.lost.Store(true)
	}
	if err != nil {
		w.o.Log.Warn("listing the remote failed; will try again", "dirs", n, "err", err)
	} else {
		w.o.Log.Info("remote listed", "dirs", n, "skipped", len(skipped), "took", time.Since(start).Round(time.Millisecond))
	}
	if w.o.AfterPoll != nil {
		w.o.AfterPoll(err)
	}
	return err
}

// recheckLocked tries to list each locked folder, and makes those that
// list ordinary ones. Why one doesn't is of no interest here: it stays as
// it is.
func (w *Watcher) recheckLocked(ctx context.Context) error {
	locked, err := w.o.DB.Locked(ctx)
	if err != nil {
		return err
	}
	for _, n := range locked {
		p, err := w.o.DB.RemotePath(ctx, n.ID)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if _, err := w.list(ctx, p); err != nil {
			continue
		}
		if err := w.o.Nodes.Unlock(ctx, n.ID); err != nil {
			return err
		}
	}
	return nil
}

// retrySkipped lists the folders a full listing skipped once more, with
// what is below them, and checks that the remote answers if some still
// fail (see poll). It returns the new count of directories listed and the
// folders still skipped.
func (w *Watcher) retrySkipped(ctx context.Context, n int, skipped []int64, descend func(*store.Node) bool, run *etagRun) (int, []int64, error) {
	var still []int64
	for _, id := range skipped {
		m, s, err := w.walk(ctx, id, descend, run)
		n += m
		var le *listError
		switch {
		case errors.As(err, &le) && ctx.Err() == nil:
			still = append(still, id)
		case err != nil:
			return n, nil, err
		}
		still = append(still, s...)
	}
	if len(still) == 0 {
		return n, nil, nil
	}
	_, err := w.list(ctx, "")
	if w.o.Conn != nil && ctx.Err() == nil {
		w.o.Conn.Report(err)
	}
	if err != nil {
		return n, nil, err
	}
	for _, id := range still {
		p, _ := w.o.DB.RemotePath(ctx, id)
		w.o.Log.Warn("a folder can't be listed; skipped it and kept what is known of it", "dir", p)
	}
	return n, still, nil
}

// listError is a directory's listing failing at the remote (as opposed to
// applying it).
type listError struct {
	dir string
	err error
}

func (e *listError) Error() string { return e.err.Error() }
func (e *listError) Unwrap() error { return e.err }

// listFrom lists remote directory dir again, and any directory below it
// that is new. If dir isn't known locally, its nearest known ancestor is
// listed (it is new itself).
func (w *Watcher) listFrom(ctx context.Context, dir string) error {
	var n *store.Node
	for {
		var err error
		n, err = w.o.DB.LookupPath(ctx, dir)
		if err == nil && n.IsDir() {
			break
		}
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if dir == "" {
			return nil
		}
		if dir = path.Dir(dir); dir == "." {
			dir = ""
		}
	}
	_, _, err := w.walk(ctx, n.ID, func(c *store.Node) bool { return !c.Listed }, nil)
	return err
}

// walk lists directory id and applies the listing, then does the same for
// the subdirectories that descend(child) accepts, breadth-first with
// Options.Workers at once. It returns how many directories it listed.
//
// A subdirectory the remote won't list is skipped, with everything below
// it, and returned: one folder that refuses every listing (a OneDrive
// Personal Vault) must not stop the rest from syncing. It keeps what is
// known of it; if it was never listed, opening it tries again. The walk
// stops at any other error, and at id's own listing failing, or any
// listing once the remote is known to be offline.
//
// What it applies is noted in run, if not nil.
func (w *Watcher) walk(ctx context.Context, id int64, descend func(*store.Node) bool, run *etagRun) (int, []int64, error) {
	return w.walkWith(ctx, id, descend, nil, run)
}

// walkWith is walk, passing each directory's listing, and the outbox
// generation it was taken under, through before (if set) before it is
// applied.
func (w *Watcher) walkWith(ctx context.Context, id int64, descend func(*store.Node) bool,
	before beforeFunc, run *etagRun) (int, []int64, error) {
	return w.each(ctx, id, func(ctx context.Context, d int64) ([]int64, error) {
		return w.listDir(ctx, d, descend, before, run)
	})
}

// each calls visit for directory id and then for the directories visit
// returns, breadth-first with Options.Workers at once. See walk for its
// results and for how it treats errors.
func (w *Watcher) each(ctx context.Context, id int64, visit func(context.Context, int64) ([]int64, error)) (int, []int64, error) {
	parent := ctx
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		mu      sync.Mutex
		cond    = sync.NewCond(&mu)
		queue   = []int64{id}
		active  = 0
		listed  = 0
		skipped []int64
		failure error
	)
	var wg sync.WaitGroup
	for range w.o.Workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				mu.Lock()
				for len(queue) == 0 && active > 0 && failure == nil {
					cond.Wait()
				}
				if len(queue) == 0 || failure != nil {
					mu.Unlock()
					cond.Broadcast()
					return
				}
				d := queue[0]
				queue = queue[1:]
				active++
				mu.Unlock()

				kids, err := visit(ctx, d)

				mu.Lock()
				active--
				var le *listError
				switch {
				case err == nil:
					listed++
					queue = append(queue, kids...)
				case d != id && errors.As(err, &le) && parent.Err() == nil && !w.offline():
					w.o.Log.Debug("skipping a folder that can't be listed", "dir", le.dir, "err", le.err)
					skipped = append(skipped, d)
				case failure == nil:
					failure = err
					cancel()
				}
				mu.Unlock()
				cond.Broadcast()
			}
		}()
	}
	wg.Wait()
	return listed, skipped, failure
}

// beforeFunc sees, and may change, a directory's listing before it is
// applied.
type beforeFunc func(dir int64, entries []store.Entry, gen uint64) ([]store.Entry, error)

// listDir lists and applies directory id, and returns the subdirectories
// to list next. before, if set, is called with the listing first. If run
// has the listing already, that is the one applied, unless one of our own
// changes has reached the remote since.
func (w *Watcher) listDir(ctx context.Context, id int64, descend func(*store.Node) bool,
	before beforeFunc, run *etagRun) ([]int64, error) {
	run.failed(id) // until it is applied
	p, err := w.o.DB.RemotePath(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil // deleted (its parent's listing said so)
	}
	if err != nil {
		return nil, err
	}
	var entries []store.Entry
	var etag string
	var complete bool
	l, have := run.listing(p)
	attempt := 1
	if have {
		attempt = 0
	}
	for ; ; attempt++ {
		if attempt > 0 {
			var none bool
			if l, none, err = w.readDir(ctx, id, p, run); none || err != nil {
				return nil, err
			}
		}
		entries, etag, err = l.entries, l.etag, nil
		if before != nil {
			entries, err = before(id, entries, l.gen)
		}
		if err == nil {
			complete, err = w.o.Nodes.ApplyRemote(ctx, id, entries, l.gen, w.o.R.Precision())
		}
		if errors.Is(err, node.ErrStale) && attempt < 3 {
			continue // one of our own changes reached the remote meanwhile
		}
		if errors.Is(err, store.ErrNotFound) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		break
	}
	if len(entries) != len(l.entries) {
		complete = false // before held some back
	}
	var kids []int64
	below := map[int64]etagKid{}
	for _, e := range entries {
		if e.Kind != store.KindDir {
			continue
		}
		c, err := w.o.DB.Lookup(ctx, id, e.Name)
		if errors.Is(err, store.ErrNotFound) {
			continue // skipped (queued local changes)
		}
		if err != nil {
			return nil, err
		}
		below[c.ID] = etagKid{etag: e.ETag, external: e.External, stored: c.ETag}
		if c.IsDir() && descend(c) {
			kids = append(kids, c.ID)
		}
	}
	run.applied(id, etag, complete, below)
	return kids, nil
}

// readDir is read for directory id, at p on the remote. It reports true, and
// no error, if there is nothing to list: the directory is gone (its parent's
// listing says so), or it is a locked folder, and has just become a link.
func (w *Watcher) readDir(ctx context.Context, id int64, p string, run *etagRun) (listing, bool, error) {
	l, err := w.read(ctx, p, run)
	if errors.Is(err, remote.ErrNotFound) {
		return l, true, nil
	}
	var le *listError
	if errors.As(err, &le) && ctx.Err() == nil {
		if locked, lerr := w.o.Nodes.ListRefused(ctx, id, le.err); lerr != nil || locked {
			return l, lerr == nil, lerr
		}
	}
	return l, false, err
}

// read lists remote directory p for run (which may be nil), and tells the
// connectivity monitor how it went. It returns remote.ErrNotFound if there
// is no p, and a listError if it can't be listed.
func (w *Watcher) read(ctx context.Context, p string, run *etagRun) (listing, error) {
	l := listing{etag: run.etag(p), start: run.tick(), gen: w.o.Nodes.Gen()}
	var err error
	l.entries, err = w.list(ctx, p)
	if errors.Is(err, remote.ErrNotFound) {
		return l, err
	}
	if w.o.Conn != nil && ctx.Err() == nil {
		w.o.Conn.Report(err)
	}
	if err != nil {
		return l, &listError{dir: p, err: err}
	}
	run.took(p, &l)
	return l, nil
}

// list lists remote directory p within ListTimeout. The timeout starts
// once the listing has a slot of the remote's limit on operations in
// flight (#109): waiting behind downloads isn't the remote being slow.
//
// When the timeout or ctx ends, list returns at once, even if the listing
// ignores its context (rclone's sftp can hang on a dead connection); its
// eventual result is discarded. A listing given up on for its timeout
// gives its slot back then rather than when it returns (#136), so that
// listings stuck in rclone don't hold every slot.
func (w *Watcher) list(ctx context.Context, p string) ([]store.Entry, error) {
	ctx, release, err := remote.Hold(ctx, w.o.R)
	if err != nil {
		return nil, err
	}
	lctx, cancel := context.WithTimeout(ctx, w.o.ListTimeout)
	defer cancel()
	type result struct {
		entries []store.Entry
		err     error
	}
	done := make(chan result, 1)
	go func() {
		defer release()
		es, err := w.o.R.List(lctx, p)
		done <- result{es, err}
	}()
	select {
	case r := <-done:
		return r.entries, r.err
	case <-lctx.Done():
		select {
		case r := <-done: // it returned meanwhile
			return r.entries, r.err
		default:
		}
		if ctx.Err() == nil {
			remote.Abandon(lctx) // timed out
		}
		return nil, lctx.Err()
	}
}
