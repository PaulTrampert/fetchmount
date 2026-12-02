package status

import (
	"testing"

	"github.com/PaulTrampert/cloud-fs/internal/store"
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
	} {
		if got := Of(&tc.n, tc.f); got != tc.want {
			t.Errorf("Of(%+v, %+v) = %s, want %s", tc.n, tc.f, got, tc.want)
		}
	}
}
