package remote

import (
	"context"
	"errors"
	"testing"

	"github.com/PaulTrampert/fetchmount/internal/service"
)

var errLockedTest = errors.New("opens only online")

type lockedFolders struct{ service.Service }

func (lockedFolders) Name() string { return "lockedtest" }
func (lockedFolders) Locked(id string, err error) bool {
	return id == "V" && errors.Is(err, errLockedTest)
}
func (lockedFolders) LockedURL(_ context.Context, p string) (string, error) {
	return "https://web.example/" + p, nil
}

// Locked folders (#158) go through to the service, and through Limited and
// Lazy; without a service that has them, no folder is locked.
func TestLockedFolders(t *testing.T) {
	ctx := context.Background()
	mem, err := New(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	svc := Wrap(mem.Fs())
	svc.svc = lockedFolders{}
	lazyOf := func(r Remote) *Lazy {
		l := NewLazy("")
		l.Connect = func(context.Context, string) (Remote, error) { return r, nil }
		return l
	}
	lazy := lazyOf(svc)
	if lazy.Locked("V", errLockedTest) {
		t.Error("lazy: locked before it is connected")
	}
	for name, r := range map[string]LockedFolders{
		"rclone": svc, "limited": NewLimited(svc, 1), "lazy": lazy, "limited lazy": NewLimited(lazy, 1),
	} {
		if u, err := r.LockedURL(ctx, "Vault"); err != nil || u != "https://web.example/Vault" {
			t.Errorf("%s: %q, %v", name, u, err)
		}
		if !r.Locked("V", errLockedTest) || r.Locked("W", errLockedTest) || r.Locked("V", errors.New("other")) {
			t.Errorf("%s: Locked doesn't ask the service", name)
		}
	}
	none := NewLimited(lazyOf(mem), 1)
	if _, err := none.LockedURL(ctx, "x"); !errors.Is(err, service.ErrNotSupported) {
		t.Errorf("without a service: %v", err)
	}
	if none.Locked("V", errLockedTest) {
		t.Error("locked without a service")
	}
}
