package daemon

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/rclone/rclone/fs/hash"

	"github.com/PaulTrampert/fetchmount/internal/activity"
	"github.com/PaulTrampert/fetchmount/internal/backing"
	"github.com/PaulTrampert/fetchmount/internal/config"
	"github.com/PaulTrampert/fetchmount/internal/conn"
	"github.com/PaulTrampert/fetchmount/internal/dbusapi"
	"github.com/PaulTrampert/fetchmount/internal/dbustest"
	"github.com/PaulTrampert/fetchmount/internal/hydrate"
	"github.com/PaulTrampert/fetchmount/internal/node"
	"github.com/PaulTrampert/fetchmount/internal/notify/notifytest"
	"github.com/PaulTrampert/fetchmount/internal/outbox"
	"github.com/PaulTrampert/fetchmount/internal/pause"
	"github.com/PaulTrampert/fetchmount/internal/remote"
	"github.com/PaulTrampert/fetchmount/internal/remote/remotetest"
	"github.com/PaulTrampert/fetchmount/internal/store"
	"github.com/PaulTrampert/fetchmount/internal/walker"
	"github.com/PaulTrampert/fetchmount/internal/watch"
)

// link is one machine's connection to the shared remote: it can be cut.
type link struct {
	remote.Remote
	down atomic.Bool
}

var errUnreachable = errors.New("network is unreachable")

func (l *link) check() error {
	if l.down.Load() {
		return errUnreachable
	}
	return nil
}

func (l *link) List(ctx context.Context, d string) ([]store.Entry, error) {
	if err := l.check(); err != nil {
		return nil, err
	}
	return l.Remote.List(ctx, d)
}

func (l *link) Stat(ctx context.Context, p string) (store.Entry, error) {
	if err := l.check(); err != nil {
		return store.Entry{}, err
	}
	return l.Remote.Stat(ctx, p)
}

func (l *link) Open(ctx context.Context, p string) (io.ReadCloser, store.Entry, error) {
	if err := l.check(); err != nil {
		return nil, store.Entry{}, err
	}
	return l.Remote.Open(ctx, p)
}

func (l *link) Put(ctx context.Context, p string, r io.Reader, size int64, mt time.Time) (store.Entry, error) {
	if err := l.check(); err != nil {
		return store.Entry{}, err
	}
	return l.Remote.Put(ctx, p, r, size, mt)
}

func (l *link) Mkdir(ctx context.Context, p string) error {
	if err := l.check(); err != nil {
		return err
	}
	return l.Remote.Mkdir(ctx, p)
}

func (l *link) Move(ctx context.Context, from, to string, dir bool) error {
	if err := l.check(); err != nil {
		return err
	}
	return l.Remote.Move(ctx, from, to, dir)
}

func (l *link) Delete(ctx context.Context, p string) error {
	if err := l.check(); err != nil {
		return err
	}
	return l.Remote.Delete(ctx, p)
}

func (l *link) Rmdir(ctx context.Context, p string) error {
	if err := l.check(); err != nil {
		return err
	}
	return l.Remote.Rmdir(ctx, p)
}

func (l *link) HashType() hash.Type { return l.Remote.HashType() }

// machine is one daemon, as Run wires it, without the FUSE mount: local
// changes are made through the node manager, as the mount would.
type machine struct {
	name  string
	root  string
	db    *store.DB
	nodes *node.Manager
	h     *hydrate.Hydrator
	watch *watch.Watcher
	mon   *conn.Monitor
	link  *link
	api   *dbusapi.Client
	desk  *desktop
	// backoff is the outbox's wait between tries of a failing op.
	backoff atomic.Int64
}

