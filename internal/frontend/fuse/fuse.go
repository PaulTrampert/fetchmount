// Package fuse is the FUSE frontend (PLAN.md §4 Option A, §8.2–8.4).
//
// Metadata operations (lookup, getattr, readdir, statfs, getxattr) are
// answered from the local DB only. The one exception is a directory the
// first walk hasn't reached yet: it is listed first, with a bounded wait.
// Content is hydrated on the first read or write, never on open.
//
// Writes and structural changes go to the local directory through the node
// manager, which queues them for the remote (§8.5, §8.6); none of them
// waits for the network.
package fuse

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"

	"github.com/PaulTrampert/fetchmount/internal/activity"
	"github.com/PaulTrampert/fetchmount/internal/conn"
	nodemgr "github.com/PaulTrampert/fetchmount/internal/node"
	"github.com/PaulTrampert/fetchmount/internal/nohydrate"
	"github.com/PaulTrampert/fetchmount/internal/remote"
	"github.com/PaulTrampert/fetchmount/internal/status"
	"github.com/PaulTrampert/fetchmount/internal/store"
)

// StatusXattr exposes a node's sync state (PLAN.md §10.1).
const StatusXattr = "user.fetchmount.status"

// PinnedXattr says whether a node is pinned (kept on this device): "1" if
// it is pinned, explicitly or through a folder above it, else "0"
// (PLAN.md §8.8). File managers check their menu item with it.
const PinnedXattr = "user.fetchmount.pinned"

// ViewOnlineXattr says whether a node can be shown in the service's web
// interface: "1" if the service has a web view and the node is on the
// remote, else "0" (node.Manager.WebID). File managers offer View Online
// with it (#20); the address itself takes the D-Bus API's WebURL, which
// asks the service.
const ViewOnlineXattr = "user.fetchmount.view-online"

// ConnectivityXattr, on the mount root only, exposes the connectivity
// monitor's state: online, degraded or offline.
const ConnectivityXattr = "user.fetchmount.connectivity"

// ProfileXattr, on the mount root only, exposes the profile's state as a
// whole: attention, error, paused, offline, syncing or synced (see
// Options.Profile). File managers badge the root with it.
const ProfileXattr = "user.fetchmount.profile"

// FolderIconsXattr, on the mount root only, lists the icon names to try
// for the folder, best first, separated by spaces (Options.FolderIcons).
// File managers pick the first their icon theme has.
const FolderIconsXattr = "user.fetchmount.folder-icons"

// Status values reported through StatusXattr (see package status).
const (
	StatusCloudOnly = status.CloudOnly
	StatusLocal     = status.Local
	StatusPinned    = status.Pinned
	StatusPending   = status.Pending
	StatusLocalOnly = status.LocalOnly
	StatusConflict  = status.Conflict
	StatusSyncing   = status.Syncing
	StatusError     = status.Error
	StatusOnline    = status.Online
	StatusLocked    = status.Locked
	StatusDir       = status.Dir
)

// Lister lists directories the first walk hasn't reached yet.
type Lister interface {
	WaitListed(ctx context.Context, id int64) error
}

// Hydrator downloads stub content.
type Hydrator interface {
	Ensure(ctx context.Context, id int64) error
}

// Options configures the filesystem.
type Options struct {
	DB       *store.DB
	Lister   Lister
	Hydrator Hydrator
	Nodes    *nodemgr.Manager
	// Conn, if set, is the connectivity monitor: while it says offline,
	// lookups don't wait for unlisted directories.
	Conn *conn.Monitor
	// Profile, if set, returns the profile's state for ProfileXattr.
	Profile func(ctx context.Context) (string, error)
	// FolderIcons, if set, is the value of FolderIconsXattr.
	FolderIcons string
	// Activity, if set, says which files are syncing or failed to sync.
	Activity *activity.Tracker
	// NoHydrate, if set, names processes that get EIO instead of
	// downloading a stub (indexers, thumbnailers: PLAN.md §8.3).
	NoHydrate *nohydrate.Filter
	Log       *slog.Logger
	// ListWait bounds how long lookup/readdir wait for an unlisted directory.
	ListWait time.Duration
	// OnUnavailable, if set, is called when a read of a stub fails because
	// the remote is offline (for a "not available offline" notification).
	OnUnavailable func(id int64)
	// FsName is shown as the mount source (e.g. "fetchmount:work").
	FsName string
	Debug  bool

	// notified, if set, is called with the result of every cache
	// notification sent to the kernel (tests).
	notified func(kind string, id int64, name string, errno syscall.Errno)
}

// FS is a mounted fetchmount filesystem.
type FS struct {
	opts   Options
	server *fuse.Server
	uid    uint32
	gid    uint32
	inval  chan nodemgr.Change

	done      chan struct{} // closed on unmount
	stopInval sync.Once

	// inodes maps node IDs to the kernel's live inodes, for invalidation:
	// the kernel's node IDs are go-fuse's own, not ours. gen numbers the
	// inodes made for them (see childInode).
	imu    sync.Mutex
	inodes map[int64]*fs.Inode
	gen    uint64
	// folderIcon is the root's .directory, once looked up (see
	// lookupFolderIcon).
	folderIcon *fs.Inode
	// iconChanged is when the daemon last changed the root's .directory
	// (unix nanoseconds; see FolderIconChanged).
	iconChanged atomic.Int64

	rmu         sync.Mutex
	refusedSeen map[string]bool // logged no-hydrate refusals

	dir string // the mount point
	// The invalidator's OS thread, and the entries it is announcing (see
	// announce).
	announcer  atomic.Int32
	gmu        sync.Mutex
	announcing map[entry]announcement
	// forkMu is held while announce has a file of the mount open, and
	// while fusermount is started. A child closes the files it inherits
	// when it execs, and closing one of the mount's sends a FLUSH that
	// this process must answer. The forking thread keeps its P until the
	// exec is done, so with GOMAXPROCS=1 nothing could answer: unmounting
	// hung (#86).
	forkMu sync.Mutex
}

