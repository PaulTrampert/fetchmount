package gdrive

import (
	"context"
	"fmt"
	"path"
	"strings"

	"github.com/rclone/rclone/fs"

	"github.com/PaulTrampert/fetchmount/internal/service"
)

// Google Docs, Sheets, Slides, … have no content of their own to
// download: they exist only in Google's web apps. With gdocs_mode = link
// (the default) each is a small read-only link file that opens the
// document (PLAN.md §11.1); with skip they are left out.

// GDocsMode is the profile setting for Google's own documents.
const GDocsMode = "gdocs_mode"

// The values of GDocsMode.
const (
	ModeLink = "link"
	ModeSkip = "skip"
)

// exportFormats are the formats rclone lists Google's documents in, as
// objects of unknown size named after the document with the format's
// extension (Plan.docx): the link file is named after the same document
// with the extension of its kind (kinds). They are fixed, whatever the
// remote's own export_formats says, so a link's remote name is known.
//
// rclone's show_all_gdocs (documents under their plain title) won't do:
// rclone then can't find one again by that name, to move or delete it.
const exportFormats = "docx,xlsx,pptx,svg"

// options returns the rclone options for a Drive remote: skip_gdocs
// leaves documents out (whatever the remote's own config says; `fetchmount
// remote add` used to set it).
func options(setting func(string) (string, bool)) (map[string]string, error) {
	mode, err := gdocsMode(setting)
	if err != nil {
		return nil, err
	}
	if mode == ModeSkip {
		return map[string]string{"skip_gdocs": "true"}, nil
	}
	return map[string]string{"skip_gdocs": "false", "show_all_gdocs": "false", "export_formats": exportFormats}, nil
}

func gdocsMode(setting func(string) (string, bool)) (string, error) {
	v, ok := setting(GDocsMode)
	if !ok || v == "" {
		return ModeLink, nil
	}
	switch v {
	case ModeLink, ModeSkip:
		return v, nil
	case "export":
		return "", fmt.Errorf("%s = %q isn't supported yet; use %q or %q", GDocsMode, v, ModeLink, ModeSkip)
	}
	return "", fmt.Errorf("%s = %q: must be %q or %q", GDocsMode, v, ModeLink, ModeSkip)
}

// kinds maps the type rclone exports a document as (exportFormats) to
// the link file's extension and the path of the document's editor below
// https://docs.google.com/. Documents that export to none of these
// (Forms, Sites, …) aren't listed by rclone.
var kinds = map[string]struct{ ext, editor string }{
	"application/vnd.openxmlformats-officedocument.wordprocessingml.document":   {".gdoc", "document"},
	"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet":         {".gsheet", "spreadsheets"},
	"application/vnd.openxmlformats-officedocument.presentationml.presentation": {".gslides", "presentation"},
	"image/svg+xml": {".gdraw", "drawings"},
}

// Docs shows Google's documents as link files (service.Linker).
type Docs struct{}

var _ service.Linker = Docs{}

// Link implements service.Linker.
func (Docs) Link(ctx context.Context, o fs.Object) (service.Link, bool) {
	if o.Size() >= 0 {
		return service.Link{}, false // a file with content
	}
	k, ok := kinds[fs.MimeType(ctx, o)]
	if !ok {
		return service.Link{}, false
	}
	ider, ok := o.(fs.IDer)
	if !ok || ider.ID() == "" {
		return service.Link{}, false
	}
	id := actualID(ider.ID())
	name := path.Base(o.Remote())
	title := strings.TrimSuffix(name, path.Ext(name))
	url := "https://docs.google.com/" + k.editor + "/d/" + id + "/edit"
	return service.Link{Name: title + k.ext, Ext: k.ext, Content: LinkContent(title, url, id)}, true
}

// LinkContent is a link file's content (PLAN.md §11.1). The header isn't
// "[Desktop Entry]", so content sniffers don't take it for a .desktop
// file; `fetchmount open-link` reads URL.
func LinkContent(name, url, id string) []byte {
	return fmt.Appendf(nil, "[fetchmount Link]\nName=%s\nURL=%s\nRemoteId=%s\n", oneLine(name), url, id)
}

func oneLine(s string) string { return strings.NewReplacer("\n", " ", "\r", " ").Replace(s) }
