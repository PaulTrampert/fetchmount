package gdrive

import (
	"context"
	"net/url"

	"github.com/PaulTrampert/fetchmount/internal/service"
)

var _ service.WebViewer = (*Service)(nil)

// WebURL implements service.WebViewer: the file's webViewLink, which
// opens a folder in Drive, a Google Doc in its editor, and any other file
// in Drive's preview. An item reached through a shortcut opens its target.
func (s *Service) WebURL(ctx context.Context, id string) (string, error) {
	var f struct {
		WebViewLink string `json:"webViewLink"`
	}
	q := url.Values{"fields": {"webViewLink"}, "supportsAllDrives": {"true"}}
	if err := s.get(ctx, "/files/"+url.PathEscape(actualID(id)), q, &f); err != nil {
		return "", err
	}
	return service.CheckWebURL(f.WebViewLink)
}
