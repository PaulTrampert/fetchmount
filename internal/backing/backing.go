// Package backing is the shadowed-directory store (PLAN.md §6): file
// content lives in the real local target directory, underneath the FUSE
// mount, at the same relative paths the mount shows.
//
// The directory is opened (O_PATH) before mounting, and every operation
// goes through that descriptor with *at() system calls, so it reaches the
// files under the mount rather than the mount itself. If the daemon or the
// mount is down, the user still has a normal directory with every
// downloaded file in it. Stubs are empty files with mode 000 (and the
// user.fetchmount.stub xattr), so they can't be mistaken for empty files.
//
// The store's own files live in .fetchmount/ at the root: tmp/ for downloads
// in progress and upload/ for upload snapshots.
package backing

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// Names inside the store.
const (
	InternalDir = ".fetchmount"
	TmpDir      = InternalDir + "/tmp"
	UploadDir   = InternalDir + "/upload"
	// TrashDir keeps local files that were deleted on the remote, for a
	// while (PLAN.md §8.7). Names are "<unix nanoseconds>-<name>".
	TrashDir = InternalDir + "/trash"
	// StubXattr marks stub files (informational; IsStub decides).
	StubXattr = "user.fetchmount.stub"
)

// ErrNotEmpty is returned by Open for a directory that has content but
// isn't a fetchmount store.
var ErrNotEmpty = errors.New("backing: directory is not empty and is not a fetchmount directory")

// Dir is an open backing store.
type Dir struct {
	fd   int
	root string
}

// Open opens the store at root, which must be an existing directory: one
// already used as a store, or an empty one. It must be called before the
// FUSE filesystem is mounted on root.
func Open(root string) (*Dir, error) {
	fd, err := unix.Open(root, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: root, Err: err}
	}
	d := &Dir{fd: fd, root: root}
	if _, err := d.Stat(InternalDir); errors.Is(err, os.ErrNotExist) {
		names, err := d.ReadDir("")
		if err != nil {
			d.Close()
			return nil, err
		}
		if len(names) > 0 {
			d.Close()
			return nil, fmt.Errorf("%w: %s", ErrNotEmpty, root)
		}
	} else if err != nil {
		d.Close()
		return nil, err
	}
	for _, dir := range []string{InternalDir, TmpDir, UploadDir, TrashDir} {
		if err := d.Mkdir(dir, 0o700); err != nil {
			d.Close()
			return nil, err
		}
	}
	return d, nil
}

// Close releases the directory.
func (d *Dir) Close() error { return unix.Close(d.fd) }

// Root returns the directory's path (once mounted, the path shows the
// mount, not the store).
func (d *Dir) Root() string { return d.root }

func (d *Dir) pathErr(op, rel string, err error) error {
	if err == nil {
		return nil
	}
	return &os.PathError{Op: op, Path: path.Join(d.root, rel), Err: err}
}

// rel turns "" (the root) into ".".
func dot(rel string) string {
	if rel == "" {
		return "."
	}
	return rel
}

// Stat returns the attributes of rel without following a final symlink.
func (d *Dir) Stat(rel string) (*unix.Stat_t, error) {
	var st unix.Stat_t
	if err := unix.Fstatat(d.fd, dot(rel), &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return nil, d.pathErr("stat", rel, err)
	}
	return &st, nil
}

// OpenFile opens rel with the given flags (O_NOFOLLOW is added).
func (d *Dir) OpenFile(rel string, flags int, mode uint32) (*os.File, error) {
	fd, err := unix.Openat(d.fd, dot(rel), flags|unix.O_NOFOLLOW|unix.O_CLOEXEC, mode)
	if err != nil {
		return nil, d.pathErr("open", rel, err)
	}
	return os.NewFile(uintptr(fd), path.Join(d.root, rel)), nil
}

