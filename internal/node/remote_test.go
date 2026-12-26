package node

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/PaulTrampert/fetchmount/internal/backing"
	"github.com/PaulTrampert/fetchmount/internal/remote"
	"github.com/PaulTrampert/fetchmount/internal/store"
)

// rsetup is wsetup, recording changes and stale notifications.
func rsetup(t *testing.T) (*env, *[]Change, *[]int64) {
	t.Helper()
	e := wsetup(t)
	var changes []Change
	var stale []int64
	e.m.OnChange = func(c Change) { changes = append(changes, c) }
	e.m.OnStale = func(id int64) { stale = append(stale, id) }
	return e, &changes, &stale
}

// apply applies a listing of dir p under the current generation, and
// returns whether all of it could be.
func (e *env) apply(t *testing.T, p string, entries ...store.Entry) bool {
	t.Helper()
	id := store.RootID
	if p != "" {
		id = e.id(t, p)
	}
	complete, err := e.m.ApplyRemote(context.Background(), id, entries, e.m.Gen(), time.Second)
	if err != nil {
		t.Fatalf("ApplyRemote(%s): %v", p, err)
	}
	return complete
}

func file(name string, size int64, m time.Time) store.Entry {
	return store.Entry{Name: name, Kind: store.KindFile, Size: size, MTime: m}
}

func dir(name string) store.Entry { return store.Entry{Name: name, Kind: store.KindDir, MTime: mt} }

func (e *env) exists(t *testing.T, p string) bool {
	t.Helper()
	cur := store.RootID
	for _, name := range strings.Split(p, "/") {
		n, err := e.db.Lookup(context.Background(), cur, name)
		if errors.Is(err, store.ErrNotFound) {
			return false
		}
		if err != nil {
			t.Fatal(err)
		}
		cur = n.ID
	}
	return true
}

