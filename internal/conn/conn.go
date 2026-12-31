// Package conn is the connectivity monitor (PLAN.md §8.9). It decides whether
// the remote can be reached, so that requests which need the network (stub
// hydration, uploads) fail at once while it can't, instead of each waiting
// for its own timeout.
//
// The state is driven by two things: the results of real requests, which
// callers pass to Report, and a cheap probe (listing the remote root) that
// the monitor runs itself. NetworkManager's view is not trusted: it still
// says "connected" when packets to the remote are silently dropped, so
// network change events only trigger an early probe (Kick).
//
// The failure modes it has to tell apart (§8.9):
//
//  1. remote silently unreachable: requests hang, so the probe times out;
//  2. the connection dies mid-session: calls on it hang (and rclone's sftp
//     ignores cancellation), so the probe times out and OnOffline lets the
//     owner throw the connection away;
//  3. no network at all: the probe fails at once (ENETUNREACH);
//  4. server up, service down: the probe fails at once (ECONNREFUSED);
//  5. server accepts TCP but never answers: the probe times out.
//
// A probe can also fail because the remote refuses our credentials (an
// OAuth token that can't be refreshed, a wrong password). That is
// AuthFailed rather than Offline: it behaves the same for requests, but
// retrying soon won't help, so it is probed rarely, and the user is told
// to sign in again.
package conn

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"
)

// State is the monitor's view of the remote.
type State int32

const (
	// Degraded: unknown, or a request just failed and a probe is due.
	// Requests are still attempted.
	Degraded State = iota
	// Online: the last probe or request succeeded.
	Online
	// Offline: the last probe failed. Requests that need the network fail
	// at once until a probe succeeds.
	Offline
	// AuthFailed: the last probe was refused for its credentials. Requests
	// fail at once, as when Offline, until a probe succeeds.
	AuthFailed
	// Throttled: the remote answers, but asked its clients to slow down
	// (HTTP 429 or 503, PLAN.md M7b). Requests are still attempted (rclone
	// waits as it was asked); calls that go quiet meanwhile aren't stuck,
	// and probes that fail or time out don't make it Offline. It lasts at
	// least Options.ThrottleHold after the last sign of throttling.
	Throttled
)

// Down reports whether requests that need the network should fail at once
// (Offline or AuthFailed).
func (s State) Down() bool { return s == Offline || s == AuthFailed }

func (s State) String() string {
	switch s {
	case Online:
		return "online"
	case Offline:
		return "offline"
	case AuthFailed:
		return "auth"
	case Throttled:
		return "throttled"
	default:
		return "degraded"
	}
}

// ErrOffline is returned (wrapped) by callers that refuse to use the network
// because the monitor says the remote can't be reached.
var ErrOffline = errors.New("remote is offline")

// Options configures a Monitor.
type Options struct {
	// Probe checks that the remote answers. It should honour ctx, but the
	// monitor doesn't rely on it: a probe still running at ProbeTimeout
	// counts as failed.
	Probe func(ctx context.Context) error
	// ProbeTimeout bounds one probe (default 10s).
	ProbeTimeout time.Duration
	// IdleInterval is how often to probe while online and no request has
	// succeeded recently (default 1m).
	IdleInterval time.Duration
	// MinBackoff and MaxBackoff bound the probe interval while offline
	// (defaults 1s and 30s). It doubles after each failed probe.
	MinBackoff, MaxBackoff time.Duration
	// OnOffline is called (from the monitor's goroutine) each time the state
	// becomes Offline or AuthFailed, e.g. to drop connections that may be
	// stuck, or that hold the old credentials. It is called again, still
	// Offline or AuthFailed, when Retry gives up on a stuck probe, so that
	// the new probe doesn't use the connection the old one is stuck on.
	OnOffline func()
	// OnOnline is called (likewise) each time the state becomes Online
	// after Offline or AuthFailed, e.g. to drop the connection the probes
	// used during the outage: rclone retries a failed request inside the
	// call, backing off a little more each time, so the probe that ended
	// the outage leaves its connection pacing every request by up to
	// seconds (issue #112). Not after Throttled: that backoff is wanted.
	OnOnline func()
	// IsAuth tells a failed probe that the remote refused the credentials
	// apart from one that couldn't reach it. Nil: never.
	IsAuth func(error) bool
	// AuthInterval is how often to probe while AuthFailed (default 5m):
	// often enough to notice new credentials (the config file is re-read
	// on every connection), rarely enough not to hammer a sign-in server.
	// Retry probes at once.
	AuthInterval time.Duration
	// Throttle tells an error that means "slow down" apart, with how long
	// the remote asked to wait (0 if it didn't say). Nil: never.
	Throttle func(error) (time.Duration, bool)
	// ThrottleHold is how long Throttled lasts after the last sign of it,
	// if the remote didn't say how long to wait (default 1m): long enough
	// not to flicker between requests that rclone retries.
	ThrottleHold time.Duration
	// Refused tells an error that is the remote's answer refusing one
	// item (forbidden, invalid for this item, …) apart from one that says
	// something about reaching it. Report counts such an answer as a
	// success. Nil: never.
	Refused func(error) bool
	Log     *slog.Logger
}

