package watch

import (
	"context"
	"errors"
	"path"
	"slices"
	"sync"

	"github.com/PaulTrampert/fetchmount/internal/remote"
	"github.com/PaulTrampert/fetchmount/internal/store"
)

// Polling by folder ETag (PLAN.md §8.7, #162). On Nextcloud and ownCloud a
// folder's ETag changes whenever anything below it does, and each listing
// gives the ETags of the folders in it. So a poll lists the root, then only
// the folders whose ETag isn't the one recorded in the database, and so on
// down. Folders on external storage can change without a new ETag: they are
// listed at every poll.
//
// The danger is recording an ETag for something that wasn't applied: the
// change is then hidden until the next full listing. A folder's ETag is
// therefore recorded only at the end, and only if (etagRun.value)
//
//   - it was read before the folder was listed, never after;
//   - the folder's listing was applied with nothing left out;
//   - every folder in that listing has, recorded, the very ETag the listing
//     gave for it (external storage aside).
//
// A locked folder (store.Node.Locked) is a link file here, whole without
// ever being listed, so it is no such folder and holds up nothing.
//
// The last rule carries any doubt about a folder (it couldn't be listed, or
// changed meanwhile, or the poll stopped before it) up to the root, so the
// next poll finds its way down to it again. The root itself has no recorded
// ETag: every poll lists it.

// listing is a directory's listing, as taken by Watcher.read.
type listing struct {
	entries []store.Entry
	gen     uint64 // the outbox generation it was taken under
	etag    string // the directory's ETag, read before the listing
	// When it was started and finished, by etagRun's clock.
	start, end int
}

func (l listing) has(id string) bool {
	return slices.ContainsFunc(l.entries, func(e store.Entry) bool { return e.RemoteID == id })
}

// etagRun is what one poll of a remote with folder ETags has read and
// applied. A nil *etagRun is a remote without them: its methods do nothing.
type etagRun struct {
	relistings uint64 // store.DB.Relistings when it started

	mu    sync.Mutex
	clock int
	// etags has the ETag of each folder, by remote path, as its parent's
	// latest listing gave it ("" on external storage).
	etags map[string]string
	// listings has the listings taken, by remote path; nil if they aren't
	// kept (a full listing applies each one at once).
	listings map[string]listing
	dirs     map[int64]*etagDir // the directories applied, or that should have been
	order    []int64            // the directories scan listed, parents first
	paths    map[int64]string   // where scan found the directories it looks into
	skipped  map[int64]string   // those it couldn't list
	unsure   bool               // some of them are new to the list
}

// etagDir is what became of a directory's listing.
type etagDir struct {
	etag     string
	complete bool
	kids     map[int64]etagKid
}

// etagKid is a directory in a listing.
type etagKid struct {
	etag     string // in the listing
	stored   string // in the database, before this run records any
	external bool
}

// hasETags reports whether the remote can be polled by folder ETag.
func (w *Watcher) hasETags() bool { return w.o.R.Traits().FolderETags }

func (w *Watcher) newETagRun(keep bool) *etagRun {
	r := &etagRun{relistings: w.o.DB.Relistings(), etags: map[string]string{}, dirs: map[int64]*etagDir{},
		paths: map[int64]string{}, skipped: map[int64]string{}}
	if keep {
		r.listings = map[string]listing{}
	}
	return r
}

func (r *etagRun) tick() int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.clock++
	return r.clock
}

// etag returns the ETag of the folder at p, if it was read.
func (r *etagRun) etag(p string) string {
	if r == nil {
		return ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.etags[p]
}

// took records listing l of the folder at p, just finished.
func (r *etagRun) took(p string, l *listing) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.clock++
	l.end = r.clock
	for _, e := range l.entries {
		if e.Kind != store.KindDir {
			continue
		}
		etag := e.ETag
		if e.External {
			etag = ""
		}
		r.etags[path.Join(p, e.Name)] = etag
	}
	if r.listings != nil {
		// Clipped, so that adding to one doesn't write into another's.
		l.entries = slices.Clip(l.entries)
		r.listings[p] = *l
	}
}

// listing returns the listing taken of the folder at p, if there is one.
func (r *etagRun) listing(p string) (listing, bool) {
	if r == nil {
		return listing{}, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	l, ok := r.listings[p]
	return l, ok
}

// applied records that directory id's listing was applied: completely, or
// with something left out.
func (r *etagRun) applied(id int64, etag string, complete bool, kids map[int64]etagKid) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.dirs[id] = &etagDir{etag: etag, complete: complete, kids: kids}
}

