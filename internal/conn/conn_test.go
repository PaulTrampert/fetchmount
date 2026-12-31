package conn

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// The tests run in synctest bubbles (all but TestWatchNetworkStops, which
// needs a real netlink socket). Time there is a fake clock that moves only
// once every goroutine in the bubble is blocked, so the sleeps and time
// limits below measure the monitor's own schedule, however busy the machine
// is (#86).

// fakeProbe is a probe whose behaviour the test switches.
type fakeProbe struct {
	mu    sync.Mutex
	mode  string // "ok", "fail", "hang", "stuck" (ignores ctx)
	calls int
	stuck chan struct{}
}

func (p *fakeProbe) set(mode string) { p.mu.Lock(); p.mode = mode; p.mu.Unlock() }
func (p *fakeProbe) n() int          { p.mu.Lock(); defer p.mu.Unlock(); return p.calls }

func (p *fakeProbe) probe(ctx context.Context) error {
	p.mu.Lock()
	p.calls++
	mode := p.mode
	p.mu.Unlock()
	switch mode {
	case "fail":
		return errors.New("connection refused")
	case "throttled":
		return errSlowDown
	case "hang":
		<-ctx.Done()
		return ctx.Err()
	case "stuck":
		<-p.stuck
		return errors.New("finally gave up")
	}
	return nil
}

func start(t *testing.T, p *fakeProbe, o Options) *Monitor {
	t.Helper()
	o.Probe = p.probe
	if o.ProbeTimeout == 0 {
		o.ProbeTimeout = 100 * time.Millisecond
	}
	if o.MinBackoff == 0 {
		o.MinBackoff = 20 * time.Millisecond
		o.MaxBackoff = 50 * time.Millisecond
	}
	m := New(o)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go m.Run(ctx)
	return m
}

func waitState(t *testing.T, m *Monitor, want State, within time.Duration) time.Duration {
	t.Helper()
	start := time.Now()
	for {
		st, ch := m.Watch()
		if st == want {
			return time.Since(start)
		}
		select {
		case <-ch:
		case <-time.After(within - time.Since(start)):
			t.Fatalf("state %v, want %v after %v", m.State(), want, within)
		}
	}
}

func TestStartsDegradedThenProbes(t *testing.T) { synctest.Test(t, testStartsDegradedThenProbes) }

