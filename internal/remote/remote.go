// Package remote adapts rclone backends (used as a library) to the small
// interface the rest of fetchmount needs (PLAN.md §11).
package remote

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/hash"
	"github.com/rclone/rclone/fs/object"

	"github.com/PaulTrampert/fetchmount/internal/service"
	"github.com/PaulTrampert/fetchmount/internal/store"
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
	// Traits describes how the backend differs from a POSIX file system.
	Traits() Traits
	// String describes the remote, e.g. "sftp:host/path".
	String() string
}

// Traits are the ways a backend can differ from a POSIX file system that
// the rest of fetchmount adapts to. The zero value is a POSIX-like remote
// (sftp, local). They are stored in the profile's database, so they are
// known before the daemon has connected (see Lazy).
type Traits struct {
	// CaseInsensitive: names that differ only in case are the same file
	// (OneDrive, Box, SMB, …).
	CaseInsensitive bool `json:"case_insensitive,omitempty"`
	// NoEmptyDirs: the remote can't hold empty directories (S3, B2, GCS
	// and other bucket-based remotes): a directory exists only while
	// there are files below it.
	NoEmptyDirs bool `json:"no_empty_dirs,omitempty"`
	// Names is the service whose name rules apply (service.CheckName),
	// and MaxPath the longest path below the profile's root it allows, in
	// UTF-16 code units (0: no limit known). PLAN.md M7b.
	Names   string `json:"names,omitempty"`
	MaxPath int    `json:"max_path,omitempty"`
	// WebView: the service can show an item in its web interface by its
	// ID (WebLinker, service.WebViewer). Kept with the others so file
	// managers offer View Online while the daemon isn't connected yet.
	WebView bool `json:"web_view,omitempty"`
	// FolderETags: a listing's folder ETags (store.Entry.ETag) show
	// whether anything below the folder changed (service.FolderETagger).
	FolderETags bool `json:"folder_etags,omitempty"`
}

// CheckPath says whether the remote takes rel (a path below the profile's
// root) by t's rules: an error wrapping service.ErrNameNotAllowed or
// service.ErrPathTooLong if not.
func (t Traits) CheckPath(rel string) error {
	if t.Names != "" {
		if err := service.CheckName(t.Names, path.Base(rel)); err != nil {
			return err
		}
	}
	if t.MaxPath > 0 {
		if n := UTF16Len(rel); n > t.MaxPath {
			return fmt.Errorf("%w: %d characters, over %d", service.ErrPathTooLong, n, t.MaxPath)
		}
	}
	return nil
}

// UTF16Len is s's length in UTF-16 code units, as Windows-based services
// count; an invalid UTF-8 byte counts as one.
func UTF16Len(s string) int {
	n := 0
	for _, r := range s {
		if r >= 0x10000 {
			n += 2
		} else {
			n++
		}
	}
	return n
}

// Notifier is implemented by remotes that can report changes as they
// happen (Drive, OneDrive, …; PLAN.md §8.7).
type Notifier interface {
	// ChangeNotify calls notify with the path of everything that changes
	// on the remote, until ctx ends, checking for changes every interval.
	// It returns false, and does nothing, if the backend can't.
	ChangeNotify(ctx context.Context, notify func(p string, dir bool), interval time.Duration) (bool, error)
}

// Feeder is implemented by remotes that may have a change feed by item ID
// (package service): the watcher prefers one to Notifier.
type Feeder interface {
	// ChangeFeed returns the remote's change feed, or nil if it has none.
	ChangeFeed(ctx context.Context) (service.ChangeFeed, error)
}

// ConditionalRemote is implemented by remotes that may upload on
// condition (service.ConditionalPutter): the outbox prefers it to Put.
type ConditionalRemote interface {
	// PutIf is Put, on u's condition (service.Upload), but with u.Hash
	// and u.Base in FormatHash's form. It returns service.ErrChanged if
	// the condition fails, and service.ErrNotSupported if it can't upload
	// on condition (nothing was written).
	PutIf(ctx context.Context, u service.Upload) (store.Entry, error)
}

