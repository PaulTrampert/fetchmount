package dropbox

import (
	"context"
	"errors"
	"net/url"
	"path"
	"strings"

	"github.com/PaulTrampert/fetchmount/internal/service"
)

var _ service.WebViewer = (*Service)(nil)

// webHome is the top of the account's files in Dropbox's web interface:
// the team space's root for a member of a team that has one.
const webHome = "https://www.dropbox.com/home"

// WebURL implements service.WebViewer: the folder in Dropbox's web
// interface, and for a file, its folder with the file's preview open.
//
// The web interface goes by path, not by ID, so the item's path is asked
// for. Its paths start at the account's root namespace, which for a member
// of a team space isn't the member's own folder ("/Sarah/Plan.docx", not
// "/Plan.docx"). So the path is asked for in that namespace, whichever one
// the profile reads. An item with no path there (in a namespace that isn't
// mounted in the account) has no address.
//
// Dropbox doesn't document these addresses as an API. The one its API
// gives (sharing/get_file_metadata's preview_url) needs the sharing.read
// scope, which rclone doesn't ask for, and is for files only.
func (s *Service) WebURL(ctx context.Context, id string) (string, error) {
	if id != TopID && !strings.HasPrefix(id, "id:") {
		return "", errors.New("dropbox: not an item ID: " + id)
	}
	ns, err := s.namespaces(ctx)
	if err != nil {
		return "", err
	}
	if id == TopID {
		switch s.ns {
		case ns.Root:
			return webHome, nil
		case "", ns.Home:
			return webHome + escapePath(ns.HomePath), nil
		}
		return "", errors.New("dropbox: the profile's root namespace has no web address")
	}
	var md metadata
	if err := s.callIn(ctx, ns.Root, "/files/get_metadata", map[string]any{"path": id}, &md); err != nil {
		return "", err
	}
	if md.PathDisplay == "" {
		return "", errors.New("dropbox: the item isn't in the account's folders")
	}
	switch md.Tag {
	case "folder":
		return webHome + escapePath(md.PathDisplay), nil
	case "file":
		dir, name := path.Split(md.PathDisplay)
		// %20 for a space, as in the path: only some readers of a query
		// take "+" for one.
		name = strings.ReplaceAll(url.QueryEscape(name), "+", "%20")
		return webHome + escapePath(dir) + "?preview=" + name, nil
	}
	return "", errors.New("dropbox: the item is gone")
}

// escapePath escapes a Dropbox path ("/a/b", or "" or "/" for the top) for
// a URL, without a "/" at its end.
func escapePath(p string) string {
	p = strings.Trim(p, "/")
	if p == "" {
		return ""
	}
	elems := strings.Split(p, "/")
	for i, e := range elems {
		elems[i] = url.PathEscape(e)
	}
	return "/" + strings.Join(elems, "/")
}