func testStartsDegradedThenProbes(t *testing.T) {
	p := &fakeProbe{mode: "ok"}
	m := New(Options{Probe: p.probe})
	if m.State() != Degraded {
		t.Errorf("initial state %v", m.State())
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go m.Run(ctx)
	waitState(t, m, Online, time.Second)
}

// Failure modes 3 and 4: the probe fails at once, so the monitor goes
// offline at once.
func TestFastFailure(t *testing.T) { synctest.Test(t, testFastFailure) }

func testFastFailure(t *testing.T) {
	p := &fakeProbe{mode: "ok"}
	var offline atomic.Int32 // OnOffline runs on the monitor's goroutine
	m := start(t, p, Options{OnOffline: func() { offline.Add(1) }})
	waitState(t, m, Online, time.Second)
	p.set("fail")
	m.Report(errors.New("connection refused"))
	if m.State() != Degraded {
		t.Errorf("after a failed request: %v, want degraded", m.State())
	}
	if d := waitState(t, m, Offline, time.Second); d > 500*time.Millisecond {
		t.Errorf("went offline after %v", d)
	}
	// The state changes just before OnOffline runs: let the monitor
	// finish.
	synctest.Wait()
	if n := offline.Load(); n != 1 {
		t.Errorf("OnOffline called %d times", n)
	}
	p.set("ok")
	waitState(t, m, Online, time.Second)
}

// OnOnline runs when an outage ends, not when the monitor first finds the
// remote or when throttling ends, and before the waiters are woken, so
// that the first request after an outage gets a fresh connection (issue
// #112).
func TestOnOnline(t *testing.T) { synctest.Test(t, testOnOnline) }

func testOnOnline(t *testing.T) {
	p := &fakeProbe{mode: "ok"}
	var online atomic.Int32
	var m *Monitor
	var woken atomic.Bool // a waiter was woken before OnOnline ran
	var watch <-chan struct{}
	m = start(t, p, Options{
		Throttle:     throttleOf,
		ThrottleHold: 50 * time.Millisecond,
		OnOnline: func() {
			online.Add(1)
			select {
			case <-watch:
				woken.Store(true)
			default:
			}
		},
	})
	waitState(t, m, Online, time.Second)
	synctest.Wait()
	if n := online.Load(); n != 0 {
		t.Errorf("OnOnline called %d times on first contact", n)
	}

	p.set("fail")
	m.Kick()
	waitState(t, m, Offline, time.Second)
	synctest.Wait()
	_, watch = m.Watch()
	p.set("ok")
	m.Retry()
	waitState(t, m, Online, time.Second)
	synctest.Wait()
	if n := online.Load(); n != 1 {
		t.Errorf("OnOnline called %d times after an outage", n)
	}
	if woken.Load() {
		t.Error("waiters were woken before OnOnline ran")
	}

	// Throttled → Online isn't an outage ending.
	m.Report(errSlowDown)
	waitState(t, m, Throttled, time.Second)
	time.Sleep(100 * time.Millisecond) // past the hold
	m.Kick()
	waitState(t, m, Online, time.Second)
	synctest.Wait()
	if n := online.Load(); n != 1 {
		t.Errorf("OnOnline called %d times after throttling", n)
	}
}

// A probe that fails after a request succeeded (one started during an
// outage that ended meanwhile) doesn't take the monitor offline: that
// failed the first reads after the outage (issue #112).
func TestStaleProbeFailure(t *testing.T) { synctest.Test(t, testStaleProbeFailure) }

func testStaleProbeFailure(t *testing.T) {
	p := &fakeProbe{mode: "ok"}
	var offline atomic.Int32
	m := start(t, p, Options{OnOffline: func() { offline.Add(1) }})
	waitState(t, m, Online, time.Second)
	p.set("hang")
	m.Kick()
	time.Sleep(150 * time.Millisecond) // the probe is running (100 ms coalescing)
	m.Report(nil)
	time.Sleep(200 * time.Millisecond) // past its timeout
	synctest.Wait()
	if m.State() != Online || offline.Load() != 0 {
		t.Errorf("state %v, OnOffline called %d times", m.State(), offline.Load())
	}
	// Without a success meanwhile, a failed probe still decides.
	m.Kick()
	waitState(t, m, Offline, time.Second)
}

// Failure modes 1, 2 and 5: the probe hangs; the timeout decides.
func TestHangingProbe(t *testing.T) { synctest.Test(t, testHangingProbe) }

func testHangingProbe(t *testing.T) {
	p := &fakeProbe{mode: "ok"}
	m := start(t, p, Options{})
	waitState(t, m, Online, time.Second)
	p.set("hang")
	m.Kick()
	d := waitState(t, m, Offline, time.Second)
	if d < 100*time.Millisecond {
		t.Errorf("offline after %v, before the probe timeout", d)
	}
	p.set("ok")
	waitState(t, m, Online, time.Second)
}

// A probe that ignores cancellation (rclone's sftp on a dead connection)
// doesn't stop the monitor, and no second probe piles up behind it.
func TestStuckProbe(t *testing.T) { synctest.Test(t, testStuckProbe) }

func testStuckProbe(t *testing.T) {
	p := &fakeProbe{mode: "ok", stuck: make(chan struct{})}
	m := start(t, p, Options{})
	waitState(t, m, Online, time.Second)
	p.set("stuck")
	m.Kick()
	waitState(t, m, Offline, time.Second)
	n := p.n()
	time.Sleep(200 * time.Millisecond) // several backoff periods
	if p.n() != n {
		t.Errorf("probes piled up behind a stuck one: %d → %d", n, p.n())
	}
	if m.State() != Offline {
		t.Errorf("state %v while the probe is stuck", m.State())
	}
	p.set("ok")
	close(p.stuck)
	waitState(t, m, Online, time.Second)
}

// A probe stuck since an outage doesn't override real requests that
// succeed after it: a new probe decides. Seen in the e2e nonet phase, where
// the state flapped online/offline (and reads failed) until the stuck
// probe returned.
func TestStaleStuckProbe(t *testing.T) { synctest.Test(t, testStaleStuckProbe) }

func testStaleStuckProbe(t *testing.T) {
	p := &fakeProbe{mode: "ok", stuck: make(chan struct{})}
	m := start(t, p, Options{})
	waitState(t, m, Online, time.Second)
	p.set("stuck")
	m.Kick()
	waitState(t, m, Offline, time.Second)
	m.Report(nil) // the network is back: a real request got through
	p.set("ok")   // new probes answer; the stuck one stays stuck
	for range 5 {
		m.Kick()
		time.Sleep(150 * time.Millisecond)
		if st := m.State(); st != Online {
			t.Fatalf("state %v after a successful request, with a stuck probe left over", st)
		}
	}
	close(p.stuck)
}

// But if the remote still hangs (the e2e tarpit: established connections
// work, new ones hang), the new probe hangs too and the monitor goes
// offline.
func TestStaleStuckProbeStillHanging(t *testing.T) { synctest.Test(t, testStaleStuckProbeStillHanging) }

func testStaleStuckProbeStillHanging(t *testing.T) {
	p := &fakeProbe{mode: "ok", stuck: make(chan struct{})}
	m := start(t, p, Options{})
	waitState(t, m, Online, time.Second)
	p.set("stuck")
	m.Kick()
	waitState(t, m, Offline, time.Second)
	m.Report(nil)
	m.Kick()
	waitState(t, m, Offline, time.Second)
	close(p.stuck)
}

// A network change or the user asking to sync doesn't wait for a probe stuck
// in a dial from the outage: a new one is started, on a new connection
// (#167). The old one's result, when it comes, changes nothing.
func TestRetryAbandonsStuckProbe(t *testing.T) {
	for name, retry := range map[string]func(*Monitor){
		"NetworkChanged": (*Monitor).NetworkChanged,
		"Retry":          (*Monitor).Retry,
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { testRetryAbandonsStuckProbe(t, retry) })
		})
	}
}

