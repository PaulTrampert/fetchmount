package gdrive

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/PaulTrampert/fetchmount/internal/service"
)

func TestWebURL(t *testing.T) {
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.Path+"?"+r.URL.RawQuery)
		switch r.URL.Path {
		case "/drive/v3/files/F1":
			w.Write([]byte(`{"webViewLink":"https://drive.google.com/file/d/F1/view?usp=drivesdk"}`))
		case "/drive/v3/files/EMPTY":
			w.Write([]byte(`{}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			w.Write([]byte(`{"error":{"code":404,"message":"File not found: X.","errors":[{"reason":"notFound"}]}}`))
		}
	}))
	defer srv.Close()
	s := &Service{client: srv.Client(), invalidate: func() {}, api: srv.URL + "/drive/v3"}
	ctx := context.Background()

	// Through a shortcut ("target<TAB>shortcut"), the target.
	for _, id := range []string{"F1", "F1\tS9"} {
		u, err := s.WebURL(ctx, id)
		if err != nil || u != "https://drive.google.com/file/d/F1/view?usp=drivesdk" {
			t.Errorf("WebURL(%q) = %q, %v", id, u, err)
		}
	}
	if want := "/drive/v3/files/F1?fields=webViewLink&supportsAllDrives=true"; asked[0] != want {
		t.Errorf("asked %s, want %s", asked[0], want)
	}
	if u, err := s.WebURL(ctx, "EMPTY"); err == nil {
		t.Errorf("an item without a link: %q, no error", u)
	}
	if u, err := s.WebURL(ctx, "GONE"); err == nil {
		t.Errorf("a missing item: %q, no error", u)
	}
}

func TestWebURLOnlyWithClient(t *testing.T) {
	// Link files without the API client (a service account, a view that
	// isn't a folder tree) have no web view.
	var svc service.Service = docsOnly{}
	if _, ok := svc.(service.WebViewer); ok {
		t.Error("docsOnly has WebURL")
	}
	svc = &withDocs{Service: &Service{}}
	if _, ok := svc.(service.WebViewer); !ok {
		t.Error("withDocs has no WebURL")
	}
}
