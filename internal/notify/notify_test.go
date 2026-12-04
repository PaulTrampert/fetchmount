package notify

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"

	"github.com/PaulTrampert/fetchmount/internal/dbustest"
	"github.com/PaulTrampert/fetchmount/internal/notify/notifytest"
	"github.com/PaulTrampert/fetchmount/internal/store"
)

type resolved struct {
	mu    sync.Mutex
	calls []string
}

func (r *resolved) add(id int64, keep string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, keep)
	return nil
}

func (r *resolved) get() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.Join(r.calls, ",")
}

func setup(t *testing.T, show ...func([]string)) (*Notifier, *notifytest.Server, *resolved) {
	t.Helper()
	n, srv, r, _ := setupBus(t, show...)
	return n, srv, r
}

// setupBus is setup, also returning the bus address.
func setupBus(t *testing.T, show ...func([]string)) (*Notifier, *notifytest.Server, *resolved, string) {
	t.Helper()
	addr := dbustest.Bus(t)
	srv, err := notifytest.Serve(dbustest.Conn(t, addr))
	if err != nil {
		t.Fatal(err)
	}
	r := &resolved{}
	o := Options{Conn: dbustest.Conn(t, addr), Profile: "work", Root: "/home/u/Cloud", Resolve: r.add}
	if len(show) > 0 {
		o.ShowFiles = show[0]
	}
	n, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	return n, srv, r, addr
}

