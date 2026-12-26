package watch

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PaulTrampert/fetchmount/internal/pause"
	"github.com/PaulTrampert/fetchmount/internal/remote/remotetest"
	"github.com/PaulTrampert/fetchmount/internal/store"
)

// setupETags returns a watcher of a remote with folder ETags, after its
// first full listing. The tests call its polls themselves, so each poll and
// each request is accounted for.
func setupETags(t *testing.T, mods ...func(*remotetest.Fake)) *env {
	t.Helper()
	e := setup(t, Options{FullInterval: time.Hour}, append([]func(*remotetest.Fake){func(f *remotetest.Fake) {
		f.ETags = true
		f.AddFile("p/q/r/deep.txt", "deep")
		f.AddFile("p/q2/other.txt", "o")
		f.AddFile("s/t/u.txt", "u")
	}}, mods...)...)
	e.poll(t)
	if e.w.full {
		t.Fatal("a full listing is due after one")
	}
	return e
}

// lists runs f and returns the directories listed meanwhile, sorted, each as
// often as it was listed.
func (e *env) lists(f func()) string {
	var out []string
	old := e.r.Fault
	c := make(chan string, 1000)
	e.r.SetFault(func(ctx context.Context, op, p string) error {
		if op == remotetest.OpList {
			c <- "/" + p
		}
		if old != nil {
			return old(ctx, op, p)
		}
		return nil
	})
	f()
	e.r.SetFault(old)
	close(c)
	for p := range c {
		out = append(out, p)
	}
	slices.Sort(out)
	return strings.Join(out, " ")
}

