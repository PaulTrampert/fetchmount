package daemon

import (
	"context"
	"time"

	"github.com/PaulTrampert/fetchmount/internal/conn"
)

// The profile's state as a whole, most urgent first. The mount root's
// user.fetchmount.profile xattr holds it, and file managers badge the
// root with it (issue #18). It mirrors tray_icon() in
// desktop/tray/fetchmount_tray/state.py for a single profile, so the
// folder and the tray agree.
const (
	ProfileAttention = "attention" // conflicts, or the remote refused the sign-in
	ProfileError     = "error"     // files whose last transfer failed
	ProfilePaused    = "paused"
	ProfileOffline   = "offline"
	ProfileSyncing   = "syncing" // transfers running or changes waiting
	ProfileSynced    = "synced"
)

// profileFacts is what the profile's state is worked out from.
type profileFacts struct {
	conflicts, errors, syncing, pending int
	paused                              bool
	conn                                conn.State
}

func profileState(f profileFacts) string {
	switch {
	case f.conflicts > 0 || f.conn == conn.AuthFailed:
		return ProfileAttention
	case f.errors > 0:
		return ProfileError
	case f.paused:
		return ProfilePaused
	case f.conn == conn.Offline:
		return ProfileOffline
	case f.syncing > 0 || f.pending > 0:
		return ProfileSyncing
	}
	return ProfileSynced
}

// ProfileState returns the profile's state (one of the Profile*
// constants), from the DB and in-memory state only.
func (d *desktop) ProfileState(ctx context.Context) (string, error) {
	var f profileFacts
	var err error
	if f.conflicts, err = d.db.ConflictCount(ctx); err != nil {
		return "", err
	}
	if f.errors, err = d.failedCount(ctx); err != nil {
		return "", err
	}
	if f.pending, err = d.db.OutboxLen(ctx); err != nil {
		return "", err
	}
	f.syncing, _ = d.act.Counts()
	f.paused = d.gate.Paused()
	f.conn = d.mon.State()
	return profileState(f), nil
}

// profileChanged says the profile's state may have changed. It never
// blocks: it may be called with the node manager's lock held.
func (d *desktop) profileChanged() {
	select {
	case d.kick <- struct{}{}:
	default:
	}
}

// How long watchProfile lets a burst of changes settle before working
// out the state, and how often it looks again while the profile is
// syncing: the end of a transfer and the removal of its outbox entry
// aren't reported as one change.
var (
	profileSettle  = 100 * time.Millisecond
	profileRecheck = 2 * time.Second
)

// watchProfile names the root in StatusChanged whenever the profile's
// state changes, so file managers repaint its badge.
func (d *desktop) watchProfile(ctx context.Context) {
	last, err := d.ProfileState(ctx)
	if err != nil {
		d.log.Warn("profile state", "err", err)
	}
	for {
		var recheck <-chan time.Time
		if last == ProfileSyncing {
			recheck = time.After(profileRecheck)
		}
		select {
		case <-ctx.Done():
			return
		case <-d.kick:
		case <-recheck:
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(profileSettle):
		}
		// Kicks during the settling time are covered by this look.
		select {
		case <-d.kick:
		default:
		}
		st, err := d.ProfileState(ctx)
		if err != nil {
			if ctx.Err() == nil {
				d.log.Warn("profile state", "err", err)
			}
			continue
		}
		if st != last {
			d.log.Info("profile state", "state", st, "was", last)
			last = st
			d.svc.StatusChanged("")
		}
	}
}
