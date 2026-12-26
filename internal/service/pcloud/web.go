package pcloud

import (
	"context"
	"errors"
	"net/url"
	"strconv"
	"strings"

	"github.com/PaulTrampert/fetchmount/internal/service"
)

var _ service.WebViewer = (*Service)(nil)

// webApp is pCloud's web app's file manager. The host is the same for both
// data regions: signing in there picks the account's region, and the web
// app itself links to it from its regional hosts.
const webApp = "https://my.pcloud.com/#page=filemanager&folder="

// WebURL implements service.WebViewer: the folder in pCloud's web app, and
// for a file, its folder with the file selected.
//
// pCloud doesn't document these addresses. They are the ones its web app
// makes for "Open Location" after saving shared files to an account, and
// the folder's is the one rclone's documentation tells users to read a
// folder's ID from. A file's address needs its folder's ID, so it takes a
// call; a folder's needs none.
func (s *Service) WebURL(ctx context.Context, id string) (string, error) {
	if folder, ok := strings.CutPrefix(id, "d"); ok && isNumber(folder) {
		return webApp + folder, nil
	}
	file, ok := strings.CutPrefix(id, "f")
	if !ok || !isNumber(file) {
		return "", errors.New("pcloud: not an item ID: " + id)
	}
	var r struct {
		Metadata struct {
			// A pointer: 0 is the account's root.
			ParentFolderID *uint64 `json:"parentfolderid"`
		} `json:"metadata"`
	}
	if err := s.get(ctx, "stat", url.Values{"fileid": {file}}, &r); err != nil {
		return "", err
	}
	if r.Metadata.ParentFolderID == nil {
		return "", errors.New("pcloud: the file has no folder to show it in")
	}
	return webApp + strconv.FormatUint(*r.Metadata.ParentFolderID, 10) + "&file=" + file, nil
}

func isNumber(s string) bool {
	_, err := strconv.ParseUint(s, 10, 64)
	return err == nil
}
