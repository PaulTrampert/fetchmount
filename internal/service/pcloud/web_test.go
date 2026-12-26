package pcloud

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
		switch r.URL.Query().Get("fileid") {
		case "7":
			w.Write([]byte(`{"result":0,"metadata":{"id":"f7","fileid":7,"isfolder":false,"parentfolderid":42}}`))
		case "8": // in the account's root
			w.Write([]byte(`{"result":0,"metadata":{"id":"f8","fileid":8,"isfolder":false,"parentfolderid":0}}`))
		case "9":
			w.Write([]byte(`{"result":0,"metadata":{"id":"f9","fileid":9,"isfolder":false}}`))
		default:
			w.Write([]byte(`{"result":2009,"error":"File not found."}`))
		}
	}))
	defer srv.Close()
	s := &Service{client: srv.Client(), invalidate: func() {}, api: srv.URL}

	for _, tc := range []struct {
		id, want string // want "": an error
		asked    []string
	}{
		{"f7", "https://my.pcloud.com/#page=filemanager&folder=42&file=7", []string{"/stat?fileid=7"}},
		{"f8", "https://my.pcloud.com/#page=filemanager&folder=0&file=8", []string{"/stat?fileid=8"}},
		{"d42", "https://my.pcloud.com/#page=filemanager&folder=42", nil},
		{"d0", "https://my.pcloud.com/#page=filemanager&folder=0", nil},
		{"f9", "", []string{"/stat?fileid=9"}},
		{"f10", "", []string{"/stat?fileid=10"}}, // gone
		{"7", "", nil},
		{"d", "", nil},
		{"f7&x=1", "", nil},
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
