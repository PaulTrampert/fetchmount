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
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/hanwen/go-fuse/v2/fuse"
	"golang.org/x/sys/unix"

	"github.com/PaulTrampert/fetchmount/internal/backing"
	"github.com/PaulTrampert/fetchmount/internal/conn"
	"github.com/PaulTrampert/fetchmount/internal/hydrate"
	nodemgr "github.com/PaulTrampert/fetchmount/internal/node"
	"github.com/PaulTrampert/fetchmount/internal/nohydrate"
	"github.com/PaulTrampert/fetchmount/internal/outbox"
	"github.com/PaulTrampert/fetchmount/internal/remote"
	"github.com/PaulTrampert/fetchmount/internal/remote/remotetest"
	"github.com/PaulTrampert/fetchmount/internal/store"
	"github.com/PaulTrampert/fetchmount/internal/walker"
	"github.com/PaulTrampert/fetchmount/internal/watch"
)

type env struct {
	mnt   string
	r     *remotetest.Fake
	db    *store.DB
	w     *walker.Walker
	mon   *conn.Monitor
	nodes *nodemgr.Manager
	watch *watch.Watcher
	ob    *outbox.Worker
	mu    sync.Mutex
	down  bool // all remote calls fail
	hang  bool // all remote calls block until cancelled
	hung  int  // remote calls made while hang was set
	fsys  *FS
	polls atomic.Int32   // the watcher's full listings
	run   sync.WaitGroup // the goroutines started for the mount
	// blockInval, if set, keeps the changes it matches from reaching the
	// mount's invalidator, as if they had been dropped.
	blockInval func(nodemgr.Change) bool
}

func (e *env) setDown(v bool) { e.mu.Lock(); e.down = v; e.mu.Unlock() }
func (e *env) setHang(v bool) { e.mu.Lock(); e.hang = v; e.mu.Unlock() }

// mount builds a fake remote, walks it fully (unless walk is false), and
// mounts it.
func mount(t *testing.T, walk bool) *env { t.Helper(); return mountWith(t, walk, nil) }

// mountWith is mount, with opt (if set) changing the filesystem's options.
func mountWith(t *testing.T, walk bool, opt func(*Options)) *env {
	t.Helper()
	return mountTimeout(t, walk, opt, 10*time.Second)
}

// mountTimeout is mountWith, with timeout for the probe, and for a
// download or upload that makes no progress. Only a test of those
// timeouts makes it short: on a busy machine a short one can expire on a
// remote that answers (#86).
func mountTimeout(t *testing.T, walk bool, opt func(*Options), timeout time.Duration) *env {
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
			e.mu.Lock()
			e.hung++
			e.mu.Unlock()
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
	nodes.Host = "test"
	ig, _ := nodemgr.NewIgnore(nil)
	nodes.SetWriteOptions(nodemgr.WriteOptions{Debounce: 50 * time.Millisecond, MaxDirtyAge: time.Minute, Ignore: ig})
	e.mon = conn.New(conn.Options{
		Probe: func(ctx context.Context) error {
			_, err := e.r.List(ctx, "")
			return err
		},
		ProbeTimeout: timeout,
		MinBackoff:   20 * time.Millisecond,
		MaxBackoff:   50 * time.Millisecond,
		// Probes when kicked only, so a test knows which calls reach the
		// remote.
		IdleInterval: time.Hour,
		Log:          log,
	})
	e.run.Go(func() { e.mon.Run(ctx) })
	h := hydrate.New(db, e.r, nodes, timeout, log)
	h.Conn = e.mon
	ob := outbox.New(db, e.r, nodes, e.mon, timeout, log)
	ob.Backoff = func(int) time.Duration { return 20 * time.Millisecond }
	// Everything is wired, as the daemon does it, before anything starts
	// running: the race detector can't see that the mount's requests come
	// after a write that the test made before them (#86).
	nodes.OnEnqueue = ob.Wake
	nodes.OnChange = func(c nodemgr.Change) {
		e.mu.Lock()
		block, f := e.blockInval, e.fsys
		e.mu.Unlock()
		if f == nil || block != nil && block(c) {
			return // not mounted yet: nothing cached
		}
		f.Invalidate(c)
	}
	nodes.OnStale = h.Refresh
	e.watch = watch.New(watch.Options{DB: db, R: e.r, Nodes: nodes, Conn: e.mon, Log: log, PollInterval: time.Hour,
		AfterPoll: func(error) { e.polls.Add(1) }})
	ob.Relist = e.watch.Relist
	e.nodes, e.ob = nodes, ob
	e.run.Go(func() { ob.Run(ctx) })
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
	o := Options{
		DB: db, Lister: e.w, Hydrator: h, Nodes: nodes, Conn: e.mon, Log: log,
		ListWait: 2 * time.Second, FsName: "fetchmount:test",
	}
	if opt != nil {
		opt(&o)
	}
	f, err := Mount(e.mnt, o)
	if err != nil {
		t.Fatal(err)
	}
	e.mu.Lock()
	e.fsys = f
	e.mu.Unlock()
	if walk {
		e.run.Go(func() { e.watch.Run(ctx, e.w.Done()) })
	}
	t.Cleanup(func() {
		if err := f.Unmount(); err != nil {
			t.Errorf("unmount: %v", err)
		}
		// Everything that uses the DB has stopped before it is closed: a
		// connection still in use is closed later, and could leave files
		// in the test's directory as it is removed (#86).
		cancel()
		e.run.Wait()
		e.w.Wait()
		h.Wait()
		back.Close()
		db.Close()
	})
	return e
}

func (e *env) p(rel string) string { return filepath.Join(e.mnt, rel) }

// output runs cmd and returns its standard output (and its error output
// too if combined). It is started as fusermount is, while the invalidator
// has no file of the mount open (see FS.forkMu, #86).
func (e *env) output(cmd *exec.Cmd, combined bool) ([]byte, error) {
	var out bytes.Buffer
	cmd.Stdout = &out
	if combined {
		cmd.Stderr = &out
	}
	e.fsys.forkMu.Lock()
	err := cmd.Start()
	e.fsys.forkMu.Unlock()
	if err == nil {
		err = cmd.Wait()
	}
	return out.Bytes(), err
}

// waitConn kicks the monitor and waits for it to reach state want.
func (e *env) waitConn(t *testing.T, want conn.State) {
	t.Helper()
	e.mon.Kick()
	deadline := time.After(5 * time.Second)
	for {
		st, ch := e.mon.Watch()
		if st == want {
			return
		}
		select {
		case <-ch:
		case <-deadline:
			t.Fatalf("connectivity %v, want %v", st, want)
		}
	}
}

// eventually retries cond until it holds or 5 s pass.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for: %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// remoteHas reports whether the remote file p has content c.
func (e *env) remoteHas(p, c string) func() bool {
	return func() bool { got, ok := e.r.Content(p); return ok && got == c }
}

// A signal to the test process (the Go runtime preempts goroutines with
// SIGURG) interrupts a FUSE request in progress: the kernel tells the
// server, which cancels the request, and the call fails with EINTR, as it
// should. The os package's functions retry it; calls made directly must
// too (#86).
func noEINTR[T any](f func() (T, error)) (T, error) {
	for {
		v, err := f()
		if !errors.Is(err, syscall.EINTR) {
			return v, err
		}
	}
}

