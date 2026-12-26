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
	link := store.Node{Kind: store.KindFile, State: store.StateClean, Link: []byte("[fetchmount Link]\n"), LinkExt: ".gdoc"}
	for _, tc := range []struct {
		n    store.Node
		f    Flags
		want string
	}{
		{store.Node{Kind: store.KindDir}, Flags{Conflict: true, Syncing: true}, Dir},
		{store.Node{Kind: store.KindFile, State: store.StateClean, Link: []byte("x"), Locked: true}, Flags{}, Locked},
		{store.Node{Kind: store.KindFile, State: store.StateStub, Link: []byte("x"), Locked: true}, Flags{Pinned: true}, Locked},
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
		// A link file is online, written or not, pinned or not; what
		// happens to it on the remote still shows.
		{link, Flags{}, Online},
		{store.Node{Kind: store.KindFile, State: store.StateStub, Link: []byte("x")}, Flags{}, Online},
		{link, Flags{Pinned: true}, Online},
		{link, Flags{Syncing: true}, Syncing},
		{link, Flags{Error: true}, Error},
		{link, Flags{Conflict: true}, Conflict},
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
