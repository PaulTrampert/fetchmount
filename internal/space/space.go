// Package space keeps a profile's downloaded content in line with what the
// user asked for (PLAN.md §8.8): pinned files are downloaded without being
// opened, and when the content outgrows cache.max_size, or the disk's free
// space drops below cache.min_free, the least recently used files are made
// cloud-only again.
//
// Only unpinned, unchanged, closed files that nobody opened for
// KeepRecent are freed. Pinned content is never freed, even when it alone
// is over the limit: the limit gives way, with a warning, so nothing is
// freed and downloaded again in a loop. Pinned downloads do stop when the
// disk itself is too full (below cache.min_free).
package space

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/PaulTrampert/fetchmount/internal/conn"
	"github.com/PaulTrampert/fetchmount/internal/pause"
	"github.com/PaulTrampert/fetchmount/internal/store"
)

// Nodes is what the keeper needs from the node manager.
type Nodes interface {
	Evict(ctx context.Context, id int64, notUsedSince time.Time) (bool, int64, error)
	FlushAccessTimes(ctx context.Context) error
}

// Hydrator downloads stubs.
type Hydrator interface {
	Ensure(ctx context.Context, id int64) error
}

// Options configures a Keeper.
type Options struct {
	DB       *store.DB
	Nodes    Nodes
	Hydrator Hydrator
	// Conn, if set: pinned files aren't downloaded while it says the
	// remote can't be reached.
	Conn *conn.Monitor
	// Pause, if set: pinned files aren't downloaded while paused.
	Pause *pause.Gate
	// DiskFree returns the free space on the disk holding the content
	// (for MinFree). Required if MinFree is set.
	DiskFree func() (int64, error)
	// MaxSize is the most downloaded content to keep (0: no limit).
	MaxSize int64
	// MinFree is the disk space to keep free (0: no limit).
	MinFree int64
	// KeepRecent: files used more recently aren't freed.
	KeepRecent time.Duration
	// Interval is how often the limits are checked anyway (default 30 s),
	// besides after every download.
	Interval time.Duration
	// FlushInterval is how often access times are written (default 1 min).
	FlushInterval time.Duration
	// Workers is the number of pinned files downloaded at once (default 2).
	Workers int
	Log     *slog.Logger
}

// Keeper is the background worker; see the package comment.
type Keeper struct {
	o        Options
	pinWake  chan struct{}
	sizeWake chan struct{}

	mu       sync.Mutex
	warning  string
	cause    string              // what the warning is about, without its amounts
	retryAt  map[int64]time.Time // pinned downloads that failed: not before
	retryGap map[int64]time.Duration
	// sizeMu serialises freeing (the size loop, and making room for a
	// pinned download).
	sizeMu sync.Mutex
}

// New returns a keeper; call Run.
func New(o Options) *Keeper {
	if o.Interval <= 0 {
		o.Interval = 30 * time.Second
	}
	if o.FlushInterval <= 0 {
		o.FlushInterval = time.Minute
	}
	if o.Workers <= 0 {
		o.Workers = 2
	}
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	return &Keeper{o: o, pinWake: make(chan struct{}, 1), sizeWake: make(chan struct{}, 1),
		retryAt: map[int64]time.Time{}, retryGap: map[int64]time.Duration{}}
}

// Wake asks the keeper to look again: content arrived, something was
// pinned, the remote came back. It never blocks.
func (k *Keeper) Wake() {
	for _, c := range []chan struct{}{k.pinWake, k.sizeWake} {
		select {
		case c <- struct{}{}:
		default:
		}
	}
}

// Warning says why the limits can't be kept right now ("" if they are).
func (k *Keeper) Warning() string {
	if k == nil {
		return ""
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.warning
}

// setWarning sets the warning shown to the user. It is logged when its
// cause changes, not on every check: while files download over the limit,
// each check finds a slightly different amount.
func (k *Keeper) setWarning(cause, w string) {
	k.mu.Lock()
	changed := cause != k.cause
	k.warning, k.cause = w, cause
	k.mu.Unlock()
	if changed && w != "" {
		k.o.Log.Warn("space: " + w)
	} else if changed {
		k.o.Log.Info("space: within the limits again")
	}
}

// Run works until ctx ends.
func (k *Keeper) Run(ctx context.Context) {
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); k.pinLoop(ctx) }()
	go func() { defer wg.Done(); k.sizeLoop(ctx) }()
	wg.Wait()
	// The last access times, so a restart doesn't forget them.
	if err := k.o.Nodes.FlushAccessTimes(context.WithoutCancel(ctx)); err != nil {
		k.o.Log.Warn("writing access times", "err", err)
	}
}

