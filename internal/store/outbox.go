package store

import (
	"context"
	"database/sql"
	"errors"
	"path"
	"strings"
	"time"
)

// OpKind is the kind of an outbox operation (PLAN.md §7, §8.6).
type OpKind string

// Outbox operations. Paths are remote paths captured when the op is
// queued; ops run in order per path (see ReadyOp), so replaying them on the
// remote reproduces the local sequence of changes to every path.
const (
	// OpUpload sends the node's current content to Path.
	OpUpload OpKind = "upload"
	// OpMkdir creates directory Path.
	OpMkdir OpKind = "mkdir"
	// OpMove renames Path to Path2 (IsDir says which kind).
	OpMove OpKind = "move"
	// OpDelete deletes file Path.
	OpDelete OpKind = "delete"
	// OpRmdir removes the empty directory Path.
	OpRmdir OpKind = "rmdir"
)

// Op is one row of the outbox.
type Op struct {
	ID        int64
	Kind      OpKind
	NodeID    int64 // upload and mkdir
	Path      string
	Path2     string // move destination
	IsDir     bool
	Running   bool
	Attempts  int
	NotBefore time.Time
	LastError string
	Created   time.Time
	// Expect, for a delete, is the remote version the local file was
	// based on: if the remote has changed since, deleting it would lose
	// someone else's work (PLAN.md §9). Nil means don't check.
	Expect *Version
	// Touched is set once an attempt may have changed the remote (an
	// upload started writing). A retry can't tell its own partial write
	// from someone else's change, so it doesn't check for conflicts.
	Touched bool
}

const opCols = `id, op, coalesce(node_id, 0), path, path2, is_dir, running, attempts, not_before, last_error, created_at,
	expect_hash, expect_size, expect_mtime, touched`

func scanOp(s scanner) (*Op, error) {
	var o Op
	var nb, created, emtime, esize int64
	var ehash string
	err := s.Scan(&o.ID, &o.Kind, &o.NodeID, &o.Path, &o.Path2, &o.IsDir, &o.Running, &o.Attempts, &nb, &o.LastError, &created,
		&ehash, &esize, &emtime, &o.Touched)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	o.NotBefore, o.Created = timeFromDB(nb), timeFromDB(created)
	if esize >= 0 {
		o.Expect = &Version{Hash: ehash, Size: esize, MTime: timeFromDB(emtime)}
	}
	return &o, nil
}

// touching is a WHERE clause for ops whose path or destination is ?1, an
// ancestor of it, or below it (?1 is bound three times: :p).
const touching = `(path = :p OR (path2 != '' AND path2 = :p)
	OR substr(:p, 1, length(path) + 1) = path || '/'
	OR (path2 != '' AND substr(:p, 1, length(path2) + 1) = path2 || '/')
	OR substr(path, 1, length(:p) + 1) = :p || '/'
	OR (path2 != '' AND substr(path2, 1, length(:p) + 1) = :p || '/'))`