func (e *env) trash(t *testing.T) []string {
	t.Helper()
	ents, err := os.ReadDir(filepath.Join(e.root, backing.TrashDir))
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, x := range ents {
		_, name, _ := strings.Cut(x.Name(), "-")
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

func paths(cs []Change) string {
	var s []string
	for _, c := range cs {
		x := c.Path
		if c.Gone {
			x = "-" + x
		}
		s = append(s, x)
	}
	return strings.Join(s, " ")
}

func TestApplyRemoteNewEntries(t *testing.T) {
	e, changes, _ := rsetup(t)
	e.apply(t, "", file("a.txt", 5, mt), dir("d"), file("new.txt", 7, mt), dir("newdir"))
	if !e.isStub("new.txt") || e.node(t, "new.txt").Size != 7 {
		t.Error("new remote file is not a stub")
	}
	if st, err := e.back.Stat("newdir"); err != nil || !backing.IsDir(st) {
		t.Error("new remote directory not created locally")
	}
	if e.node(t, "newdir").Listed {
		t.Error("new directory marked listed before it was listed")
	}
	if root, _ := e.db.Get(context.Background(), store.RootID); !root.Listed {
		t.Error("applied directory not marked listed")
	}
	if got := paths(*changes); got != "new.txt newdir" {
		t.Errorf("changes %q", got)
	}
}

func TestApplyRemoteChangedStub(t *testing.T) {
	e, changes, stale := rsetup(t)
	later := mt.Add(time.Hour)
	e.apply(t, "", store.Entry{Name: "a.txt", Kind: store.KindFile, Size: 9, MTime: later, Hash: "md5:new"}, dir("d"))
	n := e.node(t, "a.txt")
	if n.State != store.StateStub || n.Size != 9 || !n.MTime.Equal(later) || n.Remote.Hash != "md5:new" {
		t.Errorf("stub not updated: %+v", n)
	}
	if !e.isStub("a.txt") || len(*stale) != 0 {
		t.Error("a stub must never be downloaded because it changed")
	}
	if got := paths(*changes); got != "a.txt" {
		t.Errorf("changes %q", got)
	}
	// The same listing again changes nothing.
	*changes = nil
	e.apply(t, "", store.Entry{Name: "a.txt", Kind: store.KindFile, Size: 9, MTime: later, Hash: "md5:new"}, dir("d"))
	if len(*changes) != 0 {
		t.Errorf("unchanged listing reported %q", paths(*changes))
	}
}

func TestApplyRemoteChangedDownloadedFile(t *testing.T) {
	e, _, stale := rsetup(t)
	e.hydrate(t, "a.txt", "hello")
	id := e.id(t, "a.txt")
	// Same version, within the mtime precision: nothing to do.
	e.apply(t, "", file("a.txt", 5, mt.Add(300*time.Millisecond)), dir("d"))
	if len(*stale) != 0 {
		t.Fatalf("unchanged file marked stale")
	}
	later := mt.Add(time.Hour)
	e.apply(t, "", file("a.txt", 6, later), dir("d"))
	n := e.node(t, "a.txt")
	if len(*stale) != 1 || (*stale)[0] != id {
		t.Errorf("stale = %v", *stale)
	}
	// Old content stays (and stays readable offline) until the new arrives.
	if n.State != store.StateClean || n.Size != 5 || e.read("a.txt") != "hello" || n.Base.Size != 5 {
		t.Errorf("content replaced early: %+v %q", n, e.read("a.txt"))
	}
	if n.Remote.Size != 6 || !n.Remote.MTime.Equal(later) {
		t.Errorf("remote version not recorded: %+v", n.Remote)
	}
	// Still stale at the next poll, until refreshed.
	e.apply(t, "", file("a.txt", 6, later), dir("d"))
	if len(*stale) != 2 {
		t.Errorf("stale file not reported again: %v", *stale)
	}
}

// A profile listed before its service's listings had item IDs gets them at
// the next listing, and nothing else happens to its files.
func TestApplyRemoteFillsInIDs(t *testing.T) {
	e, changes, stale := rsetup(t)
	hashed := func(name string, size int64) store.Entry {
		f := file(name, size, mt)
		f.Hash = "sha1:" + name
		return f
	}
	old := []store.Entry{hashed("stub.txt", 5), hashed("kept.txt", 4), dir("d")}
	e.apply(t, "", old...)
	e.hydrate(t, "kept.txt", "kept")
	before := map[string]store.Node{}
	for _, x := range old {
		if n := e.node(t, x.Name); n.RemoteID != "" {
			t.Fatalf("%s has an ID already", x.Name)
		} else {
			before[x.Name] = *n
		}
	}
	*changes, *stale = nil, nil

	now := slices.Clone(old)
	for i := range now {
		now[i].RemoteID = "id-" + now[i].Name
	}
	e.apply(t, "", now...)
	if len(*changes) != 0 || len(*stale) != 0 {
		t.Errorf("changes %q, stale %v", paths(*changes), *stale)
	}
	for name, want := range before {
		got := *e.node(t, name)
		if got.RemoteID != "id-"+name {
			t.Errorf("%s: ID %q", name, got.RemoteID)
		}
		got.RemoteID = ""
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s changed:\n got %+v\nwant %+v", name, got, want)
		}
	}
	if e.read("kept.txt") != "kept" {
		t.Error("content lost")
	}
}

func TestApplyRemoteDeletes(t *testing.T) {
	e, changes, _ := rsetup(t)
	ctx := context.Background()
	e.hydrate(t, "d/b.txt", "bee")
	e.m.Materialize(ctx, e.id(t, "d/e"))
	e.db.ApplyListing(ctx, e.id(t, "d/e"), []store.Entry{file("deep.txt", 4, mt)})
	e.m.Materialize(ctx, e.id(t, "d/e"))
	e.hydrate(t, "d/e/deep.txt", "deep")

	if got := paths(*changes); got != "d/b.txt d/e/deep.txt" {
		t.Errorf("downloads reported as %q", got)
	}
	*changes = nil
	// d/b.txt (downloaded) and d/e (a directory with downloaded content) are
	// gone from the remote; so is a.txt (a stub).
	e.apply(t, "d")
	e.apply(t, "", dir("d"))
	for _, p := range []string{"a.txt", "d/b.txt", "d/e"} {
		if e.exists(t, p) {
			t.Errorf("%s still in the DB", p)
		}
		if _, err := e.back.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s still in the local directory", p)
		}
	}
	if got := strings.Join(e.trash(t), " "); got != "b.txt e" {
		t.Errorf("trash = %q", got)
	}
	if b, _ := os.ReadDir(filepath.Join(e.root, backing.TrashDir)); len(b) == 2 {
		if c, err := os.ReadFile(filepath.Join(e.root, backing.TrashDir, b[1].Name(), "deep.txt")); err != nil || string(c) != "deep" {
			t.Errorf("trashed directory content %q, %v", c, err)
		}
	}
	if got := paths(*changes); got != "-d/b.txt -d/e -a.txt" {
		t.Errorf("changes %q", got)
	}
}

