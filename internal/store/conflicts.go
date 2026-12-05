package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

// ConflictKind says which changes crossed (PLAN.md §9).
type ConflictKind string

// Conflict kinds.
const (
	// ConflictBothChanged: the file changed here and on the remote. The
	// remote version is at the original path, the local one in a
	// conflict copy next to it.
	ConflictBothChanged ConflictKind = "both-changed"
	// ConflictRemoteDeleted: the file changed here but was deleted on the
	// remote. The local version is kept and uploaded again.
	ConflictRemoteDeleted ConflictKind = "remote-deleted"
	// ConflictLocalDeleted: the file was deleted here but changed on the
	// remote. The remote version is kept, so the file comes back.
	ConflictLocalDeleted ConflictKind = "local-deleted"
)

// Resolutions recorded for a conflict.
const (
	KeepLocal  = "local"
	KeepRemote = "remote"
	KeepBoth   = "both"
	// ResolvedGone: the files involved were deleted or replaced.
	ResolvedGone = "gone"
)

// Conflict is one row of the conflicts table.
type Conflict struct {
	ID       int64
	Kind     ConflictKind
	NodeID   int64  // the file at Path (0 if none)
	CopyID   int64  // the conflict copy (0 if none)
	Path     string // local paths, as when detected
	CopyPath string
	Remote   Version // the remote version that conflicted
	Created  time.Time
	Resolved time.Time // zero while unresolved
	// Resolution is how it was resolved: KeepLocal, KeepRemote, KeepBoth
	// or ResolvedGone.
	Resolution string
}

const conflictCols = `id, kind, node_id, copy_id, path, copy_path, remote_json, created_at, resolved_at, resolution`

func scanConflict(s scanner) (*Conflict, error) {
	var c Conflict
	var rj string
	var created, resolved int64
	err := s.Scan(&c.ID, &c.Kind, &c.NodeID, &c.CopyID, &c.Path, &c.CopyPath, &rj, &created, &resolved, &c.Resolution)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if rj != "" {
		if err := json.Unmarshal([]byte(rj), &c.Remote); err != nil {
			return nil, err
		}
	}
	c.Created, c.Resolved = timeFromDB(created), timeFromDB(resolved)
	return &c, nil
}

// AddConflict records a new, unresolved conflict and returns its ID.
func (t *Tx) AddConflict(c Conflict) (int64, error) {
	rj, err := json.Marshal(c.Remote)
	if err != nil {
		return 0, err
	}
	if c.Created.IsZero() {
		c.Created = time.Now()
	}
	res, err := t.tx.ExecContext(t.ctx, `
		INSERT INTO conflicts(kind, node_id, copy_id, path, copy_path, remote_json, created_at)
		VALUES(?, ?, ?, ?, ?, ?, ?)`,
		c.Kind, c.NodeID, c.CopyID, c.Path, c.CopyPath, string(rj), timeToDB(c.Created))
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// GetConflict returns conflict id.
func (t *Tx) GetConflict(id int64) (*Conflict, error) {
	return scanConflict(t.tx.QueryRowContext(t.ctx, `SELECT `+conflictCols+` FROM conflicts WHERE id = ?`, id))
}

// GetConflict returns conflict id.
func (d *DB) GetConflict(ctx context.Context, id int64) (*Conflict, error) {
	return scanConflict(d.db.QueryRowContext(ctx, `SELECT `+conflictCols+` FROM conflicts WHERE id = ?`, id))
}

// ResolveConflict records how conflict id was resolved (replacing an
// earlier ResolvedGone, which a resolution's own deletes can cause). It
// returns ErrNotFound if there is no such conflict.
func (t *Tx) ResolveConflict(id int64, resolution string) error {
	return t.exec1(`UPDATE conflicts SET resolution = ?,
		resolved_at = CASE WHEN resolved_at = 0 THEN ? ELSE resolved_at END WHERE id = ?`,
		resolution, time.Now().UnixNano(), id)
}

// ResolveConflictsOf marks every unresolved conflict involving node id
// (as the file or its copy) resolved: the node is being deleted or
// replaced, which settles it.
func (t *Tx) ResolveConflictsOf(id int64) error {
	_, err := t.tx.ExecContext(t.ctx, `UPDATE conflicts SET resolved_at = ?, resolution = ?
		WHERE resolved_at = 0 AND (node_id = ? OR copy_id = ?)`, time.Now().UnixNano(), ResolvedGone, id, id)
	return err
}

// Conflicts returns the unresolved conflicts (all of them if all is true),
// oldest first.
func (d *DB) Conflicts(ctx context.Context, all bool) ([]*Conflict, error) {
	q := `SELECT ` + conflictCols + ` FROM conflicts`
	if !all {
		q += ` WHERE resolved_at = 0`
	}
	rows, err := d.db.QueryContext(ctx, q+` ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Conflict
	for rows.Next() {
		c, err := scanConflict(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ConflictCount counts the unresolved conflicts.
func (d *DB) ConflictCount(ctx context.Context) (int, error) {
	var n int
	err := d.db.QueryRowContext(ctx, `SELECT count(*) FROM conflicts WHERE resolved_at = 0`).Scan(&n)
	return n, err
}

// InConflict reports whether node id is part of an unresolved conflict.
func (d *DB) InConflict(ctx context.Context, id int64) (bool, error) {
	var n int
	err := d.db.QueryRowContext(ctx, `SELECT count(*) FROM conflicts
		WHERE resolved_at = 0 AND (node_id = ? OR copy_id = ?)`, id, id).Scan(&n)
	return n > 0, err
}
