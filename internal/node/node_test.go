package node

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/PaulTrampert/fetchmount/internal/backing"
	"github.com/PaulTrampert/fetchmount/internal/store"
)

var quiet = slog.New(slog.DiscardHandler)

type env struct {
	db   *store.DB
	back *backing.Dir
	m    *Manager
	root string // the local directory (no mount in these tests)
}

var mt = time.Unix(1700000000, 0)

// setup creates a DB with a listed tree (a.txt, d/b.txt, d/e/) and a
// manager; it doesn't call Recover.
func setup(t *testing.T) *env {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	db.EnsureRoot(ctx, mt)
	db.ApplyListing(ctx, store.RootID, []store.Entry{
		{Name: "a.txt", Kind: store.KindFile, Size: 5, MTime: mt},
		{Name: "d", Kind: store.KindDir, MTime: mt},
	})
	d, _ := db.Lookup(ctx, store.RootID, "d")
	db.ApplyListing(ctx, d.ID, []store.Entry{
		{Name: "b.txt", Kind: store.KindFile, Size: 3, MTime: mt},
		{Name: "e", Kind: store.KindDir, MTime: mt},
	})
	root := filepath.Join(dir, "local")
	os.Mkdir(root, 0o755)
	back, err := backing.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { back.Close() })
	return &env{db: db, back: back, m: New(db, back, quiet), root: root}
}

func (e *env) id(t *testing.T, p string) int64 {
	t.Helper()
	cur := store.RootID
	for _, name := range strings.Split(p, "/") {
		n, err := e.db.Lookup(context.Background(), cur, name)
		if err != nil {
			t.Fatalf("lookup %s: %v", p, err)
		}
		cur = n.ID
	}
	return cur
}

func (e *env) state(t *testing.T, p string) store.State {
	t.Helper()
	n, err := e.db.Get(context.Background(), e.id(t, p))
	if err != nil {
		t.Fatal(err)
	}
	return n.State
}

func (e *env) isStub(p string) bool {
	st, err := e.back.Stat(p)
	return err == nil && backing.IsStub(st)
}

// hydrate simulates a download of content into p.
func (e *env) hydrate(t *testing.T, p, content string) {
	t.Helper()
	id := e.id(t, p)
	f, rel, err := e.m.CreateTemp(id)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString(content)
	if err := e.m.CommitHydration(context.Background(), id, f, rel, store.Version{Size: int64(len(content)), MTime: mt}); err != nil {
		t.Fatal(err)
	}
}

func TestRecoverCreatesStubsAndDirs(t *testing.T) {
	e := setup(t)
	if err := e.m.Recover(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"a.txt", "d/b.txt"} {
		if !e.isStub(p) {
			t.Errorf("%s is not a stub", p)
		}
	}
	if st, err := e.back.Stat("d/e"); err != nil || !backing.IsDir(st) {
		t.Errorf("d/e: %v", err)
	}
}

func TestMaterialize(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.m.Recover(ctx)
	d := e.id(t, "d")
	e.db.ApplyListing(ctx, d, []store.Entry{{Name: "new.txt", Kind: store.KindFile, Size: 1}})
	if err := e.m.Materialize(ctx, d); err != nil {
		t.Fatal(err)
	}
	if !e.isStub("d/new.txt") {
		t.Error("new listing entry not materialized")
	}
}

func TestCommitHydration(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.m.Recover(ctx)
	e.hydrate(t, "d/b.txt", "bee")
	b, err := os.ReadFile(filepath.Join(e.root, "d/b.txt"))
	if err != nil || string(b) != "bee" {
		t.Fatalf("content = %q, %v", b, err)
	}
	st, _ := e.back.Stat("d/b.txt")
	n, _ := e.db.Get(ctx, e.id(t, "d/b.txt"))
	if n.State != store.StateClean || n.LocalSig != backing.Sig(st) || st.Mode&0o777 != 0o644 ||
		st.Mtim.Sec != mt.Unix() {
		t.Errorf("node %+v, stat %+v", n, st)
	}
	if v, _ := e.db.GetMeta(ctx, metaJournal); v != "" {
		t.Errorf("journal not cleared: %q", v)
	}
	names, _ := os.ReadDir(filepath.Join(e.root, backing.TmpDir))
	if len(names) != 0 {
		t.Errorf("temp files left: %v", names)
	}

	// A download that lost the race (the file isn't a stub any more) is
	// discarded.
	id := e.id(t, "d/b.txt")
	f, rel, _ := e.m.CreateTemp(id)
	f.WriteString("stale")
	if err := e.m.CommitHydration(ctx, id, f, rel, store.Version{Size: 5}); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(e.root, "d/b.txt")); string(b) != "bee" {
		t.Errorf("stale download replaced content: %q", b)
	}
	if _, err := e.back.Stat(rel); !errors.Is(err, os.ErrNotExist) {
		t.Error("stale download left behind")
	}
}

func TestRecoverRevertsLostContent(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.m.Recover(ctx)
	e.hydrate(t, "a.txt", "hello")
	e.hydrate(t, "d/b.txt", "bee")
	os.Remove(filepath.Join(e.root, "a.txt"))
	if err := e.m.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	if e.state(t, "a.txt") != store.StateStub || !e.isStub("a.txt") {
		t.Error("missing content not reverted to a stub")
	}
	if e.state(t, "d/b.txt") != store.StateClean {
		t.Error("intact file changed state")
	}
}

// A crash after the DB commit but before the backing rename is finished by
// the journal replay.
func TestJournalReplay(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.m.Recover(ctx)
	id := e.id(t, "a.txt")
	f, rel, _ := e.m.CreateTemp(id)
	f.WriteString("hello")
	sig, _ := backing.Finish(f, 0o644, mt)
	// What CommitHydration does, minus the rename (the "crash").
	err := e.db.Update(ctx, func(tx *store.Tx) error {
		if err := tx.MarkHydrated(id, store.Version{Size: 5, MTime: mt}, sig); err != nil {
			return err
		}
		b, _ := json.Marshal(journal{Op: "rename", From: rel, To: "a.txt"})
		return tx.SetMeta(metaJournal, string(b))
	})
	if err != nil {
		t.Fatal(err)
	}
	m2 := New(e.db, e.back, quiet)
	if err := m2.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	f2, err := m2.OpenContent(ctx, id, os.O_RDONLY)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(f2)
	f2.Close()
	if string(b) != "hello" || e.state(t, "a.txt") != store.StateClean {
		t.Errorf("after replay: %q, %s", b, e.state(t, "a.txt"))
	}
	// Replaying again is harmless.
	if err := m2.do(journal{Op: "rename", From: rel, To: "a.txt"}); err != nil {
		t.Errorf("second replay: %v", err)
	}
}
