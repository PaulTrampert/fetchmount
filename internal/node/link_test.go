package node

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/PaulTrampert/fetchmount/internal/store"
)

// link is a link entry as Drive's gives it: Plan.docx on the remote,
// Plan.gdoc here.
func link(title, content string) store.Entry {
	return store.Entry{Name: title + ".docx", LocalName: title + ".gdoc", LinkExt: ".gdoc", Kind: store.KindFile,
		Size: int64(len(content)), MTime: mt, RemoteID: "id-" + title, Link: []byte(content)}
}

// writeLink does what the hydrator does for a link file (OnStale).
func (e *env) writeLink(t *testing.T, id int64) {
	t.Helper()
	ctx := context.Background()
	n, err := e.db.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	f, rel, err := e.m.CreateTemp(id)
	if err != nil {
		t.Fatal(err)
	}
	f.Write(n.Link)
	v := n.Remote
	v.Size = int64(len(n.Link))
	commit := e.m.CommitHydration
	if n.State == store.StateClean {
		commit = func(ctx context.Context, id int64, f *os.File, rel string, v store.Version) error {
			return e.m.CommitRefresh(ctx, id, f, rel, v, n.LocalSeq)
		}
	}
	if err := commit(ctx, id, f, rel, v); err != nil {
		t.Fatal(err)
	}
}

func TestLinkFiles(t *testing.T) {
	e, changes, stale := rsetup(t)
	ctx := context.Background()
	e.apply(t, "", file("a.txt", 5, mt), dir("d"), link("Plan", "v1\n"))

	// A link file has its local name, its remote name, and is written at
	// once, read-only.
	n := e.node(t, "Plan.gdoc")
	if n.RemoteName != "Plan.docx" || n.LinkExt != ".gdoc" || n.Mode != store.LinkMode {
		t.Fatalf("link node: %+v", n)
	}
	if len(*stale) != 1 || (*stale)[0] != n.ID {
		t.Fatalf("link not handed over to be written: %v", *stale)
	}
	if p, _ := e.db.RemotePath(ctx, n.ID); p != "Plan.docx" {
		t.Errorf("remote path %q", p)
	}
	added := false
	for _, c := range *changes {
		added = added || (c.Added && c.Name == "Plan.gdoc")
	}
	if !added {
		t.Errorf("no change for Plan.gdoc: %+v", *changes)
	}
	e.writeLink(t, n.ID)
	if e.read("Plan.gdoc") != "v1\n" || e.state(t, "Plan.gdoc") != store.StateClean {
		t.Fatalf("link content %q, state %s", e.read("Plan.gdoc"), e.state(t, "Plan.gdoc"))
	}

	// The same listing changes nothing; new content is written again.
	*stale = nil
	e.apply(t, "", file("a.txt", 5, mt), dir("d"), link("Plan", "v1\n"))
	if len(*stale) != 0 {
		t.Errorf("unchanged link rewritten: %v", *stale)
	}
	e.apply(t, "", file("a.txt", 5, mt), dir("d"), link("Plan", "v2\n"))
	if len(*stale) != 1 {
		t.Fatalf("changed link not rewritten: %v", *stale)
	}
	e.writeLink(t, n.ID)
	if e.read("Plan.gdoc") != "v2\n" {
		t.Errorf("content after a change: %q", e.read("Plan.gdoc"))
	}

	// It can't be written, truncated or made writable.
	if err := e.m.MarkDirty(ctx, n.ID); !errors.Is(err, syscall.EACCES) {
		t.Errorf("MarkDirty: %v", err)
	}
	if err := e.m.Truncate(ctx, n.ID, 0); !errors.Is(err, syscall.EACCES) {
		t.Errorf("Truncate: %v", err)
	}
	if err := e.m.Chmod(ctx, n.ID, 0o644); !errors.Is(err, syscall.EPERM) {
		t.Errorf("Chmod: %v", err)
	}

	// Renames keep the extension, which the remote name goes without;
	// nothing is renamed over a link.
	for _, bad := range []string{"Plan.txt", "Plan", ".gdoc"} {
		if err := e.m.Rename(ctx, store.RootID, "Plan.gdoc", store.RootID, bad, false); !errors.Is(err, syscall.EPERM) {
			t.Errorf("rename to %s: %v", bad, err)
		}
	}
	if err := e.m.Rename(ctx, store.RootID, "a.txt", store.RootID, "Plan.gdoc", false); !errors.Is(err, syscall.EPERM) {
		t.Errorf("rename over a link: %v", err)
	}
	if err := e.m.Rename(ctx, store.RootID, "Plan.gdoc", e.id(t, "d"), "Budget 2027.gdoc", false); err != nil {
		t.Fatal(err)
	}
	if got := e.ops(t); got != "move Plan.docx->d/Budget 2027.docx" {
		t.Errorf("ops: %s", got)
	}
	n = e.node(t, "d/Budget 2027.gdoc")
	if n.RemoteName != "Budget 2027.docx" {
		t.Errorf("remote name after rename: %q", n.RemoteName)
	}
	e.clearOps(t)
	e.m.OpDone(ctx, &store.Op{}) // the move is done: listings apply again

	// A link and an ordinary file of the same remote name replace each
	// other like a change of kind.
	e.apply(t, "d", file("Budget 2027.docx", 4, mt), dir("e"))
	if e.exists(t, "d/Budget 2027.gdoc") || !e.exists(t, "d/Budget 2027.docx") {
		t.Error("an ordinary file didn't replace the link")
	}
}

// A link file changed in the local folder while the daemon was down is
// restored, never uploaded over the document.
func TestLinkEditedWhileDown(t *testing.T) {
	e, _, stale := rsetup(t)
	ctx := context.Background()
	e.apply(t, "", file("a.txt", 5, mt), dir("d"), link("Plan", "v1\n"))
	id := e.id(t, "Plan.gdoc")
	e.writeLink(t, id)
	p := filepath.Join(e.root, "Plan.gdoc")
	os.Chmod(p, 0o644)
	if err := os.WriteFile(p, []byte("edited\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	*stale = nil
	if err := e.m.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	if got := e.ops(t); got != "" {
		t.Errorf("ops after an edited link: %s", got)
	}
	if e.state(t, "Plan.gdoc") != store.StateStub || len(*stale) != 1 {
		t.Errorf("state %s, handed over %v", e.state(t, "Plan.gdoc"), *stale)
	}
}