// entry names a directory entry.
type entry struct {
	parent int64
	name   string
}

// childInode returns the inode to answer a lookup (or create) of node id
// in n with, and tracks it for invalidation.
//
// It is the inode the kernel already has for the node, if there is one.
// go-fuse's NewInode always makes a new inode, with a new kernel node ID.
// Only after the request returns does go-fuse find the inode it already
// gave the kernel for the same StableAttr, send that one instead and drop
// the new one. Tracking the new one would send every later notification to
// a node ID the kernel never got (issue #57).
//
// A tracked inode the kernel is forgetting at this moment is returned all
// the same: go-fuse gives it to the kernel again (addNewChild takes the
// inode it was given when it no longer knows one for the StableAttr), and
// OnForget leaves it tracked once it is back. If OnForget dropped it just
// before, a lookup that got it earlier still revives it, and the next
// lookup makes a new inode while the kernel holds the old one. So each new
// inode gets its own generation, which go-fuse matches along with the
// inode number: the kernel gets the new, tracked one, and replaces the old
// one with it at its next lookup of the name. Until then, notifications
// miss the old one, as they did before this lookup.
func (n *node) childInode(ctx context.Context, id int64, st fs.StableAttr) *fs.Inode {
	f := n.fsys
	f.imu.Lock()
	defer f.imu.Unlock()
	if in := f.inodes[id]; in != nil {
		return in
	}
	f.gen++
	st.Gen = f.gen
	in := n.NewInode(ctx, &node{fsys: f, id: id}, st)
	f.inodes[id] = in
	return in
}

func (f *FS) lookupInode(id int64) *fs.Inode {
	f.imu.Lock()
	defer f.imu.Unlock()
	return f.inodes[id]
}

// OnForget implements fs.NodeOnForgetter: the kernel dropped the inode.
// go-fuse calls it after releasing its locks, so a lookup may have given
// the inode to the kernel again in between (see childInode): it stays
// tracked then. Forgotten is deprecated in favour of OnForget, but it is
// the only way to see that.
func (n *node) OnForget() {
	f := n.fsys
	f.imu.Lock()
	if in, ok := f.inodes[n.id]; ok && in == n.EmbeddedInode() && in.Forgotten() {
		delete(f.inodes, n.id)
	}
	f.imu.Unlock()
}

// notifyContent drops the pages and attributes the kernel caches for node
// id (see fs.Inode.NotifyContent).
func (f *FS) notifyContent(id int64, in *fs.Inode, off, size int64) {
	f.notifyDone("content", id, "", in.NotifyContent(off, size))
}

// notifyEntry drops the kernel's cached entry name in directory id.
func (f *FS) notifyEntry(id int64, in *fs.Inode, name string) {
	f.notifyDone("entry", id, name, in.NotifyEntry(name))
}

// notifyDone logs a failed notification: it was sent to an inode the
// kernel doesn't know, so the kernel may still serve what it caches.
func (f *FS) notifyDone(kind string, id int64, name string, errno syscall.Errno) {
	if f.opts.notified != nil {
		f.opts.notified(kind, id, name, errno)
	}
	switch errno {
	case 0:
	case syscall.ENOENT:
		// Expected now and then: the kernel forgot the inode while the
		// notification was on its way, or (for an entry) doesn't have the
		// entry cached. Either way it has nothing to drop.
		f.opts.Log.Debug("cache notification for something the kernel doesn't have", "kind", kind, "node", id, "name", name)
	default:
		f.opts.Log.Warn("cache notification failed", "kind", kind, "node", id, "name", name, "err", errno)
	}
}

type node struct {
	fs.Inode
	fsys *FS
	id   int64
}

var (
	_ fs.NodeLookuper    = (*node)(nil)
	_ fs.NodeGetattrer   = (*node)(nil)
	_ fs.NodeReaddirer   = (*node)(nil)
	_ fs.NodeOpener      = (*node)(nil)
	_ fs.NodeReader      = (*node)(nil)
	_ fs.NodeReleaser    = (*node)(nil)
	_ fs.NodeGetxattrer  = (*node)(nil)
	_ fs.NodeListxattrer = (*node)(nil)
	_ fs.NodeStatfser    = (*node)(nil)
	_ fs.NodeWriter      = (*node)(nil)
	_ fs.NodeFsyncer     = (*node)(nil)
	_ fs.NodeSetattrer   = (*node)(nil)
	_ fs.NodeCreater     = (*node)(nil)
	_ fs.NodeMkdirer     = (*node)(nil)
	_ fs.NodeUnlinker    = (*node)(nil)
	_ fs.NodeRmdirer     = (*node)(nil)
	_ fs.NodeRenamer     = (*node)(nil)
	_ fs.NodeLinker      = (*node)(nil)
	_ fs.NodeOnForgetter = (*node)(nil)
)

