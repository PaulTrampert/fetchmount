package node

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"slices"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/PaulTrampert/fetchmount/internal/backing"
	"github.com/PaulTrampert/fetchmount/internal/remote"
	"github.com/PaulTrampert/fetchmount/internal/service"
	"github.com/PaulTrampert/fetchmount/internal/store"
)

// Write-side settings (PLAN.md §8.5). Set before use.
type WriteOptions struct {
	// Debounce delays an upload (and a delete) after the last change, so
	// a burst of writes or an editor's save sequence becomes one op.
	Debounce time.Duration
	// MaxDirtyAge is how long a file kept open and written to may go
	// without an upload being queued.
	MaxDirtyAge time.Duration
	// Ignore matches local-only file names.
	Ignore *Ignore
}

// SetWriteOptions configures local writes.
func (m *Manager) SetWriteOptions(o WriteOptions) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.wo = o
}

// notify wakes the outbox worker.
func (m *Manager) notify() {
	if m.OnEnqueue != nil {
		m.OnEnqueue()
	}
}

// enqueueUpload queues an upload of node id to its current remote path.
func (m *Manager) enqueueUpload(tx *store.Tx, id int64, delay time.Duration) error {
	p, err := tx.RemotePath(id)
	if err != nil {
		return err
	}
	m.queued[id] = time.Now()
	return tx.Enqueue(store.Op{Kind: store.OpUpload, NodeID: id, Path: p, NotBefore: time.Now().Add(delay)})
}

// expected returns the remote version a delete of n expects to find: the
// one its local content came from, or for a stub the last one listed. If
// the remote has something else, someone changed it and it isn't deleted
// (PLAN.md §9).
func expected(n *store.Node) *store.Version {
	switch {
	case !n.Base.IsZero():
		v := n.Base
		return &v
	case !n.Remote.IsZero():
		v := n.Remote
		return &v
	}
	return nil
}

// child returns parent's child called name, with errors as errnos.
func child(tx *store.Tx, parent int64, name string) (*store.Node, error) {
	n, err := tx.Lookup(parent, name)
	if errors.Is(err, store.ErrNotFound) {
		return nil, syscall.ENOENT
	}
	return n, err
}

// dirFor returns the directory node parent and its local path, refusing
// names that may not be created in it.
func dirFor(tx *store.Tx, parent int64, name string) (string, error) {
	p, err := tx.Get(parent)
	if errors.Is(err, store.ErrNotFound) {
		return "", syscall.ENOENT
	}
	if err != nil {
		return "", err
	}
	if !p.IsDir() {
		return "", syscall.ENOTDIR
	}
	if store.Reserved(parent, name) {
		return "", syscall.EPERM
	}
	return tx.LocalPath(parent)
}

// caseClash returns EEXIST if the remote is case-insensitive and name
// differs only in case from another entry of directory parent (other than
// the nodes in except): on the remote they would be one file, and one
// upload would overwrite the other. Local-only names never reach the
// remote, so they don't clash. A locked folder's name on the remote is
// taken too, on any remote (lockedClash). Called with m.mu held.
func (m *Manager) caseClash(tx *store.Tx, parent int64, name string, except ...int64) error {
	if m.wo.Ignore.Match(name) {
		return nil
	}
	if err := m.lockedClash(tx, parent, name); err != nil {
		return err
	}
	if !m.traits().CaseInsensitive {
		return nil
	}
	kids, err := tx.Children(parent)
	if err != nil {
		return err
	}
	for _, k := range kids {
		if k.Name == name || k.LocalOnly || slices.Contains(except, k.ID) || !strings.EqualFold(k.Name, name) {
			continue
		}
		m.log.Info("refused: the remote ignores case, and the name is taken", "name", name, "existing", k.Name)
		return syscall.EEXIST
	}
	return nil
}

