// Package notify raises desktop notifications (org.freedesktop.Notifications)
// for conflicts, for files that can't be opened offline (PLAN.md §8.3, §9),
// and for a remote that refuses the saved sign-in (§14, M6).
//
// A conflict notification has Keep mine / Keep theirs / Keep both buttons,
// and its default action opens the tray's conflict view (or, without the
// tray, shows the files in the file manager). GNOME shows
// the buttons only on hover, so the body says what happened and what was
// done on its own. The notification is closed once the conflict is
// resolved, from it or anywhere else, and when the daemon stops (its
// buttons would do nothing then), since Plasma keeps resident
// notifications on screen.
//
// Nothing here blocks the caller: a missing or slow notification server
// only costs a log line.
package notify

import (
	"context"
	"fmt"
	"log/slog"
	"net/url"
	"path"
	"path/filepath"
	"sync"
	"time"

	"github.com/godbus/dbus/v5"

	"github.com/PaulTrampert/fetchmount/internal/store"
)

const (
	busName = "org.freedesktop.Notifications"
	objPath = dbus.ObjectPath("/org/freedesktop/Notifications")
	iface   = "org.freedesktop.Notifications"
)

// Action keys (a conflict's buttons) map to store.Keep* choices.
const (
	ActionKeepLocal  = "keep-local"
	ActionKeepRemote = "keep-remote"
	ActionKeepBoth   = "keep-both"
	ActionDefault    = "default"
)

// Options configures a Notifier.
type Options struct {
	Conn *dbus.Conn
	Log  *slog.Logger
	// Profile names the profile in notifications; Root is its local
	// directory (for showing files).
	Profile, Root string
	// Resolve is called when a conflict notification's button is clicked.
	Resolve func(conflictID int64, keep string) error
	// OfflineEvery rate-limits "not available offline" notifications
	// (default one a minute).
	OfflineEvery time.Duration
	// ShowFiles, if set, replaces asking the file manager to show files.
	ShowFiles func(uris []string)
	// Timeout bounds each call to the notification server (default 5s).
	Timeout time.Duration
}

// Notifier sends notifications for one profile.
type Notifier struct {
	o Options

	mu          sync.Mutex
	conflicts   map[uint32]*store.Conflict // by notification ID
	lastOffline time.Time
	authID      uint32 // the "sign in again" notification, while shown
	authWanted  bool   // whether it should be (it may still be being sent)
	wg          sync.WaitGroup
}

// New returns a notifier and starts listening for clicks.
func New(o Options) (*Notifier, error) {
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	if o.OfflineEvery <= 0 {
		o.OfflineEvery = time.Minute
	}
	if o.Timeout <= 0 {
		o.Timeout = 5 * time.Second
	}
	n := &Notifier{o: o, conflicts: map[uint32]*store.Conflict{}}
	if err := o.Conn.AddMatchSignal(dbus.WithMatchInterface(iface), dbus.WithMatchObjectPath(objPath),
		dbus.WithMatchMember("ActionInvoked")); err != nil {
		return nil, err
	}
	o.Conn.AddMatchSignal(dbus.WithMatchInterface(iface), dbus.WithMatchObjectPath(objPath),
		dbus.WithMatchMember("NotificationClosed"))
	ch := make(chan *dbus.Signal, 16)
	o.Conn.Signal(ch)
	go n.signals(ch)
	return n, nil
}

// Wait waits for notifications being sent (tests).
func (n *Notifier) Wait() { n.wg.Wait() }

// Conflict raises a notification for conflict c, in the background.
func (n *Notifier) Conflict(c *store.Conflict) {
	name := path.Base(c.Path)
	var summary, body string
	var actions []string
	switch c.Kind {
	case store.ConflictBothChanged:
		summary = "Sync conflict: " + name
		body = fmt.Sprintf("%s was changed here and on %s. Both versions were kept: yours is now “%s”.",
			name, n.o.Profile, path.Base(c.CopyPath))
		actions = []string{ActionKeepLocal, "Keep mine", ActionKeepRemote, "Keep theirs", ActionKeepBoth, "Keep both"}
	case store.ConflictRemoteDeleted:
		summary = "Sync conflict: " + name
		body = fmt.Sprintf("%s was deleted on %s, but you had changed it. Your version was kept and uploaded again.",
			name, n.o.Profile)
		actions = []string{ActionKeepLocal, "Keep it", ActionKeepRemote, "Delete it"}
	case store.ConflictLocalDeleted:
		summary = "Sync conflict: " + name
		body = fmt.Sprintf("You deleted %s, but it was changed on %s. The changed version was kept.",
			name, n.o.Profile)
		actions = []string{ActionKeepRemote, "Keep it", ActionKeepLocal, "Delete it"}
	default:
		return
	}
	actions = append(actions, ActionDefault, "Show conflict")
	n.send(summary, body, "dialog-warning", actions, true, func(id uint32) {
		n.mu.Lock()
		n.conflicts[id] = c
		n.mu.Unlock()
	})
}