// Monitor tracks connectivity to one remote.
type Monitor struct {
	o    Options
	kick chan struct{}

	mu       sync.Mutex
	state    State
	changed  chan struct{} // closed and replaced on every state change
	lastOK   time.Time
	backoff  time.Duration
	probing  bool      // a probe goroutine is still running (maybe stuck)
	probeAt  time.Time // when it started
	probeGen int       // which probe that is: an abandoned one doesn't clear probing
	running  int       // probe goroutines still running, abandoned ones included
	retry    bool      // Retry was called: the next probe may abandon a stuck one
	authErr  string    // why the last probe was refused, while AuthFailed
	until    time.Time // throttled until then
	subs     []func(State)
}

// maxProbes is how many probes may be running when Retry gives up on a stuck
// one: the abandoned ones go on until the backend returns, which can take
// minutes, and a flapping link asks for a new one again and again.
const maxProbes = 4

// New returns a monitor in the Degraded (unknown) state. Call Run to start
// probing.
func New(o Options) *Monitor {
	if o.ProbeTimeout <= 0 {
		o.ProbeTimeout = 10 * time.Second
	}
	if o.IdleInterval <= 0 {
		o.IdleInterval = time.Minute
	}
	if o.MinBackoff <= 0 {
		o.MinBackoff = time.Second
	}
	if o.MaxBackoff < o.MinBackoff {
		o.MaxBackoff = max(30*time.Second, o.MinBackoff)
	}
	if o.AuthInterval <= 0 {
		o.AuthInterval = 5 * time.Minute
	}
	if o.ThrottleHold <= 0 {
		o.ThrottleHold = time.Minute
	}
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	return &Monitor{o: o, kick: make(chan struct{}, 1), changed: make(chan struct{}), backoff: o.MinBackoff}
}

// State returns the current state.
func (m *Monitor) State() State {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.state
}

// Offline reports whether requests needing the network should fail at once
// (Offline or AuthFailed).
func (m *Monitor) Offline() bool { return m.State().Down() }

// AuthError returns why the remote refused the credentials while
// AuthFailed, and "" otherwise.
func (m *Monitor) AuthError() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.state != AuthFailed {
		return ""
	}
	return m.authErr
}

// Watch returns the current state and a channel that is closed at the next
// state change.
func (m *Monitor) Watch() (State, <-chan struct{}) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.state, m.changed
}

// Subscribe registers f to be called (synchronously, from whichever
// goroutine changed the state) after every state change. f must not block.
func (m *Monitor) Subscribe(f func(State)) {
	m.mu.Lock()
	m.subs = append(m.subs, f)
	m.mu.Unlock()
}