// remoteTakes refuses name in directory prel (a local path) if the remote
// wouldn't take it (PLAN.md M7b): a name its service doesn't allow
// (EINVAL), or a path over its length limit (ENAMETOOLONG), counting the
// longest path inside directory dir, if dir isn't 0 (a folder being
// renamed). Refused at once, the app says so; accepted, the upload would
// fail again and again. Local-only names never reach the remote.
func (m *Manager) remoteTakes(tx *store.Tx, prel, name string, dir int64) error {
	if m.wo.Ignore.Match(name) {
		return nil
	}
	t := m.traits()
	rel := path.Join(prel, name)
	err := t.CheckPath(rel)
	if err == nil && dir != 0 && t.MaxPath > 0 {
		inside, lerr := longestInside(tx, dir)
		if lerr != nil {
			return lerr
		}
		if n := remote.UTF16Len(rel) + inside; n > t.MaxPath {
			err = fmt.Errorf("%w: %d characters inside, over %d", service.ErrPathTooLong, n, t.MaxPath)
		}
	}
	switch {
	case errors.Is(err, service.ErrPathTooLong):
		m.log.Warn("refused: the path would be too long for the remote", "path", rel, "err", err)
		return syscall.ENAMETOOLONG
	case errors.Is(err, service.ErrNameNotAllowed):
		m.log.Warn("refused: the remote doesn't allow the name", "path", rel, "err", err)
		return syscall.EINVAL
	}
	return err
}

// longestInside is the length (in UTF-16 code units, with the "/" before
// it) of the longest path inside directory dir.
func longestInside(tx *store.Tx, dir int64) (int, error) {
	kids, err := tx.Children(dir)
	if err != nil {
		return 0, err
	}
	most := 0
	for _, k := range kids {
		if k.LocalOnly {
			continue
		}
		n := 1 + remote.UTF16Len(k.Name)
		if k.IsDir() {
			inside, err := longestInside(tx, k.ID)
			if err != nil {
				return 0, err
			}
			n += inside
		}
		most = max(most, n)
	}
	return most, nil
}

// Create creates and opens a new file (FUSE create). The returned file is
// open read-write (append-only if flags has O_APPEND) and counts as a
// writer until CloseWriter.
func (m *Manager) Create(ctx context.Context, parent int64, name string, mode uint32, flags int) (*store.Node, *os.File, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var f *os.File
	var id int64
	var rel string
	err := m.db.Update(ctx, func(tx *store.Tx) error {
		prel, err := dirFor(tx, parent, name)
		if err != nil {
			return err
		}
		if _, err := tx.Lookup(parent, name); err == nil {
			return syscall.EEXIST
		}
		if err := m.caseClash(tx, parent, name); err != nil {
			return err
		}
		if err := m.remoteTakes(tx, prel, name, 0); err != nil {
			return err
		}
		rel = path.Join(prel, name)
		f, err = m.back.OpenFile(rel, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL|(flags&unix.O_APPEND), mode&0o7777)
		if err != nil {
			return err
		}
		st, err := m.back.Stat(rel)
		if err != nil {
			return err
		}
		localOnly := m.wo.Ignore.Match(name)
		state := store.StateDirty
		if localOnly {
			state = store.StateClean
		}
		id, err = tx.Insert(store.NewNode{Parent: parent, Name: name, Kind: store.KindFile, State: state,
			Mode: mode & 0o7777, MTime: time.Unix(0, st.Mtim.Nano()), LocalOnly: localOnly})
		if err != nil {
			return err
		}
		if localOnly {
			return nil
		}
		return m.enqueueUpload(tx, id, m.wo.Debounce)
	})
	if err != nil {
		if f != nil {
			f.Close()
			m.back.Unlink(rel)
		}
		return nil, nil, err
	}
	m.writers[id]++
	m.notify()
	n, err := m.db.Get(ctx, id)
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	return n, f, nil
}

