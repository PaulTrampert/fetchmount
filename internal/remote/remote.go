// Package remote adapts rclone backends (used as a library) to the small
// interface the rest of cloud-fs needs (PLAN.md §11).
package remote

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"sync"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config"
	"github.com/rclone/rclone/fs/config/configfile"
	"github.com/rclone/rclone/fs/hash"
	"github.com/rclone/rclone/fs/object"

	"github.com/PaulTrampert/cloud-fs/internal/store"
)

// ErrNotFound is returned when a remote path doesn't exist.
var ErrNotFound = errors.New("remote: not found")

// Remote is what the walker, hydrator and uploader need from a backend.
// Paths use "/" with no leading slash; "" is the remote root.
type Remote interface {
	// List returns the entries of dir ("" is the remote root).
	List(ctx context.Context, dir string) ([]store.Entry, error)
	// Stat returns the entry at p, or ErrNotFound.
	Stat(ctx context.Context, p string) (store.Entry, error)
	// Open starts downloading the file at p.
	Open(ctx context.Context, p string) (io.ReadCloser, store.Entry, error)
	// Put uploads size bytes from r to the file at p, replacing any file
	// already there (as an update, so backends that keep version history
	// keep it), and returns the new file's metadata.
	Put(ctx context.Context, p string, r io.Reader, size int64, mtime time.Time) (store.Entry, error)
	// Mkdir creates directory p. It succeeds if p already exists.
	Mkdir(ctx context.Context, p string) error
	// Move renames the file or directory at from to to, replacing a file
	// (or empty directory) already at to. It returns ErrNotFound if from
	// doesn't exist.
	Move(ctx context.Context, from, to string, dir bool) error
	// Delete removes the file at p, or ErrNotFound.
	Delete(ctx context.Context, p string) error
	// Rmdir removes the empty directory at p, or ErrNotFound.
	Rmdir(ctx context.Context, p string) error
	// HashType is the hash the hydrator should compute while downloading
	// (hash.None if the backend has none).
	HashType() hash.Type
	// Precision is how precisely the backend keeps modification times.
	Precision() time.Duration
	// String describes the remote, e.g. "sftp:host/path".
	String() string
}

// Notifier is implemented by remotes that can report changes as they
// happen (Drive, OneDrive, …; PLAN.md §8.7).
type Notifier interface {
	// ChangeNotify calls notify with the path of everything that changes
	// on the remote, until ctx ends, checking for changes every interval.
	// It returns false, and does nothing, if the backend can't.
	ChangeNotify(ctx context.Context, notify func(p string, dir bool), interval time.Duration) (bool, error)
}

var installOnce sync.Once

// LoadConfig makes rclone read its config file (RCLONE_CONFIG or the default
// ~/.config/rclone/rclone.conf). path overrides the location when non-empty.
func LoadConfig(path string) error {
	var err error
	installOnce.Do(func() {
		if path != "" {
			err = config.SetConfigPath(path)
		}
		configfile.Install()
	})
	return err
}

// Rclone is a Remote backed by an rclone fs.Fs.
type Rclone struct {
	f        fs.Fs
	hashType hash.Type
	fastHash bool // hashes come with listings at no extra cost
}

var (
	_ Remote   = (*Rclone)(nil)
	_ Notifier = (*Rclone)(nil)
)

// New opens an rclone remote spec such as "onedrive:Documents".
func New(ctx context.Context, spec string) (*Rclone, error) {
	f, err := fs.NewFs(ctx, spec)
	if errors.Is(err, fs.ErrorIsFile) {
		return nil, fmt.Errorf("remote %q is a file, not a directory", spec)
	}
	if err != nil {
		return nil, fmt.Errorf("remote %q: %w", spec, err)
	}
	return Wrap(f), nil
}

// Wrap adapts an already-open fs.Fs.
func Wrap(f fs.Fs) *Rclone {
	feat := f.Features()
	return &Rclone{
		f:        f,
		hashType: f.Hashes().GetOne(),
		fastHash: !feat.SlowHash,
	}
}