// IDReader is implemented by remotes that can read a file by its item ID
// (service.IDOpener): duplicates are read that way.
type IDReader interface {
	// OpenID opens file id; ErrNotSupported (service's) if it can't.
	OpenID(ctx context.Context, id string) (io.ReadCloser, error)
}

// WebLinker is implemented by remotes that may show an item in the
// service's web interface (service.WebViewer): View Online.
type WebLinker interface {
	// WebURL returns the address of the page that shows item id;
	// ErrNotSupported (service's) if the service has none.
	WebURL(ctx context.Context, id string) (string, error)
}

// LockedFolders is implemented by remotes that may have folders that open
// only in the service's web interface (service.LockedFolders).
type LockedFolders interface {
	// Locked reports whether listing folder id failed with err because
	// the folder is such a one; false if the service has none.
	Locked(id string, err error) bool
	// LockedURL returns the address of the page to open such a folder
	// from; ErrNotSupported (service's) if the service has none.
	LockedURL(ctx context.Context) (string, error)
}

// QuotaReporter is implemented by remotes that can tell a full account
// apart (service.QuotaReporter).
type QuotaReporter interface {
	QuotaFull(err error) bool
}

// Rclone is a Remote backed by an rclone fs.Fs.
type Rclone struct {
	f        fs.Fs
	hashType hash.Type
	fastHash bool            // hashes come with listings at no extra cost
	svc      service.Service // the service's own extension, if any
}

var (
	_ Remote   = (*Rclone)(nil)
	_ Notifier = (*Rclone)(nil)
	_ Feeder   = (*Rclone)(nil)

	_ ConditionalRemote = (*Rclone)(nil)
	_ QuotaReporter     = (*Rclone)(nil)
	_ IDReader          = (*Rclone)(nil)
	_ WebLinker         = (*Rclone)(nil)
	_ LockedFolders     = (*Rclone)(nil)
)

// Locked implements LockedFolders.
func (r *Rclone) Locked(id string, err error) bool {
	l, ok := r.svc.(service.LockedFolders)
	return ok && err != nil && l.Locked(id, err)
}

// LockedURL implements LockedFolders.
func (r *Rclone) LockedURL(ctx context.Context) (string, error) {
	l, ok := r.svc.(service.LockedFolders)
	if !ok {
		return "", service.ErrNotSupported
	}
	return l.LockedURL(ctx)
}

// WebURL implements WebLinker.
func (r *Rclone) WebURL(ctx context.Context, id string) (string, error) {
	w, ok := r.svc.(service.WebViewer)
	if !ok {
		return "", service.ErrNotSupported
	}
	return w.WebURL(ctx, id)
}

// OpenID implements IDReader.
func (r *Rclone) OpenID(ctx context.Context, id string) (io.ReadCloser, error) {
	o, ok := r.svc.(service.IDOpener)
	if !ok {
		return nil, service.ErrNotSupported
	}
	return o.OpenID(ctx, id)
}

// QuotaFull implements QuotaReporter.
func (r *Rclone) QuotaFull(err error) bool {
	q, ok := r.svc.(service.QuotaReporter)
	return ok && err != nil && q.QuotaFull(err)
}

// New opens an rclone remote spec such as "onedrive:Documents", with the
// extension of its service (package service), if there is one.
func New(ctx context.Context, spec string) (*Rclone, error) {
	return Open(ctx, spec, service.Env{})
}

// Open is New with the profile's settings and logger for the service
// extension (env.Fs is filled in).
func Open(ctx context.Context, spec string, env service.Env) (*Rclone, error) {
	full, err := service.Configure(spec, env.Setting)
	if err != nil {
		return nil, fmt.Errorf("remote %q: %w", spec, err)
	}
	f, err := newFs(ctx, full)
	if errors.Is(err, fs.ErrorIsFile) {
		return nil, fmt.Errorf("remote %q is a file, not a directory", spec)
	}
	if err != nil {
		return nil, fmt.Errorf("remote %q: %w", spec, err)
	}
	r := Wrap(f)
	env.Fs, env.Spec = f, spec
	if r.svc, err = service.Open(ctx, env); err != nil {
		return nil, fmt.Errorf("remote %q: %w", spec, err)
	}
	return r, nil
}

