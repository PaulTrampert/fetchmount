package onedrive

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/PaulTrampert/fetchmount/internal/service"
)

func TestWebURL(t *testing.T) {
	items := map[string]map[string]any{
		"/v1.0/drives/D1/items/F1": {"id": "F1", "webUrl": "https://onedrive.live.com/?id=F1"},
		// A folder shared from another drive and added to this one: the
		// item in the other drive answers with its own address.
		"/v1.0/drives/D2/items/S1": {"id": "S1", "webUrl": "https://onedrive.live.com/?id=S1&cid=D2"},
		// Only in remoteItem, as Graph gives a shared item seen from the
		// drive it was added to.
		"/v1.0/drives/D1/items/R1": {"id": "R1", "remoteItem": map[string]any{"id": "X", "webUrl": "https://onedrive.live.com/?id=X"}},
		"/v1.0/drives/D1/items/B1": {"id": "B1", "webUrl": "file:///etc/passwd"},
		"/v1.0/drives/D1/items/E1": {"id": "E1"},
	}
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.Path+"?"+r.URL.RawQuery)
		it, ok := items[r.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": "itemNotFound", "message": "gone"}})
			return
		}
		json.NewEncoder(w).Encode(it)
	}))
	defer srv.Close()
	s := &Service{client: srv.Client(), invalidate: func() {}, api: srv.URL + "/v1.0",
		drive: srv.URL + "/v1.0/drives/D1", driveID: "D1"}
	ctx := context.Background()

	for id, want := range map[string]string{
		"D1#F1": "https://onedrive.live.com/?id=F1",
		"F1":    "https://onedrive.live.com/?id=F1", // no drive: this one's
		"D2#S1": "https://onedrive.live.com/?id=S1&cid=D2",
		"D1#R1": "https://onedrive.live.com/?id=X",
	} {
		if got, err := s.WebURL(ctx, id); err != nil || got != want {
			t.Errorf("WebURL(%q) = %q, %v; want %q", id, got, err, want)
		}
	}
	if !strings.Contains(asked[0], "select=webUrl") {
		t.Errorf("asked %q: want only webUrl selected", asked[0])
	}
	for _, id := range []string{"D1#B1", "D1#E1"} {
		if got, err := s.WebURL(ctx, id); !errors.Is(err, service.ErrNoWebURL) {
			t.Errorf("WebURL(%q) = %q, %v; want ErrNoWebURL", id, got, err)
		}
	}
	var se *statusError
	if _, err := s.WebURL(ctx, "D1#gone"); !errors.As(err, &se) || se.status != http.StatusNotFound {
		t.Errorf("a missing item: %v", err)
	}
}
