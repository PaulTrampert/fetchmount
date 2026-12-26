// Package remotetest provides an in-memory Remote with fault injection, for
// tests that must not touch the network (PLAN.md §13).
package remotetest

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"path"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rclone/rclone/fs/hash"

	"github.com/PaulTrampert/fetchmount/internal/remote"
	"github.com/PaulTrampert/fetchmount/internal/service"
	"github.com/PaulTrampert/fetchmount/internal/store"
)

// Op names passed to the Fault hook.
const (
	OpList   = "list"
	OpStat   = "stat"
	OpOpen   = "open"
	OpRead   = "read"
	OpPut    = "put"
	OpPutIf  = "putif" // a conditional upload; the condition is checked after the hook
	OpMkdir  = "mkdir"
	OpMove   = "move" // p is "from -> to"
	OpDelete = "delete"
	OpRmdir  = "rmdir"
	OpWebURL = "weburl" // p is "id:<item ID>", or a locked folder's path
)

// WebURLPrefix starts the addresses the fake's WebURL gives: the item's
// ID follows.
const WebURLPrefix = "https://web.example/item/"

// LockedURL is the address the fake's LockedURL gives.
const LockedURL = "https://web.example/locked/"

// Fake is an in-memory remote. Paths use "/" and have no leading slash.
type Fake struct {
	mu     sync.Mutex
	files  map[string][]byte
	mtimes map[string]time.Time // per-file mtime, if set by Put
	dirs   map[string]bool
	mtime  time.Time

	// Fault, if set, is called before every operation; a non-nil error is
	// returned to the caller. It may block (e.g. on ctx) to simulate a hang.
	Fault func(ctx context.Context, op, p string) error
	// ChunkSize bounds how many bytes each Read returns (0 = everything).
	ChunkSize int
	// Notify makes the fake support change notifications (Notifier).
	Notify bool
	// Prec is the reported mtime precision (default 1ns: exact).
	Prec time.Duration
	// T is what Traits reports. The fake itself stays case-sensitive and
	// keeps empty directories; tests set T to see how others react.
	T remote.Traits
	// Feed makes the fake have a change feed by item ID (remote.Feeder),
	// and its listings carry item IDs. Set it before adding anything.
	Feed bool
	// ETags makes listings carry item IDs and folder ETags, and Traits say
	// so, as Nextcloud does (Traits.FolderETags). A change gives every
	// folder above it a new ETag, except on external storage: SetExternal.
	// Set it before adding anything.
	ETags bool
	// Waits makes the change feed wait for changes (service.Waiter), as
	// Dropbox's longpoll does. Waited counts the waits started, and
	// Waiting the ones not yet returned.
	Waits   bool
	Waited  atomic.Int32
	Waiting atomic.Int32
	// Conditional makes the fake upload on condition (ConditionalRemote).
	Conditional bool
	// Full makes uploads fail with ErrFull, which QuotaFull recognises.
	Full atomic.Bool
	// ByID is content only reachable by item ID (OpenID): a duplicate
	// name, which the fake's paths can't hold.
	ByID map[string]string
	// LockedErr, if set, is the error that says a folder is locked
	// (remote.LockedFolders); return it from Fault for its listing.
	LockedErr error

	calls    map[string]int
	watchers []func(p string, dir bool)

	// The change feed: every item's ID by path, and a log of changes.
	ids    map[string]string
	lastID int
	log    []service.Change
	epoch  int // bumped to expire every cursor taken so far

	etags    map[string]int // by folder ID
	lastETag int
	external map[string]bool // paths
}

// SetExternal puts the folder at p, and all below it, on external storage:
// changes there leave ETags alone.
func (f *Fake) SetExternal(p string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.external[p] = true
}

func (f *Fake) externalLocked(p string) bool {
	for ; p != ""; p = parent(p) {
		if f.external[p] {
			return true
		}
	}
	return false
}