// newFs opens spec. rclone's OAuth backends keep the context they are
// opened with and renew their token with it for as long as the Fs is
// used, so the Fs gets one that is never cancelled: opened with ctx, a
// renewal after ctx ended (an hour later) would fail with "context
// canceled". Waiting for it still ends with ctx; an attempt given up
// finishes in the background and is dropped.
func newFs(ctx context.Context, spec string) (fs.Fs, error) {
	type result struct {
		f   fs.Fs
		err error
	}
	ch := make(chan result, 1)
	go func() {
		f, err := fs.NewFs(context.WithoutCancel(ctx), spec)
		ch <- result{f, err}
	}()
	select {
	case r := <-ch:
		return r.f, r.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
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

// Service returns the service's extension, or nil.
func (r *Rclone) Service() service.Service { return r.svc }

// ChangeFeed implements Feeder.
func (r *Rclone) ChangeFeed(context.Context) (service.ChangeFeed, error) {
	if cf, ok := r.svc.(service.ChangeFeed); ok {
		return cf, nil
	}
	return nil, nil
}

// HashType implements Remote.
func (r *Rclone) HashType() hash.Type { return r.hashType }

// String implements Remote.
func (r *Rclone) String() string { return fs.ConfigString(r.f) }

// Traits implements Remote.
func (r *Rclone) Traits() Traits {
	feat := r.f.Features()
	t := Traits{CaseInsensitive: feat.CaseInsensitive, NoEmptyDirs: !feat.CanHaveEmptyDirectories}
	if r.svc != nil && service.HasNameRules(r.svc.Name()) {
		t.Names = r.svc.Name()
	}
	if pl, ok := r.svc.(service.PathLimiter); ok {
		t.MaxPath = pl.MaxPath()
	}
	_, t.WebView = r.svc.(service.WebViewer)
	if fe, ok := r.svc.(service.FolderETagger); ok {
		t.FolderETags = fe.FolderETags()
	}
	return t
}

// sameName reports whether a and b name the same file on the remote.
func (r *Rclone) sameName(a, b string) bool {
	return a == b || (r.f.Features().CaseInsensitive && strings.EqualFold(a, b))
}

// List implements Remote.
func (r *Rclone) List(ctx context.Context, dir string) ([]store.Entry, error) {
	if l, ok := r.svc.(service.Lister); ok {
		return r.listItems(ctx, l, dir)
	}
	entries, err := r.f.List(ctx, dir)
	if errors.Is(err, fs.ErrorDirNotFound) {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, dir)
	}
	if err != nil {
		return nil, err
	}
	out := make([]store.Entry, 0, len(entries))
	for _, e := range entries {
		se := r.entry(ctx, e)
		// Objects of unknown size (Google Docs not shown as links, some
		// HTTP listings) have no bytes fetchmount can download and check;
		// they are left out.
		if _, ok := e.(fs.Object); ok && e.Size() < 0 && se.Link == nil {
			fs.Debugf(e, "fetchmount: skipped, size unknown")
			continue
		}
		out = append(out, se)
	}
	return r.duplicates(dir, out), nil
}

// listItems is List through the service's own listing (service.Lister).
func (r *Rclone) listItems(ctx context.Context, l service.Lister, dir string) ([]store.Entry, error) {
	items, err := l.List(ctx, dir)
	if errors.Is(err, fs.ErrorDirNotFound) {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, dir)
	}
	if err != nil {
		return nil, err
	}
	out := make([]store.Entry, 0, len(items))
	for _, it := range items {
		se := store.Entry{Name: it.Name, Kind: store.KindFile, Size: it.Size, MTime: it.MTime, RemoteID: it.ID}
		switch {
		case it.Dir:
			se.Kind, se.Size = store.KindDir, 0
			se.ETag, se.External = it.ETag, it.External
		case it.Size < 0:
			continue // unknown size, as in List
		case r.fastHash && it.Hashes[r.hashType] != "":
			se.Hash = FormatHash(r.hashType, it.Hashes[r.hashType])
		}
		out = append(out, se)
	}
	return r.duplicates(dir, out), nil
}

