// Package hydrate downloads stub content on first access (PLAN.md §8.3).
//
// v1 downloads the whole file before the first read returns. Concurrent
// requests for the same file share one download. A download that makes no
// progress for the configured timeout is aborted, so callers never hang.
// While the connectivity monitor says the remote is offline, requests fail
// at once, and waiters leave as soon as it goes offline.
package hydrate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path"
	"sync"
	"time"

	"github.com/rclone/rclone/fs/hash"

	"github.com/PaulTrampert/fetchmount/internal/activity"
	"github.com/PaulTrampert/fetchmount/internal/conn"
	"github.com/PaulTrampert/fetchmount/internal/pause"
	"github.com/PaulTrampert/fetchmount/internal/remote"
	"github.com/PaulTrampert/fetchmount/internal/store"
)

// Errors returned by Ensure (wrapped).
var (
	ErrStalled  = errors.New("hydrate: download made no progress")
	ErrMismatch = errors.New("hydrate: downloaded content does not match the remote")
	ErrNotFile  = errors.New("hydrate: not a regular file")
)

// Committer stores downloaded content (the node manager).
type Committer interface {
	// CreateTemp creates a file to download node id into.
	CreateTemp(id int64) (*os.File, string, error)
	// Discard removes a temporary file.
	Discard(f *os.File, rel string)
	// CommitHydration puts the downloaded file in place of the stub.
	CommitHydration(ctx context.Context, id int64, f *os.File, rel string, v store.Version) error
	// CommitRefresh puts a newly downloaded version in place of a
	// downloaded file, unless it changed locally since local_seq seq.
	CommitRefresh(ctx context.Context, id int64, f *os.File, rel string, v store.Version, seq int64) error
}

// Hydrator turns stubs into local files.
type Hydrator struct {
	db      *store.DB
	r       remote.Remote
	back    Committer
	timeout time.Duration // without progress
	log     *slog.Logger

	// Conn, if set, is told the outcome of every download and is asked
	// before starting one.
	Conn *conn.Monitor
	// Activity, if set, records downloads (the syncing and error statuses).
	Activity *activity.Tracker
	// Pause, if set, stops background refreshes while paused. Downloads
	// someone asked for (Ensure) still run.
	Pause *pause.Gate
	// SlowAfter: a download that gets no data for this long asks Conn for
	// a probe, so a hung connection is noticed well before the timeout.
	SlowAfter time.Duration

	mu         sync.Mutex
	inflight   map[int64]*call
	refreshing map[int64]bool
	refreshSem chan struct{} // bounds concurrent refreshes
	// idle is closed when the last refresh running finishes (nil while
	// none is). Not a WaitGroup: a refresh may start while Wait waits,
	// which a WaitGroup doesn't allow (the race detector caught it, #86).
	idle chan struct{}
	// Relist, if set, asks for a remote directory to be listed again
	// (the watcher's Relist): called when a file to download is gone.
	Relist func(dir string)
}

type call struct {
	ctx     context.Context // the download's context (remote.Raisable)
	done    chan struct{}
	err     error
	waiters int
	cancel  context.CancelFunc
}

// New returns a hydrator. timeout is the longest a download may go without
// receiving any data.
func New(db *store.DB, r remote.Remote, back Committer, timeout time.Duration, log *slog.Logger) *Hydrator {
	return &Hydrator{db: db, r: r, back: back, timeout: timeout, log: log,
		inflight: map[int64]*call{}, refreshing: map[int64]bool{}, refreshSem: make(chan struct{}, 4)}
}

