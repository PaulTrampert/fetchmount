// Package dbusapi is the daemon's D-Bus API on the session bus (PLAN.md
// §10.1), and a client for it. The CLI, and later the tray and file
// manager plugins, use it.
//
// Each daemon serves one profile under its own bus name,
// org.fetchmount.Daemon.<profile> (see BusName), at object path
// /org/fetchmount/Daemon, interface org.fetchmount.Daemon:
//
//	GetStatus(as paths) → a{s(su)}   path → (status, flags)
//	Hydrate(as paths)                download now (directories: everything below)
//	Pin(as paths, b pinned)          pin (download and keep) or unpin
//	Free(as paths, b unpin) → (ta(ss))
//	                                 make cloud-only: bytes freed, and the
//	                                 files kept, with why (node.Kept*)
//	GetUsage(s path, b local_only) → ((sbtttttuux) self, a(sbtttttuux) children)
//	                                 space on this device, for path and per
//	                                 direct child (UsageEntry); local_only
//	                                 leaves out children with nothing local
//	WebURL(s path) → s               the address that shows path in the
//	                                 service's web interface (View Online),
//	                                 asked of the service; an error if it
//	                                 has none, or path isn't on the remote
//	ListConflicts() → a(xsssx)       id, kind, path, copy path, created (unix s)
//	Resolve(s path, s keep)          keep: local | remote | both
//	Refresh()                        list the remote now; returns when applied
//	GetProfileInfo() → a{sv}
//	Pause(b paused)                  pause or resume syncing
//	GetActivity() → a(xssss)         recent events, newest first: time (unix
//	                                 s), kind, path, destination, error
//	ResetFolderIcon()                set the folder's icon for KDE again, over
//	                                 the user's (fetchmount folder-icon reset)
//	FolderMetadataChanged()          the folder's GVfs metadata changed (the
//	                                 GTK extension set its icon): make file
//	                                 managers showing it read it again
//	GetVersion() → (ss)              the version and git short hash the
//	                                 running daemon was built as (package
//	                                 version), which can differ from the
//	                                 fetchmountd on disk until it restarts
//
//	signal StatusChanged(as paths)   batched, at most 10 per second
//	signal ConflictDetected(s path, s kind)
//	signal ConnectivityChanged(s state)
//	signal PauseChanged(b paused)
//	signal ActivityChanged()         batched like StatusChanged
//
// Paths are absolute paths inside the mount, or relative to it.
package dbusapi

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/godbus/dbus/v5/introspect"

	"github.com/PaulTrampert/fetchmount/internal/activity"
	"github.com/PaulTrampert/fetchmount/internal/node"
	"github.com/PaulTrampert/fetchmount/internal/status"
	"github.com/PaulTrampert/fetchmount/internal/store"
	"github.com/PaulTrampert/fetchmount/internal/version"
)

// Names on the bus.
const (
	BusPrefix = "org.fetchmount.Daemon"
	Path      = dbus.ObjectPath("/org/fetchmount/Daemon")
	Iface     = "org.fetchmount.Daemon"
)

// Flags in GetStatus results.
const (
	FlagConflict uint32 = 1 << iota // part of an unresolved conflict
	FlagPinned                      // pinned, itself or through a folder above it
)

// BusName returns the bus name of profile's daemon. Characters a bus name
// can't contain, and a leading digit, are escaped as _XX (hex).
func BusName(profile string) string {
	var b strings.Builder
	for i := 0; i < len(profile); i++ {
		c := profile[i]
		ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' && i > 0
		if ok {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "_%02x", c)
		}
	}
	return BusPrefix + "." + b.String()
}

// ProfileOf returns the profile whose daemon has bus name name, undoing
// BusName's escapes; ok is false if name isn't a daemon's.
func ProfileOf(name string) (profile string, ok bool) {
	esc, found := strings.CutPrefix(name, BusPrefix+".")
	if !found || esc == "" {
		return "", false
	}
	var b strings.Builder
	for i := 0; i < len(esc); i++ {
		if esc[i] != '_' {
			b.WriteByte(esc[i])
			continue
		}
		if i+2 >= len(esc) {
			return "", false
		}
		c, err := strconv.ParseUint(esc[i+1:i+3], 16, 8)
		if err != nil {
			return "", false
		}
		b.WriteByte(byte(c))
		i += 2
	}
	return b.String(), true
}

