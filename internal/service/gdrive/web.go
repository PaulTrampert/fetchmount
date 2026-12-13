package gdrive

import (
	"context"
	"errors"
	"net/url"

	"github.com/PaulTrampert/fetchmount/internal/service"
)

var _ service.WebViewer = (*Service)(nil)

// WebURL implements service.WebViewer: the file's webViewLink, which
// opens a file in Drive's viewer, a folder in Drive, and a Google Doc in
// its editor. An item reached through a shortcut opens its target, as its
// link file does (docs.go).
//
// The link could be built from the ID alone, as link files' are, but
// Drive's own answer also covers kinds whose address isn't documented
// (Forms, Sites, files in shared drives).
func (s *Service) WebURL(ctx context.Context, id string) (string, error) {
	var f struct {
		WebViewLink string `json:"webViewLink"`
	}
	q := url.Values{"fields": {"webViewLink"}, "supportsAllDrives": {"true"}}
	if err := s.get(ctx, "/files/"+url.PathEscape(actualID(id)), q, &f); err != nil {
		return "", err
	}
	if f.WebViewLink == "" {
		return "", errors.New("drive: the item has no web view")
	}
	return f.WebViewLink, nil
}
