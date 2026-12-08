package daemon

import (
	"context"
	"strings"
	"testing"

	"github.com/PaulTrampert/fetchmount/internal/dbustest"
	"github.com/PaulTrampert/fetchmount/internal/remote/remotetest"
)

// View Online (issue #20): the address of an item on the remote, asked
// of the service by item ID; a clear error for anything else.
func TestWebURL(t *testing.T) {
	bus := dbustest.Bus(t)
	r := remotetest.New()
	r.Feed, r.Web = true, true
	r.AddFile("doc.txt", "v0")
	r.AddDir("Folder")
	m := newMachine(t, "a", r, bus)
	ctx := context.Background()
	errIs := func(p, want string) {
		t.Helper()
		if u, err := m.api.WebURL(ctx, p); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("WebURL(%q) = %q, %v; want an error saying %q", p, u, err, want)
		}
	}

	for _, p := range []string{"doc.txt", "Folder", m.root + "/doc.txt"} {
		want := remotetest.WebBase + r.ID(strings.TrimPrefix(p, m.root+"/"))
		if u, err := m.api.WebURL(ctx, p); err != nil || u != want {
			t.Errorf("WebURL(%q) = %q, %v; want %q", p, u, err, want)
		}
	}
	errIs("missing.txt", "not found")

	// A new file has no item ID until it is uploaded.
	m.offline(t, true)
	m.write(t, "new.txt", "new")
	errIs("new.txt", "isn't in the cloud yet")
	errIs("doc.txt", "offline")
	m.offline(t, false)
	m.settled(t)
	// The upload's reply isn't taken as the item ID: the next listing
	// (here, the change feed reporting the upload back) brings it.
	errIs("new.txt", "isn't in the cloud yet")
	m.refresh(t)
	if u, err := m.api.WebURL(ctx, "new.txt"); err != nil || u != remotetest.WebBase+r.ID("new.txt") {
		t.Errorf("once uploaded: WebURL = %q, %v", u, err)
	}

	r.Web = false
	errIs("doc.txt", "no web view")
}
