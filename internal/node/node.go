// Package node is the node manager (PLAN.md §5): it keeps the metadata DB
// and the backing directory consistent with each other.
//
// Every change that touches both goes through here, under one mutex that
// is only held for local work. A change is first committed to the DB
// together with a journal entry naming the backing operation that goes
// with it; then the backing operation runs and the journal is cleared.
// After a crash the journal is replayed (§8.10), so the two never
// disagree about what was done.
package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path"
	"sort"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/PaulTrampert/fetchmount/internal/backing"
	"github.com/PaulTrampert/fetchmount/internal/remote"
	"github.com/PaulTrampert/fetchmount/internal/store"
)

// metaJournal is the meta key holding the pending backing operation.
const metaJournal = "journal"

// journal is a backing operation whose DB side is already committed.
type journal struct {
	Op   string `json:"op"` // "rename" | "unlink" | "rmdir" | "stub"
	From string `json:"from"`
	To   string `json:"to,omitempty"`
}

// Manager owns the DB/backing pair for one profile.
type Manager struct {
	db   *store.DB
	back *backing.Dir
	log  *slog.Logger

	// OnEnqueue, if set, is called after ops are added to the outbox (to
	// wake the outbox worker). It must not block.
	OnEnqueue func()
	// OnChange, if set, is told about changes to the local tree that
	// weren't made through the mount (remote changes, conflicts) and
	// about status changes. It is called with the manager's lock held, so
	// it must not block or call back into the manager.
	OnChange func(Change)
	// OnStale, if set, is called (under the same rules) for a downloaded
	// file whose remote version changed: it needs downloading again.
	OnStale func(id int64)
	// OnConflict, if set, is told about every new conflict (same rules).
	OnConflict func(*store.Conflict)
	// OnResolved, if set, is told the ID of every conflict resolved
	// (same rules).
	OnResolved func(id int64)
	// Host names this machine in conflict copies' names.
	Host string
	// Traits, if set, tells how the remote differs from a POSIX file
	// system (see remote.Traits). It must not block.
	Traits func() remote.Traits
	// LockedBy, if set, says whether listing the directory with this
	// remote ID failed with err because it opens only in the service's web
	// interface (remote.LockedFolders). It must not block.
	LockedBy func(remoteID string, err error) bool
	// OnSpace, if set, is called when downloaded content may have grown
	// or pinned files may need downloading (the space keeper). It must
	// not block or call back into the manager.
	OnSpace func()

	mu sync.Mutex
	// gen is the outbox generation (see Gen).
	gen uint64
	// writers counts open handles that may write, per node. A file isn't
	// marked clean after an upload while one is open.
	writers map[int64]int
	// queued is when an upload was last queued, per node (for MaxDirtyAge).
	queued map[int64]time.Time
	wo     WriteOptions

	// amu guards opens and touched, which the FUSE frontend updates on
	// every open and close (without waiting for mu).
	amu sync.Mutex
	// opens counts open handles of any mode, per node.
	opens map[int64]int
	// touched is when files were last opened or closed, not yet written
	// to the DB (see FlushAccessTimes).
	touched map[int64]time.Time
	// flushing is what FlushAccessTimes took from touched and is writing
	// to the DB: still read until the write commits, or a use would be
	// missing in between (nil when no flush runs).
	flushing map[int64]time.Time
	// fmu runs one FlushAccessTimes at a time.
	fmu sync.Mutex
	// now is the clock that dates conflicts, and names their copies
	// (tests set it).
	now func() time.Time
}

// New returns a manager.
func New(db *store.DB, back *backing.Dir, log *slog.Logger) *Manager {
	host, _ := os.Hostname()
	return &Manager{db: db, back: back, log: log, writers: map[int64]int{}, queued: map[int64]time.Time{},
		opens: map[int64]int{}, touched: map[int64]time.Time{},
		wo: WriteOptions{Debounce: 3 * time.Second, MaxDirtyAge: time.Minute}, Host: host, now: time.Now}
}

// DB returns the metadata DB.
// traits returns the remote's traits (the zero value if unknown).
func (m *Manager) traits() remote.Traits {
	if m.Traits == nil {
		return remote.Traits{}
	}
	return m.Traits()
}

