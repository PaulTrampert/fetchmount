package remote

import (
	"context"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rclone/rclone/fs/hash"

	"github.com/PaulTrampert/fetchmount/internal/service"
	"github.com/PaulTrampert/fetchmount/internal/store"
)

// Limited is a Remote that lets at most n operations run on the remote at
// once (issue #109). rclone's SFTP backend opens a new SSH connection for
// every operation in flight when its pool is empty, with no limit, and
// enough handshakes at once trip sshd's MaxStartups: the server then drops
// connections, and reads fail. Other backends get a limit too, so that a
// burst of reads can't open an unbounded number of connections anywhere.
//
// Every call holds a slot while it runs, and a download (Open, OpenID)
// holds its slot until its reader is closed. A call made with a context
// from Hold uses the slot Hold took rather than taking another, so code
// that holds a slot and calls the remote again can't deadlock on the limit.
//
// Change notifications and change feeds aren't limited: they run for as
// long as the daemon does, and would keep a slot forever. Nor is the
// connectivity probe, which the daemon makes on the remote underneath, so
// that it can't queue behind long downloads and make the remote look
// offline.
type Limited struct {
	r     Remote
	slots chan struct{}
}

var (
	_ Remote            = (*Limited)(nil)
	_ Notifier          = (*Limited)(nil)
	_ Feeder            = (*Limited)(nil)
	_ ConditionalRemote = (*Limited)(nil)
	_ IDReader          = (*Limited)(nil)
	_ QuotaReporter     = (*Limited)(nil)
)

// NewLimited returns r limited to n operations at once (at least 1).
func NewLimited(r Remote, n int) *Limited {
	if n < 1 {
		n = 1
	}
	return &Limited{r: r, slots: make(chan struct{}, n)}
}

// Limit is the number of operations that may run at once.
func (l *Limited) Limit() int { return cap(l.slots) }

// InFlight is the number of slots taken now.
func (l *Limited) InFlight() int { return len(l.slots) }

// Unwrap returns the remote underneath.
func (l *Limited) Unwrap() Remote { return l.r }

// heldSlot is the slot a context from Hold carries.
type heldSlot struct {
	l        *Limited
	released atomic.Bool
}

type heldKey struct{}

// Hold takes a slot of r's limit for the calls made with the returned
// context, waiting for one if all are taken, and returns the function that
// gives it back. Callers that time their calls take the slot first, so
// that time spent waiting for one doesn't count as the remote being slow.
// If r isn't limited, or ctx already holds a slot of r's, Hold takes
// nothing. A context whose slot was given back takes a slot again.
func Hold(ctx context.Context, r Remote) (context.Context, func(), error) {
	l, ok := r.(*Limited)
	if !ok {
		return ctx, func() {}, nil
	}
	return l.hold(ctx)
}

func (l *Limited) hold(ctx context.Context) (context.Context, func(), error) {
	if h, ok := ctx.Value(heldKey{}).(*heldSlot); ok && h.l == l && !h.released.Load() {
		return ctx, func() {}, nil
	}
	// A context already done gets no slot, even if one is free.
	if err := ctx.Err(); err != nil {
		return ctx, nil, err
	}
	select {
	case l.slots <- struct{}{}:
	case <-ctx.Done():
		return ctx, nil, ctx.Err()
	}
	h := &heldSlot{l: l}
	release := func() {
		if h.released.CompareAndSwap(false, true) {
			<-l.slots
		}
	}
	return context.WithValue(ctx, heldKey{}, h), release, nil
}

// releaseOnClose gives a download's slot back when its reader is closed.
type releaseOnClose struct {
	io.ReadCloser
	once    sync.Once
	release func()
}

func (r *releaseOnClose) Close() error {
	err := r.ReadCloser.Close()
	r.once.Do(r.release)
	return err
}

