package watch

import (
	"context"
	"errors"
	"path"
	"slices"
	"sync"

	"github.com/PaulTrampert/fetchmount/internal/remote"
	"github.com/PaulTrampert/fetchmount/internal/service"
	"github.com/PaulTrampert/fetchmount/internal/store"
)

// A change feed by item ID (package service, PLAN.md §8.7, M7b) tells the
// watcher which items changed, by ID, and where they are now. The watcher
// lists the folders concerned again, through rclone, exactly as for a
// path-based notification; what the IDs add is that a move or rename made
// in the cloud moves the local node (Manager.MoveRemote), so downloaded
// content stays, and that a delete is found without the old path. The
// feed's cursor is stored, so a restart resumes from it instead of
// listing everything.

// Meta keys for the feed's position.
const (
	MetaFeedCursor = "feed_cursor"
	// MetaFeedRemote is the remote the cursor belongs to: a cursor is
	// thrown away when the profile's remote changes.
	MetaFeedRemote = "feed_remote"
)

// changeFeed returns the remote's change feed, or nil.
func (w *Watcher) changeFeed(ctx context.Context) (service.ChangeFeed, error) {
	f, ok := w.o.R.(remote.Feeder)
	if !ok {
		return nil, nil
	}
	return f.ChangeFeed(ctx)
}

// storedCursor returns the stored feed cursor, if it belongs to this remote.
func (w *Watcher) storedCursor(ctx context.Context) string {
	r, err := w.o.DB.GetMeta(ctx, MetaFeedRemote)
	if err != nil || r != w.o.R.String() {
		return ""
	}
	c, _ := w.o.DB.GetMeta(ctx, MetaFeedCursor)
	return c
}

func (w *Watcher) storeCursor(ctx context.Context, c string) error {
	if err := w.o.DB.SetMeta(ctx, MetaFeedRemote, w.o.R.String()); err != nil {
		return err
	}
	if err := w.o.DB.SetMeta(ctx, MetaFeedCursor, c); err != nil {
		return err
	}
	w.cursor = c
	return nil
}

// feedStart takes the feed's cursor before a full listing (changes made
// during the listing are read from it afterwards), and records the remote
// root's item ID, which no listing gives.
func (w *Watcher) feedStart(ctx context.Context) (string, error) {
	cf, err := w.changeFeed(ctx)
	if err != nil || cf == nil {
		return "", err
	}
	root, err := cf.RootID(ctx)
	if err != nil {
		// The root's ID survives renames and moves, so the one recorded
		// last time will do when the service won't answer (throttling):
		// a full listing isn't held up by it.
		if n, gerr := w.o.DB.Get(ctx, store.RootID); gerr == nil && n.RemoteID != "" {
			w.o.Log.Warn("finding the remote root's ID failed; using the one recorded", "err", err)
			return cf.Cursor(ctx)
		}
		return "", err
	}
	if err := w.o.DB.SetRemoteID(ctx, store.RootID, root); err != nil {
		return "", err
	}
	return cf.Cursor(ctx)
}

// checkFeed reads the feed from the stored cursor and applies what it
// reports. The new cursor is stored only once everything is applied, so
// a failure reads the same changes again. It returns service.ErrExpired
// if a full listing is needed.
func (w *Watcher) checkFeed(ctx context.Context) error {
	cf, err := w.changeFeed(ctx)
	if err != nil {
		return err
	}
	if cf == nil {
		return service.ErrExpired
	}
	changes, next, err := cf.Changes(ctx, w.cursor)
	if w.o.Conn != nil && ctx.Err() == nil {
		// The service answered, even if to refuse the cursor: it is
		// reachable. Asking for patience is reported as such (Throttled).
		if errors.Is(err, service.ErrExpired) {
			w.o.Conn.Report(nil)
		} else {
			w.o.Conn.Report(err)
		}
	}
	if err != nil {
		return err
	}
	if len(changes) > 0 {
		w.o.Log.Debug("remote changes", "count", len(changes))
		if err := w.applyChanges(ctx, changes); err != nil {
			return err
		}
	}
	if next != w.cursor {
		return w.storeCursor(ctx, next)
	}
	return nil
}

