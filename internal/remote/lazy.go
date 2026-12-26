package remote

import (
	"context"
	"io"
	"sync"
	"time"

	"github.com/rclone/rclone/fs/hash"

	"github.com/PaulTrampert/fetchmount/internal/service"
	"github.com/PaulTrampert/fetchmount/internal/store"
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
	// Known is what Traits returns until connected: the traits found on
	// an earlier connection. Set it before first use.
	Known Traits
	// OnConnect, if set, is called with the remote's traits after each
	// successful connection (to store them for the next start). It is
	// called without the lock held, and must not block for long.
	OnConnect func(Traits)
	// Env is passed to the service extension (package service) when the
	// default Connect opens the remote.
	Env service.Env

	mu         sync.Mutex
	r          Remote
	lastErr    error
	lastTry    time.Time
	connecting chan struct{} // closed when the current attempt ends
	gen        int           // bumped when an attempt is abandoned
}

// ConnectTimeout bounds one connection attempt.
var ConnectTimeout = time.Minute

var (
	_ Remote   = (*Lazy)(nil)
	_ Notifier = (*Lazy)(nil)
	_ Feeder   = (*Lazy)(nil)

	_ WebLinker = (*Lazy)(nil)
)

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
			go l.connect(l.gen)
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

// connect makes one connection attempt, detached from any caller. Its
// result is thrown away if the attempt was abandoned (gen changed).
func (l *Lazy) connect(gen int) {
	connect := l.Connect
	if connect == nil {
		connect = l.open
	}
	ctx, cancel := context.WithTimeout(context.Background(), ConnectTimeout)
	defer cancel()
	r, err := connect(ctx, l.Spec)

	l.mu.Lock()
	defer l.mu.Unlock()
	if gen != l.gen {
		// Only a successful attempt has a connection to close: a failed one
		// may still hand back a non-nil Remote holding a nil pointer.
		if err == nil && r != nil {
			go shutdown(r)
		}
		return
	}
	l.lastTry = time.Now()
	l.r, l.lastErr = r, err
	if err != nil {
		l.r = nil
	} else {
		l.Known = r.Traits()
		if l.OnConnect != nil {
			go l.OnConnect(l.Known)
		}
	}
	close(l.connecting)
	l.connecting = nil
}

// open is the default Connect. It returns an untyped nil on failure: Open's
// nil *Rclone, converted to Remote, would compare unequal to nil.
func (l *Lazy) open(ctx context.Context, spec string) (Remote, error) {
	r, err := Open(ctx, spec, l.Env)
	if err != nil {
		return nil, err
	}
	return r, nil
}

// abandonLocked gives up on a connection attempt in flight: its waiters
// start a new one. An attempt made while the network was down can hang in
// TCP's SYN retries long after the network is back.
func (l *Lazy) abandonLocked() {
	if l.connecting != nil {
		close(l.connecting)
		l.connecting = nil
	}
	l.gen++
}

func shutdown(r Remote) {
	if s, ok := r.(interface{ Shutdown(context.Context) error }); ok {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		s.Shutdown(ctx)
	}
}

