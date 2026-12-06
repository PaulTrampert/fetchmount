package node

import (
	"context"
	"errors"
	"io"
	"os"
	"time"

	"github.com/rclone/rclone/fs/hash"

	"github.com/PaulTrampert/fetchmount/internal/backing"
	"github.com/PaulTrampert/fetchmount/internal/remote"
	"github.com/PaulTrampert/fetchmount/internal/store"
)

// Snapshot is a frozen copy of a file's content, taken for an upload.
type Snapshot struct {
	*os.File
	Seq   int64 // the node's local_seq when the copy was taken
	Size  int64
	MTime time.Time
	Hash  string // "type:hex", or "" if ht was hash.None
	// OnRemote and Expect are the node's, when the copy was taken: whether
	// the remote has (had) the file, and the version the local content
	// was based on (nil if unknown). The remote should still have Expect.
	OnRemote bool
	Expect   *store.Version
}

// Version returns the snapshot's content version.
func (s *Snapshot) Version() store.Version {
	return store.Version{Hash: s.Hash, Size: s.Size, MTime: s.MTime}
}

// ErrNothingToUpload is returned by Snapshot for a node whose content isn't
// local or isn't synced (deleted, a stub, local-only).
var ErrNothingToUpload = errors.New("node: nothing to upload")

// Snapshot copies node id's content for upload, so the file can keep
// changing while it is sent. The copy is hashed with ht on the way.
func (m *Manager) Snapshot(ctx context.Context, id int64, ht hash.Type) (*Snapshot, error) {
	n, err := m.db.Get(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, ErrNothingToUpload
	}
	if err != nil {
		return nil, err
	}
	if n.Kind != store.KindFile || n.State == store.StateStub || n.LocalOnly {
		return nil, ErrNothingToUpload
	}
	rel, err := m.db.LocalPath(ctx, id)
	if err != nil {
		return nil, err
	}
	var hasher *hash.MultiHasher
	if ht != hash.None {
		if hasher, err = hash.NewMultiHasherTypes(hash.NewHashSet(ht)); err != nil {
			return nil, err
		}
	}
	var w io.Writer
	if hasher != nil {
		w = hasher
	}
	f, err := m.back.Snapshot(rel, w)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNothingToUpload
	}
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	s := &Snapshot{File: f, Seq: n.LocalSeq, Size: fi.Size(), OnRemote: n.OnRemote, Expect: expected(n)}
	if st, err := m.back.Stat(rel); err == nil {
		s.MTime = time.Unix(0, st.Mtim.Nano())
	}
	if hasher != nil {
		sum, err := hasher.SumString(ht, false)
		if err != nil {
			f.Close()
			return nil, err
		}
		s.Hash = remote.FormatHash(ht, sum)
	}
	return s, nil
}

// UploadDone records a finished upload op: content as of seq is on the
// remote as version v. The file becomes clean unless it changed since the
// snapshot or is still open for writing (then another upload follows).
func (m *Manager) UploadDone(ctx context.Context, op *store.Op, seq int64, v store.Version) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.gen++
	clean := m.writers[op.NodeID] == 0
	var sig string
	if clean {
		if rel, err := m.db.LocalPath(ctx, op.NodeID); err == nil {
			if st, err := m.back.Stat(rel); err == nil {
				sig = backing.Sig(st)
			}
		}
	}
	var became bool
	err := m.db.Update(ctx, func(tx *store.Tx) error {
		mine, err := tx.OpBelongs(op)
		if err != nil {
			return err
		}
		if err := tx.FinishOp(op.ID); err != nil {
			return err
		}
		if !mine {
			// The node took over another file's remote identity while
			// this ran (keepCopy): v is the version of an object it no
			// longer has.
			return nil
		}
		became, err = tx.MarkUploaded(op.NodeID, seq, v, sig, clean)
		if errors.Is(err, store.ErrNotFound) {
			return nil // deleted meanwhile
		}
		return err
	})
	if err == nil && became {
		if rel, err := m.db.LocalPath(ctx, op.NodeID); err == nil {
			m.changed(Change{ID: op.NodeID, Path: rel})
		}
	}
	return err
}

// MkdirDone records a finished mkdir op.
func (m *Manager) MkdirDone(ctx context.Context, op *store.Op) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.gen++
	return m.db.Update(ctx, func(tx *store.Tx) error {
		if err := tx.FinishOp(op.ID); err != nil {
			return err
		}
		if err := tx.SetOnRemote(op.NodeID, true); err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		return nil
	})
}
