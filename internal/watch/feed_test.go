package watch

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PaulTrampert/fetchmount/internal/conn"
	"github.com/PaulTrampert/fetchmount/internal/pause"
	"github.com/PaulTrampert/fetchmount/internal/remote/remotetest"
	"github.com/PaulTrampert/fetchmount/internal/service"
	"github.com/PaulTrampert/fetchmount/internal/store"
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

// settled waits for the node manager to finish the change it is making.
// A move from the remote is committed to the database first and its
// backing file renamed after, both under the manager's lock, so has and
// idOf can see an item in its new place before its content is there. Gen
// takes that lock.
func (e *env) settled() { e.nodes.Gen() }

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
	e.settled()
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
	e.settled()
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

// Drive's change list is eventually consistent: a batch can report one
// change (a new file) but not yet another (a move into the same folder).
// Listing the folder for the first must still follow the second.
func TestFeedMoveNotReportedYet(t *testing.T) {
	e := setupFeed(t)
	ctx := context.Background()
	stop := e.start()
	e.firstListing(t)
	stop()
	b := e.download(t, "d/b.txt")
	if err := e.r.Move(ctx, "d/b.txt", "back.txt", false); err != nil {
		t.Fatal(err)
	}
	e.r.AddFile("new.txt", "x")
	root, _ := e.db.Get(ctx, store.RootID)
	err := e.w.applyChanges(ctx, []service.Change{{ID: e.r.ID("new.txt"), ParentID: root.RemoteID, Name: "new.txt"}})
	if err != nil {
		t.Fatal(err)
	}
	if !e.has("new.txt") || e.idOf("back.txt") != b {
		t.Fatalf("the unreported move wasn't followed (back.txt: %d, want %d)", e.idOf("back.txt"), b)
	}
	if e.content("back.txt") != "b" || e.has("d/b.txt") {
		t.Error("the download didn't move with it")
	}
}

// The same, for a folder moved into a folder made at the same time: the
// batch reports only the new folder, and the listing of its parent, made
// for it, no longer has the moved folder. The moved folder must be kept
// until the new folders below are listed and it is found there, or its
// downloads are lost (#86: TestFeedFollowsMoves under load).
func TestFeedMoveIntoNewFolderNotReportedYet(t *testing.T) {
	e := setupFeed(t)
	ctx := context.Background()
	stop := e.start()
	e.firstListing(t)
	stop()
	b := e.download(t, "d/b.txt")
	if err := e.r.Mkdir(ctx, "new/deeper"); err != nil {
		t.Fatal(err)
	}
	if err := e.r.Move(ctx, "d", "new/deeper/d", true); err != nil {
		t.Fatal(err)
	}
	root, _ := e.db.Get(ctx, store.RootID)
	err := e.w.applyChanges(ctx, []service.Change{{ID: e.r.ID("new"), ParentID: root.RemoteID, Name: "new", Dir: true}})
	if err != nil {
		t.Fatal(err)
	}
	if e.idOf("new/deeper/d/b.txt") != b || e.content("new/deeper/d/b.txt") != "b" || e.has("d") {
		t.Errorf("the unreported move wasn't followed: b.txt is node %d (want %d), content %q",
			e.idOf("new/deeper/d/b.txt"), b, e.content("new/deeper/d/b.txt"))
	}
}

// An item listed in two places (a folder reached directly and through a
// Drive shortcut) has one ID in both; a listing of either mustn't move it.
func TestFeedSameIDInTwoPlaces(t *testing.T) {
	e := setupFeed(t)
	ctx := context.Background()
	stop := e.start()
	e.firstListing(t)
	stop()
	b := e.download(t, "d/b.txt")
	e.r.AddDir("s")
	root, _ := e.db.Get(ctx, store.RootID)
	if err := e.w.applyChanges(ctx, []service.Change{{ID: e.r.ID("s"), ParentID: root.RemoteID, Name: "s", Dir: true}}); err != nil {
		t.Fatal(err)
	}
	s, err := e.db.LookupPath(ctx, "s")
	if err != nil {
		t.Fatal(err)
	}
	// s lists b.txt under its ID too, as a shortcut's target would.
	entries := []store.Entry{{Name: "b.txt", Kind: store.KindFile, Size: 1, RemoteID: e.r.ID("d/b.txt")}}
	if err := e.w.followMoves(ctx, s.ID, entries, e.nodes.Gen(), nil, nil); err != nil {
		t.Fatal(err)
	}
	if e.idOf("d/b.txt") != b {
		t.Error("an item still in its place was moved")
	}
}

