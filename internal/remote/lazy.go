package remote

import (
	"context"
	"io"
	"sync"
	"time"

	"github.com/rclone/rclone/fs/hash"

	"github.com/PaulTrampert/cloud-fs/internal/store"
)

// Lazy is a Remote that connects on first use, so the daemon can start and
// serve hydrated files while the remote is unreachable (PLAN.md R8). After a
// failed connection attempt, calls fail immediately with the same error for
// RetryAfter, rather than every caller waiting for its own timeout.
type Lazy struct {
	Spec       string
	RetryAfter time.Duration
	// Connect opens the remote; defaults to New.
	Connect func(ctx context.Context, spec string) (Remote, error)

	mu         sync.Mutex
	r          Remote
	lastErr    error
	lastTry    time.Time
	connecting chan struct{} // closed when the current attempt ends
}

// ConnectTimeout bounds one connection attempt.
var ConnectTimeout = time.Minute

var _ Remote = (*Lazy)(nil)

// NewLazy returns a lazily connecting rclone remote.
func NewLazy(spec string) *Lazy {
	return &Lazy{Spec: spec, RetryAfter: 5 * time.Second}
}

func (l *Lazy) get(ctx context.Context) (Remote, error) {
	for {
		l.mu.Lock()
		if l.r != nil {
			r := l.r
			l.mu.Unlock()
			return r, nil
		}
		if l.lastErr != nil && time.Since(l.lastTry) < l.RetryAfter {
			err := l.lastErr
			l.mu.Unlock()
			return nil, err
		}
		if l.connecting == nil {
			l.connecting = make(chan struct{})
			go l.connect()
		}
		ch := l.connecting
		l.mu.Unlock()

		// Callers wait for the shared attempt only as long as they want to.
		select {
		case <-ch:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// connect makes one connection attempt, detached from any caller.
func (l *Lazy) connect() {
	connect := l.Connect
	if connect == nil {
		connect = func(ctx context.Context, spec string) (Remote, error) { return New(ctx, spec) }
	}
	ctx, cancel := context.WithTimeout(context.Background(), ConnectTimeout)
	defer cancel()
	r, err := connect(ctx, l.Spec)

	l.mu.Lock()
	defer l.mu.Unlock()
	l.lastTry = time.Now()
	l.r, l.lastErr = r, err
	if err != nil {
		l.r = nil
	}
	close(l.connecting)
	l.connecting = nil
}

// Probe checks that the remote answers by listing its root, connecting
// first if needed. Unlike other calls it ignores the RetryAfter cache:
// the connectivity monitor that calls it does its own pacing.
func (l *Lazy) Probe(ctx context.Context) error {
	l.mu.Lock()
	if l.r == nil {
		l.lastErr = nil
	}
	l.mu.Unlock()
	r, err := l.get(ctx)
	if err != nil {
		return err
	}
	_, err = r.List(ctx, "")
	return err
}

// Reset drops the current connection, so the next call connects afresh.
// The connectivity monitor calls it when the remote goes offline: after a
// connection dies mid-session, calls on it can hang for minutes even once
// the network is back. The old remote is shut down in the background,
// because shutting down a dead connection can block too.
func (l *Lazy) Reset() {
	l.mu.Lock()
	old := l.r
	l.r = nil
	l.mu.Unlock()
	if s, ok := old.(interface{ Shutdown(context.Context) error }); ok {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			s.Shutdown(ctx)
		}()
	}
}

// Dial connects now if not yet connected.
func (l *Lazy) Dial(ctx context.Context) error {
	_, err := l.get(ctx)
	return err
}

// List implements Remote.
func (l *Lazy) List(ctx context.Context, dir string) ([]store.Entry, error) {
	r, err := l.get(ctx)
	if err != nil {
		return nil, err
	}
	return r.List(ctx, dir)
}

// Open implements Remote.
func (l *Lazy) Open(ctx context.Context, p string) (io.ReadCloser, store.Entry, error) {
	r, err := l.get(ctx)
	if err != nil {
		return nil, store.Entry{}, err
	}
	return r.Open(ctx, p)
}

// Put implements Remote.
func (l *Lazy) Put(ctx context.Context, p string, in io.Reader, size int64, mtime time.Time) (store.Entry, error) {
	r, err := l.get(ctx)
	if err != nil {
		return store.Entry{}, err
	}
	return r.Put(ctx, p, in, size, mtime)
}

// Mkdir implements Remote.
func (l *Lazy) Mkdir(ctx context.Context, p string) error {
	r, err := l.get(ctx)
	if err != nil {
		return err
	}
	return r.Mkdir(ctx, p)
}

// Move implements Remote.
func (l *Lazy) Move(ctx context.Context, from, to string, dir bool) error {
	r, err := l.get(ctx)
	if err != nil {
		return err
	}
	return r.Move(ctx, from, to, dir)
}

// Delete implements Remote.
func (l *Lazy) Delete(ctx context.Context, p string) error {
	r, err := l.get(ctx)
	if err != nil {
		return err
	}
	return r.Delete(ctx, p)
}

// Rmdir implements Remote.
func (l *Lazy) Rmdir(ctx context.Context, p string) error {
	r, err := l.get(ctx)
	if err != nil {
		return err
	}
	return r.Rmdir(ctx, p)
}

// HashType implements Remote. It is hash.None until connected; the hydrator
// only asks after a successful Open.
func (l *Lazy) HashType() hash.Type {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.r == nil {
		return hash.None
	}
	return l.r.HashType()
}

// String implements Remote.
func (l *Lazy) String() string { return l.Spec }