func testRetryAbandonsStuckProbe(t *testing.T, retry func(*Monitor)) {
	p := &fakeProbe{mode: "ok", stuck: make(chan struct{})}
	var drops atomic.Int32
	m := start(t, p, Options{OnOffline: func() { drops.Add(1) }})
	waitState(t, m, Online, time.Second)
	p.set("stuck")
	m.Kick()
	waitState(t, m, Offline, time.Second)
	p.set("ok") // the network is back; the old probe stays stuck
	m.Kick()    // not a reason to give up on it
	time.Sleep(500 * time.Millisecond)
	if st := m.State(); st != Offline {
		t.Fatalf("state %v with a stuck probe and no network event", st)
	}
	n := drops.Load()
	retry(m)
	if d := waitState(t, m, Online, time.Second); d > 150*time.Millisecond {
		t.Errorf("online %v after the event", d)
	}
	if got := drops.Load() - n; got != 1 {
		t.Errorf("dropped the stuck probe's connection %d times, want 1", got)
	}
	close(p.stuck) // it fails now
	time.Sleep(500 * time.Millisecond)
	if st := m.State(); st != Online {
		t.Errorf("state %v after the abandoned probe failed", st)
	}
}

// The event can come while the probe is still within its timeout: it gets
// that long, and is then abandoned at once.
func TestRetryDuringProbe(t *testing.T) { synctest.Test(t, testRetryDuringProbe) }

func testRetryDuringProbe(t *testing.T) {
	p := &fakeProbe{mode: "ok", stuck: make(chan struct{})}
	m := start(t, p, Options{})
	waitState(t, m, Online, time.Second)
	p.set("stuck")
	m.Kick()
	time.Sleep(150 * time.Millisecond) // 50 ms into the probe
	p.set("ok")
	m.NetworkChanged()
	waitState(t, m, Offline, 100*time.Millisecond)
	waitState(t, m, Online, 150*time.Millisecond)
	close(p.stuck)
}

// A flapping link doesn't pile up stuck probes, and once they return the
// monitor recovers by itself.
func TestRetriesAreBounded(t *testing.T) { synctest.Test(t, testRetriesAreBounded) }

