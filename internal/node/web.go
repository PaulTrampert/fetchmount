package node

import (
	"errors"

	"github.com/PaulTrampert/fetchmount/internal/store"
)

// Why an item can't be viewed online (WebID).
var (
	ErrNoWebView   = errors.New("the service has no web view")
	ErrNotUploaded = errors.New("it isn't in the cloud yet")
)

// WebID returns the remote item ID to show n by in the service's web
// interface (View Online, #20), or why there is none. The service must
// have a web view (remote.Traits.WebView); a local-only file has no
// remote item, and nor does one not uploaded yet. A file just uploaded is
// known by the ID the upload gave (its base version's) until a listing
// brings it.
//
// It reads no more than n and the remote's traits, so file managers can
// ask (PLAN.md §10.2) while building a menu, offline too.
func (m *Manager) WebID(n *store.Node) (string, error) {
	switch {
	case !m.traits().WebView:
		return "", ErrNoWebView
	case n.LocalOnly:
		return "", ErrLocalOnly
	case n.RemoteID != "":
		return n.RemoteID, nil
	case n.Base.ETag != "":
		return n.Base.ETag, nil
	}
	return "", ErrNotUploaded
}
