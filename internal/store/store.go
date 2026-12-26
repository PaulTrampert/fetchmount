// Package store is the local metadata database (PLAN.md §7): one SQLite file
// in WAL mode per profile. Every FUSE metadata operation is answered from here
// and never from the network.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	_ "modernc.org/sqlite" // registers the "sqlite" driver
)

// RootID is the node ID (and FUSE inode number) of the mount root.
const RootID int64 = 1

// Kind is the node type.
type Kind string

// Node kinds.
const (
	KindFile Kind = "file"
	KindDir  Kind = "dir"
)

// State is a node's persisted sync state (PLAN.md §7). Transient states such
// as HYDRATING live only in memory, so a crash can't leave them behind.
type State string

// Persisted states. Conflicts are not a state: they are recorded in the
// conflicts table, and both versions are ordinary files (PLAN.md §9).
const (
	// StateStub: metadata only, content not downloaded.
	StateStub State = "stub"
	// StateClean: content local and equal to the base version (or, for a
	// local-only file, nothing to sync).
	StateClean State = "clean"
	// StateDirty: content local and changed since the base version; an
	// upload is queued in the outbox.
	StateDirty State = "dirty"
)

// ReservedName is the backing store's own directory at the root of the
// local target. A remote entry with this name at the root is not shown.
const ReservedName = ".fetchmount"

// FolderIconName is the root's .directory, which the daemon keeps for KDE:
// it gives the folder its icon (issue #64). It is local-only, like
// ReservedName, but only at the root: a .directory in a subfolder is the
// user's and syncs as any other file.
const FolderIconName = ".directory"

// Reserved reports whether name in directory dir belongs to fetchmount
// rather than to the synced tree: it is never uploaded, a remote entry of
// that name is not shown, and nothing can be created under it. Only names
// at the root are reserved.
func Reserved(dir int64, name string) bool {
	return dir == RootID && (name == ReservedName || name == FolderIconName)
}

// ErrNotFound is returned when a node doesn't exist.
var ErrNotFound = errors.New("store: node not found")

// Version identifies a remote version of a file's content.
type Version struct {
	Hash  string // backend hash ("type:value"), empty if unknown
	ETag  string // backend object ID / etag, empty if unknown
	Size  int64
	MTime time.Time
}

// Same reports whether a and b are the same version of a file's content:
// equal hashes when both are known (and of the same type), otherwise equal
// sizes and modification times no further apart than precision (the
// backend's mtime precision). ETags aren't compared: rclone gives object
// IDs, which survive content changes.
func (a Version) Same(b Version, precision time.Duration) bool {
	if a.Hash != "" && b.Hash != "" && hashType(a.Hash) == hashType(b.Hash) {
		return a.Hash == b.Hash
	}
	if a.Size != b.Size {
		return false
	}
	d := a.MTime.Sub(b.MTime)
	if d < 0 {
		d = -d
	}
	return d <= precision
}

// IsZero reports whether v records no version at all.
func (v Version) IsZero() bool { return v == Version{} }

func hashType(h string) string {
	for i := 0; i < len(h); i++ {
		if h[i] == ':' {
			return h[:i]
		}
	}
	return ""
}