func (m *Manager) DB() *store.DB { return m.db }

// Backing returns the backing store.
func (m *Manager) Backing() *backing.Dir { return m.back }

// apply commits fn's DB changes together with the journal entry it
// returns, then performs the backing operation and clears the journal.
// Called with m.mu held.
func (m *Manager) apply(ctx context.Context, fn func(tx *store.Tx) (journal, error)) error {
	var j journal
	err := m.db.Update(ctx, func(tx *store.Tx) error {
		var err error
		if j, err = fn(tx); err != nil {
			return err
		}
		if j.Op == "" {
			return nil
		}
		b, err := json.Marshal(j)
		if err != nil {
			return err
		}
		return tx.SetMeta(metaJournal, string(b))
	})
	if err != nil || j.Op == "" {
		return err
	}
	if err := m.do(j); err != nil {
		// The DB is ahead of the backing store; reconcile at the next
		// start puts the backing store right.
		m.log.Error("backing store operation failed", "op", j.Op, "from", j.From, "to", j.To, "err", err)
	}
	return m.db.SetMeta(context.WithoutCancel(ctx), metaJournal, "")
}

// do performs a journalled backing operation. It is idempotent, so a
// replay after a crash is safe whether or not it already happened.
func (m *Manager) do(j journal) error {
	var err error
	switch j.Op {
	case "rename":
		if _, serr := m.back.Stat(j.From); errors.Is(serr, os.ErrNotExist) {
			return nil
		}
		err = m.back.Rename(j.From, j.To)
	case "unlink":
		err = m.back.Unlink(j.From)
	case "rmdir":
		err = m.back.Rmdir(j.From)
	case "stub":
		// Freed content (space.go): a stub in its place.
		err = m.back.ReplaceWithStub(j.From)
	default:
		return fmt.Errorf("node: unknown journal op %q", j.Op)
	}
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// replay finishes a backing operation interrupted by a crash.
func (m *Manager) replay(ctx context.Context) error {
	v, err := m.db.GetMeta(ctx, metaJournal)
	if err != nil || v == "" {
		return err
	}
	var j journal
	if err := json.Unmarshal([]byte(v), &j); err != nil {
		return fmt.Errorf("node: bad journal %q: %w", v, err)
	}
	m.log.Info("replaying interrupted operation", "op", j.Op, "from", j.From, "to", j.To)
	if err := m.do(j); err != nil {
		m.log.Error("replay failed; reconcile will fix up", "err", err)
	}
	return m.db.SetMeta(ctx, metaJournal, "")
}

// Recover brings the DB and the local directory in line at start-up
// (§6, §8.10): it replays an interrupted operation, removes temporary
// files, and reconciles every directory. Changes made in the directory
// while the daemon was down are picked up as local edits: changed files
// become dirty, new files and directories are added, and uploads are
// queued for them. (Files deleted while the daemon was down come back as
// stubs: a missing file can't be told apart from one never created.)
func (m *Manager) Recover(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.replay(ctx); err != nil {
		return err
	}
	if err := m.forgetReserved(ctx); err != nil {
		return err
	}
	if err := m.back.CleanTemp(); err != nil {
		return err
	}
	if err := m.lockFolders(ctx); err != nil {
		return err
	}
	queue := []int64{store.RootID}
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		dirs, err := m.reconcileDir(ctx, id, true)
		if err != nil {
			return err
		}
		queue = append(queue, dirs...)
	}
	return nil
}

// forgetReserved drops the files the DB has under names reserved since
// they were synced (store.FolderIconName): the file there is fetchmount's
// own now. The local file is left alone and the remote one is untouched,
// just no longer shown. A directory of that name is left as it is: it
// keeps syncing, and fetchmount doesn't write its file there.
func (m *Manager) forgetReserved(ctx context.Context) error {
	return m.db.Update(ctx, func(tx *store.Tx) error {
		n, err := tx.Lookup(store.RootID, store.FolderIconName)
		if errors.Is(err, store.ErrNotFound) || (err == nil && n.IsDir()) {
			return nil
		}
		if err != nil {
			return err
		}
		m.log.Info("no longer syncing a file whose name is now fetchmount's", "path", n.Name)
		if err := tx.DropPending(n.ID); err != nil {
			return err
		}
		if err := tx.ResolveConflictsOf(n.ID); err != nil {
			return err
		}
		return tx.Delete(n.ID)
	})
}