// failed records that directory id should be applied but wasn't (yet).
func (r *etagRun) failed(id int64) { r.applied(id, "", false, nil) }

// skip records that scan couldn't list directory id.
func (r *etagRun) skip(id int64, p string) {
	r.failed(id)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.skipped[id] = p
}

func (r *etagRun) isSkipped(id int64) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.skipped[id]
	return ok
}

// keepHeld reports whether items gone from their folders must be kept for
// now, because one of the folders that couldn't be listed may be where they
// went. A folder that couldn't be listed last time either doesn't count:
// some never can be, and deletes must not wait for them.
func (r *etagRun) keepHeld() bool { return r != nil && r.unsure }

// finish records the folder ETags run has established, and forgets those of
// the folders it listed without establishing one. A run that failed partway
// has still established some.
func (w *Watcher) finish(ctx context.Context, run *etagRun) {
	if run == nil || len(run.dirs) == 0 {
		return
	}
	run.mu.Lock()
	memo := make(map[int64]string, len(run.dirs))
	for id := range run.dirs { // each on its own: one failing says nothing of those below
		run.value(id, memo)
	}
	run.mu.Unlock()
	delete(memo, store.RootID)
	if ok, err := w.o.DB.SetETags(ctx, memo, run.relistings); err != nil {
		w.o.Log.Warn("recording the folders' ETags failed; the next poll lists them again", "err", err)
	} else if !ok {
		w.o.Log.Debug("a folder was listed twice at once; not recording ETags")
	}
}

// value returns the ETag to record for directory id, one of r.dirs, or "":
// see the top of the file. Called with r.mu held.
func (r *etagRun) value(id int64, memo map[int64]string) string {
	if v, ok := memo[id]; ok {
		return v
	}
	memo[id] = "" // moves during the poll could make a loop
	d := r.dirs[id]
	if !d.complete || d.etag == "" {
		return ""
	}
	for kid, k := range d.kids {
		if k.external {
			continue // listed at every poll anyway
		}
		v := k.stored
		if _, ok := r.dirs[kid]; ok {
			v = r.value(kid, memo)
		}
		if v == "" || v != k.etag {
			return ""
		}
	}
	memo[id] = d.etag
	return d.etag
}

// refusal reports whether err is a folder that can't be listed while the
// remote itself still answers, as far as is known.
func (w *Watcher) refusal(ctx context.Context, err error) bool {
	var le *listError
	return errors.As(err, &le) && ctx.Err() == nil && !w.offline()
}

// checkETags polls by folder ETag, and returns how many folders it listed
// and how many it couldn't. It first lists what it needs (scan) and then
// applies it all (applyDirs), so that an item missing from one folder can be
// found in another, and is moved rather than deleted and created.
//
// With before, it prepares a full listing, which finds everything but moves:
// it looks only into folders known to have changed, not into those with no
// recorded ETag or on external storage.
func (w *Watcher) checkETags(ctx context.Context, run *etagRun, before bool) (int, int, error) {
	n, err := w.scan(ctx, run, store.RootID, before)
	if err != nil {
		return n, len(run.skipped), err
	}
	if err := w.applyScan(ctx, run, before); err != nil || before {
		return n, len(run.skipped), err
	}
	// External storage the way down from the root didn't lead to, now that
	// moves made above it are applied.
	ext, err := w.o.DB.ExternalDirs(ctx)
	if err != nil {
		return n, len(run.skipped), err
	}
	for _, id := range ext {
		if _, seen := run.paths[id]; seen {
			continue
		}
		m, err := w.scan(ctx, run, id, false)
		n += m
		if err != nil {
			return n, len(run.skipped), err
		}
		if m == 0 && !run.isSkipped(id) {
			// Gone. Its parent's listing says so.
			if d, err := w.o.DB.Get(ctx, id); err == nil && d.ParentID != store.RootID {
				if m, err = w.scan(ctx, run, d.ParentID, false); err != nil {
					return n, len(run.skipped), err
				}
				n += m
			}
		}
	}
	if len(run.order) > 0 {
		err = w.applyScan(ctx, run, before)
	}
	return n, len(run.skipped), err
}