// Node is one row of the nodes table.
type Node struct {
	ID         int64
	ParentID   int64 // 0 for the root
	Name       string
	RemoteName string // empty when equal to Name
	RemoteID   string
	Kind       Kind
	State      State
	// Pin is the node's own pin mark (PinInherit, PinPinned or
	// PinUnpinned); whether it is pinned depends on its ancestors too
	// (DB.Pinned).
	Pin        int
	Size       int64
	MTime      time.Time
	Mode       uint32 // permission bits only
	Base       Version
	Remote     Version
	LocalSeq   int64
	LastAccess time.Time
	// Listed is true for a directory once its full listing is in the DB.
	Listed bool
	// OnRemote is true when a remote object exists (or is about to, through
	// an already-running outbox op) at the node's remote path.
	OnRemote bool
	// LocalOnly marks a file whose name matches the ignore list: it lives
	// only in the local directory and is never synced.
	LocalOnly bool
	// LocalSig identifies the backing file as it was when last known to be
	// in sync (see backing.Sig). A different file at start-up means it was
	// edited while the daemon was down.
	LocalSig string
	// Link, if not nil, is the content of a link file: an item with no
	// content of its own, such as a Google Doc (PLAN.md §11.1), shown as a
	// small read-only file that the service generates.
	Link []byte
	// LinkExt is the end of a link file's local name that renames keep
	// (".gdoc"). Its remote name has an end of its own (".docx"): see
	// RemoteNameFor.
	LinkExt string
	// Locked marks a folder of the remote that never lists here: it can
	// only be opened in the service's web interface (#158). A file manager
	// would open a folder, which could only be shown empty, so the node is
	// a link file (Link, LinkExt), whose RemoteName is the folder's name.
	// It takes no changes. See Tx.Lock.
	Locked bool
	// ETag, for a directory, is the one its folder had on the remote when
	// everything below it was last known to be applied here (service.Item's
	// ETag; SetETags). "" if that isn't known.
	ETag string
	// External: the directory's ETag says nothing (service.Item).
	External bool
}

// Duplicate reports whether n is a file shown under a suffixed name
// because its folder on the remote has another of the same name (Drive
// allows that; PLAN.md §6). It's read by item ID, and can't be changed
// here: anything done by path would reach the other one.
func (n *Node) Duplicate() bool {
	return n.Kind == KindFile && n.RemoteName != "" && n.LinkExt == ""
}

// RemoteNameFor returns the remote name node n would have with local
// name name. A link file's local and remote names differ only in their
// ends (Plan.gdoc and Plan.docx), and so does the new pair; name must end
// with n.LinkExt.
func (n *Node) RemoteNameFor(name string) string {
	if n.LinkExt == "" {
		return name
	}
	stem := strings.TrimSuffix(n.Name, n.LinkExt)
	remoteEnd := strings.TrimPrefix(remoteNameOf(n), stem)
	return strings.TrimSuffix(name, n.LinkExt) + remoteEnd
}

func remoteNameOf(n *Node) string {
	if n.RemoteName != "" {
		return n.RemoteName
	}
	return n.Name
}

// IsDir reports whether the node is a directory.
func (n *Node) IsDir() bool { return n.Kind == KindDir }

// Entry is a remote directory entry, as produced by a listing.
type Entry struct {
	// Name is the entry's name on the remote.
	Name string
	// LocalName is its name in the local tree, if it differs (a link
	// file's extension).
	LocalName string
	Kind      Kind
	Size      int64
	MTime     time.Time
	RemoteID  string
	Hash      string
	// ETag, for a directory whose service gives one (service.Lister),
	// changes whenever anything below the directory does. External means
	// that can't be relied on: the directory is on storage that can change
	// without the service noticing. A listing records External, but not
	// ETag: that waits until everything below is applied (SetETags).
	ETag     string
	External bool
	// Link and LinkExt describe a link file (see Node).
	Link    []byte
	LinkExt string
}

// Local returns the entry's local name.
func (e Entry) Local() string {
	if e.LocalName != "" {
		return e.LocalName
	}
	return e.Name
}

// LockedEntry is the entry of folder n, on the remote, as the locked link
// file that stands for it (Node.Locked).
func (n *Node) LockedEntry(name, ext string, content []byte) Entry {
	mt := n.Remote.MTime
	if mt.IsZero() {
		mt = n.MTime
	}
	return Entry{Name: remoteNameOf(n), LocalName: name, Kind: KindFile, Size: int64(len(content)),
		MTime: mt, RemoteID: n.RemoteID, Link: content, LinkExt: ext}
}

// Version returns the content version the entry describes.
func (e Entry) Version() Version {
	return Version{Hash: e.Hash, ETag: e.RemoteID, Size: e.Size, MTime: e.MTime}
}

// DB is the metadata database.
type DB struct {
	db *sql.DB
	// relisted counts the listings ApplyListing recorded for directories
	// that were listed already (SetETags).
	relisted atomic.Uint64
}

// Default permission bits (PLAN.md §8.6).
const (
	DefaultFileMode uint32 = 0o644
	DefaultDirMode  uint32 = 0o755
)