// applyChanges lists again the directories that changes concern: first
// the ones items are in now, then the ones they left, so a moved item is
// found in its new place (and moved there, see followMoves) before its
// old place is listed without it.
func (w *Watcher) applyChanges(ctx context.Context, changes []service.Change) error {
	db := w.o.DB
	var (
		newDirs []int64
		inNew   = map[int64]bool{}
		oldDirs = map[int64]bool{}
		paths   = map[string]bool{}
		// moved maps the ID of each item that may have moved to the ID
		// of the folder it is in now.
		moved = map[string]string{}
	)
	for _, c := range changes {
		if c.ID == "" {
			dir := path.Dir(c.Path)
			if dir == "." {
				dir = ""
			}
			paths[dir] = true
			continue
		}
		if c.Deleted {
			delete(moved, c.ID)
		} else if c.ParentID != "" {
			moved[c.ID] = c.ParentID
		}
		nodes, err := db.ByRemoteID(ctx, c.ID)
		if err != nil {
			return err
		}
		// The folder it is in now. One that isn't known may be new: the
		// listing of its own parent adds it, and lists it.
		var parent int64
		if !c.Deleted && c.ParentID != "" {
			ps, err := db.ByRemoteID(ctx, c.ParentID)
			if err != nil {
				return err
			}
			// (A locked folder is a link, and isn't listed.)
			if len(ps) == 1 && ps[0].IsDir() {
				parent = ps[0].ID
				if !inNew[parent] {
					inNew[parent] = true
					newDirs = append(newDirs, parent)
				}
			}
		}
		for _, n := range nodes {
			if n.ID != store.RootID && n.ParentID != parent {
				oldDirs[n.ParentID] = true
			}
		}
	}
	var old []int64
	for id := range oldDirs {
		if !inNew[id] {
			old = append(old, id)
		}
	}
	if err := w.applyDirs(ctx, newDirs, old, moved, nil); err != nil {
		return err
	}
	for p := range paths {
		if err := w.listFrom(ctx, p); err != nil {
			return err
		}
	}
	return nil
}

// applyDirs lists and applies directories newDirs, then oldDirs, with the
// new directories below them, following moves (followMoves; moved is what
// the feed says of them). With run, the listings come from an ETag poll.
func (w *Watcher) applyDirs(ctx context.Context, newDirs, oldDirs []int64, moved map[string]string, run *etagRun) error {
	// While the directories items moved into are listed, the places
	// they left keep them (hold): a folder may be listed before the new
	// folder below it that one of its children moved into, a move the
	// feed may not have reported yet. Those places are listed again at
	// the end, without holding anything.
	var held sync.Map
	unlisted := func(c *store.Node) bool { return !c.Listed && !run.isSkipped(c.ID) }
	pass := func(dirs []int64, hold bool) error {
		before := func(dir int64, entries []store.Entry, gen uint64) ([]store.Entry, error) {
			if err := w.followMoves(ctx, dir, entries, gen, moved, run); err != nil {
				return nil, err
			}
			if !hold {
				return entries, nil
			}
			out, n, err := w.holdMoved(ctx, dir, entries)
			if n > 0 {
				held.Store(dir, true)
			}
			return out, err
		}
		for _, id := range dirs {
			if _, _, err := w.walkWith(ctx, id, unlisted, before, run); err != nil {
				if run != nil && w.refusal(ctx, err) {
					continue // the next poll lists it again
				}
				return err
			}
		}
		return nil
	}
	if err := pass(newDirs, true); err != nil {
		return err
	}
	if run.keepHeld() {
		return nil
	}
	old := append([]int64(nil), oldDirs...)
	held.Range(func(k, _ any) bool {
		if id := k.(int64); !slices.Contains(old, id) {
			old = append(old, id)
		}
		return true
	})
	return pass(old, false)
}