// Refresh downloads the remote's new version of downloaded file id in the
// background, and swaps it in once complete (PLAN.md §8.7). Until then,
// and if it fails, the old content stays. A stub is simply downloaded (the
// remote version of a conflict, §9). It does nothing while the remote
// is offline (the next poll asks again) or if id is already being
// refreshed. It doesn't block.
func (h *Hydrator) Refresh(id int64) {
	isLink := false
	if n, err := h.db.Get(context.Background(), id); err == nil && n.Link != nil {
		isLink = true // needs no remote
	}
	if !isLink && (h.Conn != nil && h.Conn.Offline() || h.Pause.Paused()) {
		return
	}
	h.mu.Lock()
	if h.refreshing[id] {
		h.mu.Unlock()
		return
	}
	if len(h.refreshing) == 0 {
		h.idle = make(chan struct{})
	}
	h.refreshing[id] = true
	h.mu.Unlock()
	go func() {
		defer func() {
			h.mu.Lock()
			delete(h.refreshing, id)
			if len(h.refreshing) == 0 {
				close(h.idle)
				h.idle = nil
			}
			h.mu.Unlock()
		}()
		h.refreshSem <- struct{}{}
		defer func() { <-h.refreshSem }()
		ctx := context.Background()
		n, err := h.db.Get(ctx, id)
		if err == nil && n.Link != nil && n.State == store.StateClean {
			if err := h.writeLink(ctx, n, func(ctx context.Context, f *os.File, rel string, v store.Version) error {
				return h.back.CommitRefresh(ctx, id, f, rel, v, n.LocalSeq)
			}); err != nil {
				h.log.Warn("writing a link file", "node", id, "err", err)
			}
			return
		}
		if err == nil && n.Kind == store.KindFile && n.State == store.StateStub {
			h.Ensure(ctx, id)
			return
		}
		if err != nil || n.Kind != store.KindFile || n.State != store.StateClean || n.LocalOnly {
			return
		}
		dctx, cancel := context.WithCancelCause(ctx)
		defer cancel(nil)
		h.tracked(n, func() error {
			return h.download(dctx, cancel, n, func(ctx context.Context, f *os.File, rel string, v store.Version) error {
				return h.back.CommitRefresh(ctx, id, f, rel, v, n.LocalSeq)
			})
		})
	}()
}

// writeLink writes link file n's content (PLAN.md §11.1). The listing
// gave it, so nothing is downloaded, and it works offline.
func (h *Hydrator) writeLink(ctx context.Context, n *store.Node,
	commit func(ctx context.Context, f *os.File, rel string, v store.Version) error) error {
	tmp, rel, err := h.back.CreateTemp(n.ID)
	if err != nil {
		return err
	}
	if _, err := tmp.Write(n.Link); err != nil {
		h.back.Discard(tmp, rel)
		return err
	}
	v := n.Remote
	v.Size = int64(len(n.Link))
	return commit(ctx, tmp, rel, v)
}

// Wait waits until no background refresh is running (tests), including
// any that start meanwhile.
func (h *Hydrator) Wait() {
	for {
		h.mu.Lock()
		idle := h.idle
		h.mu.Unlock()
		if idle == nil {
			return
		}
		<-idle
	}
}

// Ensure makes sure node id's content is local, downloading it if needed.
// It returns when the content is available, the download fails, or ctx
// ends (the download carries on while anyone else is waiting for it).
// With a context from remote.Foreground, the download goes ahead of
// background calls to the remote, even if it was already queued as one.
func (h *Hydrator) Ensure(ctx context.Context, id int64) error {
	n, err := h.db.Get(ctx, id)
	if err != nil {
		return err
	}
	if n.Kind != store.KindFile {
		return ErrNotFile
	}
	if n.State != store.StateStub {
		return nil
	}
	if n.Link != nil {
		return h.writeLink(ctx, n, func(ctx context.Context, f *os.File, rel string, v store.Version) error {
			return h.back.CommitHydration(ctx, n.ID, f, rel, v)
		})
	}
	var connChanged <-chan struct{}
	if h.Conn != nil {
		var st conn.State
		if st, connChanged = h.Conn.Watch(); st.Down() {
			return fmt.Errorf("hydrate: %w", conn.ErrOffline)
		}
	}

	h.mu.Lock()
	c, ok := h.inflight[id]
	if !ok {
		dctx, cancel := context.WithCancelCause(remote.Raisable(context.WithoutCancel(ctx)))
		c = &call{ctx: dctx, done: make(chan struct{}), cancel: func() { cancel(context.Canceled) }}
		h.inflight[id] = c
		go func() {
			err := h.tracked(n, func() error {
				return h.download(dctx, cancel, n, func(ctx context.Context, f *os.File, rel string, v store.Version) error {
					return h.back.CommitHydration(ctx, n.ID, f, rel, v)
				})
			})
			cancel(nil)
			h.mu.Lock()
			c.err = err
			if h.inflight[id] == c {
				delete(h.inflight, id)
			}
			close(c.done)
			h.mu.Unlock()
		}()
	} else if remote.IsForeground(ctx) {
		// The download may have been started in the background (a pinned
		// file) and still be queued for a slot of the remote's limit. Now
		// someone waits for it, so it goes ahead of other background work
		// (#143). It isn't moved back if they give up waiting.
		remote.Raise(c.ctx, h.r)
	}
	c.waiters++
	h.mu.Unlock()

	// Waiters leave as soon as the download is stalled, even if the backend
	// call it is stuck in ignores cancellation (rclone's sftp stat does).
	// Until that call returns, further reads of this file fail at once.
	var stalled <-chan struct{}
	if c.ctx != nil {
		stalled = c.ctx.Done()
	}
	for {
		select {
		case <-c.done:
			return c.err
		case <-stalled:
			if cause := context.Cause(c.ctx); errors.Is(cause, ErrStalled) {
				h.mu.Lock()
				c.waiters--
				h.mu.Unlock()
				return cause
			}
			// Finished normally (cancel(nil) after download): use its result.
			<-c.done
			return c.err
		case <-connChanged:
			var st conn.State
			if st, connChanged = h.Conn.Watch(); st.Down() {
				// The download is stuck or about to fail; don't wait for
				// its timeout.
				h.leave(id, c)
				return fmt.Errorf("hydrate: %w", conn.ErrOffline)
			}
		case <-ctx.Done():
			h.leave(id, c)
			return ctx.Err()
		}
	}
}

