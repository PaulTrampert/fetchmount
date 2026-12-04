// Package notifytest is a stand-in desktop notification server
// (org.freedesktop.Notifications), for tests and the headless e2e VM. It
// records every notification and can invoke their actions, as a user
// clicking a button would.
package notifytest

import (
	"errors"
	"sync"

	"github.com/godbus/dbus/v5"
)

// Well-known names.
const (
	Name  = "org.freedesktop.Notifications"
	Path  = dbus.ObjectPath("/org/freedesktop/Notifications")
	Iface = "org.freedesktop.Notifications"
	// ControlIface lets a test (or the e2e scenario, with busctl) click
	// an action: Invoke(u id, s action).
	ControlIface = "org.fetchmount.Test.Notifications"
)

// Notification is one Notify call.
type Notification struct {
	ID      uint32
	App     string
	Summary string
	Body    string
	Actions []string // key, label, key, label, …
	Closed  bool
}

// Server is a fake notification server.
type Server struct {
	conn *dbus.Conn

	mu     sync.Mutex
	notes  []*Notification
	next   uint32
	OnNote func(*Notification) // called for every Notify, if set
}

// Serve claims the notification server's name on conn.
func Serve(conn *dbus.Conn) (*Server, error) {
	s := &Server{conn: conn, next: 1}
	if err := conn.Export(srv{s}, Path, Iface); err != nil {
		return nil, err
	}
	if err := conn.Export(ctl{s}, Path, ControlIface); err != nil {
		return nil, err
	}
	reply, err := conn.RequestName(Name, dbus.NameFlagDoNotQueue)
	if err != nil {
		return nil, err
	}
	if reply != dbus.RequestNameReplyPrimaryOwner {
		return nil, errors.New("notifytest: notification server name is taken")
	}
	return s, nil
}

// Notes returns copies of the notifications received so far.
func (s *Server) Notes() []Notification {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Notification, len(s.notes))
	for i, n := range s.notes {
		out[i] = *n
	}
	return out
}

// Invoke emits ActionInvoked for notification id, as a click would.
func (s *Server) Invoke(id uint32, action string) error {
	return s.conn.Emit(Path, Iface+".ActionInvoked", id, action)
}

type srv struct{ s *Server }

func (x srv) GetCapabilities() ([]string, *dbus.Error) {
	return []string{"actions", "body", "persistence"}, nil
}

func (x srv) GetServerInformation() (string, string, string, string, *dbus.Error) {
	return "notifytest", "fetchmount", "1", "1.2", nil
}

func (x srv) Notify(app string, replaces uint32, icon, summary, body string, actions []string,
	hints map[string]dbus.Variant, timeout int32) (uint32, *dbus.Error) {
	s := x.s
	s.mu.Lock()
	n := &Notification{ID: s.next, App: app, Summary: summary, Body: body, Actions: actions}
	s.next++
	s.notes = append(s.notes, n)
	cb := s.OnNote
	s.mu.Unlock()
	if cb != nil {
		cb(n)
	}
	return n.ID, nil
}

func (x srv) CloseNotification(id uint32) *dbus.Error {
	s := x.s
	s.mu.Lock()
	for _, n := range s.notes {
		if n.ID == id {
			n.Closed = true
		}
	}
	s.mu.Unlock()
	s.conn.Emit(Path, Iface+".NotificationClosed", id, uint32(3))
	return nil
}

type ctl struct{ s *Server }

func (x ctl) Invoke(id uint32, action string) *dbus.Error {
	if err := x.s.Invoke(id, action); err != nil {
		return dbus.MakeFailedError(err)
	}
	return nil
}
