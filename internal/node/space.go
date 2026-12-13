package node

import (
	"context"
	"errors"
	"path"
	"time"

	"github.com/PaulTrampert/fetchmount/internal/store"
)

// Space management (PLAN.md §8.8): pinning ("always keep on this device"),
// freeing downloaded files, and what the size limit needs to know about
// open and recently opened files.

// Reasons a file is not freed (FreeResult.Kept).
const (
	KeptChanged   = "changed"    // changes not uploaded yet, or never uploaded
	KeptOpen      = "open"       // open in some program
	KeptPinned    = "pinned"     // always kept on this device
	KeptLocalOnly = "local-only" // never synced, so there is no copy elsewhere
	KeptRecent    = "recent"     // opened too recently (the size limit only)
)

// Kept is a file Free left downloaded, and why.
type Kept struct {
	Path   string
	Reason string
}

// FreeResult says what Free did.
type FreeResult struct {
	Files int   // files made cloud-only
	Bytes int64 // their size
	Kept  []Kept
}

// Opened records that a handle on file id was opened (any mode). Open
// files are never freed, and the time is the file's last use for the
// size limit.
func (m *Manager) Opened(id int64) {
	m.amu.Lock()
	defer m.amu.Unlock()
	m.opens[id]++
	m.touched[id] = time.Now()
}

// Closed records that a handle Opened counted was closed.
func (m *Manager) Closed(id int64) {
	m.amu.Lock()
	defer m.amu.Unlock()
	if m.opens[id]--; m.opens[id] <= 0 {
		delete(m.opens, id)
	}
	m.touched[id] = time.Now()
}

// use reports whether file id is open, and whether it was opened or
// closed after t (if t isn't zero), as far as the access times not yet
// written to the DB show.
func (m *Manager) use(id int64, t time.Time) (open, since bool) {
	m.amu.Lock()
	defer m.amu.Unlock()
	return m.opens[id] > 0, !t.IsZero() && (m.touched[id].After(t) || m.flushing[id].After(t))
}

// FlushAccessTimes writes the files' last use times collected since the
// last call to the DB, in one transaction. It is called once a minute,
// so a file's time is written at most that often, and never on the read
// path (PLAN.md §8.9).
func (m *Manager) FlushAccessTimes(ctx context.Context) error {
	m.fmu.Lock()
	defer m.fmu.Unlock()
	m.amu.Lock()
	times := m.touched
	m.touched = map[int64]time.Time{}
	m.flushing = times
	m.amu.Unlock()
	err := m.db.SetAccessTimes(ctx, times)
	m.amu.Lock()
	defer m.amu.Unlock()
	m.flushing = nil
	if err != nil {
		// Kept for the next try, unless used again since.
		for id, t := range times {
			if m.touched[id].Before(t) {
				m.touched[id] = t
			}
		}
	}
	return err
}

// UsageOf reports the space node id takes on this device, and each of
// its direct children (store.DB.UsageOf). Last uses not yet written to
// the DB count, those a flush is writing included, so the times are the
// ones the size limit goes by.
func (m *Manager) UsageOf(ctx context.Context, id int64, localOnly bool) (store.UsageEntry, []store.UsageEntry, error) {
	m.amu.Lock()
	touched := make(map[int64]time.Time, len(m.touched)+len(m.flushing))
	for k, t := range m.flushing {
		touched[k] = t
	}
	for k, t := range m.touched {
		if t.After(touched[k]) {
			touched[k] = t
		}
	}
	m.amu.Unlock()
	return m.db.UsageOf(ctx, id, touched, localOnly)
}

// spaceChanged tells OnSpace that content may have arrived or pinned
// stubs appeared.
func (m *Manager) spaceChanged() {
	if m.OnSpace != nil {
		m.OnSpace()
	}
}

// Pin sets whether node id (a file, or a directory and everything in
// it) is always kept on this device (PLAN.md §8.8). Pinning is
// inherited, so the node's mark is the one that makes it differ from its
// parent, and marks below a directory are cleared: all of it follows.
// Downloading what is pinned is left to whoever listens to OnSpace.
func (m *Manager) Pin(ctx context.Context, id int64, on bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	var n *store.Node
	var rel string
	err := m.db.Update(ctx, func(tx *store.Tx) error {
		var err error
		if n, err = tx.Get(id); err != nil {
			return err
		}
		if n.LocalOnly {
			return ErrLocalOnly
		}
		inherited := false
		if id != store.RootID {
			if inherited, err = tx.Pinned(n.ParentID); err != nil {
				return err
			}
		}
		mark := store.PinInherit
		switch {
		case on && !inherited:
			mark = store.PinPinned
		case !on && inherited:
			mark = store.PinUnpinned
		}
		if err := tx.SetPin(id, mark); err != nil {
			return err
		}
		if n.IsDir() {
			if err := tx.ClearPinsBelow(id); err != nil {
				return err
			}
		}
		rel, err = tx.LocalPath(id)
		return err
	})
	if err != nil {
		return err
	}
	m.log.Info("pin changed", "path", rel, "pinned", on)
	if err := m.statusBelow(ctx, n, rel); err != nil {
		return err
	}
	m.spaceChanged()
	return nil
}

// ErrLocalOnly is returned for pinning a local-only file: it is never
// synced, so it is always on this device and nowhere else.
var ErrLocalOnly = errors.New("node: a local-only file is never synced")