// Mkdir creates a directory.
func (m *Manager) Mkdir(ctx context.Context, parent int64, name string, mode uint32) (*store.Node, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var id int64
	var rel string
	created := false
	err := m.db.Update(ctx, func(tx *store.Tx) error {
		prel, err := dirFor(tx, parent, name)
		if err != nil {
			return err
		}
		if _, err := tx.Lookup(parent, name); err == nil {
			return syscall.EEXIST
		}
		if err := m.caseClash(tx, parent, name); err != nil {
			return err
		}
		if err := m.remoteTakes(tx, prel, name, 0); err != nil {
			return err
		}
		rel = path.Join(prel, name)
		if err := m.back.Mkdir(rel, mode&0o7777); err != nil {
			return err
		}
		created = true
		if id, err = tx.Insert(store.NewNode{Parent: parent, Name: name, Kind: store.KindDir,
			State: store.StateClean, Mode: mode & 0o7777, MTime: time.Now()}); err != nil {
			return err
		}
		p, err := tx.RemotePath(id)
		if err != nil {
			return err
		}
		return tx.Enqueue(store.Op{Kind: store.OpMkdir, NodeID: id, Path: p})
	})
	if err != nil {
		if created {
			m.back.Rmdir(rel)
		}
		return nil, err
	}
	m.notify()
	return m.db.Get(ctx, id)
}

// Unlink deletes a file. A file that is on the remote is deleted there too
// (after the debounce, so that an editor that deletes and recreates it
// produces an update instead).
func (m *Manager) Unlink(ctx context.Context, parent int64, name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	err := m.apply(ctx, func(tx *store.Tx) (journal, error) {
		n, err := child(tx, parent, name)
		if err != nil {
			return journal{}, err
		}
		if n.IsDir() {
			return journal{}, syscall.EISDIR
		}
		if n.Duplicate() {
			// Deleting by path would delete the other one.
			m.log.Warn("refused: a duplicate name can only be changed on the remote", "name", name)
			return journal{}, syscall.EPERM
		}
		if n.Locked {
			// It would delete the folder, and what is in it can't be seen
			// from here.
			m.log.Warn("refused: a locked folder can only be changed on the remote", "name", name)
			return journal{}, syscall.EPERM
		}
		rel, err := tx.LocalPath(n.ID)
		if err != nil {
			return journal{}, err
		}
		if !n.LocalOnly {
			running, err := tx.HasRunning(n.ID)
			if err != nil {
				return journal{}, err
			}
			if err := tx.DropPending(n.ID); err != nil {
				return journal{}, err
			}
			if n.OnRemote || running {
				p, err := tx.RemotePath(n.ID)
				if err != nil {
					return journal{}, err
				}
				if err := tx.Enqueue(store.Op{Kind: store.OpDelete, Path: p, NotBefore: time.Now().Add(m.wo.Debounce),
					Expect: expected(n)}); err != nil {
					return journal{}, err
				}
			}
		}
		if err := tx.ResolveConflictsOf(n.ID); err != nil {
			return journal{}, err
		}
		if err := tx.Delete(n.ID); err != nil {
			return journal{}, err
		}
		delete(m.queued, n.ID)
		return journal{Op: "unlink", From: rel}, nil
	})
	if err == nil {
		m.notify()
	}
	return err
}

