package node

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"
	"syscall"

	"github.com/PaulTrampert/fetchmount/internal/store"
)

// lockedExt is the extension of the link files that stand for locked
// folders. Desktops go by it to open one with `fetchmount open-link`
// (PLAN.md §11.1).
const lockedExt = ".glink"

// lockedLink is the content of the link file for the locked folder called
// name on the remote. It has no address: `fetchmount open-link` asks the
// daemon for it, as View Online does, so an address that changes, or that
// can't be told yet, is never stored.
func lockedLink(name string) []byte {
	return fmt.Appendf(nil, "[fetchmount Link]\nName=%s\nOpen=online\n", strings.NewReplacer("\n", " ", "\r", " ").Replace(name))
}

// ListRefused is told that listing directory id failed with cause. If that
// says it opens only in the service's web interface (LockedBy), the
// directory is replaced with a link file that opens it there
// (store.Node.Locked, #158). It reports whether it was: the failure is then
// expected, and there is nothing to try again.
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
	gone, added, err := m.lock(ctx, id)
	if err != nil || added.ID == 0 {
		return false, err
	}
	m.log.Info("this folder can only be opened in the service's web interface; showing it as a link", "path", added.Path, "err", cause)
	if _, err := m.reconcileDir(ctx, n.ParentID, false); err != nil {
		return true, err
	}
	m.changed(gone)
	m.changed(added)
	if m.OnStale != nil {
		m.OnStale(added.ID) // write its content, as for any new link
	}
	return true, nil
}

// lock replaces directory id with a locked link, in the DB and (but for
// the link itself: reconcileDir) in the local directory. It returns the
// changes to report; added.ID is 0 if the directory stays. Called with
// m.mu held.
func (m *Manager) lock(ctx context.Context, id int64) (gone, added Change, err error) {
	err = m.apply(ctx, func(tx *store.Tx) (journal, error) {
		gone, added = Change{}, Change{}
		n, err := tx.Get(id)
		if err != nil {
			return journal{}, err
		}
		rel, err := tx.LocalPath(id)
		if err != nil {
			return journal{}, err
		}
		remotePath, err := tx.RemotePath(id)
		if err != nil {
			return journal{}, err
		}
		if busy, err := tx.Touching(remotePath); err != nil || busy {
			return journal{}, err // being renamed or removed: later
		}
		// Something in the local folder that the DB doesn't know is
		// adopted at the next start, never removed.
		if names, err := m.back.ReadDir(rel); err == nil && len(names) > 0 {
			return journal{}, nil
		}
		name, err := freeName(tx, n.ParentID, remoteName(n), lockedExt)
		if err != nil {
			return journal{}, err
		}
		nid, err := tx.Lock(id, name, lockedExt, lockedLink(remoteName(n)))
		if err != nil || nid == 0 {
			return journal{}, err
		}
		gone = Change{ID: id, Path: rel, Gone: true, Dir: true, Parent: n.ParentID, Name: n.Name}
		added = Change{ID: nid, Path: path.Join(path.Dir(rel), name), Added: true, Parent: n.ParentID, Name: name}
		return journal{Op: "rmdir", From: rel}, nil
	})
	return gone, added, err
}

// Unlock makes locked folder id an ordinary one again, to be listed: the
// remote lists it after all.
func (m *Manager) Unlock(ctx context.Context, id int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	var gone, added Change
	err := m.apply(ctx, func(tx *store.Tx) (journal, error) {
		gone, added = Change{}, Change{}
		n, err := tx.Get(id)
		if errors.Is(err, store.ErrNotFound) || (err == nil && (!n.Locked || n.IsDir())) {
			return journal{}, nil
		}
		if err != nil {
			return journal{}, err
		}
		rel, err := tx.LocalPath(id)
		if err != nil {
			return journal{}, err
		}
		nid, err := tx.Unlock(id)
		if err != nil {
			return journal{}, err
		}
		gone = Change{ID: id, Path: rel, Gone: true, Parent: n.ParentID, Name: n.Name}
		added = Change{ID: nid, Path: path.Join(path.Dir(rel), remoteName(n)), Added: true, Dir: true, Parent: n.ParentID, Name: remoteName(n)}
		return journal{Op: "unlink", From: rel}, nil
	})
	if err != nil || added.ID == 0 {
		return err
	}
	m.log.Info("a locked folder can be listed now; showing it as a folder", "path", added.Path)
	if _, err := m.reconcileDir(ctx, added.Parent, false); err != nil {
		return err
	}
	m.changed(gone)
	m.changed(added)
	return nil
}