// leave stops waiting for c, cancelling the download if nobody else wants it.
func (h *Hydrator) leave(id int64, c *call) {
	h.mu.Lock()
	defer h.mu.Unlock()
	c.waiters--
	if c.waiters == 0 {
		// A later Ensure starts afresh.
		c.cancel()
		if h.inflight[id] == c {
			delete(h.inflight, id)
		}
	}
}

// tracked runs download fn for node n, recording it in h.Activity.
// Cancelled downloads leave no trace, and failures while the remote is
// offline don't mark the file: the offline state is shown already.
func (h *Hydrator) tracked(n *store.Node, fn func() error) error {
	if h.Activity == nil {
		return fn()
	}
	h.Activity.Start(n.ID)
	err := fn()
	if err != nil && errors.Is(err, context.Canceled) {
		h.Activity.Abandon(n.ID)
		return err
	}
	e := activity.Event{Kind: activity.Download}
	e.Path, _ = h.db.LocalPath(context.Background(), n.ID)
	mark := false
	if err != nil {
		e.Err = err.Error()
		mark = !errors.Is(err, conn.ErrOffline) && (h.Conn == nil || !h.Conn.Offline()) && !remote.IsAuthError(err)
	}
	h.Activity.Finish(n.ID, e, mark)
	return err
}