// A folder that can't be listed doesn't stop the feed: the cursor is
// stored after a full listing that skipped it, and later changes next to
// it are applied (#50).
func TestFeedWithUnlistableFolder(t *testing.T) {
	e := setupFeed(t)
	e.r.SetFault(func(ctx context.Context, op, p string) error {
		if op == remotetest.OpList && p == "d" {
			return errors.New("access denied")
		}
		return nil
	})
	e.run(t)
	eventually(t, "cursor stored", func() bool { return e.w.storedCursor(context.Background()) != "" })
	if !e.has("a.txt") || !e.has("d") {
		t.Error("the first listing is incomplete")
	}
	e.r.AddFile("later.txt", "x")
	eventually(t, "a change next to the folder", func() bool { return e.has("later.txt") })
	if e.polls.Load() != 1 {
		t.Errorf("%d full listings, want 1", e.polls.Load())
	}
}

// A feed that can wait for changes (Dropbox's longpoll) is read as soon
// as a wait ends, not only at the check interval.
func TestFeedWaits(t *testing.T) {
	e := setup(t, Options{NotifyInterval: time.Hour, Settle: 10 * time.Millisecond}, func(f *remotetest.Fake) {
		f.Feed, f.Waits = true, true
	})
	ctx := context.Background()
	e.run(t)
	e.firstListing(t)
	a := e.download(t, "a.txt")
	eventually(t, "waiting", func() bool { return e.r.Waited.Load() > 0 })
	if err := e.r.Move(ctx, "a.txt", "renamed.txt", false); err != nil {
		t.Fatal(err)
	}
	eventually(t, "move read after the wait", func() bool { return e.has("renamed.txt") })
	e.settled()
	if e.idOf("renamed.txt") != a {
		t.Error("the moved file is a new node")
	}
	e.r.AddFile("later.txt", "x")
	eventually(t, "waiting again", func() bool { return e.has("later.txt") })
	if e.polls.Load() != 1 {
		t.Errorf("%d full listings, want 1", e.polls.Load())
	}
}

// A wait that fails isn't tried again in a loop: only after the feed is
// read again, at the check interval.
func TestFeedWaitFailsQuietly(t *testing.T) {
	e := setup(t, Options{NotifyInterval: 100 * time.Millisecond, Settle: time.Millisecond}, func(f *remotetest.Fake) {
		f.Feed, f.Waits = true, true
		f.Fault = func(ctx context.Context, op, p string) error {
			if op == remotetest.OpFeed && p == "wait" {
				return errors.New("longpoll refused")
			}
			return nil
		}
	})
	e.run(t)
	e.firstListing(t)
	time.Sleep(500 * time.Millisecond)
	if n := e.r.Waited.Load(); n < 1 || n > 10 {
		t.Errorf("%d waits in 0.5 s with a check interval of 0.1 s", n)
	}
	// The check interval still reads the feed.
	e.r.AddFile("new.txt", "x")
	eventually(t, "change read at the check interval", func() bool { return e.has("new.txt") })
}

// Pausing ends a wait rather than leaving it open on the remote, and
// nothing is read while paused. Resuming reads the feed and waits again.
func TestFeedWaitEndsOnPause(t *testing.T) {
	g := pause.New(false)
	e := setup(t, Options{Pause: g, NotifyInterval: time.Hour}, func(f *remotetest.Fake) {
		f.Feed, f.Waits = true, true
	})
	e.run(t)
	e.firstListing(t)
	eventually(t, "waiting", func() bool { return e.r.Waiting.Load() == 1 })
	g.Set(true)
	eventually(t, "the wait ended on pause", func() bool { return e.r.Waiting.Load() == 0 })
	e.r.AddFile("new.txt", "x")
	time.Sleep(50 * time.Millisecond)
	if e.has("new.txt") || e.r.Waiting.Load() != 0 {
		t.Fatal("read or waited while paused")
	}
	g.Set(false)
	eventually(t, "the change read on resume", func() bool { return e.has("new.txt") })
	eventually(t, "waiting again", func() bool { return e.r.Waiting.Load() == 1 })
}

// Going offline ends a wait too; coming back reads the feed and waits
// again.
func TestFeedWaitEndsOffline(t *testing.T) {
	var up atomic.Bool
	up.Store(true)
	mon := conn.New(conn.Options{
		Probe: func(context.Context) error {
			if up.Load() {
				return nil
			}
			return errors.New("down")
		},
		MinBackoff: 5 * time.Millisecond, MaxBackoff: 5 * time.Millisecond,
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go mon.Run(ctx)
	eventually(t, "online", func() bool { return mon.State() == conn.Online })
	e := setup(t, Options{Conn: mon, NotifyInterval: time.Hour}, func(f *remotetest.Fake) {
		f.Feed, f.Waits = true, true
	})
	e.run(t)
	e.firstListing(t)
	eventually(t, "waiting", func() bool { return e.r.Waiting.Load() == 1 })
	up.Store(false)
	mon.Kick()
	eventually(t, "offline", mon.Offline)
	eventually(t, "the wait ended offline", func() bool { return e.r.Waiting.Load() == 0 })
	e.r.AddFile("new.txt", "x")
	up.Store(true)
	mon.Kick()
	eventually(t, "the change read once back", func() bool { return e.has("new.txt") })
	eventually(t, "waiting again", func() bool { return e.r.Waiting.Load() == 1 })
}
