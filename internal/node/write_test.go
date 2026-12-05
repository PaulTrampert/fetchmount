package node

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/PaulTrampert/fetchmount/internal/remote"
	"github.com/PaulTrampert/fetchmount/internal/service"
	"github.com/PaulTrampert/fetchmount/internal/store"
)

// wsetup is setup plus Recover and write options (no debounce).
func wsetup(t *testing.T) *env {
	t.Helper()
	e := setup(t)
	if err := e.m.Recover(context.Background()); err != nil {
		t.Fatal(err)
	}
	ig, err := NewIgnore(nil)
	if err != nil {
		t.Fatal(err)
	}
	e.m.SetWriteOptions(WriteOptions{Debounce: time.Second, MaxDirtyAge: time.Minute, Ignore: ig})
	return e
}

func (e *env) ops(t *testing.T) string {
	t.Helper()
	all, err := e.db.Outbox(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var s []string
	for _, o := range all {
		x := fmt.Sprintf("%s %s", o.Kind, o.Path)
		if o.Path2 != "" {
			x += "->" + o.Path2
		}
		s = append(s, x)
	}
	return strings.Join(s, ", ")
}

func (e *env) clearOps(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	for o, err := e.db.NextOp(ctx); err == nil; o, err = e.db.NextOp(ctx) {
		e.db.FinishOp(ctx, o.ID)
	}
}

// create makes a file with content through the manager, like
// open(O_CREAT)+write+close through the mount.
func (e *env) create(t *testing.T, parent int64, name, content string) int64 {
	t.Helper()
	ctx := context.Background()
	n, f, err := e.m.Create(ctx, parent, name, 0o644, 0)
	if err != nil {
		t.Fatalf("create %s: %v", name, err)
	}
	if err := e.m.MarkDirty(ctx, n.ID); err != nil {
		t.Fatal(err)
	}
	f.WriteString(content)
	f.Close()
	if err := e.m.CloseWriter(ctx, n.ID, true); err != nil {
		t.Fatal(err)
	}
	return n.ID
}

func (e *env) node(t *testing.T, p string) *store.Node {
	t.Helper()
	n, err := e.db.Get(context.Background(), e.id(t, p))
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func (e *env) read(p string) string {
	b, err := os.ReadFile(filepath.Join(e.root, p))
	if err != nil {
		return "<" + err.Error() + ">"
	}
	return string(b)
}

func TestCreateWriteClose(t *testing.T) {
	e := wsetup(t)
	id := e.create(t, store.RootID, "new.txt", "hello")
	if got := e.ops(t); got != "upload new.txt" {
		t.Errorf("ops = %s", got)
	}
	n := e.node(t, "new.txt")
	if n.ID != id || n.State != store.StateDirty || n.OnRemote || n.Size != 5 || e.read("new.txt") != "hello" {
		t.Errorf("node = %+v, content %q", n, e.read("new.txt"))
	}
	o, _ := e.db.NextOp(context.Background())
	if time.Until(o.NotBefore) < 500*time.Millisecond {
		t.Errorf("upload not debounced: %v", o.NotBefore)
	}
}

func TestStructuralOps(t *testing.T) {
	e := wsetup(t)
	ctx := context.Background()
	e.hydrate(t, "a.txt", "hello")
	d, err := e.m.Mkdir(ctx, store.RootID, "new", 0o755)
	if err != nil {
		t.Fatal(err)
	}
	if st, err := e.back.Stat("new"); err != nil || st.Mode&0o777 != 0o755 {
		t.Errorf("backing dir: %v", err)
	}
	if err := e.m.Rename(ctx, store.RootID, "a.txt", d.ID, "a2.txt", false); err != nil {
		t.Fatal(err)
	}
	if err := e.m.Rename(ctx, store.RootID, "d", d.ID, "d2", false); err != nil {
		t.Fatal(err)
	}
	if err := e.m.Unlink(ctx, e.id(t, "new/d2"), "b.txt"); err != nil {
		t.Fatal(err)
	}
	if err := e.m.Rmdir(ctx, e.id(t, "new/d2"), "e"); err != nil {
		t.Fatal(err)
	}
	want := "mkdir new, move a.txt->new/a2.txt, move d->new/d2, delete new/d2/b.txt, rmdir new/d2/e"
	if got := e.ops(t); got != want {
		t.Errorf("ops =\n %s\nwant\n %s", got, want)
	}
	if e.read("new/a2.txt") != "hello" {
		t.Errorf("backing not renamed: %q", e.read("new/a2.txt"))
	}
	for _, p := range []string{"a.txt", "d", "new/d2/b.txt", "new/d2/e"} {
		if _, err := e.back.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s still in the local directory", p)
		}
	}
	if v, _ := e.db.GetMeta(ctx, metaJournal); v != "" {
		t.Errorf("journal left: %s", v)
	}
}

func TestErrors(t *testing.T) {
	e := wsetup(t)
	ctx := context.Background()
	d := e.id(t, "d")
	for _, c := range []struct {
		name string
		err  error
		want syscall.Errno
	}{
		{"create existing", func() error { _, _, err := e.m.Create(ctx, store.RootID, "a.txt", 0o644, 0); return err }(), syscall.EEXIST},
		{"create in a file", func() error { _, _, err := e.m.Create(ctx, e.id(t, "a.txt"), "x", 0o644, 0); return err }(), syscall.ENOTDIR},
		{"reserved name", func() error { _, err := e.m.Mkdir(ctx, store.RootID, ".fetchmount", 0o755); return err }(), syscall.EPERM},
		{"folder icon", func() error { _, _, err := e.m.Create(ctx, store.RootID, ".directory", 0o644, 0); return err }(), syscall.EPERM},
		{"rename to the folder icon", e.m.Rename(ctx, store.RootID, "a.txt", store.RootID, ".directory", false), syscall.EPERM},
		{"rmdir non-empty", e.m.Rmdir(ctx, store.RootID, "d"), syscall.ENOTEMPTY},
		{"rmdir a file", e.m.Rmdir(ctx, store.RootID, "a.txt"), syscall.ENOTDIR},
		{"unlink a dir", e.m.Unlink(ctx, store.RootID, "d"), syscall.EISDIR},
		{"unlink missing", e.m.Unlink(ctx, store.RootID, "nope"), syscall.ENOENT},
		{"rename file over dir", e.m.Rename(ctx, store.RootID, "a.txt", d, "e", false), syscall.EISDIR},
		{"rename dir over file", e.m.Rename(ctx, d, "e", store.RootID, "a.txt", false), syscall.ENOTDIR},
		{"rename over non-empty dir", func() error {
			full, _ := e.m.Mkdir(ctx, store.RootID, "full", 0o755)
			e.create(t, full.ID, "x", "x")
			e.clearOps(t)
			return e.m.Rename(ctx, d, "e", store.RootID, "full", false)
		}(), syscall.ENOTEMPTY},
		{"rename noreplace", e.m.Rename(ctx, d, "b.txt", store.RootID, "a.txt", true), syscall.EEXIST},
	} {
		if !errors.Is(c.err, c.want) {
			t.Errorf("%s: err = %v, want %v", c.name, c.err, c.want)
		}
	}
	if got := e.ops(t); got != "" {
		t.Errorf("failed ops queued: %s", got)
	}
}

// vim's default save: rename the file to "file~", write a new "file", then
// delete the backup. The remote sees one update.
func TestVimSave(t *testing.T) {
	e := wsetup(t)
	ctx := context.Background()
	e.hydrate(t, "a.txt", "hello")
	if err := e.m.Rename(ctx, store.RootID, "a.txt", store.RootID, "a.txt~", false); err != nil {
		t.Fatal(err)
	}
	if got := e.ops(t); got != "delete a.txt" {
		t.Errorf("after backup rename: %s", got)
	}
	if n := e.node(t, "a.txt~"); !n.LocalOnly || n.OnRemote {
		t.Errorf("backup = %+v", n)
	}
	e.create(t, store.RootID, "a.txt", "hello, edited")
	if err := e.m.Unlink(ctx, store.RootID, "a.txt~"); err != nil {
		t.Fatal(err)
	}
	if got := e.ops(t); got != "upload a.txt" {
		t.Errorf("after save: %s", got)
	}
	n := e.node(t, "a.txt")
	if !n.OnRemote {
		t.Error("new file not known to be on the remote; deleting it now would leave the remote copy")
	}
	// Deleting it afterwards deletes it on the remote.
	if err := e.m.Unlink(ctx, store.RootID, "a.txt"); err != nil {
		t.Fatal(err)
	}
	if got := e.ops(t); got != "delete a.txt" {
		t.Errorf("after delete: %s", got)
	}
}

// gedit/GTK save: write ".goutputstream-XXXX" (local-only), rename it over
// the file. The file keeps its remote identity.
func TestAtomicSaveFromIgnoredTemp(t *testing.T) {
	e := wsetup(t)
	ctx := context.Background()
	e.db.ApplyListing(ctx, store.RootID, []store.Entry{{Name: "a.txt", Kind: store.KindFile, Size: 5, RemoteID: "rid-a"}})
	e.hydrate(t, "a.txt", "hello")
	tmp := e.create(t, store.RootID, ".goutputstream-ABC123", "new content")
	if got := e.ops(t); got != "" {
		t.Errorf("ignored temp queued ops: %s", got)
	}
	if err := e.m.Rename(ctx, store.RootID, ".goutputstream-ABC123", store.RootID, "a.txt", false); err != nil {
		t.Fatal(err)
	}
	if got := e.ops(t); got != "upload a.txt" {
		t.Errorf("ops = %s", got)
	}
	n := e.node(t, "a.txt")
	if n.ID != tmp || n.RemoteID != "rid-a" || !n.OnRemote || n.LocalOnly || n.State != store.StateDirty {
		t.Errorf("saved file = %+v", n)
	}
	if e.read("a.txt") != "new content" {
		t.Errorf("content = %q", e.read("a.txt"))
	}
}

// Write-new-then-rename with a temp name that isn't ignored: the temp file
// is uploaded straight to the final name.
func TestAtomicSaveFromTrackedTemp(t *testing.T) {
	e := wsetup(t)
	ctx := context.Background()
	e.hydrate(t, "a.txt", "hello")
	e.create(t, store.RootID, "a.txt.tmp123", "new")
	if err := e.m.Rename(ctx, store.RootID, "a.txt.tmp123", store.RootID, "a.txt", false); err != nil {
		t.Fatal(err)
	}
	if got := e.ops(t); got != "upload a.txt" {
		t.Errorf("ops = %s", got)
	}
	if n := e.node(t, "a.txt"); !n.OnRemote {
		t.Error("took over a remote file but isn't marked on remote")
	}
}

// Things created and deleted again before they were synced never reach
// the remote.
func TestShortLived(t *testing.T) {
	e := wsetup(t)
	ctx := context.Background()
	d, _ := e.m.Mkdir(ctx, store.RootID, "tmpdir", 0o755)
	e.create(t, d.ID, "x", "x")
	e.create(t, store.RootID, "4913", "") // vim's probe: ignored
	if err := e.m.Unlink(ctx, d.ID, "x"); err != nil {
		t.Fatal(err)
	}
	if err := e.m.Rmdir(ctx, store.RootID, "tmpdir"); err != nil {
		t.Fatal(err)
	}
	if err := e.m.Unlink(ctx, store.RootID, "4913"); err != nil {
		t.Fatal(err)
	}
	if got := e.ops(t); got != "" {
		t.Errorf("ops = %s", got)
	}
}

// A synced file moved through a directory that isn't on the remote yet
// keeps that directory's mkdir and rmdir.
func TestMoveThroughNewDir(t *testing.T) {
	e := wsetup(t)
	ctx := context.Background()
	e.clearOps(t)
	nd, _ := e.m.Mkdir(ctx, store.RootID, "nd", 0o755)
	e.m.Rename(ctx, store.RootID, "a.txt", nd.ID, "a.txt", false)
	e.m.Rename(ctx, nd.ID, "a.txt", store.RootID, "b.txt", false)
	if err := e.m.Rmdir(ctx, store.RootID, "nd"); err != nil {
		t.Fatal(err)
	}
	want := "mkdir nd, move a.txt->nd/a.txt, move nd/a.txt->b.txt, rmdir nd"
	if got := e.ops(t); got != want {
		t.Errorf("ops = %s", got)
	}
}

// Renaming a stub to an ignored name still moves it on the remote: its
// content exists nowhere else.
func TestStubRenamedToIgnoredName(t *testing.T) {
	e := wsetup(t)
	ctx := context.Background()
	if err := e.m.Rename(ctx, store.RootID, "a.txt", store.RootID, "a.txt~", false); err != nil {
		t.Fatal(err)
	}
	if got := e.ops(t); got != "move a.txt->a.txt~" {
		t.Errorf("ops = %s", got)
	}
	if n := e.node(t, "a.txt~"); n.LocalOnly || n.State != store.StateStub || !e.isStub("a.txt~") {
		t.Errorf("node = %+v", n)
	}
}

func TestTruncateStubWithoutDownload(t *testing.T) {
	e := wsetup(t)
	ctx := context.Background()
	id := e.id(t, "a.txt")
	if err := e.m.Truncate(ctx, id, 3); !errors.Is(err, syscall.EIO) {
		t.Errorf("truncating a stub to 3: %v", err)
	}
	if err := e.m.Truncate(ctx, id, 0); err != nil {
		t.Fatal(err)
	}
	n := e.node(t, "a.txt")
	st, _ := e.back.Stat("a.txt")
	if n.State != store.StateDirty || n.Size != 0 || e.isStub("a.txt") || st.Mode&0o777 != 0o644 {
		t.Errorf("node = %+v, stat %+v", n, st)
	}
	if got := e.ops(t); got != "upload a.txt" {
		t.Errorf("ops = %s", got)
	}
	// Truncating a local file.
	e.hydrate(t, "d/b.txt", "bee")
	if err := e.m.Truncate(ctx, e.id(t, "d/b.txt"), 1); err != nil {
		t.Fatal(err)
	}
	if e.read("d/b.txt") != "b" || e.node(t, "d/b.txt").State != store.StateDirty {
		t.Errorf("truncate: %q", e.read("d/b.txt"))
	}
}

func TestChmodAndTimes(t *testing.T) {
	e := wsetup(t)
	ctx := context.Background()
	e.hydrate(t, "a.txt", "hello")
	id := e.id(t, "a.txt")
	if err := e.m.Chmod(ctx, id, 0o755); err != nil {
		t.Fatal(err)
	}
	mt := time.Unix(1600000000, 0)
	if err := e.m.SetTimes(ctx, id, nil, &mt); err != nil {
		t.Fatal(err)
	}
	n := e.node(t, "a.txt")
	st, _ := e.back.Stat("a.txt")
	if n.Mode != 0o755 || st.Mode&0o777 != 0o755 || !n.MTime.Equal(mt) || st.Mtim.Sec != mt.Unix() || n.State != store.StateClean {
		t.Errorf("node %+v, stat %+v", n, st)
	}
	if got := e.ops(t); got != "" {
		t.Errorf("ops = %s", got)
	}
	// On a stub: recorded only; the stub stays a stub.
	if err := e.m.Chmod(ctx, e.id(t, "d/b.txt"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !e.isStub("d/b.txt") || e.node(t, "d/b.txt").Mode != 0o600 {
		t.Error("chmod on a stub")
	}
}

func TestIgnore(t *testing.T) {
	ig, err := NewIgnore([]string{"*.log"})
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]bool{
		".notes.md.swp": true, "notes.md~": true, "4913": true, "#notes#": true, ".#notes": true,
		".~lock.report.odt#": true, ".goutputstream-XYZ": true, "debug.log": true,
		"notes.md": false, "4914": false, "swp": false,
	} {
		if ig.Match(name) != want {
			t.Errorf("Match(%q) = %v", name, !want)
		}
	}
	if _, err := NewIgnore([]string{"["}); err == nil {
		t.Error("bad pattern accepted")
	}
}

// MarkUploaded must not make a file clean while a writer has it open.
func TestOpenWriterKeepsDirty(t *testing.T) {
	e := wsetup(t)
	ctx := context.Background()
	id := e.create(t, store.RootID, "f", "x")
	e.m.OpenWriter(id)
	op, _ := e.db.NextOp(ctx)
	n, _ := e.db.Get(ctx, id)
	if err := e.m.UploadDone(ctx, op, n.LocalSeq, store.Version{Size: 1}); err != nil {
		t.Fatal(err)
	}
	if n, _ := e.db.Get(ctx, id); n.State != store.StateDirty || !n.OnRemote {
		t.Errorf("node = %+v", n)
	}
	e.m.CloseWriter(ctx, id, false)
}

// Changes made in the local directory while the daemon was down are
// picked up at the next start (PLAN.md §6).
func TestRecoverPicksUpOfflineEdits(t *testing.T) {
	e := wsetup(t)
	ctx := context.Background()
	e.hydrate(t, "a.txt", "hello")
	e.clearOps(t)
	// The daemon is down; the user works in the plain directory.
	time.Sleep(10 * time.Millisecond) // a different mtime
	os.WriteFile(filepath.Join(e.root, "a.txt"), []byte("edited directly"), 0o644)
	os.Chmod(filepath.Join(e.root, "d/b.txt"), 0o644)
	os.WriteFile(filepath.Join(e.root, "d/b.txt"), []byte("filled a stub"), 0o644)
	os.Mkdir(filepath.Join(e.root, "nd"), 0o755)
	os.WriteFile(filepath.Join(e.root, "nd/x.txt"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(e.root, "new.txt"), []byte("new"), 0o644)
	os.WriteFile(filepath.Join(e.root, ".new.txt.swp"), []byte("swap"), 0o600)
	e.back.MakeStub("stale") // a stub whose node is gone

	m2 := New(e.db, e.back, quiet)
	m2.SetWriteOptions(e.m.wo)
	if err := m2.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	want := "upload a.txt, mkdir nd, upload new.txt, upload d/b.txt, upload nd/x.txt" // breadth-first
	if got := e.ops(t); got != want {
		t.Errorf("ops =\n %s\nwant\n %s", got, want)
	}
	if n := e.node(t, "a.txt"); n.State != store.StateDirty || n.Size != 15 {
		t.Errorf("a.txt = %+v", n)
	}
	if n := e.node(t, "d/b.txt"); n.State != store.StateDirty {
		t.Errorf("b.txt = %+v", n)
	}
	if n := e.node(t, "nd"); !n.IsDir() || n.OnRemote || !n.Listed {
		t.Errorf("nd = %+v", n)
	}
	if n := e.node(t, ".new.txt.swp"); !n.LocalOnly {
		t.Errorf("swap file = %+v", n)
	}
	if _, err := e.back.Stat("stale"); !errors.Is(err, os.ErrNotExist) {
		t.Error("stale stub left")
	}
	// A second start finds nothing new.
	if err := m2.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	if got := e.ops(t); got != want {
		t.Errorf("ops after second recover = %s", got)
	}
}

// A dirty file whose upload never got queued (crash between the write and
// the release) gets one at the next start.
func TestRecoverQueuesLostUploads(t *testing.T) {
	e := wsetup(t)
	ctx := context.Background()
	e.hydrate(t, "a.txt", "hello")
	e.db.Update(ctx, func(tx *store.Tx) error { return tx.MarkDirty(e.id(t, "a.txt")) })
	e.clearOps(t)
	if err := e.m.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	if got := e.ops(t); got != "upload a.txt" {
		t.Errorf("ops = %s", got)
	}
	// A clean file untouched since: nothing.
	e.clearOps(t)
	e.hydrate(t, "d/b.txt", "bee")
	e.m.Recover(ctx)
	if got := e.ops(t); got != "upload a.txt" {
		t.Errorf("ops = %s", got)
	}
}

// On a case-insensitive remote, names that differ only in case would be
// one file there: the second is refused. A change of case is a rename.
func TestCaseInsensitiveRemote(t *testing.T) {
	e := wsetup(t)
	ctx := context.Background()
	e.m.Traits = func() remote.Traits { return remote.Traits{CaseInsensitive: true} }
	d := e.id(t, "d")
	if _, _, err := e.m.Create(ctx, store.RootID, "A.TXT", 0o644, 0); !errors.Is(err, syscall.EEXIST) {
		t.Errorf("create A.TXT next to a.txt: %v", err)
	}
	if _, err := e.m.Mkdir(ctx, store.RootID, "D", 0o755); !errors.Is(err, syscall.EEXIST) {
		t.Errorf("mkdir D next to d: %v", err)
	}
	if err := e.m.Rename(ctx, d, "b.txt", store.RootID, "A.txt", false); !errors.Is(err, syscall.EEXIST) {
		t.Errorf("rename d/b.txt to A.txt next to a.txt: %v", err)
	}
	if got := e.ops(t); got != "" {
		t.Errorf("refused changes queued ops: %s", got)
	}
	if err := e.m.Rename(ctx, store.RootID, "a.txt", store.RootID, "A.txt", false); err != nil {
		t.Errorf("change of case: %v", err)
	}
	// Editor temporaries never reach the remote, so they don't clash.
	e.create(t, store.RootID, "a.txt~", "backup")
	e.create(t, store.RootID, "A.TXT~", "backup")

	e.m.Traits = nil // case-sensitive: both names are fine
	e.create(t, store.RootID, "a.txt", "lower")
}

func init() {
	service.Register(service.Registration{Name: "nametest", CheckName: func(name string) error {
		if strings.EqualFold(name, "CON") {
			return service.ErrNameNotAllowed
		}
		return nil
	}})
}

// Names and paths the remote won't take are refused when made, not
// failed on every upload (PLAN.md M7b).
func TestRemoteRefusesName(t *testing.T) {
	e := wsetup(t)
	ctx := context.Background()
	e.m.Traits = func() remote.Traits { return remote.Traits{Names: "nametest", MaxPath: 12} }
	d := e.id(t, "d")
	if _, _, err := e.m.Create(ctx, store.RootID, "con", 0o644, 0); !errors.Is(err, syscall.EINVAL) {
		t.Errorf("create con: %v", err)
	}
	if _, err := e.m.Mkdir(ctx, d, "CON", 0o755); !errors.Is(err, syscall.EINVAL) {
		t.Errorf("mkdir d/CON: %v", err)
	}
	if err := e.m.Rename(ctx, store.RootID, "a.txt", store.RootID, "CON", false); !errors.Is(err, syscall.EINVAL) {
		t.Errorf("rename a.txt to CON: %v", err)
	}
	if _, _, err := e.m.Create(ctx, d, "12345678901", 0o644, 0); !errors.Is(err, syscall.ENAMETOOLONG) {
		t.Errorf("create d/12345678901 (13 long): %v", err)
	}
	// A folder whose new name makes a path inside it too long.
	if err := e.m.Rename(ctx, store.RootID, "d", store.RootID, "ddddddd", false); !errors.Is(err, syscall.ENAMETOOLONG) {
		t.Errorf("rename d to ddddddd (ddddddd/b.txt is 13 long): %v", err)
	}
	if got := e.ops(t); got != "" {
		t.Errorf("refused changes queued ops: %s", got)
	}
	// Up to the limit is fine, and so are local-only names.
	e.create(t, d, "1234567890", "x")
	e.create(t, store.RootID, "CON~", "backup")
	if err := e.m.Rename(ctx, store.RootID, "d", store.RootID, "e", false); err != nil {
		t.Errorf("rename d to e (e/1234567890 is 12 long): %v", err)
	}
}

// A duplicate name (PLAN.md §6) can't be changed here: by path, it would
// change the other file.
func TestDuplicateIsReadOnly(t *testing.T) {
	e := wsetup(t)
	ctx := context.Background()
	a, _ := e.db.Lookup(ctx, store.RootID, "a.txt")
	if err := e.db.ApplyListing(ctx, store.RootID, []store.Entry{
		{Name: "a.txt", Kind: store.KindFile, Size: 5, MTime: a.MTime},
		{Name: "d", Kind: store.KindDir, MTime: a.MTime},
		{Name: "a.txt", LocalName: "a (2).txt", Kind: store.KindFile, RemoteID: "dup", Size: 3},
	}); err != nil {
		t.Fatal(err)
	}
	id := e.id(t, "a (2).txt")
	if err := e.m.Truncate(ctx, id, 0); !errors.Is(err, syscall.EACCES) {
		t.Errorf("truncate: %v", err)
	}
	if err := e.m.Unlink(ctx, store.RootID, "a (2).txt"); !errors.Is(err, syscall.EPERM) {
		t.Errorf("unlink: %v", err)
	}
	if err := e.m.Rename(ctx, store.RootID, "a (2).txt", store.RootID, "c.txt", false); !errors.Is(err, syscall.EPERM) {
		t.Errorf("rename: %v", err)
	}
	if err := e.m.Rename(ctx, store.RootID, "a.txt", store.RootID, "a (2).txt", false); !errors.Is(err, syscall.EPERM) {
		t.Errorf("rename over it: %v", err)
	}
	if got := e.ops(t); got != "" {
		t.Errorf("queued: %s", got)
	}
}
