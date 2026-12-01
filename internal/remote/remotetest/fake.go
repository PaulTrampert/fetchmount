// Package remotetest provides an in-memory Remote with fault injection, for
// tests that must not touch the network (PLAN.md §13).
package remotetest

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"io"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/rclone/rclone/fs/hash"

	"github.com/PaulTrampert/cloud-fs/internal/remote"
	"github.com/PaulTrampert/cloud-fs/internal/store"
)

// Op names passed to the Fault hook.
const (
	OpList = "list"
	OpOpen = "open"
	OpRead = "read"
)

// Fake is an in-memory remote. Paths use "/" and have no leading slash.
type Fake struct {
	mu    sync.Mutex
	files map[string][]byte
	dirs  map[string]bool
	mtime time.Time

	// Fault, if set, is called before every operation; a non-nil error is
	// returned to the caller. It may block (e.g. on ctx) to simulate a hang.
	Fault func(ctx context.Context, op, p string) error
	// ChunkSize bounds how many bytes each Read returns (0 = everything).
	ChunkSize int

	calls map[string]int
}

var _ remote.Remote = (*Fake)(nil)

// New returns an empty fake remote.
func New() *Fake {
	return &Fake{
		files: map[string][]byte{},
		dirs:  map[string]bool{"": true},
		mtime: time.Unix(1700000000, 0),
		calls: map[string]int{},
	}
}

// AddFile creates a file and any missing parent directories.
func (f *Fake) AddFile(p string, content string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.files[p] = []byte(content)
	for d := path.Dir(p); d != "."; d = path.Dir(d) {
		f.dirs[d] = true
	}
}

// AddDir creates a directory and any missing parents.
func (f *Fake) AddDir(p string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for d := p; d != "."; d = path.Dir(d) {
		f.dirs[d] = true
	}
}

// SetFault replaces the fault hook safely while operations may be running.
func (f *Fake) SetFault(h func(ctx context.Context, op, p string) error) {
	f.mu.Lock()
	f.Fault = h
	f.mu.Unlock()
}

// Calls returns how many times op was called on p.
func (f *Fake) Calls(op, p string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[op+" "+p]
}

// MTime is the modification time reported for every entry.
func (f *Fake) MTime() time.Time { return f.mtime }

func (f *Fake) fault(ctx context.Context, op, p string) error {
	f.mu.Lock()
	f.calls[op+" "+p]++
	h := f.Fault
	f.mu.Unlock()
	if h != nil {
		return h(ctx, op, p)
	}
	return nil
}

// HashType implements remote.Remote.
func (f *Fake) HashType() hash.Type { return hash.MD5 }

// String implements remote.Remote.
func (f *Fake) String() string { return "fake:" }

// MD5 returns the "md5:<hex>" form of content's hash.
func MD5(content string) string {
	s := md5.Sum([]byte(content))
	return remote.FormatHash(hash.MD5, hex.EncodeToString(s[:]))
}

// List implements remote.Remote.
func (f *Fake) List(ctx context.Context, dir string) ([]store.Entry, error) {
	if err := f.fault(ctx, OpList, dir); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.dirs[dir] {
		return nil, fmt.Errorf("%w: %s", remote.ErrNotFound, dir)
	}
	var out []store.Entry
	for d := range f.dirs {
		if d != "" && parent(d) == dir {
			out = append(out, store.Entry{Name: path.Base(d), Kind: store.KindDir, MTime: f.mtime})
		}
	}
	for p, c := range f.files {
		if parent(p) == dir {
			out = append(out, store.Entry{Name: path.Base(p), Kind: store.KindFile, Size: int64(len(c)), MTime: f.mtime, Hash: MD5(string(c))})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func parent(p string) string {
	i := strings.LastIndexByte(p, '/')
	if i < 0 {
		return ""
	}
	return p[:i]
}

// Open implements remote.Remote.
func (f *Fake) Open(ctx context.Context, p string) (io.ReadCloser, store.Entry, error) {
	if err := f.fault(ctx, OpOpen, p); err != nil {
		return nil, store.Entry{}, err
	}
	f.mu.Lock()
	c, ok := f.files[p]
	f.mu.Unlock()
	if !ok {
		return nil, store.Entry{}, fmt.Errorf("%w: %s", remote.ErrNotFound, p)
	}
	e := store.Entry{Name: path.Base(p), Kind: store.KindFile, Size: int64(len(c)), MTime: f.mtime, Hash: MD5(string(c))}
	return &reader{f: f, ctx: ctx, p: p, data: c}, e, nil
}

type reader struct {
	f    *Fake
	ctx  context.Context
	p    string
	data []byte
}

func (r *reader) Read(b []byte) (int, error) {
	if err := r.f.fault(r.ctx, OpRead, r.p); err != nil {
		return 0, err
	}
	if len(r.data) == 0 {
		return 0, io.EOF
	}
	n := len(b)
	if r.f.ChunkSize > 0 && n > r.f.ChunkSize {
		n = r.f.ChunkSize
	}
	n = copy(b[:n], r.data)
	r.data = r.data[n:]
	return n, nil
}

func (r *reader) Close() error { return nil }