// holdMoved adds to directory dir's listing the children with an item
// ID it no longer has, unchanged, so applying the listing doesn't delete
// them before their new place, if they have one, is listed. That holds
// the ones the feed says moved, and also the ones it hasn't reported
// yet: a folder moved into a new folder after the feed reported the new
// folder (#86), or Drive's eventual consistency. It returns how many it
// held.
func (w *Watcher) holdMoved(ctx context.Context, dir int64, entries []store.Entry) ([]store.Entry, int, error) {
	kids, err := w.o.DB.Children(ctx, dir)
	if err != nil {
		return nil, 0, err
	}
	listed := make(map[string]bool, len(entries))
	names := make(map[string]bool, len(entries))
	for _, e := range entries {
		listed[e.RemoteID] = true
		names[e.Name] = true
	}
	n := 0
	for _, k := range kids {
		if k.RemoteID == "" || listed[k.RemoteID] {
			continue
		}
		name := k.RemoteName
		if name == "" {
			name = k.Name
		}
		if names[name] {
			continue // something else took its place
		}
		e := store.Entry{Name: name, Kind: k.Kind, Size: k.Remote.Size,
			MTime: k.Remote.MTime, Hash: k.Remote.Hash, RemoteID: k.RemoteID, Link: k.Link, LinkExt: k.LinkExt,
			External: k.External}
		if k.Name != name {
			e.LocalName = k.Name
		}
		entries = append(entries, e)
		n++
	}
	return entries, n, nil
}

// followMoves runs before the fresh listing of directory dir is applied.
// Each entry that is a single node elsewhere, or under another name, is
// moved here first, keeping its content, if the feed says it moved into
// dir (moved: item ID → folder ID) or, failing that, if its old place no
// longer has it. The feed's word isn't enough on its own, nor needed:
// Drive's change list is eventually consistent, so a listing made for
// one change can find an item moved by another the feed hasn't reported
// yet; and an item listed in two places (through a Drive shortcut) must
// not move back and forth. A move that can't be followed is left to the
// listings.
//
// An ETag poll (run) has no feed: a rename shows in the listing itself, and
// for a move it asks the old place, usually listed by the same poll.
func (w *Watcher) followMoves(ctx context.Context, dir int64, entries []store.Entry, gen uint64, moved map[string]string, run *etagRun) error {
	if run == nil {
		_, _, err := w.followOnce(ctx, dir, entries, gen, moved, nil)
		return err
	}
	// A name can be free only once another move is made (log.1 became
	// log.2, and log.2 log.3), so go on while that helps.
	for {
		done, refused, err := w.followOnce(ctx, dir, entries, gen, moved, run)
		if err != nil || done == 0 || refused == 0 {
			return err
		}
	}
}

// followOnce goes through entries once for followMoves, and returns how
// many moves it made and how many Manager.MoveRemote refused.
func (w *Watcher) followOnce(ctx context.Context, dir int64, entries []store.Entry, gen uint64, moved map[string]string, run *etagRun) (done, refused int, err error) {
	d, err := w.o.DB.Get(ctx, dir)
	if err != nil || d.RemoteID == "" && run == nil {
		return 0, 0, err
	}
	names := map[string]string{} // item ID by name
	if run != nil {
		for _, e := range entries {
			names[e.Name] = e.RemoteID
		}
	}
	for _, e := range entries {
		if e.RemoteID == "" {
			continue
		}
		nodes, err := w.o.DB.ByRemoteID(ctx, e.RemoteID)
		if err != nil {
			return done, refused, err
		}
		if len(nodes) != 1 || nodes[0].ID == store.RootID || nodes[0].ID == dir {
			continue
		}
		n := nodes[0]
		name := n.RemoteName
		if name == "" {
			name = n.Name
		}
		if n.ParentID == dir && name == e.Name {
			continue // where it was
		}
		there := false
		switch {
		case run != nil && n.ParentID == dir:
			there = names[name] == e.RemoteID
		case run != nil:
			there, err = w.stillThereETag(ctx, n.ParentID, e.RemoteID, dir, run)
		case moved[e.RemoteID] != d.RemoteID:
			there, err = w.stillThere(ctx, n.ParentID, e.RemoteID)
		}
		if err != nil {
			return done, refused, err
		}
		if there {
			continue
		}
		ok, err := w.o.Nodes.MoveRemote(ctx, n.ID, dir, e.Local(), gen)
		if err != nil {
			return done, refused, err
		}
		if ok {
			done++
		} else {
			refused++
		}
	}
	return done, refused, nil
}

// stillThere lists directory dir and reports whether it has the item
// with ID id. A directory that is gone has nothing.
func (w *Watcher) stillThere(ctx context.Context, dir int64, id string) (bool, error) {
	p, err := w.o.DB.RemotePath(ctx, dir)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	entries, err := w.list(ctx, p)
	if errors.Is(err, remote.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for _, e := range entries {
		if e.RemoteID == id {
			return true, nil
		}
	}
	return false, nil
}