// Mount mounts the filesystem on dir. Call Unmount (or Wait) afterwards.
func Mount(dir string, o Options) (*FS, error) {
	if o.ListWait == 0 {
		o.ListWait = 10 * time.Second
	}
	f := &FS{opts: o, uid: uint32(os.Getuid()), gid: uint32(os.Getgid()), inodes: map[int64]*fs.Inode{}, refusedSeen: map[string]bool{},
		dir: dir, announcing: map[entry]announcement{}}
	root := &node{fsys: f, id: store.RootID}
	// All set before mounting: the kernel can send requests as soon as
	// fs.Mount has mounted, before it returns (the race detector caught
	// lookups reading inodes while it was being filled in, #86).
	f.inodes[store.RootID] = root.EmbeddedInode()
	f.inval = make(chan nodemgr.Change, 1024)
	f.done = make(chan struct{})
	timeout := time.Second
	srv, err := fs.Mount(dir, root, &fs.Options{
		MountOptions: fuse.MountOptions{
			FsName:  o.FsName,
			Name:    "fetchmount",
			Options: []string{"default_permissions"},
			// Max readahead/write are left at go-fuse defaults for M0.
			Debug: o.Debug,
		},
		EntryTimeout:    &timeout,
		AttrTimeout:     &timeout,
		RootStableAttr:  &fs.StableAttr{Ino: uint64(store.RootID), Mode: fuse.S_IFDIR},
		UID:             f.uid,
		GID:             f.gid,
		NullPermissions: false,
	})
	if err != nil {
		return nil, err
	}
	f.server = srv
	go f.invalidator()
	return f, nil
}

// Invalidate drops what the kernel caches about a node changed behind the
// mount's back (a remote change, a conflict): its pages if its content was
// replaced, and the directory entry if it came or went. Entries that came
// or went are also announced to inotify watchers (file managers), which
// see nothing otherwise. It never blocks: notifications are sent from
// another goroutine, since sending one from inside a request for the same
// inode would deadlock.
func (f *FS) Invalidate(c nodemgr.Change) {
	if !c.Content && c.Name == "" {
		return
	}
	select {
	case f.inval <- c:
	default:
		// Too many at once: the kernel's 1 s attribute and entry timeouts
		// catch up; only replaced content could be served stale.
		f.opts.Log.Warn("dropping a cache invalidation", "path", c.Path)
	}
}

func (f *FS) invalidator() {
	// announce makes requests from this thread; FUSE reports the thread.
	runtime.LockOSThread()
	f.announcer.Store(int32(unix.Gettid()))
	for {
		var c nodemgr.Change
		select {
		case c = <-f.inval:
		case <-f.done:
			return
		}
		// Inodes the kernel doesn't have (never looked up, or forgotten)
		// have nothing cached.
		if c.Content && c.ID != 0 {
			if in := f.lookupInode(c.ID); in != nil {
				f.notifyContent(c.ID, in, 0, 0) // a size of 0: to the end
			}
		}
		if c.Name == "" {
			continue
		}
		// A directory nobody has looked up has no entries cached, and no
		// inotify watch: a watch holds its inode.
		parent := f.lookupInode(c.Parent)
		if parent == nil {
			continue
		}
		if c.Gone || c.Added {
			f.announce(c)
		}
		f.notifyEntry(c.Parent, parent, c.Name)
	}
}

// announcement is an entry the invalidator is announcing (see announce).
type announcement struct {
	gone bool
	id   int64 // the gone node
	dir  bool
}

// announce makes the kernel tell inotify watchers (file managers) about an
// entry that came or went behind its back, IN_CREATE or IN_DELETE, as if
// it had been created or deleted through the mount. FUSE has no
// notification for that: FUSE_NOTIFY_DELETE drops the entry but raises no
// event (Linux 6.17). So the invalidator's own thread creates or deletes
// the entry through the mount, and its requests get answers that change
// nothing: Lookup says a new entry isn't there yet and a gone one still
// is, Create and Mkdir answer with the existing node, and Unlink and
// Rmdir succeed. Requests from every other thread are served as usual.
func (f *FS) announce(c nodemgr.Change) {
	a := announcement{gone: c.Gone, id: c.ID, dir: c.Dir}
	if !c.Gone {
		n, err := f.opts.DB.Lookup(context.Background(), c.Parent, c.Name)
		if err != nil {
			return // gone again
		}
		a.dir = n.IsDir()
	}
	key := entry{c.Parent, c.Name}
	f.gmu.Lock()
	f.announcing[key] = a
	f.gmu.Unlock()
	defer func() {
		f.gmu.Lock()
		delete(f.announcing, key)
		f.gmu.Unlock()
	}()
	p := filepath.Join(f.dir, c.Path)
	f.forkMu.Lock()
	defer f.forkMu.Unlock()
	var err error
	switch {
	case c.Gone && a.dir:
		err = unix.Rmdir(p)
	case c.Gone:
		err = unix.Unlink(p)
	case a.dir:
		err = unix.Mkdir(p, 0o700)
	default:
		// Opened for writing so that closing it says the file is complete
		// (IN_CLOSE_WRITE): GLib holds back a new file until then.
		var fd int
		if fd, err = unix.Open(p, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC, 0o600); err == nil {
			unix.Close(fd)
		}
	}
	if err != nil {
		// EEXIST: another program looked the new entry up in between, so
		// the kernel has it already. ENOENT: it changed again.
		f.opts.Log.Debug("announcing an entry", "path", c.Path, "gone", c.Gone, "err", err)
	}
}