// Enqueue appends op to the outbox, merging it with what is already queued
// where that's safe:
//
//   - an upload right behind a pending upload of the same node and path is
//     folded into it (its delay is extended, for the debounce; a failed
//     one waiting to be retried is retried after the new debounce);
//   - an upload (mkdir) of path P cancels a pending delete (rmdir) of P if
//     nothing queued after that delete touches P: delete-then-create is a
//     content update, which keeps the remote file's identity and history.
//     The node then exists on the remote, and a mkdir needs no op at all.
func (t *Tx) Enqueue(op Op) error {
	if op.Kind == OpUpload {
		last, err := scanOp(t.tx.QueryRowContext(t.ctx, `SELECT `+opCols+` FROM outbox ORDER BY id DESC LIMIT 1`))
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		if last != nil && last.Kind == OpUpload && !last.Running && last.NodeID == op.NodeID && last.Path == op.Path {
			// A failed upload may be waiting up to an hour for its next
			// try; an edit (perhaps the fix) is tried after its own
			// debounce instead. It keeps its attempts, so if it fails
			// again it goes back to waiting as long as before: edits
			// can't make a change that keeps failing hit the remote
			// more often than they come.
			if op.NotBefore.After(last.NotBefore) || last.Attempts > 0 {
				_, err = t.tx.ExecContext(t.ctx, `UPDATE outbox SET not_before = ? WHERE id = ?`, timeToDB(op.NotBefore), last.ID)
			}
			return err
		}
	}
	if op.Kind == OpUpload || op.Kind == OpMkdir {
		undo := OpDelete
		if op.Kind == OpMkdir {
			undo = OpRmdir
		}
		prev, err := scanOp(t.tx.QueryRowContext(t.ctx, `SELECT `+opCols+` FROM outbox WHERE `+touching+`
			ORDER BY id DESC LIMIT 1`, sql.Named("p", op.Path)))
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		if prev != nil && prev.Kind == undo && !prev.Running && prev.Path == op.Path {
			if _, err := t.tx.ExecContext(t.ctx, `DELETE FROM outbox WHERE id = ?`, prev.ID); err != nil {
				return err
			}
			if op.NodeID != 0 {
				if err := t.SetOnRemote(op.NodeID, true); err != nil {
					return err
				}
			}
			if op.Kind == OpMkdir {
				return nil
			}
		}
	}
	var node any
	if op.NodeID != 0 {
		node = op.NodeID
	}
	ehash, esize, emtime := "", int64(-1), int64(0)
	if op.Expect != nil {
		ehash, esize, emtime = op.Expect.Hash, op.Expect.Size, timeToDB(op.Expect.MTime)
	}
	_, err := t.tx.ExecContext(t.ctx, `
		INSERT INTO outbox(op, node_id, path, path2, is_dir, not_before, created_at, expect_hash, expect_size, expect_mtime)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		op.Kind, node, op.Path, op.Path2, op.IsDir, timeToDB(op.NotBefore), time.Now().UnixNano(), ehash, esize, emtime)
	return err
}

// DropPending removes the node's queued uploads and mkdirs that haven't
// started. Used when a node that never reached the remote is deleted or
// renamed before its ops run.
func (t *Tx) DropPending(nodeID int64) error {
	_, err := t.tx.ExecContext(t.ctx, `DELETE FROM outbox WHERE node_id = ? AND running = 0 AND op IN ('upload', 'mkdir')`, nodeID)
	return err
}

// HasRunning reports whether an op for the node is running right now.
func (t *Tx) HasRunning(nodeID int64) (bool, error) {
	var n int
	err := t.tx.QueryRowContext(t.ctx, `SELECT count(*) FROM outbox WHERE node_id = ? AND running = 1`, nodeID).Scan(&n)
	return n > 0, err
}

// DetachRunning makes the node's running ops no longer the node's: their
// outcome is not to be recorded on it (see OpBelongs). For a node that is
// taking over another's remote identity while its own upload runs.
func (t *Tx) DetachRunning(nodeID int64) error {
	_, err := t.tx.ExecContext(t.ctx, `UPDATE outbox SET node_id = NULL WHERE node_id = ? AND running = 1`, nodeID)
	return err
}

// OpBelongs reports whether op is still queued for its node: not
// finished, and not detached from it (DetachRunning).
func (t *Tx) OpBelongs(op *Op) (bool, error) {
	var n int
	err := t.tx.QueryRowContext(t.ctx, `SELECT count(*) FROM outbox WHERE id = ? AND coalesce(node_id, 0) = ?`,
		op.ID, op.NodeID).Scan(&n)
	return n > 0, err
}

// FinishOp removes a completed op.
func (t *Tx) FinishOp(id int64) error {
	_, err := t.tx.ExecContext(t.ctx, `DELETE FROM outbox WHERE id = ?`, id)
	return err
}

// NextOp returns the op at the head of the outbox, or ErrNotFound.
func (d *DB) NextOp(ctx context.Context) (*Op, error) {
	return scanOp(d.db.QueryRowContext(ctx, `SELECT `+opCols+` FROM outbox ORDER BY id LIMIT 1`))
}

// Order is how ReadyOp chooses among the queued ops.
type Order struct {
	// FoldCase: the remote is case-insensitive, so paths that differ only
	// in case are the same path.
	FoldCase bool
	// HoldUploads: the account is full. Every upload would fail as the
	// last one did, so only the first upload that may run is offered (it
	// finds out when there is space again); the others wait behind it.
	// Other ops still run: a delete frees space, and mkdirs, moves and
	// rmdirs take none.
	HoldUploads bool
}

// ReadyOp returns the op to run next, or ErrNotFound if the outbox is
// empty: the first op that is due and that no earlier op holds, or, if
// none is due, the free op that is due soonest (to wait for).
//
// An op is held by every earlier op still queued (waiting, failing or
// running) that touches any of its paths (its path or destination, as for
// touching: the same path, an ancestor or a descendant). So the remote sees each path's changes in
// the order they were made, a move waits for the ops on both of its paths,
// and an op in a folder waits for the folder's mkdir; but one change the
// remote keeps refusing (PLAN.md §8.9) doesn't hold changes to other
// paths.
//
// Cost: the head of the queue is never held, so while it is due (almost
// always, unless something is failing or waiting for its debounce) this is
// one indexed row. Otherwise the queue is read in order, stopping at the
// first op that can run, keeping a set of the paths seen so far and their
// ancestors: O(n·d) for n queued ops at depth d, with no query per op.
func (d *DB) ReadyOp(ctx context.Context, now time.Time, o Order) (*Op, error) {
	head, err := d.NextOp(ctx)
	if err != nil {
		return nil, err
	}
	if !head.NotBefore.After(now) {
		return head, nil
	}
	rows, err := d.db.QueryContext(ctx, `SELECT `+opCols+` FROM outbox ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var (
		seen   = map[string]bool{} // paths of earlier ops
		inside = map[string]bool{} // their ancestors
		upload bool                // HoldUploads: an earlier upload is free
		next   *Op                 // the free op due soonest
	)
	for rows.Next() {
		op, err := scanOp(rows)
		if err != nil {
			return nil, err
		}
		ps := []string{op.Path}
		if op.Path2 != "" {
			ps = append(ps, op.Path2)
		}
		if o.FoldCase {
			for i, p := range ps {
				ps[i] = strings.ToLower(p)
			}
		}
		held := false
		for _, p := range ps {
			held = held || seen[p] || inside[p] || hasAncestor(seen, p)
		}
		if !held && o.HoldUploads && op.Kind == OpUpload {
			held, upload = upload, true
		}
		for _, p := range ps {
			seen[p] = true
			for a := path.Dir(p); a != "." && a != "/" && !inside[a]; a = path.Dir(a) {
				inside[a] = true
			}
		}
		switch {
		case held:
		case !op.NotBefore.After(now):
			return op, nil
		case next == nil || op.NotBefore.Before(next.NotBefore):
			next = op
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if next == nil {
		// Unreachable (the head is never held), unless the queue changed
		// between the two reads.
		return head, nil
	}
	return next, nil
}

// hasAncestor reports whether any ancestor of p is in set.
func hasAncestor(set map[string]bool, p string) bool {
	for a := path.Dir(p); a != "." && a != "/"; a = path.Dir(a) {
		if set[a] {
			return true
		}
	}
	return false
}

// ClaimOp marks op, as read from the queue, as running, so it isn't merged
// with or dropped. ErrNotFound means it is no longer queued: dropped or
// merged since it was read.
//
// The row must still be the same op, not just have the same ID: SQLite
// reuses the ID of the last row once it is deleted. An editor's save
// deletes a queued delete of the file and queues the new file's upload in
// its place, under that ID. Claiming by ID alone, the worker then ran the
// delete it had read, and finished it by deleting the upload's row: the
// file was deleted on the remote and its new version never sent (#86).
func (d *DB) ClaimOp(ctx context.Context, op *Op) error {
	res, err := d.db.ExecContext(ctx, `UPDATE outbox SET running = 1
		WHERE id = ? AND running = 0 AND op = ? AND coalesce(node_id, 0) = ? AND path = ? AND path2 = ? AND created_at = ?`,
		op.ID, op.Kind, op.NodeID, op.Path, op.Path2, timeToDB(op.Created))
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// TouchOp records that op id may have changed the remote (see Op.Touched).
func (d *DB) TouchOp(ctx context.Context, id int64) error {
	_, err := d.db.ExecContext(ctx, `UPDATE outbox SET touched = 1 WHERE id = ?`, id)
	return err
}

// FinishOp removes a completed op.
func (d *DB) FinishOp(ctx context.Context, id int64) error {
	_, err := d.db.ExecContext(ctx, `DELETE FROM outbox WHERE id = ?`, id)
	return err
}

// RetryOp records a failed attempt; the op runs again after notBefore.
func (d *DB) RetryOp(ctx context.Context, id int64, attempts int, notBefore time.Time, lastErr string) error {
	_, err := d.db.ExecContext(ctx, `UPDATE outbox SET running = 0, attempts = ?, not_before = ?, last_error = ? WHERE id = ?`,
		attempts, timeToDB(notBefore), lastErr, id)
	return err
}

// RetryBusyNow makes node nodeID's ops that are waiting after failing
// with lastErr due now.
func (d *DB) RetryBusyNow(ctx context.Context, nodeID int64, lastErr string) error {
	_, err := d.db.ExecContext(ctx, `UPDATE outbox SET not_before = ? WHERE node_id = ? AND running = 0 AND last_error = ?`,
		timeToDB(time.Time{}), nodeID, lastErr)
	return err
}

// RetryFailedNow makes every op that failed due now (at start-up),
// however far into its backoff, keeping its attempts. Ops that are only
// waiting for their debounce keep waiting.
func (d *DB) RetryFailedNow(ctx context.Context) error {
	_, err := d.db.ExecContext(ctx, `UPDATE outbox SET not_before = ? WHERE running = 0 AND last_error != ''`,
		timeToDB(time.Time{}))
	return err
}

// RetryAllNow makes every waiting op due now (Sync Now), however far into
// its backoff. It keeps the attempts, so an op that
// fails again waits as long as it did before.
func (d *DB) RetryAllNow(ctx context.Context) error {
	_, err := d.db.ExecContext(ctx, `UPDATE outbox SET not_before = ? WHERE running = 0`, timeToDB(time.Time{}))
	return err
}

// ResetRunning marks every op as not running (at start-up: whatever was
// running when the daemon stopped runs again).
func (d *DB) ResetRunning(ctx context.Context) error {
	_, err := d.db.ExecContext(ctx, `UPDATE outbox SET running = 0 WHERE running = 1`)
	return err
}

// Outbox returns every queued op, in order.
func (d *DB) Outbox(ctx context.Context) ([]*Op, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT `+opCols+` FROM outbox ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Op
	for rows.Next() {
		o, err := scanOp(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// OutboxLen counts the queued and running ops.
func (d *DB) OutboxLen(ctx context.Context) (int, error) {
	var n int
	err := d.db.QueryRowContext(ctx, `SELECT count(*) FROM outbox`).Scan(&n)
	return n, err
}

// HasUpload reports whether an upload for the node is queued or running.
func (d *DB) HasUpload(ctx context.Context, nodeID int64) (bool, error) {
	var n int
	err := d.db.QueryRowContext(ctx, `SELECT count(*) FROM outbox WHERE node_id = ? AND op = 'upload'`, nodeID).Scan(&n)
	return n > 0, err
}

// Touching reports whether any queued or running op's path or destination
// is p, above p or below p: the remote may not yet (or no longer) show
// what the local tree has there.
func (t *Tx) Touching(p string) (bool, error) {
	var n int
	err := t.tx.QueryRowContext(t.ctx, `SELECT count(*) FROM outbox WHERE `+touching,
		sql.Named("p", p)).Scan(&n)
	return n > 0, err
}

// OthersTouching counts queued ops, other than nodeID's own, whose path or
// destination is p, above p or below p.
func (t *Tx) OthersTouching(p string, nodeID int64) (int, error) {
	var n int
	err := t.tx.QueryRowContext(t.ctx, `SELECT count(*) FROM outbox WHERE `+touching+`
		AND coalesce(node_id, 0) != :n`, sql.Named("p", p), sql.Named("n", nodeID)).Scan(&n)
	return n, err
}
