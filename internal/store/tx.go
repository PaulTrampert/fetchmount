package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// Tx is a write transaction. Local structural changes (a node and the
// outbox ops that send it to the remote) are made in one Tx, so a crash
// never leaves one without the other.
type Tx struct {
	ctx context.Context
	tx  *sql.Tx
}

// Update runs fn in a write transaction, committing if it returns nil.
func (d *DB) Update(ctx context.Context, fn func(*Tx) error) error {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(&Tx{ctx: ctx, tx: tx}); err != nil {
		return err
	}
	return tx.Commit()
}

// Get returns the node with the given ID.
func (t *Tx) Get(id int64) (*Node, error) { return get(t.ctx, t.tx, id) }

// ByRemoteID returns the nodes whose remote item ID is id.
func (t *Tx) ByRemoteID(id string) ([]*Node, error) { return byRemoteID(t.ctx, t.tx, id) }

// Lookup returns the child of parent called name.
func (t *Tx) Lookup(parent int64, name string) (*Node, error) {
	return lookup(t.ctx, t.tx, parent, name)
}

// Children returns parent's children, ordered by name.
func (t *Tx) Children(parent int64) ([]*Node, error) { return children(t.ctx, t.tx, parent) }

// RemotePath is DB.RemotePath inside the transaction.
func (t *Tx) RemotePath(id int64) (string, error) { return nodePath(t.ctx, t.tx, id, true) }

// LocalPath is DB.LocalPath inside the transaction.
func (t *Tx) LocalPath(id int64) (string, error) { return nodePath(t.ctx, t.tx, id, false) }

// SetMeta stores a value in the meta table.
func (t *Tx) SetMeta(key, value string) error { return setMeta(t.ctx, t.tx, key, value) }

// NewNode describes a node created locally.
type NewNode struct {
	Parent    int64
	Name      string
	Kind      Kind
	State     State
	Mode      uint32
	Size      int64
	MTime     time.Time
	OnRemote  bool
	LocalOnly bool
	LocalSig  string
}

// Insert adds a node and returns its ID. Directories created locally are
// complete by definition, so they are marked listed.
func (t *Tx) Insert(n NewNode) (int64, error) {
	res, err := t.tx.ExecContext(t.ctx, `
		INSERT INTO nodes(parent_id, name, kind, state, mode, size, mtime, on_remote, local_only, local_sig, listed, local_seq)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, nullif(?, ''), ?, 1)`,
		n.Parent, n.Name, n.Kind, n.State, n.Mode, n.Size, timeToDB(n.MTime),
		n.OnRemote, n.LocalOnly, n.LocalSig, n.Kind == KindDir)
	if err != nil {
		return 0, fmt.Errorf("store: insert %q: %w", n.Name, err)
	}
	return res.LastInsertId()
}

// PutEntry records remote entry e in directory dir: a new stub (or
// unlisted directory), or fresh remote metadata for the node of the same
// kind already there (its size and mtime too, if it is a stub).
func (t *Tx) PutEntry(dir int64, e Entry) error {
	_, err := t.tx.ExecContext(t.ctx, upsertEntry, entryArgs(dir, e)...)
	return err
}

// MarkListed records that directory id's complete listing is in the DB.
func (t *Tx) MarkListed(id int64) error {
	return t.exec1(`UPDATE nodes SET listed = 1 WHERE id = ? AND kind = 'dir'`, id)
}

// Lock replaces directory id with a locked link file (Node.Locked) for the
// same remote item, called name (ending in ext) and holding content. It
// returns the new node's ID, or 0 and changes nothing if the directory was
// ever listed or has anything in it: its contents are known then, whatever
// the remote says of it now. (A directory that is itself marked locked is
// from a build before #158 was released, and was never listed.)
func (t *Tx) Lock(id int64, name, ext string, content []byte) (int64, error) {
	n, err := t.Get(id)
	if err != nil {
		return 0, err
	}
	if !n.IsDir() || id == RootID || (n.Listed && !n.Locked) {
		return 0, nil
	}
	if kids, err := t.Children(id); err != nil || len(kids) > 0 {
		return 0, err
	}
	if err := t.Delete(id); err != nil {
		return 0, err
	}
	if err := t.PutEntry(n.ParentID, n.LockedEntry(name, ext, content)); err != nil {
		return 0, err
	}
	l, err := t.Lookup(n.ParentID, name)
	if err != nil {
		return 0, err
	}
	return l.ID, t.exec1(`UPDATE nodes SET locked = 1 WHERE id = ?`, l.ID)
}

