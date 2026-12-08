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
	return "https://example.invalid/" + id, nil
}

// View Online is offered by the trait, and asked of the service.
func TestRcloneWebURL(t *testing.T) {
	ctx := context.Background()
	r, err := New(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if r.Traits().WebView {
		t.Error("WebView without a service")
	}
	if _, err := r.WebURL(ctx, "x"); !errors.Is(err, service.ErrNotSupported) {
		t.Errorf("without a service: %v", err)
	}
	r.svc = webViewer{}
	if !r.Traits().WebView {
		t.Error("no WebView with a service that has it")
	}
	if u, err := r.WebURL(ctx, "x"); err != nil || u != "https://example.invalid/x" {
		t.Errorf("WebURL = %q, %v", u, err)
	}
}

func TestLazyWebURL(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	l := NewLazy(dir)
	l.Connect = func(ctx context.Context, spec string) (Remote, error) {
		r, err := New(ctx, spec)
		if err != nil {
			return nil, err
		}
		r.svc = webViewer{}
		return r, nil
	}
	if l.Traits().WebView {
		t.Error("WebView before connecting, with nothing known")
	}
	if u, err := l.WebURL(ctx, "x"); err != nil || u != "https://example.invalid/x" {
		t.Errorf("WebURL = %q, %v", u, err)
	}
	if !l.Traits().WebView {
		t.Error("no WebView once connected")
	}
}
