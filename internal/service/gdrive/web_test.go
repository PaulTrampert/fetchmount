package gdrive

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/PaulTrampert/fetchmount/internal/service"
)

func TestWebURL(t *testing.T) {
	links := map[string]string{
		"F1":  "https://drive.google.com/file/d/F1/view?usp=drivesdk",
		"DOC": "https://docs.google.com/document/d/DOC/edit?usp=drivesdk",
		"BAD": "javascript:alert(1)",
		"NO":  "",
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("fields") != "webViewLink" || q.Get("supportsAllDrives") != "true" {
			t.Errorf("query %q", r.URL.RawQuery)
		}
		id := r.URL.Path[len("/drive/v3/files/"):]
		l, ok := links[id]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": 404, "message": "File not found: " + id}})
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"webViewLink": l})
	}))
	defer srv.Close()
	s := &Service{client: srv.Client(), invalidate: func() {}, api: srv.URL + "/drive/v3"}
	ctx := context.Background()

	for id, want := range map[string]string{
		"F1":       links["F1"],
		"DOC":      links["DOC"],
		"F1\tSHRT": links["F1"], // through a shortcut: its target
	} {
		if got, err := s.WebURL(ctx, id); err != nil || got != want {
			t.Errorf("WebURL(%q) = %q, %v; want %q", id, got, err, want)
		}
	}
	for _, id := range []string{"BAD", "NO"} {
		if got, err := s.WebURL(ctx, id); !errors.Is(err, service.ErrNoWebURL) {
			t.Errorf("WebURL(%q) = %q, %v; want ErrNoWebURL", id, got, err)
		}
	}
	if _, err := s.WebURL(ctx, "GONE"); err == nil {
		t.Error("a missing file gave no error")
	}
}