func TestApplyRemoteKeepsLocalWork(t *testing.T) {
	e, _, _ := rsetup(t)
	ctx := context.Background()
	d := e.id(t, "d")
	e.hydrate(t, "a.txt", "hello")
	e.hydrate(t, "d/b.txt", "bee")
	// a.txt has local changes (and an upload queued); d/b.txt is open for
	// writing; new.txt was made here; .x.swp is local-only.
	e.create(t, store.RootID, "new.txt", "mine")
	e.create(t, store.RootID, ".x.swp", "swap")
	e.m.MarkDirty(ctx, e.id(t, "a.txt"))
	e.m.Written(ctx, e.id(t, "a.txt"), 0)
	e.m.OpenWriter(e.id(t, "d/b.txt"))
	e.clearOps(t) // the remote side of this is the outbox's business

	e.apply(t, "", dir("d"))
	e.apply(t, "d", dir("e"))
	for _, p := range []string{"a.txt", "new.txt", ".x.swp", "d/b.txt"} {
		if !e.exists(t, p) {
			t.Errorf("%s was deleted", p)
		}
	}
	if e.read("a.txt") != "hello" || e.read("d/b.txt") != "bee" {
		t.Error("content lost")
	}
	// A directory holding local work isn't deleted either.
	e.apply(t, "")
	if !e.exists(t, "d/b.txt") {
		t.Error("directory with a file open for writing was deleted")
	}
	e.m.CloseWriter(ctx, e.id(t, "d/b.txt"), false)
	e.create(t, d, "mine.txt", "x")
	e.clearOps(t)
	e.apply(t, "")
	if !e.exists(t, "d/mine.txt") {
		t.Error("directory with a never-uploaded file was deleted")
	}
}

func TestApplyRemoteSkipsPathsWithQueuedOps(t *testing.T) {
	e, _, _ := rsetup(t)
	ctx := context.Background()
	// A rename not yet sent: the remote still shows the old name.
	if err := e.m.Rename(ctx, store.RootID, "a.txt", e.id(t, "d"), "moved.txt", false); err != nil {
		t.Fatal(err)
	}
	e.apply(t, "", file("a.txt", 5, mt), dir("d"))
	e.apply(t, "d", file("b.txt", 3, mt), dir("e"))
	if e.exists(t, "a.txt") {
		t.Error("the old name came back as a new stub")
	}
	if !e.exists(t, "d/moved.txt") {
		t.Error("the new name was deleted")
	}
}

func TestApplyRemoteStaleGeneration(t *testing.T) {
	e, _, _ := rsetup(t)
	ctx := context.Background()
	gen := e.m.Gen()
	id := e.create(t, store.RootID, "new.txt", "x")
	// The upload finishes after the listing was taken (without new.txt).
	op, _ := e.db.NextOp(ctx)
	if err := e.m.UploadDone(ctx, op, 1, store.Version{Size: 1, MTime: mt}); err != nil {
		t.Fatal(err)
	}
	_, err := e.m.ApplyRemote(ctx, store.RootID, []store.Entry{file("a.txt", 5, mt), dir("d")}, gen, time.Second)
	if !errors.Is(err, ErrStale) {
		t.Fatalf("err = %v", err)
	}
	if n, err := e.db.Get(ctx, id); err != nil || !n.OnRemote {
		t.Errorf("uploaded file lost to a stale listing: %+v, %v", n, err)
	}
	for _, op := range []func() error{
		func() error { return e.m.MkdirDone(ctx, &store.Op{}) },
		func() error { return e.m.OpDone(ctx, &store.Op{}) },
	} {
		g := e.m.Gen()
		op()
		if e.m.Gen() == g {
			t.Error("outbox completion didn't bump the generation")
		}
	}
}

func TestApplyRemoteKindChange(t *testing.T) {
	e, _, _ := rsetup(t)
	e.hydrate(t, "a.txt", "hello")
	e.apply(t, "", dir("a.txt"), dir("d"))
	n := e.node(t, "a.txt")
	if !n.IsDir() {
		t.Fatalf("a.txt is still a %s", n.Kind)
	}
	if st, err := e.back.Stat("a.txt"); err != nil || !backing.IsDir(st) {
		t.Error("local entry not replaced by a directory")
	}
	if got := e.trash(t); len(got) != 1 || got[0] != "a.txt" {
		t.Errorf("old content not trashed: %v", got)
	}
}

// Status changes are reported once per transition: downloaded, changed,
// uploaded.
func TestStatusChanges(t *testing.T) {
	e, changes, _ := rsetup(t)
	ctx := context.Background()
	e.hydrate(t, "a.txt", "hello")
	id := e.id(t, "a.txt")
	e.m.MarkDirty(ctx, id)
	e.m.MarkDirty(ctx, id) // already dirty: no change
	e.m.Written(ctx, id, 0)
	op, _ := e.db.NextOp(ctx)
	e.m.UploadDone(ctx, op, e.node(t, "a.txt").LocalSeq, store.Version{Size: 5, MTime: mt})
	if got := paths(*changes); got != "a.txt a.txt a.txt" {
		t.Errorf("changes %q", got)
	}
}