// Rmdir removes an empty directory.
func (m *Manager) Rmdir(ctx context.Context, parent int64, name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	err := m.apply(ctx, func(tx *store.Tx) (journal, error) {
		n, err := child(tx, parent, name)
		if err != nil {
			return journal{}, err
		}
		if !n.IsDir() {
			return journal{}, syscall.ENOTDIR
		}
		kids, err := tx.Children(n.ID)
		if err != nil {
			return journal{}, err
		}
		if len(kids) > 0 {
			return journal{}, syscall.ENOTEMPTY
		}
		rel, err := tx.LocalPath(n.ID)
		if err != nil {
			return journal{}, err
		}
		p, err := tx.RemotePath(n.ID)
		if err != nil {
			return journal{}, err
		}
		running, err := tx.HasRunning(n.ID)
		if err != nil {
			return journal{}, err
		}
		// A directory that never reached the remote needs no op, unless
		// queued ops still use its path (e.g. a move into and back out of
		// it): those need its mkdir, and so the rmdir.
		others, err := tx.OthersTouching(p, n.ID)
		if err != nil {
			return journal{}, err
		}
		if n.OnRemote || running || others > 0 {
			if err := tx.Enqueue(store.Op{Kind: store.OpRmdir, Path: p, NotBefore: time.Now().Add(m.wo.Debounce)}); err != nil {
				return journal{}, err
			}
		} else if err := tx.DropPending(n.ID); err != nil {
			return journal{}, err
		}
		if err := tx.Delete(n.ID); err != nil {
			return journal{}, err
		}
		return journal{Op: "rmdir", From: rel}, nil
	})
	if err == nil {
		m.notify()
	}
	return err
}

