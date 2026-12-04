package space

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/PaulTrampert/fetchmount/internal/backing"
	"github.com/PaulTrampert/fetchmount/internal/node"
	"github.com/PaulTrampert/fetchmount/internal/store"
)

var mt = time.Unix(1700000000, 0)

type env struct {
	db *store.DB
	m  *node.Manager
	h  *fakeHydrator
}

// fakeHydrator "downloads" a stub as size bytes of 'x', or fails for
// names in fail.
type fakeHydrator struct {
	m    *node.Manager
	db   *store.DB
	mu   sync.Mutex
	fail map[string]bool
	got  []string
}

func (h *fakeHydrator) Ensure(ctx context.Context, id int64) error {
	n, err := h.db.Get(ctx, id)
	if err != nil {
		return err
	}
	h.mu.Lock()
	h.got = append(h.got, n.Name)
	fail := h.fail[n.Name]
	h.mu.Unlock()
	if fail {
		return errors.New("broken")
	}
	if n.State != store.StateStub {
		return nil
	}
	f, rel, err := h.m.CreateTemp(id)
	if err != nil {
		return err
	}
	f.WriteString(strings.Repeat("x", int(n.Size)))
	return h.m.CommitHydration(ctx, id, f, rel, store.Version{Size: n.Size, MTime: mt})
}

func (h *fakeHydrator) calls() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string{}, h.got...)
}

// setup makes a tree: big/{1,2,3}.bin (10 bytes each), pin/{a,b}.bin (10
// bytes each).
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
	db.ApplyListing(ctx, store.RootID, []store.Entry{{Name: "big", Kind: store.KindDir}, {Name: "pin", Kind: store.KindDir}})
	for dname, names := range map[string][]string{"big": {"1.bin", "2.bin", "3.bin"}, "pin": {"a.bin", "b.bin"}} {
		d, _ := db.Lookup(ctx, store.RootID, dname)
		var es []store.Entry
		for _, n := range names {
			es = append(es, store.Entry{Name: n, Kind: store.KindFile, Size: 10, MTime: mt})
		}
		db.ApplyListing(ctx, d.ID, es)
	}
	root := filepath.Join(dir, "local")
	os.Mkdir(root, 0o755)
	back, err := backing.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { back.Close() })
	m := node.New(db, back, slog.New(slog.DiscardHandler))
	if err := m.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	return &env{db: db, m: m, h: &fakeHydrator{m: m, db: db, fail: map[string]bool{}}}
}