// Backend is what the service needs from the daemon. Paths are relative
// to the mount ("" is its root).
type Backend interface {
	// Status returns a node's status and flags (package status).
	// store.ErrNotFound if there's no such node.
	Status(ctx context.Context, rel string) (string, status.Flags, error)
	// Hydrate downloads a file, or every file below a directory.
	Hydrate(ctx context.Context, rel string) error
	// Pin sets whether a file or directory is pinned: downloaded, and
	// kept on this device.
	Pin(ctx context.Context, rel string, pinned bool) error
	// Free makes a file, or every file below a directory, cloud-only.
	Free(ctx context.Context, rel string, unpin bool) (node.FreeResult, error)
	// Usage reports the space a file, or a directory and each of its
	// direct children, takes on this device (node.Manager.UsageOf).
	Usage(ctx context.Context, rel string, localOnly bool) (store.UsageEntry, []store.UsageEntry, error)
	// WebURL returns the address of the page that shows a file or
	// directory in the service's web interface (View Online).
	WebURL(ctx context.Context, rel string) (string, error)
	// Conflicts returns the unresolved conflicts.
	Conflicts(ctx context.Context) ([]*store.Conflict, error)
	// Resolve settles a conflict by ID (node.Manager.Resolve).
	Resolve(ctx context.Context, id int64, keep string) error
	// Refresh lists the remote now and applies the changes.
	Refresh(ctx context.Context) error
	// Info describes the profile.
	Info(ctx context.Context) (map[string]any, error)
	// Pause pauses or resumes syncing.
	Pause(ctx context.Context, paused bool) error
	// Activity returns the recent events, newest first.
	Activity(ctx context.Context) ([]activity.Event, error)
	// ResetFolderIcon resolves the folder's icon again and sets it, over
	// one the user chose, and tells file managers.
	ResetFolderIcon(ctx context.Context) error
	// FolderMetadataChanged makes file managers that show the folder
	// (in its parent) read its info again: a change to the mount root
	// raises no inotify event they would see.
	FolderMetadataChanged(ctx context.Context) error
}

// Service exports the API for one profile.
type Service struct {
	conn *dbus.Conn
	b    Backend
	root string

	mu       sync.Mutex
	pending  map[string]bool
	dirs     map[string]bool // for KDirNotify
	files    map[string]bool // for KDirNotify's FilesChanged
	activity bool            // an ActivityChanged is due
	timer    *time.Timer
}

// Interval is the shortest time between two StatusChanged signals.
var Interval = 100 * time.Millisecond

// Serve exports the API on conn under profile's bus name. root is the
// mount's absolute path.
func Serve(conn *dbus.Conn, profile, root string, b Backend) (*Service, error) {
	s := &Service{conn: conn, b: b, root: filepath.Clean(root), pending: map[string]bool{}, dirs: map[string]bool{}, files: map[string]bool{}}
	if err := conn.Export(api{s}, Path, Iface); err != nil {
		return nil, err
	}
	node := &introspect.Node{
		Name: string(Path),
		Interfaces: []introspect.Interface{
			introspect.IntrospectData,
			{Name: Iface, Methods: introspect.Methods(api{s}), Signals: []introspect.Signal{
				{Name: "StatusChanged", Args: []introspect.Arg{{Name: "paths", Type: "as"}}},
				{Name: "ConflictDetected", Args: []introspect.Arg{{Name: "path", Type: "s"}, {Name: "kind", Type: "s"}}},
				{Name: "ConnectivityChanged", Args: []introspect.Arg{{Name: "state", Type: "s"}}},
				{Name: "PauseChanged", Args: []introspect.Arg{{Name: "paused", Type: "b"}}},
				{Name: "ActivityChanged"},
			}},
		},
	}
	if err := conn.Export(introspect.NewIntrospectable(node), Path, "org.freedesktop.DBus.Introspectable"); err != nil {
		return nil, err
	}
	reply, err := conn.RequestName(BusName(profile), dbus.NameFlagDoNotQueue)
	if err != nil {
		return nil, err
	}
	if reply != dbus.RequestNameReplyPrimaryOwner {
		return nil, fmt.Errorf("dbusapi: %s is taken: is another daemon running profile %q?", BusName(profile), profile)
	}
	return s, nil
}