// touchLocked gives the folders above p new ETags.
func (f *Fake) touchLocked(p string) {
	if !f.ETags || f.externalLocked(p) {
		return
	}
	for p != "" {
		p = parent(p)
		f.lastETag++
		f.etags[f.idLocked(p)] = f.lastETag
	}
}

// ETag returns the ETag of the folder at p.
func (f *Fake) ETag(p string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.etagLocked(p)
}

func (f *Fake) etagLocked(p string) string {
	if !f.ETags {
		return ""
	}
	return fmt.Sprintf("etag-%d", f.etags[f.idLocked(p)])
}

// Lists returns how many times any directory was listed.
func (f *Fake) Lists() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for k, c := range f.calls {
		if strings.HasPrefix(k, OpList+" ") {
			n += c
		}
	}
	return n
}

var (
	_ remote.Remote   = (*Fake)(nil)
	_ remote.Notifier = (*Fake)(nil)
	_ remote.Feeder   = (*Fake)(nil)

	_ remote.ConditionalRemote = (*Fake)(nil)
	_ remote.QuotaReporter     = (*Fake)(nil)
	_ remote.IDReader          = (*Fake)(nil)
	_ remote.WebLinker         = (*Fake)(nil)
	_ remote.LockedFolders     = (*Fake)(nil)
)

// Locked implements remote.LockedFolders with LockedErr.
func (f *Fake) Locked(_ string, err error) bool {
	return f.LockedErr != nil && errors.Is(err, f.LockedErr)
}

// LockedURL implements remote.LockedFolders when LockedErr is set: it is
// the LockedURL constant.
func (f *Fake) LockedURL(ctx context.Context) (string, error) {
	if f.LockedErr == nil {
		return "", service.ErrNotSupported
	}
	if err := f.fault(ctx, OpWebURL, ""); err != nil {
		return "", err
	}
	return LockedURL, nil
}

// WebURL implements remote.WebLinker when T.WebView is set: WebURLPrefix
// and the ID of an item the fake has.
func (f *Fake) WebURL(ctx context.Context, id string) (string, error) {
	if !f.T.WebView {
		return "", service.ErrNotSupported
	}
	if err := f.fault(ctx, OpWebURL, "id:"+id); err != nil {
		return "", err
	}
	if _, ok := f.PathOf(id); !ok {
		return "", fmt.Errorf("%w: id %s", remote.ErrNotFound, id)
	}
	return WebURLPrefix + id, nil
}

// OpenID implements remote.IDReader, from ByID, then the files' IDs.
func (f *Fake) OpenID(ctx context.Context, id string) (io.ReadCloser, error) {
	if err := f.fault(ctx, OpOpen, "id:"+id); err != nil {
		return nil, err
	}
	f.mu.Lock()
	c, ok := f.ByID[id]
	f.mu.Unlock()
	if !ok {
		p, found := f.PathOf(id)
		if !found {
			return nil, fmt.Errorf("%w: id %s", remote.ErrNotFound, id)
		}
		f.mu.Lock()
		c = string(f.files[p])
		f.mu.Unlock()
	}
	return io.NopCloser(strings.NewReader(c)), nil
}

// ErrFull is the fake's upload error while Full is set.
var ErrFull = errors.New("fake: the account is full")

// QuotaFull implements remote.QuotaReporter.
func (f *Fake) QuotaFull(err error) bool { return errors.Is(err, ErrFull) }

// New returns an empty fake remote.
func New() *Fake {
	return &Fake{
		files:  map[string][]byte{},
		mtimes: map[string]time.Time{},
		dirs:   map[string]bool{"": true},
		mtime:  time.Unix(1700000000, 0),
		calls:  map[string]int{},
		ids:    map[string]string{"": "id-root"},
		etags:  map[string]int{}, external: map[string]bool{},
	}
}

// idLocked returns the ID of the item at p, giving it one if it has none.
func (f *Fake) idLocked(p string) string {
	id, ok := f.ids[p]
	if !ok {
		f.lastID++
		id = fmt.Sprintf("id-%d", f.lastID)
		f.ids[p] = id
	}
	return id
}