// download fetches node n's content into a temporary file and hands it to
// commit.
func (h *Hydrator) download(ctx context.Context, cancel context.CancelCauseFunc, n *store.Node,
	commit func(ctx context.Context, f *os.File, rel string, v store.Version) error) (err error) {
	start := time.Now()
	p, err := h.db.RemotePath(ctx, n.ID)
	if err != nil {
		return err
	}
	log := h.log.With("node", n.ID, "path", p)
	defer func() {
		if cause := context.Cause(ctx); err != nil && cause != nil && cause != context.Canceled {
			err = fmt.Errorf("%w (%v)", cause, err)
		}
		if err != nil {
			log.Warn("hydration failed", "err", err, "after", time.Since(start).Round(time.Millisecond))
		} else {
			log.Info("hydrated", "size", n.Size, "took", time.Since(start).Round(time.Millisecond))
		}
	}()

	// Wait for a slot of the remote's limit on operations in flight (#109)
	// before the watchdog and the slow timer start: a download queued
	// behind others isn't stalled, and says nothing about the connection.
	// The slot is held until the download ends; the calls below take no
	// other.
	ctx, release, err := remote.Hold(ctx, h.r)
	if err != nil {
		return err
	}
	defer release()

	// Watchdog: cancel if no bytes arrive for h.timeout (including the
	// time to open the object). The download is then given up on, but
	// the call it is stuck in may ignore cancellation, so its slot is
	// given back now rather than when that call returns (#136).
	var wd *time.Timer
	wd = time.AfterFunc(time.Hour, func() {
		if h.Conn != nil && h.Conn.State() == conn.Throttled {
			// rclone waiting as the remote asked: not stuck.
			wd.Reset(h.timeout)
			return
		}
		cancel(ErrStalled)
		remote.Abandon(ctx)
		h.report(ErrStalled)
	})
	wd.Reset(h.timeout) // armed once wd is set, which the func reads
	defer wd.Stop()
	slow := h.slowTimer()
	defer slow.Stop()

	rc, entry, err := h.open(ctx, n, p)
	slow.Reset(h.slowAfter())
	if err != nil {
		if ctx.Err() == nil && !errors.Is(err, remote.ErrNotFound) {
			h.report(err)
		}
		if errors.Is(err, remote.ErrNotFound) && h.Relist != nil {
			// The file went (or moved) without the listings noticing
			// yet: its folder is listed again, so the stale entry goes
			// at once rather than at the next full listing.
			dir := path.Dir(p)
			if dir == "." {
				dir = ""
			}
			h.Relist(dir)
		}
		return err
	}
	defer rc.Close()
	wd.Reset(h.timeout)

	tmp, tmpRel, err := h.back.CreateTemp(n.ID)
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			h.back.Discard(tmp, tmpRel)
		}
	}()

	ht := h.r.HashType()
	var hasher *hash.MultiHasher
	var w io.Writer = tmp
	if ht != hash.None {
		hasher, err = hash.NewMultiHasherTypes(hash.NewHashSet(ht))
		if err != nil {
			return err
		}
		w = io.MultiWriter(tmp, hasher)
	}
	pr := &progressReader{ctx: ctx, r: rc, onProgress: func() {
		wd.Reset(h.timeout)
		slow.Reset(h.slowAfter())
	}}
	size, err := io.Copy(w, pr)
	if err != nil {
		if ctx.Err() == nil && pr.err != nil {
			h.report(pr.err)
		}
		return err
	}
	// The remote answered in full; whatever goes wrong now is not about
	// connectivity. Nor is it a stall: hashing and committing are local
	// work, and a slow disk mustn't make waiters give up on a download
	// that has arrived.
	wd.Stop()
	h.report(nil)
	if entry.Size >= 0 && size != entry.Size {
		return fmt.Errorf("%w: got %d bytes, remote says %d", ErrMismatch, size, entry.Size)
	}
	v := store.Version{Size: size, MTime: entry.MTime, ETag: entry.RemoteID}
	if hasher != nil {
		sum, err := hasher.SumString(ht, false)
		if err != nil {
			return err
		}
		v.Hash = remote.FormatHash(ht, sum)
		// Verify against the remote's hash when the backend gave us one.
		// The listed hash only applies if the object hasn't changed since.
		want := entry.Hash
		if want == "" && n.Remote.Size == entry.Size && n.Remote.MTime.Equal(entry.MTime) {
			want = n.Remote.Hash
		}
		if want != "" && want != v.Hash {
			return fmt.Errorf("%w: hash %s, remote says %s", ErrMismatch, v.Hash, want)
		}
	}
	committed = true
	return commit(context.WithoutCancel(ctx), tmp, tmpRel, v)
}

// open opens node n's content at remote path p. A duplicate name (PLAN.md
// §6) is read by its item ID, which the path can't reach; its listed
// version stands for the entry, and the hash check catches a mix-up.
func (h *Hydrator) open(ctx context.Context, n *store.Node, p string) (io.ReadCloser, store.Entry, error) {
	if !n.Duplicate() {
		return h.r.Open(ctx, p)
	}
	ir, ok := h.r.(remote.IDReader)
	if !ok {
		return nil, store.Entry{}, fmt.Errorf("hydrate: %s is a duplicate name, and the remote can't read by ID", p)
	}
	rc, err := ir.OpenID(ctx, n.RemoteID)
	if err != nil {
		return nil, store.Entry{}, err
	}
	return rc, store.Entry{Name: n.RemoteName, Kind: store.KindFile, Size: n.Remote.Size, MTime: n.Remote.MTime,
		Hash: n.Remote.Hash, RemoteID: n.RemoteID}, nil
}

func (h *Hydrator) slowAfter() time.Duration {
	if h.SlowAfter > 0 {
		return h.SlowAfter
	}
	return 2 * time.Second
}

// slowTimer kicks the connectivity monitor when a download goes quiet.
func (h *Hydrator) slowTimer() *time.Timer {
	return time.AfterFunc(h.slowAfter(), func() {
		if h.Conn != nil {
			h.Conn.Kick()
		}
	})
}

// report tells the connectivity monitor how a request went.
func (h *Hydrator) report(err error) {
	if h.Conn != nil {
		h.Conn.Report(err)
	}
}

// progressReader reports every successful read and stops on cancellation.
type progressReader struct {
	ctx        context.Context
	r          io.Reader
	onProgress func()
	err        error // the last read error from the remote (not EOF)
}

func (p *progressReader) Read(b []byte) (int, error) {
	if err := p.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := p.r.Read(b)
	if n > 0 {
		p.onProgress()
	}
	if err != nil && err != io.EOF {
		p.err = err
	}
	return n, err
}
