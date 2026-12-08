package fuse

import (
	"context"
	"errors"
	"io"
	"math"
	"os"
	"syscall"
	"time"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
	"golang.org/x/sys/unix"

	"github.com/PaulTrampert/fetchmount/internal/backing"
	"github.com/PaulTrampert/fetchmount/internal/store"
)

// folderIconIno is the inode number of the root's .directory: node IDs
// count up from 1, so it can't be one.
const folderIconIno = math.MaxUint64 - 1

// folderIcon is the root's .directory (store.FolderIconName), which the
// daemon keeps for KDE's folder icon (issue #64). It has no node: it is a
// local file the mount shows read-only, straight from the backing
// directory. It isn't synced, so its status is local-only.
type folderIcon struct {
	fs.Inode
	fsys *FS
}

var (
	_ fs.NodeGetattrer   = (*folderIcon)(nil)
	_ fs.NodeOpener      = (*folderIcon)(nil)
	_ fs.NodeReader      = (*folderIcon)(nil)
	_ fs.NodeReleaser    = (*folderIcon)(nil)
	_ fs.NodeSetattrer   = (*folderIcon)(nil)
	_ fs.NodeGetxattrer  = (*folderIcon)(nil)
	_ fs.NodeListxattrer = (*folderIcon)(nil)
)

// statFolderIcon returns the backing file's attributes, or ENOENT if
// there is no such file (or not a regular file with content).
func (f *FS) statFolderIcon() (*unix.Stat_t, syscall.Errno) {
	st, err := f.opts.Nodes.Backing().Stat(store.FolderIconName)
	if errors.Is(err, os.ErrNotExist) {
		return nil, syscall.ENOENT
	}
	if err != nil {
		return nil, fs.ToErrno(err)
	}
	if !backing.IsRegular(st) || backing.IsStub(st) {
		return nil, syscall.ENOENT
	}
	return st, 0
}

func (f *FS) folderIconAttr(st *unix.Stat_t, a *fuse.Attr) {
	a.Ino = folderIconIno
	a.Mode = fuse.S_IFREG | 0o444
	a.Nlink = 1
	a.Size, a.Blocks = uint64(st.Size), uint64(st.Blocks)
	a.Uid, a.Gid = f.uid, f.gid
	a.Blksize = 4096
	mt, ct := time.Unix(0, st.Mtim.Nano()), time.Unix(0, st.Ctim.Nano())
	at := time.Unix(0, st.Atim.Nano())
	a.SetTimes(&at, &mt, &ct)
}

// lookupFolderIcon answers a lookup of the root's .directory.
func (n *node) lookupFolderIcon(ctx context.Context, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	f := n.fsys
	st, e := f.statFolderIcon()
	if e != 0 {
		return nil, e
	}
	f.folderIconAttr(st, &out.Attr)
	f.imu.Lock()
	defer f.imu.Unlock()
	if f.folderIcon == nil {
		// Persistent: the one inode for it, so FolderIconChanged always
		// has the kernel's.
		f.folderIcon = n.NewPersistentInode(ctx, &folderIcon{fsys: f}, fs.StableAttr{Ino: folderIconIno, Mode: fuse.S_IFREG})
	}
	return f.folderIcon, 0
}

// FolderIconChanged drops what the kernel caches of the root's
// .directory, after the daemon rewrote, added or removed it, and gives
// the root a new modification time (see fillAttr). Not to be called from
// inside a request.
func (f *FS) FolderIconChanged() {
	f.iconChanged.Store(time.Now().UnixNano())
	f.imu.Lock()
	in := f.folderIcon
	root := f.inodes[store.RootID]
	f.imu.Unlock()
	if in != nil {
		f.notifyContent(0, in, 0, 0)
	}
	if root != nil {
		f.notifyEntry(store.RootID, root, store.FolderIconName)
		f.notifyContent(store.RootID, root, -1, 0) // its attributes only
	}
}

// Getattr implements fs.NodeGetattrer.
func (n *folderIcon) Getattr(ctx context.Context, fh fs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	st, e := n.fsys.statFolderIcon()
	if e != 0 {
		return e
	}
	n.fsys.folderIconAttr(st, &out.Attr)
	return 0
}

// Open implements fs.NodeOpener: read-only. Without FOPEN_KEEP_CACHE the
// kernel drops the file's cached pages at open: the daemon rewrites it
// behind the kernel's back.
func (n *folderIcon) Open(ctx context.Context, flags uint32) (fs.FileHandle, uint32, syscall.Errno) {
	if flags&syscall.O_ACCMODE != syscall.O_RDONLY || flags&syscall.O_TRUNC != 0 {
		return nil, 0, syscall.EACCES
	}
	f, err := n.fsys.opts.Nodes.Backing().OpenFile(store.FolderIconName, unix.O_RDONLY, 0)
	if err != nil {
		return nil, 0, fs.ToErrno(err)
	}
	return &handle{f: f}, 0, 0
}

// Read implements fs.NodeReader.
func (n *folderIcon) Read(ctx context.Context, fh fs.FileHandle, dest []byte, off int64) (fuse.ReadResult, syscall.Errno) {
	h, ok := fh.(*handle)
	if !ok || h.f == nil {
		return nil, syscall.EBADF
	}
	m, err := h.f.ReadAt(dest, off)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, fs.ToErrno(err)
	}
	return fuse.ReadResultData(dest[:m]), 0
}

// Release implements fs.NodeReleaser.
func (n *folderIcon) Release(ctx context.Context, fh fs.FileHandle) syscall.Errno {
	if h, ok := fh.(*handle); ok && h.f != nil {
		h.f.Close()
	}
	return 0
}

// Setattr implements fs.NodeSetattrer: the file is the daemon's.
func (n *folderIcon) Setattr(ctx context.Context, fh fs.FileHandle, in *fuse.SetAttrIn, out *fuse.AttrOut) syscall.Errno {
	return syscall.EPERM
}

// Getxattr implements fs.NodeGetxattrer.
func (n *folderIcon) Getxattr(ctx context.Context, attr string, dest []byte) (uint32, syscall.Errno) {
	switch attr {
	case StatusXattr:
		return xattrValue(StatusLocalOnly, dest)
	case PinnedXattr, ViewOnlineXattr:
		return xattrValue("0", dest)
	}
	return 0, syscall.ENODATA
}

// Listxattr implements fs.NodeListxattrer.
func (n *folderIcon) Listxattr(ctx context.Context, dest []byte) (uint32, syscall.Errno) {
	return xattrValue(StatusXattr+"\x00"+PinnedXattr+"\x00", dest)
}