// Open opens (creating if needed) the database at path and migrates it.
func Open(path string) (*DB, error) {
	q := url.Values{}
	for _, p := range []string{
		"journal_mode(WAL)",
		"synchronous(NORMAL)",
		"busy_timeout(10000)",
		"foreign_keys(ON)",
	} {
		q.Add("_pragma", p)
	}
	q.Set("_txlock", "immediate")
	sdb, err := sql.Open("sqlite", "file:"+path+"?"+q.Encode())
	if err != nil {
		return nil, err
	}
	d := &DB{db: sdb}
	if err := d.migrate(context.Background()); err != nil {
		sdb.Close()
		return nil, err
	}
	return d, nil
}

// Close closes the database.
func (d *DB) Close() error { return d.db.Close() }

var migrations = []string{
	// 1: initial schema.
	`CREATE TABLE meta(key TEXT PRIMARY KEY, value TEXT NOT NULL);
	 CREATE TABLE nodes(
	   id           INTEGER PRIMARY KEY,
	   parent_id    INTEGER REFERENCES nodes(id) ON DELETE CASCADE,
	   name         TEXT NOT NULL,
	   remote_name  TEXT,
	   remote_id    TEXT,
	   kind         TEXT NOT NULL CHECK(kind IN ('file','dir','symlink')),
	   state        TEXT NOT NULL,
	   pinned       INTEGER NOT NULL DEFAULT 0,
	   size         INTEGER NOT NULL DEFAULT 0,
	   mtime        INTEGER NOT NULL DEFAULT 0,
	   mode         INTEGER NOT NULL,
	   base_hash    TEXT, base_etag TEXT, base_size INTEGER, base_mtime INTEGER,
	   remote_hash  TEXT, remote_etag TEXT, remote_size INTEGER, remote_mtime INTEGER,
	   local_seq    INTEGER NOT NULL DEFAULT 0,
	   last_access  INTEGER NOT NULL DEFAULT 0,
	   listed       INTEGER NOT NULL DEFAULT 0,
	   UNIQUE(parent_id, name)
	 );
	 CREATE INDEX nodes_unlisted ON nodes(id) WHERE kind = 'dir' AND listed = 0;`,
	// 2: writes (M1): node flags and the outbox.
	`ALTER TABLE nodes ADD COLUMN on_remote INTEGER NOT NULL DEFAULT 1;
	 ALTER TABLE nodes ADD COLUMN local_only INTEGER NOT NULL DEFAULT 0;
	 ALTER TABLE nodes ADD COLUMN local_sig TEXT;
	 CREATE INDEX nodes_state ON nodes(state) WHERE state != 'stub';
	 CREATE TABLE outbox(
	   id          INTEGER PRIMARY KEY,
	   op          TEXT NOT NULL CHECK(op IN ('upload','mkdir','move','delete','rmdir')),
	   node_id     INTEGER,             -- upload/mkdir: the node (no FK: it may be gone)
	   path        TEXT NOT NULL,       -- remote path, captured when queued
	   path2       TEXT NOT NULL DEFAULT '', -- move: destination
	   is_dir      INTEGER NOT NULL DEFAULT 0,
	   running     INTEGER NOT NULL DEFAULT 0,
	   attempts    INTEGER NOT NULL DEFAULT 0,
	   not_before  INTEGER NOT NULL DEFAULT 0,
	   last_error  TEXT NOT NULL DEFAULT '',
	   created_at  INTEGER NOT NULL
	 );
	 CREATE INDEX outbox_node ON outbox(node_id);`,
	// 3: remote changes and conflicts (M2).
	`ALTER TABLE outbox ADD COLUMN expect_hash  TEXT NOT NULL DEFAULT '';
	 ALTER TABLE outbox ADD COLUMN expect_size  INTEGER NOT NULL DEFAULT -1; -- -1: nothing expected
	 ALTER TABLE outbox ADD COLUMN expect_mtime INTEGER NOT NULL DEFAULT 0;
	 ALTER TABLE outbox ADD COLUMN touched INTEGER NOT NULL DEFAULT 0;
	 CREATE TABLE conflicts(
	   id          INTEGER PRIMARY KEY,
	   kind        TEXT NOT NULL CHECK(kind IN ('both-changed','remote-deleted','local-deleted')),
	   node_id     INTEGER NOT NULL DEFAULT 0, -- the file at path (no FK: it may go)
	   copy_id     INTEGER NOT NULL DEFAULT 0, -- the conflict copy, if one was made
	   path        TEXT NOT NULL,              -- local paths when detected
	   copy_path   TEXT NOT NULL DEFAULT '',
	   remote_json TEXT NOT NULL DEFAULT '',   -- the remote version that conflicted
	   created_at  INTEGER NOT NULL,
	   resolved_at INTEGER NOT NULL DEFAULT 0,
	   resolution  TEXT NOT NULL DEFAULT ''
	 );
	 CREATE INDEX conflicts_node ON conflicts(node_id) WHERE resolved_at = 0;
	 CREATE INDEX conflicts_copy ON conflicts(copy_id) WHERE resolved_at = 0;`,
	// 4: space management (M7a). The pinned and last_access columns were
	// there from the start; pinned now also takes -1 (see PinUnpinned).
	`CREATE INDEX nodes_pinned ON nodes(pinned) WHERE pinned != 0;
	 CREATE INDEX nodes_lru ON nodes(last_access) WHERE kind = 'file' AND state = 'clean';`,
	// 5: change feeds by item ID (M7b): nodes are found by remote_id.
	`CREATE INDEX nodes_remote_id ON nodes(remote_id) WHERE remote_id IS NOT NULL AND remote_id != '';`,
	// 6: link files (M7b, PLAN.md §11.1): their generated content, and
	// the end of the local name that renames keep.
	`ALTER TABLE nodes ADD COLUMN link BLOB;
	 ALTER TABLE nodes ADD COLUMN link_ext TEXT;`,
	// 7: folders that open only in the service's web interface (#158).
	`ALTER TABLE nodes ADD COLUMN locked INTEGER NOT NULL DEFAULT 0;`,
	// 8: polling by folder ETag (#162). Existing folders have no ETag, so
	// the first full listing fills them in.
	`ALTER TABLE nodes ADD COLUMN folder_etag TEXT;
	 ALTER TABLE nodes ADD COLUMN external INTEGER NOT NULL DEFAULT 0;
	 CREATE INDEX nodes_external ON nodes(id) WHERE external != 0;`,
}

