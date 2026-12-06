package node

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"
	"syscall"
	"time"

	"github.com/PaulTrampert/fetchmount/internal/store"
)

// Errors returned by conflict handling.
var (
	// ErrBusy: the file is open for writing; try again once it's closed.
	ErrBusy = errors.New("node: file is open for writing")
	// ErrResolved: the conflict was already resolved.
	ErrResolved = errors.New("node: conflict already resolved")
)

// ConflictName returns the name the local version of name gets in a
// conflict (PLAN.md §9): "report (conflict host 2026-11-30 1432).odt".
// n > 1 adds a counter, for when that name is taken.
func ConflictName(name, host string, t time.Time, n int) string {
	base, ext := name, path.Ext(name)
	if ext == name || strings.Count(name, ".") == 1 && strings.HasPrefix(name, ".") {
		ext = "" // ".bashrc" has no extension
	}
	base = strings.TrimSuffix(name, ext)
	tag := "conflict"
	if host != "" {
		tag += " " + host
	}
	tag += " " + t.Format("2006-01-02 1504")
	if n > 1 {
		tag += fmt.Sprintf(" %d", n)
	}
	return base + " (" + tag + ")" + ext
}

// conflictCopyName picks a free conflict name in directory parent.
func (m *Manager) conflictCopyName(tx *store.Tx, parent int64, name string, now time.Time) (string, error) {
	for i := 1; ; i++ {
		c := ConflictName(name, m.Host, now, i)
		if _, err := tx.Lookup(parent, c); errors.Is(err, store.ErrNotFound) {
			return c, nil
		} else if err != nil {
			return "", err
		}
	}
}

// reportConflict tells OnConflict. Called with m.mu held.
func (m *Manager) reportConflict(c *store.Conflict) {
	m.log.Warn("conflict", "kind", c.Kind, "path", c.Path, "copy", c.CopyPath)
	if m.OnConflict != nil {
		m.OnConflict(c)
	}
}

// BothChanged resolves the conflict found by upload op: the file changed
// locally, and the remote no longer has the version it was based on, but
// rv. Keep both (§9): the local version moves to a conflict copy next to
// it, which is uploaded as a new file, and the file itself becomes a stub
// of the remote version (OnStale asks for it to be downloaded). The op is
// finished. ErrBusy means the file is open for writing: retry later.
func (m *Manager) BothChanged(ctx context.Context, op *store.Op, rv store.Version) (*store.Conflict, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	id := op.NodeID
	if m.writers[id] > 0 {
		return nil, ErrBusy
	}
	var c store.Conflict
	var parent int64
	var copyName string
	err := m.apply(ctx, func(tx *store.Tx) (journal, error) {
		n, err := tx.Get(id)
		if err != nil {
			return journal{}, err
		}
		if n.Kind != store.KindFile || n.State == store.StateStub {
			return journal{}, ErrNothingToUpload
		}
		rel, err := tx.LocalPath(id)
		if err != nil {
			return journal{}, err
		}
		parent = n.ParentID
		// One reading of the clock, so that the minute in the copy's name
		// is the conflict's recorded time.
		now := m.now()
		if copyName, err = m.conflictCopyName(tx, n.ParentID, n.Name, now); err != nil {
			return journal{}, err
		}
		copyID, err := tx.Insert(store.NewNode{Parent: n.ParentID, Name: copyName, Kind: store.KindFile,
			State: store.StateDirty, Mode: n.Mode, Size: n.Size, MTime: n.MTime})
		if err != nil {
			return journal{}, err
		}
		if err := tx.FinishOp(op.ID); err != nil {
			return journal{}, err
		}
		if err := tx.DropPending(id); err != nil {
			return journal{}, err
		}
		if err := tx.MakeStub(id, rv); err != nil {
			return journal{}, err
		}
		if err := m.enqueueUpload(tx, copyID, 0); err != nil {
			return journal{}, err
		}
		c = store.Conflict{Kind: store.ConflictBothChanged, NodeID: id, CopyID: copyID,
			Path: rel, CopyPath: path.Join(path.Dir("/"+rel), copyName)[1:], Remote: rv, Created: now}
		if c.ID, err = tx.AddConflict(c); err != nil {
			return journal{}, err
		}
		return journal{Op: "rename", From: rel, To: c.CopyPath}, nil
	})
	if err != nil {
		return nil, err
	}
	if err := m.back.MakeStub(c.Path); err != nil {
		m.log.Error("making a stub for the remote version", "path", c.Path, "err", err)
	}
	delete(m.queued, id)
	m.changed(Change{ID: id, Path: c.Path, Content: true})
	m.changed(Change{ID: c.CopyID, Path: c.CopyPath, Parent: parent, Name: copyName, Added: true})
	m.reportConflict(&c)
	if m.OnStale != nil {
		m.OnStale(id)
	}
	m.notify()
	return &c, nil
}