// abs turns a path relative to the mount into an absolute one.
func (s *Service) abs(rel string) string { return filepath.Join(s.root, rel) }

// rel turns a path from a caller into one relative to the mount.
func (s *Service) rel(p string) (string, error) {
	if !filepath.IsAbs(p) {
		p = filepath.Join(s.root, p)
	}
	r, err := filepath.Rel(s.root, filepath.Clean(p))
	if err != nil || r == ".." || strings.HasPrefix(r, "../") {
		return "", fmt.Errorf("%s is not in %s", p, s.root)
	}
	if r == "." {
		r = ""
	}
	return r, nil
}

// StatusChanged reports that rel's status may have changed. Signals are
// batched: at most one per Interval.
func (s *Service) StatusChanged(rel string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pending[s.abs(rel)] = true
	s.schedule()
}

// DirChanged reports that entries came or went in directory rel without
// the kernel knowing (a remote change, a conflict copy): inotify watchers
// such as Dolphin's would not see it. KIO's org.kde.KDirNotify FilesAdded
// signal makes every KIO directory lister showing it list it again.
// Signals are batched with StatusChanged.
func (s *Service) DirChanged(rel string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dirs[s.abs(rel)] = true
	s.schedule()
}

// FolderIconChanged reports that the mount root's icon changed: a
// StatusChanged for the root, for the plugins, and KIO's
// org.kde.KDirNotify FilesChanged for it, which makes Dolphin read its
// .directory again (KDE's properties dialog does the same after changing
// a folder's icon). Signals are batched with StatusChanged.
func (s *Service) FolderIconChanged() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pending[s.root] = true
	s.files[s.root] = true
	s.schedule()
}

// KDirNotify is KIO's interface for telling directory listers about
// changes; its signals may come from any object path.
const KDirNotify = "org.kde.KDirNotify"

// ActivityChanged reports a new activity event. Signals are batched with
// StatusChanged.
func (s *Service) ActivityChanged() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.activity = true
	s.schedule()
}

// schedule arms the batch timer (s.mu held).
func (s *Service) schedule() {
	if s.timer == nil {
		s.timer = time.AfterFunc(Interval, s.flush)
	}
}

func (s *Service) flush() {
	s.mu.Lock()
	paths := make([]string, 0, len(s.pending))
	for p := range s.pending {
		paths = append(paths, p)
	}
	dirs := make([]string, 0, len(s.dirs))
	for d := range s.dirs {
		dirs = append(dirs, d)
	}
	var files []string
	for f := range s.files {
		files = append(files, (&url.URL{Scheme: "file", Path: f}).String())
	}
	act := s.activity
	s.pending = map[string]bool{}
	s.dirs = map[string]bool{}
	s.files = map[string]bool{}
	s.activity = false
	s.timer = nil
	s.mu.Unlock()
	if len(paths) > 0 {
		s.conn.Emit(Path, Iface+".StatusChanged", paths)
	}
	for _, d := range dirs {
		u := url.URL{Scheme: "file", Path: d}
		s.conn.Emit("/", KDirNotify+".FilesAdded", u.String())
	}
	if len(files) > 0 {
		s.conn.Emit("/", KDirNotify+".FilesChanged", files)
	}
	if act {
		s.conn.Emit(Path, Iface+".ActivityChanged")
	}
}

// PauseChanged emits the PauseChanged signal.
func (s *Service) PauseChanged(paused bool) {
	s.conn.Emit(Path, Iface+".PauseChanged", paused)
}

// ConflictDetected emits the ConflictDetected signal.
func (s *Service) ConflictDetected(c *store.Conflict) {
	s.conn.Emit(Path, Iface+".ConflictDetected", s.abs(c.Path), string(c.Kind))
}

// ConnectivityChanged emits the ConnectivityChanged signal.
func (s *Service) ConnectivityChanged(state string) {
	s.conn.Emit(Path, Iface+".ConnectivityChanged", state)
}

// api holds the exported methods (only).
type api struct{ s *Service }