// Materialize creates backing entries for a directory's children that
// don't have one yet (new stubs from a listing). The walker calls it after
// each listing.
func (m *Manager) Materialize(ctx context.Context, dir int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, err := m.reconcileDir(ctx, dir, false)
	if err != nil {
		return err
	}
	m.notify()
	m.spaceChanged() // new stubs may be pinned
	// Link files are written at once, as after any listing (ApplyRemote).
	if m.OnStale != nil {
		kids, err := m.db.Children(ctx, dir)
		if err != nil {
			return err
		}
		for _, k := range kids {
			if k.Link != nil && k.State == store.StateStub {
				m.OnStale(k.ID)
			}
		}
	}
	return nil
}

// reconcileDir makes the backing store agree with the DB for the direct
// children of dir, and returns the child directories. With adopt, entries
// in the local directory that the DB doesn't know are added to it as new
// local files. Called with m.mu held.
func (m *Manager) reconcileDir(ctx context.Context, dir int64, adopt bool) ([]int64, error) {
	rel, err := m.db.LocalPath(ctx, dir)
	if err != nil {
		return nil, err
	}
	kids, err := m.db.Children(ctx, dir)
	if err != nil {
		return nil, err
	}
	var dirs []int64
	for _, k := range kids {
		krel := path.Join(rel, k.Name)
		st, err := m.back.Stat(krel)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		if k.IsDir() {
			switch {
			case st == nil:
				if err := m.back.Mkdir(krel, 0o755); err != nil {
					return nil, err
				}
			case !backing.IsDir(st):
				m.log.Error("expected a directory in the local directory; skipping it", "path", krel)
				continue
			}
			dirs = append(dirs, k.ID)
			continue
		}
		if err := m.reconcileFile(ctx, k, krel, st); err != nil {
			return nil, err
		}
	}
	if !adopt {
		return dirs, nil
	}
	known := make(map[string]bool, len(kids))
	for _, k := range kids {
		known[k.Name] = true
	}
	names, err := m.back.ReadDir(rel)
	if err != nil {
		return nil, err
	}
	sort.Strings(names)
	for _, name := range names {
		if known[name] {
			continue
		}
		id, err := m.adopt(ctx, dir, rel, name)
		if err != nil {
			return nil, err
		}
		if id != 0 {
			dirs = append(dirs, id)
		}
	}
	return dirs, nil
}

// adopt adds an entry found in the local directory, but not in the DB, as
// a new local file or directory, and queues it for the remote. It returns
// the new node's ID if it is a directory (whose content is adopted next).
func (m *Manager) adopt(ctx context.Context, dir int64, dirRel, name string) (int64, error) {
	rel := path.Join(dirRel, name)
	log := m.log.With("path", rel)
	st, err := m.back.Stat(rel)
	if err != nil {
		return 0, err
	}
	if store.Reserved(dir, name) {
		return 0, nil
	}
	isDir := backing.IsDir(st)
	if !isDir && !backing.IsRegular(st) {
		log.Warn("not syncing: only regular files and directories are supported")
		return 0, nil
	}
	if !isDir && backing.IsStub(st) {
		// A stub of ours whose node is gone (deleted while the daemon was
		// down, or a crash before the journal): nothing to keep.
		log.Info("removing a stale stub")
		return 0, m.back.Unlink(rel)
	}
	if !m.wo.Ignore.Match(name) {
		// Not under the name of a locked folder, which it would end up in.
		// It isn't hidden either: it gets a name of its own.
		free, err := m.adoptedName(ctx, dir, rel, name, isDir)
		if err != nil || free == "" {
			return 0, err
		}
		if free != name {
			name, rel = free, path.Join(dirRel, free)
			log = m.log.With("path", rel)
		}
	}
	var id int64
	err = m.db.Update(ctx, func(tx *store.Tx) error {
		nn := store.NewNode{Parent: dir, Name: name, Mode: st.Mode & 0o7777, MTime: time.Unix(0, st.Mtim.Nano())}
		if isDir {
			nn.Kind, nn.State = store.KindDir, store.StateClean
		} else {
			nn.Kind, nn.State, nn.Size = store.KindFile, store.StateDirty, st.Size
			if m.wo.Ignore.Match(name) {
				nn.State, nn.LocalOnly = store.StateClean, true
			}
		}
		if id, err = tx.Insert(nn); err != nil {
			return err
		}
		if nn.LocalOnly {
			return nil
		}
		if !isDir {
			return m.enqueueUpload(tx, id, 0)
		}
		p, err := tx.RemotePath(id)
		if err != nil {
			return err
		}
		return tx.Enqueue(store.Op{Kind: store.OpMkdir, NodeID: id, Path: p})
	})
	if err != nil {
		return 0, err
	}
	log.Info("found a new local entry; it will be uploaded", "dir", isDir)
	if isDir {
		return id, nil
	}
	return 0, nil
}

