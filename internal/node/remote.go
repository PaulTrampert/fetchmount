package node

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path"
	"time"

	"github.com/PaulTrampert/fetchmount/internal/store"
)

// Change describes a local change that other components (the FUSE frontend
// and the D-Bus service) may want to hear about.
type Change struct {
	ID   int64  // 0 for a new entry
	Path string // local path ("" is the root)
	// Parent and Name, if Name is set, identify a directory entry that
	// came (Added) or went (Gone) behind the kernel's back.
	Parent int64
	Name   string
	// Content is true if the node's content was replaced behind the back
	// of the kernel's page cache (a remote change), so the cache must go.
	Content bool
	// Gone is true if the entry went away: its node was deleted, or moved
	// elsewhere (and is then also reported Added there).
	Gone bool
	// Added is true if the entry is new.
	Added bool
	// Dir is true if the entry is a directory.
	Dir bool
}

// ErrStale is returned by ApplyRemote for a listing that may predate a
// change the outbox made to the remote: it must be taken again.
var ErrStale = errors.New("node: listing predates a remote change of ours")

// changed reports c to OnChange. Called with m.mu held.
func (m *Manager) changed(c Change) {
	if m.OnChange != nil {
		m.OnChange(c)
	}
}

// Gen returns the outbox generation: a counter bumped every time an
// outbox op completes. A remote listing taken under one generation can be
// applied only while it is still current (see ApplyRemote).
func (m *Manager) Gen() uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.gen
}

// OpDone records a finished move, delete or rmdir op.
func (m *Manager) OpDone(ctx context.Context, op *store.Op) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.gen++
	return m.db.FinishOp(ctx, op.ID)
}

func remoteName(n *store.Node) string {
	if n.RemoteName != "" {
		return n.RemoteName
	}
	return n.Name
}