// List implements Remote.
func (l *Limited) List(ctx context.Context, dir string) ([]store.Entry, error) {
	ctx, release, err := l.hold(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	return l.r.List(ctx, dir)
}

// Stat implements Remote.
func (l *Limited) Stat(ctx context.Context, p string) (store.Entry, error) {
	ctx, release, err := l.hold(ctx)
	if err != nil {
		return store.Entry{}, err
	}
	defer release()
	return l.r.Stat(ctx, p)
}

// Open implements Remote. The slot is held until the reader is closed.
func (l *Limited) Open(ctx context.Context, p string) (io.ReadCloser, store.Entry, error) {
	ctx, release, err := l.hold(ctx)
	if err != nil {
		return nil, store.Entry{}, err
	}
	rc, e, err := l.r.Open(ctx, p)
	if err != nil {
		release()
		return nil, e, err
	}
	return &releaseOnClose{ReadCloser: rc, release: release}, e, nil
}

// OpenID implements IDReader. The slot is held until the reader is closed.
func (l *Limited) OpenID(ctx context.Context, id string) (io.ReadCloser, error) {
	ir, ok := l.r.(IDReader)
	if !ok {
		return nil, service.ErrNotSupported
	}
	ctx, release, err := l.hold(ctx)
	if err != nil {
		return nil, err
	}
	rc, err := ir.OpenID(ctx, id)
	if err != nil {
		release()
		return nil, err
	}
	return &releaseOnClose{ReadCloser: rc, release: release}, nil
}

// Put implements Remote.
func (l *Limited) Put(ctx context.Context, p string, in io.Reader, size int64, mtime time.Time) (store.Entry, error) {
	ctx, release, err := l.hold(ctx)
	if err != nil {
		return store.Entry{}, err
	}
	defer release()
	return l.r.Put(ctx, p, in, size, mtime)
}

// PutIf implements ConditionalRemote.
func (l *Limited) PutIf(ctx context.Context, u service.Upload) (store.Entry, error) {
	cr, ok := l.r.(ConditionalRemote)
	if !ok {
		return store.Entry{}, service.ErrNotSupported
	}
	ctx, release, err := l.hold(ctx)
	if err != nil {
		return store.Entry{}, err
	}
	defer release()
	return cr.PutIf(ctx, u)
}

// Mkdir implements Remote.
func (l *Limited) Mkdir(ctx context.Context, p string) error {
	ctx, release, err := l.hold(ctx)
	if err != nil {
		return err
	}
	defer release()
	return l.r.Mkdir(ctx, p)
}

// Move implements Remote.
func (l *Limited) Move(ctx context.Context, from, to string, dir bool) error {
	ctx, release, err := l.hold(ctx)
	if err != nil {
		return err
	}
	defer release()
	return l.r.Move(ctx, from, to, dir)
}

// Delete implements Remote.
func (l *Limited) Delete(ctx context.Context, p string) error {
	ctx, release, err := l.hold(ctx)
	if err != nil {
		return err
	}
	defer release()
	return l.r.Delete(ctx, p)
}

// Rmdir implements Remote.
func (l *Limited) Rmdir(ctx context.Context, p string) error {
	ctx, release, err := l.hold(ctx)
	if err != nil {
		return err
	}
	defer release()
	return l.r.Rmdir(ctx, p)
}

// ChangeNotify implements Notifier, without a slot (see Limited).
func (l *Limited) ChangeNotify(ctx context.Context, notify func(p string, dir bool), interval time.Duration) (bool, error) {
	n, ok := l.r.(Notifier)
	if !ok {
		return false, nil
	}
	return n.ChangeNotify(ctx, notify, interval)
}

// ChangeFeed implements Feeder, without a slot (see Limited).
func (l *Limited) ChangeFeed(ctx context.Context) (service.ChangeFeed, error) {
	f, ok := l.r.(Feeder)
	if !ok {
		return nil, nil
	}
	return f.ChangeFeed(ctx)
}

// QuotaFull implements QuotaReporter.
func (l *Limited) QuotaFull(err error) bool {
	q, ok := l.r.(QuotaReporter)
	return ok && q.QuotaFull(err)
}

// HashType implements Remote.
func (l *Limited) HashType() hash.Type { return l.r.HashType() }

// Precision implements Remote.
func (l *Limited) Precision() time.Duration { return l.r.Precision() }

// Traits implements Remote.
func (l *Limited) Traits() Traits { return l.r.Traits() }

// String implements Remote.
func (l *Limited) String() string { return l.r.String() }
