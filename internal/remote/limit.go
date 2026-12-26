package remote

import (
	"container/list"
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
// connections, and reads fail. FTP is the same. Other backends are limited
// only when the profile asks (max_remote_ops).
//
// Every call holds a slot while it runs, and a download (Open, OpenID)
// holds its slot until its reader is closed. A call made with a context
// from Hold uses the slot Hold took rather than taking another, so code
// that holds a slot and calls the remote again can't deadlock on the limit.
//
// A call the daemon gives up on (a stalled download, a timed-out listing)
// may still be stuck in rclone, which doesn't always honour cancellation
// (rclone's sftp stat doesn't). Abandon gives such a call's slot back at
// once, so that a few stuck calls can't hold every slot and queue every
// read behind them until the connection dies (issue #136). At most n
// abandoned calls that haven't returned are counted at a time: past that,
// a remote that is truly hung keeps its slots, rather than making the
// daemon open new connections without end. A stuck call keeps its
// connection until it returns, so up to 2n connections may be open.
//
// A free slot goes to a call someone is waiting on (a context from
// Foreground, such as a read through the mount that needs a download)
// before any background call (listings, polls, uploads, downloads of
// pinned files), even one that has waited longer (issue #137). Calls of
// the same kind take slots in the order they asked. Background calls
// run whenever no foreground call is waiting: they could starve only
// under a steady stream of foreground calls, and reads come in bursts.
// A background call that someone starts waiting on while it is queued can
// be moved to the foreground (Raisable, Raise; issue #143).
//
// Change notifications and change feeds aren't limited: they run for as
// long as the daemon does, and would keep a slot forever. Nor is the
// connectivity probe, which the daemon makes on the remote underneath, so
// that it can't queue behind long downloads and make the remote look
// offline.
type Limited struct {
	r Remote
	n int // the limit

	mu    sync.Mutex
	taken int // slots taken; while any call waits, all n are
	stuck int // abandoned calls that haven't returned
	// Calls waiting for a slot, oldest first (*waiter). Calls wait only
	// while every slot is taken: a slot given back goes straight to the
	// next waiter, foreground first.
	fg, bg list.List
}

// waiter is a call waiting for a slot.
type waiter struct {
	ready chan struct{} // closed once the call is handed a slot
	q     *list.List    // the queue it waits in
	e     *list.Element
	p     *priority // what Raise finds it by; nil if it can't be raised
}

var (
	_ Remote            = (*Limited)(nil)
	_ Notifier          = (*Limited)(nil)
	_ Feeder            = (*Limited)(nil)
	_ ConditionalRemote = (*Limited)(nil)
	_ IDReader          = (*Limited)(nil)
	_ QuotaReporter     = (*Limited)(nil)
	_ WebLinker         = (*Limited)(nil)
)

// NewLimited returns r limited to n operations at once (at least 1).
func NewLimited(r Remote, n int) *Limited {
	if n < 1 {
		n = 1
	}
	return &Limited{r: r, n: n}
}

// Limit is the number of operations that may run at once.
func (l *Limited) Limit() int { return l.n }

// InFlight is the number of slots taken now.
func (l *Limited) InFlight() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.taken
}

// Waiting is the number of calls waiting for a slot now.
func (l *Limited) Waiting() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.fg.Len() + l.bg.Len()
}

type foregroundKey struct{}

// Foreground marks the remote calls made with the returned context as
// ones someone is waiting on, such as the download a read through the
// mount needs: a Limited remote hands them a free slot before any call
// made without the mark (see Limited). A call that already holds a slot
// (Hold) uses it whatever its mark.
func Foreground(ctx context.Context) context.Context {
	return context.WithValue(ctx, foregroundKey{}, true)
}

// IsForeground reports whether ctx is marked by Foreground, or was raised
// by Raise.
func IsForeground(ctx context.Context) bool {
	if fg, _ := ctx.Value(foregroundKey{}).(bool); fg {
		return true
	}
	p := priorityOf(ctx)
	return p != nil && p.raised.Load()
}

type priorityKey struct{}

// priority is the priority of the calls made with a context from Raisable.
type priority struct {
	// raised is set by Raise, and never unset. For a Limited remote it is
	// set with l.mu held, so a call being queued meanwhile either sees it
	// or is found in the queue.
	raised atomic.Bool
}

func priorityOf(ctx context.Context) *priority {
	p, _ := ctx.Value(priorityKey{}).(*priority)
	return p
}

// Raisable returns a context whose calls can be moved to the foreground
// later, with Raise: for work that starts in the background but that
// someone may come to wait on, such as a pinned file's download that a
// read joins. Until then its calls have ctx's priority.
func Raisable(ctx context.Context) context.Context {
	p := &priority{}
	p.raised.Store(IsForeground(ctx))
	return context.WithValue(ctx, priorityKey{}, p)
}