// Offline raises a "not available offline" notification for local path p
// (a stub that couldn't be downloaded), at most once per OfflineEvery.
func (n *Notifier) Offline(p string) {
	n.mu.Lock()
	if time.Since(n.lastOffline) < n.o.OfflineEvery {
		n.mu.Unlock()
		return
	}
	n.lastOffline = time.Now()
	n.mu.Unlock()
	n.send("File not available offline", fmt.Sprintf("%s is only in %s, which can't be reached right now.",
		path.Base(p), n.o.Profile), "network-offline", nil, false, nil)
}

// AuthFailed raises a notification saying the remote refused the saved
// sign-in. Its default action opens the app's window, which offers to sign
// in again. It stays until AuthRestored or CloseAll.
func (n *Notifier) AuthFailed() {
	n.mu.Lock()
	if n.authWanted {
		n.mu.Unlock()
		return
	}
	n.authWanted = true
	n.mu.Unlock()
	n.send("Sign in to "+n.o.Profile+" again",
		fmt.Sprintf("%s no longer accepts the saved sign-in, so nothing syncs. Downloaded files still open. "+
			"Open fetchmount to sign in again.", n.o.Profile),
		"dialog-password", []string{ActionDefault, "Sign in again"}, true, func(id uint32) {
			n.mu.Lock()
			wanted := n.authWanted
			if wanted {
				n.authID = id
			}
			n.mu.Unlock()
			if !wanted { // restored while it was being sent
				n.close(id)
			}
		})
}

// AuthRestored closes the AuthFailed notification.
func (n *Notifier) AuthRestored() {
	n.mu.Lock()
	id := n.authID
	n.authID, n.authWanted = 0, false
	n.mu.Unlock()
	if id != 0 {
		n.wg.Add(1)
		go func() {
			defer n.wg.Done()
			n.close(id)
		}()
	}
}

func (n *Notifier) send(summary, body, icon string, actions []string, resident bool, sent func(uint32)) {
	if actions == nil {
		actions = []string{}
	}
	hints := map[string]dbus.Variant{"urgency": dbus.MakeVariant(byte(1))}
	timeout := int32(-1)
	if resident {
		hints["resident"] = dbus.MakeVariant(true)
		timeout = 0 // until dismissed
	}
	n.wg.Add(1)
	go func() {
		defer n.wg.Done()
		ctx, cancel := context.WithTimeout(context.Background(), n.o.Timeout)
		defer cancel()
		var id uint32
		err := n.o.Conn.Object(busName, objPath).CallWithContext(ctx, iface+".Notify", 0,
			"fetchmount", uint32(0), icon, summary, body, actions, hints, timeout).Store(&id)
		if err != nil {
			n.o.Log.Warn("desktop notification not shown", "summary", summary, "err", err)
			return
		}
		if sent != nil {
			sent(id)
		}
	}()
}

func (n *Notifier) signals(ch <-chan *dbus.Signal) {
	for sig := range ch {
		if sig.Path != objPath || len(sig.Body) < 2 {
			continue
		}
		id, ok := sig.Body[0].(uint32)
		if !ok {
			continue
		}
		n.mu.Lock()
		c, mine := n.conflicts[id]
		if mine && sig.Name == iface+".NotificationClosed" {
			delete(n.conflicts, id)
		}
		auth := id != 0 && id == n.authID
		if auth && sig.Name == iface+".NotificationClosed" {
			n.authID = 0 // dismissed; shown again on the next failure
			n.authWanted = false
		}
		n.mu.Unlock()
		if auth && sig.Name == iface+".ActionInvoked" {
			go n.showWindow()
			continue
		}
		if !mine || sig.Name != iface+".ActionInvoked" {
			continue
		}
		key, _ := sig.Body[1].(string)
		go n.act(id, c, key)
	}
}

