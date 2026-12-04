// Package servicetest holds the conformance tests every service extension
// must pass (package service). Each implementation runs them against a
// fake of its own service's API (an httptest server), and the in-memory
// test remote runs them too, so the watcher's tests and the real feeds
// agree on what a feed reports.
package servicetest

import (
	"context"
	"errors"
	"testing"

	"github.com/PaulTrampert/fetchmount/internal/service"
)

// FeedHarness drives a ChangeFeed's service the way another client (a
// browser, a phone) would.
type FeedHarness struct {
	// Feed is the feed under test, for a profile whose remote root is an
	// empty folder.
	Feed service.ChangeFeed
	// AddDir creates folder name in folder parent (an ID) and returns its ID.
	AddDir func(t *testing.T, parent, name string) string
	// AddFile creates file name with content in folder parent and returns its ID.
	AddFile func(t *testing.T, parent, name, content string) string
	// SetContent replaces the content of file id.
	SetContent func(t *testing.T, id, content string)
	// Rename renames item id in place.
	Rename func(t *testing.T, id, name string)
	// Move moves item id into folder parent, keeping its name.
	Move func(t *testing.T, id, parent string)
	// Delete deletes (or trashes) item id; a folder goes with everything
	// in it.
	Delete func(t *testing.T, id string)
	// Outside, if set, returns the ID of a folder outside the profile's
	// tree (the profile is a subfolder), to check moves out of the tree.
	Outside func(t *testing.T) string
	// Expire, if set, makes every cursor taken so far expire.
	Expire func(t *testing.T)
	// DeletesByPath is true for a feed that reports deletes by Path only.
	DeletesByPath bool
	// Settle, if set, waits until changes made so far show in the feed
	// (a real service's feed can lag).
	Settle func()
}

// TestFeed runs the change feed conformance tests.
func TestFeed(t *testing.T, h FeedHarness) {
	ctx := context.Background()
	if h.Settle == nil {
		h.Settle = func() {}
	}
	root, err := h.Feed.RootID(ctx)
	if err != nil || root == "" {
		t.Fatalf("RootID = %q, %v", root, err)
	}
	if again, err := h.Feed.RootID(ctx); err != nil || again != root {
		t.Fatalf("RootID changed: %q, then %q, %v", root, again, err)
	}

	// changes returns the changes since cursor, and the new cursor. Only
	// the last change for each item counts: a feed may report one item
	// several times, or only its latest state.
	changes := func(t *testing.T, cursor string) (map[string]service.Change, string) {
		t.Helper()
		h.Settle()
		cs, next, err := h.Feed.Changes(ctx, cursor)
		if err != nil {
			t.Fatalf("Changes: %v", err)
		}
		if next == "" {
			t.Fatal("Changes returned an empty cursor")
		}
		last := map[string]service.Change{}
		for _, c := range cs {
			if c.ID == "" && c.Path == "" {
				t.Fatalf("change with neither ID nor Path: %+v", c)
			}
			key := c.ID
			if key == "" {
				key = "path:" + c.Path
			}
			last[key] = c
		}
		return last, next
	}
	cursor := func(t *testing.T) string {
		t.Helper()
		h.Settle()
		c, err := h.Feed.Cursor(ctx)
		if err != nil || c == "" {
			t.Fatalf("Cursor = %q, %v", c, err)
		}
		return c
	}
	want := func(t *testing.T, got map[string]service.Change, id, parent string, dir bool) {
		t.Helper()
		c, ok := got[id]
		if !ok {
			t.Fatalf("no change reported for %s; got %v", id, got)
		}
		if c.Deleted || c.ParentID != parent || c.Dir != dir {
			t.Fatalf("change for %s = %+v, want parent %s, dir %v, not deleted", id, c, parent, dir)
		}
	}
	wantGone := func(t *testing.T, got map[string]service.Change, id, path string) {
		t.Helper()
		if h.DeletesByPath {
			if c, ok := got["path:"+path]; !ok || !c.Deleted {
				t.Fatalf("no delete reported for %s; got %v", path, got)
			}
			return
		}
		if c, ok := got[id]; !ok || !c.Deleted {
			t.Fatalf("no delete reported for %s; got %v", id, got)
		}
	}

	var dir, file, sub string
	t.Run("Add", func(t *testing.T) {
		c := cursor(t)
		dir = h.AddDir(t, root, "Docs")
		file = h.AddFile(t, dir, "a.txt", "one")
		got, _ := changes(t, c)
		want(t, got, dir, root, true)
		want(t, got, file, dir, false)
	})
	if file == "" {
		t.FailNow()
	}
	t.Run("Resume", func(t *testing.T) {
		c := cursor(t)
		h.AddFile(t, root, "b.txt", "two")
		got, next := changes(t, c)
		if len(got) == 0 {
			t.Fatal("nothing reported")
		}
		// Reading from the same cursor again gives the same changes (the
		// watcher stores the new cursor only once they are applied).
		again, _ := changes(t, c)
		if len(again) < len(got) {
			t.Fatalf("second read from the same cursor: %v, first %v", again, got)
		}
		// And nothing more from the new one.
		after, _ := changes(t, next)
		for id, ch := range after {
			if ch.ParentID == root || ch.ParentID == dir {
				t.Fatalf("change %s reported again after the cursor that covered it: %+v", id, ch)
			}
		}
	})
	t.Run("Content", func(t *testing.T) {
		c := cursor(t)
		h.SetContent(t, file, "changed")
		got, _ := changes(t, c)
		want(t, got, file, dir, false)
	})
	t.Run("Rename", func(t *testing.T) {
		c := cursor(t)
		h.Rename(t, file, "renamed.txt")
		got, _ := changes(t, c)
		want(t, got, file, dir, false)
	})
	t.Run("Move", func(t *testing.T) {
		sub = h.AddDir(t, root, "Other")
		c := cursor(t)
		h.Move(t, file, sub)
		got, _ := changes(t, c)
		want(t, got, file, sub, false)
	})
	t.Run("MoveDir", func(t *testing.T) {
		c := cursor(t)
		h.Move(t, sub, dir)
		got, _ := changes(t, c)
		want(t, got, sub, dir, true)
	})
	t.Run("Delete", func(t *testing.T) {
		gone := h.AddFile(t, root, "gone.txt", "x")
		c := cursor(t)
		h.Delete(t, gone)
		got, _ := changes(t, c)
		wantGone(t, got, gone, "gone.txt")
	})
	t.Run("DeleteDir", func(t *testing.T) {
		c := cursor(t)
		h.Delete(t, dir)
		got, _ := changes(t, c)
		wantGone(t, got, dir, "Docs")
	})
	if h.Outside != nil {
		t.Run("MoveOut", func(t *testing.T) {
			f := h.AddFile(t, root, "leaving.txt", "x")
			c := cursor(t)
			h.Move(t, f, h.Outside(t))
			got, _ := changes(t, c)
			// Either way, the watcher must see it leave the tree: a
			// parent it doesn't know, or a delete.
			ch, ok := got[f]
			if !ok || (!ch.Deleted && ch.ParentID == root) {
				t.Fatalf("move out of the tree not reported: %v", got)
			}
		})
	}
	if h.Expire != nil {
		t.Run("Expired", func(t *testing.T) {
			c := cursor(t)
			h.Expire(t)
			_, _, err := h.Feed.Changes(ctx, c)
			if !errors.Is(err, service.ErrExpired) {
				t.Fatalf("Changes on an expired cursor: %v, want ErrExpired", err)
			}
		})
	}
}