func newMachine(t *testing.T, name string, r remote.Remote, busAddr string) *machine {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	dir := t.TempDir()
	m := &machine{name: name, root: filepath.Join(dir, "local"), link: &link{Remote: r}}
	p := &config.Profile{Name: name, Local: m.root, Remote: "fake:", PollInterval: config.Duration{Duration: time.Hour}}
	log := quietLog()
	db, err := OpenDB(ctx, filepath.Join(dir, "state"), p)
	if err != nil {
		t.Fatal(err)
	}
	m.db = db
	os.Mkdir(m.root, 0o755)
	back, err := backing.Open(m.root)
	if err != nil {
		t.Fatal(err)
	}
	m.nodes = node.New(db, back, log)
	m.nodes.Host = name
	ig, _ := node.NewIgnore(nil)
	m.nodes.SetWriteOptions(node.WriteOptions{Debounce: 10 * time.Millisecond, MaxDirtyAge: time.Minute, Ignore: ig})
	if err := m.nodes.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	m.mon = newMonitor(m.link, &config.Profile{ProbeTimeout: config.Duration{Duration: time.Second}}, log)
	act, gate := activity.New(), pause.New(false)
	m.h = hydrate.New(db, m.link, m.nodes, time.Second, log)
	m.h.Conn, m.h.Activity, m.h.Pause = m.mon, act, gate
	ob := outbox.New(db, m.link, m.nodes, m.mon, time.Second, log)
	ob.Activity, ob.Pause = act, gate
	// A short wait between tries keeps the tests fast. A test that needs
	// to see a failure as the file's error makes it long: a retry in
	// progress shows the file as syncing, which hides the error (#70, #86).
	m.backoff.Store(int64(10 * time.Millisecond))
	ob.Backoff = func(int) time.Duration { return time.Duration(m.backoff.Load()) }
	m.nodes.OnEnqueue = ob.Wake
	w := walker.New(db, m.link, 2, log)
	w.OnListed = m.nodes.Materialize
	m.watch = watch.New(watch.Options{DB: db, R: m.link, Nodes: m.nodes, Conn: m.mon, Pause: gate, Log: log, PollInterval: time.Hour})
	ob.Relist = m.watch.Relist

	SessionBus = func() (*dbus.Conn, error) { return dbus.Connect(busAddr) }
	web, _ := r.(remote.WebViewer)
	desk := newDesktop(ctx, p, log, db, m.nodes, m.h, m.watch, m.mon, act, gate, nil, web, ob.Wake)
	m.nodes.OnStale = m.h.Refresh
	m.nodes.OnChange = desk.changed
	m.nodes.OnConflict = desk.conflict
	m.nodes.OnResolved = desk.resolved
	desk.full, desk.retryNow = ob.Full, ob.RetryNow
	m.desk = desk
	m.mon.Subscribe(desk.connectivity)
	m.api = dbusapi.NewClient(dbustest.Conn(t, busAddr), name)

	go m.mon.Run(ctx)
	go ob.Run(ctx)
	w.Start(ctx)
	go m.watch.Run(ctx, w.Done())
	t.Cleanup(func() {
		cancel()
		m.h.Wait()
		desk.close()
		back.Close()
		db.Close()
	})
	<-w.Done()
	return m
}

func quietLog() *slog.Logger { return slog.New(slog.DiscardHandler) }