// reconcileFile checks one file's backing entry (st is nil if missing).
// Called with m.mu held.
func (m *Manager) reconcileFile(ctx context.Context, k *store.Node, rel string, st *unix.Stat_t) error {
	log := m.log.With("path", rel, "node", k.ID)
	switch {
	case st == nil && k.State == store.StateStub:
		return m.back.MakeStub(rel)
	case st == nil && k.LocalOnly:
		log.Info("local-only file is gone")
		return m.db.Update(ctx, func(tx *store.Tx) error { return tx.Delete(k.ID) })
	case st == nil:
		if k.State == store.StateDirty {
			log.Error("local file with changes not yet uploaded is missing; reverting to the remote version")
		} else {
			log.Warn("local content missing; reverting to stub")
		}
		if err := m.db.MarkStub(ctx, k.ID); err != nil {
			return err
		}
		return m.back.MakeStub(rel)
	case !backing.IsRegular(st):
		log.Error("expected a regular file in the local directory; skipping it")
		return nil
	case k.State == store.StateStub && backing.IsStub(st):
		return nil
	case k.State == store.StateStub:
		log.Info("stub was given content while the daemon was down; uploading it")
		return m.edited(ctx, k, st)
	case backing.IsStub(st) && !k.LocalOnly:
		log.Warn("local content missing; reverting to stub")
		return m.db.MarkStub(ctx, k.ID)
	case k.LocalOnly:
		return nil
	case k.State == store.StateDirty:
		// Make sure its upload is queued (a crash may have come between
		// the write and the queueing).
		has, err := m.db.HasUpload(ctx, k.ID)
		if err != nil || has {
			return err
		}
		return m.edited(ctx, k, st)
	case k.LocalSig == "":
		return m.db.Update(ctx, func(tx *store.Tx) error { return tx.SetSig(k.ID, backing.Sig(st)) })
	case k.LocalSig != backing.Sig(st):
		log.Info("file was changed while the daemon was down; uploading it")
		return m.edited(ctx, k, st)
	}
	return nil
}

// edited records that file k (backing attributes st) changed locally and
// queues its upload.
func (m *Manager) edited(ctx context.Context, k *store.Node, st *unix.Stat_t) error {
	if k.Link != nil || k.Duplicate() {
		// Never uploaded: over the document a link stands for, or (by
		// path) over the other file of a duplicate's name. A link goes
		// back to its generated content, a duplicate to cloud-only.
		rel, err := m.db.LocalPath(ctx, k.ID)
		if err != nil {
			return err
		}
		m.log.Warn("a read-only file was changed in the local folder; restoring it", "path", rel)
		if err := m.db.MarkStub(ctx, k.ID); err != nil {
			return err
		}
		if err := m.back.MakeStub(rel); err != nil {
			return err
		}
		if m.OnStale != nil && k.Link != nil {
			m.OnStale(k.ID)
		}
		return nil
	}
	return m.db.Update(ctx, func(tx *store.Tx) error {
		if err := tx.MarkDirty(k.ID); err != nil {
			return err
		}
		if err := tx.SetSize(k.ID, st.Size, time.Unix(0, st.Mtim.Nano())); err != nil {
			return err
		}
		return m.enqueueUpload(tx, k.ID, 0)
	})
}