// Fs returns the underlying rclone filesystem.
func (r *Rclone) Fs() fs.Fs { return r.f }

// HashType implements Remote.
func (r *Rclone) HashType() hash.Type { return r.hashType }

// String implements Remote.
func (r *Rclone) String() string { return fs.ConfigString(r.f) }

// List implements Remote.
func (r *Rclone) List(ctx context.Context, dir string) ([]store.Entry, error) {
	entries, err := r.f.List(ctx, dir)
	if errors.Is(err, fs.ErrorDirNotFound) {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, dir)
	}
	if err != nil {
		return nil, err
	}
	out := make([]store.Entry, 0, len(entries))
	for _, e := range entries {
		out = append(out, r.entry(ctx, e))
	}
	return out, nil
}

func (r *Rclone) entry(ctx context.Context, e fs.DirEntry) store.Entry {
	se := store.Entry{
		Name:  path.Base(e.Remote()),
		Size:  e.Size(),
		MTime: e.ModTime(ctx),
	}
	if ider, ok := e.(fs.IDer); ok {
		se.RemoteID = ider.ID()
	}
	switch o := e.(type) {
	case fs.Directory:
		se.Kind = store.KindDir
		se.Size = 0
	case fs.Object:
		se.Kind = store.KindFile
		if r.fastHash && r.hashType != hash.None {
			if h, err := o.Hash(ctx, r.hashType); err == nil && h != "" {
				se.Hash = FormatHash(r.hashType, h)
			}
		}
	}
	if se.Size < 0 { // unknown size (e.g. Google Docs); M7 handles these properly
		se.Size = 0
	}
	return se
}

// Stat implements Remote.
func (r *Rclone) Stat(ctx context.Context, p string) (store.Entry, error) {
	o, err := r.f.NewObject(ctx, p)
	if errors.Is(err, fs.ErrorIsDir) {
		return store.Entry{Name: path.Base(p), Kind: store.KindDir}, nil
	}
	if errors.Is(err, fs.ErrorObjectNotFound) {
		return store.Entry{}, fmt.Errorf("%w: %s", ErrNotFound, p)
	}
	if err != nil {
		return store.Entry{}, err
	}
	return r.entry(ctx, o), nil
}

// Precision implements Remote.
func (r *Rclone) Precision() time.Duration {
	if p := r.f.Precision(); p != fs.ModTimeNotSupported {
		return p
	}
	return time.Second
}

// ChangeNotify implements Notifier.
func (r *Rclone) ChangeNotify(ctx context.Context, notify func(p string, dir bool), interval time.Duration) (bool, error) {
	cn := r.f.Features().ChangeNotify
	if cn == nil {
		return false, nil
	}
	ch := make(chan time.Duration, 1)
	ch <- interval
	cn(ctx, func(p string, t fs.EntryType) { notify(p, t == fs.EntryDirectory) }, ch)
	go func() {
		<-ctx.Done()
		close(ch) // stops rclone's poller
	}()
	return true, nil
}

// Open implements Remote.
func (r *Rclone) Open(ctx context.Context, p string) (io.ReadCloser, store.Entry, error) {
	o, err := r.f.NewObject(ctx, p)
	if errors.Is(err, fs.ErrorObjectNotFound) || errors.Is(err, fs.ErrorIsDir) {
		return nil, store.Entry{}, fmt.Errorf("%w: %s", ErrNotFound, p)
	}
	if err != nil {
		return nil, store.Entry{}, err
	}
	rc, err := o.Open(ctx)
	if err != nil {
		return nil, store.Entry{}, err
	}
	return rc, r.entry(ctx, o), nil
}

// Put implements Remote.
func (r *Rclone) Put(ctx context.Context, p string, in io.Reader, size int64, mtime time.Time) (store.Entry, error) {
	info := object.NewStaticObjectInfo(p, mtime, size, true, nil, r.f)
	var o fs.Object
	old, err := r.f.NewObject(ctx, p)
	switch {
	case err == nil:
		// Update keeps the object's identity (and version history, on
		// backends that have it); Put would create a duplicate on Drive.
		err = old.Update(ctx, in, info)
		o = old
	case errors.Is(err, fs.ErrorObjectNotFound):
		o, err = r.f.Put(ctx, in, info)
	}
	if err != nil {
		return store.Entry{}, err
	}
	return r.entry(ctx, o), nil
}