// announced returns the announcement that request ctx is making for entry
// (parent, name), if it is one.
func (f *FS) announced(ctx context.Context, parent int64, name string) (announcement, bool) {
	caller, ok := fuse.FromContext(ctx)
	if !ok || int32(caller.Pid) != f.announcer.Load() {
		return announcement{}, false
	}
	f.gmu.Lock()
	defer f.gmu.Unlock()
	a, ok := f.announcing[entry{parent, name}]
	return a, ok
}

// Unmount unmounts the filesystem.
func (f *FS) Unmount() error {
	f.forkMu.Lock()
	err := f.server.Unmount()
	f.forkMu.Unlock()
	if err == nil {
		f.stopInval.Do(func() { close(f.done) })
	}
	return err
}

// Detach unmounts the filesystem lazily (fusermount3 -z): the mount
// disappears now, and the kernel lets go of it once no file of it is open.
func (f *FS) Detach() error {
	f.forkMu.Lock()
	defer f.forkMu.Unlock()
	if out, err := exec.Command("fusermount3", "-u", "-z", f.dir).CombinedOutput(); err != nil {
		return fmt.Errorf("%v: %s", err, out)
	}
	return nil
}

// Wait blocks until the filesystem is unmounted.
func (f *FS) Wait() { f.server.Wait() }

// fillAttr reports a node's attributes. A file whose content is local
// reports its local file's size and times (which change as it is written);
// a stub reports the remote's, with no blocks, so du shows real local
// usage (§8.2). Either way it's local: no network.
func (f *FS) fillAttr(ctx context.Context, n *store.Node, a *fuse.Attr) {
	a.Ino = uint64(n.ID)
	a.Size = uint64(n.Size)
	a.Uid, a.Gid = f.uid, f.gid
	a.Blksize = 4096
	if n.IsDir() {
		a.Mode = fuse.S_IFDIR | n.Mode
		if n.Locked {
			// Nothing can be added to it: file managers don't offer to.
			a.Mode &^= 0o222
		}
		a.Nlink = 2
		// The size local filesystems give a small directory. KIO reads
		// a folder's .directory (its icon in Dolphin) only if the folder
		// has a size: one of 0 marks an autofs mount point not mounted
		// yet (issue #64).
		a.Size = dirSize
	} else {
		a.Mode = fuse.S_IFREG | n.Mode
		a.Nlink = 1
		if n.State != store.StateStub {
			if st, err := f.opts.Nodes.Stat(ctx, n.ID); err == nil {
				a.Size, a.Blocks = uint64(st.Size), uint64(st.Blocks)
				mt, ct := time.Unix(0, st.Mtim.Nano()), time.Unix(0, st.Ctim.Nano())
				at := time.Unix(0, st.Atim.Nano())
				a.SetTimes(&at, &mt, &ct)
				return
			}
			a.Blocks = (a.Size + 511) / 512
		}
	}
	mt := n.MTime
	if n.ID == store.RootID {
		// Its .directory changed: the root's time changes, as a local
		// directory's does when an entry is replaced. KIO refreshes an
		// item (and reads its icon again) only if its attributes changed.
		if t := f.iconChanged.Load(); t > mt.UnixNano() {
			mt = time.Unix(0, t)
		}
	}
	if !mt.IsZero() {
		a.SetTimes(&mt, &mt, &mt)
	}
}

const dirSize = 4096

func (f *FS) stable(n *store.Node) fs.StableAttr {
	mode := uint32(fuse.S_IFREG)
	if n.IsDir() {
		mode = fuse.S_IFDIR
	}
	return fs.StableAttr{Ino: uint64(n.ID), Mode: mode}
}

// waitListed lists directory id if the walk hasn't yet; errors are logged
// and otherwise ignored (the caller serves what the DB has).
func (f *FS) waitListed(ctx context.Context, dir *store.Node) {
	if dir.Listed || f.opts.Lister == nil || (f.opts.Conn != nil && f.opts.Conn.Offline()) {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, f.opts.ListWait)
	defer cancel()
	if err := f.opts.Lister.WaitListed(ctx, dir.ID); err != nil {
		f.opts.Log.Warn("directory not listed yet", "node", dir.ID, "err", err)
	}
}

func errno(err error) syscall.Errno {
	var en syscall.Errno
	switch {
	case err == nil:
		return 0
	case errors.As(err, &en):
		return en
	case errors.Is(err, store.ErrNotFound):
		return syscall.ENOENT
	case errors.Is(err, context.Canceled):
		return syscall.EINTR
	default:
		return syscall.EIO
	}
}

func (n *node) get(ctx context.Context) (*store.Node, syscall.Errno) {
	sn, err := n.fsys.opts.DB.Get(ctx, n.id)
	if err != nil {
		n.fsys.opts.Log.Error("getattr", "node", n.id, "err", err)
		return nil, errno(err)
	}
	return sn, 0
}

// Lookup implements fs.NodeLookuper.
func (n *node) Lookup(ctx context.Context, name string, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	if a, ok := n.fsys.announced(ctx, n.id, name); ok {
		if !a.gone {
			return nil, syscall.ENOENT
		}
		return n.goneChild(ctx, a, out), 0
	}
	db := n.fsys.opts.DB
	child, err := db.Lookup(ctx, n.id, name)
	if errors.Is(err, store.ErrNotFound) && n.isFolderIcon(name) {
		return n.lookupFolderIcon(ctx, out)
	}
	if errors.Is(err, store.ErrNotFound) {
		parent, e := n.get(ctx)
		if e != 0 {
			return nil, e
		}
		// Looked up again even if the parent is listed: its listing may
		// have been committed since the first lookup.
		n.fsys.waitListed(ctx, parent)
		child, err = db.Lookup(ctx, n.id, name)
	}
	if err != nil {
		return nil, errno(err)
	}
	n.fsys.fillAttr(ctx, child, &out.Attr)
	return n.childInode(ctx, child.ID, n.fsys.stable(child)), 0
}

