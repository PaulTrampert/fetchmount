package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"strconv"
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

// UsageEntry is how much space a node (a file, or everything below a
// directory) takes on this device, and of that how much is pinned and
// how much Free would release (UsageOf).
type UsageEntry struct {
	ID   int64
	Name string
	Dir  bool
	// Size is the full size of its files, downloaded or not.
	Size int64
	// Local is the size of its files whose content is local.
	Local int64
	// Pinned is the part of Local that is pinned.
	Pinned int64
	// Freeable is the part of Local that Free would release without
	// unpinning anything: clean files on the remote, neither local-only
	// nor pinned, that no outbox op touches. Open files aren't known
	// here, so they aren't left out.
	Freeable int64
	// PinnedMissing is the size of its pinned files not downloaded yet.
	PinnedMissing int64
	// Files counts its files (a file: 1), LocalFiles the downloaded ones.
	Files, LocalFiles int64
	// LastAccess is the last use of a downloaded file in it (zero if
	// none was recorded).
	LastAccess time.Time
}

// UsageOf adds up the space used below node id (UsageEntry): self for
// id itself (a file, or all of a directory), and one entry per direct
// child, most local bytes first, then by name. localOnly leaves out
// children with nothing downloaded; self is unaffected. touched holds
// last uses not yet written to the DB, which count as well.
//
// It is one statement, so the answer is a consistent snapshot. Each
// file's pin, remote path and outbox state are carried down from id
// rather than looked up per file: for 50k files below id it takes about
// 150 ms whether or not thousands of ops wait in the outbox
// (BenchmarkUsageOf), a folder of 1000 a few milliseconds.
func (d *DB) UsageOf(ctx context.Context, id int64, touched map[int64]time.Time, localOnly bool) (self UsageEntry, children []UsageEntry, err error) {
	tj, err := json.Marshal(touchedJSON(touched))
	if err != nil {
		return self, nil, err
	}
	rows, err := d.db.QueryContext(ctx, usageOf,
		sql.Named("id", id), sql.Named("root", RootID), sql.Named("touched", string(tj)), sql.Named("lo", localOnly))
	if err != nil {
		return self, nil, err
	}
	defer rows.Close()
	found := false
	for rows.Next() {
		var g int
		var e UsageEntry
		var access int64
		if err := rows.Scan(&g, &e.ID, &e.Name, &e.Dir, &e.Size, &e.Local, &e.Pinned, &e.Freeable,
			&e.PinnedMissing, &e.Files, &e.LocalFiles, &access); err != nil {
			return self, nil, err
		}
		e.LastAccess = timeFromDB(access)
		if g == 0 {
			self, found = e, true
		} else {
			children = append(children, e)
		}
	}
	if err := rows.Err(); err != nil {
		return self, nil, err
	}
	if !found {
		return self, nil, ErrNotFound
	}
	return self, children, nil
}

// touchedJSON turns last uses into a JSON object for json_each: node
// ID → time as stored.
func touchedJSON(touched map[int64]time.Time) map[string]int64 {
	out := make(map[string]int64, len(touched))
	for id, t := range touched {
		out[strconv.FormatInt(id, 10)] = timeToDB(t)
	}
	return out
}