// CreateTemp creates a temporary file for downloading node id.
func (m *Manager) CreateTemp(id int64) (*os.File, string, error) { return m.back.CreateTemp(id) }

// Discard removes a temporary file.
func (m *Manager) Discard(f *os.File, rel string) { m.back.Discard(f, rel) }

// CommitHydration puts a downloaded file (a temporary file from
// CreateTemp, still open) in place of node id's stub and records it as
// clean with base version v. If the node is no longer a stub (it was
// written or deleted meanwhile) the download is discarded.
func (m *Manager) CommitHydration(ctx context.Context, id int64, f *os.File, tmp string, v store.Version) error {
	n, err := m.db.Get(ctx, id)
	if err != nil {
		m.back.Discard(f, tmp)
		return err
	}
	sig, err := backing.Finish(f, n.Mode, v.MTime)
	if err != nil {
		m.back.Discard(f, tmp)
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	keep := false
	var rel string
	err = m.apply(ctx, func(tx *store.Tx) (journal, error) {
		n, err := tx.Get(id)
		if err != nil || n.State != store.StateStub {
			return journal{}, err
		}
		if rel, err = tx.LocalPath(id); err != nil {
			return journal{}, err
		}
		if err := tx.MarkHydrated(id, v, sig); err != nil {
			return journal{}, err
		}
		// Just downloaded counts as just used, for the size limit.
		if err := tx.Touch(id, time.Now()); err != nil {
			return journal{}, err
		}
		keep = true
		return journal{Op: "rename", From: tmp, To: rel}, nil
	})
	if !keep {
		m.back.Discard(f, tmp)
	} else if err == nil {
		m.changed(Change{ID: id, Path: rel})
		m.spaceChanged()
	}
	return err
}

// CommitRefresh puts a newly downloaded version of downloaded file id (a
// temporary file from CreateTemp, still open) in its place, and records it
// as clean with base version v. The swap is atomic: a process that has the
// file open keeps reading the old content until it closes it. If the file
// changed locally since local_seq seq, or is open for writing (a write
// through the old descriptor would be lost), the download is discarded;
// the next poll asks again, or the outbox finds the conflict.
func (m *Manager) CommitRefresh(ctx context.Context, id int64, f *os.File, tmp string, v store.Version, seq int64) error {
	n, err := m.db.Get(ctx, id)
	if err != nil {
		m.back.Discard(f, tmp)
		return err
	}
	sig, err := backing.Finish(f, n.Mode, v.MTime)
	if err != nil {
		m.back.Discard(f, tmp)
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var rel string
	err = m.apply(ctx, func(tx *store.Tx) (journal, error) {
		n, err := tx.Get(id)
		if err != nil || n.State != store.StateClean || n.LocalSeq != seq || n.LocalOnly || m.writers[id] > 0 {
			return journal{}, err
		}
		if rel, err = tx.LocalPath(id); err != nil {
			return journal{}, err
		}
		if err := tx.MarkHydrated(id, v, sig); err != nil {
			return journal{}, err
		}
		return journal{Op: "rename", From: tmp, To: rel}, nil
	})
	if rel == "" {
		m.back.Discard(f, tmp)
		if err == nil {
			m.log.Info("not swapping in the new remote version: the file is in use or changed", "node", id)
		}
		return err
	}
	if err == nil {
		m.log.Info("updated from the remote", "path", rel)
		m.changed(Change{ID: id, Path: rel, Content: true})
		m.spaceChanged()
	}
	return err
}

// OpenContent opens node id's backing file.
func (m *Manager) OpenContent(ctx context.Context, id int64, flags int) (*os.File, error) {
	rel, err := m.db.LocalPath(ctx, id)
	if err != nil {
		return nil, err
	}
	return m.back.OpenFile(rel, flags, 0)
}