// MakeStub creates a stub at rel. It does nothing if something is already
// there.
func (d *Dir) MakeStub(rel string) error {
	fd, err := unix.Openat(d.fd, rel, unix.O_CREAT|unix.O_EXCL|unix.O_WRONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if errors.Is(err, unix.EEXIST) {
		return nil
	}
	if err != nil {
		return d.pathErr("create stub", rel, err)
	}
	defer unix.Close(fd)
	// Not every filesystem has user xattrs; the mode is what counts.
	_ = unix.Fsetxattr(fd, StubXattr, []byte("1"), 0)
	return d.pathErr("chmod stub", rel, unix.Fchmod(fd, 0))
}

// ReplaceWithStub puts a stub in place of the file at rel, atomically:
// a program that has the file open keeps reading the old content. It
// does nothing if rel is a stub already, and creates one if nothing is
// there.
func (d *Dir) ReplaceWithStub(rel string) error {
	st, err := d.Stat(rel)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return d.MakeStub(rel)
	case err != nil:
		return err
	case IsStub(st):
		return nil
	case !IsRegular(st):
		return d.pathErr("replace with stub", rel, unix.EISDIR)
	}
	f, tmp, err := d.createIn(TmpDir, "stub")
	if err != nil {
		return err
	}
	_ = unix.Fsetxattr(int(f.Fd()), StubXattr, []byte("1"), 0)
	err = f.Chmod(0)
	f.Close()
	if err == nil {
		err = d.Rename(tmp, rel)
	}
	if err != nil {
		unix.Unlinkat(d.fd, tmp, 0)
	}
	return err
}

// IsStub reports whether st describes a stub: an empty regular file with
// no permissions.
func IsStub(st *unix.Stat_t) bool {
	return st.Mode&unix.S_IFMT == unix.S_IFREG && st.Size == 0 && st.Mode&0o7777 == 0
}

// IsDir reports whether st describes a directory.
func IsDir(st *unix.Stat_t) bool { return st.Mode&unix.S_IFMT == unix.S_IFDIR }

// IsRegular reports whether st describes a regular file.
func IsRegular(st *unix.Stat_t) bool { return st.Mode&unix.S_IFMT == unix.S_IFREG }

// Sig identifies a file's content cheaply: inode, size and mtime. If it
// differs from the one recorded when the file was last in sync, the file
// was changed behind the daemon's back.
func Sig(st *unix.Stat_t) string {
	return strconv.FormatUint(st.Ino, 10) + ":" + strconv.FormatInt(st.Size, 10) + ":" +
		strconv.FormatInt(st.Mtim.Nano(), 10)
}

// Mkdir creates directory rel. It succeeds if a directory is already there.
func (d *Dir) Mkdir(rel string, mode uint32) error {
	err := unix.Mkdirat(d.fd, rel, mode)
	if errors.Is(err, unix.EEXIST) {
		if st, serr := d.Stat(rel); serr == nil && IsDir(st) {
			return nil
		}
	}
	return d.pathErr("mkdir", rel, err)
}

// Rename renames from to to, replacing to like rename(2).
func (d *Dir) Rename(from, to string) error {
	return d.pathErr("rename", from, unix.Renameat(d.fd, from, d.fd, to))
}

// Unlink removes the file rel.
func (d *Dir) Unlink(rel string) error {
	return d.pathErr("unlink", rel, unix.Unlinkat(d.fd, rel, 0))
}

// Rmdir removes the empty directory rel.
func (d *Dir) Rmdir(rel string) error {
	return d.pathErr("rmdir", rel, unix.Unlinkat(d.fd, rel, unix.AT_REMOVEDIR))
}

// RemoveAll removes rel and everything below it.
func (d *Dir) RemoveAll(rel string) error {
	st, err := d.Stat(rel)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !IsDir(st) {
		return d.Unlink(rel)
	}
	names, err := d.readDir(rel)
	if err != nil {
		return err
	}
	for _, n := range names {
		if err := d.RemoveAll(path.Join(rel, n)); err != nil {
			return err
		}
	}
	return d.Rmdir(rel)
}

// Chmod sets rel's permission bits.
func (d *Dir) Chmod(rel string, mode uint32) error {
	return d.pathErr("chmod", rel, unix.Fchmodat(d.fd, rel, mode&0o7777, 0))
}