// duplicates gives entries that share a name (Drive allows that) names
// of their own, as PLAN.md §6 says: the first, by item ID, keeps it, and
// the others become "name (2).ext", "name (3).ext", … A path reaches
// only one of them, so the others are files read by ID and kept
// read-only (store.Node.Duplicate). Folders can't be listed by ID, and
// files can't be read by ID without the service's help: those are left
// out, with a warning.
func (r *Rclone) duplicates(dir string, es []store.Entry) []store.Entry {
	byName := map[string][]int{}
	taken := map[string]bool{}
	for i, e := range es {
		byName[e.Local()] = append(byName[e.Local()], i)
		taken[e.Local()] = true
	}
	_, byID := r.svc.(service.IDOpener)
	drop := map[int]bool{}
	for name, idx := range byName {
		if len(idx) < 2 {
			continue
		}
		sort.Slice(idx, func(a, b int) bool { return es[idx[a]].RemoteID < es[idx[b]].RemoteID })
		n := 2
		for _, i := range idx[1:] {
			e := &es[i]
			if e.Kind != store.KindFile || e.Link != nil || !byID || e.RemoteID == "" {
				fs.Logf(nil, "fetchmount: %q has more than one %q; only one is shown: rename the others on the remote", dir, name)
				drop[i] = true
				continue
			}
			for ; ; n++ {
				if s := suffixed(name, n); !taken[s] {
					e.LocalName = s
					taken[s] = true
					break
				}
			}
		}
	}
	if len(drop) == 0 {
		return es
	}
	out := es[:0]
	for i, e := range es {
		if !drop[i] {
			out = append(out, e)
		}
	}
	return out
}

// suffixed is name with " (n)" before its extension.
func suffixed(name string, n int) string {
	ext := path.Ext(name)
	if ext == name {
		ext = "" // ".bashrc"
	}
	return fmt.Sprintf("%s (%d)%s", strings.TrimSuffix(name, ext), n, ext)
}

func (r *Rclone) entry(ctx context.Context, e fs.DirEntry) store.Entry {
	if o, ok := e.(fs.Object); ok {
		if le, ok := r.link(ctx, o); ok {
			return le
		}
	}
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
	if se.Size < 0 { // unknown size: List leaves these out (Stat doesn't)
		se.Size = 0
	}
	return se
}

