package remote

import (
	"context"
	"io"
	"testing"

	"github.com/PaulTrampert/fetchmount/internal/service"
	"github.com/PaulTrampert/fetchmount/internal/store"
)

type idOpener struct{ service.Service }

func (idOpener) Name() string { return "idtest" }
func (idOpener) OpenID(context.Context, string) (io.ReadCloser, error) {
	return nil, service.ErrNotSupported
}

// Drive lets a folder hold several items of one name (PLAN.md §6).
func TestDuplicateNames(t *testing.T) {
	file := func(name, id string) store.Entry {
		return store.Entry{Name: name, Kind: store.KindFile, RemoteID: id}
	}
	dir := func(name, id string) store.Entry { return store.Entry{Name: name, Kind: store.KindDir, RemoteID: id} }
	in := []store.Entry{
		file("a.txt", "c"), file("a.txt", "a"), file("a (2).txt", "z"), file("a.txt", "b"),
		file(".bashrc", "y"), file(".bashrc", "x"), dir("d", "2"), dir("d", "1"), file("b.txt", "q"),
	}
	r := &Rclone{svc: idOpener{}}
	got := map[string]string{} // local name -> ID
	for _, e := range r.duplicates("x", append([]store.Entry(nil), in...)) {
		if _, dup := got[e.Local()]; dup {
			t.Errorf("%q twice", e.Local())
		}
		got[e.Local()] = e.RemoteID
	}
	want := map[string]string{
		"a.txt": "a", "a (2).txt": "z", "a (3).txt": "b", "a (4).txt": "c",
		".bashrc": "x", ".bashrc (2)": "y", "d": "1", "b.txt": "q",
	}
	if len(got) != len(want) {
		t.Errorf("got %v", got)
	}
	for n, id := range want {
		if got[n] != id {
			t.Errorf("%s: got ID %q, want %q (all: %v)", n, got[n], id, got)
		}
	}
	// Without reading by ID, the extra ones are left out.
	r = &Rclone{}
	if out := r.duplicates("x", append([]store.Entry(nil), in...)); len(out) != 5 {
		t.Errorf("without OpenID: %d entries", len(out))
	}
}