func getxattr(path, attr string, buf []byte) (int, error) {
	return noEINTR(func() (int, error) { return syscall.Getxattr(path, attr, buf) })
}

func listxattr(path string, buf []byte) (int, error) {
	return noEINTR(func() (int, error) { return syscall.Listxattr(path, buf) })
}

// stat is stat(2), for what os.Stat doesn't show (st_blocks). A failure
// ends the test: an ignored one leaves a zero Stat_t, which looks like a
// file with no blocks (#166).
func stat(t *testing.T, path string) syscall.Stat_t {
	t.Helper()
	st, err := noEINTR(func() (st syscall.Stat_t, err error) {
		err = syscall.Stat(path, &st)
		return st, err
	})
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	return st
}

func xattr(t *testing.T, path string) string {
	t.Helper()
	buf := make([]byte, 64)
	n, err := getxattr(path, StatusXattr, buf)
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
	st := stat(t, e.p("docs/deep/er/file.bin"))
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
	if _, err := noEINTR(func() (int, error) { return 0, syscall.Statfs(e.mnt, &sfs) }); err != nil || sfs.Blocks == 0 {
		t.Errorf("statfs = %+v, %v", sfs, err)
	}
}

func TestReadHydrates(t *testing.T) {
	var ns notifications
	e := mountWith(t, true, ns.hook)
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
	// st_blocks updates well before the 1 s attribute timeout. Once the
	// invalidation is sent, not after some time (#86).
	hello, _ := e.db.LookupPath(context.Background(), "hello.txt")
	if errno := ns.sent(t, "content", hello.ID, ""); errno != 0 {
		t.Errorf("invalidation: %v", errno)
	}
	if st := stat(t, e.p("hello.txt")); st.Blocks == 0 {
		t.Error("hydrated file still reports 0 blocks")
	}
	// Large file, read at an offset; and via mmap.
	f, _ = os.Open(e.p("docs/deep/er/file.bin"))
	buf := make([]byte, 10)
	if _, err := f.ReadAt(buf, 999990); err != nil || string(buf) != "0123456789" {
		t.Errorf("ReadAt = %q, %v", buf, err)
	}
	// Closed before the child starts. The child's exec closes the copy it
	// inherits, and that close waits for this process to answer a FLUSH.
	// Meanwhile the thread that forked is still waiting for the exec, and it
	// holds its P while it waits. With GOMAXPROCS=1 that is the only P, so
	// nothing can answer the FLUSH (#86).
	f.Close()
	// The mmap is read by another process: see TestMmapHelper.
	cmd := exec.Command(os.Args[0], "-test.run=^TestMmapHelper$")
	cmd.Env = append(os.Environ(), mmapHelperEnv+"="+e.p("docs/deep/er/file.bin"))
	if out, err := e.output(cmd, false); err != nil || !strings.HasPrefix(string(out), "01234567890123456789") {
		t.Errorf("mmap = %q, %v", out, err)
	}
	if n := e.r.Calls(remotetest.OpOpen, "docs/deep/er/file.bin"); n != 1 {
		t.Errorf("file.bin downloaded %d times", n)
	}
}

// foregroundRecorder records, for each node the mount asks to download,
// whether it asked with a foreground context.
type foregroundRecorder struct {
	Hydrator
	mu sync.Mutex
	fg map[int64]bool
}

func (r *foregroundRecorder) Ensure(ctx context.Context, id int64) error {
	r.mu.Lock()
	r.fg[id] = remote.IsForeground(ctx)
	r.mu.Unlock()
	return r.Hydrator.Ensure(ctx, id)
}