// Unlock makes locked folder id an ordinary directory that has yet to be
// listed, and returns its ID.
func (t *Tx) Unlock(id int64) (int64, error) {
	n, err := t.Get(id)
	if err != nil || !n.Locked {
		return 0, err
	}
	if n.IsDir() { // see Lock
		return id, t.exec1(`UPDATE nodes SET locked = 0, listed = 0 WHERE id = ?`, id)
	}
	if err := t.Delete(id); err != nil {
		return 0, err
	}
	name := remoteNameOf(n)
	if err := t.PutEntry(n.ParentID, Entry{Name: name, Kind: KindDir, MTime: n.Remote.MTime, RemoteID: n.RemoteID}); err != nil {
		return 0, err
	}
	d, err := t.Lookup(n.ParentID, name)
	if err != nil {
		return 0, err
	}
	return d.ID, nil
}

// Subtree returns every node below directory id (not id itself).
func (t *Tx) Subtree(id int64) ([]*Node, error) { return subtree(t.ctx, t.tx, id) }

// Subtree returns every node below directory id (not id itself).
func (d *DB) Subtree(ctx context.Context, id int64) ([]*Node, error) { return subtree(ctx, d.db, id) }

func subtree(ctx context.Context, q querier, id int64) ([]*Node, error) {
	rows, err := q.QueryContext(ctx, `
		WITH RECURSIVE down(id) AS (
		  SELECT id FROM nodes WHERE parent_id = ?
		  UNION ALL
		  SELECT n.id FROM nodes n JOIN down ON n.parent_id = down.id
		)
		SELECT `+nodeCols+` FROM nodes WHERE id IN (SELECT id FROM down) ORDER BY id`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Node
	for rows.Next() {
		n, err := scanNode(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// Delete removes a node (and, for a directory, everything below it).
func (t *Tx) Delete(id int64) error {
	return t.exec1(`DELETE FROM nodes WHERE id = ?`, id)
}

// Move gives a node a new parent and name. Its remote name follows the
// local one (for a link file, see Node.RemoteNameFor; the caller makes
// sure it keeps its LinkExt).
func (t *Tx) Move(id, parent int64, name string) error {
	n, err := t.Get(id)
	if err != nil {
		return err
	}
	var remoteName any
	if n.LinkExt != "" {
		if !strings.HasSuffix(name, n.LinkExt) || name == n.LinkExt {
			return fmt.Errorf("store: link %q renamed to %q, without its extension", n.Name, name)
		}
		if r := n.RemoteNameFor(name); r != name {
			remoteName = r
		}
	}
	return t.exec1(`UPDATE nodes SET parent_id = ?, name = ?, remote_name = ? WHERE id = ?`, parent, name, remoteName, id)
}

// MarkDirty records a local content change: the file becomes dirty and
// its local_seq is bumped.
func (t *Tx) MarkDirty(id int64) error {
	return t.exec1(`UPDATE nodes SET state = 'dirty', local_seq = local_seq + 1, local_sig = NULL
		WHERE id = ? AND kind = 'file'`, id)
}

// MakeStub turns file id back into a stub of remote version v, which
// becomes its base: its content is now whatever the remote has.
func (t *Tx) MakeStub(id int64, v Version) error {
	return t.exec1(`UPDATE nodes SET state = 'stub', local_sig = NULL, size = ?, mtime = ?,
		  base_hash = nullif(?, ''), base_etag = nullif(?, ''), base_size = ?, base_mtime = ?,
		  remote_hash = nullif(?, ''), remote_etag = nullif(?, ''), remote_size = ?, remote_mtime = ?
		WHERE id = ? AND kind = 'file'`,
		v.Size, timeToDB(v.MTime), v.Hash, v.ETag, v.Size, timeToDB(v.MTime),
		v.Hash, v.ETag, v.Size, timeToDB(v.MTime), id)
}

// SetLocalOnly changes whether a file is excluded from syncing. A
// local-only file is never dirty.
func (t *Tx) SetLocalOnly(id int64, localOnly bool) error {
	if localOnly {
		return t.exec1(`UPDATE nodes SET local_only = 1, on_remote = 0,
			state = CASE WHEN state = 'dirty' THEN 'clean' ELSE state END WHERE id = ?`, id)
	}
	return t.exec1(`UPDATE nodes SET local_only = 0 WHERE id = ?`, id)
}

// SetOnRemote records whether a remote object exists at the node's path.
func (t *Tx) SetOnRemote(id int64, on bool) error {
	return t.exec1(`UPDATE nodes SET on_remote = ? WHERE id = ?`, on, id)
}

// InheritRemote gives node to the remote identity of node from, which is
// being replaced (a file renamed over another, as editors do on save).
func (t *Tx) InheritRemote(to, from int64) error {
	return t.exec1(`UPDATE nodes SET
		(remote_id, on_remote, base_hash, base_etag, base_size, base_mtime,
		 remote_hash, remote_etag, remote_size, remote_mtime) =
		(SELECT remote_id, on_remote, base_hash, base_etag, base_size, base_mtime,
		        remote_hash, remote_etag, remote_size, remote_mtime FROM nodes WHERE id = ?)
		WHERE id = ?`, from, to)
}

// SetSize records a file's size (and mtime, if not zero).
func (t *Tx) SetSize(id, size int64, mtime time.Time) error {
	if mtime.IsZero() {
		return t.exec1(`UPDATE nodes SET size = ? WHERE id = ?`, size, id)
	}
	return t.exec1(`UPDATE nodes SET size = ?, mtime = ? WHERE id = ?`, size, timeToDB(mtime), id)
}

// SetMTime records a node's modification time.
func (t *Tx) SetMTime(id int64, mtime time.Time) error {
	return t.exec1(`UPDATE nodes SET mtime = ? WHERE id = ?`, timeToDB(mtime), id)
}

// SetMode records a node's permission bits.
func (t *Tx) SetMode(id int64, mode uint32) error {
	return t.exec1(`UPDATE nodes SET mode = ? WHERE id = ?`, mode&0o7777, id)
}

// SetSig records the backing file's signature.
func (t *Tx) SetSig(id int64, sig string) error {
	return t.exec1(`UPDATE nodes SET local_sig = nullif(?, '') WHERE id = ?`, sig, id)
}

// MarkHydrated records that a stub's content is now local and equal to
// base; sig identifies the backing file.
func (t *Tx) MarkHydrated(id int64, base Version, sig string) error {
	return t.exec1(`
		UPDATE nodes SET state = 'clean', size = ?, mtime = ?, local_sig = nullif(?, ''),
		  base_hash = nullif(?, ''), base_etag = nullif(?, ''), base_size = ?, base_mtime = ?
		WHERE id = ? AND kind = 'file'`,
		base.Size, timeToDB(base.MTime), sig, base.Hash, base.ETag, base.Size, timeToDB(base.MTime), id)
}

// MarkUploaded records that the file's content as of local_seq seq is now
// on the remote as version base. The file becomes clean only if it hasn't
// changed since (local_seq still seq) and clean is true; either way the
// base version is updated, since that is what the remote now has. It
// reports whether the file became clean.
func (t *Tx) MarkUploaded(id, seq int64, base Version, sig string, clean bool) (bool, error) {
	if _, err := t.tx.ExecContext(t.ctx, `
		UPDATE nodes SET on_remote = 1,
		  base_hash = nullif(?, ''), base_etag = nullif(?, ''), base_size = ?, base_mtime = ?,
		  remote_hash = nullif(?, ''), remote_etag = nullif(?, ''), remote_size = ?, remote_mtime = ?
		WHERE id = ?`,
		base.Hash, base.ETag, base.Size, timeToDB(base.MTime),
		base.Hash, base.ETag, base.Size, timeToDB(base.MTime), id); err != nil {
		return false, err
	}
	if !clean {
		return false, nil
	}
	res, err := t.tx.ExecContext(t.ctx, `
		UPDATE nodes SET state = 'clean', local_sig = nullif(?, '')
		WHERE id = ? AND state = 'dirty' AND local_seq = ?`, sig, id, seq)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// exec1 runs a statement that must change exactly one row.
func (t *Tx) exec1(query string, args ...any) error {
	res, err := t.tx.ExecContext(t.ctx, query, args...)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// Dirty returns every dirty file that isn't local-only.
func (d *DB) Dirty(ctx context.Context) ([]*Node, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT `+nodeCols+` FROM nodes
		WHERE kind = 'file' AND state = 'dirty' AND local_only = 0 ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Node
	for rows.Next() {
		n, err := scanNode(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}