// Getattr implements fs.NodeGetattrer.
func (n *node) Getattr(ctx context.Context, fh fs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	sn, e := n.get(ctx)
	if e != 0 {
		return e
	}
	n.fsys.fillAttr(ctx, sn, &out.Attr)
	return 0
}

// Readdir implements fs.NodeReaddirer.
func (n *node) Readdir(ctx context.Context) (fs.DirStream, syscall.Errno) {
	dir, e := n.get(ctx)
	if e != 0 {
		return nil, e
	}
	n.fsys.waitListed(ctx, dir)
	kids, err := n.fsys.opts.DB.Children(ctx, n.id)
	if err != nil {
		return nil, errno(err)
	}
	ents := make([]fuse.DirEntry, 0, len(kids)+1)
	icon := n.id == store.RootID
	for _, k := range kids {
		st := n.fsys.stable(k)
		ents = append(ents, fuse.DirEntry{Name: k.Name, Ino: st.Ino, Mode: st.Mode})
		if k.Name == store.FolderIconName {
			icon = false // a synced directory of that name (node.Manager.Recover)
		}
	}
	if icon {
		if _, e := n.fsys.statFolderIcon(); e == 0 {
			ents = append(ents, fuse.DirEntry{Name: store.FolderIconName, Ino: folderIconIno, Mode: fuse.S_IFREG})
		}
	}
	return fs.NewListDirStream(ents), 0
}

// handle is an open file. Content is hydrated on the first read or write.
type handle struct {
	mu       sync.Mutex
	f        *os.File
	err      syscall.Errno // hydration failed; later reads on this handle fail at once
	writable bool
	append   bool
	wrote    bool // written since opened (or last fsync)
	// probe: opened read-only with O_NOATIME. Programs scanning files
	// (GIO's content type sniffing, indexers, backup tools) open them so;
	// opening a document doesn't. A probe never downloads a stub.
	probe bool
	// counted: the node manager counts this handle as open (Opened), so
	// the file isn't freed while it is.
	counted bool
}

// Open implements fs.NodeOpener. It never touches the network: a stub is
// hydrated on the first read or write, and one opened with O_TRUNC never
// needs to be.
func (n *node) Open(ctx context.Context, flags uint32) (fs.FileHandle, uint32, syscall.Errno) {
	h := &handle{
		writable: flags&syscall.O_ACCMODE != syscall.O_RDONLY,
		append:   flags&syscall.O_APPEND != 0,
	}
	h.probe = !h.writable && flags&syscall.O_NOATIME != 0
	nodes := n.fsys.opts.Nodes
	if !h.probe {
		// Probes aren't use: an indexer reading a file shouldn't keep it
		// downloaded.
		nodes.Opened(n.id)
		h.counted = true
	}
	if !h.writable {
		if n.cloudOnly(ctx) {
			// Without FOPEN_KEEP_CACHE the kernel drops the inode's cached
			// pages at open, so the first read reaches us and downloads
			// the file. Pages left from before it was freed are stale: the
			// invalidation sent when it was freed is asynchronous and can
			// be dropped, and a read served from them would leave the file
			// cloud-only while it looks readable.
			//
			// The same goes for probes: they never download, so a probe of
			// a placeholder gets an error rather than old content.
			//
			// The kernel drops the pages of the whole inode, not just this
			// handle's. Another handle reading the file then reads through
			// us again, which downloads it once and serves the same
			// content. A writable handle has no dirty pages to lose: the
			// mount doesn't use writeback caching, so its writes have
			// already reached us.
			//
			// If the file is downloaded between this check and the open,
			// its pages are dropped once for nothing, which is harmless.
			return h, 0, 0
		}
		// Nothing changes content under a reader except writes through
		// this mount, which keep the kernel's page cache up to date.
		return h, fuse.FOPEN_KEEP_CACHE, 0
	}
	if flags&syscall.O_TRUNC != 0 {
		if err := nodes.Truncate(ctx, n.id, 0); err != nil {
			if h.counted {
				nodes.Closed(n.id)
			}
			return nil, 0, errno(err)
		}
		h.wrote = true
	}
	nodes.OpenWriter(n.id)
	return h, 0, 0
}

// cloudOnly reports whether the node is a placeholder with no local
// content, from the database alone (Open never touches the network). If
// the lookup fails it says yes: dropping cached pages is always safe.
func (n *node) cloudOnly(ctx context.Context) bool {
	sn, err := n.fsys.opts.DB.Get(ctx, n.id)
	return err != nil || sn.State == store.StateStub
}

func (n *node) file(ctx context.Context, h *handle) (*os.File, syscall.Errno) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return n.fileLocked(ctx, h)
}