// usageOf is UsageOf's query. up finds id's pin (as pinned does) and
// anc its remote path; down walks the subtree from id, carrying each
// node's pin, remote path and top: the direct child of id it is in (0
// for id itself). per adds up what each file counts for by top, and
// sums gives id's totals (g = 0, from the per rows) and the children's
// (g = 1).
//
// A file that would otherwise be freeable is kept if an outbox op
// touches it, as Free checks (Tx.Touching): an op at the file, above it
// or below it. Testing that per file would scan the outbox for each one,
// so it is worked out once: oppaths holds every op's path and
// destination, opprefix those and all their ancestors. down carries
// busy, an op at some node above (one of id's ancestors is checked
// once, below id each node's parent is looked up in oppaths), and a file
// is busy if that is set or its own path is in opprefix (an op at the
// file or below it, which happens when a file replaced a directory).
const usageOf = `
	WITH RECURSIVE
	up(id, parent_id, pinned, depth) AS (
	  SELECT id, parent_id, pinned, 0 FROM nodes WHERE id = :id
	  UNION ALL
	  SELECT n.id, n.parent_id, n.pinned, up.depth + 1 FROM nodes n JOIN up ON n.id = up.parent_id
	  WHERE up.pinned = 0
	),
	anc(id, parent_id, rname, depth) AS (
	  SELECT id, parent_id, coalesce(remote_name, name), 0 FROM nodes WHERE id = :id
	  UNION ALL
	  SELECT n.id, n.parent_id, coalesce(n.remote_name, n.name), anc.depth + 1 FROM nodes n JOIN anc ON n.id = anc.parent_id
	),
	touched(id, at) AS MATERIALIZED (
	  SELECT CAST(key AS INTEGER), value FROM json_each(:touched)
	),
	oppaths(p) AS MATERIALIZED (
	  SELECT path FROM outbox UNION SELECT path2 FROM outbox WHERE path2 != ''
	),
	opprefix(p) AS (
	  SELECT p FROM oppaths
	  UNION
	  SELECT rtrim(rtrim(p, replace(p, '/', '')), '/') FROM opprefix WHERE instr(p, '/') > 0
	),
	start(pin, rpath) AS MATERIALIZED (
	  SELECT coalesce((SELECT pinned FROM up WHERE pinned != 0 ORDER BY depth LIMIT 1), 0) = 1,
	    coalesce((SELECT group_concat(rname, '/' ORDER BY depth DESC) FROM anc WHERE id != :root), '')
	),
	down(id, top, kind, state, size, local_only, on_remote, last_access, pin, rpath, busy) AS (
	  SELECT n.id, 0, n.kind, n.state, n.size, n.local_only, n.on_remote, n.last_access, s.pin, s.rpath,
	    EXISTS (SELECT 1 FROM oppaths o WHERE substr(s.rpath, 1, length(o.p) + 1) = o.p || '/')
	  FROM nodes n, start s WHERE n.id = :id
	  UNION ALL
	  SELECT n.id, CASE d.top WHEN 0 THEN n.id ELSE d.top END, n.kind, n.state, n.size, n.local_only,
	    n.on_remote, n.last_access,
	    CASE n.pinned WHEN 1 THEN 1 WHEN -1 THEN 0 ELSE d.pin END,
	    CASE d.rpath WHEN '' THEN coalesce(n.remote_name, n.name) ELSE d.rpath || '/' || coalesce(n.remote_name, n.name) END,
	    d.busy OR d.rpath IN (SELECT p FROM oppaths)
	  FROM nodes n JOIN down d ON n.parent_id = d.id
	),
	per(top, size, local, pinned, freeable, missing, files, local_files, access) AS MATERIALIZED (
	  SELECT d.top,
	    sum(CASE WHEN d.kind = 'file' THEN d.size ELSE 0 END),
	    sum(CASE WHEN d.kind = 'file' AND d.state != 'stub' THEN d.size ELSE 0 END),
	    sum(CASE WHEN d.kind = 'file' AND d.state != 'stub' AND d.pin THEN d.size ELSE 0 END),
	    sum(CASE WHEN d.kind = 'file' AND d.state = 'clean' AND d.local_only = 0 AND d.on_remote = 1 AND NOT d.pin THEN
	      CASE WHEN d.busy OR d.rpath IN (SELECT p FROM opprefix) THEN 0 ELSE d.size END
	    ELSE 0 END),
	    sum(CASE WHEN d.kind = 'file' AND d.state = 'stub' AND d.local_only = 0 AND d.pin THEN d.size ELSE 0 END),
	    sum(d.kind = 'file'),
	    sum(d.kind = 'file' AND d.state != 'stub'),
	    max(CASE WHEN d.kind = 'file' AND d.state != 'stub' THEN max(d.last_access, coalesce(t.at, 0)) ELSE 0 END)
	  FROM down d LEFT JOIN touched t ON t.id = d.id
	  GROUP BY d.top
	),
	sums(g, id, size, local, pinned, freeable, missing, files, local_files, access) AS (
	  SELECT 0, :id, coalesce(sum(size), 0), coalesce(sum(local), 0), coalesce(sum(pinned), 0),
	    coalesce(sum(freeable), 0), coalesce(sum(missing), 0), coalesce(sum(files), 0),
	    coalesce(sum(local_files), 0), coalesce(max(access), 0)
	  FROM per
	  UNION ALL
	  SELECT 1, top, size, local, pinned, freeable, missing, files, local_files, access
	  FROM per WHERE top != 0 AND (NOT :lo OR local_files > 0)
	)
	SELECT s.g, s.id, n.name, n.kind = 'dir', s.size, s.local, s.pinned, s.freeable, s.missing,
	  s.files, s.local_files, s.access
	FROM sums s JOIN nodes n ON n.id = s.id
	ORDER BY s.g, s.local DESC, n.name`
