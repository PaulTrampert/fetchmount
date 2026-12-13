package remote

import (
	"context"
	"errors"
	"testing"

	"github.com/PaulTrampert/fetchmount/internal/service"
)

type webViewer struct{ service.Service }

func (webViewer) Name() string { return "webtest" }
func (webViewer) WebURL(_ context.Context, id string) (string, error) {
	return "https://web.example/" + id, nil
}

// View Online goes through to the service, and through Limited and Lazy;
// without a service that has a web view, it isn't supported.
func TestWebURL(t *testing.T) {
	ctx := context.Background()
	mem, err := New(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	if mem.Traits().WebView {
		t.Error("WebView without a service")
	}
	if _, err := mem.WebURL(ctx, "x"); !errors.Is(err, service.ErrNotSupported) {
		t.Errorf("without a service: %v", err)
	}

	web := Wrap(mem.Fs())
	web.svc = webViewer{}
	if !web.Traits().WebView {
		t.Error("no WebView with a web viewer")
	}
	lazy := NewLazy("")
	lazy.Connect = func(context.Context, string) (Remote, error) { return web, nil }
	for name, r := range map[string]WebLinker{
		"rclone": web, "limited": NewLimited(web, 1), "lazy": lazy, "limited lazy": NewLimited(lazy, 1),
	} {
		if u, err := r.WebURL(ctx, "ID1"); err != nil || u != "https://web.example/ID1" {
			t.Errorf("%s: %q, %v", name, u, err)
		}
	}
	lazy = NewLazy("")
	lazy.Connect = func(context.Context, string) (Remote, error) { return mem, nil }
	if _, err := NewLimited(lazy, 1).WebURL(ctx, "x"); !errors.Is(err, service.ErrNotSupported) {
		t.Errorf("limited lazy, without a service: %v", err)
	}
}
