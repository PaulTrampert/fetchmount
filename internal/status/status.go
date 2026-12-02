// Package status names a node's sync state as users see it: in the
// user.cloudfs.status xattr, over D-Bus, and in the CLI (PLAN.md §10).
package status

import (
	"context"

	"github.com/PaulTrampert/cloud-fs/internal/activity"
	"github.com/PaulTrampert/cloud-fs/internal/store"
)

// Status values.
const (
	CloudOnly = "cloud-only"     // stub
	Local     = "local"          // downloaded, in sync
	Pending   = "pending-upload" // changed locally, upload queued
	LocalOnly = "local-only"     // matches the ignore list; never synced
	Conflict  = "conflict"       // part of an unresolved conflict (§9)
	Syncing   = "syncing"        // being downloaded or uploaded right now
	Error     = "error"          // its last download or upload failed
	Dir       = "dir"
)

// All lists every file status (not Dir), for icon sets and tests.
var All = []string{CloudOnly, Local, Pending, LocalOnly, Conflict, Syncing, Error}

// Flags are the facts about a node that aren't in its DB row.
type Flags struct {
	Conflict bool // part of an unresolved conflict
	Syncing  bool // a transfer is in progress
	Error    bool // its last transfer failed
}

// Of returns n's status. A conflict hides everything else; a transfer in
// progress hides an earlier failure (it is the retry).
func Of(n *store.Node, f Flags) string {
	switch {
	case n.IsDir():
		return Dir
	case f.Conflict:
		return Conflict
	case f.Syncing:
		return Syncing
	case f.Error:
		return Error
	case n.State == store.StateStub:
		return CloudOnly
	case n.LocalOnly:
		return LocalOnly
	case n.State == store.StateDirty:
		return Pending
	default:
		return Local
	}
}

// Lookup returns n's status, finding its flags in db and act (which may
// be nil), and whether it is in conflict.
func Lookup(ctx context.Context, db *store.DB, act *activity.Tracker, n *store.Node) (string, bool, error) {
	if n.IsDir() {
		return Dir, false, nil
	}
	var f Flags
	var err error
	if f.Conflict, err = db.InConflict(ctx, n.ID); err != nil {
		return "", false, err
	}
	f.Syncing = act.Syncing(n.ID)
	_, f.Error = act.Failed(n.ID)
	return Of(n, f), f.Conflict, nil
}
