package status

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/PaulTrampert/fetchmount/internal/store"
)

func TestOf(t *testing.T) {
	stub := store.Node{Kind: store.KindFile, State: store.StateStub}
	clean := store.Node{Kind: store.KindFile, State: store.StateClean}
	dirty := store.Node{Kind: store.KindFile, State: store.StateDirty}
	for _, tc := range []struct {
		n    store.Node
		f    Flags
		want string
	}{
		{store.Node{Kind: store.KindDir}, Flags{Conflict: true, Syncing: true}, Dir},
		{stub, Flags{}, CloudOnly},
		{stub, Flags{Conflict: true}, Conflict},
		{clean, Flags{}, Local},
		{store.Node{Kind: store.KindFile, State: store.StateClean, LocalOnly: true}, Flags{}, LocalOnly},
		{dirty, Flags{}, Pending},
		{dirty, Flags{Conflict: true, Syncing: true, Error: true}, Conflict},
		{stub, Flags{Syncing: true}, Syncing},
		{dirty, Flags{Syncing: true, Error: true}, Syncing},
		{dirty, Flags{Error: true}, Error},
		{clean, Flags{Error: true}, Error},
		{clean, Flags{Pinned: true}, Pinned},
		{stub, Flags{Pinned: true}, CloudOnly},
		{dirty, Flags{Pinned: true}, Pending},
		{stub, Flags{Pinned: true, Syncing: true}, Syncing},
	} {
		if got := Of(&tc.n, tc.f); got != tc.want {
			t.Errorf("Of(%+v, %+v) = %s, want %s", tc.n, tc.f, got, tc.want)
		}
	}
}

// Every status a file can have has a badge in the icon set (PLAN.md §10.2).
func TestEveryStatusHasAnEmblem(t *testing.T) {
	for _, s := range All {
		p := filepath.Join("..", "..", "desktop", "icons", "hicolor", "scalable", "emblems", "emblem-fetchmount-"+s+".svg")
		if _, err := os.Stat(p); err != nil {
			t.Errorf("status %s: %v", s, err)
		}
	}
}

func TestOnRemote(t *testing.T) {
	for _, c := range []struct {
		n    store.Node
		want bool
	}{
		{store.Node{RemoteID: "x"}, true},
		{store.Node{RemoteID: "x", Kind: store.KindDir}, true},
		{store.Node{}, false}, // not uploaded yet
		{store.Node{RemoteID: "x", LocalOnly: true}, false},
	} {
		if got := OnRemote(&c.n); got != c.want {
			t.Errorf("OnRemote(%+v) = %v", c.n, got)
		}
	}
}
