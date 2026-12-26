// Package status names a node's sync state as users see it: in the
// user.fetchmount.status xattr, over D-Bus, and in the CLI (PLAN.md §10).
package status

import (
	"context"

	"github.com/PaulTrampert/fetchmount/internal/activity"
	"github.com/PaulTrampert/fetchmount/internal/store"
)

// Status values. A pinned file shows Pinned once downloaded; until then
// it is CloudOnly (or Syncing), as in other sync clients.
const (
	CloudOnly = "cloud-only"     // stub
	Local     = "local"          // downloaded, in sync
	Pending   = "pending-upload" // changed locally, upload queued
	Pinned    = "pinned"         // downloaded, and pinned
	LocalOnly = "local-only"     // matches the ignore list; never synced
	Conflict  = "conflict"       // part of an unresolved conflict (§9)
	Syncing   = "syncing"        // being downloaded or uploaded right now
	Error     = "error"          // its last download or upload failed
	Online    = "online"         // a link file: the document exists only online (§11.1)
	Locked    = "locked"         // a folder that opens only in the service's web interface (§10.2)
	Dir       = "dir"
)

// All lists every status with an emblem (all but Dir), for icon sets and
// tests.
var All = []string{CloudOnly, Local, Pinned, Pending, LocalOnly, Conflict, Syncing, Error, Online, Locked}

// Flags are the facts about a node that aren't in its DB row.
type Flags struct {
	Conflict bool // part of an unresolved conflict
	Syncing  bool // a transfer is in progress
	Error    bool // its last transfer failed
	Pinned   bool // pinned (explicitly or inherited)
}

// Of returns n's status. A conflict hides everything else; a transfer in
// progress hides an earlier failure (it is the retry). A link file is
// Online whatever its state: its content is generated from the database,
// so it is always available, but the document it opens isn't on this
// device, and it can't be downloaded, pinned or freed. A rename or move of
// one still shows as Syncing, Error or Conflict like any other file.
func Of(n *store.Node, f Flags) string {
	switch {
	case n.IsDir():
		return ofDir(n)
	case f.Conflict:
		return Conflict
	case f.Syncing:
		return Syncing
	case f.Error:
		return Error
	case n.Link != nil:
		return Online
	case n.State == store.StateStub:
		return CloudOnly
	case n.LocalOnly:
		return LocalOnly
	case n.State == store.StateDirty:
		return Pending
	case f.Pinned:
		return Pinned
	default:
		return Local
	}
}

// ofDir returns directory n's status.
func ofDir(n *store.Node) string {
	if n.Locked {
		return Locked
	}
	return Dir
}

// Lookup returns n's status and flags, finding them in db and act (which
// may be nil). Only Pinned is looked up for a directory.
func Lookup(ctx context.Context, db *store.DB, act *activity.Tracker, n *store.Node) (string, Flags, error) {
	var f Flags
	var err error
	if f.Pinned, err = db.Pinned(ctx, n.ID); err != nil {
		return "", f, err
	}
	if n.IsDir() {
		return ofDir(n), f, nil
	}
	if f.Conflict, err = db.InConflict(ctx, n.ID); err != nil {
		return "", f, err
	}
	f.Syncing = act.Syncing(n.ID)
	_, f.Error = act.Failed(n.ID)
	return Of(n, f), f, nil
}
