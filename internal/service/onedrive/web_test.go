package onedrive

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestWebURL(t *testing.T) {
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.Path)
		if got := r.URL.Query().Get("$select"); got != "webUrl,remoteItem" {
			t.Errorf("$select = %q", got)
		}
		switch r.URL.Path {
		case "/v1.0/drives/D1/items/I1":
			w.Write([]byte(`{"id":"I1","webUrl":"https://onedrive.live.com/?id=I1"}`))
		case "/v1.0/drives/D2/items/S1":
			// An item shared from another drive.
			w.Write([]byte(`{"id":"S1","remoteItem":{"id":"R1","parentReference":{"driveId":"D3"},"webUrl":"https://onedrive.live.com/?id=R1"}}`))
		case "/v1.0/drives/D1/items/EMPTY":
			w.Write([]byte(`{"id":"EMPTY"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			w.Write([]byte(`{"error":{"code":"itemNotFound","message":"The resource could not be found."}}`))
		}
	}))
	defer srv.Close()
	s := &Service{client: srv.Client(), invalidate: func() {}, api: srv.URL + "/v1.0",
		drive: srv.URL + "/v1.0/drives/D1", driveID: "D1"}
	ctx := context.Background()

	for id, want := range map[string]string{
		"D1#I1": "https://onedrive.live.com/?id=I1",
		"I1":    "https://onedrive.live.com/?id=I1", // without the drive: the profile's
		"D2#S1": "https://onedrive.live.com/?id=R1",
	} {
		if u, err := s.WebURL(ctx, id); err != nil || u != want {
			t.Errorf("WebURL(%q) = %q, %v; want %q", id, u, err, want)
		}
	}
	for _, id := range []string{"D1#EMPTY", "D1#GONE", "D1#", "#I1"} {
		if u, err := s.WebURL(ctx, id); err == nil {
			t.Errorf("WebURL(%q) = %q, no error", id, u)
		}
	}
	if len(asked) != 5 {
		t.Errorf("asked %v: an ID that isn't one is asked for", asked)
	}
}