func waitFor(t *testing.T, what string, f func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !f() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out: %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

var bothChanged = &store.Conflict{ID: 7, Kind: store.ConflictBothChanged, Path: "docs/report.odt",
	CopyPath: "docs/report (conflict pc 2026-12-01 1200).odt"}

func TestConflictNotificationAndActions(t *testing.T) {
	var shown []string
	var mu sync.Mutex
	n, srv, r := setup(t, func(u []string) { mu.Lock(); shown = u; mu.Unlock() })
	n.Conflict(bothChanged)
	n.Wait()
	notes := srv.Notes()
	if len(notes) != 1 {
		t.Fatalf("notes %+v", notes)
	}
	note := notes[0]
	if note.Summary != "Sync conflict: report.odt" || !strings.Contains(note.Body, "report (conflict pc 2026-12-01 1200).odt") ||
		!strings.Contains(note.Body, "work") {
		t.Errorf("note %+v", note)
	}
	if got := strings.Join(note.Actions, "|"); got != "keep-local|Keep mine|keep-remote|Keep theirs|keep-both|Keep both|default|Show conflict" {
		t.Errorf("actions %s", got)
	}

	// Without the tray, the default action asks the file manager, and
	// leaves the choice open.
	srv.Invoke(note.ID, ActionDefault)
	waitFor(t, "files shown", func() bool { mu.Lock(); defer mu.Unlock(); return len(shown) == 2 })
	if shown[0] != "file:///home/u/Cloud/docs/report.odt" {
		t.Errorf("shown %v", shown)
	}
	if srv.Notes()[0].Closed {
		t.Error("closed after the default action")
	}

	// A button resolves the conflict and closes the notification.
	srv.Invoke(note.ID, ActionKeepLocal)
	waitFor(t, "resolved", func() bool { return r.get() == store.KeepLocal })
	waitFor(t, "closed", func() bool { return srv.Notes()[0].Closed })

	// Other applications' notifications are none of our business.
	srv.Invoke(999, ActionKeepRemote)
	time.Sleep(50 * time.Millisecond)
	if r.get() != store.KeepLocal {
		t.Errorf("acted on someone else's notification: %s", r.get())
	}
}

func TestClosedWhenResolvedElsewhere(t *testing.T) {
	n, srv, _ := setup(t)
	n.Conflict(bothChanged)
	n.Wait() // in order: notes[0] is conflict 7's
	other := *bothChanged
	other.ID = 8
	n.Conflict(&other)
	n.Wait()
	if len(srv.Notes()) != 2 {
		t.Fatalf("notes %+v", srv.Notes())
	}

	// Resolved from the tray, say: its notification goes, the other stays.
	n.Resolved(7)
	n.Wait()
	notes := srv.Notes()
	if !notes[0].Closed || notes[1].Closed {
		t.Fatalf("after resolving 7: %+v", notes)
	}
	n.Resolved(7) // again: nothing left to close
	n.Wait()

	// The daemon stops: the rest go.
	n.CloseAll()
	if !srv.Notes()[1].Closed {
		t.Errorf("after CloseAll: %+v", srv.Notes())
	}
}

// trayStub stands in for fetchmount-tray's D-Bus service.
type trayStub struct {
	mu    sync.Mutex
	shown int
}

func (s *trayStub) ShowConflicts() *dbus.Error {
	s.mu.Lock()
	s.shown++
	s.mu.Unlock()
	return nil
}

func TestDefaultActionOpensTray(t *testing.T) {
	var files []string
	var mu sync.Mutex
	n, srv, _, addr := setupBus(t, func(u []string) { mu.Lock(); files = u; mu.Unlock() })
	tc := dbustest.Conn(t, addr)
	stub := &trayStub{}
	tc.Export(stub, "/org/fetchmount/Tray", TrayName)
	if r, err := tc.RequestName(TrayName, 0); err != nil || r != dbus.RequestNameReplyPrimaryOwner {
		t.Fatal(r, err)
	}
	n.Conflict(bothChanged)
	n.Wait()
	srv.Invoke(srv.Notes()[0].ID, ActionDefault)
	waitFor(t, "tray shown", func() bool { stub.mu.Lock(); defer stub.mu.Unlock(); return stub.shown == 1 })
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if files != nil {
		t.Errorf("file manager asked as well: %v", files)
	}
}

func TestOtherConflictKinds(t *testing.T) {
	n, srv, _ := setup(t)
	n.Conflict(&store.Conflict{ID: 1, Kind: store.ConflictRemoteDeleted, Path: "a.txt"})
	n.Conflict(&store.Conflict{ID: 2, Kind: store.ConflictLocalDeleted, Path: "b.txt"})
	n.Wait()
	byFirst := map[string]notifytest.Notification{}
	for _, x := range srv.Notes() {
		byFirst[x.Summary] = x
	}
	if a := byFirst["Sync conflict: a.txt"]; !strings.Contains(a.Body, "deleted on work") || a.Actions[3] != "Delete it" {
		t.Errorf("remote-deleted note %+v", a)
	}
	if b := byFirst["Sync conflict: b.txt"]; !strings.Contains(b.Body, "You deleted b.txt") || b.Actions[0] != ActionKeepRemote {
		t.Errorf("local-deleted note %+v", b)
	}
}

func TestOfflineIsRateLimited(t *testing.T) {
	n, srv, _ := setup(t)
	n.Offline("docs/a.txt")
	n.Offline("docs/b.txt")
	n.Wait()
	notes := srv.Notes()
	if len(notes) != 1 || notes[0].Summary != "File not available offline" || !strings.Contains(notes[0].Body, "a.txt") {
		t.Errorf("notes %+v", notes)
	}
}

// Without a notification server, nothing blocks or fails.
func TestNoServer(t *testing.T) {
	addr := dbustest.Bus(t)
	n, err := New(Options{Conn: dbustest.Conn(t, addr), Timeout: 200 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	n.Conflict(bothChanged)
	if time.Since(start) > 50*time.Millisecond {
		t.Error("Conflict blocked")
	}
	n.Wait()
}

func (s *trayStub) ShowWindow() *dbus.Error {
	s.mu.Lock()
	s.shown += 10
	s.mu.Unlock()
	return nil
}

// A refused sign-in raises one notification, however often it is
// reported; its default action opens the app's window, and it is closed
// once the remote accepts the sign-in again.
func TestAuthFailed(t *testing.T) {
	n, srv, _, addr := setupBus(t)
	tc := dbustest.Conn(t, addr)
	stub := &trayStub{}
	tc.Export(stub, "/org/fetchmount/Tray", TrayName)
	if r, err := tc.RequestName(TrayName, 0); err != nil || r != dbus.RequestNameReplyPrimaryOwner {
		t.Fatal(r, err)
	}
	n.AuthFailed()
	n.AuthFailed()
	n.Wait()
	notes := srv.Notes()
	if len(notes) != 1 || notes[0].Summary != "Sign in to work again" || !strings.Contains(notes[0].Body, "Open fetchmount") {
		t.Fatalf("notes %+v", notes)
	}
	if got := strings.Join(notes[0].Actions, "|"); got != "default|Sign in again" {
		t.Errorf("actions %s", got)
	}
	srv.Invoke(notes[0].ID, ActionDefault)
	waitFor(t, "window shown", func() bool { stub.mu.Lock(); defer stub.mu.Unlock(); return stub.shown == 10 })

	n.AuthRestored()
	n.Wait()
	if !srv.Notes()[0].Closed {
		t.Error("not closed when the sign-in works again")
	}
	// A later failure raises it again.
	n.AuthFailed()
	n.Wait()
	if len(srv.Notes()) != 2 {
		t.Errorf("notes %+v", srv.Notes())
	}
	n.CloseAll()
	if !srv.Notes()[1].Closed {
		t.Error("not closed by CloseAll")
	}
}
