package box

import (
	"context"
	"errors"
	"net/http"
	"net/url"

	"github.com/rclone/rclone/backend/box/api"

	"github.com/PaulTrampert/fetchmount/internal/service"
)

var _ service.WebViewer = (*Service)(nil)

// webApp is Box's web app. It takes an enterprise's users on to its own
// address (https://<name>.app.box.com) itself.
const webApp = "https://app.box.com"

// WebURL implements service.WebViewer: the address of the item in Box's
// web app, which Box documents as made of the item's ID
// (https://developer.box.com/platform/appendix/locating-values/).
//
// The address also says whether the item is a file or a folder, and an ID
// doesn't, so Box is asked: for a file first, then for a folder. That also
// tells an item that is gone by now from one that can be shown.
func (s *Service) WebURL(ctx context.Context, id string) (string, error) {
	if id == "" {
		return "", errors.New("box: no item ID")
	}
	if id == "0" { // All Files, which is always a folder
		return webApp + "/folder/0", nil
	}
	err := s.exists(ctx, api.ItemTypeFile, id)
	if err == nil {
		return webApp + "/file/" + url.PathEscape(id), nil
	}
	var se *statusError
	if !errors.As(err, &se) || se.status != http.StatusNotFound {
		return "", err
	}
	if err := s.exists(ctx, api.ItemTypeFolder, id); err != nil {
		return "", err
	}
	return webApp + "/folder/" + url.PathEscape(id), nil
}

// exists returns nil if there is an item of type typ (file or folder)
// with ID id.
func (s *Service) exists(ctx context.Context, typ, id string) error {
	var it api.Item
	return s.get(ctx, "/"+typ+"s/"+url.PathEscape(id), url.Values{"fields": {"id"}}, &it)
}