// Rename moves a file or directory, replacing the destination like
// rename(2). For files, it also implements the editor save patterns
// (PLAN.md §8.5):
//
//   - a temporary file (local-only, or never uploaded) renamed over a
//     synced file becomes an update of that file, which keeps its remote
//     identity and history;
//   - a synced file renamed to an ignored name (vim's "file~" backup) is
//     deleted on the remote after the debounce, which a new file at the
//     old name cancels.
//
// Stubs are always moved on the remote, whatever the new name, since their
// content exists nowhere else.
func (m *Manager) Rename(ctx context.Context, parent int64, name string, newParent int64, newName string, noReplace bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	err := m.apply(ctx, func(tx *store.Tx) (journal, error) {
		src, err := child(tx, parent, name)
		if err != nil {
			return journal{}, err
		}
		nprel, err := dirFor(tx, newParent, newName)
		if err != nil {
			return journal{}, err
		}
		dst, err := tx.Lookup(newParent, newName)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return journal{}, err
		}
		if err := m.caseClash(tx, newParent, newName, src.ID); err != nil {
			return journal{}, err
		}
		if newName != name || newParent != parent {
			var dir int64
			if src.IsDir() {
				dir = src.ID
			}
			if err := m.remoteTakes(tx, nprel, newName, dir); err != nil {
				return journal{}, err
			}
		}
		// A link file (a Google Doc) keeps its extension, which says what
		// it is, and nothing replaces one: that would replace the
		// document (PLAN.md §11.1).
		if ext := src.LinkExt; ext != "" && (!strings.HasSuffix(newName, ext) || newName == ext || m.wo.Ignore.Match(newName)) {
			return journal{}, syscall.EPERM
		}
		if dst != nil && dst.ID != src.ID && dst.Link != nil {
			return journal{}, syscall.EPERM
		}
		// A duplicate name (PLAN.md §6) is reached only by its item ID:
		// moving it, or over it, would act on the other one.
		if src.Duplicate() || (dst != nil && dst.ID != src.ID && dst.Duplicate()) {
			m.log.Warn("refused: a duplicate name can only be changed on the remote", "name", name, "to", newName)
			return journal{}, syscall.EPERM
		}
		// A locked folder stays as it is on the remote. (Nothing replaces
		// one either: it is a link.)
		if src.Locked {
			m.log.Warn("refused: a locked folder can only be changed on the remote", "name", name, "to", newName)
			return journal{}, syscall.EPERM
		}
		if dst != nil {
			switch {
			case dst.ID == src.ID:
				return journal{}, nil
			case noReplace:
				return journal{}, syscall.EEXIST
			case src.IsDir() && !dst.IsDir():
				return journal{}, syscall.ENOTDIR
			case !src.IsDir() && dst.IsDir():
				return journal{}, syscall.EISDIR
			case dst.IsDir():
				kids, err := tx.Children(dst.ID)
				if err != nil {
					return journal{}, err
				}
				if len(kids) > 0 {
					return journal{}, syscall.ENOTEMPTY
				}
			}
		}
		fromRel, err := tx.LocalPath(src.ID)
		if err != nil {
			return journal{}, err
		}
		from, err := tx.RemotePath(src.ID)
		if err != nil {
			return journal{}, err
		}
		npRemote, err := tx.RemotePath(newParent)
		if err != nil {
			return journal{}, err
		}
		to := path.Join(npRemote, src.RemoteNameFor(newName))
		srcRunning, err := tx.HasRunning(src.ID)
		if err != nil {
			return journal{}, err
		}
		srcSynced := src.OnRemote || srcRunning

		// The destination: forget its queued uploads, and remember whether
		// the remote has a file there that src could take over.
		dstOnRemote := false
		if dst != nil {
			running, err := tx.HasRunning(dst.ID)
			if err != nil {
				return journal{}, err
			}
			dstOnRemote = !dst.LocalOnly && (dst.OnRemote || running)
			if err := tx.DropPending(dst.ID); err != nil {
				return journal{}, err
			}
		}
		// takeOver makes src a new upload to "to", inheriting the remote
		// identity of dst if the remote has it.
		takeOver := func() error {
			if dst != nil && dstOnRemote {
				if err := tx.InheritRemote(src.ID, dst.ID); err != nil {
					return err
				}
				if err := tx.SetOnRemote(src.ID, true); err != nil {
					return err
				}
			}
			return nil
		}

		srcIgnored := src.LocalOnly
		dstIgnored := !src.IsDir() && src.State != store.StateStub && m.wo.Ignore.Match(newName)
		var upload bool
		switch {
		case src.IsDir():
			if err := tx.Enqueue(store.Op{Kind: store.OpMove, Path: from, Path2: to, IsDir: true}); err != nil {
				return journal{}, err
			}
		case !srcIgnored && !dstIgnored:
			if srcSynced {
				if err := tx.Enqueue(store.Op{Kind: store.OpMove, Path: from, Path2: to}); err != nil {
					return journal{}, err
				}
				break
			}
			// Never uploaded (an editor's temporary file): upload it
			// straight to its new name.
			if err := tx.DropPending(src.ID); err != nil {
				return journal{}, err
			}
			if err := takeOver(); err != nil {
				return journal{}, err
			}
			upload = true
		case !srcIgnored && dstIgnored:
			if err := tx.DropPending(src.ID); err != nil {
				return journal{}, err
			}
			if srcSynced {
				if err := tx.Enqueue(store.Op{Kind: store.OpDelete, Path: from, NotBefore: time.Now().Add(m.wo.Debounce),
					Expect: expected(src)}); err != nil {
					return journal{}, err
				}
			}
			if err := tx.SetLocalOnly(src.ID, true); err != nil {
				return journal{}, err
			}
		case srcIgnored && !dstIgnored:
			if err := tx.SetLocalOnly(src.ID, false); err != nil {
				return journal{}, err
			}
			if err := tx.MarkDirty(src.ID); err != nil {
				return journal{}, err
			}
			if err := takeOver(); err != nil {
				return journal{}, err
			}
			upload = true
		}
		if dst != nil {
			if err := tx.ResolveConflictsOf(dst.ID); err != nil {
				return journal{}, err
			}
			if err := tx.Delete(dst.ID); err != nil {
				return journal{}, err
			}
			delete(m.queued, dst.ID)
		}
		if err := tx.Move(src.ID, newParent, newName); err != nil {
			return journal{}, err
		}
		if upload {
			if err := m.enqueueUpload(tx, src.ID, m.wo.Debounce); err != nil {
				return journal{}, err
			}
		}
		return journal{Op: "rename", From: fromRel, To: path.Join(nprel, newName)}, nil
	})
	if err == nil {
		m.notify()
	}
	return err
}

// OpenWriter records a handle that may write to node id.
func (m *Manager) OpenWriter(id int64) {
	m.mu.Lock()
	m.writers[id]++
	m.mu.Unlock()
}