// RemoteDeleted records the conflict found by upload op: the file changed
// locally but is gone from the remote. The local version wins (it is
// uploaded again, by the op), so nothing is lost; the conflict is only
// reported, once.
func (m *Manager) RemoteDeleted(ctx context.Context, op *store.Op) (*store.Conflict, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	in, err := m.db.InConflict(ctx, op.NodeID)
	if err != nil || in {
		return nil, err
	}
	c := store.Conflict{Kind: store.ConflictRemoteDeleted, NodeID: op.NodeID}
	err = m.db.Update(ctx, func(tx *store.Tx) error {
		var err error
		if c.Path, err = tx.LocalPath(op.NodeID); err != nil {
			return err
		}
		c.ID, err = tx.AddConflict(c)
		return err
	})
	if err != nil {
		return nil, err
	}
	m.changed(Change{ID: op.NodeID, Path: c.Path})
	m.reportConflict(&c)
	return &c, nil
}

// LocalDeleted records the conflict found by delete op: the file was
// deleted locally, but someone changed it on the remote (to rv). The
// remote version wins: it isn't deleted, and the next listing brings it
// back as a stub. The op is finished.
func (m *Manager) LocalDeleted(ctx context.Context, op *store.Op, rv store.Version) (*store.Conflict, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c := store.Conflict{Kind: store.ConflictLocalDeleted, Path: op.Path, Remote: rv}
	err := m.db.Update(ctx, func(tx *store.Tx) error {
		if err := tx.FinishOp(op.ID); err != nil {
			return err
		}
		var err error
		c.ID, err = tx.AddConflict(c)
		return err
	})
	if err != nil {
		return nil, err
	}
	m.reportConflict(&c)
	return &c, nil
}

// Resolve settles conflict id, keeping store.KeepLocal, KeepRemote or
// KeepBoth:
//
//   - both changed: keeping both is what was done already; keeping the
//     local version puts the conflict copy in place of the file (as an
//     update of the remote file, which keeps its identity); keeping the
//     remote version deletes the conflict copy.
//   - deleted on the remote: keeping the remote version deletes the file;
//     otherwise it stays (and was uploaded again).
//   - deleted locally: keeping the local version deletes the file again;
//     otherwise it stays.
func (m *Manager) Resolve(ctx context.Context, id int64, keep string) error {
	switch keep {
	case store.KeepLocal, store.KeepRemote, store.KeepBoth:
	default:
		return fmt.Errorf("node: can't keep %q: choose %s, %s or %s", keep, store.KeepLocal, store.KeepRemote, store.KeepBoth)
	}
	c, err := m.db.GetConflict(ctx, id)
	if err != nil {
		return err
	}
	if !c.Resolved.IsZero() {
		return ErrResolved
	}
	switch {
	case c.Kind == store.ConflictBothChanged && keep == store.KeepLocal:
		err = m.keepCopy(ctx, c)
	case c.Kind == store.ConflictBothChanged && keep == store.KeepRemote:
		err = m.unlinkID(ctx, c.CopyID)
	case c.Kind == store.ConflictRemoteDeleted && keep == store.KeepRemote:
		err = m.unlinkID(ctx, c.NodeID)
	case c.Kind == store.ConflictLocalDeleted && keep == store.KeepLocal:
		n, lerr := m.db.LookupPath(ctx, c.Path)
		switch {
		case errors.Is(lerr, store.ErrNotFound):
		case lerr != nil:
			err = lerr
		default:
			err = m.unlinkID(ctx, n.ID)
		}
	}
	if err != nil {
		return err
	}
	m.log.Info("conflict resolved", "path", c.Path, "kept", keep)
	err = m.db.Update(ctx, func(tx *store.Tx) error { return tx.ResolveConflict(id, keep) })
	if err == nil {
		m.mu.Lock()
		for _, n := range []int64{c.NodeID, c.CopyID} {
			if n != 0 {
				if p, err := m.db.LocalPath(ctx, n); err == nil {
					m.changed(Change{ID: n, Path: p})
				}
			}
		}
		if m.OnResolved != nil {
			m.OnResolved(id)
		}
		m.mu.Unlock()
	}
	return err
}