// write changes (or creates) file p locally, as a program writing through
// the mount would.
func (m *machine) write(t *testing.T, p, content string) {
	t.Helper()
	ctx := context.Background()
	n, err := m.db.LookupPath(ctx, p)
	if errors.Is(err, store.ErrNotFound) {
		parent, _ := m.db.LookupPath(ctx, filepath.Dir(p))
		nn, f, err := m.nodes.Create(ctx, parent.ID, filepath.Base(p), 0o644, 0)
		if err != nil {
			t.Fatal(err)
		}
		f.WriteString(content)
		f.Close()
		m.nodes.CloseWriter(ctx, nn.ID, true)
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	if n.State == store.StateStub {
		if err := m.nodes.Truncate(ctx, n.ID, 0); err != nil {
			t.Fatal(err)
		}
	}
	m.nodes.OpenWriter(n.ID)
	m.nodes.MarkDirty(ctx, n.ID)
	os.WriteFile(filepath.Join(m.root, p), []byte(content), 0o644)
	m.nodes.CloseWriter(ctx, n.ID, true)
}

// read returns p's content, downloading it if needed, as a read through
// the mount would.
func (m *machine) read(p string) string {
	ctx := context.Background()
	n, err := m.db.LookupPath(ctx, p)
	if err != nil {
		return "<" + err.Error() + ">"
	}
	if err := m.h.Ensure(ctx, n.ID); err != nil {
		return "<" + err.Error() + ">"
	}
	b, err := os.ReadFile(filepath.Join(m.root, p))
	if err != nil {
		return "<" + err.Error() + ">"
	}
	return string(b)
}

func (m *machine) has(p string) bool {
	_, err := m.db.LookupPath(context.Background(), p)
	return err == nil
}

func (m *machine) offline(t *testing.T, down bool) {
	t.Helper()
	m.link.down.Store(down)
	want := conn.Online
	if down {
		want = conn.Offline
	}
	waitFor(t, m.name+" "+want.String(), func() bool { m.mon.Kick(); return m.mon.State() == want })
}

func (m *machine) refresh(t *testing.T) {
	t.Helper()
	if err := m.api.Refresh(context.Background()); err != nil {
		t.Fatalf("%s: refresh: %v", m.name, err)
	}
}

func (m *machine) settled(t *testing.T) {
	t.Helper()
	waitFor(t, m.name+" outbox empty", func() bool {
		ops, _ := m.db.Outbox(context.Background())
		return len(ops) == 0
	})
	m.h.Wait()
}

func waitFor(t *testing.T, what string, f func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !f() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out: %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func remoteIs(r *remotetest.Fake, p, want string) func() bool {
	return func() bool { c, ok := r.Content(p); return ok && c == want }
}

// The M2 exit criterion (PLAN.md §14), with two daemons on one remote:
// concurrent edits raise a notification and lose no data.
func TestTwoMachines(t *testing.T) {
	bus := dbustest.Bus(t)
	notes, err := notifytest.Serve(dbustest.Conn(t, bus))
	if err != nil {
		t.Fatal(err)
	}
	r := remotetest.New()
	r.AddFile("doc.txt", "v0")
	r.AddFile("other.txt", "keep me")
	a := newMachine(t, "laptop", r, bus)
	b := newMachine(t, "desktop", r, bus)
	ctx := context.Background()

	// An edit on one machine reaches the other, including a file the other
	// had downloaded.
	if a.read("doc.txt") != "v0" || b.read("doc.txt") != "v0" {
		t.Fatal("initial content")
	}
	a.write(t, "doc.txt", "v1 from laptop")
	a.settled(t)
	b.refresh(t)
	b.settled(t)
	if got := b.read("doc.txt"); got != "v1 from laptop" {
		t.Fatalf("desktop sees %q", got)
	}

	// Both edit the same file; the laptop is offline meanwhile.
	a.offline(t, true)
	a.write(t, "doc.txt", "laptop's edit")
	b.write(t, "doc.txt", "desktop's edit")
	b.settled(t)
	a.offline(t, false)
	a.settled(t)

	// No data lost: both versions are on the remote and on both machines.
	// The copy is named after the minute the conflict was found, which
	// needn't be this one (#86).
	found, err := a.db.Conflicts(ctx, false)
	if err != nil || len(found) != 1 {
		t.Fatalf("conflicts %+v, %v", found, err)
	}
	cp := node.ConflictName("doc.txt", "laptop", found[0].Created, 1)
	if !remoteIs(r, "doc.txt", "desktop's edit")() || !remoteIs(r, cp, "laptop's edit")() {
		t.Fatalf("remote: %v", r.Paths())
	}
	if a.read("doc.txt") != "desktop's edit" || a.read(cp) != "laptop's edit" {
		t.Errorf("laptop: %q, %q", a.read("doc.txt"), a.read(cp))
	}
	b.refresh(t)
	if b.read(cp) != "laptop's edit" || b.read("doc.txt") != "desktop's edit" {
		t.Errorf("desktop: %q, %q", b.read(cp), b.read("doc.txt"))
	}

	// A notification was raised, on the laptop only.
	waitFor(t, "notification", func() bool { return len(notes.Notes()) == 1 })
	note := notes.Notes()[0]
	if note.Summary != "Sync conflict: doc.txt" || !strings.Contains(note.Body, cp) {
		t.Errorf("notification %+v", note)
	}
	st, err := a.api.Status(ctx, []string{"doc.txt", cp, "other.txt"})
	if err != nil || st["doc.txt"].Status != "conflict" || st[cp].Flags != dbusapi.FlagConflict || st["other.txt"].Status != "cloud-only" {
		t.Errorf("status %+v, %v", st, err)
	}
	cs, err := a.api.Conflicts(ctx)
	if err != nil || len(cs) != 1 || cs[0].Kind != "both-changed" {
		t.Fatalf("conflicts %+v, %v", cs, err)
	}

	// "Keep mine" in the notification.
	notes.Invoke(note.ID, "keep-local")
	waitFor(t, "resolved", func() bool { cs, _ := a.api.Conflicts(ctx); return len(cs) == 0 })
	a.settled(t)
	waitFor(t, "laptop's version on the remote", remoteIs(r, "doc.txt", "laptop's edit"))
	if _, ok := r.Content(cp); ok {
		t.Error("conflict copy still on the remote")
	}
	b.refresh(t)
	b.settled(t)
	if b.read("doc.txt") != "laptop's edit" || b.has(cp) {
		t.Errorf("desktop after resolve: %q, copy %v", b.read("doc.txt"), b.has(cp))
	}

	// Deleted on one machine while changed on the other (offline): the
	// change wins on both sides.
	a.read("other.txt")
	a.offline(t, true)
	a.write(t, "other.txt", "laptop changed it")
	if err := b.nodes.Unlink(ctx, store.RootID, "other.txt"); err != nil {
		t.Fatal(err)
	}
	b.settled(t)
	if _, ok := r.Content("other.txt"); ok {
		t.Fatal("not deleted on the remote")
	}
	a.offline(t, false)
	a.settled(t)
	waitFor(t, "change uploaded again", remoteIs(r, "other.txt", "laptop changed it"))
	b.refresh(t)
	if b.read("other.txt") != "laptop changed it" {
		t.Errorf("desktop: %q", b.read("other.txt"))
	}
	cs, _ = a.api.Conflicts(ctx)
	if len(cs) != 1 || cs[0].Kind != "remote-deleted" {
		t.Errorf("conflicts %+v", cs)
	}
	waitFor(t, "second notification", func() bool { return len(notes.Notes()) == 2 })
}

// A file deleted on one machine (offline) while changed on the other is
// not deleted: the change comes back.
func TestDeleteLosesToRemoteChange(t *testing.T) {
	bus := dbustest.Bus(t)
	notifytest.Serve(dbustest.Conn(t, bus))
	r := remotetest.New()
	r.AddFile("plan.txt", "v0")
	a := newMachine(t, "laptop", r, bus)
	b := newMachine(t, "desktop", r, bus)
	ctx := context.Background()
	a.offline(t, true)
	if err := a.nodes.Unlink(ctx, store.RootID, "plan.txt"); err != nil {
		t.Fatal(err)
	}
	b.write(t, "plan.txt", "desktop's plan")
	b.settled(t)
	a.offline(t, false)
	a.settled(t)
	waitFor(t, "back on the laptop", func() bool { return a.has("plan.txt") })
	if a.read("plan.txt") != "desktop's plan" || !remoteIs(r, "plan.txt", "desktop's plan")() {
		t.Errorf("laptop %q", a.read("plan.txt"))
	}
	cs, _ := a.api.Conflicts(ctx)
	if len(cs) != 1 || cs[0].Kind != "local-deleted" {
		t.Errorf("conflicts %+v", cs)
	}
}

// Pause holds local changes and remote changes back until resumed, the
// pause survives in the DB, and the tray's summary and signals follow
// (PLAN.md §10.1, §10.3).
func TestPauseAndActivity(t *testing.T) {
	bus := dbustest.Bus(t)
	r := remotetest.New()
	r.AddFile("doc.txt", "v0")
	a := newMachine(t, "laptop", r, bus)
	b := newMachine(t, "desktop", r, bus)
	ctx := context.Background()
	if a.read("doc.txt") != "v0" || b.read("doc.txt") != "v0" {
		t.Fatal("initial content")
	}

	watcher := dbustest.Conn(t, bus)
	watcher.AddMatchSignal(dbus.WithMatchInterface(dbusapi.Iface), dbus.WithMatchSender(dbusapi.BusName("laptop")))
	sigs := make(chan *dbus.Signal, 100)
	watcher.Signal(sigs)

	if err := a.api.Pause(ctx, true); err != nil {
		t.Fatal(err)
	}
	if v, _ := a.db.GetMeta(ctx, MetaPaused); v == "" {
		t.Error("pause not stored")
	}
	a.write(t, "doc.txt", "edited while paused")
	time.Sleep(200 * time.Millisecond)
	if c, _ := r.Content("doc.txt"); c != "v0" {
		t.Fatalf("uploaded while paused: %q", c)
	}
	if st, _ := a.api.Status(ctx, []string{"doc.txt"}); st["doc.txt"].Status != "pending-upload" {
		t.Errorf("status while paused %+v", st)
	}
	if err := a.api.Refresh(ctx); err == nil || !strings.Contains(err.Error(), "paused") {
		t.Errorf("refresh while paused: %v", err)
	}
	info, _ := a.api.Info(ctx)
	if info["paused"] != true || info["pending_ops"] != int64(1) {
		t.Errorf("info while paused %v", info)
	}

	if err := a.api.Pause(ctx, false); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "upload after resume", remoteIs(r, "doc.txt", "edited while paused"))
	a.settled(t)
	b.refresh(t)
	waitFor(t, "desktop sees it", func() bool { return b.read("doc.txt") == "edited while paused" })

	evs, err := a.api.Activity(ctx)
	if err != nil || len(evs) < 2 || evs[0].Kind != "upload" || evs[0].Path != filepath.Join(a.root, "doc.txt") {
		t.Errorf("activity %+v, %v", evs, err)
	}
	got := map[string]bool{}
	timeout := time.After(2 * time.Second)
	for !got["PauseChanged"] || !got["ActivityChanged"] || !got["StatusChanged"] {
		select {
		case s := <-sigs:
			got[strings.TrimPrefix(s.Name, dbusapi.Iface+".")] = true
		case <-timeout:
			t.Fatalf("signals: %v", got)
		}
	}

	// A failure that isn't about connectivity shows as an error. It stays
	// one until Sync Now, so the test sees it whenever it looks.
	a.backoff.Store(int64(time.Hour))
	r.SetFault(func(ctx context.Context, op, p string) error {
		if op == remotetest.OpPut {
			return errors.New("quota exceeded")
		}
		return nil
	})
	a.write(t, "doc.txt", "too big")
	waitFor(t, "error status", func() bool {
		st, _ := a.api.Status(ctx, []string{"doc.txt"})
		return st["doc.txt"].Status == "error"
	})
	if info, _ := a.api.Info(ctx); info["errors"] != int64(1) {
		t.Errorf("errors in info: %v", info["errors"])
	}
	r.SetFault(nil)
	a.refresh(t)
	waitFor(t, "retry succeeds", remoteIs(r, "doc.txt", "too big"))
	waitFor(t, "error cleared", func() bool {
		st, _ := a.api.Status(ctx, []string{"doc.txt"})
		return st["doc.txt"].Status == "local"
	})
}
