package daemon

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/PaulTrampert/fetchmount/internal/config"
)

func TestOpenDBChecksRemote(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "state")
	p := &config.Profile{Name: "p", Remote: "a:x"}
	db, err := OpenDB(ctx, dir, p)
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	db, err = OpenDB(ctx, dir, p)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	db.Close()
	p.Remote = "b:"
	if _, err := OpenDB(ctx, dir, p); err == nil || !strings.Contains(err.Error(), `"a:x"`) {
		t.Errorf("changed remote err = %v", err)
	}
}

func TestPrepareMountpoint(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	d := filepath.Join(t.TempDir(), "a", "b")
	if err := prepareMountpoint(d, log); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(d); err != nil || !fi.IsDir() {
		t.Errorf("not created: %v", err)
	}
	if err := prepareMountpoint(d, log); err != nil {
		t.Errorf("existing dir: %v", err)
	}
}
