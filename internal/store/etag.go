package store

import "context"

// Relistings is a mark for SetETags: how often ApplyListing has recorded a
// listing of a directory that was listed already.
func (d *DB) Relistings() uint64 { return d.relisted.Load() }

// SetETags records the ETags of directories, by node ID, up to which
// everything below them has been applied; "" forgets one. since is what
// Relistings returned before the first of the listings behind them was
// taken. If ApplyListing has recorded an extra listing since, it may have
// been older than those, so nothing is recorded; SetETags then reports
// false.
func (d *DB) SetETags(ctx context.Context, etags map[int64]string, since uint64) (bool, error) {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	// Transactions that write take turns from their start (_txlock), so an
	// ApplyListing after this one clears what this one records.
	if d.relisted.Load() != since {
		return false, nil
	}
	st, err := tx.PrepareContext(ctx, `UPDATE nodes SET folder_etag = nullif(?1, '')
		WHERE id = ?2 AND kind = 'dir' AND coalesce(folder_etag, '') != ?1`)
	if err != nil {
		return false, err
	}
	defer st.Close()
	for id, e := range etags {
		if _, err := st.ExecContext(ctx, e, id); err != nil {
			return false, err
		}
	}
	return true, tx.Commit()
}

// ExternalDirs returns the IDs of the directories on external storage whose
// parent isn't (Node.External).
func (d *DB) ExternalDirs(ctx context.Context) ([]int64, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT n.id FROM nodes n JOIN nodes p ON p.id = n.parent_id
		WHERE n.external != 0 AND n.kind = 'dir' AND p.external = 0 ORDER BY n.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}