// On a remote that can't hold empty directories (S3 and the like), a
// directory with no files below it is never listed; that doesn't mean it
// was deleted. One with files on the remote was.
func TestApplyRemoteNoEmptyDirs(t *testing.T) {
	e, _, _ := rsetup(t)
	e.m.Traits = func() remote.Traits { return remote.Traits{NoEmptyDirs: true} }
	e.m.Materialize(context.Background(), e.id(t, "d"))
	e.apply(t, "d", file("b.txt", 3, mt)) // d/e isn't listed
	if !e.exists(t, "d/e") {
		t.Error("the empty directory d/e was removed")
	}
	e.apply(t, "", file("a.txt", 5, mt)) // d, with d/b.txt, is gone
	if e.exists(t, "d") {
		t.Error("d, whose files are gone from the remote, is still there")
	}
}

// ApplyRemote says when part of a listing wasn't applied: polling by folder
// ETag must then come back to the folder (#162).
func TestApplyRemoteReportsWhatItLeavesOut(t *testing.T) {
	ctx := context.Background()
	later := mt.Add(time.Hour)
	update := func(t *testing.T, e *env, f func(tx *store.Tx) error) {
		t.Helper()
		if err := e.db.Update(ctx, f); err != nil {
			t.Fatal(err)
		}
	}
	dirty := func(t *testing.T, e *env, p string) {
		e.hydrate(t, p, "hello")
		if err := e.m.MarkDirty(ctx, e.id(t, p)); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		name    string
		prepare func(t *testing.T, e *env)
		listing []store.Entry
		want    bool
	}{
		{"unchanged", nil, []store.Entry{file("a.txt", 5, mt), dir("d")}, true},
		{"new, changed and gone", nil, []store.Entry{file("a.txt", 6, later), file("n", 1, mt)}, true},
		{"reserved name", nil, []store.Entry{file("a.txt", 5, mt), dir("d"), dir(store.ReservedName)}, true},
		{"queued change to an entry", func(t *testing.T, e *env) {
			update(t, e, func(tx *store.Tx) error { return tx.Enqueue(store.Op{Kind: store.OpDelete, Path: "n"}) })
		}, []store.Entry{file("a.txt", 5, mt), dir("d"), file("n", 1, mt)}, false},
		{"queued change to a missing entry", func(t *testing.T, e *env) {
			update(t, e, func(tx *store.Tx) error { return tx.Enqueue(store.Op{Kind: store.OpDelete, Path: "a.txt"}) })
		}, []store.Entry{dir("d")}, false},
		{"local-only file of the same name", func(t *testing.T, e *env) {
			update(t, e, func(tx *store.Tx) error { return tx.SetLocalOnly(e.id(t, "a.txt"), true) })
		}, []store.Entry{file("a.txt", 5, mt), dir("d")}, false},
		{"file not uploaded yet of the same name", func(t *testing.T, e *env) {
			update(t, e, func(tx *store.Tx) error { return tx.SetOnRemote(e.id(t, "a.txt"), false) })
		}, []store.Entry{file("a.txt", 5, mt), dir("d")}, false},
		{"gone, but changed here", func(t *testing.T, e *env) { dirty(t, e, "a.txt") }, []store.Entry{dir("d")}, false},
		{"now a folder, but changed here", func(t *testing.T, e *env) { dirty(t, e, "a.txt") }, []store.Entry{dir("a.txt"), dir("d")}, false},
		{"new version still to download", func(t *testing.T, e *env) { e.hydrate(t, "a.txt", "hello") },
			[]store.Entry{file("a.txt", 6, later), dir("d")}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			e, _, _ := rsetup(t)
			if c.prepare != nil {
				c.prepare(t, e)
			}
			if got := e.apply(t, "", c.listing...); got != c.want {
				t.Errorf("complete = %v, want %v", got, c.want)
			}
		})
	}
}

// An entry kept for its local changes doesn't keep the ones after it in the
// listing from being applied.
func TestApplyRemoteGoesOnAfterKeptEntry(t *testing.T) {
	e, _, _ := rsetup(t)
	e.hydrate(t, "a.txt", "hello")
	if err := e.m.MarkDirty(context.Background(), e.id(t, "a.txt")); err != nil {
		t.Fatal(err)
	}
	e.apply(t, "", dir("a.txt"), file("z.txt", 1, mt))
	if !e.exists(t, "z.txt") || e.exists(t, "d") {
		t.Error("the rest of the listing wasn't applied")
	}
	if e.node(t, "a.txt").IsDir() {
		t.Error("the changed file was replaced")
	}
}
