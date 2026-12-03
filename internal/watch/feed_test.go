package watch

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/PaulTrampert/cloud-fs/internal/remote/remotetest"
)

func withFeed(f *remotetest.Fake) { f.Feed = true }

func setupFeed(t *testing.T) *env {
	t.Helper()
	return setup(t, Options{NotifyInterval: 20 * time.Millisecond}, withFeed)
}

// download makes the file at p downloaded, as a read would.
func (e *env) download(t *testing.T, p string) int64 {
	t.Helper()
	ctx := context.Background()
	n, err := e.db.LookupPath(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	rc, entry, err := e.r.Open(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	f, tmp, err := e.nodes.CreateTemp(n.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(f, rc); err != nil {
		t.Fatal(err)
	}
	if err := e.nodes.CommitHydration(ctx, n.ID, f, tmp, entry.Version()); err != nil {
		t.Fatal(err)
	}
	return n.ID
}

func (e *env) content(p string) string {
	b, _ := os.ReadFile(filepath.Join(e.root, p))
	return string(b)
}

func (e *env) idOf(p string) int64 {
	n, err := e.db.LookupPath(context.Background(), p)
	if err != nil {
		return 0
	}
	return n.ID
}

func TestFeedFollowsMoves(t *testing.T) {
	e := setupFeed(t)
	ctx := context.Background()
	e.run(t)
	e.firstListing(t)
	if !e.w.Notifying() || !e.w.isFeed() {
		t.Fatal("not reading the change feed")
	}
	polls := e.polls.Load()
	a := e.download(t, "a.txt")
	b := e.download(t, "d/b.txt")

	// A rename in place, and a move into another directory.
	if err := e.r.Move(ctx, "a.txt", "renamed.txt", false); err != nil {
		t.Fatal(err)
	}
	e.r.AddDir("e")
	if err := e.r.Move(ctx, "d/b.txt", "e/b.txt", false); err != nil {
		t.Fatal(err)
	}
	eventually(t, "moves followed", func() bool { return e.has("renamed.txt") && e.has("e/b.txt") })
	if e.has("a.txt") || e.has("d/b.txt") {
		t.Error("old names still there")
	}
	if e.idOf("renamed.txt") != a || e.idOf("e/b.txt") != b {
		t.Error("moved files are new nodes: their downloads were lost")
	}
	if e.content("renamed.txt") != "a" || e.content("e/b.txt") != "b" {
		t.Errorf("content after the move: %q, %q", e.content("renamed.txt"), e.content("e/b.txt"))
	}

	// A folder moved into a folder created at the same time.
	if err := e.r.Mkdir(ctx, "new/deeper"); err != nil {
		t.Fatal(err)
	}
	if err := e.r.Move(ctx, "e", "new/deeper/e", true); err != nil {
		t.Fatal(err)
	}
	eventually(t, "folder moved into a new folder", func() bool { return e.has("new/deeper/e/b.txt") })
	if e.idOf("new/deeper/e/b.txt") != b || e.content("new/deeper/e/b.txt") != "b" {
		t.Error("the file in the moved folder lost its download")
	}

	// Deletes, of a file and of a folder.
	e.r.Remove("renamed.txt")
	e.r.Remove("new")
	eventually(t, "deletes applied", func() bool { return !e.has("renamed.txt") && !e.has("new") })

	if e.polls.Load() != polls {
		t.Error("a change caused a full listing")
	}
}

func TestFeedResumesAfterRestart(t *testing.T) {
	e := setupFeed(t)
	stop := e.start()
	e.firstListing(t)
	eventually(t, "cursor stored", func() bool { return e.w.storedCursor(context.Background()) != "" })
	stop()
	if e.polls.Load() != 1 {
		t.Fatalf("%d full listings, want 1", e.polls.Load())
	}

	// Changes made while the daemon was down.
	b := e.download(t, "d/b.txt")
	if err := e.r.Move(context.Background(), "d/b.txt", "b.txt", false); err != nil {
		t.Fatal(err)
	}
	e.r.AddFile("while-down.txt", "x")

	e.w = New(e.w.o)
	e.run(t)
	eventually(t, "changes made while down", func() bool { return e.has("while-down.txt") && e.has("b.txt") })
	if e.idOf("b.txt") != b {
		t.Error("the move became a delete and a create")
	}
	if e.polls.Load() != 1 {
		t.Errorf("restart listed everything again (%d listings)", e.polls.Load())
	}
}

func TestFeedExpiredCursor(t *testing.T) {
	e := setupFeed(t)
	e.run(t)
	e.firstListing(t)
	e.r.ExpireCursors()
	e.r.AddFile("after.txt", "x")
	eventually(t, "full listing after the cursor expired", func() bool { return e.has("after.txt") && e.polls.Load() == 2 })
	// And the feed goes on from the new cursor.
	e.r.AddFile("later.txt", "x")
	eventually(t, "feed resumed", func() bool { return e.has("later.txt") })
	if e.polls.Load() != 2 {
		t.Errorf("%d full listings, want 2", e.polls.Load())
	}
}

func TestFeedKeepsLocalWork(t *testing.T) {
	e := setupFeed(t)
	ctx := context.Background()
	e.run(t)
	e.firstListing(t)
	id := e.download(t, "d/b.txt")
	if err := e.nodes.MarkDirty(ctx, id); err != nil {
		t.Fatal(err)
	}
	// Moved on the remote while changed here: not followed (the outbox
	// uploads the change to the old path, M2's rules), and kept.
	if err := e.r.Move(ctx, "d/b.txt", "moved.txt", false); err != nil {
		t.Fatal(err)
	}
	eventually(t, "new place listed", func() bool { return e.has("moved.txt") })
	if e.idOf("d/b.txt") != id {
		t.Error("the changed file was moved or lost")
	}
}