// StatusEntry is one GetStatus result.
type StatusEntry struct {
	Status string
	Flags  uint32
}

func dbusErr(err error) *dbus.Error {
	if err == nil {
		return nil
	}
	name := Iface + ".Error.Failed"
	switch {
	case errors.Is(err, store.ErrNotFound):
		name = Iface + ".Error.NotFound"
	case errors.Is(err, context.DeadlineExceeded):
		name = Iface + ".Error.Timeout"
	}
	return dbus.NewError(name, []any{err.Error()})
}

func (a api) GetStatus(paths []string) (map[string]StatusEntry, *dbus.Error) {
	ctx := context.Background()
	out := make(map[string]StatusEntry, len(paths))
	for _, p := range paths {
		rel, err := a.s.rel(p)
		if err != nil {
			continue
		}
		st, flags, err := a.s.b.Status(ctx, rel)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, dbusErr(err)
		}
		var f uint32
		if flags.Conflict {
			f |= FlagConflict
		}
		if flags.Pinned {
			f |= FlagPinned
		}
		out[p] = StatusEntry{st, f}
	}
	return out, nil
}

func (a api) Hydrate(paths []string) *dbus.Error {
	for _, p := range paths {
		rel, err := a.s.rel(p)
		if err != nil {
			return dbusErr(err)
		}
		if err := a.s.b.Hydrate(context.Background(), rel); err != nil {
			return dbusErr(fmt.Errorf("%s: %w", p, err))
		}
	}
	return nil
}

func (a api) Pin(paths []string, pinned bool) *dbus.Error {
	for _, p := range paths {
		rel, err := a.s.rel(p)
		if err != nil {
			return dbusErr(err)
		}
		if err := a.s.b.Pin(context.Background(), rel, pinned); err != nil {
			return dbusErr(fmt.Errorf("%s: %w", p, err))
		}
	}
	return nil
}

// KeptEntry is a file Free left downloaded: its path, and why
// (node.KeptChanged, KeptOpen, KeptPinned or KeptLocalOnly).
type KeptEntry struct {
	Path   string
	Reason string
}

func (a api) Free(paths []string, unpin bool) (uint64, []KeptEntry, *dbus.Error) {
	var bytes uint64
	kept := []KeptEntry{}
	for _, p := range paths {
		rel, err := a.s.rel(p)
		if err != nil {
			return 0, nil, dbusErr(err)
		}
		res, err := a.s.b.Free(context.Background(), rel, unpin)
		if err != nil {
			return 0, nil, dbusErr(fmt.Errorf("%s: %w", p, err))
		}
		bytes += uint64(res.Bytes)
		for _, k := range res.Kept {
			kept = append(kept, KeptEntry{a.s.abs(k.Path), k.Reason})
		}
	}
	return bytes, kept, nil
}

// UsageEntry is a GetUsage result: the space a file, or everything
// below a folder, takes on this device. Bytes are logical sizes, as in
// GetProfileInfo's usage. Local − Pinned − Freeable is what can't be
// freed: changes not uploaded, local-only files, outbox ops pending.
type UsageEntry struct {
	Path          string
	Dir           bool
	Size          uint64 // full size in the cloud
	Local         uint64 // downloaded content
	Pinned        uint64 // the part of Local that is pinned
	Freeable      uint64 // the part of Local that Free releases without unpinning
	PinnedMissing uint64 // pinned, not downloaded yet
	Files         uint32 // files below it (a file: 1)
	LocalFiles    uint32 // of those, downloaded
	LastAccess    int64  // last use of a downloaded file in it, Unix s; 0: none
}

func usageEntry(p string, u store.UsageEntry) UsageEntry {
	e := UsageEntry{Path: p, Dir: u.Dir, Size: uint64(u.Size), Local: uint64(u.Local), Pinned: uint64(u.Pinned),
		Freeable: uint64(u.Freeable), PinnedMissing: uint64(u.PinnedMissing),
		Files: uint32(u.Files), LocalFiles: uint32(u.LocalFiles)}
	if !u.LastAccess.IsZero() {
		e.LastAccess = u.LastAccess.Unix()
	}
	return e
}