// Report records the outcome of a real request that needed the network. A
// success proves the remote is reachable. A failure makes the state
// Degraded and triggers a probe; only the probe declares the remote
// offline, because one failed request may just be a bad file. Callers
// should not report errors that say nothing about connectivity (not found,
// cancelled by the user, …).
//
// An error that Options.Refused recognises as the remote refusing one item
// counts as a success rather than as nothing: the service received the
// request and answered it, which is the same evidence of reachability a
// success gives (and what the change feed already does for an expired
// cursor). It is decided here rather than by each caller so that every
// caller follows the same rule (issue #49: a folder the remote always
// refused to list made the state flip between Online and Degraded every
// few seconds).
func (m *Monitor) Report(err error) {
	if err != nil && m.o.Refused != nil && m.o.Refused(err) {
		err = nil
	}
	if err == nil {
		m.mu.Lock()
		m.lastOK = time.Now()
		m.mu.Unlock()
		m.set(m.answering())
		return
	}
	if d, ok := m.throttle(err); ok {
		m.Throttled(d)
		return
	}
	m.mu.Lock()
	st := m.state
	throttled := m.throttledLocked()
	m.mu.Unlock()
	if throttled {
		// Most likely rclone giving up on a throttled request; a probe
		// would only add to the load.
		return
	}
	if st == Online {
		m.set(Degraded)
	}
	m.Kick()
}

// Throttled records that the remote asked to slow down, for d (0: it
// didn't say): the state is Throttled for at least ThrottleHold, unless
// the credentials were refused.
func (m *Monitor) Throttled(d time.Duration) {
	m.mu.Lock()
	if u := time.Now().Add(max(d, m.o.ThrottleHold)); u.After(m.until) {
		m.until = u
	}
	st := m.state
	m.mu.Unlock()
	if st != AuthFailed {
		m.set(Throttled)
	}
}

func (m *Monitor) throttle(err error) (time.Duration, bool) {
	if m.o.Throttle == nil {
		return 0, false
	}
	return m.o.Throttle(err)
}

func (m *Monitor) throttledLocked() bool { return time.Now().Before(m.until) }

// answering is the state for a remote that just answered: Online, or
// still Throttled.
func (m *Monitor) answering() State {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.throttledLocked() {
		return Throttled
	}
	return Online
}

// NetworkChanged reports a change in the network configuration (a link,
// address or route event). It asks for a probe at once and, while offline,
// restarts the probe backoff: the network may need a few seconds after
// the event to become usable, so the probes right after it come quickly
// instead of after a backoff that grew during a long outage. A probe stuck
// since before the event is abandoned, as Retry does.
func (m *Monitor) NetworkChanged() { m.Retry() }

// Retry probes now and, while offline, restarts the probe backoff: the
// user asked to sync, so they shouldn't wait for a backoff that grew while
// the remote was away. Nor should they wait for a probe that has outlived
// its timeout: it is abandoned, and a new one started (issue #167).
func (m *Monitor) Retry() {
	m.mu.Lock()
	m.backoff = m.o.MinBackoff
	m.retry = true
	m.mu.Unlock()
	m.Kick()
}

// Kick asks for a probe as soon as possible (a request failed or went
// quiet, …). Kicks are coalesced.
func (m *Monitor) Kick() {
	select {
	case m.kick <- struct{}{}:
	default:
	}
}

func (m *Monitor) set(s State) {
	m.mu.Lock()
	if m.state == s {
		m.mu.Unlock()
		return
	}
	old := m.state
	m.state = s
	changed := m.changed
	m.changed = make(chan struct{})
	if s == Online {
		m.backoff = m.o.MinBackoff
	}
	subs := append([]func(State){}, m.subs...)
	m.mu.Unlock()

	m.o.Log.Info("connectivity changed", "from", old, "to", s)
	switch {
	case s.Down() && m.o.OnOffline != nil:
		m.o.OnOffline()
	case old.Down() && s == Online && m.o.OnOnline != nil:
		m.o.OnOnline()
	}
	// Only now are the waiters woken (Watch): those that start a request
	// at once get the connection OnOffline or OnOnline left them.
	close(changed)
	for _, f := range subs {
		f(s)
	}
}

// Run probes until ctx ends: at once, then on the schedule for the current
// state, and whenever kicked.
func (m *Monitor) Run(ctx context.Context) {
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		case <-m.kick:
			// Coalesce bursts (a link change produces several events).
			select {
			case <-ctx.Done():
				return
			case <-time.After(100 * time.Millisecond):
			}
			select {
			case <-m.kick:
			default:
			}
		}
		m.probe(ctx)
		timer.Reset(m.nextProbe())
	}
}