func (e *env) poll(t *testing.T) {
	t.Helper()
	if err := e.w.nextPoll(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func (e *env) wantLists(t *testing.T, want string) {
	t.Helper()
	if got := e.lists(func() { e.poll(t) }); got != want {
		t.Errorf("listed %q, want %q", got, want)
	}
}

// same fails unless the local tree is exactly the remote's.
func (e *env) same(t *testing.T) {
	t.Helper()
	got := map[string]string{}
	var walk func(id int64, p string)
	walk = func(id int64, p string) {
		kids, err := e.db.Children(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		for _, k := range kids {
			kp := path.Join(p, k.Name)
			if k.IsDir() {
				got[kp+"/"] = ""
				walk(k.ID, kp)
			} else {
				got[kp] = k.Remote.Hash
			}
		}
	}
	walk(store.RootID, "")
	want := map[string]string{}
	for _, p := range e.r.Paths() {
		want[p] = ""
		if c, ok := e.r.Content(p); ok {
			want[p] = remotetest.MD5(c)
		}
	}
	if !maps.Equal(got, want) {
		t.Errorf("local tree\n %v\nremote\n %v", got, want)
	}
}

// failList makes listings of the directories in dirs fail.
func (e *env) failList(dirs ...string) {
	e.r.SetFault(func(ctx context.Context, op, p string) error {
		if op == remotetest.OpList && slices.Contains(dirs, p) {
			return errors.New("refused")
		}
		return nil
	})
}

func (e *env) etag(t *testing.T, p string) string {
	t.Helper()
	n, err := e.db.LookupPath(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	return n.ETag
}

func TestETagPollUnchanged(t *testing.T) {
	e := setupETags(t)
	for _, d := range []string{"d", "p", "p/q", "p/q/r", "p/q2", "s", "s/t"} {
		if got := e.etag(t, d); got != e.r.ETag(d) {
			t.Errorf("%s: recorded %q, the remote has %q", d, got, e.r.ETag(d))
		}
	}
	e.wantLists(t, "/")
	e.wantLists(t, "/")
}

func TestETagPollDeepChange(t *testing.T) {
	e := setupETags(t)
	e.r.SetFile("p/q/r/deep.txt", "DEEP", time.Unix(1800000000, 0)) // same size
	e.wantLists(t, "/ /p /p/q /p/q/r")
	e.same(t)
	e.wantLists(t, "/")

	e.r.AddFile("p/new/er/x.txt", "x")
	e.r.Remove("s/t")
	e.wantLists(t, "/ /p /p/new /p/new/er /s")
	e.same(t)
	e.wantLists(t, "/")

	e.r.AddFile("top.txt", "x") // in the root itself
	e.wantLists(t, "/")
	e.same(t)
}

// The first full listing after an upgrade has IDs but no ETags to go by: it
// costs one request more than a listing of everything, and fills them in.
func TestETagFirstFullListing(t *testing.T) {
	e := setupETags(t)
	ctx := context.Background()
	forget := map[int64]string{}
	for _, d := range []string{"d", "p", "p/q", "p/q/r", "p/q2", "s", "s/t"} {
		forget[e.idOf(d)] = ""
	}
	if _, err := e.db.SetETags(ctx, forget, e.db.Relistings()); err != nil {
		t.Fatal(err)
	}
	e.w = New(e.w.o)
	e.wantLists(t, "/ / /d /p /p/q /p/q/r /p/q2 /s /s/t")
	e.wantLists(t, "/")
}

func TestETagPollFollowsMoves(t *testing.T) {
	for _, full := range []bool{false, true} {
		t.Run(fmt.Sprintf("full=%v", full), func(t *testing.T) {
			e := setupETags(t)
			ctx := context.Background()
			e.r.AddFile("p/log.1", "one")
			e.r.AddFile("p/log.2", "two")
			e.poll(t)
			want := map[string]int64{} // new path → node
			move := func(from, to string, dir bool) {
				t.Helper()
				if err := e.r.Move(ctx, from, to, dir); err != nil {
					t.Fatal(err)
				}
			}
			deep, a, b := e.download(t, "p/q/r/deep.txt"), e.download(t, "a.txt"), e.download(t, "d/b.txt")
			u, one, two := e.download(t, "s/t/u.txt"), e.download(t, "p/log.1"), e.download(t, "p/log.2")
			dir := e.idOf("p/q")

			move("p/q", "s/q", true)                 // a folder, with what is in it
			move("a.txt", "s/t/a.txt", false)        // out of the root
			move("d/b.txt", "b2.txt", false)         // into the root, renamed
			e.r.AddDir("new/deeper")                 //
			move("s/t/u.txt", "new/deeper/u", false) // into a new folder
			move("p/log.2", "p/log.3", false)        // renames that wait for each other
			move("p/log.1", "p/log.2", false)
			want["s/q/r/deep.txt"], want["s/t/a.txt"], want["b2.txt"] = deep, a, b
			want["new/deeper/u"], want["p/log.3"], want["p/log.2"], want["s/q"] = u, two, one, dir

			e.w.full = full
			got := e.lists(func() { e.poll(t) })
			if !full && got != "/ /d /new /new/deeper /p /s /s/t" {
				t.Errorf("listed %q", got)
			}
			e.same(t)
			for p, id := range want {
				if e.idOf(p) != id {
					t.Errorf("%s is a new node: its download was lost", p)
				}
				if c, ok := e.r.Content(p); ok && e.content(p) != c {
					t.Errorf("%s holds %q, want %q", p, e.content(p), c)
				}
			}
			e.wantLists(t, "/")
		})
	}
}

// A poll that stops partway, wherever that is, hides nothing: the next one
// finds the rest.
func TestETagPollFailsPartway(t *testing.T) {
	// How many requests the whole poll makes is found by running out of
	// failures.
	for fail := 1; ; fail++ {
		e := setupETags(t)
		e.r.SetFile("p/q/r/deep.txt", "changed", time.Unix(1800000000, 0))
		e.r.AddFile("p/new/x.txt", "x")
		e.r.AddFile("s/t/v.txt", "v")
		e.r.Remove("d/b.txt")
		ctx, cancel := context.WithCancel(context.Background())
		var n atomic.Int32
		e.r.SetFault(func(_ context.Context, op, p string) error {
			if op == remotetest.OpList && int(n.Add(1)) >= fail {
				cancel() // as when the daemon stops
				return errors.New("cut off")
			}
			return nil
		})
		err := e.w.nextPoll(ctx)
		cancel()
		e.r.SetFault(nil)
		if err == nil {
			if fail < 5 {
				t.Fatalf("the poll made only %d requests", fail-1)
			}
			break
		}
		e.poll(t)
		e.same(t)
		if t.Failed() {
			t.Fatalf("after a poll cut off at request %d", fail)
		}
		e.wantLists(t, "/")
	}
}

// The same when the database refuses what was listed partway (a stop
// between two folders being applied), and in a full listing.
func TestETagApplyFailsPartway(t *testing.T) {
	for _, full := range []bool{false, true} {
		for fail := 1; ; fail++ {
			e := setupETags(t)
			e.r.SetFile("p/q/r/deep.txt", "changed", time.Unix(1800000000, 0))
			e.r.AddFile("p/q2/x.txt", "x")
			e.r.AddFile("s/t/v.txt", "v")
			f := &failingApplier{Applier: e.w.o.Nodes, at: int32(fail)}
			e.w.o.Nodes, e.w.full = f, full
			err := e.w.nextPoll(context.Background())
			e.w.o.Nodes, e.w.full = f.Applier, false
			if err == nil {
				if fail < 6 {
					t.Fatalf("only %d folders applied", fail-1)
				}
				break
			}
			e.poll(t)
			e.same(t)
			if t.Failed() {
				t.Fatalf("full=%v, after failing to apply folder %d", full, fail)
			}
		}
	}
}

// A full listing that stops partway leaves the folders it didn't reach with
// the ETags recorded before. Those above them must notice that these are out
// of date.
func TestETagFullListingFailsPartway(t *testing.T) {
	for fail := 2; ; fail++ {
		e := setupETags(t)
		e.w.o.Workers = 1 // so that some folders are never reached
		f := &failingApplier{Applier: e.w.o.Nodes, at: int32(fail), first: func() {
			// After the ETag poll that comes first, which finds nothing.
			e.r.AddFile("p/q/r/new.txt", "n")
			e.r.AddFile("s/t/new.txt", "n")
		}}
		e.w.o.Nodes, e.w.full = f, true
		err := e.w.nextPoll(context.Background())
		e.w.o.Nodes, e.w.full = f.Applier, false
		if err == nil {
			if fail < 9 { // the root twice, and 7 folders
				t.Fatalf("only %d folders applied", fail-1)
			}
			return
		}
		e.poll(t)
		e.same(t)
		if t.Failed() {
			t.Fatalf("after failing to apply folder %d", fail)
		}
		e.wantLists(t, "/")
	}
}

type failingApplier struct {
	Applier
	first func() // called once the first is applied, if set
	n     atomic.Int32
	at    int32
}

func (f *failingApplier) ApplyRemote(ctx context.Context, dir int64, es []store.Entry, gen uint64, p time.Duration) (bool, error) {
	n := f.n.Add(1)
	if n >= f.at {
		return false, errors.New("disk full")
	}
	if n == 1 && f.first != nil {
		defer f.first()
	}
	return f.Applier.ApplyRemote(ctx, dir, es, gen, p)
}

// A folder that can't be listed is tried again at every poll, without
// holding up the rest, and the folders above it keep no ETag meanwhile.
func TestETagUnlistableFolder(t *testing.T) {
	for _, full := range []bool{false, true} {
		t.Run(fmt.Sprintf("full=%v", full), func(t *testing.T) {
			e := setupETags(t)
			e.r.AddFile("p/q/r/new.txt", "n")
			e.r.AddFile("p/q2/new.txt", "n")
			e.r.Remove("s/t/u.txt")
			e.failList("p/q/r")
			e.w.full = full
			e.poll(t)
			if !e.has("p/q2/new.txt") || e.has("p/q/r/new.txt") || !e.has("p/q/r/deep.txt") {
				t.Error("the rest wasn't applied, or the folder's contents weren't kept")
			}
			e.w.full = false
			e.poll(t)
			e.wantLists(t, "/ /p /p/q /p/q/r")
			if e.has("s/t/u.txt") {
				t.Error("a delete still waits for the folder that can't be listed")
			}
			e.r.SetFault(nil)
			e.wantLists(t, "/ /p /p/q /p/q/r")
			e.same(t)
			e.wantLists(t, "/")
		})
	}
}

// An item moved into a folder that can't be listed just now is kept until
// that folder is listed, so it keeps its content.
func TestETagMoveIntoUnlistableFolder(t *testing.T) {
	e := setupETags(t)
	b := e.download(t, "d/b.txt")
	if err := e.r.Move(context.Background(), "d/b.txt", "s/t/b.txt", false); err != nil {
		t.Fatal(err)
	}
	e.failList("s/t")
	e.poll(t)
	e.r.SetFault(nil)
	e.poll(t)
	e.same(t)
	if e.idOf("s/t/b.txt") != b || e.content("s/t/b.txt") != "b" {
		t.Error("the download was lost")
	}
}

// What ApplyRemote leaves out for local work keeps the folders above
// without an ETag, though nothing more changes on the remote.
func TestETagEntriesLeftOut(t *testing.T) {
	ctx := context.Background()
	for _, full := range []bool{false, true} {
		t.Run(fmt.Sprintf("full=%v", full), func(t *testing.T) {
			e := setupETags(t)
			// The outbox still has something to do at a path that changed.
			if err := e.db.Update(ctx, func(tx *store.Tx) error {
				return tx.Enqueue(store.Op{Kind: store.OpDelete, Path: "p/q/r/new.txt"})
			}); err != nil {
				t.Fatal(err)
			}
			ops, err := e.db.Outbox(ctx)
			if err != nil || len(ops) != 1 {
				t.Fatalf("%v, %v", ops, err)
			}
			e.r.AddFile("p/q/r/new.txt", "n")
			e.w.full = full
			e.poll(t)
			if e.has("p/q/r/new.txt") {
				t.Fatal("applied over a queued change")
			}
			for _, d := range []string{"p", "p/q", "p/q/r"} {
				if e.etag(t, d) != "" {
					t.Errorf("%s has an ETag recorded", d)
				}
			}
			if e.etag(t, "p/q2") == "" {
				t.Error("a folder next to it lost its ETag")
			}
			// Dropped, not done: the remote doesn't change.
			if err := e.db.FinishOp(ctx, ops[0].ID); err != nil {
				t.Fatal(err)
			}
			e.w.full = false
			e.wantLists(t, "/ /p /p/q /p/q/r")
			e.same(t)
			e.wantLists(t, "/")
		})
	}
}

// A downloaded file whose new version hasn't been downloaded is asked for
// again at the next poll, as with full listings.
func TestETagAsksForNewVersionAgain(t *testing.T) {
	e := setupETags(t)
	id := e.download(t, "p/q/r/deep.txt")
	e.r.SetFile("p/q/r/deep.txt", "newer", time.Unix(1800000000, 0))
	e.poll(t)
	e.poll(t)
	if n := e.stale.Load(); n != 2 {
		t.Fatalf("asked for the new version %d times in two polls, want 2", n)
	}
	n, _ := e.db.Get(context.Background(), id)
	if err := e.db.MarkHydrated(context.Background(), id, n.Remote); err != nil {
		t.Fatal(err)
	}
	e.poll(t)
	e.wantLists(t, "/")
}

// A change made at any point of a poll is found by that poll or the next.
func TestETagChangeDuringPoll(t *testing.T) {
	for _, full := range []bool{false, true} {
		for _, when := range []string{"", "p", "p/q", "p/q/r"} {
			for _, after := range []bool{false, true} {
				t.Run(fmt.Sprintf("full=%v,after=%v,%q", full, after, when), func(t *testing.T) {
					e := setupETags(t)
					e.r.AddFile("p/q/r/first.txt", "1")
					e.w.full = full
					var done atomic.Bool
					change := func() {
						if done.CompareAndSwap(false, true) {
							e.r.AddFile("p/q/r/second.txt", "2")
							e.r.AddFile("p/q/r/deep.txt", "changed")
						}
					}
					if after {
						e.w.o.R = afterList{e.r, func(p string) {
							if p == when {
								change()
							}
						}}
					} else {
						e.r.SetFault(func(ctx context.Context, op, p string) error {
							if op == remotetest.OpList && p == when {
								change()
							}
							return nil
						})
					}
					e.poll(t)
					e.w.full = false
					e.poll(t)
					e.same(t)
					e.wantLists(t, "/")
				})
			}
		}
	}
}

// afterList calls f when a listing has been taken, before its result is used.
type afterList struct {
	*remotetest.Fake
	f func(p string)
}

func (a afterList) List(ctx context.Context, p string) ([]store.Entry, error) {
	es, err := a.Fake.List(ctx, p)
	a.f(p)
	return es, err
}

// One of our own changes finishing during a poll makes it list folders
// again, after the ones below them: the ETags read then are newer than what
// was listed below, and must not be recorded for it.
func TestETagStaleListing(t *testing.T) {
	e := setupETags(t)
	e.r.AddFile("p/q/r/first.txt", "1")
	var done atomic.Bool
	e.w.o.R = afterList{e.r, func(p string) {
		if p == "p/q/r" && done.CompareAndSwap(false, true) {
			e.r.AddFile("p/q/r/second.txt", "2")
			if err := e.nodes.OpDone(context.Background(), &store.Op{}); err != nil {
				t.Error(err)
			}
		}
	}}
	e.poll(t)
	e.poll(t)
	e.same(t)
	e.wantLists(t, "/")
}

// The same, when only the folders above were listed before the op finished:
// they are listed again, and those below aren't.
func TestETagStaleParentListing(t *testing.T) {
	e := setupETags(t)
	e.r.AddFile("p/q/r/first.txt", "1")
	var opDone, done atomic.Bool
	e.w.o.R = afterList{e.r, func(p string) {
		if p == "" && opDone.CompareAndSwap(false, true) {
			if err := e.nodes.OpDone(context.Background(), &store.Op{}); err != nil {
				t.Error(err)
			}
		}
		if p == "p/q/r" && done.CompareAndSwap(false, true) {
			e.r.AddFile("p/q/r/second.txt", "2")
		}
	}}
	if got := e.lists(func() { e.poll(t) }); got != "/ / /p /p/q /p/q/r" {
		t.Fatalf("listed %q", got) // not what this is to test
	}
	e.poll(t)
	e.same(t)
	e.wantLists(t, "/")
}

func TestETagExternalStorage(t *testing.T) {
	e := setupETags(t, func(f *remotetest.Fake) {
		f.SetExternal("p/ext")
		f.AddFile("p/ext/sub/x.txt", "x")
	})
	e.wantLists(t, "/ /p/ext /p/ext/sub") // not p, which is unchanged
	e.r.AddFile("p/ext/sub/new.txt", "n")
	e.r.Remove("p/ext/sub/x.txt")
	e.poll(t)
	e.same(t)
	if e.etag(t, "p") == "" || e.etag(t, "p/ext") != "" {
		t.Error("p has no ETag, or the external folder has one")
	}

	// It being unavailable holds up nothing.
	e.failList("p/ext")
	e.r.AddFile("s/new.txt", "n")
	e.poll(t)
	e.r.SetFault(nil)
	if !e.has("s/new.txt") || !e.has("p/ext/sub/new.txt") {
		t.Error("a poll without the external storage")
	}
	e.r.AddFile("p/ext/back.txt", "b")
	e.poll(t)
	e.same(t)

	// A folder above it moves, which changes no ETag below.
	if err := e.r.Move(context.Background(), "p", "s/p", true); err != nil {
		t.Fatal(err)
	}
	e.r.SetExternal("s/p/ext")
	e.r.AddFile("s/p/ext/sub/moved.txt", "m")
	e.poll(t)
	e.same(t)

	// The mount goes away, without a new ETag above it.
	e.r.Remove("s/p/ext")
	e.poll(t)
	e.same(t)
}

// An item shared twice is listed in two places with one ID. It stays in
// both, and costs no more than a listing of each.
func TestETagSameIDTwice(t *testing.T) {
	e := setupETags(t)
	b := e.download(t, "d/b.txt")
	e.r.AddFile("s/t/again.txt", "b")
	id := e.r.ID("d/b.txt")
	e.w.o.R = sharedTwice{e.r, id}
	e.poll(t)
	e.poll(t)
	if e.idOf("d/b.txt") != b || !e.has("s/t/again.txt") {
		t.Error("the item was moved")
	}
	e.wantLists(t, "/")
}

type sharedTwice struct {
	*remotetest.Fake
	id string
}

func (s sharedTwice) List(ctx context.Context, p string) ([]store.Entry, error) {
	es, err := s.Fake.List(ctx, p)
	for i := range es {
		if es[i].Name == "again.txt" {
			es[i].RemoteID = s.id
		}
	}
	return es, err
}

// A folder replaced by another of the same name.
func TestETagFolderReplaced(t *testing.T) {
	e := setupETags(t)
	e.r.Remove("p/q")
	e.r.AddFile("p/q/r/deep.txt", "another")
	e.poll(t)
	e.poll(t)
	e.same(t)
	e.wantLists(t, "/")
}

// Two folders trade names.
func TestETagFoldersSwapped(t *testing.T) {
	e := setupETags(t)
	ctx := context.Background()
	for _, m := range [][2]string{{"p/q", "tmp"}, {"p/q2", "p/q"}, {"tmp", "p/q2"}} {
		if err := e.r.Move(ctx, m[0], m[1], true); err != nil {
			t.Fatal(err)
		}
	}
	for range 3 {
		e.poll(t)
	}
	e.same(t)
	e.wantLists(t, "/")
}

// A relist that was asked for and lost is made up for by a full listing,
// since no ETag tells of it.
func TestETagLostRelist(t *testing.T) {
	e := setupETags(t)
	n := e.r.Calls(remotetest.OpList, "s/t")
	for range cap(e.w.relist) + 1 {
		e.w.Relist("p")
	}
	e.poll(t)
	if e.w.lost.Load() || e.r.Calls(remotetest.OpList, "s/t") != n+1 {
		t.Error("no full listing after a lost relist")
	}

	// While paused, it can't be made.
	g := pause.New(false)
	e.w.o.Pause = g
	for len(e.w.relist) > 0 {
		<-e.w.relist
	}
	e.w.o.Settle = 50 * time.Millisecond
	e.run(t)
	polls := e.polls.Load() // Run starts with none: e.w has listed everything
	eventually(t, "running", func() bool { return e.polls.Load() > polls })
	n = e.r.Calls(remotetest.OpList, "s/t")
	e.w.Relist("p")
	eventually(t, "the relist taken", func() bool { return len(e.w.relist) == 0 })
	g.Set(true)
	time.Sleep(100 * time.Millisecond)
	g.Set(false)
	eventually(t, "a full listing", func() bool { return e.r.Calls(remotetest.OpList, "s/t") > n })
}

// The walker's listing of a new folder can be older than the poll's, and
// recorded after it.
func TestETagWalkerRace(t *testing.T) {
	e := setupETags(t)
	ctx := context.Background()
	e.r.AddFile("p/new/x.txt", "x")
	old, err := e.r.List(ctx, "p/new")
	if err != nil {
		t.Fatal(err)
	}
	e.r.Remove("p/new/x.txt")
	e.poll(t)
	if err := e.db.ApplyListing(ctx, e.idOf("p/new"), old); err != nil {
		t.Fatal(err)
	}
	if !e.has("p/new/x.txt") {
		t.Fatal("the old listing wasn't recorded")
	}
	e.poll(t)
	e.same(t)

	// The same, during the poll.
	id := e.idOf("p/new")
	e.r.AddFile("p/new/y.txt", "y")
	var done atomic.Bool
	e.w.o.R = afterList{e.r, func(p string) {
		if p == "p/new" && done.CompareAndSwap(false, true) {
			if err := e.db.ApplyListing(ctx, id, old); err != nil {
				t.Error(err)
			}
		}
	}}
	e.poll(t)
	if e.etag(t, "p/new") != "" {
		t.Error("an ETag was recorded although the listings overlapped")
	}
	e.poll(t)
	e.same(t)
}

func TestETagSchedule(t *testing.T) {
	e := setup(t, Options{PollInterval: 10 * time.Millisecond, FullInterval: 300 * time.Millisecond}, func(f *remotetest.Fake) { f.ETags = true })
	e.run(t)
	e.firstListing(t)
	d := e.r.Calls(remotetest.OpList, "d")
	eventually(t, "polls that list only the root", func() bool {
		return e.r.Calls(remotetest.OpList, "") > 6
	})
	if n := e.r.Calls(remotetest.OpList, "d"); n != d {
		t.Errorf("d listed %d more times", n-d)
	}
	e.r.AddFile("d/new.txt", "n")
	eventually(t, "a change", func() bool { return e.has("d/new.txt") })
	d = e.r.Calls(remotetest.OpList, "d")
	eventually(t, "a full listing every FullInterval", func() bool { return e.r.Calls(remotetest.OpList, "d") > d+1 })
}

// A poll leaves the recorded ETags in the database file, where a restart
// finds them: moves made while the daemon was down are followed.
func TestETagMoveWhileDown(t *testing.T) {
	e := setupETags(t)
	b := e.download(t, "d/b.txt")
	if err := e.r.Move(context.Background(), "d/b.txt", "s/t/b.txt", false); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(filepath.Join(filepath.Dir(e.root), "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	o := e.w.o
	o.DB = db
	e.w = New(o)
	e.poll(t) // a full one, at start-up
	e.same(t)
	if e.idOf("s/t/b.txt") != b || e.content("s/t/b.txt") != "b" {
		t.Error("the download was lost")
	}
}

// lockVault adds p/vault, which is refused to every program until list is
// set, to a remote with folder ETags.
func lockVault(list *atomic.Bool) func(*remotetest.Fake) {
	return func(f *remotetest.Fake) {
		f.LockedErr = errors.New("opens only online")
		f.AddFile("p/vault/secret.txt", "s")
		f.SetFault(vaultFault(f, list))
	}
}

func vaultFault(f *remotetest.Fake, list *atomic.Bool) func(context.Context, string, string) error {
	return func(_ context.Context, op, p string) error {
		if op == remotetest.OpList && path.Base(p) == "vault" && !list.Load() {
			return f.LockedErr
		}
		return nil
	}
}

// A locked folder (#158) is never listed again, and neither hides changes
// nor keeps the folders above it from having ETags.
func TestETagLockedFolder(t *testing.T) {
	ctx := context.Background()
	var list atomic.Bool
	e := setup(t, Options{FullInterval: time.Hour}, func(f *remotetest.Fake) { f.ETags = true }, lockVault(&list))
	e.nodes.LockedBy = e.r.Locked
	isLocked := func(p string) bool {
		n, err := e.db.LookupPath(ctx, p+".glink")
		return err == nil && n.Locked && !e.has(p)
	}
	recorded := func(what string) {
		t.Helper()
		if got := e.etag(t, "p"); got == "" || got != e.r.ETag("p") {
			t.Errorf("%s: p has ETag %q, the remote %q", what, got, e.r.ETag("p"))
		}
	}
	e.poll(t)
	if !isLocked("p/vault") {
		t.Fatal("not locked by the first listing")
	}
	e.poll(t) // the listing that found it locked doesn't count for p
	recorded("after the first listing")
	e.wantLists(t, "/")

	// Something in it changes: that shows above it, and is no use here.
	e.r.AddFile("p/vault/more.txt", "m")
	e.wantLists(t, "/ /p")
	recorded("after a change in it")
	e.wantLists(t, "/")

	// Changes next to it are found.
	e.r.AddFile("p/new/x.txt", "x")
	e.wantLists(t, "/ /p /p/new")
	if !e.has("p/new/x.txt") || !isLocked("p/vault") {
		t.Error("a change next to it")
	}
	recorded("after a change next to it")

	// So is a file next to it left out, which the folder must not cover up.
	if err := e.db.Update(ctx, func(tx *store.Tx) error {
		return tx.Enqueue(store.Op{Kind: store.OpDelete, Path: "p/late.txt"})
	}); err != nil {
		t.Fatal(err)
	}
	e.r.AddFile("p/late.txt", "l")
	e.poll(t)
	if e.etag(t, "p") != "" {
		t.Error("p's ETag was recorded with an entry left out")
	}
	ops, _ := e.db.Outbox(ctx)
	if err := e.db.FinishOp(ctx, ops[0].ID); err != nil {
		t.Fatal(err)
	}
	e.poll(t)
	if !e.has("p/late.txt") {
		t.Error("the entry left out is still missing")
	}

	// Renamed and moved, it is found to be locked again.
	for _, to := range []string{"p/other/vault", "s/vault"} {
		e.r.AddDir(path.Dir(to))
		from, _ := e.r.PathOf(e.vaultID(t))
		if err := e.r.Move(ctx, from, to, true); err != nil {
			t.Fatal(err)
		}
		e.poll(t)
		if !isLocked(to) || e.has(from+".glink") {
			t.Errorf("not followed to %s", to)
		}
		e.poll(t)
		e.wantLists(t, "/")
	}

	// A full listing that isn't asked for leaves it alone.
	n := e.r.Calls(remotetest.OpList, "s/vault")
	e.w.full = true
	e.poll(t)
	if got := e.r.Calls(remotetest.OpList, "s/vault"); got != n {
		t.Error("listed by a full listing")
	}

	// One the user asks for tries it. It lists now, but the rest fails: the
	// folder isn't forgotten, although no ETag is new.
	list.Store(true)
	fault := vaultFault(e.r, &list)
	var once atomic.Bool
	e.r.SetFault(func(ctx context.Context, op, p string) error {
		if op == remotetest.OpList && p == "" && once.CompareAndSwap(false, true) {
			return errors.New("cut off")
		}
		return fault(ctx, op, p)
	})
	if err := e.w.poll(ctx, true); err == nil {
		t.Fatal("the listing didn't fail")
	}
	e.poll(t)
	e.same(t)
	e.wantLists(t, "/")

	// Removed.
	e.r.Remove("s/vault")
	e.poll(t)
	e.same(t)
}

func (e *env) vaultID(t *testing.T) string {
	t.Helper()
	ls, err := e.db.Locked(context.Background())
	if err != nil || len(ls) != 1 {
		t.Fatalf("locked folders %v, %v", ls, err)
	}
	return ls[0].RemoteID
}

// A folder that is known, was never listed, and turns out to be locked in an
// ETag poll becomes a link then, not at the next full listing.
func TestETagPollLocksFolder(t *testing.T) {
	var list atomic.Bool
	e := setup(t, Options{FullInterval: time.Hour}, func(f *remotetest.Fake) { f.ETags = true }, lockVault(&list))
	e.poll(t) // LockedBy isn't set: just refused
	if !e.has("p/vault") {
		t.Fatal("locked already")
	}
	e.nodes.LockedBy = e.r.Locked
	e.poll(t)
	if e.has("p/vault") || !e.has("p/vault.glink") {
		t.Error("not locked")
	}
	e.wantLists(t, "/")
}