// Utimes sets rel's access and modification times; nil leaves one alone.
func (d *Dir) Utimes(rel string, atime, mtime *time.Time) error {
	ts := []unix.Timespec{{Nsec: unix.UTIME_OMIT}, {Nsec: unix.UTIME_OMIT}}
	if atime != nil {
		ts[0] = unix.NsecToTimespec(atime.UnixNano())
	}
	if mtime != nil {
		ts[1] = unix.NsecToTimespec(mtime.UnixNano())
	}
	return d.pathErr("utimes", rel, unix.UtimesNanoAt(d.fd, rel, ts, unix.AT_SYMLINK_NOFOLLOW))
}

// Touch sets the root's access and modification times to what they are
// already. Nothing visible changes, but the kernel raises IN_ATTRIB for
// the root in its parent directory's inotify watches. Once mounted, a
// change to the mount root raises nothing there (the parent's entry is
// this directory, underneath the mount), so this is the one way to make a
// file manager showing the parent read the root's info again, as GNOME
// Files must after its GVfs metadata (its icon) changed.
func (d *Dir) Touch() error { return d.pathErr("touch", "", touchAt(d.fd, ".")) }

// TouchPath does what Touch does for the directory at path, when nothing
// is mounted on it.
func TouchPath(path string) error {
	if err := touchAt(unix.AT_FDCWD, path); err != nil {
		return &os.PathError{Op: "touch", Path: path, Err: err}
	}
	return nil
}

func touchAt(dirfd int, p string) error {
	var st unix.Stat_t
	if err := unix.Fstatat(dirfd, p, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	// Both times: setting only one raises IN_ACCESS or IN_MODIFY instead.
	ts := []unix.Timespec{st.Atim, st.Mtim}
	return unix.UtimesNanoAt(dirfd, p, ts, unix.AT_SYMLINK_NOFOLLOW)
}

// ReadDir returns the names in directory rel, unsorted. At the root, the
// store's own directory is left out.
func (d *Dir) ReadDir(rel string) ([]string, error) {
	names, err := d.readDir(rel)
	if err != nil || rel != "" {
		return names, err
	}
	out := names[:0]
	for _, n := range names {
		if n != InternalDir {
			out = append(out, n)
		}
	}
	return out, nil
}

func (d *Dir) readDir(rel string) ([]string, error) {
	f, err := d.OpenFile(rel, unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return f.Readdirnames(-1)
}

// Statfs returns the numbers of the filesystem holding the store.
func (d *Dir) Statfs(st *syscall.Statfs_t) error { return syscall.Fstatfs(d.fd, st) }

// CreateTemp creates a file in .fetchmount/tmp for downloading node id's
// content, returning it and its path relative to the store.
func (d *Dir) CreateTemp(id int64) (*os.File, string, error) {
	return d.createIn(TmpDir, strconv.FormatInt(id, 10))
}

func (d *Dir) createIn(dir, prefix string) (*os.File, string, error) {
	for range 10 {
		var b [6]byte
		rand.Read(b[:])
		rel := dir + "/" + prefix + "-" + hex.EncodeToString(b[:])
		f, err := d.OpenFile(rel, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL, 0o600)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		return f, rel, err
	}
	return nil, "", fmt.Errorf("backing: can't create a file in %s", dir)
}

// WriteFile replaces rel with a file holding data, atomically: it is
// written in .fetchmount/tmp first, so a reader never sees half of it and
// the node manager never finds a stray file at the root.
func (d *Dir) WriteFile(rel string, data []byte, mode uint32) error {
	f, tmp, err := d.createIn(TmpDir, "write")
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		d.Discard(f, tmp)
		return err
	}
	if err := f.Chmod(os.FileMode(mode & 0o777)); err != nil {
		d.Discard(f, tmp)
		return err
	}
	if err := f.Close(); err != nil {
		unix.Unlinkat(d.fd, tmp, 0)
		return err
	}
	if err := d.Rename(tmp, rel); err != nil {
		unix.Unlinkat(d.fd, tmp, 0)
		return err
	}
	return nil
}

// Discard closes and removes a temporary file.
func (d *Dir) Discard(f *os.File, rel string) {
	f.Close()
	unix.Unlinkat(d.fd, rel, 0)
}

// Finish prepares a downloaded temporary file to be renamed into place:
// it gets mode and mtime, is synced to disk and closed. It returns the
// file's signature (see Sig), which the rename doesn't change.
func Finish(f *os.File, mode uint32, mtime time.Time) (string, error) {
	defer f.Close()
	if err := f.Chmod(os.FileMode(mode & 0o777)); err != nil {
		return "", err
	}
	if !mtime.IsZero() {
		ts := []unix.Timespec{{Nsec: unix.UTIME_OMIT}, unix.NsecToTimespec(mtime.UnixNano())}
		if err := unix.UtimesNanoAt(int(f.Fd()), "", ts, unix.AT_EMPTY_PATH); err != nil {
			// AT_EMPTY_PATH with utimensat needs Linux 5.8+; fall back.
			if err := os.Chtimes(f.Name(), time.Time{}, mtime); err != nil {
				return "", err
			}
		}
	}
	if err := f.Sync(); err != nil {
		return "", err
	}
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		return "", err
	}
	return Sig(&st), nil
}