func (d *DB) migrate(ctx context.Context) error {
	var v int
	if err := d.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&v); err != nil {
		return fmt.Errorf("store: %w", err)
	}
	if v > len(migrations) {
		return fmt.Errorf("store: database schema %d is newer than this program (%d)", v, len(migrations))
	}
	for i := v; i < len(migrations); i++ {
		tx, err := d.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, migrations[i]); err != nil {
			tx.Rollback()
			return fmt.Errorf("store: migration %d: %w", i+1, err)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", i+1)); err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

// EnsureRoot creates the root directory node if it doesn't exist.
func (d *DB) EnsureRoot(ctx context.Context, mtime time.Time) error {
	_, err := d.db.ExecContext(ctx,
		`INSERT OR IGNORE INTO nodes(id, parent_id, name, kind, state, mtime, mode)
		 VALUES(?, NULL, '', 'dir', 'clean', ?, ?)`,
		RootID, timeToDB(mtime), DefaultDirMode)
	return err
}

const nodeCols = `id, coalesce(parent_id, 0), name, coalesce(remote_name, ''), coalesce(remote_id, ''),
	kind, state, pinned, size, mtime, mode,
	coalesce(base_hash, ''), coalesce(base_etag, ''), coalesce(base_size, 0), coalesce(base_mtime, 0),
	coalesce(remote_hash, ''), coalesce(remote_etag, ''), coalesce(remote_size, 0), coalesce(remote_mtime, 0),
	local_seq, last_access, listed, on_remote, local_only, coalesce(local_sig, ''), link, coalesce(link_ext, ''), locked,
	coalesce(folder_etag, ''), external`

type scanner interface{ Scan(...any) error }

func scanNode(s scanner) (*Node, error) {
	var n Node
	var mtime, bmtime, rmtime, access int64
	err := s.Scan(&n.ID, &n.ParentID, &n.Name, &n.RemoteName, &n.RemoteID,
		&n.Kind, &n.State, &n.Pin, &n.Size, &mtime, &n.Mode,
		&n.Base.Hash, &n.Base.ETag, &n.Base.Size, &bmtime,
		&n.Remote.Hash, &n.Remote.ETag, &n.Remote.Size, &rmtime,
		&n.LocalSeq, &access, &n.Listed, &n.OnRemote, &n.LocalOnly, &n.LocalSig, &n.Link, &n.LinkExt, &n.Locked,
		&n.ETag, &n.External)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	n.MTime, n.Base.MTime, n.Remote.MTime, n.LastAccess =
		timeFromDB(mtime), timeFromDB(bmtime), timeFromDB(rmtime), timeFromDB(access)
	return &n, nil
}

// querier is what *sql.DB and *sql.Tx have in common.
type querier interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// Get returns the node with the given ID.
func (d *DB) Get(ctx context.Context, id int64) (*Node, error) { return get(ctx, d.db, id) }

func get(ctx context.Context, q querier, id int64) (*Node, error) {
	return scanNode(q.QueryRowContext(ctx, `SELECT `+nodeCols+` FROM nodes WHERE id = ?`, id))
}

// ByRemoteID returns the nodes whose remote item ID is id (usually one;
// Drive can list an item in more than one place, through shortcuts).
func (d *DB) ByRemoteID(ctx context.Context, id string) ([]*Node, error) {
	return byRemoteID(ctx, d.db, id)
}

func byRemoteID(ctx context.Context, q querier, id string) ([]*Node, error) {
	if id == "" {
		return nil, nil
	}
	rows, err := q.QueryContext(ctx, `SELECT `+nodeCols+` FROM nodes WHERE remote_id = ? ORDER BY id`, id)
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

// SetRemoteID records the remote item ID of node id (the root's, which no
// listing gives).
func (d *DB) SetRemoteID(ctx context.Context, id int64, remoteID string) error {
	_, err := d.db.ExecContext(ctx, `UPDATE nodes SET remote_id = nullif(?, '') WHERE id = ?`, remoteID, id)
	return err
}

// Lookup returns the child of parent called name.
func (d *DB) Lookup(ctx context.Context, parent int64, name string) (*Node, error) {
	return lookup(ctx, d.db, parent, name)
}

func lookup(ctx context.Context, q querier, parent int64, name string) (*Node, error) {
	return scanNode(q.QueryRowContext(ctx,
		`SELECT `+nodeCols+` FROM nodes WHERE parent_id = ? AND name = ?`, parent, name))
}

// Children returns parent's children, ordered by name.
func (d *DB) Children(ctx context.Context, parent int64) ([]*Node, error) {
	return children(ctx, d.db, parent)
}

func children(ctx context.Context, q querier, parent int64) ([]*Node, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT `+nodeCols+` FROM nodes WHERE parent_id = ? ORDER BY name`, parent)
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

// LookupPath returns the node at local path p ("" is the root).
func (d *DB) LookupPath(ctx context.Context, p string) (*Node, error) {
	n, err := get(ctx, d.db, RootID)
	if err != nil {
		return nil, err
	}
	for p != "" {
		name, rest, _ := strings.Cut(p, "/")
		p = rest
		if name == "" || name == "." {
			continue
		}
		if n, err = lookup(ctx, d.db, n.ID, name); err != nil {
			return nil, err
		}
	}
	return n, nil
}

// RemotePath returns the node's path relative to the remote root, using
// remote names where they differ from local names. The root is "".
func (d *DB) RemotePath(ctx context.Context, id int64) (string, error) {
	return nodePath(ctx, d.db, id, true)
}

// LocalPath returns the node's path relative to the local target, using
// local names. The root is "".
func (d *DB) LocalPath(ctx context.Context, id int64) (string, error) {
	return nodePath(ctx, d.db, id, false)
}

func nodePath(ctx context.Context, q querier, id int64, remote bool) (string, error) {
	col, ncol := "name", "n.name"
	if remote {
		col, ncol = "coalesce(remote_name, name)", "coalesce(n.remote_name, n.name)"
	}
	rows, err := q.QueryContext(ctx, `
		WITH RECURSIVE up(id, parent_id, rname, depth) AS (
		  SELECT id, parent_id, `+col+`, 0 FROM nodes WHERE id = ?
		  UNION ALL
		  SELECT n.id, n.parent_id, `+ncol+`, up.depth + 1
		  FROM nodes n JOIN up ON n.id = up.parent_id
		)
		SELECT rname FROM up WHERE id != ? ORDER BY depth DESC`, id, RootID)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	path, found := "", false
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return "", err
		}
		if path != "" {
			path += "/"
		}
		path += name
		found = true
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if !found && id != RootID {
		if _, err := get(ctx, q, id); err != nil {
			return "", err
		}
	}
	return path, nil
}

// ApplyListing records the complete listing of directory dir in one
// transaction: new entries are inserted as stubs, existing entries get their
// remote metadata refreshed (stat fields too, for stubs), and dir is marked
// listed. Entries that disappeared are left alone; remote deletes are handled
// by the sync engine (M2). Reserved names at the root are skipped.
func (d *DB) ApplyListing(ctx context.Context, dir int64, entries []Entry) error {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var kind string
	var listed bool
	if err := tx.QueryRowContext(ctx, `SELECT kind, listed FROM nodes WHERE id = ?`, dir).Scan(&kind, &listed); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	if Kind(kind) != KindDir {
		return fmt.Errorf("store: ApplyListing on non-directory %d", dir)
	}

	ins, err := tx.PrepareContext(ctx, upsertEntry)
	if err != nil {
		return err
	}
	defer ins.Close()
	for _, e := range entries {
		if Reserved(dir, e.Name) {
			continue
		}
		if _, err := ins.ExecContext(ctx, entryArgs(dir, e)...); err != nil {
			return fmt.Errorf("store: insert %q: %w", e.Name, err)
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE nodes SET listed = 1 WHERE id = ?`, dir); err != nil {
		return err
	}
	if listed {
		// Someone else listed it meanwhile (the walker and the watcher, for
		// a new folder being opened), and this listing may be the older
		// one: what the ETags say was applied may just have been undone.
		if _, err := tx.ExecContext(ctx, `
			WITH RECURSIVE up(id) AS (
			  SELECT ?
			  UNION
			  SELECT n.parent_id FROM nodes n JOIN up ON n.id = up.id WHERE n.parent_id IS NOT NULL
			)
			UPDATE nodes SET folder_etag = NULL WHERE id IN (SELECT id FROM up)`, dir); err != nil {
			return err
		}
		d.relisted.Add(1)
	}
	return tx.Commit()
}

// upsertEntry inserts a remote entry as a new stub (or unlisted directory),
// or refreshes the remote metadata of the node already there (and its stat
// fields, for a stub). A link file and an ordinary file never take each
// other's place. Arguments: entryArgs.
const upsertEntry = `
	INSERT INTO nodes(parent_id, name, remote_name, remote_id, kind, state, size, mtime, mode,
	                  remote_hash, remote_etag, remote_size, remote_mtime, link, link_ext, external)
	VALUES(?, ?, nullif(?, ''), nullif(?, ''), ?, ?, ?, ?, ?, nullif(?, ''), nullif(?, ''), ?, ?, ?, nullif(?, ''), ?)
	ON CONFLICT(parent_id, name) DO UPDATE SET
	  remote_id    = excluded.remote_id,
	  remote_hash  = excluded.remote_hash,
	  remote_etag  = excluded.remote_etag,
	  remote_size  = excluded.remote_size,
	  remote_mtime = excluded.remote_mtime,
	  link         = excluded.link,
	  link_ext     = excluded.link_ext,
	  folder_etag  = CASE WHEN nodes.remote_id IS excluded.remote_id AND nodes.external = excluded.external
	                      THEN nodes.folder_etag END, -- else it was another folder's
	  external     = excluded.external,
	  size  = CASE WHEN nodes.state = 'stub' THEN excluded.size  ELSE nodes.size  END,
	  mtime = CASE WHEN nodes.state IN ('stub') OR nodes.kind = 'dir' THEN excluded.mtime ELSE nodes.mtime END
	WHERE nodes.kind = excluded.kind AND (nodes.link IS NULL) = (excluded.link IS NULL)`

// LinkMode is the permission bits of a link file or a duplicate: neither
// can be written.
const LinkMode uint32 = 0o444

func entryArgs(dir int64, e Entry) []any {
	state, mode := StateStub, DefaultFileMode
	switch {
	case e.Kind == KindDir:
		state, mode = StateClean, DefaultDirMode
	case e.Link != nil, e.LocalName != "":
		mode = LinkMode
	}
	remoteName := ""
	if e.Local() != e.Name {
		remoteName = e.Name
	}
	mt := timeToDB(e.MTime)
	return []any{dir, e.Local(), remoteName, e.RemoteID, e.Kind, state, e.Size, mt, mode, e.Hash, "", e.Size, mt, e.Link, e.LinkExt, e.External}
}

// Locked returns the locked folders (Node.Locked).
func (d *DB) Locked(ctx context.Context) ([]*Node, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT `+nodeCols+` FROM nodes WHERE locked ORDER BY id`)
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

// UnlistedDirs returns the IDs of directories whose listing is not yet in the DB.
func (d *DB) UnlistedDirs(ctx context.Context) ([]int64, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT id FROM nodes WHERE kind = 'dir' AND listed = 0 ORDER BY id`)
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

// MarkHydrated records that a file's content is now local and equal to base.
func (d *DB) MarkHydrated(ctx context.Context, id int64, base Version) error {
	res, err := d.db.ExecContext(ctx, `
		UPDATE nodes SET state = 'clean', size = ?, mtime = ?,
		  base_hash = nullif(?, ''), base_etag = nullif(?, ''), base_size = ?, base_mtime = ?
		WHERE id = ? AND kind = 'file'`,
		base.Size, timeToDB(base.MTime), base.Hash, base.ETag, base.Size, timeToDB(base.MTime), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// MarkStub turns a file back into a stub (used when local content is lost).
func (d *DB) MarkStub(ctx context.Context, id int64) error {
	_, err := d.db.ExecContext(ctx, `UPDATE nodes SET state = 'stub', local_sig = NULL WHERE id = ? AND kind = 'file'`, id)
	return err
}

// FilesInState returns the IDs of all files in the given state.
func (d *DB) FilesInState(ctx context.Context, s State) ([]int64, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT id FROM nodes WHERE kind = 'file' AND state = ? ORDER BY id`, s)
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

// Stats summarises the tree.
type Stats struct {
	Files, Dirs, Stubs, Hydrated, Unlisted int64
	TotalSize, HydratedSize                int64
}

// Stats returns counts for status reporting and statfs.
func (d *DB) Stats(ctx context.Context) (Stats, error) {
	var s Stats
	err := d.db.QueryRowContext(ctx, `
		SELECT
		  coalesce(sum(kind = 'file'), 0),
		  coalesce(sum(kind = 'dir'), 0),
		  coalesce(sum(kind = 'file' AND state = 'stub'), 0),
		  coalesce(sum(kind = 'file' AND state != 'stub'), 0),
		  coalesce(sum(kind = 'dir' AND listed = 0), 0),
		  coalesce(sum(CASE WHEN kind = 'file' THEN size END), 0),
		  coalesce(sum(CASE WHEN kind = 'file' AND state != 'stub' THEN size END), 0)
		FROM nodes`).Scan(&s.Files, &s.Dirs, &s.Stubs, &s.Hydrated, &s.Unlisted, &s.TotalSize, &s.HydratedSize)
	return s, err
}

// GetMeta returns a value from the meta table ("" if missing).
func (d *DB) GetMeta(ctx context.Context, key string) (string, error) {
	var v string
	err := d.db.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

// SetMeta stores a value in the meta table.
func (d *DB) SetMeta(ctx context.Context, key, value string) error {
	return setMeta(ctx, d.db, key, value)
}

func setMeta(ctx context.Context, q querier, key, value string) error {
	_, err := q.ExecContext(ctx,
		`INSERT INTO meta(key, value) VALUES(?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		key, value)
	return err
}

func timeToDB(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixNano()
}

func timeFromDB(ns int64) time.Time {
	if ns == 0 {
		return time.Time{}
	}
	return time.Unix(0, ns)
}
