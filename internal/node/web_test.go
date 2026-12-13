package node

import (
	"errors"
	"testing"

	"github.com/PaulTrampert/fetchmount/internal/remote"
	"github.com/PaulTrampert/fetchmount/internal/store"
)

func TestWebID(t *testing.T) {
	web := &Manager{Traits: func() remote.Traits { return remote.Traits{WebView: true} }}
	for _, c := range []struct {
		name string
		m    *Manager
		n    store.Node
		id   string
		err  error
	}{
		{"listed", web, store.Node{RemoteID: "R1"}, "R1", nil},
		{"just uploaded", web, store.Node{Base: store.Version{ETag: "R2"}}, "R2", nil},
		{"the listing's ID first", web, store.Node{RemoteID: "R1", Base: store.Version{ETag: "R2"}}, "R1", nil},
		{"not uploaded", web, store.Node{}, "", ErrNotUploaded},
		{"local-only", web, store.Node{LocalOnly: true, RemoteID: "R1"}, "", ErrLocalOnly},
		{"no web view", &Manager{Traits: func() remote.Traits { return remote.Traits{} }}, store.Node{RemoteID: "R1"}, "", ErrNoWebView},
		{"traits unknown", &Manager{}, store.Node{RemoteID: "R1"}, "", ErrNoWebView},
	} {
		id, err := c.m.WebID(&c.n)
		if id != c.id || !errors.Is(err, c.err) {
			t.Errorf("%s: %q, %v; want %q, %v", c.name, id, err, c.id, c.err)
		}
	}
}
