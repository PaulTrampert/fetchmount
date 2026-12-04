package remotetest

import (
	"context"
	"path"
	"testing"
	"time"

	"github.com/PaulTrampert/fetchmount/internal/service/servicetest"
)

// The fake's feed passes the conformance tests real feeds pass, so the
// watcher's tests against it hold for them.
func TestFeedConformance(t *testing.T) {
	f := New()
	f.Feed = true
	cf, err := f.ChangeFeed(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	at := func(t *testing.T, id string) string {
		t.Helper()
		p, ok := f.PathOf(id)
		if !ok {
			t.Fatalf("no item %s", id)
		}
		return p
	}
	join := func(dir, name string) string {
		if dir == "" {
			return name
		}
		return dir + "/" + name
	}
	f.AddDir("elsewhere")
	servicetest.TestFeed(t, servicetest.FeedHarness{
		Feed: cf,
		AddDir: func(t *testing.T, parent, name string) string {
			p := join(at(t, parent), name)
			f.AddDir(p)
			return f.ID(p)
		},
		AddFile: func(t *testing.T, parent, name, content string) string {
			p := join(at(t, parent), name)
			f.AddFile(p, content)
			return f.ID(p)
		},
		SetContent: func(t *testing.T, id, content string) {
			f.SetFile(at(t, id), content, time.Now())
		},
		Rename: func(t *testing.T, id, name string) {
			p := at(t, id)
			_, isFile := f.Content(p)
			if err := f.Move(context.Background(), p, join(parent(p), name), !isFile); err != nil {
				t.Fatal(err)
			}
		},
		Move: func(t *testing.T, id, dir string) {
			p := at(t, id)
			_, isFile := f.Content(p)
			if err := f.Move(context.Background(), p, join(at(t, dir), path.Base(p)), !isFile); err != nil {
				t.Fatal(err)
			}
		},
		Delete: func(t *testing.T, id string) { f.Remove(at(t, id)) },
		Expire: func(*testing.T) { f.ExpireCursors() },
	})
}