// ApplyRemote brings directory dir in line with entries, a complete
// remote listing of it taken when Gen returned gen (PLAN.md §8.7):
//
//   - new remote entries become stubs (or unlisted directories);
//   - a stub that changed gets the new size and mtime;
//   - a downloaded file that changed keeps its content until the new
//     version has been downloaded (OnStale is called for it), so it stays
//     available offline;
//   - an entry gone from the remote goes locally too: a stub is removed,
//     downloaded content is moved to the trash (§6).
//
// Nothing is done to paths the outbox still has to change on the remote
// (the listing can't show them yet), nor to local changes: a file being
// written, changed but not uploaded, or never uploaded. Conflicts between
// those and the remote are found by the outbox, just before it sends
// them. If an outbox op finished since gen, ErrStale is returned and
// nothing is changed.
//
// It returns true if dir is now as the listing says: no entry was left out
// for one of the reasons above, and no downloaded file still has to get
// its new version. If false, the listing must be applied again some time,
// even if nothing more changes on the remote.
func (m *Manager) ApplyRemote(ctx context.Context, dir int64, entries []store.Entry, gen uint64, precision time.Duration) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.gen != gen {
		return false, ErrStale
	}
	complete := true
	var changes []Change
	var stale []int64
	var newLinks []string // local names: written at once (OnStale)
	now := time.Now()
	noEmptyDirs := m.traits().NoEmptyDirs
	err := m.db.Update(ctx, func(tx *store.Tx) error {
		changes, stale, newLinks = nil, nil, nil
		complete = true
		d, err := tx.Get(dir)
		if err != nil {
			return err
		}
		if !d.IsDir() {
			return errors.New("node: ApplyRemote on a file")
		}
		drel, err := tx.LocalPath(dir)
		if err != nil {
			return err
		}
		drem, err := tx.RemotePath(dir)
		if err != nil {
			return err
		}
		kids, err := tx.Children(dir)
		if err != nil {
			return err
		}
		byName := make(map[string]*store.Node, len(kids))
		for _, k := range kids {
			byName[remoteName(k)] = k
		}
		// Backing removals happen last, inside the transaction: a crash
		// after them but before the commit leaves the DB expecting content
		// that is gone (reconcile makes those stubs again, and the next
		// poll removes them), never content the DB has forgotten, which
		// would look like a new local file and be uploaded again.
		var trash, unlink []string
		remove := func(k *store.Node) error {
			rel := path.Join(drel, k.Name)
			// (A locked folder's link is generated: nothing to keep.)
			if k.IsDir() || (k.State != store.StateStub && !k.Locked) {
				trash = append(trash, rel)
			} else {
				unlink = append(unlink, rel)
			}
			if err := tx.ResolveConflictsOf(k.ID); err != nil {
				return err
			}
			changes = append(changes, Change{ID: k.ID, Path: rel, Gone: true, Dir: k.IsDir(), Parent: dir, Name: k.Name})
			return tx.Delete(k.ID)
		}

		seen := make(map[string]bool, len(entries))
		for _, e := range entries {
			if store.Reserved(dir, e.Name) {
				continue
			}
			seen[e.Name] = true
			if busy, err := tx.Touching(path.Join(drem, e.Name)); err != nil || busy {
				if err != nil {
					return err
				}
				complete = false
				continue
			}
			k := byName[e.Name]
			if k != nil && k.Locked && e.Kind == store.KindDir && e.RemoteID == k.RemoteID {
				// Still the same folder, shown as a link (ListRefused).
				l := k.LockedEntry(k.Name, k.LinkExt, k.Link)
				l.MTime = e.MTime
				e = l
			}
			rel := path.Join(drel, e.Local())
			switch {
			case k == nil:
				if err := tx.PutEntry(dir, e); err != nil {
					return err
				}
				if e.Link != nil {
					newLinks = append(newLinks, e.Local())
				}
				changes = append(changes, Change{Path: rel, Parent: dir, Name: e.Local(), Added: true})
			case k.LocalOnly || !k.OnRemote:
				// Local-only, or made here and not uploaded yet: the
				// outbox sorts out what's at the remote path.
				complete = false
			case k.Kind != e.Kind || (k.Link == nil) != (e.Link == nil):
				if keep, err := m.precious(tx, k); err != nil {
					return err
				} else if keep {
					complete = false
					continue
				}
				if err := remove(k); err != nil {
					return err
				}
				if err := tx.PutEntry(dir, e); err != nil {
					return err
				}
				if e.Link != nil {
					newLinks = append(newLinks, e.Local())
				}
				changes = append(changes, Change{Path: rel, Parent: dir, Name: e.Local(), Added: true})
			case k.IsDir():
				if err := tx.PutEntry(dir, e); err != nil {
					return err
				}
			default:
				rv := e.Version()
				changed := !rv.Same(k.Remote, precision) || !bytes.Equal(k.Link, e.Link)
				if changed || k.RemoteID != e.RemoteID {
					if err := tx.PutEntry(dir, e); err != nil {
						return err
					}
					// A new ID alone isn't a change to the file: the first
					// listing that has IDs gives every file one.
					if changed && k.State == store.StateStub {
						changes = append(changes, Change{ID: k.ID, Path: rel})
					}
				}
				if k.State == store.StateClean && (!rv.Same(k.Base, precision) || !bytes.Equal(k.Link, e.Link)) {
					stale = append(stale, k.ID)
				}
			}
		}
		for _, k := range kids {
			name := remoteName(k)
			if seen[name] || k.LocalOnly || !k.OnRemote || store.Reserved(dir, name) {
				continue
			}
			if busy, err := tx.Touching(path.Join(drem, name)); err != nil || busy {
				if err != nil {
					return err
				}
				complete = false
				continue
			}
			if keep, err := m.precious(tx, k); err != nil || keep {
				if err != nil {
					return err
				}
				complete = false
				m.log.Info("deleted on the remote, but has local changes; keeping it", "path", path.Join(drel, k.Name))
				continue
			}
			if k.IsDir() && noEmptyDirs {
				// The remote can't hold empty directories, so one with no
				// files below it is never listed; that doesn't mean it was
				// deleted. One whose files are all gone from the remote
				// was (they were deleted with it).
				if has, err := m.hasRemoteFiles(tx, k); err != nil || !has {
					if err != nil {
						return err
					}
					continue
				}
			}
			if err := remove(k); err != nil {
				return err
			}
		}
		if err := tx.MarkListed(dir); err != nil {
			return err
		}
		for _, rel := range trash {
			if err := m.back.Trash(rel, now); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		for _, rel := range unlink {
			if err := m.back.Unlink(rel); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	for _, c := range changes {
		if c.Gone {
			m.log.Info("deleted on the remote", "path", c.Path)
		}
	}
	// Removals are reported first, so whoever sees the new entries
	// below has (barring the kernel's asynchronous invalidation) already
	// lost the old ones.
	for _, c := range changes {
		if c.Gone {
			m.changed(c)
		}
	}
	// New stubs and directories.
	if _, err := m.reconcileDir(ctx, dir, false); err != nil {
		return false, err
	}
	for _, c := range changes {
		if !c.Gone {
			m.changed(c)
		}
	}
	// A link file's content came with the listing: it is written now,
	// so it is available offline like any downloaded file.
	for _, name := range newLinks {
		if k, err := m.db.Lookup(ctx, dir, name); err == nil && k.Link != nil {
			stale = append(stale, k.ID)
		}
	}
	if len(stale) > 0 {
		complete = false // OnStale may fail, and is only called from here
	}
	if m.OnStale != nil {
		for _, id := range stale {
			m.OnStale(id)
		}
	}
	if len(changes) > 0 {
		m.spaceChanged() // new or changed stubs may be pinned
	}
	return complete, nil
}

// hasRemoteFiles reports whether directory k has files below it that are
// on the remote. Called with m.mu held.
func (m *Manager) hasRemoteFiles(tx *store.Tx, k *store.Node) (bool, error) {
	sub, err := tx.Subtree(k.ID)
	if err != nil {
		return false, err
	}
	for _, n := range sub {
		if !n.IsDir() && n.OnRemote && !n.LocalOnly {
			return true, nil
		}
	}
	return false, nil
}

// precious reports whether node k, or anything below it, holds local work
// that isn't on the remote: changes not uploaded, a file or directory
// never uploaded, or a file open for writing. Called with m.mu held.
func (m *Manager) precious(tx *store.Tx, k *store.Node) (bool, error) {
	nodes := []*store.Node{k}
	if k.IsDir() {
		sub, err := tx.Subtree(k.ID)
		if err != nil {
			return false, err
		}
		nodes = append(nodes, sub...)
	}
	for _, n := range nodes {
		if m.writers[n.ID] > 0 || (!n.LocalOnly && (n.State == store.StateDirty || !n.OnRemote)) {
			return true, nil
		}
	}
	return false, nil
}

// MoveRemote follows a move or rename made on the remote, found by item ID
// (a change feed, PLAN.md §8.7): node id goes into directory parent as
// name, keeping its downloaded content and everything below it. gen is as
// for ApplyRemote.
//
// It returns false and changes nothing when the move can't be followed
// this way: the node or the new parent is gone, the node or anything
// below it holds local work (§8.7's rules for listings), the outbox still
// has to change either path on the remote, or the new name is taken
// locally. The listings of both directories, which follow, then handle
// it as a delete and a create, as for a backend without item IDs.
func (m *Manager) MoveRemote(ctx context.Context, id, parent int64, name string, gen uint64) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.gen != gen {
		return false, ErrStale
	}
	if id == store.RootID || store.Reserved(parent, name) {
		return false, nil
	}
	var gone, added Change
	moved := false
	err := m.apply(ctx, func(tx *store.Tx) (journal, error) {
		n, err := tx.Get(id)
		if errors.Is(err, store.ErrNotFound) {
			return journal{}, nil
		}
		if err != nil {
			return journal{}, err
		}
		if n.ParentID == parent && remoteName(n) == name {
			return journal{}, nil // already there
		}
		p, err := tx.Get(parent)
		if errors.Is(err, store.ErrNotFound) {
			return journal{}, nil
		}
		if err != nil {
			return journal{}, err
		}
		if !p.IsDir() || n.LocalOnly || !n.OnRemote || n.Locked {
			// (A locked folder has nothing to keep: the listings show it
			// under its new name, and it is found to be locked again.)
			return journal{}, nil
		}
		// A directory can't go below itself (the feed and the tree
		// disagree for a moment; the listings sort it out).
		for a := p; a.ID != store.RootID; {
			if a.ID == n.ID {
				return journal{}, nil
			}
			if a, err = tx.Get(a.ParentID); err != nil {
				return journal{}, err
			}
		}
		if keep, err := m.precious(tx, n); err != nil || keep {
			return journal{}, err
		}
		from, err := tx.RemotePath(id)
		if err != nil {
			return journal{}, err
		}
		npRemote, err := tx.RemotePath(parent)
		if err != nil {
			return journal{}, err
		}
		for _, p := range []string{from, path.Join(npRemote, name)} {
			if busy, err := tx.Touching(p); err != nil || busy {
				return journal{}, err
			}
		}
		if _, err := tx.Lookup(parent, name); err == nil {
			return journal{}, nil
		} else if !errors.Is(err, store.ErrNotFound) {
			return journal{}, err
		}
		if err := m.caseClash(tx, parent, name, id); err != nil {
			return journal{}, nil
		}
		fromRel, err := tx.LocalPath(id)
		if err != nil {
			return journal{}, err
		}
		npRel, err := tx.LocalPath(parent)
		if err != nil {
			return journal{}, err
		}
		if err := tx.Move(id, parent, name); err != nil {
			return journal{}, err
		}
		toRel := path.Join(npRel, name)
		gone = Change{ID: id, Path: fromRel, Gone: true, Dir: n.IsDir(), Parent: n.ParentID, Name: n.Name}
		added = Change{ID: id, Path: toRel, Added: true, Dir: n.IsDir(), Parent: parent, Name: name}
		moved = true
		return journal{Op: "rename", From: fromRel, To: toRel}, nil
	})
	if err != nil || !moved {
		return false, err
	}
	m.log.Info("moved on the remote", "from", gone.Path, "to", added.Path)
	m.changed(gone)
	m.changed(added)
	m.spaceChanged() // the pin it inherits may have changed
	return true, nil
}