// GetUsage answers for one level: path itself, and its direct children,
// most local bytes first. Clients that show a tree call it again per
// folder they open.
func (a api) GetUsage(p string, localOnly bool) (UsageEntry, []UsageEntry, *dbus.Error) {
	rel, err := a.s.rel(p)
	if err != nil {
		return UsageEntry{}, nil, dbusErr(err)
	}
	self, kids, err := a.s.b.Usage(context.Background(), rel, localOnly)
	if err != nil {
		return UsageEntry{}, nil, dbusErr(fmt.Errorf("%s: %w", p, err))
	}
	out := make([]UsageEntry, 0, len(kids))
	for _, k := range kids {
		out = append(out, usageEntry(a.s.abs(filepath.Join(rel, k.Name)), k))
	}
	return usageEntry(a.s.abs(rel), self), out, nil
}

func (a api) WebURL(p string) (string, *dbus.Error) {
	rel, err := a.s.rel(p)
	if err != nil {
		return "", dbusErr(err)
	}
	u, err := a.s.b.WebURL(context.Background(), rel)
	if err != nil {
		return "", dbusErr(fmt.Errorf("%s: %w", p, err))
	}
	return u, nil
}

// ConflictEntry is one ListConflicts result.
type ConflictEntry struct {
	ID       int64
	Kind     string
	Path     string
	CopyPath string
	Created  int64
}

func (a api) ListConflicts() ([]ConflictEntry, *dbus.Error) {
	cs, err := a.s.b.Conflicts(context.Background())
	if err != nil {
		return nil, dbusErr(err)
	}
	out := make([]ConflictEntry, 0, len(cs))
	for _, c := range cs {
		e := ConflictEntry{ID: c.ID, Kind: string(c.Kind), Path: a.s.abs(c.Path), Created: c.Created.Unix()}
		if c.CopyPath != "" {
			e.CopyPath = a.s.abs(c.CopyPath)
		}
		out = append(out, e)
	}
	return out, nil
}

func (a api) Resolve(p, keep string) *dbus.Error {
	ctx := context.Background()
	rel, err := a.s.rel(p)
	if err != nil {
		return dbusErr(err)
	}
	cs, err := a.s.b.Conflicts(ctx)
	if err != nil {
		return dbusErr(err)
	}
	for _, c := range cs {
		if c.Path == rel || (c.CopyPath != "" && c.CopyPath == rel) {
			return dbusErr(a.s.b.Resolve(ctx, c.ID, keep))
		}
	}
	return dbusErr(fmt.Errorf("%w: no unresolved conflict for %s", store.ErrNotFound, p))
}

func (a api) Refresh() *dbus.Error { return dbusErr(a.s.b.Refresh(context.Background())) }

func (a api) Pause(paused bool) *dbus.Error {
	return dbusErr(a.s.b.Pause(context.Background(), paused))
}

func (a api) ResetFolderIcon() *dbus.Error {
	return dbusErr(a.s.b.ResetFolderIcon(context.Background()))
}

func (a api) FolderMetadataChanged() *dbus.Error {
	return dbusErr(a.s.b.FolderMetadataChanged(context.Background()))
}

// ActivityEntry is one GetActivity result.
type ActivityEntry struct {
	Time  int64
	Kind  string
	Path  string
	To    string
	Error string
}

func (a api) GetActivity() ([]ActivityEntry, *dbus.Error) {
	evs, err := a.s.b.Activity(context.Background())
	if err != nil {
		return nil, dbusErr(err)
	}
	out := make([]ActivityEntry, 0, len(evs))
	for _, e := range evs {
		x := ActivityEntry{Time: e.Time.Unix(), Kind: string(e.Kind), Path: a.s.abs(e.Path), Error: e.Err}
		if e.To != "" {
			x.To = a.s.abs(e.To)
		}
		out = append(out, x)
	}
	return out, nil
}

func (a api) GetVersion() (string, string, *dbus.Error) {
	return version.Version, version.Commit, nil
}

func (a api) GetProfileInfo() (map[string]dbus.Variant, *dbus.Error) {
	info, err := a.s.b.Info(context.Background())
	if err != nil {
		return nil, dbusErr(err)
	}
	out := make(map[string]dbus.Variant, len(info))
	for k, v := range info {
		out[k] = dbus.MakeVariant(v)
	}
	return out, nil
}