func (e *env) id(t *testing.T, p string) int64 {
	t.Helper()
	n, err := e.db.LookupPath(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	return n.ID
}

func (e *env) state(t *testing.T, p string) store.State {
	t.Helper()
	n, err := e.db.LookupPath(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	return n.State
}

func TestPinnedDownloads(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	k := New(Options{DB: e.db, Nodes: e.m, Hydrator: e.h})
	e.h.fail["b.bin"] = true
	if err := e.m.Pin(ctx, e.id(t, "pin"), true); err != nil {
		t.Fatal(err)
	}
	if err := k.downloadPinned(ctx); err != nil {
		t.Fatal(err)
	}
	if e.state(t, "pin/a.bin") != store.StateClean || e.state(t, "big/1.bin") != store.StateStub {
		t.Error("pinned folder not downloaded (only)")
	}
	// b.bin failed: it waits before the next try.
	if err := k.downloadPinned(ctx); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(e.h.calls(), ","); got != "a.bin,b.bin" && got != "b.bin,a.bin" {
		t.Errorf("downloads %s", got)
	}
	k.mu.Lock()
	k.retryAt[e.id(t, "pin/b.bin")] = time.Time{}
	k.mu.Unlock()
	e.h.fail["b.bin"] = false
	k.downloadPinned(ctx)
	if e.state(t, "pin/b.bin") != store.StateClean {
		t.Error("b.bin not downloaded on the retry")
	}
}

func TestMaxSize(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	for _, p := range []string{"big/1.bin", "big/2.bin", "big/3.bin", "pin/a.bin"} {
		if err := e.h.Ensure(ctx, e.id(t, p)); err != nil {
			t.Fatal(err)
		}
	}
	// Use order: 3, 1, 2 (oldest first).
	now := time.Now()
	e.db.SetAccessTimes(ctx, map[int64]time.Time{
		e.id(t, "big/3.bin"): now.Add(-3 * time.Hour), e.id(t, "big/1.bin"): now.Add(-2 * time.Hour),
		e.id(t, "big/2.bin"): now.Add(-time.Hour), e.id(t, "pin/a.bin"): now.Add(-4 * time.Hour),
	})
	e.m.Pin(ctx, e.id(t, "pin"), true)
	k := New(Options{DB: e.db, Nodes: e.m, Hydrator: e.h, MaxSize: 25, KeepRecent: 30 * time.Minute})
	ok, err := k.Enforce(ctx)
	if err != nil || !ok {
		t.Fatalf("enforce: %v %v (%s)", ok, err, k.Warning())
	}
	// 40 bytes, limit 25: the two least recently used unpinned files go.
	if e.state(t, "big/3.bin") != store.StateStub || e.state(t, "big/1.bin") != store.StateStub ||
		e.state(t, "big/2.bin") != store.StateClean || e.state(t, "pin/a.bin") != store.StateClean {
		t.Error("wrong files freed")
	}
	// Under 15 bytes, only pinned content and a recent file remain:
	// they are kept, with a warning.
	k.o.MaxSize = 5
	e.db.SetAccessTimes(ctx, map[int64]time.Time{e.id(t, "big/2.bin"): now})
	ok, err = k.Enforce(ctx)
	if err != nil || ok || !strings.Contains(k.Warning(), "cache.max_size") {
		t.Errorf("enforce over pinned content: %v %v %q", ok, err, k.Warning())
	}
	if e.state(t, "big/2.bin") != store.StateClean || e.state(t, "pin/a.bin") != store.StateClean {
		t.Error("a recent or pinned file was freed")
	}
	// Pinned downloads ignore max_size: no loop of freeing and fetching.
	e.m.Free(ctx, e.id(t, "pin/a.bin"), true)
	e.m.Pin(ctx, e.id(t, "pin"), true)
	k.downloadPinned(ctx)
	if e.state(t, "pin/a.bin") != store.StateClean || e.state(t, "pin/b.bin") != store.StateClean {
		t.Error("pinned files not downloaded over max_size")
	}
}

func TestMinFree(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	for _, p := range []string{"big/1.bin", "big/2.bin"} {
		e.h.Ensure(ctx, e.id(t, p))
	}
	e.db.SetAccessTimes(ctx, map[int64]time.Time{
		e.id(t, "big/1.bin"): time.Now().Add(-time.Hour), e.id(t, "big/2.bin"): time.Now().Add(-time.Hour),
	})
	// The "disk" has 100 bytes, minus what is downloaded.
	disk := func() (int64, error) {
		u, err := e.db.Usage(ctx)
		return 100 - u.Local, err
	}
	k := New(Options{DB: e.db, Nodes: e.m, Hydrator: e.h, MinFree: 85, DiskFree: disk, KeepRecent: time.Minute})
	if ok, err := k.Enforce(ctx); !ok || err != nil {
		t.Fatalf("enforce: %v %v", ok, err)
	}
	u, _ := e.db.Usage(ctx)
	if u.Local != 10 {
		t.Errorf("local %d after keeping 85 free of 100", u.Local)
	}
	// Pinned downloads stop when the disk would go below min_free, even
	// after freeing what may go.
	e.m.Pin(ctx, e.id(t, "pin"), true)
	k.downloadPinned(ctx)
	if e.state(t, "pin/a.bin") != store.StateClean || e.state(t, "pin/b.bin") != store.StateStub {
		t.Errorf("pinned downloads with no room: a %s, b %s", e.state(t, "pin/a.bin"), e.state(t, "pin/b.bin"))
	}
	if !strings.Contains(k.Warning(), "pinned") {
		t.Errorf("warning %q", k.Warning())
	}
}

func TestWarningText(t *testing.T) {
	for b, want := range map[int64]string{512: "512 B", 500 << 10: "500 KiB", 3 << 29: "1.5 GiB", 289*1024 + 300: "289 KiB"} {
		if got := human(b); got != want {
			t.Errorf("human(%d) = %q, want %q", b, got, want)
		}
	}
	for d, want := range map[time.Duration]string{10 * time.Minute: "10 minutes", 5 * time.Second: "5 seconds",
		time.Hour: "1 hour", 1500 * time.Millisecond: "1.5s"} {
		if got := span(d); got != want {
			t.Errorf("span(%v) = %q, want %q", d, got, want)
		}
	}
}
