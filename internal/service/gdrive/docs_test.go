package gdrive

import (
	"context"
	"strings"
	"testing"

	"github.com/rclone/rclone/fs"

	"github.com/PaulTrampert/fetchmount/internal/service"
)

// object is the part of a listed Drive object Link looks at.
type object struct {
	fs.Object
	remote, mime, id string
	size             int64
}

func (o object) Remote() string                  { return o.remote }
func (o object) Size() int64                     { return o.size }
func (o object) MimeType(context.Context) string { return o.mime }
func (o object) ID() string                      { return o.id }
func settings(kv ...string) func(string) (string, bool) {
	return func(k string) (string, bool) {
		for i := 0; i+1 < len(kv); i += 2 {
			if kv[i] == k {
				return kv[i+1], true
			}
		}
		return "", false
	}
}

func TestLink(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		remote, mime, name, url string
	}{
		{"dir/Quarterly Plan.docx", "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
			"Quarterly Plan.gdoc", "https://docs.google.com/document/d/X1/edit"},
		{"Budget.xlsx", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
			"Budget.gsheet", "https://docs.google.com/spreadsheets/d/X1/edit"},
		{"Deck.v2.pptx", "application/vnd.openxmlformats-officedocument.presentationml.presentation",
			"Deck.v2.gslides", "https://docs.google.com/presentation/d/X1/edit"},
		{"Sketch.svg", "image/svg+xml", "Sketch.gdraw", "https://docs.google.com/drawings/d/X1/edit"},
	} {
		l, ok := Docs{}.Link(ctx, object{remote: c.remote, mime: c.mime, id: "X1", size: -1})
		if !ok || l.Name != c.name || !strings.HasSuffix(l.Name, l.Ext) {
			t.Errorf("%s: %v %+v", c.remote, ok, l)
			continue
		}
		title := strings.TrimSuffix(c.name, l.Ext)
		want := "[fetchmount Link]\nName=" + title + "\nURL=" + c.url + "\nRemoteId=X1\n"
		if string(l.Content) != want {
			t.Errorf("%s: content %q", c.remote, l.Content)
		}
	}
	// A shortcut's composite ID opens the target.
	l, _ := Docs{}.Link(ctx, object{remote: "S.docx", id: "T\tS", size: -1,
		mime: "application/vnd.openxmlformats-officedocument.wordprocessingml.document"})
	if !strings.Contains(string(l.Content), "/d/T/edit") {
		t.Errorf("shortcut: %q", l.Content)
	}
	for _, o := range []object{
		{remote: "real.docx", mime: "application/vnd.openxmlformats-officedocument.wordprocessingml.document", id: "F", size: 300},
		{remote: "x.pdf", mime: "application/pdf", id: "F", size: -1},
		{remote: "Plan.docx", mime: "application/vnd.openxmlformats-officedocument.wordprocessingml.document", size: -1},
	} {
		if _, ok := (Docs{}).Link(ctx, o); ok {
			t.Errorf("%s (%s) became a link", o.remote, o.mime)
		}
	}
}

func TestGDocsMode(t *testing.T) {
	for _, c := range []struct {
		set  func(string) (string, bool)
		want string
	}{
		{settings(), ":drive,export_formats='docx,xlsx,pptx,svg',show_all_gdocs='false',skip_gdocs='false':dir"},
		{settings(GDocsMode, "link"), ":drive,export_formats='docx,xlsx,pptx,svg',show_all_gdocs='false',skip_gdocs='false':dir"},
		{settings(GDocsMode, "skip"), ":drive,skip_gdocs='true':dir"},
	} {
		got, err := service.Configure(":drive:dir", c.set)
		if err != nil || got != c.want {
			t.Errorf("Configure = %q, %v; want %q", got, err, c.want)
		}
	}
	for _, bad := range []string{"export", "links"} {
		if err := service.Check(settings(GDocsMode, bad)); err == nil {
			t.Errorf("gdocs_mode = %q accepted", bad)
		}
	}
	// Other backends are left alone.
	if got, _ := service.Configure(":local:/tmp", settings()); got != ":local:/tmp" {
		t.Errorf("local: %q", got)
	}
}
