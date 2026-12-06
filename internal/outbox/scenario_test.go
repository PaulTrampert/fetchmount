package outbox

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/PaulTrampert/fetchmount/internal/node"
	"github.com/PaulTrampert/fetchmount/internal/remote/remotetest"
	"github.com/PaulTrampert/fetchmount/internal/store"
)

// writeFile creates or rewrites a file through the manager, as a program
// writing through the mount would.
func (e *env) writeFile(t *testing.T, parent int64, name, content string) {
	t.Helper()
	ctx := context.Background()
	n, f, err := e.nodes.Create(ctx, parent, name, 0o644, 0)
	if err != nil {
		t.Fatal(err)
	}
	e.nodes.MarkDirty(ctx, n.ID)
	f.WriteString(content)
	f.Close()
	if err := e.nodes.CloseWriter(ctx, n.ID, true); err != nil {
		t.Fatal(err)
	}
}

// Local changes, including an editor's save sequence, end up on the remote
// as the same tree, and the edited file is updated in place, never deleted.
func TestLocalChangesReachRemote(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	ig, _ := node.NewIgnore(nil)
	// The save sequence is folded into one upload only if it is over
	// within the debounce. The debounce here outlasts the test, and Sync
	// Now ends it, so the steps never race it, however slow they are (#86).
	e.nodes.SetWriteOptions(node.WriteOptions{Debounce: time.Hour, MaxDirtyAge: 2 * time.Hour, Ignore: ig})
	e.nodes.OnEnqueue = e.w.Wake
	e.run(t)
	syncNow := func() {
		t.Helper()
		if err := e.w.RetryNow(ctx); err != nil {
			t.Fatal(err)
		}
		e.drained(t)
	}

	d, err := e.nodes.Mkdir(ctx, store.RootID, "docs", 0o755)
	if err != nil {
		t.Fatal(err)
	}
	e.writeFile(t, d.ID, "notes.md", "v1")
	e.writeFile(t, d.ID, ".notes.md.swp", "swap")
	syncNow()

	// vim's save: backup rename, new file, delete backup.
	if err := e.nodes.Rename(ctx, d.ID, "notes.md", d.ID, "notes.md~", false); err != nil {
		t.Fatal(err)
	}
	e.writeFile(t, d.ID, "notes.md", "v2")
	if err := e.nodes.Unlink(ctx, d.ID, "notes.md~"); err != nil {
		t.Fatal(err)
	}
	e.nodes.Unlink(ctx, d.ID, ".notes.md.swp")
	// Moves and a delete of a file that came from the remote.
	if err := e.nodes.Rename(ctx, store.RootID, "old.txt", d.ID, "moved.txt", false); err != nil {
		t.Fatal(err)
	}
	syncNow()

	if got := strings.Join(e.r.Paths(), " "); got != "docs/ docs/moved.txt docs/notes.md" {
		t.Errorf("remote = %s", got)
	}
	if c, _ := e.r.Content("docs/notes.md"); c != "v2" {
		t.Errorf("notes.md = %q", c)
	}
	if n := e.r.Calls(remotetest.OpDelete, "docs/notes.md"); n != 0 {
		t.Errorf("the edited file was deleted on the remote %d times", n)
	}
	n, _ := e.db.Lookup(ctx, d.ID, "notes.md")
	if n.State != store.StateClean {
		t.Errorf("notes.md state %s", n.State)
	}
}