// CloseWriter records that such a handle was released. If it wrote, the
// change is queued for upload (after the debounce). If it was the last,
// a conflict waiting for the file to be closed is tried again at once.
//
// All under one hold of the lock: a conflict found between the handle's
// release and its change being queued would turn the file into a stub,
// which the change would then mark changed and upload (#86).
func (m *Manager) CloseWriter(ctx context.Context, id int64, wrote bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	last := false
	if m.writers[id]--; m.writers[id] <= 0 {
		delete(m.writers, id)
		last = true
	}
	if wrote {
		if err := m.written(ctx, id, m.wo.Debounce); err != nil {
			return err
		}
	}
	if last {
		if err := m.db.RetryBusyNow(ctx, id, ErrBusy.Error()); err != nil {
			return err
		}
		m.notify()
	}
	return nil
}

// Writing reports whether node id is open for writing.
func (m *Manager) Writing(id int64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.writers[id] > 0
}

// Changed queues an upload of node id after the debounce (on close or
// fsync of a handle that wrote).
func (m *Manager) Changed(ctx context.Context, id int64) error {
	return m.Written(ctx, id, m.wo.Debounce)
}

// MarkDirty records the first write through a handle. It must be called
// before the data is written, so the DB never says clean about a changed
// file.
func (m *Manager) MarkDirty(ctx context.Context, id int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	var became string
	err := m.db.Update(ctx, func(tx *store.Tx) error {
		n, err := tx.Get(id)
		if err != nil || n.LocalOnly {
			return err
		}
		if n.Link != nil || n.Duplicate() {
			return syscall.EACCES // a link file is generated, a duplicate read-only
		}
		if n.State != store.StateDirty {
			if became, err = tx.LocalPath(id); err != nil {
				return err
			}
		}
		return tx.MarkDirty(id)
	})
	if err == nil && became != "" {
		m.changed(Change{ID: id, Path: became})
	}
	return err
}

// Written records a content change (bumping local_seq, so an upload
// already in flight doesn't make the file clean) and queues an upload to
// run after delay.
func (m *Manager) Written(ctx context.Context, id int64, delay time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.written(ctx, id, delay)
}

// written is Written, with m.mu held.
func (m *Manager) written(ctx context.Context, id int64, delay time.Duration) error {
	err := m.db.Update(ctx, func(tx *store.Tx) error {
		n, err := tx.Get(id)
		if errors.Is(err, store.ErrNotFound) {
			return nil // deleted while open
		}
		if err != nil {
			return err
		}
		rel, err := tx.LocalPath(id)
		if err != nil {
			return err
		}
		if st, err := m.back.Stat(rel); err == nil {
			if err := tx.SetSize(id, st.Size, time.Unix(0, st.Mtim.Nano())); err != nil {
				return err
			}
		}
		if n.LocalOnly {
			return nil
		}
		if err := tx.MarkDirty(id); err != nil {
			return err
		}
		return m.enqueueUpload(tx, id, delay)
	})
	if err == nil {
		m.notify()
	}
	return err
}

// FlushIfOld queues an upload of a file that is being written through a
// handle kept open, if none has been queued for MaxDirtyAge (log files,
// databases, …).
func (m *Manager) FlushIfOld(ctx context.Context, id int64) error {
	m.mu.Lock()
	last, ok := m.queued[id]
	if !ok {
		m.queued[id] = time.Now()
	}
	m.mu.Unlock()
	if !ok || time.Since(last) < m.wo.MaxDirtyAge {
		return nil
	}
	return m.Written(ctx, id, 0)
}

