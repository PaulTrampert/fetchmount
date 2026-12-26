package node

import (
	"context"
	"errors"

	"github.com/PaulTrampert/fetchmount/internal/store"
)

// ListRefused is told that listing directory id failed with cause, and
// marks the directory as locked (store.Node.Locked, #158) if that says it
// opens only in the service's web interface (LockedBy). It reports whether
// the directory is locked now: the failure is then expected, and there is
// nothing to try again.
//
// Being refused is what decides, not how the folder looks in its parent's
// listing: a folder shared by someone else may look the same and list
// fine, and must never be locked. One that was ever listed isn't either
// (store.Tx.Lock).
func (m *Manager) ListRefused(ctx context.Context, id int64, cause error) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n, err := m.db.Get(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if n.RemoteID == "" || m.LockedBy == nil || !m.LockedBy(n.RemoteID, cause) {
		return false, nil
	}
	if n.Locked {
		return true, nil // tried again on request, and still refused
	}
	locked := false
	var rel string
	err = m.db.Update(ctx, func(tx *store.Tx) error {
		var err error
		if locked, err = tx.Lock(id); err != nil || !locked {
			return err
		}
		rel, err = tx.LocalPath(id)
		return err
	})
	if err != nil || !locked {
		return false, err
	}
	m.log.Info("this folder can only be opened in the service's web interface; showing it as locked", "path", rel, "err", cause)
	m.changed(Change{ID: id, Path: rel, Dir: true})
	return true, nil
}