// recordLocked logs a change to the item at p (in its new place).
func (f *Fake) recordLocked(p string, dir bool) {
	f.touchLocked(p)
	if !f.Feed {
		return
	}
	f.log = append(f.log, service.Change{ID: f.idLocked(p), ParentID: f.idLocked(parent(p)), Name: path.Base(p), Dir: dir})
}

// goneLocked logs the deletion of the item at p and forgets the IDs of it
// and everything below it. Like Drive, only the item itself is reported.
func (f *Fake) goneLocked(p string, dir bool) {
	f.touchLocked(p)
	if id, ok := f.ids[p]; ok && f.Feed {
		f.log = append(f.log, service.Change{ID: id, Name: path.Base(p), Dir: dir, Deleted: true})
	}
	for q := range f.ids {
		if q == p || strings.HasPrefix(q, p+"/") {
			delete(f.ids, q)
		}
	}
}

// mkdirsLocked creates directory p and its parents, logging the new ones.
func (f *Fake) mkdirsLocked(p string) {
	if p == "" || p == "." || f.dirs[p] {
		return
	}
	f.mkdirsLocked(parent(p))
	f.dirs[p] = true
	f.recordLocked(p, true)
}

// ID returns the ID of the item at p, if it exists and the fake has a feed.
func (f *Fake) ID(p string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ids[p]
}

// PathOf returns the path of the item with ID id.
func (f *Fake) PathOf(id string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for p, i := range f.ids {
		if i == id {
			return p, true
		}
	}
	return "", false
}

// ExpireCursors makes every cursor taken so far expire.
func (f *Fake) ExpireCursors() {
	f.mu.Lock()
	f.epoch++
	f.mu.Unlock()
}

// ChangeFeed implements remote.Feeder if f.Feed is set.
func (f *Fake) ChangeFeed(ctx context.Context) (service.ChangeFeed, error) {
	if !f.Feed {
		return nil, nil
	}
	if f.Waits {
		return waitingFeed{fakeFeed{f}}, nil
	}
	return fakeFeed{f}, nil
}

// waitingFeed is the fake's change feed when it can wait for changes.
type waitingFeed struct{ fakeFeed }

// Wait implements service.Waiter. It returns as soon as the log has
// changes after cursor, or the cursor has expired.
func (wf waitingFeed) Wait(ctx context.Context, cursor string, timeout time.Duration) error {
	f := wf.f
	f.Waited.Add(1)
	f.Waiting.Add(1)
	defer f.Waiting.Add(-1)
	if err := f.fault(ctx, OpFeed, "wait"); err != nil {
		return err
	}
	var epoch, n int
	if _, err := fmt.Sscanf(cursor, "%d.%d", &epoch, &n); err != nil {
		return fmt.Errorf("fake: bad cursor %q", cursor)
	}
	t := time.NewTimer(timeout)
	defer t.Stop()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		f.mu.Lock()
		changed := epoch != f.epoch || len(f.log)+1 > n
		f.mu.Unlock()
		if changed {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
			return nil
		case <-tick.C:
		}
	}
}

// fakeFeed is the fake's change feed. A cursor is "epoch.n": n-1 log
// entries were already reported.
type fakeFeed struct{ f *Fake }

// OpFeed is the op name passed to the Fault hook for feed calls.
const OpFeed = "feed"

func (ff fakeFeed) RootID(ctx context.Context) (string, error) {
	if err := ff.f.fault(ctx, OpFeed, "root"); err != nil {
		return "", err
	}
	return "id-root", nil
}

func (ff fakeFeed) Cursor(ctx context.Context) (string, error) {
	if err := ff.f.fault(ctx, OpFeed, "cursor"); err != nil {
		return "", err
	}
	ff.f.mu.Lock()
	defer ff.f.mu.Unlock()
	return ff.f.cursorLocked(), nil
}

func (f *Fake) cursorLocked() string { return fmt.Sprintf("%d.%d", f.epoch, len(f.log)+1) }