// nextProbe returns how long to wait before the next scheduled probe.
func (m *Monitor) nextProbe() time.Duration {
	m.mu.Lock()
	defer m.mu.Unlock()
	switch m.state {
	case Online:
		// Real traffic counts as a probe.
		if d := time.Until(m.lastOK.Add(m.o.IdleInterval)); d > 0 {
			return d
		}
		return m.o.IdleInterval
	case Offline:
		d := m.backoff
		m.backoff = min(m.backoff*2, m.o.MaxBackoff)
		return d
	case AuthFailed:
		return m.o.AuthInterval
	case Throttled:
		// When it should be over (a probe ends it).
		return max(time.Until(m.until), m.o.MinBackoff)
	default:
		return m.o.MinBackoff
	}
}

// probe runs one probe and updates the state.
func (m *Monitor) probe(ctx context.Context) {
	m.mu.Lock()
	dropConn := false
	if m.probing {
		// The previous probe is still stuck in the backend: that's an
		// answer, unless a real request has succeeded since it started.
		// Then it is left over from an outage that is over (rclone's sftp
		// can sit in a dead dial long after the network is back): it is
		// abandoned, and a new probe decides. Calling the remote offline on
		// its account would flap the state, and fail reads, until it
		// returned.
		//
		// It is also abandoned if the network changed or the user asked to
		// sync (Retry): it may be waiting on a connection, or a dial, from
		// the outage, and TCP waits longer between tries the longer it has
		// been trying (issue #167). Not while Throttled: then it is most
		// likely waiting as it was asked to, and requests aren't held up.
		// At maxProbes, m.retry is kept, so a scheduled probe goes ahead
		// once an old one has returned.
		switch {
		case m.lastOK.After(m.probeAt):
			m.o.Log.Debug("abandoning a probe stuck since before the last success")
		case m.retry && m.state.Down() && m.running < maxProbes:
			m.o.Log.Debug("abandoning a stuck probe to try again", "after", time.Since(m.probeAt).Round(time.Millisecond))
			dropConn = true
		default:
			throttled := m.throttledLocked()
			m.mu.Unlock()
			m.o.Log.Debug("previous probe still running")
			if throttled {
				m.set(Throttled) // waiting out the throttling, most likely
				return
			}
			m.set(Offline)
			return
		}
	}
	m.retry = false
	m.running++
	m.probing = true
	m.probeAt = time.Now()
	m.probeGen++
	gen := m.probeGen
	m.mu.Unlock()
	if dropConn && m.o.OnOffline != nil {
		m.o.OnOffline()
	}

	pctx, cancel := context.WithTimeout(ctx, m.o.ProbeTimeout)
	defer cancel()
	res := make(chan error, 1)
	start := time.Now()
	go func() {
		err := m.o.Probe(pctx)
		m.mu.Lock()
		m.running--
		if m.probeGen == gen {
			m.probing = false
		}
		m.mu.Unlock()
		res <- err
	}()
	var err error
	select {
	case err = <-res:
	case <-pctx.Done():
		err = pctx.Err()
	}
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		m.mu.Lock()
		stale := m.lastOK.After(start)
		m.mu.Unlock()
		if stale {
			// A request succeeded while this probe was failing: it most
			// likely started during an outage that is now over, and
			// spent its time on the outage's connection. Going offline
			// on its account would fail the reads that just started
			// (issue #112).
			m.o.Log.Debug("ignoring a probe that failed after a request succeeded", "err", err, "after", time.Since(start).Round(time.Millisecond))
			return
		}
	}
	if err != nil && m.o.IsAuth != nil && m.o.IsAuth(err) {
		m.o.Log.Warn("the remote refused the credentials: sign in again (fetchmount remote reconnect)", "err", err)
		m.mu.Lock()
		m.authErr = err.Error()
		m.mu.Unlock()
		m.set(AuthFailed)
		return
	}
	if d, ok := m.throttle(err); err != nil && ok {
		m.Throttled(d)
		return
	}
	if err != nil {
		m.o.Log.Debug("probe failed", "err", err, "after", time.Since(start).Round(time.Millisecond))
		m.mu.Lock()
		throttled := m.throttledLocked()
		m.mu.Unlock()
		if throttled {
			// rclone waiting out the throttling within the probe's time,
			// most likely, rather than an outage.
			m.set(Throttled)
			return
		}
		m.set(Offline)
		return
	}
	m.mu.Lock()
	m.lastOK = time.Now()
	m.mu.Unlock()
	m.set(m.answering())
}