// unlinkID deletes file id, if it still exists.
func (m *Manager) unlinkID(ctx context.Context, id int64) error {
	if id == 0 {
		return nil
	}
	n, err := m.db.Get(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	err = m.Unlink(ctx, n.ParentID, n.Name)
	if errors.Is(err, syscall.ENOENT) {
		return nil
	}
	return err
}

// keepCopy puts conflict c's copy in place of its file: the copy takes
// over the file's remote identity, and is uploaded to its path; the copy's
// own remote file is deleted.
func (m *Manager) keepCopy(ctx context.Context, c *store.Conflict) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.writers[c.NodeID] > 0 || m.writers[c.CopyID] > 0 {
		return ErrBusy
	}
	var dst, src *store.Node
	var from, to string
	err := m.apply(ctx, func(tx *store.Tx) (journal, error) {
		var err error
		src, err = tx.Get(c.CopyID)
		if errors.Is(err, store.ErrNotFound) {
			return journal{}, fmt.Errorf("the conflict copy %s is gone", c.CopyPath)
		}
		if err != nil {
			return journal{}, err
		}
		if dst, err = tx.Get(c.NodeID); errors.Is(err, store.ErrNotFound) {
			return journal{}, fmt.Errorf("%s is gone; rename the conflict copy instead", c.Path)
		} else if err != nil {
			return journal{}, err
		}
		if from, err = tx.LocalPath(src.ID); err != nil {
			return journal{}, err
		}
		if to, err = tx.LocalPath(dst.ID); err != nil {
			return journal{}, err
		}
		srcRemote, err := tx.RemotePath(src.ID)
		if err != nil {
			return journal{}, err
		}
		running, err := tx.HasRunning(src.ID)
		if err != nil {
			return journal{}, err
		}
		for _, id := range []int64{src.ID, dst.ID} {
			if err := tx.DropPending(id); err != nil {
				return journal{}, err
			}
			if err := tx.ResolveConflictsOf(id); err != nil {
				return journal{}, err
			}
		}
		if src.OnRemote || running {
			if err := tx.Enqueue(store.Op{Kind: store.OpDelete, Path: srcRemote}); err != nil {
				return journal{}, err
			}
		}
		// The copy's upload, if running, goes to the path deleted above:
		// what it uploads is no longer src's. Recorded as src's, its
		// version would replace the one inherited below, and src's next
		// upload would find "their" version changed: a second conflict
		// (#86).
		if err := tx.DetachRunning(src.ID); err != nil {
			return journal{}, err
		}
		if err := tx.InheritRemote(src.ID, dst.ID); err != nil {
			return journal{}, err
		}
		if err := tx.Delete(dst.ID); err != nil {
			return journal{}, err
		}
		if err := tx.Move(src.ID, dst.ParentID, dst.Name); err != nil {
			return journal{}, err
		}
		if err := tx.MarkDirty(src.ID); err != nil {
			return journal{}, err
		}
		if err := m.enqueueUpload(tx, src.ID, 0); err != nil {
			return journal{}, err
		}
		return journal{Op: "rename", From: from, To: to}, nil
	})
	if err != nil {
		return err
	}
	m.changed(Change{ID: dst.ID, Path: to, Gone: true, Parent: dst.ParentID, Name: dst.Name})
	m.changed(Change{ID: src.ID, Path: from, Gone: true, Parent: src.ParentID, Name: src.Name})
	m.changed(Change{ID: src.ID, Path: to, Added: true, Parent: dst.ParentID, Name: dst.Name})
	m.notify()
	return nil
}