func (ff fakeFeed) Changes(ctx context.Context, cursor string) ([]service.Change, string, error) {
	if err := ff.f.fault(ctx, OpFeed, "changes"); err != nil {
		return nil, "", err
	}
	var epoch, n int
	if _, err := fmt.Sscanf(cursor, "%d.%d", &epoch, &n); err != nil || n < 1 {
		return nil, "", fmt.Errorf("fake: bad cursor %q", cursor)
	}
	ff.f.mu.Lock()
	defer ff.f.mu.Unlock()
	if epoch != ff.f.epoch || n > len(ff.f.log)+1 {
		return nil, "", service.ErrExpired
	}
	out := append([]service.Change(nil), ff.f.log[n-1:]...)
	return out, ff.f.cursorLocked(), nil
}

// AddFile creates a file and any missing parent directories.
func (f *Fake) AddFile(p string, content string) {
	f.mu.Lock()
	f.mkdirsLocked(parent(p))
	f.files[p] = []byte(content)
	delete(f.mtimes, p)
	f.recordLocked(p, false)
	f.mu.Unlock()
	f.changed(p, false)
}

// SetFile creates or replaces a file with the given mtime, as another
// client would.
func (f *Fake) SetFile(p, content string, mtime time.Time) {
	f.AddFile(p, content)
	f.mu.Lock()
	f.mtimes[p] = mtime
	f.touchLocked(p)
	f.mu.Unlock()
}

// changed tells change-notification watchers about p.
func (f *Fake) changed(p string, dir bool) {
	f.mu.Lock()
	ws := append([]func(string, bool){}, f.watchers...)
	f.mu.Unlock()
	for _, w := range ws {
		w(p, dir)
	}
}

// ChangeNotify implements remote.Notifier if f.Notify is set. Every
// change, by another client or through the Remote interface, is reported.
func (f *Fake) ChangeNotify(ctx context.Context, notify func(p string, dir bool), _ time.Duration) (bool, error) {
	if !f.Notify {
		return false, nil
	}
	f.mu.Lock()
	f.watchers = append(f.watchers, func(p string, dir bool) {
		if ctx.Err() == nil {
			notify(p, dir)
		}
	})
	f.mu.Unlock()
	return true, nil
}

// Traits implements remote.Remote.
func (f *Fake) Traits() remote.Traits {
	t := f.T
	t.FolderETags = f.ETags
	return t
}

// Precision implements remote.Remote.
func (f *Fake) Precision() time.Duration {
	if f.Prec > 0 {
		return f.Prec
	}
	return time.Nanosecond
}