// Raise makes the calls made on r with ctx (from Raisable, or derived from
// one) foreground ones, as if ctx were marked by Foreground: those made
// from now on, and those already waiting for a slot of r's limit. The
// latter go behind the foreground calls already waiting, which someone has
// waited on for longer. A call that has its slot isn't affected. Raise does
// nothing if ctx isn't from Raisable, or is in the foreground already.
func Raise(ctx context.Context, r Remote) {
	p := priorityOf(ctx)
	if p == nil || IsForeground(ctx) {
		return
	}
	l, ok := r.(*Limited)
	if !ok {
		p.raised.Store(true)
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	p.raised.Store(true)
	for e := l.bg.Front(); e != nil; {
		next := e.Next() // Remove clears e's links
		if w := e.Value.(*waiter); w.p == p {
			l.bg.Remove(e)
			w.q = &l.fg
			w.e = w.q.PushBack(w)
		}
		e = next
	}
}

// acquire takes a slot, waiting for one if all are taken, until ctx ends.
func (l *Limited) acquire(ctx context.Context) error {
	// A context already done gets no slot, even if one is free.
	if err := ctx.Err(); err != nil {
		return err
	}
	l.mu.Lock()
	if l.taken < l.n {
		// Nobody waits while a slot is free, so this jumps no queue.
		l.taken++
		l.mu.Unlock()
		return nil
	}
	w := &waiter{ready: make(chan struct{}), q: &l.bg, p: priorityOf(ctx)}
	if IsForeground(ctx) {
		w.q = &l.fg
	}
	w.e = w.q.PushBack(w)
	l.mu.Unlock()

	select {
	case <-w.ready:
		return nil
	case <-ctx.Done():
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	select {
	case <-w.ready:
		// Handed a slot just as ctx ended: pass it on.
		l.freeLocked()
	default:
		w.q.Remove(w.e)
	}
	return ctx.Err()
}

// freeLocked gives a slot back: to the oldest foreground waiter if there
// is one, else to the oldest background waiter, else to the pool. l.mu
// must be held.
func (l *Limited) freeLocked() {
	for _, q := range []*list.List{&l.fg, &l.bg} {
		if e := q.Front(); e != nil {
			q.Remove(e)
			close(e.Value.(*waiter).ready)
			return
		}
	}
	l.taken--
}

// Stuck is the number of abandoned calls that haven't returned yet.
func (l *Limited) Stuck() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.stuck
}

// Unwrap returns the remote underneath.
func (l *Limited) Unwrap() Remote { return l.r }

// heldSlot is the slot a context from Hold carries.
type heldSlot struct {
	l     *Limited
	state slotState // guarded by l.mu
}

type slotState int

const (
	slotHeld      slotState = iota
	slotAbandoned           // given back early; the call hasn't returned
	slotDone                // the call returned
)

// held reports whether h's slot is still taken by its call.
func (h *heldSlot) held() bool {
	h.l.mu.Lock()
	defer h.l.mu.Unlock()
	return h.state == slotHeld
}

// release ends h's call: it gives the slot back, or if the slot was
// abandoned, it only stops counting the call as stuck. A second release
// does nothing.
func (h *heldSlot) release() {
	l := h.l
	l.mu.Lock()
	defer l.mu.Unlock()
	switch h.state {
	case slotHeld:
		l.freeLocked()
	case slotAbandoned:
		l.stuck--
	}
	h.state = slotDone
}

// abandon gives h's slot back before its call returns, if fewer than the
// limit of abandoned calls are still stuck.
func (h *heldSlot) abandon() bool {
	l := h.l
	l.mu.Lock()
	defer l.mu.Unlock()
	if h.state != slotHeld || l.stuck >= l.n {
		return false
	}
	h.state = slotAbandoned
	l.stuck++
	l.freeLocked()
	return true
}

type heldKey struct{}

// Hold takes a slot of r's limit for the calls made with the returned
// context, waiting for one if all are taken, and returns the function that
// gives it back. Callers that time their calls take the slot first, so
// that time spent waiting for one doesn't count as the remote being slow.
// If r isn't limited, or ctx already holds a slot of r's, Hold takes
// nothing. A context whose slot was given back takes a slot again. A
// context from Foreground gets a slot ahead of those without the mark.
func Hold(ctx context.Context, r Remote) (context.Context, func(), error) {
	l, ok := r.(*Limited)
	if !ok {
		return ctx, func() {}, nil
	}
	return l.hold(ctx)
}

func (l *Limited) hold(ctx context.Context) (context.Context, func(), error) {
	if h, ok := ctx.Value(heldKey{}).(*heldSlot); ok && h.l == l && h.held() {
		return ctx, func() {}, nil
	}
	if err := l.acquire(ctx); err != nil {
		return ctx, nil, err
	}
	h := &heldSlot{l: l}
	return context.WithValue(ctx, heldKey{}, h), h.release, nil
}

// Abandon gives back the slot that ctx (from Hold) carries, for a call
// the daemon has given up on but that may still be stuck in rclone. ctx
// must be done, so the stuck call can't take further slots with it. When
// the call returns, the release function Hold returned gives nothing back
// a second time. Abandon reports whether the slot was given back: not if
// ctx holds no slot, if ctx isn't done, if the call has already returned,
// or if as many abandoned calls as the limit are still stuck, in which
// case the slot is kept until the call returns.
func Abandon(ctx context.Context) bool {
	h, ok := ctx.Value(heldKey{}).(*heldSlot)
	if !ok || ctx.Err() == nil {
		return false
	}
	return h.abandon()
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

// WebURL implements WebLinker.
func (l *Limited) WebURL(ctx context.Context, id string) (string, error) {
	wl, ok := l.r.(WebLinker)
	if !ok {
		return "", service.ErrNotSupported
	}
	ctx, release, err := l.hold(ctx)
	if err != nil {
		return "", err
	}
	defer release()
	return wl.WebURL(ctx, id)
}

// Locked implements LockedFolders. It makes no request, so it takes no slot.
func (l *Limited) Locked(id string, err error) bool {
	lf, ok := l.r.(LockedFolders)
	return ok && lf.Locked(id, err)
}

// LockedURL implements LockedFolders.
func (l *Limited) LockedURL(ctx context.Context, p string) (string, error) {
	lf, ok := l.r.(LockedFolders)
	if !ok {
		return "", service.ErrNotSupported
	}
	ctx, release, err := l.hold(ctx)
	if err != nil {
		return "", err
	}
	defer release()
	return lf.LockedURL(ctx, p)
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
