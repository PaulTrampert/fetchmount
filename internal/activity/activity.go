// Package activity tracks transfers in progress and recent sync events,
// for the syncing and error statuses (PLAN.md §10.2) and the tray's
// recent activity list (§10.3). It is in memory only: after a restart
// nothing is syncing, and errors show again when the work is retried.
package activity

import (
	"sync"
	"time"
)

// Kind says what an event was.
type Kind string

const (
	Download Kind = "download"
	Upload   Kind = "upload"
	Delete   Kind = "delete"
	Move     Kind = "move"
	Mkdir    Kind = "mkdir"
)

// Event is one finished piece of work.
type Event struct {
	Time time.Time
	Kind Kind
	Path string // relative to the mount; for a move, the source
	To   string // a move's destination
	Err  string // empty if it succeeded
}

// Recent is how many events are kept.
const Recent = 50

// Tracker records activity. Its zero value is not usable; call New.
type Tracker struct {
	// OnChange, if set, is called (without the tracker's lock) when node
	// id starts or stops syncing, or its error is set or cleared.
	OnChange func(id int64)
	// OnEvent, if set, is called after every recorded event.
	OnEvent func(Event)

	mu     sync.Mutex
	active map[int64]int
	failed map[int64]string
	recent []Event // oldest first
	now    func() time.Time
}

// New returns an empty tracker.
func New() *Tracker {
	return &Tracker{active: map[int64]int{}, failed: map[int64]string{}, now: time.Now}
}

// Start records that a transfer of node id began. Every Start must be
// matched by one Finish. id 0 (no node) is allowed and only counts.
func (t *Tracker) Start(id int64) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.active[id]++
	first := t.active[id] == 1
	t.mu.Unlock()
	if first && id != 0 {
		t.changed(id)
	}
}

// Finish records the end of a transfer that Start began, and event e for
// it. A success (e.Err empty) clears the node's error. A failure sets it
// if mark is true; failures shown some other way (the remote is offline)
// pass false.
func (t *Tracker) Finish(id int64, e Event, mark bool) {
	if t == nil {
		return
	}
	if e.Time.IsZero() {
		e.Time = t.now()
	}
	t.mu.Lock()
	stopped := t.stop(id)
	_, had := t.failed[id]
	if e.Err == "" {
		delete(t.failed, id)
	} else if mark && id != 0 {
		t.failed[id] = e.Err
	}
	_, has := t.failed[id]
	t.recent = append(t.recent, e)
	if len(t.recent) > Recent {
		t.recent = append(t.recent[:0], t.recent[len(t.recent)-Recent:]...)
	}
	t.mu.Unlock()
	if id != 0 && (stopped || had != has) {
		t.changed(id)
	}
	if t.OnEvent != nil {
		t.OnEvent(e)
	}
}

// Abandon ends a transfer that Start began without recording anything (it
// was cancelled).
func (t *Tracker) Abandon(id int64) {
	if t == nil {
		return
	}
	t.mu.Lock()
	stopped := t.stop(id)
	t.mu.Unlock()
	if id != 0 && stopped {
		t.changed(id)
	}
}

// stop decrements id's transfer count and reports whether it reached 0.
func (t *Tracker) stop(id int64) bool {
	if t.active[id]--; t.active[id] <= 0 {
		delete(t.active, id)
		return true
	}
	return false
}

// Clear forgets node id's error (it was deleted, or its change was
// overtaken by another).
func (t *Tracker) Clear(id int64) {
	if t == nil {
		return
	}
	t.mu.Lock()
	_, had := t.failed[id]
	delete(t.failed, id)
	t.mu.Unlock()
	if had {
		t.changed(id)
	}
}

func (t *Tracker) changed(id int64) {
	if t.OnChange != nil {
		t.OnChange(id)
	}
}

// Syncing reports whether node id is being transferred.
func (t *Tracker) Syncing(id int64) bool {
	if t == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.active[id] > 0
}

// Failed returns node id's error, if its last transfer failed.
func (t *Tracker) Failed(id int64) (string, bool) {
	if t == nil {
		return "", false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	e, ok := t.failed[id]
	return e, ok
}

// Counts returns the number of transfers in progress and of nodes in error.
func (t *Tracker) Counts() (syncing, failed int) {
	if t == nil {
		return 0, 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, n := range t.active {
		syncing += n
	}
	return syncing, len(t.failed)
}

// FailedIDs returns the nodes whose last transfer failed.
func (t *Tracker) FailedIDs() []int64 {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]int64, 0, len(t.failed))
	for id := range t.failed {
		out = append(out, id)
	}
	return out
}

// Events returns the recent events, newest first.
func (t *Tracker) Events() []Event {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]Event, len(t.recent))
	for i, e := range t.recent {
		out[len(out)-1-i] = e
	}
	return out
}