// lockFolders turns locked folders that are still folders in the DB (from
// a build before #158 was released) into links, at start-up. One that got
// files meanwhile becomes an ordinary folder. Called with m.mu held.
func (m *Manager) lockFolders(ctx context.Context) error {
	locked, err := m.db.Locked(ctx)
	if err != nil {
		return err
	}
	for _, n := range locked {
		if !n.IsDir() {
			continue
		}
		_, added, err := m.lock(ctx, n.ID)
		if err == nil && added.ID == 0 {
			err = m.db.Update(ctx, func(tx *store.Tx) error { _, err := tx.Unlock(n.ID); return err })
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// lockedAt returns the locked folder that has name on the remote in
// directory parent, or nil. The name can't be seen locally, where the
// folder is a link with an extension, but on the remote it is taken:
// whatever was made here under it would end up in the folder, or clash
// with it.
func (m *Manager) lockedAt(tx *store.Tx, parent int64, name string) (*store.Node, error) {
	kids, err := tx.Children(parent)
	if err != nil {
		return nil, err
	}
	fold := m.traits().CaseInsensitive
	for _, k := range kids {
		if k.Locked && (remoteName(k) == name || fold && strings.EqualFold(remoteName(k), name)) {
			return k, nil
		}
	}
	return nil, nil
}

// lockedClash returns EEXIST if name in directory parent is a locked
// folder's on the remote.
func (m *Manager) lockedClash(tx *store.Tx, parent int64, name string) error {
	k, err := m.lockedAt(tx, parent, name)
	if err != nil || k == nil {
		return err
	}
	m.log.Warn("refused: the remote has a locked folder with this name", "name", name, "shown as", k.Name)
	return syscall.EEXIST
}

// freeName returns stem+ext, or "stem (2)"+ext and so on, whichever no
// entry of directory parent has, locally or on the remote, in any case.
func freeName(tx *store.Tx, parent int64, stem, ext string) (string, error) {
	kids, err := tx.Children(parent)
	if err != nil {
		return "", err
	}
	name := stem + ext
	for i := 2; ; i++ {
		taken := false
		for _, k := range kids {
			taken = taken || strings.EqualFold(k.Name, name) || strings.EqualFold(remoteName(k), name)
		}
		if !taken {
			return name, nil
		}
		name = fmt.Sprintf("%s (%d)%s", stem, i, ext)
	}
}

// adoptedName returns the name to adopt local entry name (at rel, in
// directory dir) under: its own, unless a locked folder has it on the
// remote. Then the entry is renamed to a free one, and that is returned;
// or "" for an empty directory, which is removed. Called with m.mu held.
func (m *Manager) adoptedName(ctx context.Context, dir int64, rel, name string, isDir bool) (string, error) {
	free := name
	err := m.db.Update(ctx, func(tx *store.Tx) error {
		k, err := m.lockedAt(tx, dir, name)
		if err != nil || k == nil {
			return err
		}
		ext := ""
		if !isDir {
			ext = path.Ext(name)
		}
		for stem := strings.TrimSuffix(name, ext); ; stem += " (2)" {
			if free, err = freeName(tx, dir, stem, ext); err != nil {
				return err
			}
			if _, err := m.back.Stat(path.Join(path.Dir(rel), free)); err != nil {
				return nil // free in the local directory too
			}
		}
	})
	if err != nil || free == name {
		return name, err
	}
	if isDir {
		if names, err := m.back.ReadDir(rel); err == nil && len(names) == 0 {
			return "", m.back.Rmdir(rel)
		}
	}
	m.log.Warn("a new local entry has the name of a locked folder on the remote; renaming it", "path", rel, "to", free)
	return free, m.back.Rename(rel, path.Join(path.Dir(rel), free))
}