// act carries out a clicked action.
func (n *Notifier) act(id uint32, c *store.Conflict, key string) {
	keep := map[string]string{ActionKeepLocal: store.KeepLocal, ActionKeepRemote: store.KeepRemote,
		ActionKeepBoth: store.KeepBoth}[key]
	switch {
	case keep != "" && n.o.Resolve != nil:
		if err := n.o.Resolve(c.ID, keep); err != nil {
			n.o.Log.Warn("resolving a conflict from its notification", "conflict", c.ID, "err", err)
		}
	case key == ActionDefault:
		if !n.showTray() {
			n.showFiles(c)
		}
		return // leave the notification, so a choice can still be made
	default:
		return
	}
	n.close(id)
}

// Resolved closes the notifications of conflict id, which was resolved.
func (n *Notifier) Resolved(id int64) {
	n.mu.Lock()
	var ids []uint32
	for nid, c := range n.conflicts {
		if c.ID == id {
			ids = append(ids, nid)
			delete(n.conflicts, nid)
		}
	}
	n.mu.Unlock()
	for _, nid := range ids {
		n.wg.Add(1)
		go func() {
			defer n.wg.Done()
			n.close(nid)
		}()
	}
}

// CloseAll closes every conflict notification still shown: the daemon is
// stopping, and nothing would answer their buttons.
func (n *Notifier) CloseAll() {
	n.Wait() // notifications still being sent
	n.mu.Lock()
	ids := make([]uint32, 0, len(n.conflicts))
	for nid := range n.conflicts {
		ids = append(ids, nid)
	}
	clear(n.conflicts)
	if n.authID != 0 {
		ids = append(ids, n.authID)
	}
	n.authID, n.authWanted = 0, false
	n.mu.Unlock()
	for _, nid := range ids {
		n.close(nid)
	}
}

func (n *Notifier) close(id uint32) {
	ctx, cancel := context.WithTimeout(context.Background(), n.o.Timeout)
	defer cancel()
	n.o.Conn.Object(busName, objPath).CallWithContext(ctx, iface+".CloseNotification", 0, id)
}

// The tray app's D-Bus service (desktop/tray).
const (
	TrayName = "org.fetchmount.Tray"
	trayPath = dbus.ObjectPath("/org/fetchmount/Tray")
)

// showTray opens the tray's conflict view, and reports whether it could.
func (n *Notifier) showTray() bool {
	ctx, cancel := context.WithTimeout(context.Background(), n.o.Timeout)
	defer cancel()
	err := n.o.Conn.Object(TrayName, trayPath).CallWithContext(ctx, TrayName+".ShowConflicts", 0).Err
	if err != nil {
		n.o.Log.Debug("no tray to show the conflict", "err", err)
		return false
	}
	return true
}

// showWindow opens the app's window, which shows the profile's problem
// and how to fix it.
func (n *Notifier) showWindow() {
	ctx, cancel := context.WithTimeout(context.Background(), n.o.Timeout)
	defer cancel()
	err := n.o.Conn.Object(TrayName, trayPath).CallWithContext(ctx, TrayName+".ShowWindow", 0).Err
	if err != nil {
		n.o.Log.Warn("opening the fetchmount window", "err", err)
	}
}

// showFiles asks the file manager (org.freedesktop.FileManager1) to show
// conflict c's files, when the tray isn't running.
func (n *Notifier) showFiles(c *store.Conflict) {
	uris := []string{fileURI(n.o.Root, c.Path)}
	if c.CopyPath != "" {
		uris = append(uris, fileURI(n.o.Root, c.CopyPath))
	}
	if n.o.ShowFiles != nil {
		n.o.ShowFiles(uris)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), n.o.Timeout)
	defer cancel()
	err := n.o.Conn.Object("org.freedesktop.FileManager1", "/org/freedesktop/FileManager1").
		CallWithContext(ctx, "org.freedesktop.FileManager1.ShowItems", 0, uris, "").Err
	if err != nil {
		n.o.Log.Warn("showing files", "err", err)
	}
}

// fileURI returns the file:// URI of local path rel in root.
func fileURI(root, rel string) string {
	return (&url.URL{Scheme: "file", Path: filepath.Join(root, rel)}).String()
}
