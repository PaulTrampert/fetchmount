package onedrive

import (
	"context"
	"errors"
	"net/url"
	"strings"

	"github.com/rclone/rclone/backend/onedrive/api"

	"github.com/PaulTrampert/fetchmount/internal/service"
)

var _ service.WebViewer = (*Service)(nil)

// WebURL implements service.WebViewer: the item's webUrl, which opens a
// file in OneDrive's viewer (Office documents in their web app) and a
// folder in OneDrive. Graph has no documented way to build it from the
// ID, so it takes one call. An ID is rclone's "drive#item"; an item
// shared from another drive is asked for in that drive.
func (s *Service) WebURL(ctx context.Context, id string) (string, error) {
	drive, item, ok := strings.Cut(id, "#")
	if !ok {
		drive, item = s.driveID, id
	}
	if drive == "" || item == "" {
		return "", errors.New("onedrive: not an item ID: " + id)
	}
	u := s.api + "/drives/" + url.PathEscape(drive) + "/items/" + url.PathEscape(item) + "?$select=webUrl,remoteItem"
	var it api.Item
	if err := s.get(ctx, u, &it); err != nil {
		return "", err
	}
	if w := it.GetWebURL(); w != "" {
		return w, nil
	}
	return "", errors.New("onedrive: the item has no web address")
}
