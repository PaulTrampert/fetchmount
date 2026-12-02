// Package status names a node's sync state as users see it: in the
// user.cloudfs.status xattr, over D-Bus, and in the CLI (PLAN.md §10).
package status

import "github.com/PaulTrampert/cloud-fs/internal/store"

// Status values.
const (
	CloudOnly = "cloud-only"     // stub
	Local     = "local"          // downloaded, in sync
	Pending   = "pending-upload" // changed locally, upload queued
	LocalOnly = "local-only"     // matches the ignore list; never synced
	Conflict  = "conflict"       // part of an unresolved conflict (§9)
	Dir       = "dir"
)

// Of returns n's status; inConflict says whether n is part of an
// unresolved conflict.
func Of(n *store.Node, inConflict bool) string {
	switch {
	case n.IsDir():
		return Dir
	case inConflict:
		return Conflict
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
