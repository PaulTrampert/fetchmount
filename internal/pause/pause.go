// Package pause is the switch behind "Pause syncing" (PLAN.md §10.1,
// §10.3). While paused, nothing is sent to the remote and it isn't
// watched for changes: the outbox, the remote watcher and background
// re-downloads wait. Files keep working: downloaded files are read and
// written locally as usual, and opening a cloud-only file still downloads
// it, because the user asked for that file.
package pause

import "sync"

// Gate is the pause switch. The zero value is not paused; a nil *Gate is
// never paused.
type Gate struct {
	mu      sync.Mutex
	paused  bool
	changed chan struct{}
}

// New returns a gate in the given state.
func New(paused bool) *Gate { return &Gate{paused: paused, changed: make(chan struct{})} }

// Paused reports whether syncing is paused.
func (g *Gate) Paused() bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.paused
}

// Watch returns the state and a channel closed at the next change. A nil
// gate returns a channel that is never closed.
func (g *Gate) Watch() (bool, <-chan struct{}) {
	if g == nil {
		return false, nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.changed == nil {
		g.changed = make(chan struct{})
	}
	return g.paused, g.changed
}

// Set changes the state, and reports whether it changed.
func (g *Gate) Set(paused bool) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.paused == paused {
		return false
	}
	g.paused = paused
	if g.changed != nil {
		close(g.changed)
	}
	g.changed = make(chan struct{})
	return true
}
