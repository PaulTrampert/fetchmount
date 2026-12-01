//go:build fuse

// These tests mount a real FUSE filesystem, so they need /dev/fuse and
// fusermount3. They run in the e2e VM (test/e2e), not on developer machines:
//
//	go test -tags fuse ./internal/frontend/fuse
package fuse

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/PaulTrampert/cloud-fs/internal/backing"
	"github.com/PaulTrampert/cloud-fs/internal/hydrate"
	nodemgr "github.com/PaulTrampert/cloud-fs/internal/node"
	"github.com/PaulTrampert/cloud-fs/internal/remote/remotetest"
	"github.com/PaulTrampert/cloud-fs/internal/store"
	"github.com/PaulTrampert/cloud-fs/internal/walker"
)

type env struct {
	mnt  string
	r    *remotetest.Fake
	db   *store.DB
	w    *walker.Walker
	mu   sync.Mutex
	down bool // all remote calls fail
	hang bool // all remote calls block until cancelled
}

func (e *env) setDown(v bool) { e.mu.Lock(); e.down = v; e.mu.Unlock() }
func (e *env) setHang(v bool) { e.mu.Lock(); e.hang = v; e.mu.Unlock() }

// mount builds a fake remote, walks it fully (unless walk is false), and
// mounts it.
func mount(t *testing.T, walk bool) *env {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	if testing.Verbose() {
		log = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	dir := t.TempDir()
	e := &env{mnt: filepath.Join(dir, "mnt"), r: remotetest.New()}
	os.Mkdir(e.mnt, 0o755)
	e.r.AddFile("hello.txt", "hello, world\n")
	e.r.AddFile("docs/report.md", "# Report\n")
	e.r.AddFile("docs/deep/er/file.bin", strings.Repeat("0123456789", 100000))
	e.r.AddDir("empty")
	e.r.Fault = func(ctx context.Context, op, p string) error {
		e.mu.Lock()
		down, hang := e.down, e.hang
		e.mu.Unlock()
		if down {
			return errors.New("network is unreachable")
		}
		if hang {
			<-ctx.Done()
			return ctx.Err()
		}
		return nil
	}

	db, err := store.Open(filepath.Join(dir, "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	e.db = db
	ctx, cancel := context.WithCancel(context.Background())
	db.EnsureRoot(ctx, time.Unix(1700000000, 0))
	back, err := backing.Open(e.mnt)
	if err != nil {
		t.Fatal(err)
	}
	nodes := nodemgr.New(db, back, log)
	e.w = walker.New(db, e.r, 4, log)
	e.w.OnListed = nodes.Materialize
	e.w.Backoff = func(int) time.Duration { return 10 * time.Millisecond }
	if walk {
		e.w.Start(ctx)
		select {
		case <-e.w.Done():
		case <-time.After(10 * time.Second):
			t.Fatal("walk timed out")
		}
	}
	h := hydrate.New(db, e.r, nodes, 300*time.Millisecond, log)
	f, err := Mount(e.mnt, Options{
		DB: db, Lister: e.w, Hydrator: h, Nodes: nodes, Log: log,
		ListWait: 2 * time.Second, FsName: "cloudfs:test",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := f.Unmount(); err != nil {
			t.Errorf("unmount: %v", err)
		}
		cancel()
		back.Close()
		db.Close()
	})
	return e
}

func (e *env) p(rel string) string { return filepath.Join(e.mnt, rel) }

func xattr(t *testing.T, path string) string {
	t.Helper()
	buf := make([]byte, 64)
	n, err := syscall.Getxattr(path, StatusXattr, buf)
	if err != nil {
		t.Fatalf("getxattr %s: %v", path, err)
	}
	return string(buf[:n])
}

func tree(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		if d.IsDir() {
			rel += "/"
		}
		out = append(out, rel)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(out)
	return out
}

var wantTree = []string{"./", "docs/", "docs/deep/", "docs/deep/er/", "docs/deep/er/file.bin", "docs/report.md", "empty/", "hello.txt"}

func TestTreeAndStat(t *testing.T) {
	e := mount(t, true)
	if got := tree(t, e.mnt); strings.Join(got, " ") != strings.Join(wantTree, " ") {
		t.Errorf("tree = %v", got)
	}
	var st syscall.Stat_t
	if err := syscall.Stat(e.p("docs/deep/er/file.bin"), &st); err != nil {
		t.Fatal(err)
	}
	if st.Size != 1000000 || st.Blocks != 0 || st.Mode&0o777 != 0o644 || st.Uid != uint32(os.Getuid()) {
		t.Errorf("stat = size %d blocks %d mode %o uid %d", st.Size, st.Blocks, st.Mode, st.Uid)
	}
	if st.Mtim.Sec != e.r.MTime().Unix() {
		t.Errorf("mtime = %d", st.Mtim.Sec)
	}
	if xattr(t, e.p("hello.txt")) != StatusCloudOnly || xattr(t, e.p("docs")) != StatusDir {
		t.Error("unexpected status xattr")
	}
	if _, err := os.Stat(e.p("nope")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("stat missing: %v", err)
	}
	var sfs syscall.Statfs_t
	if err := syscall.Statfs(e.mnt, &sfs); err != nil || sfs.Blocks == 0 {
		t.Errorf("statfs = %+v, %v", sfs, err)
	}
}

func TestReadHydrates(t *testing.T) {
	e := mount(t, true)
	// open+close alone doesn't download.
	f, err := os.Open(e.p("hello.txt"))
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	if n := e.r.Calls(remotetest.OpOpen, "hello.txt"); n != 0 {
		t.Errorf("open downloaded the file (%d calls)", n)
	}
	b, err := os.ReadFile(e.p("hello.txt"))
	if err != nil || string(b) != "hello, world\n" {
		t.Fatalf("read = %q, %v", b, err)
	}
	if xattr(t, e.p("hello.txt")) != StatusLocal {
		t.Error("status not local after read")
	}
	// The kernel's cached attributes are invalidated (asynchronously), so
	// st_blocks updates well before the 1 s attribute timeout.
	var st syscall.Stat_t
	for deadline := time.Now().Add(500 * time.Millisecond); ; {
		syscall.Stat(e.p("hello.txt"), &st)
		if st.Blocks != 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if st.Blocks == 0 {
		t.Error("hydrated file still reports 0 blocks")
	}
	// Large file, read at an offset; and via mmap.
	f, _ = os.Open(e.p("docs/deep/er/file.bin"))
	defer f.Close()
	buf := make([]byte, 10)
	if _, err := f.ReadAt(buf, 999990); err != nil || string(buf) != "0123456789" {
		t.Errorf("ReadAt = %q, %v", buf, err)
	}
	m, err := syscall.Mmap(int(f.Fd()), 0, 1000000, syscall.PROT_READ, syscall.MAP_SHARED)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(m[:20], []byte("01234567890123456789")) {
		t.Errorf("mmap = %q", m[:20])
	}
	syscall.Munmap(m)
	if n := e.r.Calls(remotetest.OpOpen, "docs/deep/er/file.bin"); n != 1 {
		t.Errorf("file.bin downloaded %d times", n)
	}
}

func TestReadOnly(t *testing.T) {
	e := mount(t, true)
	for _, err := range []error{
		func() error { _, err := os.OpenFile(e.p("hello.txt"), os.O_WRONLY, 0); return err }(),
		os.WriteFile(e.p("new.txt"), nil, 0o644),
		os.Mkdir(e.p("newdir"), 0o755),
		os.Remove(e.p("hello.txt")),
		os.Rename(e.p("hello.txt"), e.p("x.txt")),
	} {
		if !errors.Is(err, syscall.EROFS) {
			t.Errorf("write op err = %v, want EROFS", err)
		}
	}
}

// R8: with the remote unreachable, metadata and hydrated files still work
// and stubs fail fast.
func TestOffline(t *testing.T) {
	e := mount(t, true)
	if _, err := os.ReadFile(e.p("docs/report.md")); err != nil {
		t.Fatal(err)
	}
	e.setDown(true)
	start := time.Now()
	if got := tree(t, e.mnt); len(got) != len(wantTree) {
		t.Errorf("offline tree = %v", got)
	}
	if b, err := os.ReadFile(e.p("docs/report.md")); err != nil || string(b) != "# Report\n" {
		t.Errorf("hydrated read offline = %q, %v", b, err)
	}
	if _, err := os.ReadFile(e.p("hello.txt")); !errors.Is(err, syscall.EIO) {
		t.Errorf("stub read offline err = %v, want EIO", err)
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("offline operations took %v", d)
	}
	if xattr(t, e.p("hello.txt")) != StatusCloudOnly {
		t.Error("failed hydration changed status")
	}
	e.setDown(false)
	if b, err := os.ReadFile(e.p("hello.txt")); err != nil || string(b) != "hello, world\n" {
		t.Errorf("read after reconnect = %q, %v", b, err)
	}
}

// R8: a hung remote never blocks metadata or hydrated reads, and a stub read
// gives up after the no-progress timeout.
func TestHungRemote(t *testing.T) {
	e := mount(t, true)
	os.ReadFile(e.p("docs/report.md"))
	e.setHang(true)
	defer e.setHang(false)

	start := time.Now()
	for range 100 {
		if _, err := os.Stat(e.p("docs/deep/er/file.bin")); err != nil {
			t.Fatal(err)
		}
		if _, err := os.ReadDir(e.p("docs")); err != nil {
			t.Fatal(err)
		}
		if _, err := os.ReadFile(e.p("docs/report.md")); err != nil {
			t.Fatal(err)
		}
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("300 local operations took %v while the remote hung", d)
	}
	start = time.Now()
	if _, err := os.ReadFile(e.p("hello.txt")); !errors.Is(err, syscall.EIO) {
		t.Errorf("stub read err = %v", err)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("stub read took %v; the timeout is 300ms", d)
	}
}

// Browsing a directory before the walk reaches it lists it on demand.
func TestBrowseBeforeWalk(t *testing.T) {
	e := mount(t, false) // walker not started
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Read a deep file straight away: each level is looked up before the
	// background walk has listed it.
	if err := e.w.Start(ctx); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(e.p("docs/deep/er/file.bin"))
	if err != nil || len(b) != 1000000 {
		t.Fatalf("read deep file before walk: %d bytes, %v", len(b), err)
	}
}

// With the remote down before a directory was ever listed, lookups give up
// after ListWait instead of hanging.
func TestUnlistedOffline(t *testing.T) {
	e := mount(t, false)
	e.setDown(true)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.w.MaxAttempts = 1
	e.w.Start(ctx)
	start := time.Now()
	ents, err := os.ReadDir(e.mnt)
	if err != nil || len(ents) != 0 {
		t.Errorf("readdir = %v, %v", ents, err)
	}
	if _, err := os.Stat(e.p("hello.txt")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("stat = %v", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("took %v", d)
	}
}
