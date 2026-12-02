package status

import (
	"testing"

	"github.com/PaulTrampert/cloud-fs/internal/store"
)

func TestOf(t *testing.T) {
	for _, tc := range []struct {
		n        store.Node
		conflict bool
		want     string
	}{
		{store.Node{Kind: store.KindDir}, true, Dir},
		{store.Node{Kind: store.KindFile, State: store.StateStub}, false, CloudOnly},
		{store.Node{Kind: store.KindFile, State: store.StateStub}, true, Conflict},
		{store.Node{Kind: store.KindFile, State: store.StateClean}, false, Local},
		{store.Node{Kind: store.KindFile, State: store.StateClean, LocalOnly: true}, false, LocalOnly},
		{store.Node{Kind: store.KindFile, State: store.StateDirty}, false, Pending},
		{store.Node{Kind: store.KindFile, State: store.StateDirty}, true, Conflict},
	} {
		if got := Of(&tc.n, tc.conflict); got != tc.want {
			t.Errorf("Of(%+v, %v) = %s, want %s", tc.n, tc.conflict, got, tc.want)
		}
	}
}
