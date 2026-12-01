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
	"sync"
	"time"

	"github.com/rclone/rclone/fs/hash"

	"github.com/PaulTrampert/cloud-fs/internal/backing"
	"github.com/PaulTrampert/cloud-fs/internal/conn"
	"github.com/PaulTrampert/cloud-fs/internal/remote"
	"github.com/PaulTrampert/cloud-fs/internal/store"
)

// Errors returned by Ensure (wrapped).
var (
	ErrStalled  = errors.New("hydrate: download made no progress")
	ErrMismatch = errors.New("hydrate: downloaded content does not match the remote")
	ErrNotFile  = errors.New("hydrate: not a regular file")
)

// Hydrator turns stubs into local files.
type Hydrator struct {
	db      *store.DB
	r       remote.Remote
	back    *backing.Dir
	timeout time.Duration // without progress
	log     *slog.Logger

	// Conn, if set, is told the outcome of every download and is asked
	// before starting one.
	Conn *conn.Monitor

	mu       sync.Mutex
	inflight map[int64]*call
}

type call struct {
	ctx     context.Context // the download's context
	done    chan struct{}
	err     error
	waiters int
	cancel  context.CancelFunc
}

// New returns a hydrator. timeout is the longest a download may go without
// receiving any data.
func New(db *store.DB, r remote.Remote, back *backing.Dir, timeout time.Duration, log *slog.Logger) *Hydrator {
	return &Hydrator{db: db, r: r, back: back, timeout: timeout, log: log, inflight: map[int64]*call{}}
}

// Reconcile fixes up the DB after a restart: files recorded as hydrated whose
// content is missing become stubs again.
func (h *Hydrator) Reconcile(ctx context.Context) error {
	ids, err := h.db.FilesInState(ctx, store.StateClean)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if !h.back.Exists(id) {
			h.log.Warn("hydrated content missing; reverting to stub", "node", id)
			if err := h.db.MarkStub(ctx, id); err != nil {
				return err
			}
		}
	}
	return nil
}

// Ensure makes sure node id's content is local, downloading it if needed.
// It returns when the content is available, the download fails, or ctx
// ends (the download carries on while anyone else is waiting for it).
func (h *Hydrator) Ensure(ctx context.Context, id int64) error {
	n, err := h.db.Get(ctx, id)
	if err != nil {
		return err
	}
	if n.Kind != store.KindFile {
		return ErrNotFile
	}
	if n.State != store.StateStub && h.back.Exists(id) {
		return nil
	}
	var connChanged <-chan struct{}
	if h.Conn != nil {
		var st conn.State
		if st, connChanged = h.Conn.Watch(); st == conn.Offline {
			return fmt.Errorf("hydrate: %w", conn.ErrOffline)
		}
	}

	h.mu.Lock()
	c, ok := h.inflight[id]
	if !ok {
		dctx, cancel := context.WithCancelCause(context.WithoutCancel(ctx))
		c = &call{ctx: dctx, done: make(chan struct{}), cancel: func() { cancel(context.Canceled) }}
		h.inflight[id] = c
		go func() {
			err := h.download(dctx, cancel, n)
			cancel(nil)
			h.mu.Lock()
			c.err = err
			if h.inflight[id] == c {
				delete(h.inflight, id)
			}
			close(c.done)
			h.mu.Unlock()
		}()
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
			if st, connChanged = h.Conn.Watch(); st == conn.Offline {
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

func (h *Hydrator) download(ctx context.Context, cancel context.CancelCauseFunc, n *store.Node) (err error) {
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

	// Watchdog: cancel if no bytes arrive for h.timeout (including the
	// time to open the object).
	wd := time.AfterFunc(h.timeout, func() {
		cancel(ErrStalled)
		h.report(ErrStalled)
	})
	defer wd.Stop()

	rc, entry, err := h.r.Open(ctx, p)
	if err != nil {
		if ctx.Err() == nil && !errors.Is(err, remote.ErrNotFound) {
			h.report(err)
		}
		return err
	}
	defer rc.Close()
	wd.Reset(h.timeout)

	tmp, err := h.back.CreateTemp(n.ID)
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			h.back.Discard(tmp)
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
	pr := &progressReader{ctx: ctx, r: rc, onProgress: func() { wd.Reset(h.timeout) }}
	size, err := io.Copy(w, pr)
	if err != nil {
		if ctx.Err() == nil && pr.err != nil {
			h.report(pr.err)
		}
		return err
	}
	// The remote answered in full; whatever goes wrong now is not about
	// connectivity.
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
	if err := h.back.Commit(tmp, n.ID); err != nil {
		return err
	}
	committed = true
	if err := h.db.MarkHydrated(context.WithoutCancel(ctx), n.ID, v); err != nil {
		h.back.Remove(n.ID)
		return err
	}
	return nil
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