// Truncate sets a file's size (truncate(2), or open with O_TRUNC). A stub
// truncated to zero becomes an empty local file without being downloaded;
// truncating a stub to any other size needs its content first (the caller
// hydrates it).
func (m *Manager) Truncate(ctx context.Context, id int64, size int64) error {
	n, err := m.db.Get(ctx, id)
	if err != nil {
		return err
	}
	if n.IsDir() {
		return syscall.EISDIR
	}
	if n.Link != nil || n.Duplicate() {
		return syscall.EACCES
	}
	if n.State == store.StateStub {
		if size != 0 {
			return syscall.EIO // caller must hydrate first
		}
		if err := m.replaceStub(ctx, n); err != nil {
			return err
		}
		return m.Written(ctx, id, m.wo.Debounce)
	}
	if err := m.MarkDirty(ctx, id); err != nil {
		return err
	}
	f, err := m.OpenContent(ctx, id, unix.O_WRONLY)
	if err != nil {
		return err
	}
	err = f.Truncate(size)
	f.Close()
	if err != nil {
		return err
	}
	return m.Written(ctx, id, m.wo.Debounce)
}

// replaceStub puts an empty file in place of stub n.
func (m *Manager) replaceStub(ctx context.Context, n *store.Node) error {
	f, tmp, err := m.back.CreateTemp(n.ID)
	if err != nil {
		return err
	}
	if _, err := backing.Finish(f, n.Mode, time.Now()); err != nil {
		m.back.Discard(f, tmp)
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	done := false
	err = m.apply(ctx, func(tx *store.Tx) (journal, error) {
		cur, err := tx.Get(n.ID)
		if err != nil || cur.State != store.StateStub {
			return journal{}, err
		}
		rel, err := tx.LocalPath(n.ID)
		if err != nil {
			return journal{}, err
		}
		if err := tx.MarkDirty(n.ID); err != nil {
			return journal{}, err
		}
		if err := tx.SetSize(n.ID, 0, time.Now()); err != nil {
			return journal{}, err
		}
		done = true
		return journal{Op: "rename", From: tmp, To: rel}, nil
	})
	if !done {
		m.back.Discard(f, tmp)
	}
	return err
}

// SetTimes sets a node's access and modification times (nil leaves one
// alone). For a stub only the recorded mtime changes.
func (m *Manager) SetTimes(ctx context.Context, id int64, atime, mtime *time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.db.Update(ctx, func(tx *store.Tx) error {
		n, err := tx.Get(id)
		if err != nil {
			return err
		}
		if n.IsDir() || n.State != store.StateStub {
			rel, err := tx.LocalPath(id)
			if err != nil {
				return err
			}
			if err := m.back.Utimes(rel, atime, mtime); err != nil {
				return err
			}
			if st, err := m.back.Stat(rel); err == nil && n.State == store.StateClean && !n.IsDir() {
				// Not a content change: stay clean at the next start.
				if err := tx.SetSig(id, backing.Sig(st)); err != nil {
					return err
				}
			}
		}
		if mtime != nil {
			return tx.SetMTime(id, *mtime)
		}
		return nil
	})
}

// Chmod sets a node's permission bits. Remotes don't store them (PLAN.md
// §8.6): they're kept in the DB and on the local file only.
func (m *Manager) Chmod(ctx context.Context, id int64, mode uint32) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.db.Update(ctx, func(tx *store.Tx) error {
		n, err := tx.Get(id)
		if err != nil {
			return err
		}
		if n.Link != nil || n.Duplicate() {
			return syscall.EPERM // stays read-only
		}
		if n.IsDir() || n.State != store.StateStub {
			rel, err := tx.LocalPath(id)
			if err != nil {
				return err
			}
			if err := m.back.Chmod(rel, mode); err != nil {
				return err
			}
		}
		return tx.SetMode(id, mode)
	})
}

// Stat returns the backing file's attributes for a node whose content is
// local (size and times are the file's own while it is being written).
func (m *Manager) Stat(ctx context.Context, id int64) (*unix.Stat_t, error) {
	rel, err := m.db.LocalPath(ctx, id)
	if err != nil {
		return nil, err
	}
	return m.back.Stat(rel)
}
