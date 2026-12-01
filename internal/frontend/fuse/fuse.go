// Package fuse is the FUSE frontend (PLAN.md §4 Option A, §8.2–8.4).
//
// Metadata operations (lookup, getattr, readdir, statfs, getxattr) are
// answered from the local DB only. The one exception is a directory the
// first walk hasn't reached yet: it is listed first, with a bounded wait.
// Content is hydrated on the first read, never on open.
//
// M0 is read-only: the filesystem is mounted "ro".
package fuse

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"sync"
	"syscall"
	"time"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"

	"github.com/PaulTrampert/cloud-fs/internal/conn"
	nodemgr "github.com/PaulTrampert/cloud-fs/internal/node"
	"github.com/PaulTrampert/cloud-fs/internal/store"
)

// StatusXattr exposes a node's sync state (PLAN.md §10.1).
const StatusXattr = "user.cloudfs.status"

// ConnectivityXattr, on the mount root only, exposes the connectivity
// monitor's state: online, degraded or offline.
const ConnectivityXattr = "user.cloudfs.connectivity"

// Status values reported through StatusXattr.
const (
	StatusCloudOnly = "cloud-only" // stub
	StatusLocal     = "local"      // hydrated
	StatusDir       = "dir"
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
	Log  *slog.Logger
	// ListWait bounds how long lookup/readdir wait for an unlisted directory.
	ListWait time.Duration
	// FsName is shown as the mount source (e.g. "cloudfs:work").
	FsName string
	Debug  bool
}

// FS is a mounted cloud-fs filesystem.
type FS struct {
	opts   Options
	server *fuse.Server
	uid    uint32
	gid    uint32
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
)

// Mount mounts the filesystem on dir. Call Unmount (or Wait) afterwards.
func Mount(dir string, o Options) (*FS, error) {
	if o.ListWait == 0 {
		o.ListWait = 10 * time.Second
	}
	f := &FS{opts: o, uid: uint32(os.Getuid()), gid: uint32(os.Getgid())}
	root := &node{fsys: f, id: store.RootID}
	timeout := time.Second
	srv, err := fs.Mount(dir, root, &fs.Options{
		MountOptions: fuse.MountOptions{
			FsName:  o.FsName,
			Name:    "cloudfs",
			Options: []string{"ro", "default_permissions"},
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
	return f, nil
}

// Unmount unmounts the filesystem.
func (f *FS) Unmount() error { return f.server.Unmount() }

// Wait blocks until the filesystem is unmounted.
func (f *FS) Wait() { f.server.Wait() }

func (f *FS) fillAttr(n *store.Node, a *fuse.Attr) {
	a.Ino = uint64(n.ID)
	a.Size = uint64(n.Size)
	a.Uid, a.Gid = f.uid, f.gid
	a.Blksize = 4096
	if n.IsDir() {
		a.Mode = fuse.S_IFDIR | n.Mode
		a.Nlink = 2
	} else {
		a.Mode = fuse.S_IFREG | n.Mode
		a.Nlink = 1
		// Stubs use no disk blocks, so du shows real local usage (§8.2).
		if n.State != store.StateStub {
			a.Blocks = (a.Size + 511) / 512
		}
	}
	if !n.MTime.IsZero() {
		a.SetTimes(&n.MTime, &n.MTime, &n.MTime)
	}
}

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
	switch {
	case err == nil:
		return 0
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
	db := n.fsys.opts.DB
	child, err := db.Lookup(ctx, n.id, name)
	if errors.Is(err, store.ErrNotFound) {
		parent, e := n.get(ctx)
		if e != 0 {
			return nil, e
		}
		if parent.Listed {
			return nil, syscall.ENOENT
		}
		n.fsys.waitListed(ctx, parent)
		child, err = db.Lookup(ctx, n.id, name)
	}
	if err != nil {
		return nil, errno(err)
	}
	n.fsys.fillAttr(child, &out.Attr)
	return n.NewInode(ctx, &node{fsys: n.fsys, id: child.ID}, n.fsys.stable(child)), 0
}

// Getattr implements fs.NodeGetattrer.
func (n *node) Getattr(ctx context.Context, fh fs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	sn, e := n.get(ctx)
	if e != 0 {
		return e
	}
	n.fsys.fillAttr(sn, &out.Attr)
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
	ents := make([]fuse.DirEntry, 0, len(kids))
	for _, k := range kids {
		st := n.fsys.stable(k)
		ents = append(ents, fuse.DirEntry{Name: k.Name, Ino: st.Ino, Mode: st.Mode})
	}
	return fs.NewListDirStream(ents), 0
}

// handle is an open file. Content is hydrated on the first read.
type handle struct {
	mu  sync.Mutex
	f   *os.File
	err syscall.Errno // hydration failed; later reads on this handle fail at once
}

// Open implements fs.NodeOpener. It never touches the network.
func (n *node) Open(ctx context.Context, flags uint32) (fs.FileHandle, uint32, syscall.Errno) {
	if flags&syscall.O_ACCMODE != syscall.O_RDONLY {
		return nil, 0, syscall.EROFS
	}
	// Content never changes under an open file in M0, so the kernel may keep
	// its page cache across opens.
	return &handle{}, fuse.FOPEN_KEEP_CACHE, 0
}

func (n *node) file(ctx context.Context, h *handle) (*os.File, syscall.Errno) {
	h.mu.Lock()
	defer h.mu.Unlock()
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
	if err := n.fsys.opts.Hydrator.Ensure(ctx, n.id); err != nil {
		if !errors.Is(err, context.Canceled) {
			n.fsys.opts.Log.Warn("read of stub failed", "node", n.id, "err", err)
			h.err = errno(err)
		}
		return nil, errno(err)
	}
	f, err := n.fsys.opts.Nodes.OpenContent(ctx, n.id, os.O_RDONLY)
	if err != nil {
		n.fsys.opts.Log.Error("opening hydrated content", "node", n.id, "err", err)
		return nil, syscall.EIO
	}
	h.f = f
	if before.State == store.StateStub {
		// st_blocks (and the size, if the remote changed) are now different.
		// Invalidate the kernel's cached attributes; a negative offset
		// leaves the page cache alone. Done asynchronously: notifications
		// must not be sent from inside a request for the same inode.
		go n.NotifyContent(-1, 0)
	}
	return f, 0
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

// Release implements fs.NodeReleaser.
func (n *node) Release(ctx context.Context, fh fs.FileHandle) syscall.Errno {
	if h, ok := fh.(*handle); ok {
		h.mu.Lock()
		if h.f != nil {
			h.f.Close()
			h.f = nil
		}
		h.mu.Unlock()
	}
	return 0
}

func status(n *store.Node) string {
	switch {
	case n.IsDir():
		return StatusDir
	case n.State == store.StateStub:
		return StatusCloudOnly
	default:
		return StatusLocal
	}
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
		v = status(sn)
	case attr == ConnectivityXattr && n.id == store.RootID && n.fsys.opts.Conn != nil:
		v = n.fsys.opts.Conn.State().String()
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
	v := StatusXattr + "\x00"
	if n.id == store.RootID && n.fsys.opts.Conn != nil {
		v += ConnectivityXattr + "\x00"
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