// applyScan applies the listings scan took since the last call.
func (w *Watcher) applyScan(ctx context.Context, run *etagRun, before bool) error {
	dirs := run.order
	run.order = nil
	for _, p := range run.skipped {
		if !w.refused[p] {
			run.unsure = true
		}
	}
	if !before {
		w.refused = map[string]bool{}
		for _, p := range run.skipped {
			w.refused[p] = true
		}
	}
	return w.applyDirs(ctx, dirs, nil, nil, run)
}

// scan lists directory id, and the folders below it that have changed
// according to their ETags, without applying anything yet. It returns how
// many it listed. Folders that aren't known here are left to applyDirs,
// which lists what is new.
func (w *Watcher) scan(ctx context.Context, run *etagRun, id int64, before bool) (int, error) {
	var mu sync.Mutex // guards run.order and run.paths
	listed := 0
	_, skipped, err := w.each(ctx, id, func(ctx context.Context, d int64) ([]int64, error) {
		mu.Lock()
		p, ok := run.paths[d]
		mu.Unlock()
		if !ok {
			var err error
			if p, err = w.o.DB.RemotePath(ctx, d); err != nil {
				if errors.Is(err, store.ErrNotFound) {
					err = nil
				}
				return nil, err
			}
			mu.Lock()
			run.paths[d] = p
			mu.Unlock()
		}
		run.failed(d) // until applyDirs applies it
		l, none, err := w.readDir(ctx, d, p, run)
		if none || err != nil {
			return nil, err
		}
		mu.Lock()
		run.order = append(run.order, d)
		listed++
		mu.Unlock()
		var kids []int64
		for _, e := range l.entries {
			if e.Kind != store.KindDir {
				continue
			}
			c, err := w.nodeOf(ctx, d, e)
			if err != nil {
				return nil, err
			}
			if c == nil {
				continue
			}
			look := e.External || e.ETag == "" || c.ETag != e.ETag || !c.Listed
			if before {
				look = !e.External && c.ETag != "" && c.ETag != e.ETag
			}
			if !look {
				continue
			}
			mu.Lock()
			if _, dup := run.paths[c.ID]; !dup { // one item can be shared twice
				run.paths[c.ID] = path.Join(p, e.Name)
				kids = append(kids, c.ID)
			}
			mu.Unlock()
		}
		return kids, nil
	})
	if w.refusal(ctx, err) && id != store.RootID {
		skipped, err = []int64{id}, nil
	}
	for _, s := range skipped {
		run.skip(s, run.paths[s])
	}
	return listed, err
}

// nodeOf returns the directory that e, a folder listed in directory dir, is
// here: the one with its item ID, wherever that is, or else the one of its
// name; nil if there is none.
func (w *Watcher) nodeOf(ctx context.Context, dir int64, e store.Entry) (*store.Node, error) {
	n, err := w.o.DB.Lookup(ctx, dir, e.Name)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	if err == nil && !n.IsDir() {
		n = nil
	}
	if n != nil && (n.RemoteID == e.RemoteID || n.RemoteID == "" || e.RemoteID == "") {
		return n, nil
	}
	byID, err := w.o.DB.ByRemoteID(ctx, e.RemoteID)
	if err != nil {
		return nil, err
	}
	if len(byID) == 1 && byID[0].IsDir() && byID[0].ID != store.RootID {
		return byID[0], nil
	}
	return n, nil
}

// stillThereETag is stillThere for an ETag poll: directory dir's listing
// has item id, and old is where it was. A listing of old that the poll has
// is enough if it no longer has the item, or is newer than dir's. If old
// can't be listed, the item is taken to be there still.
func (w *Watcher) stillThereETag(ctx context.Context, old int64, id string, dir int64, run *etagRun) (bool, error) {
	p, err := w.o.DB.RemotePath(ctx, old)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	dp, err := w.o.DB.RemotePath(ctx, dir)
	if err != nil {
		return false, err
	}
	if l, ok := run.listing(p); ok {
		if !l.has(id) {
			return false, nil
		}
		if dl, ok := run.listing(dp); ok && l.start > dl.end {
			return true, nil
		}
	}
	l, err := w.read(ctx, p, run)
	switch {
	case errors.Is(err, remote.ErrNotFound):
		return false, nil
	case w.refusal(ctx, err):
		return true, nil
	case err != nil:
		return false, err
	}
	return l.has(id), nil
}