// Snapshot copies rel into an anonymous file (reflinked where the
// filesystem can), so it can be uploaded while the original keeps
// changing. Everything written is also written to w, if not nil (for
// hashing). The returned file is positioned at the start; closing it
// frees it.
func (d *Dir) Snapshot(rel string, w io.Writer) (*os.File, error) {
	src, err := d.OpenFile(rel, unix.O_RDONLY, 0)
	if err != nil {
		return nil, err
	}
	defer src.Close()
	dst, tmp, err := d.createIn(UploadDir, "snap")
	if err != nil {
		return nil, err
	}
	// Unlinked at once: a crash leaves nothing behind.
	unix.Unlinkat(d.fd, tmp, 0)
	fail := func(err error) (*os.File, error) { dst.Close(); return nil, err }
	if unix.IoctlFileClone(int(dst.Fd()), int(src.Fd())) == nil {
		if w != nil {
			if _, err := io.Copy(w, dst); err != nil {
				return fail(err)
			}
		}
	} else {
		var out io.Writer = dst
		if w != nil {
			out = io.MultiWriter(dst, w)
		}
		if _, err := io.Copy(out, src); err != nil {
			return fail(err)
		}
	}
	if _, err := dst.Seek(0, io.SeekStart); err != nil {
		return fail(err)
	}
	return dst, nil
}

// Trash moves rel (a file or a whole directory) into the trash.
func (d *Dir) Trash(rel string, now time.Time) error {
	to := fmt.Sprintf("%s/%d-%s", TrashDir, now.UnixNano(), path.Base(rel))
	return d.Rename(rel, to)
}

// CleanTrash removes trash entries put there before cutoff.
func (d *Dir) CleanTrash(cutoff time.Time) error {
	names, err := d.readDir(TrashDir)
	if err != nil {
		return err
	}
	for _, n := range names {
		i := strings.IndexByte(n, '-')
		if i < 0 {
			continue
		}
		ns, err := strconv.ParseInt(n[:i], 10, 64)
		if err != nil || !time.Unix(0, ns).Before(cutoff) {
			continue
		}
		if err := d.RemoveAll(TrashDir + "/" + n); err != nil {
			return err
		}
	}
	return nil
}

// CleanTemp empties .fetchmount/tmp and .fetchmount/upload.
func (d *Dir) CleanTemp() error {
	for _, dir := range []string{TmpDir, UploadDir} {
		names, err := d.readDir(dir)
		if err != nil {
			return err
		}
		for _, n := range names {
			if err := d.RemoveAll(dir + "/" + n); err != nil {
				return err
			}
		}
	}
	return nil
}