func (n *node) fileLocked(ctx context.Context, h *handle) (*os.File, syscall.Errno) {
	if h.f != nil {
		return h.f, 0
	}
	if h.err != 0 {
		// The kernel may queue several reads (e.g. readahead) per open; don't
		// make each wait for its own hydration attempt. A new open retries.
		return nil, h.err
	}
	before, e := n.get(ctx)
	if e != 0 {
		return nil, e
	}
	if before.State == store.StateStub {
		if n.fsys.refused(ctx, n.id, h.probe) {
			h.err = syscall.EIO
			return nil, h.err
		}
		// Which program downloads what: the way to find unwanted downloads.
		if caller, ok := fuse.FromContext(ctx); ok && n.fsys.opts.NoHydrate != nil {
			p := n.fsys.opts.NoHydrate.Read(caller.Pid)
			n.fsys.opts.Log.Info("download on first read", "node", n.id, "pid", caller.Pid, "thread", p.Comm, "main", p.Main, "program", p.String())
		}
	}
	// A program is waiting on this read: its download goes ahead of
	// background work queued for the remote (#137).
	if err := n.fsys.opts.Hydrator.Ensure(remote.Foreground(ctx), n.id); err != nil {
		if !errors.Is(err, context.Canceled) {
			n.fsys.opts.Log.Warn("read of stub failed", "node", n.id, "err", err)
			h.err = errno(err)
		}
		if errors.Is(err, conn.ErrOffline) && n.fsys.opts.OnUnavailable != nil {
			n.fsys.opts.OnUnavailable(n.id)
		}
		return nil, errno(err)
	}
	flags := os.O_RDONLY
	if h.writable {
		flags = os.O_RDWR
		if h.append {
			flags |= os.O_APPEND
		}
	}
	f, err := n.fsys.opts.Nodes.OpenContent(ctx, n.id, flags)
	if err != nil {
		n.fsys.opts.Log.Error("opening local content", "node", n.id, "err", err)
		return nil, syscall.EIO
	}
	h.f = f
	if before.State == store.StateStub {
		// st_blocks (and the size, if the remote changed) are now different.
		// Invalidate the kernel's cached attributes; a negative offset
		// leaves the page cache alone. Done asynchronously: notifications
		// must not be sent from inside a request for the same inode.
		go n.fsys.notifyContent(n.id, n.EmbeddedInode(), -1, 0)
	}
	return f, 0
}

// refused reports whether the request ctx may not download node id: the
// program is on the no-hydrate list, or (probe) it opened the file as a
// probe. Each refused program is logged once.
func (f *FS) refused(ctx context.Context, id int64, probe bool) bool {
	caller, ok := fuse.FromContext(ctx)
	if !ok || f.opts.NoHydrate == nil {
		return probe
	}
	p, pat, refused := f.opts.NoHydrate.Refused(caller.Pid)
	msg := "not downloading cloud-only files for this program (no_hydrate)"
	if !refused {
		if !probe {
			return false
		}
		p, pat = f.opts.NoHydrate.Read(caller.Pid), "O_NOATIME"
		msg = "not downloading cloud-only files for this program's probes (opened with O_NOATIME: content sniffing, indexing, backups)"
	}
	key := pat + "\x00" + p.Argv0
	f.rmu.Lock()
	first := !f.refusedSeen[key]
	f.refusedSeen[key] = true
	f.rmu.Unlock()
	if first {
		f.opts.Log.Info(msg, "program", p.String(), "pattern", pat, "node", id)
	} else {
		f.opts.Log.Debug("refused download", "pid", caller.Pid, "program", p.Argv0, "node", id)
	}
	return true
}

// Read implements fs.NodeReader.
func (n *node) Read(ctx context.Context, fh fs.FileHandle, dest []byte, off int64) (fuse.ReadResult, syscall.Errno) {
	h, ok := fh.(*handle)
	if !ok {
		return nil, syscall.EBADF
	}
	f, e := n.file(ctx, h)
	if e != 0 {
		return nil, e
	}
	m, err := f.ReadAt(dest, off)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, fs.ToErrno(err)
	}
	return fuse.ReadResultData(dest[:m]), 0
}