// Stat implements remote.Remote.
func (f *Fake) Stat(ctx context.Context, p string) (store.Entry, error) {
	if err := f.fault(ctx, OpStat, p); err != nil {
		return store.Entry{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.files[p]; ok {
		return f.entryLocked(p), nil
	}
	if f.dirs[p] {
		return store.Entry{Name: path.Base(p), Kind: store.KindDir, MTime: f.mtime, RemoteID: f.feedID(p)}, nil
	}
	return store.Entry{}, fmt.Errorf("%w: %s", remote.ErrNotFound, p)
}

// Content returns the content of the file at p.
func (f *Fake) Content(p string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.files[p]
	return string(c), ok
}

// HasDir reports whether directory p exists.
func (f *Fake) HasDir(p string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.dirs[p]
}

// Paths returns every file and directory ("dir/" with a slash), sorted.
func (f *Fake) Paths() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for p := range f.files {
		out = append(out, p)
	}
	for d := range f.dirs {
		if d != "" {
			out = append(out, d+"/")
		}
	}
	sort.Strings(out)
	return out
}

// Remove deletes a file or a directory tree (out of band, as another client would).
func (f *Fake) Remove(p string) {
	f.mu.Lock()
	_, isFile := f.files[p]
	defer f.changed(p, !isFile)
	defer f.mu.Unlock()
	if _, ok := f.files[p]; ok || f.dirs[p] {
		f.goneLocked(p, !isFile)
	}
	delete(f.files, p)
	delete(f.dirs, p)
	for q := range f.files {
		if strings.HasPrefix(q, p+"/") {
			delete(f.files, q)
		}
	}
	for d := range f.dirs {
		if strings.HasPrefix(d, p+"/") {
			delete(f.dirs, d)
		}
	}
}

// AddDir creates a directory and any missing parents.
func (f *Fake) AddDir(p string) {
	f.mu.Lock()
	f.mkdirsLocked(p)
	f.mu.Unlock()
	f.changed(p, true)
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
			out = append(out, store.Entry{Name: path.Base(d), Kind: store.KindDir, MTime: f.mtime, RemoteID: f.feedID(d),
				ETag: f.etagLocked(d), External: f.externalLocked(d)})
		}
	}
	for p := range f.files {
		if parent(p) == dir {
			out = append(out, f.entryLocked(p))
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
	f.mu.Lock()
	e := f.entryLocked(p)
	f.mu.Unlock()
	return &reader{f: f, ctx: ctx, p: p, data: c}, e, nil
}

func (f *Fake) entryLocked(p string) store.Entry {
	c := f.files[p]
	mt, ok := f.mtimes[p]
	if !ok {
		mt = f.mtime
	}
	return store.Entry{Name: path.Base(p), Kind: store.KindFile, Size: int64(len(c)), MTime: mt, Hash: MD5(string(c)), RemoteID: f.feedID(p)}
}

// feedID is the item ID listings show for p: none without a feed or ETags.
func (f *Fake) feedID(p string) string {
	if !f.Feed && !f.ETags {
		return ""
	}
	return f.idLocked(p)
}

// Put implements remote.Remote.
func (f *Fake) Put(ctx context.Context, p string, in io.Reader, size int64, mtime time.Time) (store.Entry, error) {
	if err := f.fault(ctx, OpPut, p); err != nil {
		return store.Entry{}, err
	}
	b, err := io.ReadAll(in)
	if err != nil {
		return store.Entry{}, err
	}
	if f.Full.Load() {
		return store.Entry{}, ErrFull
	}
	if int64(len(b)) != size {
		return store.Entry{}, fmt.Errorf("fake: put %s: got %d bytes, want %d", p, len(b), size)
	}
	defer f.changed(p, false)
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.dirs[parent(p)] {
		return store.Entry{}, fmt.Errorf("%w: parent of %s", remote.ErrNotFound, p)
	}
	if f.dirs[p] {
		return store.Entry{}, fmt.Errorf("fake: put %s: is a directory", p)
	}
	f.files[p] = b
	f.mtimes[p] = mtime
	f.recordLocked(p, false)
	return f.entryLocked(p), nil
}

// PutIf implements remote.ConditionalRemote, if Conditional is set. The
// Fault hook runs before the condition is checked, so a test can change
// the file there, as another client racing the upload would.
func (f *Fake) PutIf(ctx context.Context, u service.Upload) (store.Entry, error) {
	p, base := u.Path, u.Base
	if !f.Conditional {
		return store.Entry{}, service.ErrNotSupported
	}
	if err := f.fault(ctx, OpPutIf, p); err != nil {
		return store.Entry{}, err
	}
	f.mu.Lock()
	c, exists := f.files[p]
	f.mu.Unlock()
	switch {
	case base == "" && exists, base != "" && (!exists || MD5(string(c)) != base):
		return store.Entry{}, service.ErrChanged
	}
	return f.Put(ctx, p, u.Content, u.Size, u.MTime)
}

// Mkdir implements remote.Remote.
func (f *Fake) Mkdir(ctx context.Context, p string) error {
	if err := f.fault(ctx, OpMkdir, p); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.files[p]; ok {
		return fmt.Errorf("fake: mkdir %s: is a file", p)
	}
	f.mkdirsLocked(p)
	return nil
}

// Move implements remote.Remote.
func (f *Fake) Move(ctx context.Context, from, to string, dir bool) error {
	if err := f.fault(ctx, OpMove, from+" -> "+to); err != nil {
		return err
	}
	defer f.changed(to, dir)
	defer f.changed(from, dir)
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.dirs[parent(to)] {
		return fmt.Errorf("%w: parent of %s", remote.ErrNotFound, to)
	}
	if !dir {
		c, ok := f.files[from]
		if !ok {
			return fmt.Errorf("%w: %s", remote.ErrNotFound, from)
		}
		if f.dirs[to] {
			return fmt.Errorf("fake: move %s: %s is a directory", from, to)
		}
		if _, ok := f.files[to]; ok {
			f.goneLocked(to, false) // replaced
		}
		f.files[to], f.mtimes[to] = c, f.entryLocked(from).MTime
		delete(f.files, from)
		delete(f.mtimes, from)
		f.moveIDsLocked(from, to)
		return nil
	}
	if !f.dirs[from] {
		return fmt.Errorf("%w: %s", remote.ErrNotFound, from)
	}
	if _, ok := f.files[to]; ok {
		return fmt.Errorf("fake: move %s: %s is a file", from, to)
	}
	for q := range f.files {
		if strings.HasPrefix(q, to+"/") {
			return fmt.Errorf("fake: move %s: %s is not empty", from, to)
		}
	}
	rename := func(q string) (string, bool) {
		if q == from {
			return to, true
		}
		if strings.HasPrefix(q, from+"/") {
			return to + q[len(from):], true
		}
		return "", false
	}
	for q, c := range f.files {
		if n, ok := rename(q); ok {
			f.files[n] = c
			delete(f.files, q)
			if mt, ok := f.mtimes[q]; ok {
				f.mtimes[n] = mt
				delete(f.mtimes, q)
			}
		}
	}
	var moved []string
	for d := range f.dirs {
		if _, ok := rename(d); ok {
			moved = append(moved, d)
		}
	}
	for _, d := range moved {
		n, _ := rename(d)
		delete(f.dirs, d)
		f.dirs[n] = true
	}
	f.moveIDsLocked(from, to)
	return nil
}

// Delete implements remote.Remote.
func (f *Fake) Delete(ctx context.Context, p string) error {
	if err := f.fault(ctx, OpDelete, p); err != nil {
		return err
	}
	defer f.changed(p, false)
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.files[p]; !ok {
		return fmt.Errorf("%w: %s", remote.ErrNotFound, p)
	}
	f.goneLocked(p, false)
	delete(f.files, p)
	delete(f.mtimes, p)
	return nil
}

// moveIDsLocked moves the IDs of the item at from and everything below it
// to to, and logs the move of the item itself (only).
func (f *Fake) moveIDsLocked(from, to string) {
	_, isFile := f.files[to]
	f.touchLocked(from)
	if old, ok := f.ids[to]; ok && from != to && old != f.ids[from] {
		delete(f.ids, to) // an empty directory replaced
	}
	ids := map[string]string{}
	for q, id := range f.ids {
		if q == from {
			ids[to] = id
			delete(f.ids, q)
		} else if strings.HasPrefix(q, from+"/") {
			ids[to+q[len(from):]] = id
			delete(f.ids, q)
		}
	}
	maps.Copy(f.ids, ids)
	f.recordLocked(to, !isFile)
}

// Rmdir implements remote.Remote.
func (f *Fake) Rmdir(ctx context.Context, p string) error {
	if err := f.fault(ctx, OpRmdir, p); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.dirs[p] || p == "" {
		return fmt.Errorf("%w: %s", remote.ErrNotFound, p)
	}
	for q := range f.files {
		if strings.HasPrefix(q, p+"/") {
			return fmt.Errorf("fake: rmdir %s: not empty", p)
		}
	}
	for d := range f.dirs {
		if strings.HasPrefix(d, p+"/") {
			return fmt.Errorf("fake: rmdir %s: not empty", p)
		}
	}
	f.goneLocked(p, true)
	delete(f.dirs, p)
	return nil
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