// link returns the entry of a link file, if the service shows o as one
// (service.Linker). Its content comes with the entry, and its hash is the
// content's, so its version changes only when the content does.
func (r *Rclone) link(ctx context.Context, o fs.Object) (store.Entry, bool) {
	lk, ok := r.svc.(service.Linker)
	if !ok {
		return store.Entry{}, false
	}
	l, ok := lk.Link(ctx, o)
	if !ok {
		return store.Entry{}, false
	}
	se := store.Entry{
		Name:      path.Base(o.Remote()),
		LocalName: l.Name,
		Kind:      store.KindFile,
		Size:      int64(len(l.Content)),
		MTime:     o.ModTime(ctx),
		Link:      l.Content,
		LinkExt:   l.Ext,
	}
	if ider, ok := o.(fs.IDer); ok {
		se.RemoteID = ider.ID()
	}
	if r.hashType != hash.None {
		if mh, err := hash.NewMultiHasherTypes(hash.NewHashSet(r.hashType)); err == nil {
			mh.Write(l.Content)
			if sum, err := mh.SumString(r.hashType, false); err == nil {
				se.Hash = FormatHash(r.hashType, sum)
			}
		}
	}
	return se, true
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

// PutIf implements ConditionalRemote.
func (r *Rclone) PutIf(ctx context.Context, u service.Upload) (store.Entry, error) {
	cp, ok := r.svc.(service.ConditionalPutter)
	if !ok {
		return store.Entry{}, service.ErrNotSupported
	}
	var err error
	if u.Base, err = r.rawHash(u.Base); err != nil {
		return store.Entry{}, err // a version it can't compare
	}
	if u.Hash, err = r.rawHash(u.Hash); err != nil {
		u.Hash = "" // then it doesn't resume
	}
	o, err := cp.PutIf(ctx, u)
	if err != nil {
		return store.Entry{}, err
	}
	return r.entry(ctx, o), nil
}

// rawHash turns h, in FormatHash's form, into rclone's form; it fails
// with service.ErrNotSupported if h is of another hash type.
func (r *Rclone) rawHash(h string) (string, error) {
	if h == "" {
		return "", nil
	}
	t, sum, ok := strings.Cut(h, ":")
	if !ok || t != r.hashType.String() || sum == "" {
		return "", service.ErrNotSupported
	}
	return sum, nil
}

// Mkdir implements Remote.
func (r *Rclone) Mkdir(ctx context.Context, p string) error { return r.f.Mkdir(ctx, p) }

// Move implements Remote.
func (r *Rclone) Move(ctx context.Context, from, to string, dir bool) error {
	if dir {
		return r.moveDir(ctx, from, to)
	}
	src, err := r.f.NewObject(ctx, from)
	if errors.Is(err, fs.ErrorObjectNotFound) || errors.Is(err, fs.ErrorIsDir) {
		return fmt.Errorf("%w: %s", ErrNotFound, from)
	}
	if err != nil {
		return err
	}
	same := r.sameName(from, to)
	// Server-side moves (sftp rename, Drive/OneDrive PATCH) don't all
	// replace an existing file, so remove it first. On a case-insensitive
	// remote, a change of case finds the source itself there.
	if !same {
		if dst, err := r.f.NewObject(ctx, to); err == nil {
			if err := dst.Remove(ctx); err != nil {
				return err
			}
		} else if !errors.Is(err, fs.ErrorObjectNotFound) {
			return err
		}
	}
	if mv := r.f.Features().Move; mv != nil {
		_, err := mv(ctx, src, to)
		if !errors.Is(err, fs.ErrorCantMove) {
			return err
		}
	}
	if same {
		// A copy onto the same file followed by deleting the source would
		// lose it: go through another name.
		tmp := to + ".fetchmount-rename"
		if err := r.Move(ctx, from, tmp, false); err != nil {
			return err
		}
		return r.Move(ctx, tmp, to, false)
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

// moveDir moves directory from to to: server-side where the backend can,
// otherwise one file at a time (bucket-based remotes, which have no real
// directories). A move that was interrupted half way is finished.
func (r *Rclone) moveDir(ctx context.Context, from, to string) error {
	if _, err := r.f.List(ctx, from); errors.Is(err, fs.ErrorDirNotFound) {
		return fmt.Errorf("%w: %s", ErrNotFound, from)
	}
	if !r.sameName(from, to) {
		if es, err := r.f.List(ctx, to); err == nil {
			if len(es) > 0 {
				// rename(2) refuses a non-empty destination, so the
				// outbox never asks for this: it is an earlier attempt at
				// this move, stopped half way.
				return r.moveTree(ctx, from, to)
			}
			// DirMove refuses an existing destination; rename(2)
			// replaces an empty one.
			if err := r.Rmdir(ctx, to); err != nil && !errors.Is(err, ErrNotFound) {
				return err
			}
		}
	}
	if mv := r.f.Features().DirMove; mv != nil {
		err := mv(ctx, r.f, from, to)
		if !errors.Is(err, fs.ErrorCantDirMove) && !errors.Is(err, fs.ErrorDirExists) {
			return err
		}
	}
	return r.moveTree(ctx, from, to)
}

// moveTree moves the contents of from into to, entry by entry, then
// removes from.
func (r *Rclone) moveTree(ctx context.Context, from, to string) error {
	if r.sameName(from, to) && from != to {
		// Going through another name keeps the two apart.
		tmp := to + ".fetchmount-rename"
		if err := r.moveTree(ctx, from, tmp); err != nil {
			return err
		}
		return r.moveTree(ctx, tmp, to)
	}
	if err := r.f.Mkdir(ctx, to); err != nil {
		return err
	}
	entries, err := r.f.List(ctx, from)
	if err != nil && !errors.Is(err, fs.ErrorDirNotFound) {
		return err
	}
	for _, e := range entries {
		name := path.Base(e.Remote())
		_, isDir := e.(fs.Directory)
		err := r.Move(ctx, path.Join(from, name), path.Join(to, name), isDir)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
	}
	if err := r.Rmdir(ctx, from); err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	return nil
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