// A download for a read, or for a truncation that keeps part of a file,
// is one a program waits on: it gets the remote's next free slot ahead of
// background work (#137).
func TestReadDownloadsAreForeground(t *testing.T) {
	rec := &foregroundRecorder{fg: map[int64]bool{}}
	e := mountWith(t, true, func(o *Options) {
		rec.Hydrator = o.Hydrator
		o.Hydrator = rec
	})
	if _, err := os.ReadFile(e.p("hello.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(e.p("docs/report.md"), 3); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, rel := range []string{"hello.txt", "docs/report.md"} {
		n, err := e.db.LookupPath(ctx, rel)
		if err != nil {
			t.Fatal(err)
		}
		rec.mu.Lock()
		fg, asked := rec.fg[n.ID]
		rec.mu.Unlock()
		if !asked || !fg {
			t.Errorf("%s: download asked %v, foreground %v; want both", rel, asked, fg)
		}
	}
}

const mmapHelperEnv = "FETCHMOUNT_TEST_MMAP"

// TestMmapHelper is run as a child process by TestReadHydrates: it maps the
// file named by $FETCHMOUNT_TEST_MMAP and prints its first 20 bytes. A process
// must never fault in pages of its own FUSE mount: the page fault isn't a
// syscall, so the Go runtime can't stop the faulting thread, and if the
// READ handler's allocation starts a GC, stop-the-world waits for the fault
// while the fault waits for the READ (deadlock).
func TestMmapHelper(t *testing.T) {
	path := os.Getenv(mmapHelperEnv)
	if path == "" {
		t.Skip("run by TestReadHydrates")
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	m, err := syscall.Mmap(int(f.Fd()), 0, 1000000, syscall.PROT_READ, syscall.MAP_SHARED)
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout.Write(m[:20])
	syscall.Munmap(m)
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
	e.waitConn(t, conn.Online)
	if b, err := os.ReadFile(e.p("hello.txt")); err != nil || string(b) != "hello, world\n" {
		t.Errorf("read after reconnect = %q, %v", b, err)
	}
}

// R8: a hung remote never blocks metadata or hydrated reads, and a stub read
// gives up after the no-progress timeout.
func TestHungRemote(t *testing.T) {
	e := mountTimeout(t, true, nil, 300*time.Millisecond)
	// With timeouts this short, a busy machine can make the download fail.
	eventually(t, "report.md downloaded", func() bool { _, err := os.ReadFile(e.p("docs/report.md")); return err == nil })
	// The watcher's first full listing, after the walk, isn't the mount's.
	eventually(t, "first listing", func() bool { return e.polls.Load() > 0 })
	e.setHang(true)
	defer e.setHang(false)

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
	// Nothing waited for the remote, as nothing asked it: counted rather
	// than timed, which a busy machine can make slow (#86).
	e.mu.Lock()
	hung := e.hung
	e.mu.Unlock()
	if hung != 0 {
		t.Errorf("300 local operations made %d calls to the hung remote", hung)
	}
	start := time.Now()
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

func TestWriteNewFile(t *testing.T) {
	e := mount(t, true)
	if err := os.WriteFile(e.p("docs/new.txt"), []byte("brand new\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(e.p("docs/new.txt")); err != nil || string(b) != "brand new\n" {
		t.Errorf("read back = %q, %v", b, err)
	}
	st := stat(t, e.p("docs/new.txt"))
	if st.Size != 10 || st.Blocks == 0 || st.Mode&0o777 != 0o644 {
		t.Errorf("stat = %+v", st)
	}
	eventually(t, "upload", e.remoteHas("docs/new.txt", "brand new\n"))
	eventually(t, "status local", func() bool { return xattr(t, e.p("docs/new.txt")) == StatusLocal })
}

// Writing to a stub downloads it first; truncating it doesn't.
func TestModifyStubs(t *testing.T) {
	e := mount(t, true)
	f, err := os.OpenFile(e.p("hello.txt"), os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	if xattr(t, e.p("hello.txt")) != StatusCloudOnly {
		t.Error("opening for write hydrated the file")
	}
	if _, err := f.WriteString("more\n"); err != nil {
		t.Fatal(err)
	}
	if xattr(t, e.p("hello.txt")) != StatusPending {
		t.Errorf("status while open = %s", xattr(t, e.p("hello.txt")))
	}
	f.Close()
	eventually(t, "upload of appended file", e.remoteHas("hello.txt", "hello, world\nmore\n"))

	// O_TRUNC: no download at all.
	if err := os.WriteFile(e.p("docs/report.md"), []byte("# New report\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if n := e.r.Calls(remotetest.OpOpen, "docs/report.md"); n != 0 {
		t.Errorf("overwriting a stub downloaded it %d times", n)
	}
	eventually(t, "upload of overwritten stub", e.remoteHas("docs/report.md", "# New report\n"))

	// Writing in the middle of a stub keeps the rest.
	f, _ = os.OpenFile(e.p("docs/deep/er/file.bin"), os.O_WRONLY, 0)
	f.WriteAt([]byte("XX"), 10)
	f.Close()
	want := "0123456789XX" + strings.Repeat("0123456789", 100000)[12:]
	eventually(t, "upload of patched file", e.remoteHas("docs/deep/er/file.bin", want))
	if err := os.Truncate(e.p("docs/deep/er/file.bin"), 5); err != nil {
		t.Fatal(err)
	}
	eventually(t, "upload of truncated file", e.remoteHas("docs/deep/er/file.bin", "01234"))
}

func TestStructuralChanges(t *testing.T) {
	e := mount(t, true)
	steps := []error{
		os.Mkdir(e.p("new"), 0o755),
		os.WriteFile(e.p("new/a.txt"), []byte("a"), 0o644),
		os.Rename(e.p("hello.txt"), e.p("new/hello.txt")),
		os.Rename(e.p("docs"), e.p("new/docs")),
		os.Remove(e.p("new/docs/report.md")),
		os.Remove(e.p("empty")),
		os.Mkdir(e.p("gone"), 0o755),
		os.Remove(e.p("gone")),
	}
	for i, err := range steps {
		if err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
	}
	want := "./ new/ new/a.txt new/docs/ new/docs/deep/ new/docs/deep/er/ new/docs/deep/er/file.bin new/hello.txt"
	if got := strings.Join(tree(t, e.mnt), " "); got != want {
		t.Errorf("local tree = %s", got)
	}
	remoteWant := "new/ new/a.txt new/docs/ new/docs/deep/ new/docs/deep/er/ new/docs/deep/er/file.bin new/hello.txt"
	eventually(t, "remote tree "+remoteWant, func() bool { return strings.Join(e.r.Paths(), " ") == remoteWant })
	if c, _ := e.r.Content("new/hello.txt"); c != "hello, world\n" {
		t.Errorf("moved stub's content = %q", c)
	}
	// POSIX errors.
	for _, c := range []struct {
		err  error
		want syscall.Errno
	}{
		{os.Remove(e.p("new")), syscall.ENOTEMPTY},
		{os.Mkdir(e.p("new"), 0o755), syscall.EEXIST},
		{syscall.Rename(e.p("new/a.txt"), e.p("new/docs")), syscall.EISDIR}, // os.Rename checks this itself
		{os.Mkdir(e.p(".fetchmount"), 0o755), syscall.EPERM},
		{os.Link(e.p("new/a.txt"), e.p("new/b.txt")), syscall.EPERM},
	} {
		if !errors.Is(c.err, c.want) {
			t.Errorf("err = %v, want %v", c.err, c.want)
		}
	}
}

// The save sequences of common editors update the file in place on the
// remote, and their temporary files never get there.
func TestEditorSaves(t *testing.T) {
	e := mount(t, true)
	p := e.p("docs/report.md")
	os.ReadFile(p) // hydrate
	// A save is folded into one upload only if it is over within the
	// debounce. Here the debounce outlasts the test, and Sync Now ends it,
	// so the steps never race it, however slow they are (#86).
	ig, _ := nodemgr.NewIgnore(nil)
	e.nodes.SetWriteOptions(nodemgr.WriteOptions{Debounce: time.Hour, MaxDirtyAge: 2 * time.Hour, Ignore: ig})
	// Sync Now on every look: the kernel sends the release of a file
	// written through the mount after close returns, and the upload it
	// queues waits for the debounce again.
	synced := func(p, content string) func() bool {
		return func() bool {
			if err := e.ob.RetryNow(context.Background()); err != nil {
				t.Fatal(err)
			}
			return e.remoteHas(p, content)()
		}
	}
	// vim: swap file, probe file, rename to backup, write new, delete backup.
	os.WriteFile(e.p("docs/.report.md.swp"), []byte("swap"), 0o600)
	os.WriteFile(e.p("docs/4913"), nil, 0o644)
	os.Remove(e.p("docs/4913"))
	if err := os.Rename(p, p+"~"); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(p, []byte("# Report v2\n"), 0o644)
	os.Remove(p + "~")
	if xattr(t, e.p("docs/.report.md.swp")) != StatusLocalOnly {
		t.Error("swap file not local-only")
	}
	os.Remove(e.p("docs/.report.md.swp"))
	eventually(t, "vim save", synced("docs/report.md", "# Report v2\n"))

	// gedit: write a hidden temporary, rename it over the file.
	tmp := e.p("docs/.goutputstream-Q1W2E3")
	os.WriteFile(tmp, []byte("# Report v3\n"), 0o644)
	if err := os.Rename(tmp, p); err != nil {
		t.Fatal(err)
	}
	eventually(t, "gedit save", synced("docs/report.md", "# Report v3\n"))

	if n := e.r.Calls(remotetest.OpDelete, "docs/report.md"); n != 0 {
		t.Errorf("report.md deleted on the remote %d times", n)
	}
	for _, q := range e.r.Paths() {
		if strings.Contains(q, "swp") || strings.Contains(q, "4913") || strings.Contains(q, "~") || strings.Contains(q, "goutputstream") {
			t.Errorf("temporary file reached the remote: %s", q)
		}
	}
}

// R8 for writes: with the remote down, writes and structural changes work
// at local speed; they reach the remote once it is back.
func TestOfflineWrites(t *testing.T) {
	e := mount(t, true)
	os.ReadFile(e.p("docs/report.md"))
	e.setDown(true)
	e.waitConn(t, conn.Offline)
	start := time.Now()
	steps := []error{
		os.WriteFile(e.p("offline.txt"), []byte("written offline"), 0o644),
		os.WriteFile(e.p("docs/report.md"), []byte("edited offline"), 0o644),
		os.Rename(e.p("hello.txt"), e.p("docs/hello.txt")),
		os.Mkdir(e.p("docs/sub"), 0o755),
		os.Remove(e.p("empty")),
	}
	for i, err := range steps {
		if err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("offline changes took %v", d)
	}
	if b, _ := os.ReadFile(e.p("offline.txt")); string(b) != "written offline" {
		t.Errorf("read back = %q", b)
	}
	if xattr(t, e.p("offline.txt")) != StatusPending {
		t.Errorf("status = %s", xattr(t, e.p("offline.txt")))
	}
	time.Sleep(200 * time.Millisecond)
	if _, ok := e.r.Content("offline.txt"); ok {
		t.Fatal("reached the remote while it was down")
	}
	e.setDown(false)
	e.waitConn(t, conn.Online)
	eventually(t, "offline.txt uploaded", e.remoteHas("offline.txt", "written offline"))
	eventually(t, "report.md uploaded", e.remoteHas("docs/report.md", "edited offline"))
	eventually(t, "hello.txt moved", e.remoteHas("docs/hello.txt", "hello, world\n"))
	eventually(t, "docs/sub created", func() bool { return e.r.HasDir("docs/sub") })
	eventually(t, "empty removed", func() bool { return !e.r.HasDir("empty") })
	if _, ok := e.r.Content("hello.txt"); ok {
		t.Error("hello.txt still at its old path")
	}
}

func TestConnectivityXattr(t *testing.T) {
	e := mount(t, true)
	e.waitConn(t, conn.Online)
	buf := make([]byte, 32)
	n, err := getxattr(e.mnt, ConnectivityXattr, buf)
	if err != nil || string(buf[:n]) != "online" {
		t.Errorf("connectivity = %q, %v", buf[:n], err)
	}
	e.setDown(true)
	e.waitConn(t, conn.Offline)
	n, _ = getxattr(e.mnt, ConnectivityXattr, buf)
	if string(buf[:n]) != "offline" {
		t.Errorf("connectivity = %q", buf[:n])
	}
	if _, err := getxattr(e.p("hello.txt"), ConnectivityXattr, buf); !errors.Is(err, syscall.ENODATA) {
		t.Errorf("connectivity xattr on a file: %v", err)
	}
}

// The profile's state is on the root only, as Options.Profile says it.
func TestProfileXattr(t *testing.T) {
	var state atomic.Value
	state.Store("synced")
	e := mountWith(t, true, func(o *Options) {
		o.Profile = func(context.Context) (string, error) { return state.Load().(string), nil }
	})
	get := func(p string) (string, error) {
		buf := make([]byte, 32)
		n, err := getxattr(p, ProfileXattr, buf)
		if err != nil {
			return "", err
		}
		return string(buf[:n]), nil
	}
	if v, err := get(e.mnt); v != "synced" || err != nil {
		t.Errorf("profile = %q, %v", v, err)
	}
	state.Store("paused")
	if v, _ := get(e.mnt); v != "paused" {
		t.Errorf("profile after a change = %q", v)
	}
	if _, err := get(e.p("hello.txt")); !errors.Is(err, syscall.ENODATA) {
		t.Errorf("profile xattr on a file: %v", err)
	}
	if _, err := get(e.p("docs")); !errors.Is(err, syscall.ENODATA) {
		t.Errorf("profile xattr on a folder: %v", err)
	}
	buf := make([]byte, 256)
	n, err := listxattr(e.mnt, buf)
	if err != nil || !strings.Contains(string(buf[:n]), ProfileXattr+"\x00") {
		t.Errorf("listxattr on the root = %q, %v", buf[:n], err)
	}
	n, _ = listxattr(e.p("hello.txt"), buf)
	if strings.Contains(string(buf[:n]), ProfileXattr) {
		t.Errorf("listxattr on a file = %q", buf[:n])
	}
}

// The folder icon names are on the root only.
func TestFolderIconsXattr(t *testing.T) {
	e := mountWith(t, true, func(o *Options) { o.FolderIcons = "folder-onedrive folder-cloud folder-remote" })
	buf := make([]byte, 128)
	n, err := getxattr(e.mnt, FolderIconsXattr, buf)
	if err != nil || string(buf[:n]) != "folder-onedrive folder-cloud folder-remote" {
		t.Errorf("folder icons = %q, %v", buf[:n], err)
	}
	if _, err := getxattr(e.p("docs"), FolderIconsXattr, buf); !errors.Is(err, syscall.ENODATA) {
		t.Errorf("folder icons on a folder: %v", err)
	}
	// The root's list is longer than any one value.
	buf = make([]byte, 512)
	n, err = listxattr(e.mnt, buf)
	if err != nil || !strings.Contains(string(buf[:n]), FolderIconsXattr+"\x00") {
		t.Errorf("listxattr on the root = %q, %v", buf[:n], err)
	}
}

// Changes made on the remote by someone else show through the mount after
// a refresh, including new content of a file already read (and cached by
// the kernel).
func TestRemoteChanges(t *testing.T) {
	var ns notifications
	e := mountWith(t, true, ns.hook)
	ctx := context.Background()
	if b, err := os.ReadFile(e.p("hello.txt")); err != nil || string(b) != "hello, world\n" {
		t.Fatalf("read %q, %v", b, err)
	}
	hello, _ := e.db.LookupPath(ctx, "hello.txt")
	// The read's own invalidation (of st_blocks) isn't the one this waits
	// for below.
	ns.sent(t, "content", hello.ID, "")
	ns.reset()
	e.r.SetFile("hello.txt", "hello again, world\n", time.Unix(1800000000, 0))
	e.r.AddFile("docs/new.md", "new")
	e.r.Remove("docs/report.md")
	if err := e.watch.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	// Read as soon as the new version is in place, well within the
	// kernel's 1 s attribute timeout: only an invalidation of the page
	// cache (kept with FOPEN_KEEP_CACHE) makes the new content visible.
	// The invalidation is sent just after the swap, from another
	// goroutine: wait for it, not for the swap (#86).
	if errno := ns.sent(t, "content", hello.ID, ""); errno != 0 {
		t.Errorf("invalidation: %v", errno)
	}
	if b, err := os.ReadFile(e.p("hello.txt")); err != nil || string(b) != "hello again, world\n" {
		t.Errorf("read right after the swap: %q, %v (stale page cache?)", b, err)
	}
	if fi, err := os.Stat(e.p("hello.txt")); err != nil || fi.Size() != 19 {
		t.Errorf("stat after refresh: %v, %v", fi, err)
	}
	if xattr(t, e.p("hello.txt")) != StatusLocal {
		t.Error("refreshed file not local")
	}
	eventually(t, "new file listed, deleted file gone", func() bool {
		names := tree(t, e.p("docs"))
		return strings.Contains(strings.Join(names, " "), "new.md") && !strings.Contains(strings.Join(names, " "), "report.md")
	})
	if xattr(t, e.p("docs/new.md")) != StatusCloudOnly {
		t.Error("new remote file is not cloud-only")
	}
}

// The same file edited here (offline) and on the remote: both versions are
// kept, side by side, and nothing is lost.
func TestConflictThroughMount(t *testing.T) {
	e := mount(t, true)
	ctx := context.Background()
	os.ReadFile(e.p("hello.txt"))
	os.ReadDir(e.mnt)
	saw := inotifyWatch(t, e.mnt)
	e.setDown(true)
	e.waitConn(t, conn.Offline)
	if err := os.WriteFile(e.p("hello.txt"), []byte("my edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	e.r.SetFile("hello.txt", "their edit\n", time.Unix(1800000000, 0))
	e.setDown(false)
	e.waitConn(t, conn.Online)
	var cp string
	eventually(t, "conflict copy", func() bool {
		ents, _ := os.ReadDir(e.mnt)
		for _, x := range ents {
			if strings.HasPrefix(x.Name(), "hello (conflict test ") {
				cp = x.Name()
				return true
			}
		}
		return false
	})
	eventually(t, "both versions on the remote", func() bool {
		return e.remoteHas(cp, "my edit\n")() && e.remoteHas("hello.txt", "their edit\n")()
	})
	eventually(t, "their version at the original path", func() bool {
		b, _ := os.ReadFile(e.p("hello.txt"))
		return string(b) == "their edit\n"
	})
	if b, _ := os.ReadFile(e.p(cp)); string(b) != "my edit\n" {
		t.Errorf("copy %q", b)
	}
	if !saw(unix.IN_CREATE, cp) {
		t.Error("no IN_CREATE for the conflict copy")
	}
	for _, p := range []string{"hello.txt", cp} {
		if s := xattr(t, e.p(p)); s != StatusConflict {
			t.Errorf("%s status %s", p, s)
		}
	}
	cs, _ := e.db.Conflicts(ctx, false)
	if len(cs) != 1 {
		t.Fatalf("conflicts %+v", cs)
	}
	if err := e.nodes.Resolve(ctx, cs[0].ID, store.KeepLocal); err != nil {
		t.Fatal(err)
	}
	eventually(t, "my version in place", func() bool {
		b, _ := os.ReadFile(e.p("hello.txt"))
		_, err := os.Stat(e.p(cp))
		return string(b) == "my edit\n" && os.IsNotExist(err)
	})
	if !saw(unix.IN_DELETE, cp) {
		t.Error("no IN_DELETE for the conflict copy put in place")
	}
	eventually(t, "and on the remote", e.remoteHas("hello.txt", "my edit\n"))
	eventually(t, "copy gone from the remote", func() bool { _, ok := e.r.Content(cp); return !ok })
}

// Programs on the no-hydrate list get EIO on stubs, and don't download
// them; everyone else is unaffected, and downloaded files work for all.
func TestNoHydrate(t *testing.T) {
	filter, err := nohydrate.New([]string{"cat"})
	if err != nil {
		t.Fatal(err)
	}
	e := mountWith(t, true, func(o *Options) { o.NoHydrate = filter })
	out, err := e.output(exec.Command("cat", e.p("hello.txt")), true)
	if err == nil || !strings.Contains(string(out), "Input/output error") {
		t.Errorf("cat of a stub: %q, %v", out, err)
	}
	if n := e.r.Calls(remotetest.OpOpen, "hello.txt"); n != 0 {
		t.Errorf("refused read downloaded the file (%d calls)", n)
	}
	if xattr(t, e.p("hello.txt")) != StatusCloudOnly {
		t.Error("a refusal changed the status")
	}
	if b, err := os.ReadFile(e.p("hello.txt")); err != nil || string(b) != "hello, world\n" {
		t.Fatalf("read by another program = %q, %v", b, err)
	}
	if out, err := e.output(exec.Command("cat", e.p("hello.txt")), false); err != nil || string(out) != "hello, world\n" {
		t.Errorf("cat of a downloaded file = %q, %v", out, err)
	}
	// stat and xattrs never need content.
	if out, err := e.output(exec.Command("stat", e.p("docs/report.md")), true); err != nil {
		t.Errorf("stat: %s, %v", out, err)
	}
}

// inotifyWatch watches dir and returns a function that waits for an event
// with mask bit ev on name.
func inotifyWatch(t *testing.T, dir string) func(ev uint32, name string) bool {
	t.Helper()
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { unix.Close(fd) })
	if _, err := unix.InotifyAddWatch(fd, dir, unix.IN_CREATE|unix.IN_DELETE|unix.IN_MOVED_TO|unix.IN_MOVED_FROM|unix.IN_ATTRIB); err != nil {
		t.Fatal(err)
	}
	type event struct {
		mask uint32
		name string
	}
	var seen []event
	return func(ev uint32, name string) bool {
		deadline := time.Now().Add(5 * time.Second)
		for {
			for _, e := range seen {
				if e.mask&ev != 0 && e.name == name {
					return true
				}
			}
			if time.Now().After(deadline) {
				t.Logf("inotify events so far: %+v", seen)
				return false
			}
			buf := make([]byte, 4096)
			n, err := unix.Read(fd, buf)
			if err != nil {
				time.Sleep(20 * time.Millisecond)
				continue
			}
			for off := 0; off+unix.SizeofInotifyEvent <= n; {
				raw := (*unix.InotifyEvent)(unsafe.Pointer(&buf[off]))
				nb := buf[off+unix.SizeofInotifyEvent : off+unix.SizeofInotifyEvent+int(raw.Len)]
				seen = append(seen, event{raw.Mask, strings.TrimRight(string(nb), "\x00")})
				off += unix.SizeofInotifyEvent + int(raw.Len)
			}
		}
	}
}

// Entries that come or go on the remote raise inotify events, as a local
// create or unlink would: file managers watch folders with inotify, and
// FUSE has no notification that makes the kernel raise IN_CREATE.
func TestRemoteChangesInotify(t *testing.T) {
	e := mount(t, true)
	ctx := context.Background()
	// A file manager lists the folder before watching it.
	if _, err := os.ReadDir(e.p("docs")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(e.p("docs/report.md")); err != nil {
		t.Fatal(err)
	}
	saw := inotifyWatch(t, e.p("docs"))
	e.r.AddFile("docs/new.md", "new")
	e.r.AddDir("docs/newdir")
	e.r.Remove("docs/report.md")
	if err := e.watch.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if !saw(unix.IN_DELETE, "report.md") {
		t.Error("no IN_DELETE for a remote deletion")
	}
	if !saw(unix.IN_CREATE, "new.md") {
		t.Error("no IN_CREATE for a new remote file")
	}
	if !saw(unix.IN_CREATE, "newdir") {
		t.Error("no IN_CREATE for a new remote directory")
	}
	// The reveal changed nothing: the new file is still a stub with the
	// remote's content and size, and nothing went to the remote.
	if fi, err := os.Stat(e.p("docs/new.md")); err != nil || fi.Size() != 3 || fi.Mode().Perm() == 0o600 {
		t.Errorf("stat new.md: %v, %v", fi, err)
	}
	if xattr(t, e.p("docs/new.md")) != StatusCloudOnly {
		t.Error("revealing downloaded or changed the new file")
	}
	if b, err := os.ReadFile(e.p("docs/new.md")); err != nil || string(b) != "new" {
		t.Errorf("read new.md: %q, %v", b, err)
	}
	if fi, err := os.Stat(e.p("docs/newdir")); err != nil || !fi.IsDir() {
		t.Errorf("stat newdir: %v, %v", fi, err)
	}
	time.Sleep(500 * time.Millisecond) // past the outbox's debounce
	if n := e.r.Calls(remotetest.OpPut, "docs/new.md") + e.r.Calls(remotetest.OpMkdir, "docs/newdir"); n != 0 {
		t.Errorf("revealing sent %d changes to the remote", n)
	}
	if ops, _ := e.db.Outbox(ctx); len(ops) != 0 {
		t.Errorf("revealing queued %+v", ops)
	}
}

// A read-only open with O_NOATIME is a probe (GIO's content type sniffing,
// indexers, backup tools): it gets EIO on a stub rather than downloading
// it. Other opens, and probes of downloaded files, work as usual.
func TestProbeDoesNotHydrate(t *testing.T) {
	e := mount(t, true)
	read := func(flags int) (string, error) {
		fd, err := noEINTR(func() (int, error) { return unix.Open(e.p("hello.txt"), flags|unix.O_CLOEXEC, 0) })
		if err != nil {
			return "", err
		}
		defer unix.Close(fd)
		buf := make([]byte, 4096)
		n, err := noEINTR(func() (int, error) { return unix.Read(fd, buf) })
		if err != nil {
			return "", err
		}
		return string(buf[:n]), nil
	}
	if _, err := read(unix.O_RDONLY | unix.O_NOATIME); !errors.Is(err, syscall.EIO) {
		t.Errorf("probe of a stub: %v, want EIO", err)
	}
	if n := e.r.Calls(remotetest.OpOpen, "hello.txt"); n != 0 {
		t.Errorf("the probe downloaded the file (%d calls)", n)
	}
	if xattr(t, e.p("hello.txt")) != StatusCloudOnly {
		t.Error("a probe changed the status")
	}
	if b, err := read(unix.O_RDONLY); err != nil || b != "hello, world\n" {
		t.Fatalf("plain read: %q, %v", b, err)
	}
	if b, err := read(unix.O_RDONLY | unix.O_NOATIME); err != nil || b != "hello, world\n" {
		t.Errorf("probe of a downloaded file: %q, %v", b, err)
	}
}

func pinnedXattr(t *testing.T, path string) string {
	t.Helper()
	buf := make([]byte, 8)
	n, err := getxattr(path, PinnedXattr, buf)
	if err != nil {
		t.Fatalf("getxattr %s: %v", path, err)
	}
	return string(buf[:n])
}

// Freeing through the node manager while the file is open through the
// mount (PLAN.md §8.8): refused while open, and once freed the file is a
// stub again that downloads on the next read. Pinning shows in both
// xattrs.
func TestFreeAndPinThroughMount(t *testing.T) {
	e := mount(t, true)
	ctx := context.Background()
	b, err := os.ReadFile(e.p("docs/report.md"))
	if err != nil || string(b) != "# Report\n" {
		t.Fatalf("read = %q, %v", b, err)
	}
	n, err := e.db.LookupPath(ctx, "docs/report.md")
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(e.p("docs/report.md"))
	if err != nil {
		t.Fatal(err)
	}
	res, err := e.nodes.Free(ctx, n.ID, false)
	if err != nil || res.Files != 0 || len(res.Kept) != 1 || res.Kept[0].Reason != nodemgr.KeptOpen {
		t.Errorf("free while open: %+v %v", res, err)
	}
	// The kernel sends the release after close returns.
	f.Close()
	eventually(t, "free once closed", func() bool {
		res, err = e.nodes.Free(ctx, n.ID, false)
		if err != nil {
			t.Fatal(err)
		}
		return res.Files == 1
	})
	if st := xattr(t, e.p("docs/report.md")); st != StatusCloudOnly {
		t.Errorf("status after free %s", st)
	}
	eventually(t, "blocks of a freed file", func() bool {
		st := stat(t, e.p("docs/report.md"))
		return st.Blocks == 0 && st.Size == 9
	})
	// Opening a placeholder drops the kernel's cached pages, so the first
	// read downloads it even before the invalidator has (see
	// TestOpenDropsStubPages).
	calls := e.r.Calls(remotetest.OpOpen, "docs/report.md")
	if b, err = os.ReadFile(e.p("docs/report.md")); err != nil || string(b) != "# Report\n" {
		t.Fatalf("read after free = %q, %v", b, err)
	}
	if got := e.r.Calls(remotetest.OpOpen, "docs/report.md"); got != calls+1 {
		t.Errorf("read after free: %d downloads, want 1", got-calls)
	}

	d, _ := e.db.LookupPath(ctx, "docs")
	if err := e.nodes.Pin(ctx, d.ID, true); err != nil {
		t.Fatal(err)
	}
	if pinnedXattr(t, e.p("docs/deep/er/file.bin")) != "1" || pinnedXattr(t, e.p("hello.txt")) != "0" {
		t.Error("pinned xattr")
	}
	if st := xattr(t, e.p("docs/report.md")); st != StatusPinned {
		t.Errorf("status of a downloaded pinned file %s", st)
	}
	if st := xattr(t, e.p("docs/deep/er/file.bin")); st != StatusCloudOnly {
		t.Errorf("status of a pinned stub %s", st)
	}
}

// A file written through the mount counts as used when it is last
// closed, like one opened, and uploading it doesn't change that (#132):
// a new file, an editor's temporary file renamed over a synced one, and a
// file copied in with cp. So the size limit doesn't free the files just
// written first.
func TestLastUseOfWrittenFiles(t *testing.T) {
	e := mount(t, true)
	ctx := context.Background()
	h := e.fsys.opts.Hydrator
	// Downloaded without opening them, so no release can arrive late and
	// give them a use time after the writes below.
	ids := map[string]int64{}
	for _, rel := range []string{"hello.txt", "docs/report.md"} {
		n, err := e.db.LookupPath(ctx, rel)
		if err != nil {
			t.Fatal(err)
		}
		if err := h.Ensure(ctx, n.ID); err != nil {
			t.Fatal(err)
		}
		ids[rel] = n.ID
	}
	if err := e.nodes.FlushAccessTimes(ctx); err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond) // a clock with a coarse tick
	before := time.Now()

	// A new file.
	if err := os.WriteFile(e.p("docs/new.txt"), []byte("new\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// The editor pattern: a temporary file renamed over a synced one.
	tmp := e.p("docs/.goutputstream-Q1W2E3")
	if err := os.WriteFile(tmp, []byte("# Report v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, e.p("docs/report.md")); err != nil {
		t.Fatal(err)
	}
	// Copied in with cp.
	src := filepath.Join(t.TempDir(), "photo.jpg")
	if err := os.WriteFile(src, []byte("not really a photo"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := e.output(exec.Command("cp", src, e.p("docs/photo.jpg")), true); err != nil {
		t.Fatalf("cp: %v: %s", err, out)
	}
	// Written to the DB while the files may still be waiting to upload:
	// the upload mustn't reset it.
	if err := e.nodes.FlushAccessTimes(ctx); err != nil {
		t.Fatal(err)
	}
	written := map[string]string{
		"docs/new.txt":   "new\n",
		"docs/report.md": "# Report v2\n",
		"docs/photo.jpg": "not really a photo",
	}
	for rel, c := range written {
		eventually(t, "upload of "+rel, e.remoteHas(rel, c))
		eventually(t, rel+" synced", func() bool { return xattr(t, e.p(rel)) == StatusLocal })
	}
	// The kernel sends the release after close returns, so the close is
	// only known to be in by now: the upload is queued on it.
	after := time.Now()
	for rel := range written {
		n, err := e.db.LookupPath(ctx, rel)
		if err != nil {
			t.Fatal(err)
		}
		if n.State != store.StateClean {
			t.Errorf("%s: state %s", rel, n.State)
		}
		// At least the open from before the upload.
		if n.LastAccess.Before(before) {
			t.Errorf("%s: last use %v after the upload, before it was written (%v)", rel, n.LastAccess, before)
		}
	}
	if err := e.nodes.FlushAccessTimes(ctx); err != nil {
		t.Fatal(err)
	}
	for rel := range written {
		n, _ := e.db.LookupPath(ctx, rel)
		if n.LastAccess.Before(before) || n.LastAccess.After(after) {
			t.Errorf("%s: last use %v, want its close, between %v and %v", rel, n.LastAccess, before, after)
		}
		ids[rel] = n.ID
	}
	// Least recently used first: the file downloaded before the writes,
	// then the ones written.
	cands, err := e.db.Evictable(ctx, time.Now().Add(time.Hour), 10)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, c := range cands {
		p, _ := e.db.LocalPath(ctx, c.ID)
		got = append(got, p)
	}
	if len(cands) != 4 || cands[0].ID != ids["hello.txt"] {
		t.Errorf("evictable, least recently used first: %v", got)
	}
}

// A freed file whose pages are still in the kernel's page cache, because
// the invalidation sent when it was freed never reached the kernel, is
// still read through the daemon, and downloaded, on the next open: Open
// doesn't keep the cache of a placeholder.
func TestOpenDropsStubPages(t *testing.T) {
	e := mount(t, true)
	ctx := context.Background()
	const rel, want = "docs/report.md", "# Report\n"
	n, err := e.db.LookupPath(ctx, rel)
	if err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(e.p(rel)); err != nil || string(b) != want {
		t.Fatalf("read = %q, %v", b, err)
	}
	e.mu.Lock()
	e.blockInval = func(c nodemgr.Change) bool { return c.ID == n.ID && c.Content }
	e.mu.Unlock()
	// The kernel sends the release after close returns.
	eventually(t, "free once closed", func() bool {
		res, err := e.nodes.Free(ctx, n.ID, false)
		if err != nil {
			t.Fatal(err)
		}
		return res.Files == 1
	})
	calls := e.r.Calls(remotetest.OpOpen, rel)
	if b, err := os.ReadFile(e.p(rel)); err != nil || string(b) != want {
		t.Fatalf("read after free = %q, %v", b, err)
	}
	if got := e.r.Calls(remotetest.OpOpen, rel); got != calls+1 {
		t.Errorf("read after free: %d downloads, want 1 (served from stale pages)", got-calls)
	}
	if st := xattr(t, e.p(rel)); st == StatusCloudOnly {
		t.Errorf("status after reading a freed file: %s", st)
	}
}

// Read-only opens, probes included, keep the kernel's page cache of a
// downloaded file, and only of a downloaded one.
func TestOpenKeepCache(t *testing.T) {
	e := mount(t, true)
	ctx := context.Background()
	n, err := e.db.LookupPath(ctx, "hello.txt")
	if err != nil {
		t.Fatal(err)
	}
	// Open is called directly: the flags of its reply can't be seen
	// through the mount.
	keeps := func(flags int) bool {
		t.Helper()
		nd := &node{fsys: e.fsys, id: n.ID}
		fh, fl, errno := nd.Open(ctx, uint32(flags))
		if errno != 0 {
			t.Fatalf("open: %v", errno)
		}
		nd.Release(ctx, fh)
		return fl&fuse.FOPEN_KEEP_CACHE != 0
	}
	if keeps(syscall.O_RDONLY) || keeps(syscall.O_RDONLY|syscall.O_NOATIME) {
		t.Error("an open of a placeholder keeps the cache")
	}
	if b, err := os.ReadFile(e.p("hello.txt")); err != nil || string(b) != "hello, world\n" {
		t.Fatalf("read = %q, %v", b, err)
	}
	if !keeps(syscall.O_RDONLY) || !keeps(syscall.O_RDONLY|syscall.O_NOATIME) {
		t.Error("an open of a downloaded file drops the cache")
	}
}

// notification is a cache notification the filesystem sent the kernel.
type notification struct {
	kind  string
	id    int64
	name  string
	errno syscall.Errno
}

// notifications records the cache notifications of a mount.
type notifications struct {
	mu   sync.Mutex
	list []notification
}

func (ns *notifications) hook(o *Options) {
	o.notified = func(kind string, id int64, name string, errno syscall.Errno) {
		ns.mu.Lock()
		ns.list = append(ns.list, notification{kind, id, name, errno})
		ns.mu.Unlock()
	}
}

func (ns *notifications) reset() { ns.mu.Lock(); ns.list = nil; ns.mu.Unlock() }

// sent waits until a notification of kind for node id (and name) was
// sent, and returns its result.
func (ns *notifications) sent(t *testing.T, kind string, id int64, name string) syscall.Errno {
	t.Helper()
	var errno syscall.Errno
	eventually(t, kind+" notification", func() bool {
		ns.mu.Lock()
		defer ns.mu.Unlock()
		for _, n := range ns.list {
			if n.kind == kind && n.id == id && n.name == name {
				errno = n.errno
				return true
			}
		}
		return false
	})
	return errno
}

// lookUpAgain makes the kernel look path up again: its entry has expired
// (1 s), so a stat sends another LOOKUP, which go-fuse answers with the
// inode the kernel has. Notifications must still go to that inode (#57).
func lookUpAgain(t *testing.T, path string) {
	t.Helper()
	time.Sleep(1500 * time.Millisecond)
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
}

// A downloaded file looked up again, then freed, drops its cached pages:
// the next read downloads it again.
func TestFreeAfterLookupAgain(t *testing.T) {
	var ns notifications
	e := mountWith(t, true, ns.hook)
	ctx := context.Background()
	if b, err := os.ReadFile(e.p("docs/report.md")); err != nil || string(b) != "# Report\n" {
		t.Fatalf("read = %q, %v", b, err)
	}
	n, err := e.db.LookupPath(ctx, "docs/report.md")
	if err != nil {
		t.Fatal(err)
	}
	lookUpAgain(t, e.p("docs/report.md"))
	ns.reset()
	eventually(t, "free once closed", func() bool {
		res, err := e.nodes.Free(ctx, n.ID, false)
		if err != nil {
			t.Fatal(err)
		}
		return res.Files == 1
	})
	// Opening a placeholder drops its pages anyway (TestOpenDropsStubPages),
	// so the read below downloads it either way: check the notification
	// itself.
	if errno := ns.sent(t, "content", n.ID, ""); errno != 0 {
		t.Fatalf("invalidating the freed file's pages: %v", errno)
	}
	calls := e.r.Calls(remotetest.OpOpen, "docs/report.md")
	if b, err := os.ReadFile(e.p("docs/report.md")); err != nil || string(b) != "# Report\n" {
		t.Fatalf("read after free = %q, %v", b, err)
	}
	if got := e.r.Calls(remotetest.OpOpen, "docs/report.md"); got != calls+1 {
		t.Errorf("a freed file read without downloading it (%d downloads)", got-calls)
	}
}

// A downloaded file looked up again, then changed on the remote, shows the
// new content.
func TestRemoteChangeAfterLookupAgain(t *testing.T) {
	var ns notifications
	e := mountWith(t, true, ns.hook)
	ctx := context.Background()
	if b, err := os.ReadFile(e.p("hello.txt")); err != nil || string(b) != "hello, world\n" {
		t.Fatalf("read %q, %v", b, err)
	}
	n, err := e.db.LookupPath(ctx, "hello.txt")
	if err != nil {
		t.Fatal(err)
	}
	lookUpAgain(t, e.p("hello.txt"))
	ns.reset()
	e.r.SetFile("hello.txt", "hello again, world\n", time.Unix(1800000000, 0))
	if err := e.watch.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if errno := ns.sent(t, "content", n.ID, ""); errno != 0 {
		t.Fatalf("invalidating the changed file: %v", errno)
	}
	// Within the attribute timeout of the stat above: only the
	// invalidation shows the new size and content.
	if b, err := os.ReadFile(e.p("hello.txt")); err != nil || string(b) != "hello again, world\n" {
		t.Errorf("read after the change: %q, %v", b, err)
	}
}

// A directory looked up again, then given a new entry on the remote, drops
// the kernel's entry for it.
func TestNewEntryAfterLookupAgain(t *testing.T) {
	var ns notifications
	e := mountWith(t, true, ns.hook)
	ctx := context.Background()
	if _, err := os.ReadDir(e.p("docs")); err != nil {
		t.Fatal(err)
	}
	d, err := e.db.LookupPath(ctx, "docs")
	if err != nil {
		t.Fatal(err)
	}
	lookUpAgain(t, e.p("docs"))
	ns.reset()
	e.r.AddFile("docs/new.md", "new")
	if err := e.watch.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	// The announcement put new.md in the kernel's cache, so the kernel has
	// the entry to drop.
	if errno := ns.sent(t, "entry", d.ID, "new.md"); errno != 0 {
		t.Fatalf("invalidating the new entry: %v", errno)
	}
	if b, err := os.ReadFile(e.p("docs/new.md")); err != nil || string(b) != "new" {
		t.Errorf("read new.md: %q, %v", b, err)
	}
}

func viewOnlineXattr(t *testing.T, path string) string {
	t.Helper()
	buf := make([]byte, 8)
	n, err := getxattr(path, ViewOnlineXattr, buf)
	if err != nil {
		t.Fatalf("getxattr %s: %v", path, err)
	}
	return string(buf[:n])
}

// View Online (#20) is offered for items on the remote, known by ID, of
// a service with a web view: the xattr follows node.Manager.WebID.
func TestViewOnlineXattr(t *testing.T) {
	e := mountWith(t, true, func(o *Options) {
		o.Nodes.Traits = func() remote.Traits { return remote.Traits{WebView: true} }
	})
	ctx := context.Background()
	// The fake's listings carry no IDs.
	if v := viewOnlineXattr(t, e.p("hello.txt")); v != "0" {
		t.Errorf("without an ID: %q", v)
	}
	n, err := e.db.LookupPath(ctx, "hello.txt")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.db.SetRemoteID(ctx, n.ID, "R1"); err != nil {
		t.Fatal(err)
	}
	if v := viewOnlineXattr(t, e.p("hello.txt")); v != "1" {
		t.Errorf("with an ID: %q", v)
	}
	os.WriteFile(e.p("docs/.report.md.swp"), []byte("swap"), 0o600)
	if v := viewOnlineXattr(t, e.p("docs/.report.md.swp")); v != "0" {
		t.Errorf("a local-only file: %q", v)
	}
	buf := make([]byte, 1024)
	l, err := listxattr(e.p("hello.txt"), buf)
	if err != nil || !strings.Contains(string(buf[:l]), ViewOnlineXattr+"\x00") {
		t.Errorf("listxattr = %q, %v", buf[:l], err)
	}
}

// A locked folder (#158) is a read-only link file, and neither it nor the
// folder's own name, which isn't shown, takes any change.
func TestLockedFolder(t *testing.T) {
	e := mountWith(t, true, func(o *Options) {})
	ctx := context.Background()
	e.r.AddDir("vault") // or a listing of the root would remove it
	content := "[fetchmount Link]\nName=vault\nOpen=online\n"
	err := e.db.Update(ctx, func(tx *store.Tx) error {
		if err := tx.PutEntry(store.RootID, store.Entry{Name: "vault", Kind: store.KindDir, MTime: time.Now()}); err != nil {
			return err
		}
		n, err := tx.Lookup(store.RootID, "vault")
		if err != nil {
			return err
		}
		_, err = tx.Lock(n.ID, "vault.glink", ".glink", []byte(content))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	link := e.p("vault.glink")
	if st, err := os.Stat(link); err != nil || st.Mode() != 0o444 || st.Size() != int64(len(content)) {
		t.Errorf("stat: %v, %v", st, err)
	}
	if b, err := os.ReadFile(link); err != nil || string(b) != content {
		t.Errorf("content %q, %v", b, err)
	}
	buf := make([]byte, 32)
	if n, err := getxattr(link, StatusXattr, buf); err != nil || string(buf[:n]) != StatusLocked {
		t.Errorf("status = %q, %v", buf[:max(n, 0)], err)
	}
	if err := os.WriteFile(link, []byte("x"), 0o644); !errors.Is(err, os.ErrPermission) {
		t.Errorf("write: %v", err)
	}
	if err := os.Remove(link); !errors.Is(err, os.ErrPermission) {
		t.Errorf("remove: %v", err)
	}
	if err := os.Rename(link, e.p("other.glink")); !errors.Is(err, os.ErrPermission) {
		t.Errorf("rename: %v", err)
	}
	if err := os.Mkdir(e.p("vault"), 0o755); !errors.Is(err, os.ErrExist) {
		t.Errorf("mkdir under its name: %v", err)
	}
	if err := os.WriteFile(e.p("vault"), []byte("x"), 0o644); !errors.Is(err, os.ErrExist) {
		t.Errorf("create under its name: %v", err)
	}
	if n, err := e.db.OutboxLen(ctx); err != nil || n != 0 {
		t.Errorf("%d ops queued, %v", n, err)
	}
}