// Write implements fs.NodeWriter.
func (n *node) Write(ctx context.Context, fh fs.FileHandle, data []byte, off int64) (uint32, syscall.Errno) {
	h, ok := fh.(*handle)
	if !ok || !h.writable {
		return 0, syscall.EBADF
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	f, e := n.fileLocked(ctx, h)
	if e != 0 {
		return 0, e
	}
	nodes := n.fsys.opts.Nodes
	if !h.wrote {
		// Recorded before the data is written, so the DB never says clean
		// about a changed file.
		if err := nodes.MarkDirty(context.WithoutCancel(ctx), n.id); err != nil {
			n.fsys.opts.Log.Error("recording a write", "node", n.id, "err", err)
			return 0, errno(err)
		}
		h.wrote = true
	}
	// pwrite on an O_APPEND descriptor appends, whatever the offset.
	w, err := syscall.Pwrite(int(f.Fd()), data, off)
	if err != nil {
		return uint32(max(w, 0)), fs.ToErrno(err)
	}
	if err := nodes.FlushIfOld(context.WithoutCancel(ctx), n.id); err != nil {
		n.fsys.opts.Log.Warn("queueing upload", "node", n.id, "err", err)
	}
	return uint32(w), 0
}

// Fsync implements fs.NodeFsyncer: the data is synced locally and an
// upload is queued.
func (n *node) Fsync(ctx context.Context, fh fs.FileHandle, flags uint32) syscall.Errno {
	h, ok := fh.(*handle)
	if !ok {
		return 0
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.f != nil {
		if err := h.f.Sync(); err != nil {
			return fs.ToErrno(err)
		}
	}
	if h.wrote {
		if err := n.fsys.opts.Nodes.Changed(context.WithoutCancel(ctx), n.id); err != nil {
			return errno(err)
		}
		h.wrote = false
	}
	return 0
}

// Release implements fs.NodeReleaser. Changes made through the handle are
// queued for upload (after the debounce).
func (n *node) Release(ctx context.Context, fh fs.FileHandle) syscall.Errno {
	h, ok := fh.(*handle)
	if !ok {
		return 0
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.f != nil {
		h.f.Close()
		h.f = nil
	}
	if h.writable {
		if err := n.fsys.opts.Nodes.CloseWriter(context.Background(), n.id, h.wrote); err != nil {
			n.fsys.opts.Log.Error("queueing upload", "node", n.id, "err", err)
		}
	}
	if h.counted {
		n.fsys.opts.Nodes.Closed(n.id)
		h.counted = false
	}
	return 0
}

// Setattr implements fs.NodeSetattrer (truncate, chmod, utimes).
func (n *node) Setattr(ctx context.Context, fh fs.FileHandle, in *fuse.SetAttrIn, out *fuse.AttrOut) syscall.Errno {
	nodes := n.fsys.opts.Nodes
	if uid, ok := in.GetUID(); ok && uid != n.fsys.uid {
		return syscall.EPERM
	}
	if gid, ok := in.GetGID(); ok && gid != n.fsys.gid {
		return syscall.EPERM
	}
	if size, ok := in.GetSize(); ok {
		sn, e := n.get(ctx)
		if e != 0 {
			return e
		}
		if sn.State == store.StateStub && size != 0 {
			// Keeping part of the content means having it first, while
			// the program waits (#137).
			if err := n.fsys.opts.Hydrator.Ensure(remote.Foreground(ctx), n.id); err != nil {
				return errno(err)
			}
		}
		if err := nodes.Truncate(ctx, n.id, int64(size)); err != nil {
			return errno(err)
		}
	}
	if mode, ok := in.GetMode(); ok {
		if err := nodes.Chmod(ctx, n.id, mode); err != nil {
			return errno(err)
		}
	}
	at, aok := in.GetATime()
	mt, mok := in.GetMTime()
	if aok || mok {
		var ap, mp *time.Time
		if aok {
			ap = &at
		}
		if mok {
			mp = &mt
		}
		if err := nodes.SetTimes(ctx, n.id, ap, mp); err != nil {
			return errno(err)
		}
	}
	return n.Getattr(ctx, fh, out)
}

// newChild returns the inode for a node just created in n.
func (n *node) newChild(ctx context.Context, c *store.Node, out *fuse.EntryOut) *fs.Inode {
	n.fsys.fillAttr(ctx, c, &out.Attr)
	return n.childInode(ctx, c.ID, n.fsys.stable(c))
}

// existing returns the node announce is creating.
func (n *node) existing(ctx context.Context, name string, dir bool) (*store.Node, syscall.Errno) {
	c, err := n.fsys.opts.DB.Lookup(ctx, n.id, name)
	if err != nil {
		return nil, errno(err)
	}
	if c.IsDir() != dir {
		return nil, syscall.EEXIST // replaced in between
	}
	return c, 0
}

// goneChild returns an inode for the gone node announce is deleting: the
// kernel's, if it still has one.
func (n *node) goneChild(ctx context.Context, a announcement, out *fuse.EntryOut) *fs.Inode {
	st := fs.StableAttr{Ino: uint64(a.id), Mode: fuse.S_IFREG}
	out.Attr = fuse.Attr{Ino: st.Ino, Mode: fuse.S_IFREG | 0o600, Nlink: 1, Owner: fuse.Owner{Uid: n.fsys.uid, Gid: n.fsys.gid}}
	if a.dir {
		st.Mode = fuse.S_IFDIR
		out.Attr.Mode, out.Attr.Nlink = fuse.S_IFDIR|0o700, 2
	}
	return n.childInode(ctx, a.id, st)
}

// Create implements fs.NodeCreater.
func (n *node) Create(ctx context.Context, name string, flags uint32, mode uint32, out *fuse.EntryOut) (*fs.Inode, fs.FileHandle, uint32, syscall.Errno) {
	if _, ok := n.fsys.announced(ctx, n.id, name); ok {
		c, e := n.existing(ctx, name, false)
		if e != 0 {
			return nil, nil, 0, e
		}
		return n.newChild(ctx, c, out), &handle{}, 0, 0 // opened for nothing
	}
	c, f, err := n.fsys.opts.Nodes.Create(ctx, n.id, name, mode&0o7777, int(flags))
	if err != nil {
		return nil, nil, 0, errno(err)
	}
	h := &handle{f: f, writable: true, append: flags&syscall.O_APPEND != 0, counted: true}
	n.fsys.opts.Nodes.Opened(c.ID)
	return n.newChild(ctx, c, out), h, 0, 0
}

// Mkdir implements fs.NodeMkdirer.
func (n *node) Mkdir(ctx context.Context, name string, mode uint32, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	if _, ok := n.fsys.announced(ctx, n.id, name); ok {
		c, e := n.existing(ctx, name, true)
		if e != 0 {
			return nil, e
		}
		return n.newChild(ctx, c, out), 0
	}
	c, err := n.fsys.opts.Nodes.Mkdir(ctx, n.id, name, mode&0o7777)
	if err != nil {
		return nil, errno(err)
	}
	return n.newChild(ctx, c, out), 0
}

// Unlink implements fs.NodeUnlinker.
func (n *node) Unlink(ctx context.Context, name string) syscall.Errno {
	if _, ok := n.fsys.announced(ctx, n.id, name); ok {
		return 0
	}
	return n.refuseFolderIcon(name, errno(n.fsys.opts.Nodes.Unlink(ctx, n.id, name)))
}

// isFolderIcon reports whether name in n is the root's .directory (when
// the DB has no node of that name: see node.Manager.Recover).
func (n *node) isFolderIcon(name string) bool {
	return n.id == store.RootID && name == store.FolderIconName
}

// refuseFolderIcon turns ENOENT for the root's .directory, which has no
// node, into EPERM if the file is there: it is the daemon's.
func (n *node) refuseFolderIcon(name string, e syscall.Errno) syscall.Errno {
	if e == syscall.ENOENT && n.isFolderIcon(name) {
		if _, e2 := n.fsys.statFolderIcon(); e2 == 0 {
			return syscall.EPERM
		}
	}
	return e
}

// Rmdir implements fs.NodeRmdirer.
func (n *node) Rmdir(ctx context.Context, name string) syscall.Errno {
	if _, ok := n.fsys.announced(ctx, n.id, name); ok {
		return 0
	}
	return errno(n.fsys.opts.Nodes.Rmdir(ctx, n.id, name))
}

// Rename implements fs.NodeRenamer. RENAME_EXCHANGE isn't supported.
func (n *node) Rename(ctx context.Context, name string, newParent fs.InodeEmbedder, newName string, flags uint32) syscall.Errno {
	const noReplace, exchange, whiteout = 1, 2, 4
	if flags&(exchange|whiteout) != 0 {
		return syscall.EINVAL
	}
	np, ok := newParent.(*node)
	if !ok {
		return syscall.EXDEV
	}
	return n.refuseFolderIcon(name, errno(n.fsys.opts.Nodes.Rename(ctx, n.id, name, np.id, newName, flags&noReplace != 0)))
}

// Link implements fs.NodeLinker: hard links aren't supported (§8.6).
func (n *node) Link(ctx context.Context, target fs.InodeEmbedder, name string, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	return nil, syscall.EPERM
}

func (f *FS) status(ctx context.Context, n *store.Node) string {
	st, _, err := status.Lookup(ctx, f.opts.DB, f.opts.Activity, n)
	if err != nil {
		// Without the conflict flag rather than failing the xattr.
		return status.Of(n, status.Flags{})
	}
	return st
}

// Getxattr implements fs.NodeGetxattrer.
func (n *node) Getxattr(ctx context.Context, attr string, dest []byte) (uint32, syscall.Errno) {
	var v string
	switch {
	case attr == StatusXattr:
		sn, e := n.get(ctx)
		if e != 0 {
			return 0, e
		}
		v = n.fsys.status(ctx, sn)
	case attr == PinnedXattr:
		p, err := n.fsys.opts.DB.Pinned(ctx, n.id)
		if err != nil {
			return 0, errno(err)
		}
		v = "0"
		if p {
			v = "1"
		}
	case attr == ViewOnlineXattr:
		sn, e := n.get(ctx)
		if e != 0 {
			return 0, e
		}
		v = "0"
		if nodes := n.fsys.opts.Nodes; nodes != nil {
			if _, err := nodes.WebID(sn); err == nil {
				v = "1"
			}
		}
	case attr == ConnectivityXattr && n.id == store.RootID && n.fsys.opts.Conn != nil:
		v = n.fsys.opts.Conn.State().String()
	case attr == ProfileXattr && n.id == store.RootID && n.fsys.opts.Profile != nil:
		var err error
		if v, err = n.fsys.opts.Profile(ctx); err != nil {
			return 0, errno(err)
		}
	case attr == FolderIconsXattr && n.id == store.RootID && n.fsys.opts.FolderIcons != "":
		v = n.fsys.opts.FolderIcons
	default:
		return 0, syscall.ENODATA
	}
	return xattrValue(v, dest)
}

func xattrValue(v string, dest []byte) (uint32, syscall.Errno) {
	if len(dest) == 0 {
		return uint32(len(v)), 0
	}
	if len(dest) < len(v) {
		return uint32(len(v)), syscall.ERANGE
	}
	return uint32(copy(dest, v)), 0
}

// Listxattr implements fs.NodeListxattrer.
func (n *node) Listxattr(ctx context.Context, dest []byte) (uint32, syscall.Errno) {
	v := StatusXattr + "\x00" + PinnedXattr + "\x00" + ViewOnlineXattr + "\x00"
	if n.id == store.RootID && n.fsys.opts.Conn != nil {
		v += ConnectivityXattr + "\x00"
	}
	if n.id == store.RootID && n.fsys.opts.Profile != nil {
		v += ProfileXattr + "\x00"
	}
	if n.id == store.RootID && n.fsys.opts.FolderIcons != "" {
		v += FolderIconsXattr + "\x00"
	}
	return xattrValue(v, dest)
}

// Statfs implements fs.NodeStatfser: the local filesystem's numbers (§8.2).
func (n *node) Statfs(ctx context.Context, out *fuse.StatfsOut) syscall.Errno {
	var st syscall.Statfs_t
	if err := n.fsys.opts.Nodes.Backing().Statfs(&st); err != nil {
		return fs.ToErrno(err)
	}
	out.FromStatfsT(&st)
	return 0
}