func testRetriesAreBounded(t *testing.T) {
	p := &fakeProbe{mode: "ok", stuck: make(chan struct{})}
	m := start(t, p, Options{})
	waitState(t, m, Online, time.Second)
	n := p.n()
	p.set("stuck")
	for range 200 {
		m.NetworkChanged()
		time.Sleep(50 * time.Millisecond)
	}
	if got := p.n() - n; got != maxProbes {
		t.Errorf("%d probes stuck after many events, want %d", got, maxProbes)
	}
	if st := m.State(); st != Offline {
		t.Errorf("state %v while the probes are stuck", st)
	}
	// One of the old ones returning (not the current one, or not only)
	// makes room for the probe the last event asked for.
	p.set("ok")
	p.stuck <- struct{}{}
	waitState(t, m, Online, time.Second)
	close(p.stuck)
}

func TestSuccessfulRequestMeansOnline(t *testing.T) {
	synctest.Test(t, testSuccessfulRequestMeansOnline)
}

func testSuccessfulRequestMeansOnline(t *testing.T) {
	p := &fakeProbe{mode: "fail"}
	m := start(t, p, Options{MinBackoff: time.Hour, MaxBackoff: time.Hour})
	waitState(t, m, Offline, time.Second)
	m.Report(nil)
	if m.State() != Online {
		t.Errorf("state %v after a successful request", m.State())
	}
}

func TestKickProbesNow(t *testing.T) { synctest.Test(t, testKickProbesNow) }

func testKickProbesNow(t *testing.T) {
	p := &fakeProbe{mode: "fail"}
	m := start(t, p, Options{MinBackoff: time.Hour, MaxBackoff: time.Hour})
	waitState(t, m, Offline, time.Second)
	p.set("ok")
	m.Kick()
	if d := waitState(t, m, Online, time.Second); d > 500*time.Millisecond {
		t.Errorf("online %v after kick", d)
	}
}

func TestSubscribe(t *testing.T) { synctest.Test(t, testSubscribe) }

func testSubscribe(t *testing.T) {
	p := &fakeProbe{mode: "ok"}
	m := New(Options{Probe: p.probe})
	var mu sync.Mutex
	var got []State
	m.Subscribe(func(s State) { mu.Lock(); got = append(got, s); mu.Unlock() })
	m.Report(nil)
	m.Report(nil)
	m.Report(errors.New("x"))
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 2 || got[0] != Online || got[1] != Degraded {
		t.Errorf("notifications %v", got)
	}
}

func TestWatchNetworkStops(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- WatchNetwork(ctx, func() {}) }()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("WatchNetwork: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Error("WatchNetwork did not stop")
	}
}

// After a long outage the probe backoff is long. A network change restarts
// it, so if the first probe after the change comes too early (the network
// isn't usable yet), the next ones still come quickly.
func TestNetworkChangeRestartsBackoff(t *testing.T) {
	synctest.Test(t, testNetworkChangeRestartsBackoff)
}

func testNetworkChangeRestartsBackoff(t *testing.T) {
	p := &fakeProbe{mode: "fail"}
	m := start(t, p, Options{MinBackoff: 20 * time.Millisecond, MaxBackoff: 3 * time.Second})
	waitState(t, m, Offline, time.Second)
	time.Sleep(1500 * time.Millisecond) // the backoff grows past a second
	m.NetworkChanged()                  // probed at once: still failing
	time.Sleep(150 * time.Millisecond)
	p.set("ok")
	if d := waitState(t, m, Online, 3*time.Second); d > 700*time.Millisecond {
		t.Errorf("online %v after the network came back", d)
	}
}

// A probe refused for its credentials makes the monitor AuthFailed, not
// Offline: requests fail at once all the same, but probes become rare,
// and Retry (Sync Now) checks at once.
func TestAuthFailed(t *testing.T) { synctest.Test(t, testAuthFailed) }

