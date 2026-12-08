package onedrive

import (
	"context"
	"net/url"
	"strings"

	"github.com/rclone/rclone/backend/onedrive/api"

	"github.com/PaulTrampert/fetchmount/internal/service"
)

var _ service.WebViewer = (*Service)(nil)

// WebURL implements service.WebViewer: the item's webUrl, which opens a
// folder in OneDrive's web interface, an Office document in Office for
// the web, and any other file in OneDrive's preview. id is rclone's
// ("drive#item"); an item shared from another drive is asked of that
// drive, so its own address comes back.
func (s *Service) WebURL(ctx context.Context, id string) (string, error) {
	u := s.drive + "/items/" + url.PathEscape(id)
	if drive, item, ok := strings.Cut(id, "#"); ok && drive != "" {
		u = s.api + "/drives/" + url.PathEscape(drive) + "/items/" + url.PathEscape(item)
	}
	var it api.Item
	if err := s.get(ctx, u+"?$select=webUrl,remoteItem", &it); err != nil {
		return "", err
	}
	return service.CheckWebURL(it.GetWebURL())
}