// Probe checks that the remote answers by listing its root, connecting
// first if needed. Unlike other calls it ignores the RetryAfter cache and
// makes a fresh connection attempt rather than joining one in flight: the
// connectivity monitor that calls it does its own pacing.
func (l *Lazy) Probe(ctx context.Context) error {
	l.mu.Lock()
	if l.r == nil {
		l.lastErr = nil
		l.abandonLocked()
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
// the network is back. It calls it again when the remote is back, because
// the connection the probes used meanwhile is slowed down: a backend that
// connects without the network (WebDAV) gets a connection the probes'
// requests fail on, and rclone's pacer backs off after each failure, by
// up to seconds per request, then recovers only gradually (issue #112).
// The old remote is shut down in the background, because shutting down a
// dead connection can block too.
func (l *Lazy) Reset() {
	l.mu.Lock()
	old := l.r
	l.r = nil
	l.abandonLocked()
	l.mu.Unlock()
	if old != nil {
		go shutdown(old)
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

// Stat implements Remote.
func (l *Lazy) Stat(ctx context.Context, p string) (store.Entry, error) {
	r, err := l.get(ctx)
	if err != nil {
		return store.Entry{}, err
	}
	return r.Stat(ctx, p)
}

// Precision implements Remote. Until connected it guesses one second, the
// coarsest precision of the supported backends.
func (l *Lazy) Precision() time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.r == nil {
		return time.Second
	}
	return l.r.Precision()
}

// ChangeNotify implements Notifier, connecting first. Notifications keep
// coming from the connection made now, even after Reset: backends with
// change notifications use HTTP, whose connections don't get stuck the
// way an SSH session does.
func (l *Lazy) ChangeNotify(ctx context.Context, notify func(p string, dir bool), interval time.Duration) (bool, error) {
	r, err := l.get(ctx)
	if err != nil {
		return false, err
	}
	n, ok := r.(Notifier)
	if !ok {
		return false, nil
	}
	return n.ChangeNotify(ctx, notify, interval)
}

// ChangeFeed implements Feeder, connecting first. Like ChangeNotify, the
// feed keeps using the connection made now: it is HTTP, and reads it
// through a client of its own.
func (l *Lazy) ChangeFeed(ctx context.Context) (service.ChangeFeed, error) {
	r, err := l.get(ctx)
	if err != nil {
		return nil, err
	}
	f, ok := r.(Feeder)
	if !ok {
		return nil, nil
	}
	return f.ChangeFeed(ctx)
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

// OpenID implements IDReader.
func (l *Lazy) OpenID(ctx context.Context, id string) (io.ReadCloser, error) {
	r, err := l.get(ctx)
	if err != nil {
		return nil, err
	}
	ir, ok := r.(IDReader)
	if !ok {
		return nil, service.ErrNotSupported
	}
	return ir.OpenID(ctx, id)
}

// WebURL implements WebLinker.
func (l *Lazy) WebURL(ctx context.Context, id string) (string, error) {
	r, err := l.get(ctx)
	if err != nil {
		return "", err
	}
	wl, ok := r.(WebLinker)
	if !ok {
		return "", service.ErrNotSupported
	}
	return wl.WebURL(ctx, id)
}

// Locked implements LockedFolders; false until the remote is open.
func (l *Lazy) Locked(id string, err error) bool {
	l.mu.Lock()
	r := l.r
	l.mu.Unlock()
	lf, ok := r.(LockedFolders)
	return ok && lf.Locked(id, err)
}

// LockedURL implements LockedFolders.
func (l *Lazy) LockedURL(ctx context.Context, p string) (string, error) {
	r, err := l.get(ctx)
	if err != nil {
		return "", err
	}
	lf, ok := r.(LockedFolders)
	if !ok {
		return "", service.ErrNotSupported
	}
	return lf.LockedURL(ctx, p)
}

// QuotaFull implements QuotaReporter; false until the remote is open.
func (l *Lazy) QuotaFull(err error) bool {
	l.mu.Lock()
	r := l.r
	l.mu.Unlock()
	q, ok := r.(QuotaReporter)
	return ok && q.QuotaFull(err)
}

// PutIf implements ConditionalRemote.
func (l *Lazy) PutIf(ctx context.Context, u service.Upload) (store.Entry, error) {
	r, err := l.get(ctx)
	if err != nil {
		return store.Entry{}, err
	}
	cr, ok := r.(ConditionalRemote)
	if !ok {
		return store.Entry{}, service.ErrNotSupported
	}
	return cr.PutIf(ctx, u)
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

// Traits implements Remote: the connected remote's, or Known until then.
func (l *Lazy) Traits() Traits {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.r != nil {
		return l.r.Traits()
	}
	return l.Known
}