func testAuthFailed(t *testing.T) {
	p := &fakeProbe{mode: "ok"}
	var resets atomic.Int32
	m := start(t, p, Options{
		IsAuth:       func(err error) bool { return err.Error() == "connection refused" },
		AuthInterval: time.Hour,
		OnOffline:    func() { resets.Add(1) },
	})
	waitState(t, m, Online, time.Second)
	if m.AuthError() != "" {
		t.Errorf("AuthError while online: %q", m.AuthError())
	}
	p.set("fail")
	m.Report(errors.New("refused"))
	waitState(t, m, AuthFailed, time.Second)
	if !m.Offline() || m.AuthError() != "connection refused" || m.State().String() != "auth" {
		t.Errorf("offline %v, error %q, state %q", m.Offline(), m.AuthError(), m.State())
	}
	synctest.Wait() // OnOffline runs just after the state changes
	if resets.Load() != 1 {
		t.Errorf("connection not dropped: OnOffline called %d times", resets.Load())
	}
	n := p.n()
	time.Sleep(200 * time.Millisecond) // many offline backoff periods
	if p.n() != n {
		t.Errorf("probed %d more times while signed out", p.n()-n)
	}
	p.set("ok")
	m.Retry()
	waitState(t, m, Online, time.Second)
	if m.AuthError() != "" {
		t.Errorf("AuthError after signing in again: %q", m.AuthError())
	}
}

var errSlowDown = errors.New("429 slow down")

func throttleOf(err error) (time.Duration, bool) { return 0, errors.Is(err, errSlowDown) }

// Throttling isn't an outage: probes that fail or hang meanwhile (rclone
// waiting as it was asked) keep it Throttled, a success doesn't end it
// early, and it ends with a probe once the hold is over.
func TestThrottled(t *testing.T) { synctest.Test(t, testThrottled) }

func testThrottled(t *testing.T) {
	p := &fakeProbe{mode: "ok"}
	m := start(t, p, Options{Throttle: throttleOf, ThrottleHold: 300 * time.Millisecond})
	waitState(t, m, Online, time.Second)
	m.Report(errSlowDown)
	if m.State() != Throttled || m.State().Down() {
		t.Fatalf("after a 429: %v", m.State())
	}
	p.set("hang")
	m.Kick()
	m.Report(errors.New("rclone gave up"))
	m.Report(nil)
	time.Sleep(150 * time.Millisecond)
	if m.State() != Throttled {
		t.Fatalf("during the hold: %v", m.State())
	}
	p.set("ok")
	waitState(t, m, Online, time.Second)

	// A probe that is itself throttled.
	p.set("throttled")
	m.Kick()
	waitState(t, m, Throttled, time.Second)
	// A refused sign-in still wins.
	m.mu.Lock()
	m.state = AuthFailed
	m.mu.Unlock()
	m.Throttled(0)
	if m.State() != AuthFailed {
		t.Errorf("throttling replaced AuthFailed: %v", m.State())
	}
}

var errRefused = errors.New("invalidRequest: invalidResourceId: ObjectHandle is Invalid")

// A request the remote answered with a refusal for that item counts as a
// success: no Degraded, no probe (issue #49). A failure still degrades.
func TestRefusalIsAnAnswer(t *testing.T) { synctest.Test(t, testRefusalIsAnAnswer) }

func testRefusalIsAnAnswer(t *testing.T) {
	p := &fakeProbe{mode: "ok"}
	m := start(t, p, Options{Refused: func(err error) bool { return errors.Is(err, errRefused) }})
	waitState(t, m, Online, time.Second)
	var changes atomic.Int32
	m.Subscribe(func(State) { changes.Add(1) })
	probes := p.n()
	for range 5 {
		m.Report(errRefused)
	}
	time.Sleep(50 * time.Millisecond)
	if m.State() != Online || changes.Load() != 0 || p.n() != probes {
		t.Errorf("after refusals: state %v, %d changes, %d probes", m.State(), changes.Load(), p.n()-probes)
	}

	// The probe hangs, so only reports move the state here.
	p.set("hang")
	m.Report(errors.New("connection reset by peer"))
	if m.State() != Degraded {
		t.Errorf("after a failure: %v", m.State())
	}
	m.Report(errRefused)
	if m.State() != Online {
		t.Errorf("after a refusal while degraded: %v", m.State())
	}
}
