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
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/PaulTrampert/cloud-fs/internal/backing"
	"github.com/PaulTrampert/cloud-fs/internal/store"
)

// metaJournal is the meta key holding the pending backing operation.
const metaJournal = "journal"

// journal is a backing operation whose DB side is already committed.
type journal struct {
	Op   string `json:"op"` // "rename" | "unlink" | "rmdir"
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

	mu sync.Mutex
	// writers counts open handles that may write, per node. A file isn't
	// marked clean after an upload while one is open.
	writers map[int64]int
	// queued is when an upload was last queued, per node (for MaxDirtyAge).
	queued map[int64]time.Time
	wo     WriteOptions
}

// New returns a manager.
func New(db *store.DB, back *backing.Dir, log *slog.Logger) *Manager {
	return &Manager{db: db, back: back, log: log, writers: map[int64]int{}, queued: map[int64]time.Time{},
		wo: WriteOptions{Debounce: 3 * time.Second, MaxDirtyAge: time.Minute}}
}

// DB returns the metadata DB.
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

// Recover brings the backing store in line with the DB at start-up
// (§8.10): it replays an interrupted operation, removes temporary files,
// and reconciles every listed directory.
func (m *Manager) Recover(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.replay(ctx); err != nil {
		return err
	}
	if err := m.back.CleanTemp(); err != nil {
		return err
	}
	queue := []int64{store.RootID}
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		dirs, err := m.reconcileDir(ctx, id)
		if err != nil {
			return err
		}
		queue = append(queue, dirs...)
	}
	return nil
}

// Materialize creates backing entries for a directory's children that
// don't have one yet (new stubs from a listing). The walker calls it after
// each listing.
func (m *Manager) Materialize(ctx context.Context, dir int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, err := m.reconcileDir(ctx, dir)
	return err
}

// reconcileDir makes the backing store agree with the DB for the direct
// children of dir, and returns the child directories. Called with m.mu
// held.
func (m *Manager) reconcileDir(ctx context.Context, dir int64) ([]int64, error) {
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
	return dirs, nil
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
	case k.State == store.StateStub:
		if !backing.IsStub(st) {
			log.Warn("stub has content in the local directory; leaving it alone")
		}
		return nil
	case backing.IsStub(st) && !k.LocalOnly:
		log.Warn("local content missing; reverting to stub")
		return m.db.MarkStub(ctx, k.ID)
	}
	return nil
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
	err = m.apply(ctx, func(tx *store.Tx) (journal, error) {
		n, err := tx.Get(id)
		if err != nil || n.State != store.StateStub {
			return journal{}, err
		}
		rel, err := tx.LocalPath(id)
		if err != nil {
			return journal{}, err
		}
		if err := tx.MarkHydrated(id, v, sig); err != nil {
			return journal{}, err
		}
		keep = true
		return journal{Op: "rename", From: tmp, To: rel}, nil
	})
	if !keep {
		m.back.Discard(f, tmp)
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