func (k *Keeper) sizeLoop(ctx context.Context) {
	check := time.NewTicker(k.o.Interval)
	defer check.Stop()
	flush := time.NewTicker(k.o.FlushInterval)
	defer flush.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-flush.C:
			if err := k.o.Nodes.FlushAccessTimes(ctx); err != nil && ctx.Err() == nil {
				k.o.Log.Warn("writing access times", "err", err)
			}
			continue
		case <-check.C:
		case <-k.sizeWake:
		}
		if _, err := k.Enforce(ctx); err != nil && ctx.Err() == nil {
			k.o.Log.Warn("space: checking the limits", "err", err)
		}
	}
}

// Enforce frees least recently used files until the content is within the
// limits, if it can. It reports whether it is.
func (k *Keeper) Enforce(ctx context.Context) (bool, error) {
	k.sizeMu.Lock()
	defer k.sizeMu.Unlock()
	over, why, err := k.over(ctx, 0)
	if err != nil || over <= 0 {
		if err == nil {
			k.setWarning("", "")
		}
		return err == nil, err
	}
	freed, err := k.evict(ctx, over)
	if err != nil {
		return false, err
	}
	if freed >= over {
		k.setWarning("", "")
		return true, nil
	}
	k.setWarning(why, fmt.Sprintf("%s by %s; the rest is pinned, changed, open or used in the last %s",
		why, human(over-freed), span(k.o.KeepRecent)))
	return false, nil
}

// over returns by how many bytes the content is over the limits, with
// need more bytes about to be downloaded, and which limit that is.
// MaxSize only counts without need: pinned downloads don't answer to it.
func (k *Keeper) over(ctx context.Context, need int64) (int64, string, error) {
	var over int64
	var why string
	if k.o.MaxSize > 0 && need == 0 {
		u, err := k.o.DB.Usage(ctx)
		if err != nil {
			return 0, "", err
		}
		if d := u.Local - k.o.MaxSize; d > over {
			over, why = d, "downloaded files exceed cache.max_size ("+human(k.o.MaxSize)+")"
		}
	}
	if k.o.MinFree > 0 && k.o.DiskFree != nil {
		free, err := k.o.DiskFree()
		if err != nil {
			return 0, "", err
		}
		if d := k.o.MinFree + need - free; d > over {
			over, why = d, "free disk space is below cache.min_free ("+human(k.o.MinFree)+")"
		}
	}
	return over, why, nil
}

// evict frees least recently used files until want bytes are freed or
// nothing else may go, and returns how much it freed. Called with sizeMu
// held.
func (k *Keeper) evict(ctx context.Context, want int64) (int64, error) {
	cutoff := time.Now().Add(-k.o.KeepRecent)
	var freed int64
	skip := map[int64]bool{}
	for freed < want {
		cands, err := k.o.DB.Evictable(ctx, cutoff, len(skip)+100)
		if err != nil {
			return freed, err
		}
		progress := false
		for _, n := range cands {
			if skip[n.ID] {
				continue
			}
			skip[n.ID] = true
			progress = true
			ok, size, err := k.o.Nodes.Evict(ctx, n.ID, cutoff)
			if err != nil {
				return freed, err
			}
			if ok {
				freed += size
				k.o.Log.Info("space: freed least recently used file", "node", n.ID, "size", size, "last_used", n.LastAccess)
			}
			if freed >= want {
				break
			}
		}
		if !progress {
			break
		}
	}
	return freed, nil
}

func (k *Keeper) pinLoop(ctx context.Context) {
	// Failed downloads are tried again after their delay even without a
	// wake-up.
	retry := time.NewTicker(time.Minute)
	defer retry.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-k.pinWake:
		case <-retry.C:
		}
		if err := k.downloadPinned(ctx); err != nil && ctx.Err() == nil {
			k.o.Log.Warn("space: downloading pinned files", "err", err)
		}
	}
}

// stopped reports whether pinned files must wait: paused, or the remote
// can't be reached.
func (k *Keeper) stopped() bool {
	return k.o.Pause.Paused() || (k.o.Conn != nil && k.o.Conn.State().Down())
}

