package store

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
	"time"
)

// openVersion returns the path of a database at schema version v.
func openVersion(t *testing.T, v int, fill string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "meta.db")
	db, err := sql.Open("sqlite", "file:"+p)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, m := range append(append([]string{}, migrations[:v]...), fmt.Sprintf("PRAGMA user_version = %d", v), fill) {
		if _, err := db.Exec(m); err != nil {
			t.Fatal(err)
		}
	}
	return p
}

// From the version before folder ETags, and from the one before locked
// folders, with data: everything is kept, and no folder has an ETag, so all
// are listed.
func TestMigrateToFolderETags(t *testing.T) {
	for v := 6; v <= 7; v++ {
		t.Run(fmt.Sprintf("from %d", v), func(t *testing.T) { testMigrateToFolderETags(t, v) })
	}
}

func testMigrateToFolderETags(t *testing.T, from int) {
	ctx := context.Background()
	locked := ""
	if from >= 7 {
		locked = `
		INSERT INTO nodes(id, parent_id, name, remote_name, remote_id, kind, state, mode, link, link_ext, locked)
		  VALUES(5, 1, 'Vault.glink', 'Vault', '80', 'file', 'clean', 292, 'v', '.glink', 1);`
	}
	p := openVersion(t, from, `
		INSERT INTO meta VALUES('remote', 'nc:');
		INSERT INTO nodes(id, parent_id, name, kind, state, mode, listed) VALUES(1, NULL, '', 'dir', 'clean', 493, 1);
		INSERT INTO nodes(id, parent_id, name, remote_id, kind, state, mode, listed) VALUES(2, 1, 'd', '77', 'dir', 'clean', 493, 1);
		INSERT INTO nodes(id, parent_id, name, remote_id, kind, state, mode, size, mtime, pinned, base_hash, base_size, remote_hash, remote_size, local_seq, local_sig)
		  VALUES(3, 2, 'f', '78', 'file', 'dirty', 420, 5, 1000, 1, 'sha1:a', 4, 'sha1:b', 6, 3, 'sig');
		INSERT INTO nodes(id, parent_id, name, remote_name, remote_id, kind, state, mode, link, link_ext)
		  VALUES(4, 1, 'Plan.gdoc', 'Plan.docx', '79', 'file', 'clean', 292, 'x', '.gdoc');
		INSERT INTO outbox(id, op, node_id, path, created_at) VALUES(1, 'upload', 3, 'd/f', 1);`+locked)
	d, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	var v int
	if err := d.db.QueryRow("PRAGMA user_version").Scan(&v); err != nil || v != len(migrations) {
		t.Errorf("schema version %d, %v", v, err)
	}
	dir, err := d.Get(ctx, 2)
	if err != nil || dir.RemoteID != "77" || !dir.Listed || dir.ETag != "" || dir.External {
		t.Errorf("folder %+v, %v", dir, err)
	}
	f, err := d.LookupPath(ctx, "d/f")
	if err != nil || f.ID != 3 || f.State != StateDirty || f.Size != 5 || f.Pin != 1 || f.Base.Hash != "sha1:a" ||
		f.Remote.Hash != "sha1:b" || f.LocalSeq != 3 || f.LocalSig != "sig" || !f.MTime.Equal(time.Unix(0, 1000)) {
		t.Errorf("file %+v, %v", f, err)
	}
	if l, err := d.Get(ctx, 4); err != nil || string(l.Link) != "x" || l.LinkExt != ".gdoc" || l.RemoteName != "Plan.docx" {
		t.Errorf("link %+v, %v", l, err)
	}
	if ls, err := d.Locked(ctx); err != nil || len(ls) != from-6 {
		t.Errorf("locked folders %v, %v", ls, err)
	} else if from >= 7 && (ls[0].ID != 5 || ls[0].RemoteName != "Vault" || string(ls[0].Link) != "v" || ls[0].External || ls[0].ETag != "") {
		t.Errorf("locked folder %+v", ls[0])
	}
	if ops, err := d.Outbox(ctx); err != nil || len(ops) != 1 || ops[0].Path != "d/f" {
		t.Errorf("outbox %v, %v", ops, err)
	}
	if r, _ := d.GetMeta(ctx, "remote"); r != "nc:" {
		t.Errorf("meta %q", r)
	}
	if ok, err := d.SetETags(ctx, map[int64]string{2: `"e"`}, d.Relistings()); err != nil || !ok {
		t.Errorf("SetETags: %v, %v", ok, err)
	}
	if dir, _ := d.Get(ctx, 2); dir.ETag != `"e"` {
		t.Errorf("ETag %q", dir.ETag)
	}
}

func TestSetETags(t *testing.T) {
	ctx := context.Background()
	d := openTest(t)
	put := func(dir int64, es ...Entry) {
		t.Helper()
		if err := d.Update(ctx, func(tx *Tx) error {
			for _, e := range es {
				if err := tx.PutEntry(dir, e); err != nil {
					return err
				}
			}
			return tx.MarkListed(dir)
		}); err != nil {
			t.Fatal(err)
		}
	}
	etag := func(name string) string {
		t.Helper()
		n, err := d.LookupPath(ctx, name)
		if err != nil {
			t.Fatal(err)
		}
		return n.ETag
	}
	put(RootID, Entry{Name: "a", Kind: KindDir, RemoteID: "1", ETag: "E"}, Entry{Name: "f", Kind: KindFile, RemoteID: "2"})
	if etag("a") != "" {
		t.Fatal("a listing recorded an ETag")
	}
	a, _ := d.LookupPath(ctx, "a")
	f, _ := d.LookupPath(ctx, "f")
	set := func(since uint64) bool {
		t.Helper()
		ok, err := d.SetETags(ctx, map[int64]string{a.ID: "E", f.ID: "E", 999: "E"}, since)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if !set(d.Relistings()) || etag("a") != "E" || etag("f") != "" {
		t.Fatalf("a %q, f %q", etag("a"), etag("f"))
	}
	put(RootID, Entry{Name: "a", Kind: KindDir, RemoteID: "1", ETag: "E2"})
	if etag("a") != "E" {
		t.Error("the same folder listed again lost its ETag")
	}
	put(RootID, Entry{Name: "a", Kind: KindDir, RemoteID: "3"})
	if etag("a") != "" {
		t.Error("another folder of the same name kept the ETag")
	}
	set(d.Relistings())
	put(RootID, Entry{Name: "a", Kind: KindDir, RemoteID: "3", External: true})
	if n, _ := d.LookupPath(ctx, "a"); n.ETag != "" || !n.External {
		t.Errorf("now external: %+v", n)
	}
	if ids, err := d.ExternalDirs(ctx); err != nil || len(ids) != 1 || ids[0] != a.ID {
		t.Errorf("external %v, %v", ids, err)
	}
	put(RootID, Entry{Name: "a", Kind: KindDir, RemoteID: "3"})

	// ApplyListing on a folder never listed changes no ETag above; on one
	// listed already it does, and voids what was read before.
	set(d.Relistings())
	put(a.ID, Entry{Name: "b", Kind: KindDir, RemoteID: "4"})
	b, _ := d.LookupPath(ctx, "a/b")
	since := d.Relistings()
	if err := d.ApplyListing(ctx, b.ID, nil); err != nil {
		t.Fatal(err)
	}
	if etag("a") != "E" || d.Relistings() != since {
		t.Error("a first listing voided the ETags")
	}
	if err := d.ApplyListing(ctx, b.ID, nil); err != nil {
		t.Fatal(err)
	}
	if etag("a") != "" || set(since) || etag("a") != "" {
		t.Error("a second listing didn't void the ETags")
	}
}