// statusBelow reports a status change for node n (at rel) and, for a
// directory, every downloaded file and directory below it: their status
// says whether they are pinned. Stubs are left out (they show cloud-only
// either way). Called with m.mu held.
func (m *Manager) statusBelow(ctx context.Context, n *store.Node, rel string) error {
	m.changed(Change{ID: n.ID, Path: rel})
	if !n.IsDir() {
		return nil
	}
	sub, err := m.db.Subtree(ctx, n.ID)
	if err != nil {
		return err
	}
	paths := relPaths(n.ID, rel, sub)
	for _, k := range sub {
		if k.IsDir() || k.State != store.StateStub {
			m.changed(Change{ID: k.ID, Path: paths[k.ID]})
		}
	}
	return nil
}

// relPaths returns the local paths of the nodes of a subtree (as
// Subtree returns it) of node root, at rel.
func relPaths(root int64, rel string, sub []*store.Node) map[int64]string {
	byID := make(map[int64]*store.Node, len(sub))
	for _, k := range sub {
		byID[k.ID] = k
	}
	paths := map[int64]string{root: rel}
	var find func(id int64) string
	find = func(id int64) string {
		if p, ok := paths[id]; ok {
			return p
		}
		k := byID[id]
		p := path.Join(find(k.ParentID), k.Name)
		paths[id] = p
		return p
	}
	for _, k := range sub {
		find(k.ID)
	}
	return paths
}

// Free makes node id's downloaded content cloud-only again: a file, or
// every file below a directory (PLAN.md §8.8). The remote is not touched.
// Files with changes not uploaded yet and open files are kept. So are
// pinned ones, unless unpin is set: then the node is unpinned first
// (and everything below it with it), as freeing a file in a pinned folder
// does in other sync clients.
func (m *Manager) Free(ctx context.Context, id int64, unpin bool) (FreeResult, error) {
	var res FreeResult
	n, err := m.db.Get(ctx, id)
	if err != nil {
		return res, err
	}
	rel, err := m.db.LocalPath(ctx, id)
	if err != nil {
		return res, err
	}
	if unpin {
		p, err := m.db.Pinned(ctx, id)
		if err == nil && !p && n.IsDir() {
			// Not pinned itself, but it may hold pinned things, which
			// Pin(false) unpins too.
			p, err = m.db.HasPinsBelow(ctx, id)
		}
		if err != nil {
			return res, err
		}
		if p {
			if err := m.Pin(ctx, id, false); err != nil {
				return res, err
			}
		}
	}
	files := []*store.Node{n}
	paths := map[int64]string{id: rel}
	if n.IsDir() {
		if files, err = m.db.Subtree(ctx, id); err != nil {
			return res, err
		}
		paths = relPaths(id, rel, files)
	}
	for _, f := range files {
		if f.IsDir() || f.State == store.StateStub {
			continue
		}
		if f.LocalOnly && f.ID != id {
			continue // editor temporaries and such: nothing to free
		}
		freed, size, why, err := m.freeFile(ctx, f.ID, time.Time{})
		if err != nil {
			return res, err
		}
		if freed {
			res.Files++
			res.Bytes += size
		} else if why != "" {
			res.Kept = append(res.Kept, Kept{Path: paths[f.ID], Reason: why})
		}
	}
	if res.Files > 0 {
		m.log.Info("freed up space", "path", rel, "files", res.Files, "bytes", res.Bytes, "kept", len(res.Kept))
	}
	return res, nil
}

// Evict frees file id to make room under the size limit: only if it is
// unpinned, unchanged, closed, and not used since notUsedSince. It
// reports whether it did, and the file's size.
func (m *Manager) Evict(ctx context.Context, id int64, notUsedSince time.Time) (bool, int64, error) {
	freed, size, _, err := m.freeFile(ctx, id, notUsedSince)
	return freed, size, err
}

// freeFile turns downloaded file id into a stub of its remote version,
// unless it must be kept (the reason is returned). A non-zero
// notUsedSince also keeps it if used since then (the size limit).
func (m *Manager) freeFile(ctx context.Context, id int64, notUsedSince time.Time) (freed bool, size int64, why string, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	open, recent := m.use(id, notUsedSince)
	if open || m.writers[id] > 0 {
		return false, 0, KeptOpen, nil
	}
	if recent {
		return false, 0, KeptRecent, nil
	}
	var rel string
	err = m.apply(ctx, func(tx *store.Tx) (journal, error) {
		n, err := tx.Get(id)
		if err != nil {
			return journal{}, err
		}
		switch {
		case n.IsDir() || n.State == store.StateStub:
			return journal{}, nil
		case n.LocalOnly:
			why = KeptLocalOnly
			return journal{}, nil
		case n.State == store.StateDirty || !n.OnRemote:
			why = KeptChanged
			return journal{}, nil
		case !notUsedSince.IsZero() && n.LastAccess.After(notUsedSince):
			why = KeptRecent
			return journal{}, nil
		}
		if p, err := tx.Pinned(id); err != nil || p {
			if p {
				why = KeptPinned
			}
			return journal{}, err
		}
		// Busy in the outbox (a move not sent yet): its remote path isn't
		// settled, so its content stays until it is.
		rp, err := tx.RemotePath(id)
		if err != nil {
			return journal{}, err
		}
		if busy, err := tx.Touching(rp); err != nil || busy {
			if busy {
				why = KeptChanged
			}
			return journal{}, err
		}
		v := n.Remote
		if v.IsZero() {
			v = n.Base
		}
		if err := tx.MakeStub(id, v); err != nil {
			return journal{}, err
		}
		if rel, err = tx.LocalPath(id); err != nil {
			return journal{}, err
		}
		size = n.Size
		return journal{Op: "stub", From: rel}, nil
	})
	if err != nil || rel == "" {
		return false, 0, why, err
	}
	// The kernel caches the old size in blocks (and maybe pages).
	m.changed(Change{ID: id, Path: rel, Content: true})
	return true, size, "", nil
}