// Mkdir implements Remote.
func (r *Rclone) Mkdir(ctx context.Context, p string) error { return r.f.Mkdir(ctx, p) }

// Move implements Remote.
func (r *Rclone) Move(ctx context.Context, from, to string, dir bool) error {
	if dir {
		mv := r.f.Features().DirMove
		if mv == nil {
			return fmt.Errorf("remote %s can't move directories", r)
		}
		if _, err := r.f.List(ctx, from); errors.Is(err, fs.ErrorDirNotFound) {
			return fmt.Errorf("%w: %s", ErrNotFound, from)
		}
		// DirMove refuses an existing destination; rename(2) replaces an
		// empty one.
		if _, err := r.f.List(ctx, to); err == nil {
			if err := r.f.Rmdir(ctx, to); err != nil {
				return err
			}
		}
		return mv(ctx, r.f, from, to)
	}
	src, err := r.f.NewObject(ctx, from)
	if errors.Is(err, fs.ErrorObjectNotFound) || errors.Is(err, fs.ErrorIsDir) {
		return fmt.Errorf("%w: %s", ErrNotFound, from)
	}
	if err != nil {
		return err
	}
	// Server-side moves (sftp rename, Drive/OneDrive PATCH) don't all
	// replace an existing file, so remove it first.
	if dst, err := r.f.NewObject(ctx, to); err == nil {
		if err := dst.Remove(ctx); err != nil {
			return err
		}
	} else if !errors.Is(err, fs.ErrorObjectNotFound) {
		return err
	}
	if mv := r.f.Features().Move; mv != nil {
		_, err := mv(ctx, src, to)
		if !errors.Is(err, fs.ErrorCantMove) {
			return err
		}
	}
	// No server-side move: copy the content, then delete the source.
	err = fs.ErrorCantCopy
	if cp := r.f.Features().Copy; cp != nil {
		_, err = cp(ctx, src, to)
	}
	if errors.Is(err, fs.ErrorCantCopy) {
		var rc io.ReadCloser
		if rc, err = src.Open(ctx); err == nil {
			_, err = r.f.Put(ctx, rc, object.NewStaticObjectInfo(to, src.ModTime(ctx), src.Size(), true, nil, r.f))
			rc.Close()
		}
	}
	if err != nil {
		return err
	}
	return src.Remove(ctx)
}

// Delete implements Remote.
func (r *Rclone) Delete(ctx context.Context, p string) error {
	o, err := r.f.NewObject(ctx, p)
	if errors.Is(err, fs.ErrorObjectNotFound) || errors.Is(err, fs.ErrorIsDir) {
		return fmt.Errorf("%w: %s", ErrNotFound, p)
	}
	if err != nil {
		return err
	}
	return o.Remove(ctx)
}

// Rmdir implements Remote.
func (r *Rclone) Rmdir(ctx context.Context, p string) error {
	err := r.f.Rmdir(ctx, p)
	if err == nil {
		return nil
	}
	// Backends report a missing directory in different ways.
	if _, lerr := r.f.List(ctx, p); errors.Is(lerr, fs.ErrorDirNotFound) {
		return fmt.Errorf("%w: %s", ErrNotFound, p)
	}
	return err
}

// Shutdown releases the backend's connections. It may block on a dead
// connection, so callers that can't wait run it in the background.
func (r *Rclone) Shutdown(ctx context.Context) error {
	if s, ok := r.f.(fs.Shutdowner); ok {
		return s.Shutdown(ctx)
	}
	return nil
}

// FormatHash renders a hash as "type:hex", the form stored in the DB.
func FormatHash(t hash.Type, sum string) string { return t.String() + ":" + sum }
