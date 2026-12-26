package box

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
)

func TestWebURL(t *testing.T) {
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.RequestURI())
		switch r.URL.Path {
		case "/2.0/files/11":
			w.Write([]byte(`{"type":"file","id":"11","etag":"1"}`))
		case "/2.0/folders/22":
			w.Write([]byte(`{"type":"folder","id":"22","etag":"1"}`))
		case "/2.0/files/33":
			w.WriteHeader(http.StatusForbidden)
			w.Write([]byte(`{"type":"error","status":403,"code":"access_denied_insufficient_permissions","message":"Access denied"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			w.Write([]byte(`{"type":"error","status":404,"code":"not_found","message":"Not Found"}`))
		}
	}))
	defer srv.Close()
	s := &Service{client: srv.Client(), invalidate: func() {}, api: srv.URL + "/2.0"}

	for _, tc := range []struct {
		id, want string // want "": an error
		asked    []string
	}{
		{"11", "https://app.box.com/file/11", []string{"/2.0/files/11?fields=id"}},
		{"22", "https://app.box.com/folder/22", []string{"/2.0/files/22?fields=id", "/2.0/folders/22?fields=id"}},
		{"0", "https://app.box.com/folder/0", nil},
		{"44", "", []string{"/2.0/files/44?fields=id", "/2.0/folders/44?fields=id"}},
		// Refused for another reason than not being a file: not a folder.
		{"33", "", []string{"/2.0/files/33?fields=id"}},
		{"", "", nil},
	} {
		asked = nil
		u, err := s.WebURL(context.Background(), tc.id)
		if u != tc.want || (err == nil) != (tc.want != "") {
			t.Errorf("WebURL(%q) = %q, %v; want %q", tc.id, u, err, tc.want)
		}
		if !slices.Equal(asked, tc.asked) {
			t.Errorf("WebURL(%q) asked %q, want %q", tc.id, asked, tc.asked)
		}
	}
}
