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

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config"
	"github.com/rclone/rclone/fs/config/configfile"
	"github.com/rclone/rclone/fs/hash"

	"github.com/PaulTrampert/cloud-fs/internal/store"
)

// ErrNotFound is returned when a remote path doesn't exist.
var ErrNotFound = errors.New("remote: not found")

// Remote is what the walker and hydrator need from a backend.
type Remote interface {
	// List returns the entries of dir ("" is the remote root).
	List(ctx context.Context, dir string) ([]store.Entry, error)
	// Open starts downloading the file at p.
	Open(ctx context.Context, p string) (io.ReadCloser, store.Entry, error)
	// HashType is the hash the hydrator should compute while downloading
	// (hash.None if the backend has none).
	HashType() hash.Type
	// String describes the remote, e.g. "sftp:host/path".
	String() string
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

var _ Remote = (*Rclone)(nil)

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
	if se.Size < 0 { // unknown size (e.g. Google Docs); M4 handles these properly
		se.Size = 0
	}
	return se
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

// FormatHash renders a hash as "type:hex", the form stored in the DB.
func FormatHash(t hash.Type, sum string) string { return t.String() + ":" + sum }