// downloadPinned downloads pinned stubs until none are left, the remote
// goes away, or the disk is too full. Each file is tried once per call;
// one that fails waits a while (a minute, doubling up to an hour).
func (k *Keeper) downloadPinned(ctx context.Context) error {
	tried := map[int64]bool{}
	for {
		if k.stopped() {
			return nil
		}
		stubs, err := k.o.DB.PinnedStubs(ctx, 0)
		if err != nil {
			return err
		}
		now := time.Now()
		var todo []*store.Node
		k.mu.Lock()
		for _, n := range stubs {
			if !tried[n.ID] && !now.Before(k.retryAt[n.ID]) {
				todo = append(todo, n)
			}
		}
		k.mu.Unlock()
		if len(todo) == 0 {
			return nil
		}
		sem := make(chan struct{}, k.o.Workers)
		var wg sync.WaitGroup
		var stop error
		var smu sync.Mutex
		// Bytes being downloaded: not on the disk yet, but they will be.
		var inflight atomic.Int64
		for _, n := range todo {
			tried[n.ID] = true
			smu.Lock()
			s := stop
			smu.Unlock()
			if s != nil || k.stopped() || ctx.Err() != nil {
				break
			}
			if ok, err := k.room(ctx, n.Size+inflight.Load()); err != nil || !ok {
				if err == nil {
					// The warning says so; wait for a wake-up.
					err = errNoRoom
				}
				smu.Lock()
				stop = err
				smu.Unlock()
				break
			}
			sem <- struct{}{}
			wg.Add(1)
			inflight.Add(n.Size)
			go func(n *store.Node) {
				defer wg.Done()
				defer func() { <-sem }()
				err := k.o.Hydrator.Ensure(ctx, n.ID)
				inflight.Add(-n.Size)
				k.done(n.ID, err)
				if err != nil && (errors.Is(err, conn.ErrOffline) || ctx.Err() != nil) {
					smu.Lock()
					stop = err
					smu.Unlock()
				}
			}(n)
		}
		wg.Wait()
		switch {
		case ctx.Err() != nil:
			return nil
		case errors.Is(stop, errNoRoom), errors.Is(stop, conn.ErrOffline):
			return nil
		case stop != nil:
			return stop
		}
	}
}

var errNoRoom = errors.New("space: no room")

// room makes room on the disk for need more bytes (cache.min_free) by
// freeing unpinned files if needed, and reports whether there is room.
func (k *Keeper) room(ctx context.Context, need int64) (bool, error) {
	if k.o.MinFree <= 0 || k.o.DiskFree == nil {
		return true, nil
	}
	k.sizeMu.Lock()
	defer k.sizeMu.Unlock()
	over, _, err := k.over(ctx, need)
	if err != nil || over <= 0 {
		return err == nil, err
	}
	freed, err := k.evict(ctx, over)
	if err != nil {
		return false, err
	}
	if freed < over {
		k.setWarning("pinned", "not enough free disk space to download the remaining pinned files (cache.min_free is "+
			human(k.o.MinFree)+")")
		return false, nil
	}
	return true, nil
}

// done records the outcome of a pinned download.
func (k *Keeper) done(id int64, err error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if err == nil || errors.Is(err, conn.ErrOffline) || errors.Is(err, context.Canceled) {
		delete(k.retryAt, id)
		delete(k.retryGap, id)
		return
	}
	gap := k.retryGap[id] * 2
	if gap == 0 {
		gap = time.Minute
	}
	gap = min(gap, time.Hour)
	k.retryGap[id] = gap
	k.retryAt[id] = time.Now().Add(gap)
}

// human formats a byte count briefly ("1.5 GiB").
func human(b int64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	v, i := float64(b), -1
	for v >= unit && i < 4 {
		v /= unit
		i++
	}
	n := strings.TrimSuffix(fmt.Sprintf("%.1f", v), ".0")
	if v >= 100 {
		n = fmt.Sprintf("%.0f", v)
	}
	return fmt.Sprintf("%s %ciB", n, "KMGTP"[i])
}

// span says how long d is for people ("10 minutes", "5 seconds"), as the
// warning is shown in the app window.
func span(d time.Duration) string {
	switch {
	case d >= time.Hour && d%time.Hour == 0:
		return plural(int(d/time.Hour), "hour")
	case d >= time.Minute && d%time.Minute == 0:
		return plural(int(d/time.Minute), "minute")
	case d%time.Second == 0:
		return plural(int(d/time.Second), "second")
	}
	return d.String()
}

func plural(n int, what string) string {
	if n == 1 {
		return "1 " + what
	}
	return fmt.Sprintf("%d %ss", n, what)
}
