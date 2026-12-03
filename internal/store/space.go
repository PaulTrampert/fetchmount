package store

import (
	"context"
	"time"
)

// Pin values of the nodes.pinned column (PLAN.md §8.8). A node follows its
// nearest ancestor (itself included) that says pinned or unpinned; the
// root follows nobody and is unpinned unless pinned itself. Only nodes
// that differ from what they inherit carry a mark.
const (
	PinInherit  = 0
	PinPinned   = 1
	PinUnpinned = -1
)

// pinnedTree selects the IDs of every node that is pinned, explicitly or
// through an ancestor: down from each explicit pin, stopping at explicit
// unpins (each pin below one starts its own walk).
const pinnedTree = `
	WITH RECURSIVE pinned_tree(id) AS (
	  SELECT id FROM nodes WHERE pinned = 1
	  UNION
	  SELECT n.id FROM nodes n JOIN pinned_tree p ON n.parent_id = p.id WHERE n.pinned != -1
	)`

// Pinned reports whether node id is pinned, explicitly or by inheritance.
func (d *DB) Pinned(ctx context.Context, id int64) (bool, error) { return pinned(ctx, d.db, id) }

// Pinned is DB.Pinned inside the transaction.
func (t *Tx) Pinned(id int64) (bool, error) { return pinned(t.ctx, t.tx, id) }

func pinned(ctx context.Context, q querier, id int64) (bool, error) {
	var v int
	err := q.QueryRowContext(ctx, `
		WITH RECURSIVE up(id, parent_id, pinned, depth) AS (
		  SELECT id, parent_id, pinned, 0 FROM nodes WHERE id = ?
		  UNION ALL
		  SELECT n.id, n.parent_id, n.pinned, up.depth + 1 FROM nodes n JOIN up ON n.id = up.parent_id
		  WHERE up.pinned = 0
		)
		SELECT coalesce((SELECT pinned FROM up WHERE pinned != 0 ORDER BY depth LIMIT 1), 0)`, id).Scan(&v)
	return v == PinPinned, err
}

// SetPin sets node id's own pin mark (PinInherit, PinPinned or
// PinUnpinned).
func (t *Tx) SetPin(id int64, v int) error {
	return t.exec1(`UPDATE nodes SET pinned = ? WHERE id = ?`, v, id)
}

// ClearPinsBelow removes the pin marks of every node below directory id,
// so they all follow it.
func (t *Tx) ClearPinsBelow(id int64) error {
	_, err := t.tx.ExecContext(t.ctx, `
		WITH RECURSIVE down(id) AS (
		  SELECT id FROM nodes WHERE parent_id = ?
		  UNION ALL
		  SELECT n.id FROM nodes n JOIN down ON n.parent_id = down.id
		)
		UPDATE nodes SET pinned = 0 WHERE pinned != 0 AND id IN (SELECT id FROM down)`, id)
	return err
}

// HasPinsBelow reports whether any node below directory id is pinned
// explicitly.
func (d *DB) HasPinsBelow(ctx context.Context, id int64) (bool, error) {
	var n int
	err := d.db.QueryRowContext(ctx, `
		WITH RECURSIVE down(id) AS (
		  SELECT id FROM nodes WHERE parent_id = ?
		  UNION ALL
		  SELECT n.id FROM nodes n JOIN down ON n.parent_id = down.id
		)
		SELECT count(*) FROM nodes WHERE pinned = 1 AND id IN (SELECT id FROM down)`, id).Scan(&n)
	return n > 0, err
}

// PinnedStubs returns the files that are pinned but not downloaded,
// local-only ones aside, at most limit of them (0: all).
func (d *DB) PinnedStubs(ctx context.Context, limit int) ([]*Node, error) {
	if limit <= 0 {
		limit = -1
	}
	rows, err := d.db.QueryContext(ctx, pinnedTree+`
		SELECT `+nodeCols+` FROM nodes WHERE id IN (SELECT id FROM pinned_tree)
		  AND kind = 'file' AND state = 'stub' AND local_only = 0
		ORDER BY id LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	return scanNodes(rows)
}

// Usage is how much space downloaded content takes, as the DB knows it.
type Usage struct {
	// Local is the size of every file whose content is local.
	Local int64
	// Pinned is the part of Local that is pinned.
	Pinned int64
	// PinnedMissing is the size of pinned files not downloaded yet.
	PinnedMissing int64
}

// Usage adds up the space used by downloaded content.
func (d *DB) Usage(ctx context.Context) (Usage, error) {
	var u Usage
	err := d.db.QueryRowContext(ctx, pinnedTree+`
		SELECT
		  coalesce(sum(CASE WHEN state != 'stub' THEN size END), 0),
		  coalesce(sum(CASE WHEN state != 'stub' AND id IN (SELECT id FROM pinned_tree) THEN size END), 0),
		  coalesce(sum(CASE WHEN state = 'stub' AND local_only = 0 AND id IN (SELECT id FROM pinned_tree) THEN size END), 0)
		FROM nodes WHERE kind = 'file'`).Scan(&u.Local, &u.Pinned, &u.PinnedMissing)
	return u, err
}

// Evictable returns downloaded files that could be freed to make room,
// least recently used first: unchanged since downloaded or uploaded, on
// the remote, not pinned, and not opened since before. The caller
// checks what the DB can't know (open files, recent opens not yet
// written, conflicts). At most limit are returned.
func (d *DB) Evictable(ctx context.Context, before time.Time, limit int) ([]*Node, error) {
	rows, err := d.db.QueryContext(ctx, pinnedTree+`
		SELECT `+nodeCols+` FROM nodes
		WHERE kind = 'file' AND state = 'clean' AND local_only = 0 AND on_remote = 1
		  AND last_access < ? AND id NOT IN (SELECT id FROM pinned_tree)
		ORDER BY last_access, id LIMIT ?`, timeToDB(before), limit)
	if err != nil {
		return nil, err
	}
	return scanNodes(rows)
}

// Touch records that file id was used at time at (if later than what is
// recorded).
func (t *Tx) Touch(id int64, at time.Time) error {
	_, err := t.tx.ExecContext(t.ctx, `UPDATE nodes SET last_access = ? WHERE id = ? AND last_access < ?`,
		timeToDB(at), id, timeToDB(at))
	return err
}

// SetAccessTimes records when files were last used, in one transaction.
func (d *DB) SetAccessTimes(ctx context.Context, times map[int64]time.Time) error {
	if len(times) == 0 {
		return nil
	}
	return d.Update(ctx, func(t *Tx) error {
		st, err := t.tx.PrepareContext(ctx, `UPDATE nodes SET last_access = ? WHERE id = ?`)
		if err != nil {
			return err
		}
		defer st.Close()
		for id, at := range times {
			if _, err := st.ExecContext(ctx, timeToDB(at), id); err != nil {
				return err
			}
		}
		return nil
	})
}

func scanNodes(rows interface {
	Next() bool
	Scan(...any) error
	Err() error
	Close() error
}) ([]*Node, error) {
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
